package instance

import (
	"context"
	"strconv"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// callActivity is the capability a Call Activity node exposes to the loop: the
// call binding plus the declared I/O parameter names. The loop stays
// model-agnostic — it never imports the concrete activities package, only
// asserts this interface (the scopeHost / ExternalWorker precedent).
type callActivity interface {
	CalledKey() string
	CalledNamespace() string
	CalledVersion() int
	CallInputs() []string
	CallOutputs() []string
}

// callRequest is the watcher goroutine's report that a launched child instance
// ended, handed to the loop so the outputs are read and the caller is resumed on the
// single-writer goroutine (the jobRequest twin). The execution of the caller binds them. It carries only the child id;
// the loop finds the calling iteration and the child handle in ls.calls.
type callRequest struct {
	childID string
}

// callEntry is one loop-owned call: the caller track, its Call Activity node, and the
// child handle. It stays until the caller has taken the result of the child for good, so
// that a record in between still names the child (ADR-025, §2.13).
type callEntry struct {
	track *track
	node  flow.Node
	child exec.ChildProcess
	// step is the visit of the node that has made the call.
	step *stepInfo
	// ord is the iteration that has made the call, 0 for an activity without iterations.
	ord int
	// parked says that the caller waits for the call. The iterations of a restored activity
	// begin to wait only when it runs again.
	parked bool
	// ended says that the child is over, answered that the caller has its outcome.
	ended, answered bool
}

// onCallWaiting launches the child instance for a parked Call Activity and
// records it so the watcher's completion report can resume the caller track — on
// the loop goroutine, unless the instance is shutting down (ADR-023, §2.7). It
// resolves the declared inputs at the caller's scope and clones them across the
// boundary (the isolation contract), then starts one watcher on the child's
// Done. A launch/resolution failure resumes the parked track with a fault so the
// instance surfaces it instead of parking forever (the onJobWaiting idiom).
func (ls *loopState) onCallWaiting(ctx context.Context, ev trackEvent) {
	if ls.stopping {
		return
	}

	// a restored iteration comes to its call again, and the child runs already
	if entry := ls.callOf(ev.track, ev.ord); entry != nil && !entry.parked {
		entry.parked = true
		ls.waiting[ev.track.ID()] = struct{}{}

		if entry.ended {
			ls.answerCall(entry)
		}

		return
	}

	child, err := ls.launchCall(ctx, ev)
	if err != nil {
		ls.resumeCaller(ev.track, ev.ord, exec.NewCallOutcome(nil, err))

		return
	}

	// Record the call BEFORE starting the watcher: the watcher's report is
	// serviced on this same loop goroutine (callReq), strictly after this
	// returns, so a child that completes instantly cannot race the registration.
	ls.waiting[ev.track.ID()] = struct{}{}
	ls.calls[child.ID()] = &callEntry{
		track:  ev.track,
		node:   ev.node,
		child:  child,
		step:   ev.track.currentStep(),
		ord:    ev.ord,
		parked: true,
	}

	ls.reportCall(observability.PhaseStarted, ev.node, child)

	go ls.inst.watchCall(ctx, child)
}

// callOf returns the call that iteration ord of the track has made, nil if there is none.
func (ls *loopState) callOf(tr *track, ord int) *callEntry {
	for _, entry := range ls.calls {
		if entry.track == tr && entry.ord == ord {
			return entry
		}
	}

	return nil
}

// launchCall starts the child instance that ev asks for.
func (ls *loopState) launchCall(
	ctx context.Context, ev trackEvent,
) (exec.ChildProcess, error) {
	ca, ok := ev.node.(callActivity)
	if !ok {
		// checkNodeType only emits evCallWaiting for a callActivity node, so this
		// is unreachable; guard defensively and fault rather than park forever.
		return nil, errs.New(
			errs.M("node %q is not a call activity", ev.node.ID()),
			errs.C(errorClass, errs.InvalidObject))
	}

	if ls.inst.invoker == nil {
		return nil, errs.New(
			errs.M("call activity %q: no ProcessInvoker configured — the "+
				"engine cannot launch a child process", ev.node.ID()),
			errs.C(errorClass, errs.InvalidState),
			errs.D(observability.AttrCallActivityNodeID, ev.node.ID()))
	}

	inputs, err := ls.resolveCallInputs(ev, ca.CallInputs())
	if err != nil {
		return nil, err
	}

	return ls.inst.invoker.InvokeProcess(ctx, exec.ProcessCall{
		Key:              ca.CalledKey(),
		Namespace:        ca.CalledNamespace(),
		Version:          ca.CalledVersion(),
		Inputs:           inputs,
		Outputs:          ca.CallOutputs(),
		ParentInstanceID: ls.inst.ID(),
		CallNodeID:       ev.node.ID(),
	})
}

// resumeCaller hands the outcome of a call to the execution that waits for it: to its
// iteration, or to the track of an activity without iterations.
func (ls *loopState) resumeCaller(tr *track, ord int, co *exec.CallOutcome) {
	sub := tr.ownerIfResolved()
	if sub == nil {
		ls.flipNotParked(tr)
		tr.evtCh <- co

		return
	}

	// nobody has done this work, so the iteration gets no owner
	sub.completeIteration(ord, co, "")

	if !sub.anyWaiting() {
		ls.flipNotParked(tr)
	}
}

// watchCall blocks until the child instance ends, then reports it to the loop so
// the parked caller track resumes on the single-writer goroutine. Started once
// per call by onCallWaiting, or by adoptRestoredCalls after a restore; it only
// waits and reports. A stopped instance (loopDone) drops the report, and so does a
// ctx canceled before the child ends.
func (inst *Instance) watchCall(ctx context.Context, child exec.ChildProcess) {
	select {
	case <-child.Done():
	case <-inst.loopDone:
		return
	case <-ctx.Done():
		return
	}

	select {
	case inst.callReq <- callRequest{childID: child.ID()}:
	case <-inst.loopDone:
	}
}

// handleCallCompletion resolves the ended child to its caller and gives it the outcome,
// unless the caller, restored a moment ago, doesn't wait for it yet (ADR-023, §2.7). Runs
// on the loop goroutine.
func (ls *loopState) handleCallCompletion(req callRequest) {
	entry, ok := ls.calls[req.childID]
	if !ok {
		// a late report for a call already cleaned up (its caller track ended / the
		// scope was canceled) — benign, drop it.
		return
	}

	entry.ended = true

	if entry.parked {
		ls.answerCall(entry)
	}
}

// answerCall resumes the caller with what its child has ended with. A fault of the child,
// typed or not, goes to the caller, and so does an error of reading its outputs: Exec
// returns it, and the error chain of ADR-023, §2.6 catches it at the Call Activity.
func (ls *loopState) answerCall(entry *callEntry) {
	var outputs []data.Data

	err := entry.child.Failed()
	if err == nil {
		outputs, err = callOutputs(entry)
	}

	entry.answered = true

	ls.reportCall(endPhase(err), entry.node, entry.child)
	ls.resumeCaller(entry.track, entry.ord, exec.NewCallOutcome(outputs, err))
}

// callOrdinalsSchema is the first schema whose calls name their iteration.
const callOrdinalsSchema = 9

// markRestoredCallers marks each track that waits for a recorded call, so that it parks
// again without a second call. The iterations of an activity find their calls themselves
// (onCallWaiting).
func (inst *Instance) markRestoredCallers(doc *checkpoint.Document) error {
	for i := range doc.Calls {
		tr, ok := inst.tracks[doc.Calls[i].TrackID]
		if !ok {
			continue
		}

		node := tr.currentStep().node
		if !drivesOwnIteration(node) {
			tr.callRestored = true

			continue
		}

		if doc.Schema < callOrdinalsSchema {
			return errs.New(
				errs.M("the record has a call at the iterated activity %q and "+
					"doesn't tell which iteration has made it (schema %d)",
					node.Name(), doc.Schema),
				errs.C(errorClass, errs.InvalidState),
				errs.D(observability.AttrNodeID, node.ID()),
				errs.D(observability.AttrTrackID, tr.ID()))
		}
	}

	return nil
}

// adoptRestoredCalls re-links the checkpoint-recorded in-flight Call Activities
// (ADR-033, §2.10): the caller track re-registers as parked, the entry rebuilds,
// and the completion watch re-establishes over the engine's re-attach seam — the
// child is its own record, claimed by recovery together with its caller; the
// seam's handle resolves it whether it is already resident, still awaiting
// recovery, or finished while the engine was down. Missing pieces are loud: no
// seam, no track, no child record. Runs on the loop goroutine, before the
// initial spawns.
//
// All records are checked first: a refused one leaves no fact and no watch of the others.
func (ls *loopState) adoptRestoredCalls(ctx context.Context) error {
	adopted := make([]*callEntry, 0, len(ls.inst.restoredCalls))

	for i := range ls.inst.restoredCalls {
		rec := &ls.inst.restoredCalls[i]

		tr, ok := ls.inst.tracks[rec.TrackID]
		if !ok {
			return errs.New(
				errs.M("restored call to child %q names caller track %q, "+
					"which the track table does not carry",
					rec.ChildID, rec.TrackID),
				errs.C(errorClass, errs.InvalidState))
		}

		node := tr.currentStep().node
		if node.ID() != rec.NodeID {
			return errs.New(
				errs.M("restored call to child %q: the caller track is at "+
					"node %q, the record names %q",
					rec.ChildID, node.ID(), rec.NodeID),
				errs.C(errorClass, errs.InvalidState))
		}

		if err := ls.checkRestoredCall(rec, tr, node); err != nil {
			return err
		}

		child, err := ls.reattachCall(rec.ChildID)
		if err != nil {
			return err
		}

		// the caller is parked already, unless its iterations have to be built first
		parked := !drivesOwnIteration(node)
		if parked {
			ls.waiting[tr.ID()] = struct{}{}
		}

		entry := &callEntry{
			track:  tr,
			node:   node,
			child:  child,
			step:   tr.currentStep(),
			ord:    rec.Ordinal,
			parked: parked,
		}

		ls.calls[rec.ChildID] = entry
		adopted = append(adopted, entry)
	}

	for _, entry := range adopted {
		ls.reportCall(observability.PhaseStarted, entry.node, entry.child)

		go ls.inst.watchCall(ctx, entry.child)
	}

	return nil
}

// checkRestoredCall refuses a recorded call that no engine writes: of another activity, with
// a negative ordinal or one where nothing iterates, the second one of the same iteration, or one whose child
// another call has.
func (ls *loopState) checkRestoredCall(
	rec *checkpoint.CallRecord, tr *track, node flow.Node,
) error {
	_, calls := node.(callActivity)
	_, shared := ls.calls[rec.ChildID]
	possible := rec.Ordinal == 0 || rec.Ordinal > 0 && drivesOwnIteration(node)

	if calls && possible && !shared && ls.callOf(tr, rec.Ordinal) == nil {
		return nil
	}

	return errs.New(
		errs.M("restored call to child %q: node %q makes no such call, or "+
			"iteration %d or the child has another one", rec.ChildID, rec.NodeID, rec.Ordinal),
		errs.C(errorClass, errs.InvalidState))
}

// resolveCallInputs reads the Call Activity's declared input parameters by name
// at the caller track's scope and clones each across the call boundary (ADR-023,
// §2.7 — no live sharing). Returns the cloned data to seed the child's root
// scope. A transient frame is opened and discarded here (loop goroutine) so the
// read stays single-writer with the rest of scope access. The values of the calling
// iteration are in the frame, so an input can be its item (ADR-025, §2.13).
func (ls *loopState) resolveCallInputs(
	ev trackEvent, names []string,
) ([]data.Data, error) {
	if len(names) == 0 {
		return nil, nil
	}

	frame, err := ls.inst.sc.openFrameAt(
		ev.track.ID(), ev.node.ID(), ev.track.scopePath)
	if err != nil {
		return nil, err
	}
	defer frame.Discard()

	err = bindIterationLocals(frame, ev.iterLocal)
	if err != nil {
		return nil, err
	}

	inputs := make([]data.Data, 0, len(names))
	for _, name := range names {
		d, err := frame.GetData(name)
		if err != nil {
			return nil, errs.New(
				errs.M("call activity %q: input %q is unavailable at the "+
					"caller's scope", ev.node.ID(), name),
				errs.C(errorClass, errs.ObjectNotFound),
				errs.E(err))
		}

		cloned, err := cloneNamed(name, d)
		if err != nil {
			return nil, err
		}

		inputs = append(inputs, cloned)
	}

	return inputs, nil
}

// callOutputs reads the declared outputs of an ended child by name and clones them, so that
// the caller shares no value with it (ADR-023, §2.7).
func callOutputs(entry *callEntry) ([]data.Data, error) {
	ca, _ := entry.node.(callActivity)

	names := ca.CallOutputs()
	if len(names) == 0 {
		return nil, nil
	}

	outs, err := entry.child.Outputs(names)
	if err != nil {
		return nil, err
	}

	// the engine's own children keep to it; an invoker of the host may not
	if len(outs) != len(names) {
		return nil, errs.New(
			errs.M("call activity %q: the called instance gave %d outputs "+
				"for %d names", entry.node.ID(), len(outs), len(names)),
			errs.C(errorClass, errs.InvalidObject),
			errs.D(observability.AttrChildInstanceID, entry.child.ID()))
	}

	cloned := make([]data.Data, 0, len(outs))

	for i, d := range outs {
		// a nil slot is a declared optional output the contracted child never
		// produced (ADR-040, §2.3): nothing flows, and the call writes
		// nothing under the caller's name
		if d == nil {
			continue
		}

		c, err := cloneNamed(names[i], d)
		if err != nil {
			return nil, err
		}

		cloned = append(cloned, c)
	}

	return cloned, nil
}

// cleanupCall drops the calls of a track that waits for them no longer, and terminates each
// child that still runs: the caller was canceled by an interrupting boundary,
// a scope cancel or the end of the instance, or its completionCondition holds (ADR-023,
// §2.7). A late report of the watcher finds no entry and is dropped.
func (ls *loopState) cleanupCall(tr *track) {
	for id, entry := range ls.calls {
		if entry.track != tr {
			continue
		}

		delete(ls.calls, id)

		switch {
		case entry.answered:

		case entry.ended || over(entry.child):
			// nobody has asked for its result yet, or its watcher hasn't told of it yet
			ls.reportCall(endPhase(entry.child.Failed()), entry.node, entry.child)

		default:
			entry.child.Terminate()
			ls.reportCall(observability.PhaseTerminated, entry.node, entry.child)
		}
	}
}

// over reports whether child has ended.
func over(child exec.ChildProcess) bool {
	select {
	case <-child.Done():
		return true

	default:
		return false
	}
}

// quitCalls makes the calls of a track wait for no result: its iterations are canceled, and
// what a child gives after that belongs to nobody. cleanupCall ends the children when the
// track leaves.
func (ls *loopState) quitCalls(tr *track) {
	for _, entry := range ls.calls {
		if entry.track == tr {
			entry.parked = false
		}
	}
}

// endPhase tells how a call has ended by its error.
func endPhase(err error) observability.Phase {
	if err != nil {
		return observability.PhaseFailed
	}

	return observability.PhaseCompleted
}

// settleCalls drops the calls of the iterations that are counted: from now on the record
// has their results.
func (ls *loopState) settleCalls(host *track, counted func(ord int) bool) {
	for id, entry := range ls.calls {
		if entry.track == host && entry.answered && counted(entry.ord) {
			delete(ls.calls, id)
		}
	}
}

// reportCall emits a KindCall lifecycle fact (ADR-013, §2.6) carrying the called
// key, the RESOLVED version bound (the latest-at-launch audit point), and the
// child instance id. For a re-attached child that isn't resident yet the key is
// left out and the version is 0.
func (ls *loopState) reportCall(
	phase observability.Phase,
	node flow.Node,
	child exec.ChildProcess,
) {
	ca, _ := node.(callActivity)

	details := map[string]string{
		observability.AttrCalledVersion:   strconv.Itoa(child.Version()),
		observability.AttrChildInstanceID: child.ID(),
	}

	// The RESOLVED key, not the reference the document wrote: for a qualified
	// reference the host's resolver decided which registration this is, and an
	// audit needs to see the one that ran (ADR-023, §2.7).
	//
	// A child that cannot say — a re-attached one that is not resident yet —
	// leaves the attribute OUT rather than substituting the reference. The
	// reference is the UNRESOLVED local part, and for a qualified call that
	// names a different registration than the one that ran: the same call
	// would report "audit" here and "shared.audit" once resident, so an audit
	// trail reading both would conclude two different callables ran. An
	// absent attribute says "not known at this phase"; a substituted one says
	// something false. The fact still carries child_instance_id, which
	// identifies what actually ran (ADR-022, §2.5).
	if key := child.Key(); key != "" {
		details[observability.AttrCalledKey] = key
	}

	// Only when the reference named another document: an absent attribute
	// then means "unqualified", which is a fact about the file, rather than
	// an empty one that reads as a dropped value.
	if ns := ca.CalledNamespace(); ns != "" {
		details[observability.AttrCalledNamespace] = ns
	}

	ls.inst.report(observability.Fact{
		Kind:     observability.KindCall,
		Phase:    phase,
		NodeID:   node.ID(),
		NodeName: node.Name(),
		Details:  details,
	})
}

// cloneNamed builds a fresh, deeply-cloned datum named name from d — the
// boundary-crossing copy (ADR-023, §2.7). The value is copied via the
// ItemAwareElement clone (structure.Clone), so the child and caller never share
// a value.
func cloneNamed(name string, d data.Data) (data.Data, error) {
	st := d.State()

	iae, err := data.NewItemAwareElement(d.ItemDefinition(), &st)
	if err != nil {
		return nil, err
	}

	cloned, err := iae.Clone()
	if err != nil {
		return nil, err
	}

	return data.NewParameter(name, cloned)
}
