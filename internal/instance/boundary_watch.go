package instance

import (
	"context"
	"errors"
	"time"

	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub/waiters"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// boundaryWatch is the hub-facing processor for one interrupting boundary event
// guarding a running activity. It is a loop-owned catch subscription over the
// host activity's execution window — not a node a token flows into. On a fire it
// does NOT touch instance state: it emits evBoundary to the per-instance loop
// (the boundary peer of track.ProcessEvent), which arbitrates the
// completion-vs-fire race and applies the interruption on its single-writer
// goroutine (SRD-029 FR-5/FR-8).
type boundaryWatch struct {
	host     *track
	boundary flow.BoundaryEvent
	def      flow.EventDefinition
	// deadline/cycles pin a TIMER boundary's firing plan (SRD-071 FR-9a).
	// Written once at arm — either resolved from the definition, or taken
	// from the checkpoint when the arm follows a restore — and read by the
	// capture (on the loop) and by the waiter through TimerDeadlineHint.
	// Zero for every non-timer boundary.
	deadline time.Time
	cycles   int
	// defIndex is this definition's position within its boundary event — the
	// half of the watch's durable identity that a model rebuild reproduces
	// (see boundaryKey).
	defIndex int
	// loopOwned marks a watch with no hub registration — a Conditional
	// boundary (SRD-048 FR-15): its trigger source is the instance's own
	// commits, so it is armed as a condWatch in the loop's conditional
	// registry instead. It still lives in ls.watchers so armedFor and the
	// disarm lifecycle govern it, but disarm skips the hub unregister.
	loopOwned bool
	// due marks a RESTORED arm whose recorded deadline has already passed:
	// the boundary fired while the instance was away. Nothing is armed for it
	// and nothing is held — the fire is simply run, below.
	due bool
	// held marks an arm the engine can wake a RELEASED instance for (SRD-071
	// FR-9a). Its host track may only dehydrate when every boundary guarding
	// it is held — a boundary is not a track, so nothing else in the release
	// decision would ever see it, and an unheld one would simply never fire
	// again.
	held bool
	// hinted marks the plan as RESTORED rather than freshly resolved, so the
	// waiter pins it instead of re-evaluating. Without this a duration-based
	// boundary — "escalate 24h from now" — would silently restart its clock
	// on every rebuild, which is the trap SRD-070 §4.2 closed for a track's
	// own timer and FR-9a closes here.
	hinted bool
}

// TimerDeadlineHint implements waiters.DeadlineHinter for a boundary arm: a
// RESTORED watch pins its recorded deadline; a freshly armed one hints nothing
// and the waiter evaluates the definition as usual. The eDef argument is
// ignored — a watch carries exactly one definition, and its identity is already
// the key the hub resolved to reach this processor.
func (w *boundaryWatch) TimerDeadlineHint(string) (time.Time, int, bool) {
	if !w.hinted {
		return time.Time{}, 0, false
	}

	return w.deadline, w.cycles, true
}

// boundaryKey identifies one armed boundary across a checkpoint round trip.
// The host track and the boundary node are not enough on their own: one
// boundary may carry several definitions, each armed as its own watch — hence
// the definition's INDEX within its boundary.
//
// The index, and not the definition's id: ids are minted per model build, so
// two engines constructing the same process from the same code hold different
// ones, and a recovering engine would never match a recorded id. Node ids are
// the operator's contract to pin (ADR-033, §2.8, deployment parity); definition
// ids are not, and keying on them would silently drop the deadline of any
// model whose author did not hand-pin them. Definition ORDER within a boundary
// is model order — the same on both engines by construction.
type boundaryKey struct {
	trackID    string
	boundaryID string
	defIndex   int
}

func (w *boundaryWatch) key() boundaryKey {
	return boundaryKey{
		trackID:    w.host.ID(),
		boundaryID: w.boundary.ID(),
		defIndex:   w.defIndex,
	}
}

// ID returns the watch's hub identity, unique per (host track, boundary,
// definition) so two boundaries on one activity — or one boundary's two
// definitions — register as distinct subscribers (eventproc.EventProcessor).
func (w *boundaryWatch) ID() string {
	return "boundary-watch:" + w.host.ID() + ":" +
		w.boundary.ID() + ":" + w.def.ID()
}

// ProcessEvent is called by a Timer/Signal producer on its OWN goroutine when the
// boundary's event fires. It hands the fire to the per-instance loop as evBoundary
// (carrying the guarded host track and the fired boundary node) and returns once
// enqueued, not once applied — the loop owns the interruption (eventproc.EventProcessor).
func (w *boundaryWatch) ProcessEvent(
	_ context.Context,
	eDef flow.EventDefinition,
) error {
	w.host.instance.emit(trackEvent{
		kind:  evBoundary,
		track: w.host,
		node:  w.boundary,
		eDef:  eDef,
	})

	return nil
}

// planBoundary fixes a timer boundary's firing plan at arm time (SRD-071
// FR-9a), preferring the RECORDED plan when this arm follows a restore.
//
// A recorded plan is consumed on use: the boundary it belongs to is being
// re-armed exactly once, at the position the checkpoint captured. If the same
// activity is entered again later — a loop, a retry — that is a genuinely new
// window and its deadline is resolved afresh, which is what BPMN means by
// entering an activity.
//
// A definition that resolves to nothing (a non-timer boundary, or a timer whose
// expression cannot be evaluated yet) leaves the plan zero and hints nothing;
// the waiter then behaves exactly as it did before this existed.
func (ls *loopState) planBoundary(w *boundaryWatch) {
	if rec, ok := ls.inst.takeBoundaryPlan(w.key()); ok {
		w.deadline, w.cycles, w.hinted = rec.Deadline, rec.CyclesLeft, true

		return
	}

	if w.def.Type() != flow.TriggerTimer {
		return
	}

	deadline, cycles, err := waiters.TimerPlan(w.def, w, ls.inst)
	if err != nil {
		return
	}

	w.deadline, w.cycles = deadline, cycles
}

// holdBoundary offers one armed boundary to the engine's durable holders
// (SRD-071 FR-9a), reporting whether one took it.
//
// The hold is keyed to the HOST TRACK, like every other wait the track owns:
// waking the instance is all a boundary's holder has to do, because the
// rebuilt instance re-arms the boundary at its RECORDED deadline (M9) and an
// overdue one fires once immediately through the ordinary path. So there is no
// second delivery route into a restored instance — hydration is the whole wake.
//
// A loop-owned Conditional boundary is never holdable: its trigger is the
// instance's own data commits, so nothing outside the loop could evaluate it —
// exactly as a Conditional catch is unholdable (holdWait).
func (ls *loopState) holdBoundary(w *boundaryWatch) bool {
	inst := ls.inst
	if inst.waitHolders == nil || w.loopOwned {
		return false
	}

	switch {
	case w.def.Type() == flow.TriggerTimer:
		if w.deadline.IsZero() {
			return false
		}

		return inst.waitHolders.HoldTimer(
			inst.ID(), w.host.ID(), w.def, w.deadline, w.cycles,
			exec.WaitBoundary) == nil

	case holdableSubscriptions.Has(w.def.Type()):
		return inst.waitHolders.HoldSubscription(
			inst.ID(), w.host.ID(), w.def, inst.CorrelationKeys(),
			exec.WaitBoundary) == nil
	}

	return false
}

// releaseBoundaryHolds withdraws the engine-level holds this track's armed
// boundaries registered, if any took one.
func (ls *loopState) releaseBoundaryHolds(trackID string) {
	inst := ls.inst
	if inst.waitHolders == nil {
		return
	}

	for _, w := range ls.watchers[trackID] {
		if !w.held {
			continue
		}

		w.held = false

		inst.waitHolders.ReleaseWaits(inst.ID(), trackID)

		return
	}
}

// retakeBoundaryHolds holds the boundaries of a failed track again. They stay armed
// over its incident (ADR-036, §2.4), but the withdrawal of the track's own wait
// takes every hold of the track, theirs included.
func (ls *loopState) retakeBoundaryHolds(trackID string) {
	for _, w := range ls.watchers[trackID] {
		if w.held {
			w.held = ls.holdBoundary(w)
		}
	}
}

// boundariesHeld reports whether every boundary armed over trackID can wake a
// RELEASED instance (SRD-071 FR-9a). A track with no boundaries trivially
// qualifies; one guarded by an arm no holder took keeps its instance resident.
func (ls *loopState) boundariesHeld(trackID string) bool {
	for _, w := range ls.watchers[trackID] {
		if !w.held {
			return false
		}
	}

	return true
}

// boundaryHoster is the narrow view of an activity that carries boundary events.
// Only activities expose it; other nodes (events, gateways) do not, so a type
// assertion against it is how the loop decides whether a node needs watchers.
type boundaryHoster interface {
	BoundaryEvents() []flow.BoundaryEvent
}

// armBoundaries registers a boundaryWatch for every boundary event guarding node
// — interrupting and non-interrupting alike — once the track t has arrived on it
// (SRD-029 FR-5). Non-activity nodes carry no boundaries and are skipped. A
// registration failure can't honor the activity's declared boundary, so it faults
// the instance (fail+stopAll), mirroring spawnForks' build-failure handling.
// fireBoundary discriminates interrupting vs non-interrupting on fire. Called only
// from the loop goroutine.
func (ls *loopState) armBoundaries(
	ctx context.Context,
	t *track,
	node flow.Node,
) {
	host, ok := node.(boundaryHoster)
	if !ok || t.interrupted {
		return
	}

	// an incident-retry respawn arrives with its watches transferred from the
	// failed attempt (SRD-079 FR-6) — rebuilding them here would reset a
	// running SLA timer. One-shot: the track's later moves arm normally.
	if t.skipInitialArm {
		t.skipInitialArm = false

		return
	}

	var ws []*boundaryWatch

	for _, bev := range host.BoundaryEvents() {
		armed, ok := ls.armOne(t, node, bev)
		ws = append(ws, armed...)

		if !ok {
			// the instance is failing — armOne reported it. What was armed
			// before the failure is kept for the track's end to withdraw.
			if len(ws) > 0 {
				ls.watchers[t.ID()] = ws
			}

			return
		}
	}

	if len(ws) > 0 {
		ls.watchers[t.ID()] = ws
	}

	// Arm the conditional boundary subscriptions AFTER the watch list landed
	// in ls.watchers: an arm-time-true fire goes through fireBoundary, whose
	// armedFor guard reads that list (SRD-048 FR-9/FR-15).
	for _, w := range ws {
		if w.loopOwned && !ls.armCondBoundary(ctx, w) {
			return // evaluation failure — the instance is stopping
		}
	}

	// A boundary whose recorded deadline already passed fires NOW, for the
	// same reason and by the same route as an arm-time-true conditional: the
	// event has happened, so the token forks at the boundary with the guarded
	// track as its parent — interrupting cancels that parent, non-interrupting
	// leaves it running. Waiting for a re-armed waiter to notice a deadline
	// that is already behind us would only add a window in which the instance
	// could release again with the fire still pending (SRD-071 FR-9a).
	for _, w := range ws {
		if w.due {
			ls.fireBoundary(ctx, trackEvent{
				track: t, node: w.boundary, eDef: w.def,
			})
		}
	}
}

// armOne builds the watches for ONE boundary event's definitions, reporting
// false when a hub registration failed (the instance is then failing). Split
// out of armBoundaries to keep each within the complexity budget.
func (ls *loopState) armOne(
	t *track, node flow.Node, bev flow.BoundaryEvent,
) ([]*boundaryWatch, bool) {
	defs := bev.Definitions()
	ws := make([]*boundaryWatch, 0, len(defs))

	for di, d := range defs {
		// An Error boundary is not a waiting catch — an error is not a published
		// trigger that arrives on the hub. It is matched against the failing
		// activity in the loop's evFailed handling (matchErrorBoundary, FR-9), so
		// it is never armed as a hub waiter (SRD-029 §4.4). An Escalation
		// boundary is the same: an escalation is not a hub-published trigger but
		// climbs the throwing execution's scope chain, resolved at the throw site
		// by matchEscalationScopeChain (SRD-058 FR-2/FR-5). A Compensation
		// boundary is not even a live subscription (ADR-006, §2.3) — it becomes
		// ELIGIBLE at the activity's completion, recorded into the completion
		// ledger and resolved at throw time (SRD-059 FR-3).
		// A Cancel boundary is the same class: Cancel is a direct-resolution
		// event, not a hub-published trigger — it is a model-declared
		// Transaction exit the abort routes to via finalizeTransaction /
		// cancelBoundaryOn (ADR-028, §2.4, SRD-061 FR-6), never a hub waiter.
		if d.Type() == flow.TriggerError ||
			d.Type() == flow.TriggerEscalation ||
			d.Type() == flow.TriggerCompensation ||
			d.Type() == flow.TriggerCancel {
			continue
		}

		w := &boundaryWatch{
			host: t, boundary: bev, def: d, defIndex: di,
		}

		// Pin the firing plan BEFORE registering: the waiter reads the
		// hint while it builds (SRD-071 FR-9a).
		ls.planBoundary(w)

		// A RESTORED deadline already in the past means this boundary
		// fired while the instance was released or down. There is nothing
		// left to wait for, so it is neither registered nor held: the
		// fork simply runs, below, once the watch list is in place.
		if w.hinted && !w.deadline.After(ls.inst.now()) {
			w.due = true
			ws = append(ws, w)

			continue
		}

		// Offer the arm to the engine's durable holders. A held boundary
		// survives its instance's release; an unheld one keeps the
		// instance resident (dehydratableParked), so a declined hold
		// costs residency, never a lost deadline.
		w.held = ls.holdBoundary(w)

		// A Conditional boundary is loop-owned (SRD-048 FR-15): no hub
		// registration — its condWatch is armed below, once the watch list
		// is in ls.watchers (armedFor must see it if the arm-time
		// evaluation fires immediately).
		if d.Type() == flow.TriggerConditional {
			w.loopOwned = true
			ws = append(ws, w)

			ls.reportBoundaryPhase(w, observability.PhaseArmed)

			continue
		}

		if err := ls.inst.RegisterEvent(w, d); err != nil {
			werr := errs.New(
				errs.M("arm boundary %q on activity %q failed",
					bev.ID(), node.ID()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))

			ls.inst.fail(werr)
			ls.stopAll()

			// w isn't in ws, so nobody else gives up the hold it took
			if w.held {
				ls.inst.waitHolders.ReleaseWaits(ls.inst.ID(), t.ID())
			}

			return ws, false
		}

		ws = append(ws, w)

		// The boundary now guards the activity's execution window (SRD-041
		// §3.4).
		ls.inst.report(observability.Fact{
			Kind:     observability.KindBoundary,
			Phase:    observability.PhaseArmed,
			NodeID:   bev.ID(),
			NodeName: bev.Name(),
			Details:  map[string]string{observability.AttrEventDefinitionID: d.ID()},
		})
	}

	return ws, true
}

// reportBoundaryPhase emits one KindBoundary fact for a watch — the shared
// shape of the arm/disarm/fire reports (SRD-041 §3.4).
func (ls *loopState) reportBoundaryPhase(
	w *boundaryWatch,
	phase observability.Phase,
) {
	ls.inst.report(observability.Fact{
		Kind:     observability.KindBoundary,
		Phase:    phase,
		NodeID:   w.boundary.ID(),
		NodeName: w.boundary.Name(),
		Details:  map[string]string{observability.AttrEventDefinitionID: w.def.ID()},
	})
}

// disarmBoundaries unregisters every watch armed for track trackID and drops its
// entry — the activity's execution window has closed (the track moved off it,
// ended, or failed), so its boundaries no longer guard anything (SRD-029 FR-6).
// UnregisterEvent is idempotent, so a watch the hub already removed is a no-op.
// Called only from the loop goroutine.
func (ls *loopState) disarmBoundaries(trackID string) {
	// The arms' engine-level holds go with them (SRD-071 FR-3b applied to
	// boundaries): the guarded window has closed, so a deadline or
	// subscription standing for one of these boundaries must not outlive it —
	// a stale hold would wake a later cycle for a guard that no longer exists.
	//
	// ReleaseWaits is all-or-nothing per track, and that is correct here
	// rather than merely convenient: every path that disarms — the track left
	// the activity, ended, failed, or its scope was torn down — is a path on
	// which the track's OWN wait is over too, and already surrendered on
	// delivery. A non-interrupting boundary fire, the one case where the host
	// keeps its wait, does not disarm.
	ls.releaseBoundaryHolds(trackID)

	for _, w := range ls.watchers[trackID] {
		// A loop-owned (Conditional) watch has no hub entry — its condWatch
		// is cleared below (SRD-048 FR-15).
		if w.loopOwned {
			ls.reportBoundaryPhase(w, observability.PhaseDisarmed)

			continue
		}

		// The hub owns the waiter's lifecycle; a miss (waiter/processor already
		// gone) is the expected idempotent case, not a fault — best-effort
		// (ADR-022, §2.3(2)): log at Debug with its error and move on.
		if err := ls.inst.UnregisterEvent(w, w.def.ID()); err != nil {
			ls.inst.Logger().Debug("boundary watch disarm failed",
				observability.AttrTrackID, trackID, observability.AttrWaiterID, w.ID(),
				observability.AttrEventDefinitionID, w.def.ID(), observability.AttrError, err.Error())
		}

		// The activity's window closed — the boundary no longer guards it
		// (SRD-041 §3.4).
		ls.inst.report(observability.Fact{
			Kind:     observability.KindBoundary,
			Phase:    observability.PhaseDisarmed,
			NodeID:   w.boundary.ID(),
			NodeName: w.boundary.Name(),
			Details:  map[string]string{observability.AttrEventDefinitionID: w.def.ID()},
		})
	}

	delete(ls.watchers, trackID)
	ls.clearCondBoundaries(trackID)
}

// fireBoundary applies a boundary fire on the loop goroutine. The loop is the
// single writer, so it arbitrates the completion-vs-fire race: if the host's window
// already closed (its watchers were torn down between the watch emitting evBoundary
// and this point), the fire lost and is dropped (FR-8). Otherwise it continues the
// instance on the boundary's outgoing flow as a fresh track lineaged from the host,
// then discriminates on cancelActivity:
//
//   - interrupting: also cancel the guarded track (M2's per-track cancel) — its
//     execution is abandoned by the §3.7 checkpoint — and tear the watchers down
//     (one-shot).
//   - non-interrupting: the host runs on and the watch stays armed, so it can fire
//     again (multi-shot via the hub's retained signal waiter); it is disarmed when
//     the host completes (evMoved-off / evEnded).
//
// Called only from the loop goroutine.
func (ls *loopState) fireBoundary(ctx context.Context, ev trackEvent) {
	hostID := ev.track.ID()

	if !armedFor(ls.watchers[hostID], ev.node) {
		return // the host already completed and disarmed — the fire lost the race.
	}

	// ev.node is the boundaryWatch's own boundary (set in ProcessEvent). A
	// different node here means the fire was routed to the wrong watch — the
	// instance cannot reason about which boundary caught, so it fails rather
	// than guessing.
	be, ok := ev.node.(flow.BoundaryEvent)
	if !ok {
		ls.failInvariant("boundary fire carried a %T", ev.node)

		return
	}

	// shared interrupting budget (SRD-052 FR-6): an interrupting boundary on a
	// composite competes with the composite's Event Sub-Processes for the ONE
	// interruption its scope allows. If an event-sub already interrupted that
	// scope, this boundary fire is suppressed — the two cooperate rather than
	// double-fire (NFR-1).
	child, composite := ls.hostChildScope(ev.track)
	if be.CancelActivity() && composite && ls.scopeInterrupted[child] {
		return
	}

	// both kinds spawn a token on the boundary's outgoing (exception / parallel) flow.
	ls.spawnForks(ctx,
		trackEvent{track: ev.track, succs: succsOf(ev.node.Outgoing())})

	// The boundary fired and continued the instance on its outgoing flow
	// (SRD-041 §3.4).
	ls.inst.report(observability.Fact{
		Kind:     observability.KindBoundary,
		Phase:    observability.PhaseFired,
		NodeID:   ev.node.ID(),
		NodeName: ev.node.Name(),
	})

	if be.CancelActivity() {
		// spend the scope's interrupting budget, so a later event-sub fire in
		// the same scope is suppressed (SRD-052 FR-6).
		if composite {
			ls.scopeInterrupted[child] = true
		}

		// a composite host's open child scope dies with it (ADR-023, §2.5):
		// cancel the subtree before the host, so the inner tracks stop and
		// the scope closes as a unit.
		ls.cancelHostScope(ev.track)

		ls.interrupt(ev.track)

		// an interrupting fire on an incident-holding node overtakes the
		// incident — the model made the operator's decision (ADR-036, §2.4).
		ls.closeIncidentsOvertaken(ctx, hostID)
	}
}

// hostChildScope returns the open child-scope path of a composite host and
// whether the host is a composite at all — the scope path both the interrupting
// boundary (the shared budget, SRD-052 FR-6) and cancelHostScope reference.
func (ls *loopState) hostChildScope(host *track) (scope.DataPath, bool) {
	node, ok := ls.position[host.ID()].(scopeHost)
	if !ok {
		return "", false
	}

	child, err := host.scopePath.Append(scopeSegment(node))
	if err != nil {
		return "", false // an unopenable path can't hold an open scope.
	}

	return child, true
}

// cancelHostScope cancels the open child scope of a composite host, if
// any — the interrupting-fire and error-catch companion (SRD-049 FR-10).
// Runs on the loop goroutine.
func (ls *loopState) cancelHostScope(host *track) {
	// a FANNED-OUT host has N distinct instance scopes, not the single
	// default sp-<id> segment hostChildScope computes — tear down all of
	// them (SRD-056.A FR-10). The lookup is the entries themselves, which is
	// what makes this the same teardown a fired completionCondition asks for
	// (SRD-090.A M3b); the two used to be separate mechanisms over one
	// question.
	if open := ls.iterationScopesOf(host); len(open) > 0 {
		for _, p := range open {
			ls.cancelScope(p, observability.PhaseCanceled)
		}

		return
	}

	child, ok := ls.hostChildScope(host)
	if !ok {
		return
	}

	ls.cancelScope(child, observability.PhaseCanceled)
}

// exitThrough ends a composite host because of what happened in its scope at path:
// the scope is canceled, and the flow of bev replaces the host's continuation; a
// nil bev has none. The other iterations of a fanned-out host end with it, since
// nobody is left to collect them. Runs on the loop goroutine.
func (ls *loopState) exitThrough(
	ctx context.Context, path scope.DataPath, host *track, bev flow.BoundaryEvent,
) {
	ls.cancelScope(path, observability.PhaseCanceled)

	for _, p := range ls.iterationScopesOf(host) {
		ls.cancelScope(p, observability.PhaseCanceled)
	}

	if bev != nil {
		ls.spawnForks(ctx,
			trackEvent{track: host, succs: succsOf(bev.Outgoing())})
	}

	ls.interrupt(host)
}

// matchErrorBoundary handles the Error-catch path on the loop goroutine (SRD-029
// FR-9 / §4.4): an Error boundary is not a waiting catch but a match against the
// failing activity at the moment the track fails. If the track failed with a typed
// BpmnError and the activity it failed on carries an Error boundary whose errorRef
// code equals the BpmnError's Code, the loop routes to that boundary's outgoing
// (exception) flow — the failed track being the canceled guarded activity — and
// returns true so the caller does NOT fault the instance. A plain (untyped) error,
// a failing node that holds no boundaries (e.g. an Error End Event), or no code
// match returns false: the instance-fault path (§1.3) is unchanged. Called only
// from the loop goroutine.
func (ls *loopState) matchErrorBoundary(ctx context.Context, t *track) bool {
	var be *events.BpmnError
	if !errors.As(t.lastErr, &be) {
		return false // an untyped failure → fault, as before.
	}

	// position holds the node the track failed on; a node that carries
	// boundaries may catch, one that carries none (an end event, a gateway)
	// cannot — the BpmnError then escapes as Uncaught below.
	if host, ok := ls.position[t.ID()].(boundaryHoster); ok {
		for _, bev := range host.BoundaryEvents() {
			for _, d := range bev.Definitions() {
				eed, ok := d.(*events.ErrorEventDefinition)
				if !ok || eed.Error().ErrorCode() != be.Code {
					continue
				}

				// The boundary caught the thrown fault (SRD-041 §3.4).
				ls.inst.report(observability.Fact{
					Kind:     observability.KindFault,
					Phase:    observability.PhaseCaught,
					NodeID:   bev.ID(),
					NodeName: bev.Name(),
					Details:  map[string]string{observability.AttrError: be.Code},
				})

				ls.spawnForks(ctx,
					trackEvent{track: t, succs: succsOf(bev.Outgoing())})

				return true
			}
		}
	}

	return false
}

// reportUncaught emits the Uncaught fault fact once the WHOLE catch chain —
// the failing activity's own boundary and every enclosing composite's
// (SRD-049 FR-12) — missed; the caller faults the instance, whose separate
// InstanceState/Failed record carries the operator-facing Error echo. An
// untyped failure carries no code detail.
func (ls *loopState) reportUncaught(t *track) {
	details := map[string]string{}

	var be *events.BpmnError
	if errors.As(t.lastErr, &be) {
		details[observability.AttrError] = be.Code
	}

	ls.inst.report(observability.Fact{
		Kind:    observability.KindFault,
		Phase:   observability.PhaseUncaught,
		Details: details,
	})
}

// matchErrorScopeChain walks the failing track's enclosing composites,
// innermost first (§10.5.1/§10.5.7 — the innermost enclosing catcher;
// ADR-023, §2.6): at each open scope, an Error boundary on the composite
// host whose errorRef code matches catches — the scope cancels as a unit
// and the exception flow continues in the HOST's context (the host itself
// is canceled: the exception routing replaces its continuation). Fired
// directly rather than through fireBoundary — an Error boundary is never
// armed as a watch (SRD-029 §4.4), so armedFor cannot guard it. Returns
// false when the chain misses up to the root. Runs on the loop goroutine.
func (ls *loopState) matchErrorScopeChain(ctx context.Context, t *track) bool {
	var be *events.BpmnError
	if !errors.As(t.lastErr, &be) {
		return false
	}

	for path := t.scopePath; ; {
		entry, ok := ls.scopes[path]
		if !ok {
			return false // above every open scope — the root reached.
		}

		// an event-sub Error handler INSIDE this scope catches before the Error
		// boundary ON the scope host (§10.5.6 precedence — the inline handler is
		// the more inner catcher): it absorbs the fault and the scope runs the
		// handler (SRD-052 FR-8/FR-9). Skipped once the scope is already
		// interrupted (its budget is spent).
		if w := ls.errorHandlerAt(path, be.Code); w != nil &&
			!ls.scopeInterrupted[path] {
			ls.inst.report(observability.Fact{
				Kind:     observability.KindFault,
				Phase:    observability.PhaseCaught,
				NodeID:   w.handler.ID(),
				NodeName: w.handler.Name(),
				Details:  map[string]string{observability.AttrError: be.Code},
			})
			ls.reportHandler(w, observability.PhaseFired)
			ls.runScopeHandler(ctx, w, nil)

			return true
		}

		if bev := errorBoundaryOn(entry.node, be.Code); bev != nil {
			ls.inst.report(observability.Fact{
				Kind:     observability.KindFault,
				Phase:    observability.PhaseCaught,
				NodeID:   bev.ID(),
				NodeName: bev.Name(),
				Details:  map[string]string{observability.AttrError: be.Code},
			})

			ls.exitThrough(ctx, path, entry.host, bev)

			return true
		}

		path = entry.parent
	}
}

// errorHandlerAt returns the armed event-sub Error handler at path whose
// triggered start's errorRef code matches, or nil — the scope-chain peer of
// errorBoundaryOn (SRD-052 FR-8). An Error handler is armed with no hub waiter
// (armScopeHandlers), so like the Error boundary it is resolved here, at the
// throw site, not delivered.
func (ls *loopState) errorHandlerAt(
	path scope.DataPath,
	code string,
) *scopeHandlerWatch {
	for _, w := range ls.scopeHandlers[path] {
		if eed, ok := w.def.(*events.ErrorEventDefinition); ok &&
			eed.Error().ErrorCode() == code {
			return w
		}
	}

	return nil
}

// errorBoundaryOn returns the node's Error boundary whose errorRef code
// matches, or nil — the code-matching scan matchErrorBoundary uses, shared
// with the scope-chain walk.
func errorBoundaryOn(node flow.Node, code string) flow.BoundaryEvent {
	host, ok := node.(boundaryHoster)
	if !ok {
		return nil
	}

	for _, bev := range host.BoundaryEvents() {
		for _, d := range bev.Definitions() {
			if eed, ok := d.(*events.ErrorEventDefinition); ok &&
				eed.Error().ErrorCode() == code {
				return bev
			}
		}
	}

	return nil
}

// armedFor reports whether node is still among the watches armed for a host —
// the loop's race guard against a fire that arrives after the host's window
// closed (its watchers were already torn down).
func armedFor(ws []*boundaryWatch, node flow.Node) bool {
	for _, w := range ws {
		if w.boundary.ID() == node.ID() {
			return true
		}
	}

	return false
}
