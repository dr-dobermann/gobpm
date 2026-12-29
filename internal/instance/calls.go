package instance

import (
	"context"
	"strconv"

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
// ended, handed to the loop so the output binding and the resume run on the
// single-writer goroutine (the jobRequest twin). It carries only the child id;
// the loop resolves the parked track and the child handle from ls.calls.
type callRequest struct {
	childID string
}

// callEntry is one loop-owned in-flight call: the parked caller track, its
// Call Activity node, and the running child handle.
type callEntry struct {
	track *track
	node  flow.Node
	child exec.ChildProcess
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

	ca, ok := ev.node.(callActivity)
	if !ok {
		// checkNodeType only emits evCallWaiting for a callActivity node, so this
		// is unreachable; guard defensively and fault rather than park forever.
		ev.track.evtCh <- exec.NewCallOutcome(errs.New(
			errs.M("node %q is not a call activity", ev.node.ID()),
			errs.C(errorClass, errs.InvalidObject)))

		return
	}

	if ls.inst.invoker == nil {
		ev.track.evtCh <- exec.NewCallOutcome(errs.New(
			errs.M("call activity %q: no ProcessInvoker configured — the "+
				"engine cannot launch a child process", ev.node.ID()),
			errs.C(errorClass, errs.InvalidState),
			errs.D(observability.AttrCallActivityNodeID, ev.node.ID())))

		return
	}

	inputs, err := ls.resolveCallInputs(ev.track, ev.node, ca.CallInputs())
	if err != nil {
		ev.track.evtCh <- exec.NewCallOutcome(err)

		return
	}

	child, err := ls.inst.invoker.InvokeProcess(ctx, exec.ProcessCall{
		Key:              ca.CalledKey(),
		Namespace:        ca.CalledNamespace(),
		Version:          ca.CalledVersion(),
		Inputs:           inputs,
		Outputs:          ca.CallOutputs(),
		ParentInstanceID: ls.inst.ID(),
		CallNodeID:       ev.node.ID(),
	})
	if err != nil {
		ev.track.evtCh <- exec.NewCallOutcome(err)

		return
	}

	// Record the call BEFORE starting the watcher: the watcher's report is
	// serviced on this same loop goroutine (callReq), strictly after this
	// returns, so a child that completes instantly cannot race the registration.
	ls.waiting[ev.track.ID()] = struct{}{}
	ls.calls[child.ID()] = &callEntry{
		track: ev.track,
		node:  ev.node,
		child: child,
	}

	ls.reportCall(observability.PhaseStarted, ev.node, child)

	go ls.inst.watchCall(ctx, child)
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

// handleCallCompletion resolves the child to its parked caller track, binds the
// child's declared outputs into the caller's scope (loop-side, single-writer),
// and resumes the track with the synthetic call-completion — or, on a child
// fault, delivers the fault so the track faults and the ADR-023, §2.6 chain
// catches it at the Call Activity node (ADR-023, §2.7). Runs on the loop
// goroutine.
func (ls *loopState) handleCallCompletion(req callRequest) {
	entry, ok := ls.calls[req.childID]
	if !ok {
		// a late report for a call already cleaned up (its caller track ended / the
		// scope was canceled) — benign, drop it.
		return
	}

	delete(ls.calls, req.childID)
	ls.flipNotParked(entry.track)

	// A child fault (a typed BpmnError, or an untyped termination) resumes the
	// caller track WITH the error: Exec returns it, the track faults, and
	// applyFailed → matchErrorBoundary catches a typed error at this node
	// (ADR-023, §2.7). No outputs are read on a fault.
	if err := entry.child.Failed(); err != nil {
		ls.reportCall(observability.PhaseFailed, entry.node, entry.child)
		entry.track.evtCh <- exec.NewCallOutcome(err)

		return
	}

	if err := ls.bindCallOutputs(entry); err != nil {
		// a missing declared output breaks the call contract — fault the caller
		// track through the same path.
		ls.reportCall(observability.PhaseFailed, entry.node, entry.child)
		entry.track.evtCh <- exec.NewCallOutcome(err)

		return
	}

	ls.reportCall(observability.PhaseCompleted, entry.node, entry.child)
	entry.track.evtCh <- exec.NewCallOutcome(nil)
}

// adoptRestoredCalls re-links the checkpoint-recorded in-flight Call Activities
// (ADR-033, §2.10): the caller track re-registers as parked, the entry rebuilds,
// and the completion watch re-establishes over the engine's re-attach seam — the
// child is its own record, claimed by recovery together with its caller; the
// seam's handle resolves it whether it is already resident, still awaiting
// recovery, or finished while the engine was down. Missing pieces are loud: no
// seam, no track, no child record. Runs on the loop goroutine, before the
// initial spawns.
func (ls *loopState) adoptRestoredCalls(ctx context.Context) error {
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

		if ls.inst.callReattach == nil {
			return errs.New(
				errs.M("restored call to child %q: no call re-attach seam "+
					"is wired (the engine must pass WithCallReattacher)",
					rec.ChildID),
				errs.C(errorClass, errs.InvalidState))
		}

		child, err := ls.inst.callReattach(rec.ChildID)
		if err != nil {
			return errs.New(
				errs.M("restored call: child %q didn't re-attach",
					rec.ChildID),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		ls.waiting[tr.ID()] = struct{}{}
		ls.calls[rec.ChildID] = &callEntry{
			track: tr,
			node:  node,
			child: child,
		}

		ls.reportCall(observability.PhaseStarted, node, child)

		go ls.inst.watchCall(ctx, child)
	}

	return nil
}

// resolveCallInputs reads the Call Activity's declared input parameters by name
// at the caller track's scope and clones each across the call boundary (ADR-023,
// §2.7 — no live sharing). Returns the cloned data to seed the child's root
// scope. A transient frame is opened and discarded here (loop goroutine) so the
// read stays single-writer with the rest of scope access.
func (ls *loopState) resolveCallInputs(
	tr *track,
	node flow.Node,
	names []string,
) ([]data.Data, error) {
	if len(names) == 0 {
		return nil, nil
	}

	frame, err := ls.inst.sc.openFrameAt(tr.ID(), node.ID(), tr.scopePath)
	if err != nil {
		return nil, err
	}
	defer frame.Discard()

	inputs := make([]data.Data, 0, len(names))
	for _, name := range names {
		d, err := frame.GetData(name)
		if err != nil {
			return nil, errs.New(
				errs.M("call activity %q: input %q is unavailable at the "+
					"caller's scope", node.ID(), name),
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

// bindCallOutputs reads the child's declared outputs by name and commits them
// into the caller track's scope (ADR-023, §2.7). Runs on the loop goroutine
// so the commit stays single-writer with the rest of scope access.
func (ls *loopState) bindCallOutputs(entry *callEntry) error {
	ca, _ := entry.node.(callActivity)

	names := ca.CallOutputs()
	if len(names) == 0 {
		return nil
	}

	outs, err := entry.child.Outputs(names)
	if err != nil {
		return err
	}

	// clone each output across the boundary before committing into the caller's
	// scope (ADR-023, §2.7 — the child's data plane closes with it, but its
	// values must not remain shared with the caller).
	committed := make([]data.Data, 0, len(outs))
	for i, d := range outs {
		// a nil slot is a declared optional output the contracted child never
		// produced (ADR-040, §2.3): nothing flows, the caller's name stays
		// unbound
		if d == nil {
			continue
		}

		cloned, cerr := cloneNamed(names[i], d)
		if cerr != nil {
			return cerr
		}

		committed = append(committed, cloned)
	}

	_, err = ls.inst.sc.plane.Commit(entry.track.scopePath, committed...)

	return err
}

// cleanupCall ends and drops any in-flight call owned by a track that ended
// without the call completing — canceled by an interrupting boundary, a scope
// cancel, or instance terminate (ADR-023, §2.7). The child terminates with the
// caller (the engine choice); its watcher's late report then finds no entry and
// is dropped.
func (ls *loopState) cleanupCall(tr *track) {
	for id, entry := range ls.calls {
		if entry.track == tr {
			entry.child.Terminate()
			ls.reportCall(observability.PhaseTerminated, entry.node, entry.child)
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
