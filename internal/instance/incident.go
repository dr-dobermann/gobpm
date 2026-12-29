package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/clock"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/tasks"
)

// incidentState enumerates an incident's lifecycle (ADR-036, §2.1): it opens on
// a raise, may hold a scheduled retry, and closes exactly once — resolved by an
// operator, dead-lettered on give-up, or overtaken by an interrupting boundary
// that canceled its node.
type incidentState uint8

const (
	// incidentOpen is a raised incident waiting for a retry or an operator.
	incidentOpen incidentState = iota
	// incidentRetryScheduled is an open incident with a policy retry deadline.
	incidentRetryScheduled
	// incidentResolved is closed: the operator asserted the work's effect
	// exists and execution continued past the node.
	incidentResolved
	// incidentDeadLettered is closed on give-up; the record is the durable
	// dead letter (ADR-036, §2.5).
	incidentDeadLettered
	// incidentOvertaken is closed because the node was canceled, by its interrupting
	// boundary or with the scope around it — the model made the operator's decision
	// (ADR-036, §2.4).
	incidentOvertaken
)

// incidentStateNames is the state→name table, keyed by the constant so it stays
// correct if the iota block is reordered.
var incidentStateNames = [...]string{
	incidentOpen:           "open",
	incidentRetryScheduled: "retry-scheduled",
	incidentResolved:       "resolved",
	incidentDeadLettered:   "dead-lettered",
	incidentOvertaken:      "overtaken",
}

// String returns the lower-case incident state name.
func (s incidentState) String() string {
	if int(s) >= len(incidentStateNames) {
		return fmt.Sprintf("incidentState(%d)", s)
	}

	return incidentStateNames[s]
}

// open reports whether the incident still needs a continuation — a retry, a
// resolution, or an operator's give-up.
func (s incidentState) open() bool {
	return s == incidentOpen || s == incidentRetryScheduled
}

// incident is the durable record of a failure the model did not handle
// (ADR-036, §2.1). The failing track ends (TrackIncident); the incident
// carries everything a future attempt needs: the node, the scope binding, the
// lineage, the cause and the attempt history. Mutated only on the loop
// goroutine.
type incident struct {
	firstAt time.Time
	lastAt  time.Time
	// retryAt is the scheduled policy-retry deadline; zero unless the state is
	// incidentRetryScheduled.
	retryAt    time.Time
	id         string
	nodeID     string
	nodeName   string
	trackID    string // the last failed attempt's track
	scopePath  scope.DataPath
	scopeSeg   string
	cause      string   // rendered chain of the failing error
	causeClass string   // errs class of the failing error, when typed
	prev       []string // lineage of the failed track
	// node is the failing node object — captured at raise, re-resolved by
	// nodeByID after a restore. Nodes inside a sub-process are NOT in the
	// snapshot's top-level Nodes map, so the id alone is not enough.
	node flow.Node
	// trailing is what the record of the incident says of its token. It counts until the
	// token has its track again (trailingOf).
	trailing trailingJoins
	// data is the failure-time snapshot (ADR-036, §2.1): the variables visible
	// from the incident's scope at the last raise, so the operator sees what
	// the attempt saw, immune to later sibling writes. Refreshed per raise.
	data     json.RawMessage
	attempts int
	state    incidentState
	// attempting says that a retry runs: its track counts for the scope, and the
	// incident has no pin of its own until the attempt fails too.
	attempting bool
	// scopeGone says that the scope has ended since. A dead letter outlives it, but its
	// token doesn't, and a later run of the scope has the same path.
	scopeGone bool
}

// IncidentView is the lock-free, read-only projection of one incident, served
// off the loop through Instance.IncidentViews (ADR-036, §2.6).
type IncidentView struct {
	FirstAt    time.Time
	LastAt     time.Time
	RetryAt    time.Time // zero if no policy retry is scheduled
	ID         string
	NodeID     string
	NodeName   string
	Cause      string
	CauseClass string
	State      string
	Data       json.RawMessage // failure-time snapshot (visible scope)
	Attempts   int
}

// IncidentViews returns the current incident projections — open and closed.
// Lock-free; safe off the loop goroutine.
func (inst *Instance) IncidentViews() []IncidentView {
	snap := inst.incidentsSnap.Load()
	if snap == nil {
		return nil
	}

	return *snap
}

// refreshIncidentsSnap rebuilds the copy-on-write incident projection after a
// mutation, ordered by first raise (then id, for a deterministic tie-break).
// Loop goroutine only — the single writer, like tracksSnap.
func (inst *Instance) refreshIncidentsSnap() {
	views := make([]IncidentView, 0, len(inst.incidents))

	for _, inc := range inst.incidents {
		views = append(views, IncidentView{
			FirstAt:    inc.firstAt,
			LastAt:     inc.lastAt,
			RetryAt:    inc.retryAt,
			ID:         inc.id,
			NodeID:     inc.nodeID,
			NodeName:   inc.nodeName,
			Cause:      inc.cause,
			CauseClass: inc.causeClass,
			State:      inc.state.String(),
			Data:       inc.data,
			Attempts:   inc.attempts,
		})
	}

	slices.SortFunc(views, func(a, b IncidentView) int {
		if c := a.FirstAt.Compare(b.FirstAt); c != 0 {
			return c
		}

		return strings.Compare(a.ID, b.ID)
	})

	inst.incidentsSnap.Store(&views)
}

// OpenIncidents reports the number of incidents still needing a continuation —
// a retry, a resolution, or an operator's give-up. Lock-free; safe off the
// loop goroutine. It counts the views, so whoever reads a count above zero finds
// the incident among them.
func (inst *Instance) OpenIncidents() int {
	n := 0
	views := inst.IncidentViews()

	for i := range views {
		if st, ok := incidentStateFromName[views[i].State]; ok && st.open() {
			n++
		}
	}

	return n
}

// openIncidents counts incidents still needing a continuation. Loop goroutine
// only.
func (inst *Instance) openIncidents() int {
	n := 0

	for _, inc := range inst.incidents {
		if inc.state.open() {
			n++
		}
	}

	return n
}

// openIncidentAt finds the open incident for a node+scope, if any — a repeated
// failure of the same failure point re-arms its incident rather than opening a
// second one (ADR-036, §2.1). Loop goroutine only.
func (inst *Instance) openIncidentAt(
	nodeID string,
	path scope.DataPath,
	seg string,
) *incident {
	for _, inc := range inst.incidents {
		if inc.state.open() && inc.nodeID == nodeID &&
			inc.scopePath == path && inc.scopeSeg == seg {
			return inc
		}
	}

	return nil
}

// causeClassOf extracts the errs class of a failure for the incident record and
// its fact; an untyped error has none.
func causeClassOf(err error) string {
	var ae *errs.ApplicationError
	if errors.As(err, &ae) && len(ae.Classes) > 0 {
		return ae.Classes[len(ae.Classes)-1]
	}

	return ""
}

// isInvariantFailure reports whether the failure denies the engine's own state
// (errs.BrokenInvariant). Such a failure keeps the fatal path: an incident
// asserts "the world outside misbehaved, the engine's state is sound", and
// retrying against corrupt state compounds it (ADR-036, §2.1).
func isInvariantFailure(err error) bool {
	return HasClass(err, errs.BrokenInvariant)
}

// isModeledErrorEnd reports whether the failure is an Error End Event's own
// throw — the model's explicit verdict, not a defect. It keeps the fatal path
// (ADR-036, §2.1): the extract's end-events clause says an Error End Event fails
// the instance, and turning the author's modeled outcome into an operator
// ticket would invert its intent.
func isModeledErrorEnd(t *track) bool {
	if _, isEnd := t.currentStep().node.(*events.EndEvent); !isEnd {
		return false
	}

	var be *events.BpmnError

	return errors.As(t.lastErr, &be)
}

// raiseIncident turns a failed track into an incident (ADR-036, §2.2): the track
// ends in TrackIncident, and the instance-level record opens — or, for a
// repeated failure of the same node+scope, re-arms with the new cause. The raise
// is the failure's single handling point (ADR-022, §2.1), so the one Error log
// record lives here. Called only from the loop goroutine.
func (ls *loopState) raiseIncident(ctx context.Context, t *track) {
	step := t.currentStep()
	node := step.node
	now := ls.inst.now()
	cause := fmt.Sprintf("%v", t.lastErr)

	inc := ls.incidentToRearm(t)

	// a failed track leaves its count to the incident as the pin. The incident may
	// have one already, from another token that failed at the same node.
	pinned := inc != nil && !inc.attempting

	if inc == nil {
		inc = &incident{
			id:        foundation.GenerateID(),
			nodeID:    node.ID(),
			nodeName:  node.Name(),
			scopePath: t.scopePath,
			scopeSeg:  t.scopeSeg,
			firstAt:   now,
			state:     incidentOpen,
		}
		ls.inst.incidents[inc.id] = inc
	}

	inc.node = node
	inc.trackID = t.ID()
	inc.prev = append(inc.prev[:0], t.prev...)
	inc.cause = cause
	inc.causeClass = causeClassOf(t.lastErr)
	inc.attempts++
	inc.lastAt = now
	inc.state = incidentOpen
	inc.attempting = false
	inc.data = ls.snapshotIncidentScope(ctx, t)

	if pinned {
		ls.decScopePinned(ctx, t.scopePath)
	}

	t.updateState(TrackIncident)
	ls.scheduleIncidentRetry(inc, t.lastErr)
	ls.inst.refreshIncidentsSnap()
	ls.rearmIncidentRetryTimer()

	ls.inst.Logger().Error("incident raised",
		observability.AttrInstanceID, ls.inst.ID(),
		observability.AttrNodeID, inc.nodeID,
		observability.AttrNodeName, inc.nodeName,
		observability.AttrIncidentID, inc.id,
		observability.AttrAttempts, inc.attempts,
		observability.AttrError, inc.cause)

	details := map[string]string{
		observability.AttrAction:     "raised",
		observability.AttrIncidentID: inc.id,
		observability.AttrError:      inc.cause,
	}
	if inc.causeClass != "" {
		details["cause_class"] = inc.causeClass
	}

	ls.inst.report(observability.Fact{
		Kind:     observability.KindFault,
		Phase:    observability.PhaseIncident,
		NodeID:   inc.nodeID,
		NodeName: inc.nodeName,
		Details:  details,
	})
}

// incidentToRearm returns the open incident that a failure of the track goes on with, or
// nil. Two handlers of one activity, in two compensations at once, share the node and the
// scope, but each holds its own sweep, so a handler goes on with its own incident only.
func (ls *loopState) incidentToRearm(t *track) *incident {
	if _, handler := ls.sweeps[t.ID()]; !handler {
		return ls.inst.openIncidentAt(
			t.currentStep().node.ID(), t.scopePath, t.scopeSeg)
	}

	for _, inc := range ls.inst.incidents {
		if inc.state.open() && inc.trackID == t.ID() {
			return inc
		}
	}

	return nil
}

// incidentStateFromName is String()'s inverse, for restore.
var incidentStateFromName = func() map[string]incidentState {
	m := make(map[string]incidentState, len(incidentStateNames))
	for st, n := range incidentStateNames {
		m[n] = incidentState(st)
	}

	return m
}()

// incidentRecords serializes the incident table for the checkpoint (ADR-036,
// §2.5) — open AND closed, ordered by first raise (then id): a dead-lettered
// incident's record is the durable dead letter. Loop goroutine only.
func (inst *Instance) incidentRecords() []checkpoint.IncidentRecord {
	if len(inst.incidents) == 0 {
		return nil
	}

	out := make([]checkpoint.IncidentRecord, 0, len(inst.incidents))

	for _, inc := range inst.incidents {
		var retryAt *time.Time
		if !inc.retryAt.IsZero() {
			at := inc.retryAt
			retryAt = &at
		}

		out = append(out, checkpoint.IncidentRecord{
			FirstAt:    inc.firstAt,
			LastAt:     inc.lastAt,
			RetryAt:    retryAt,
			ID:         inc.id,
			NodeID:     inc.nodeID,
			NodeName:   inc.nodeName,
			TrackID:    inc.trackID,
			ScopePath:  string(inc.scopePath),
			ScopeSeg:   inc.scopeSeg,
			Cause:      inc.cause,
			CauseClass: inc.causeClass,
			State:      inc.state.String(),
			Prev:       inc.prev,
			Data:       inc.data,
			Attempts:   inc.attempts,
			ScopeGone:  inc.scopeGone,
			Trailing:   inst.trailingOf(inc).ids(),
		})
	}

	slices.SortFunc(out, func(a, b checkpoint.IncidentRecord) int {
		if c := a.FirstAt.Compare(b.FirstAt); c != 0 {
			return c
		}

		return strings.Compare(a.ID, b.ID)
	})

	return out
}

// restoreIncidents rebuilds the incident table from a checkpoint document. An
// unknown state name is a corrupt document — loud and per-instance, per
// ADR-033, §2.5.
func (inst *Instance) restoreIncidents(doc *checkpoint.Document) error {
	for i := range doc.Incidents {
		rec := &doc.Incidents[i]

		st, ok := incidentStateFromName[rec.State]
		if !ok {
			return errs.New(
				errs.M("restoreIncidents: unknown incident state %q (id %q)",
					rec.State, rec.ID),
				errs.C(errorClass, errs.InvalidState))
		}

		var retryAt time.Time
		if rec.RetryAt != nil {
			retryAt = *rec.RetryAt
		}

		inst.incidents[rec.ID] = &incident{
			firstAt:    rec.FirstAt,
			lastAt:     rec.LastAt,
			retryAt:    retryAt,
			id:         rec.ID,
			nodeID:     rec.NodeID,
			nodeName:   rec.NodeName,
			trackID:    rec.TrackID,
			scopePath:  scope.DataPath(rec.ScopePath),
			scopeSeg:   rec.ScopeSeg,
			cause:      rec.Cause,
			causeClass: rec.CauseClass,
			prev:       rec.Prev,
			data:       rec.Data,
			attempts:   rec.Attempts,
			state:      st,
			scopeGone:  rec.ScopeGone,
			trailing:   newTrailingJoins(rec.Trailing),
		}
	}

	if len(doc.Incidents) > 0 {
		inst.refreshIncidentsSnap()
	}

	return nil
}

// IncidentOp enumerates the operator's incident operations (ADR-036, §2.6),
// submitted through SubmitIncidentOp and applied on the loop.
type IncidentOp uint8

const (
	// IncidentRetry re-enters the failed node now, regardless of the policy's
	// remaining budget.
	IncidentRetry IncidentOp = iota
	// IncidentResolve closes the incident as handled-outside-the-engine: the
	// continuation spawns from the node's outgoing flows without re-executing
	// it — the operator asserts the work's effect exists.
	IncidentResolve
	// IncidentDrop closes the incident as dead-lettered; the record is the
	// durable dead letter, and the instance waits for the operator's next act
	// (it never completes normally past a dead letter).
	IncidentDrop
)

// incidentRequest is one operator operation crossing into the loop.
type incidentRequest struct {
	resp chan error
	id   string
	op   IncidentOp
}

// SubmitIncidentOp submits an operator incident operation to the instance's
// loop and waits for its verdict. The boolean reports DELIVERY: false means
// the loop has exited (an incident park or a dehydration) and the engine must
// rebuild the instance from its checkpoint before re-submitting — the same
// not-lost-to-the-race contract as the wake path.
func (inst *Instance) SubmitIncidentOp(
	ctx context.Context,
	op IncidentOp,
	incidentID string,
) (bool, error) {
	req := incidentRequest{op: op, id: incidentID, resp: make(chan error, 1)}

	select {
	case inst.incidentReq <- req:

	case <-inst.loopDone:
		return false, nil

	case <-ctx.Done():
		return false, ctx.Err()
	}

	select {
	case err := <-req.resp:
		return true, err

	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// handleIncidentRequest applies one operator operation on the loop goroutine:
// validation names the incident, and every op persists under the incident
// checkpoint transition.
func (ls *loopState) handleIncidentRequest(
	ctx context.Context,
	req incidentRequest,
) {
	if err := ls.inst.LossErr(); err != nil {
		req.resp <- err

		return
	}

	inc, ok := ls.inst.incidents[req.id]
	if !ok {
		req.resp <- errs.New(
			errs.M("incident %q isn't found", req.id),
			errs.C(errorClass, errs.ObjectNotFound))

		return
	}

	if !inc.state.open() {
		req.resp <- errs.New(
			errs.M("incident %q is already closed (%s)", req.id, inc.state),
			errs.C(errorClass, errs.InvalidState))

		return
	}

	// every operation would act on a step that is being executed (ADR-036, §2.3)
	if inc.attempting {
		req.resp <- errs.New(
			errs.M("incident %q takes no operation while its retry runs", req.id),
			errs.C(errorClass, errs.InvalidState))

		return
	}

	var err error

	switch req.op {
	case IncidentRetry:
		ls.retryIncident(ctx, inc)

	case IncidentResolve:
		err = ls.resolveIncident(ctx, inc)

	case IncidentDrop:
		ls.dropIncident(inc)
	}

	// a resolved handler may have been the last that an abort waits for, and no event of a
	// track follows
	ls.finishAborts(ctx)

	ls.inst.refreshIncidentsSnap()
	ls.rearmIncidentRetryTimer()
	ls.maybeCheckpoint(ctx, evIncident)
	ls.confirmOwner(ctx)

	// the save may have found that the operation belongs to another engine
	if lost := ls.inst.LossErr(); lost != nil {
		err = lost
	}

	req.resp <- err
}

// resolveIncident closes the incident as handled outside the engine (ADR-036,
// §2.6): the continuation spawns from the node's OUTGOING flows — the node is
// deemed complete with the scope's current data, never re-executed. The
// spawned continuation's own live count stands in for the incident's scope
// pin. Loop goroutine only.
func (ls *loopState) resolveIncident(
	ctx context.Context,
	inc *incident,
) error {
	node, ok := ls.incidentNode(inc)
	if !ok {
		return errs.New(
			errs.M("resolve: node %q isn't in the process snapshot",
				inc.nodeID),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	ls.closeIncident(inc, incidentResolved,
		map[string]string{"resolution": "operator"})

	// the node is deemed complete: its attempt's armed watches go, and its
	// recorded position clears.
	ls.disarmBoundaries(inc.trackID)
	ls.dropPosition(inc.trackID)

	for _, s := range succsOf(node.Outgoing()) {
		nt, err := newTrack(s.node, ls.inst, nil)
		if err != nil {
			// mirror spawnForks: a continuation that can't be built is a
			// genuine instance fault.
			ls.inst.fail(err)
			ls.stopAll()

			return nil
		}

		nt.scopePath = inc.scopePath
		nt.scopeSeg = inc.scopeSeg
		nt.prev = append(append([]string{}, inc.prev...), inc.trackID)
		nt.steps[0].inFlow = s.inFlow
		nt.trailing = ls.inst.trailingOf(inc)

		ls.inst.trackCount.Add(1)
		ls.spawn(ctx, nt)
	}

	// a compensation handler has no outgoing flow: its sweep goes on instead (ADR-026,
	// §2.11)
	ls.endHandler(ctx, inc.trackID, observability.PhaseCompensated)

	// released AFTER the continuations counted in, so the scope never drains
	// in between.
	ls.releasePin(ctx, inc)

	return nil
}

// dropIncident closes the incident as dead-lettered (ADR-036, §2.5 and §2.6). The
// scope pin is deliberately KEPT: the node's token died unconsumed, so the
// process must never settle Completed past a dead letter — the instance stays
// alive (parked, Active) until the operator's next act, a Cancel or a
// compensation. The failed token keeps its position too: nobody has decided that it
// goes nowhere, so a join further on waits for it (ADR-005, §2.10). Loop goroutine only.
func (ls *loopState) dropIncident(inc *incident) {
	ls.closeIncident(inc, incidentDeadLettered, nil)

	ls.disarmBoundaries(inc.trackID)
}

// closeIncidentsOvertaken closes the open incident of a host an interrupting
// boundary just canceled (ADR-036, §2.4): the model made the operator's
// decision. The pin releases — the boundary's exception-flow track, spawned in
// the same scope, stands in. Loop goroutine only.
func (ls *loopState) closeIncidentsOvertaken(
	ctx context.Context,
	hostTrackID string,
) {
	ls.overtakeIncidents(ctx, func(inc *incident) bool {
		return inc.trackID == hostTrackID
	})
}

// overtakeIncidents closes the open incidents that match, and releases their pins.
// Loop goroutine only.
func (ls *loopState) overtakeIncidents(
	ctx context.Context, match func(*incident) bool,
) {
	overtaken := false

	for _, inc := range ls.inst.incidents {
		if !inc.state.open() || !match(inc) {
			continue
		}

		overtaken = true

		ls.closeIncident(inc, incidentOvertaken, nil)
		ls.disarmBoundaries(inc.trackID)
		ls.dropPosition(inc.trackID)
		// a boundary event of a compensation handler has ended it
		ls.endHandler(ctx, inc.trackID, observability.PhaseTerminated)
		ls.releasePin(ctx, inc)
	}

	if overtaken {
		ls.rearmIncidentRetryTimer()
	}
}

// closeIncident flips one open incident to a closed state, emitting its fact.
// The record stays — closing never removes it (a dead-lettered record IS the
// dead letter). Loop goroutine only.
func (ls *loopState) closeIncident(
	inc *incident,
	to incidentState,
	extraDetails map[string]string,
) {
	inc.state = to
	inc.retryAt = time.Time{}
	inc.lastAt = ls.inst.now()
	ls.inst.refreshIncidentsSnap()

	details := map[string]string{
		observability.AttrAction:     to.String(),
		observability.AttrIncidentID: inc.id,
	}
	for k, v := range extraDetails {
		details[k] = v
	}

	ls.inst.report(observability.Fact{
		Kind:     observability.KindFault,
		Phase:    observability.PhaseIncident,
		NodeID:   inc.nodeID,
		NodeName: inc.nodeName,
		Details:  details,
	})
}

// deadLetters counts the dead-lettered incidents — the reason a settled
// instance parks instead of completing (dropIncident). Loop goroutine only.
func (inst *Instance) deadLetters() int {
	n := 0

	for _, inc := range inst.incidents {
		if inc.state == incidentDeadLettered {
			n++
		}
	}

	return n
}

// incidentNode resolves the incident's failing node: the reference captured
// at raise while resident, or a recursive lookup after a restore (cached
// back). Loop goroutine only.
func (ls *loopState) incidentNode(inc *incident) (flow.Node, bool) {
	if inc.node != nil {
		return inc.node, true
	}

	if n, ok := ls.inst.nodeByID(inc.nodeID); ok {
		inc.node = n

		return n, true
	}

	return nil, false
}

// nodeByID finds a node anywhere in the instance's graph — the snapshot's
// top-level map first, then recursively through every container (a
// sub-process's inner nodes are not in that map; the incident machinery is
// the first consumer that must reach them by id).
func (inst *Instance) nodeByID(id string) (flow.Node, bool) {
	if n, ok := inst.s.Nodes[id]; ok {
		return n, true
	}

	for _, n := range inst.s.Nodes {
		if found, ok := nodeInContainers(n, id); ok {
			return found, true
		}
	}

	return nil, false
}

// nodeInContainers descends into n's inner nodes, if it has any, looking for
// id.
func nodeInContainers(n flow.Node, id string) (flow.Node, bool) {
	c, ok := n.(interface{ Nodes() []flow.Node })
	if !ok {
		return nil, false
	}

	for _, inner := range c.Nodes() {
		if inner.ID() == id {
			return inner, true
		}

		if found, ok := nodeInContainers(inner, id); ok {
			return found, true
		}
	}

	return nil, false
}

// incidentPolicyCarrier is the capability a node or the engine runtime offers
// to drive automatic incident retries (ADR-036, §2.3). Read by assertion so
// neither the flow.Node nor the renv.EngineRuntime contract grows a method.
type incidentPolicyCarrier interface {
	IncidentRetryPolicy() tasks.RetryPolicy
}

// resolveIncidentRetryPolicy resolves the retry policy for a failing node:
// per-activity first, engine-wide second, nil — no automatic retry, the
// conservative default — last.
func (ls *loopState) resolveIncidentRetryPolicy(
	node flow.Node,
) tasks.RetryPolicy {
	if a, ok := node.(incidentPolicyCarrier); ok {
		if p := a.IncidentRetryPolicy(); p != nil {
			return p
		}
	}

	if r, ok := ls.inst.EngineRuntime.(incidentPolicyCarrier); ok {
		return r.IncidentRetryPolicy()
	}

	return nil
}

// scheduleIncidentRetry consults the policy for a just-raised incident
// (ADR-036, §2.3): a positive verdict flips it to retry-scheduled with its
// deadline and announces it; otherwise the incident stays open for the
// operator. Loop goroutine only.
//
// Here and at every other incident the order is: change, publish, report. A
// host that reacts to the fact reads the list the fact is about.
func (ls *loopState) scheduleIncidentRetry(inc *incident, cause error) {
	node, ok := ls.incidentNode(inc)
	if !ok {
		return
	}

	p := ls.resolveIncidentRetryPolicy(node)
	if p == nil {
		return
	}

	backoff, retry := p.Retry(inc.attempts, cause)
	if !retry {
		return
	}

	inc.state = incidentRetryScheduled
	inc.retryAt = ls.inst.now().Add(backoff)

	ls.inst.refreshIncidentsSnap()
	ls.inst.report(observability.Fact{
		Kind:     observability.KindFault,
		Phase:    observability.PhaseIncident,
		NodeID:   inc.nodeID,
		NodeName: inc.nodeName,
		Details: map[string]string{
			observability.AttrAction:     "retry-scheduled",
			observability.AttrIncidentID: inc.id,
			"retry_at":                   inc.retryAt.Format(time.RFC3339Nano),
		},
	})
}

// rearmIncidentRetryTimer points the loop's single retry channel at the
// earliest pending deadline — one Clock.After per instance, never one per
// retry. A nil channel blocks its select case. Loop goroutine only.
func (ls *loopState) rearmIncidentRetryTimer() {
	var earliest time.Time

	for _, inc := range ls.inst.incidents {
		if inc.state == incidentRetryScheduled &&
			(earliest.IsZero() || inc.retryAt.Before(earliest)) {
			earliest = inc.retryAt
		}
	}

	if earliest.IsZero() {
		ls.retryC = nil

		return
	}

	ls.retryC = clock.At(ls.inst.Clock(), earliest)
}

// pendingRetries counts the scheduled automatic retries — the reason the loop
// stays resident at active == 0 instead of parking. Loop goroutine only.
func (ls *loopState) pendingRetries() int {
	n := 0

	for _, inc := range ls.inst.incidents {
		if inc.state == incidentRetryScheduled {
			n++
		}
	}

	return n
}

// awaitsRetry reports whether a scheduled retry keeps the loop alive. A
// stopping instance doesn't wait for one: a retry would run work that has been
// canceled, and the cancel would last until the retry is due.
func (ls *loopState) awaitsRetry() bool {
	return !ls.stopping && ls.pendingRetries() > 0
}

// applyDueIncidentRetries fires every scheduled retry whose deadline passed,
// then re-arms the timer. Loop goroutine only.
func (ls *loopState) applyDueIncidentRetries(ctx context.Context) {
	now := ls.inst.now()

	for _, inc := range ls.inst.incidents {
		if inc.state == incidentRetryScheduled && !inc.retryAt.After(now) {
			ls.retryIncident(ctx, inc)
		}
	}

	ls.inst.refreshIncidentsSnap()
	ls.rearmIncidentRetryTimer()
}

// retryIncident is the respawn (ADR-036, §2.2 and §2.3): a fresh track
// re-enters the failed node, bound by the incident RECORD — scope path,
// segment, lineage — so it works identically after a restore, where the failed
// track object no longer exists. The armed boundary watches transfer to the
// new attempt instead of re-arming (ADR-036, §2.4: failing repeatedly must not
// reset an SLA clock). Loop goroutine only.
func (ls *loopState) retryIncident(ctx context.Context, inc *incident) {
	node, ok := ls.incidentNode(inc)
	if !ok {
		ls.inst.Logger().Error("incident retry: node not in snapshot",
			observability.AttrInstanceID, ls.inst.ID(),
			observability.AttrNodeID, inc.nodeID,
			observability.AttrIncidentID, inc.id)

		inc.state = incidentOpen
		inc.retryAt = time.Time{}

		return
	}

	nt, err := newTrack(node, ls.inst, nil)
	if err != nil {
		ls.inst.Logger().Error("incident retry: track build failed",
			observability.AttrInstanceID, ls.inst.ID(),
			observability.AttrNodeID, inc.nodeID,
			observability.AttrIncidentID, inc.id,
			observability.AttrError, err.Error())

		inc.state = incidentOpen
		inc.retryAt = time.Time{}

		return
	}

	nt.scopePath = inc.scopePath
	nt.scopeSeg = inc.scopeSeg
	nt.prev = append(append([]string{}, inc.prev...), inc.trackID)
	nt.skipInitialArm = true
	// a node that has failed at a join is past its synchronization: its token is the
	// survivor, and the others are consumed. A second arrival would wait for ever.
	nt.steps[0].joined = isJoin(node)
	nt.trailing = ls.inst.trailingOf(inc)

	ls.transferWatches(inc.trackID, nt)
	ls.moveHandler(inc.trackID, nt)

	prevTrackID := inc.trackID
	inc.trackID = nt.ID()
	inc.state = incidentOpen
	inc.retryAt = time.Time{}

	ls.inst.refreshIncidentsSnap()
	ls.inst.report(observability.Fact{
		Kind:     observability.KindFault,
		Phase:    observability.PhaseIncident,
		NodeID:   inc.nodeID,
		NodeName: inc.nodeName,
		Details: map[string]string{
			observability.AttrAction:      "retried",
			observability.AttrIncidentID:  inc.id,
			observability.AttrTrackID:     inc.trackID,
			observability.AttrPrevTrackID: prevTrackID,
		},
	})

	ls.inst.trackCount.Add(1)
	ls.spawn(ctx, nt)
	ls.dropPosition(prevTrackID)

	// the retry attempt takes over the incident's single scope pin: released
	// only AFTER the spawn counted the new track in, so the scope never
	// drains — and completes — in between (the MI per-instance scope would
	// otherwise close under the retry).
	ls.releasePin(ctx, inc)
	inc.attempting = true
}

// releasePin gives up the count by which inc keeps its scope open. While a retry
// runs there is none: the track of the attempt has its own. Loop goroutine only.
func (ls *loopState) releasePin(ctx context.Context, inc *incident) {
	if !inc.attempting {
		ls.decScopePinned(ctx, inc.scopePath)
	}
}

// transferWatches re-keys the armed boundary watches from the failed attempt
// to its retry (ADR-036, §2.4): the watches — and a timer boundary's running
// deadline — carry over, they are never rebuilt. Loop goroutine only.
func (ls *loopState) transferWatches(oldTrackID string, nt *track) {
	ws, ok := ls.watchers[oldTrackID]
	if !ok {
		return
	}

	delete(ls.watchers, oldTrackID)

	for _, w := range ws {
		w.formerHosts = append(w.formerHosts, oldTrackID)
		w.host = nt
	}

	ls.watchers[nt.ID()] = ws

	if ls.inst.waitHolders != nil {
		ls.inst.waitHolders.MoveWaits(ls.inst.ID(), oldTrackID, nt.ID())
	}
}

// awaitsArm reports whether an instance that has nothing but incidents must stay in
// memory, because something is armed that only this loop can receive. The arms over
// an incident stay armed (ADR-036, §2.4).
func (ls *loopState) awaitsArm() bool {
	if ls.stopping ||
		(ls.inst.openIncidents() == 0 && ls.inst.deadLetters() == 0) {
		return false
	}

	// the record leaves the incident of a compensation handler out, and a restart would
	// run the handler again before anybody has decided (ADR-033, §2.10)
	if len(ls.sweeps) > 0 {
		return true
	}

	for id := range ls.watchers {
		if !ls.boundariesHeld(id) {
			return true
		}
	}

	return ls.handlersArmed()
}

// adoptRestoredIncidents brings back what guards the node of an open incident: its
// position and its armed boundaries (ADR-036, §2.4). A dead letter has its position
// only, for the joins that wait for it (ADR-005, §2.10). The track that failed ended
// long ago, so it returns as a record without a goroutine. Loop goroutine only.
func (ls *loopState) adoptRestoredIncidents(ctx context.Context) error {
	for _, inc := range ls.inst.incidents {
		if !inc.state.open() && inc.state != incidentDeadLettered {
			continue
		}

		if _, ok := ls.scopes[inc.scopePath]; !ok && inc.scopePath != ls.inst.sc.root {
			inc.scopeGone = true
		}

		if inc.scopeGone {
			continue
		}

		// a track of this engine run that has just failed still has its arms
		if _, known := ls.inst.tracks[inc.trackID]; known {
			continue
		}

		node, ok := ls.incidentNode(inc)
		if !ok {
			ls.inst.Logger().Error("the node of an incident isn't in the process",
				observability.AttrInstanceID, ls.inst.ID(),
				observability.AttrNodeID, inc.nodeID,
				observability.AttrIncidentID, inc.id)

			continue
		}

		be, err := foundation.NewBaseElement(foundation.WithID(inc.trackID))
		if err != nil {
			return errs.New(
				errs.M("couldn't restore the failed track of incident %q", inc.id),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		t := &track{
			BaseElement: *be,
			prev:        append([]string{}, inc.prev...),
			steps:       []*stepInfo{{node: node, state: StepFailed}},
			state:       TrackIncident,
			instance:    ls.inst,
			scopePath:   inc.scopePath,
			scopeID:     ls.runIDOf(inc.scopePath),
			scopeSeg:    inc.scopeSeg,
			parkCh:      make(chan struct{}, 1),
			dehydrateCh: make(chan struct{}),
			evtCh:       make(chan flow.EventDefinition, eventBufferDepth),
			trailing:    inc.trailing,
		}

		ls.inst.tracks[t.ID()] = t
		ls.position[t.ID()] = node
		if inc.state.open() {
			ls.armBoundaries(ctx, t, node)
		}
	}

	return nil
}

// closeIncidentsOnProgress closes an open incident whose current attempt just
// moved PAST the incident's node — the retry succeeded (ADR-036, §2.3). No
// scope pin releases here: the retry already took the pin over as its own
// live count, which the attempt's eventual normal end releases. Loop
// goroutine only.
func (ls *loopState) closeIncidentsOnProgress(t *track) {
	for _, inc := range ls.inst.incidents {
		if !inc.state.open() || inc.trackID != t.ID() {
			continue
		}

		inc.state = incidentResolved
		inc.retryAt = time.Time{}
		inc.lastAt = ls.inst.now()

		ls.inst.refreshIncidentsSnap()

		ls.inst.report(observability.Fact{
			Kind:     observability.KindFault,
			Phase:    observability.PhaseIncident,
			NodeID:   inc.nodeID,
			NodeName: inc.nodeName,
			Details: map[string]string{
				observability.AttrAction:     "resolved",
				observability.AttrIncidentID: inc.id,
				"resolution":                 "retry",
			},
		})
	}

	ls.inst.refreshIncidentsSnap()
	ls.rearmIncidentRetryTimer()
}

// closeIncidentsAtTheEnd does the same for an attempt whose step has no outgoing
// flow: it succeeds without a move. A canceled track hasn't succeeded. Loop
// goroutine only.
func (ls *loopState) closeIncidentsAtTheEnd(t *track) {
	if t.inState(TrackEnded) {
		ls.closeIncidentsOnProgress(t)
	}
}

// snapshotIncidentScope captures the failure-time data snapshot (ADR-036,
// §2.1): value-copies of every variable visible from the failing node's scope
// (SnapshotAt — the same walk-up surface the compensation ledger freezes),
// encoded with the checkpoint's scope codec. A capture failure must not mask
// the incident itself: it logs once at Warn and the incident rises without a
// snapshot. Loop goroutine only.
func (ls *loopState) snapshotIncidentScope(
	ctx context.Context,
	t *track,
) json.RawMessage {
	dd, err := ls.inst.sc.plane.SnapshotAt(t.scopePath)
	if err == nil {
		var raw json.RawMessage
		if raw, err = checkpoint.EncodeData(
			ctx, string(t.scopePath), dd); err == nil {
			return raw
		}
	}

	ls.inst.Logger().Warn("incident data snapshot failed",
		observability.AttrInstanceID, ls.inst.ID(),
		observability.AttrScopePath, string(t.scopePath),
		observability.AttrError, err.Error())

	return nil
}
