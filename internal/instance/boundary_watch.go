package instance

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub/waiters"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// boundaryWatch is the hub-facing processor for one definition of a boundary
// event, interrupting or not, that guards a running activity. It is a loop-owned
// catch subscription over the host activity's execution window — not a node a
// token flows into. On a fire it does NOT touch instance state: it emits
// evBoundary to the per-instance loop (the boundary peer of track.ProcessEvent),
// which arbitrates the completion-vs-fire race and applies the fire on its
// single-writer goroutine (ADR-018, §2.1).
type boundaryWatch struct {
	messageAddress
	// cond is the subscription of a Conditional boundary. Nil for every other one.
	cond *condWatch
	// inst and hubID don't change, so the goroutine of a producer may read them.
	inst  *Instance
	hubID string
	// host is the guarded track. A retry replaces it, so only the loop may read it.
	host     *track
	boundary flow.BoundaryEvent
	def      flow.EventDefinition
	// trigger is what the wake of the instance came with, if it came for this boundary.
	trigger flow.EventDefinition
	// deadline/cycles pin a TIMER boundary's firing plan (ADR-007, §2.4).
	// Set at arm — either resolved from the definition, or taken from the
	// checkpoint when the arm follows a restore — and advanced by each firing of a
	// repeating timer (spendDeadline). Read by the capture (on the loop) and by the
	// waiter through TimerDeadlineHint. Zero for every non-timer boundary.
	deadline time.Time
	// formerHosts are the failed tracks whose place the host has taken as a retry.
	// A trigger that was on its way when the retry began still names one of them.
	formerHosts []string
	cycles      int
	// interval is the period of a repeating timer.
	interval time.Duration
	// defIndex is this definition's position within its boundary event — the
	// half of the watch's durable identity that a model rebuild reproduces
	// (see boundaryKey).
	defIndex int
	// loopOwned marks a watch with no hub registration — a Conditional boundary
	// (ADR-006, §2.7): its trigger source is the instance's own commits, so it
	// is armed as a condWatch in the loop's conditional registry instead. It
	// still lives in ls.watchers so armedFor and the disarm lifecycle govern it,
	// but disarm skips the hub unregister.
	loopOwned bool
	// due marks a RESTORED arm whose recorded deadline has already passed:
	// the boundary fired while the instance was away. Nothing is armed for it
	// and nothing is held — the fire is simply run, below.
	due bool
	// held marks an arm the engine can wake a RELEASED instance for (ADR-007,
	// §2.4). Its host track may only dehydrate when every boundary guarding it
	// is held — a boundary is not a track, so nothing else in the release
	// decision would ever see it, and an unheld one would simply never fire
	// again.
	held bool
	// hinted marks the plan as RESTORED rather than freshly resolved, so the
	// waiter pins it instead of re-evaluating. Without this a duration-based
	// boundary — "escalate 24h from now" — would silently restart its clock on
	// every rebuild (ADR-007, §2.4).
	hinted bool
	// registered says that the watch has a subscription of its own on the hub. A
	// held one has none: two sources would fire it twice.
	registered bool
	// fired marks a timer that has fired its last time. It guards nothing more and
	// needs no holder.
	fired bool
	// met is the value of the condition in the record.
	met bool
}

// heldArm names the boundary that an engine-level holder fires: the track the hold
// was taken for, and the definition the boundary was armed with.
type heldArm struct {
	// eDef is the trigger that has come, with what it carries.
	eDef    flow.EventDefinition
	trackID string
	defID   string
}

// stands reports whether the watch is the arm that a names.
func (w *boundaryWatch) stands(a heldArm) bool {
	return w.def.ID() == a.defID &&
		(w.host.ID() == a.trackID || slices.Contains(w.formerHosts, a.trackID))
}

// FireBoundary hands the trigger of a held boundary to the loop, and reports whether
// the loop took it: false means that the instance has left memory, and the trigger
// has to bring it back. A boundary that isn't armed any more is dropped by the loop.
// eDefID names the definition that the boundary was armed with, and eDef is the trigger
// with what it carries: the two differ for a signal.
func (inst *Instance) FireBoundary(
	trackID, eDefID string, eDef flow.EventDefinition,
) (bool, error) {
	if eDef == nil {
		return false, errs.New(
			errs.M("Instance.FireBoundary: a nil EventDefinition isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed),
			errs.D(observability.AttrTrackID, trackID))
	}

	if trackID == "" || eDefID == "" {
		return false, errs.New(
			errs.M("Instance.FireBoundary: an empty track or definition id "+
				"isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed),
			errs.D(observability.AttrTrackID, trackID),
			errs.D(observability.AttrEventDefinitionID, eDefID))
	}

	return inst.offer(trackEvent{
		kind: evBoundary, arm: &heldArm{trackID: trackID, defID: eDefID, eDef: eDef},
	}), nil
}

// applyBoundary fires a boundary for the trigger of the hub, which knows the watch,
// or for that of a holder, which knows the arm. Loop goroutine only.
func (ls *loopState) applyBoundary(ctx context.Context, ev trackEvent) {
	if ev.arm != nil {
		ls.fireHeldBoundary(ctx, *ev.arm)

		return
	}

	if isMessage(ev.eDef) {
		ls.fireMessage(ctx, ev.eDef)

		return
	}

	if ev.watch != nil {
		ev.track = ev.watch.host
	}

	ls.fireBoundary(ctx, ev)
}

// leaveBy starts a token at what follows a boundary event. If the event ends its activity,
// the step of the activity is canceled first, so that it can't commit a result any more. Then
// the waits of the activity and of the events around it end: the flow may lead back to the
// activity, and its new token waits for the same messages. Loop goroutine only.
func (ls *loopState) leaveBy(ctx context.Context, host *track, bev flow.BoundaryEvent) {
	if bev.CancelActivity() {
		host.cancelRun()
		ls.flipNotParked(host)
		ls.disarmBoundaries(host.ID())
	}

	ls.spawnForks(ctx, trackEvent{track: host, succs: succsOf(bev.Outgoing())})
}

// fireHeldBoundary fires what a holder's trigger stands for. Two boundaries of one
// activity may share the definition of a timer or a signal, and then both fire. A message
// of another conversation fires none (ADR-016, §2.4). Loop goroutine only.
func (ls *loopState) fireHeldBoundary(ctx context.Context, a heldArm) {
	var armed []messageWatch

	for _, ws := range ls.watchers {
		for _, w := range ws {
			if w.stands(a) {
				armed = append(armed, w)
			}
		}
	}

	if len(armed) == 0 {
		ls.inst.Logger().Debug("a trigger came for a boundary that isn't armed",
			observability.AttrInstanceID, ls.inst.ID(),
			observability.AttrTrackID, a.trackID,
			observability.AttrEventDefinitionID, a.defID)

		return
	}

	// one message is for one event, and for the iteration that it names: the track may
	// have come to its activity again since the holder chose it
	if isMessage(a.eDef) {
		w := ls.addressee(ctx, a.eDef, armed)
		if w != nil && !ls.inst.corr.validateAndAssociate(ctx, a.eDef) {
			w.fire(ctx, ls, a.eDef)
		}

		return
	}

	for _, w := range armed {
		w.fire(ctx, ls, a.eDef)
	}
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

// ID returns the watch's hub identity, unique per (host track at the arm, boundary,
// definition) so two boundaries on one activity — or one boundary's two
// definitions — register as distinct subscribers (eventproc.EventProcessor).
func (w *boundaryWatch) ID() string {
	return "boundary-watch:" + w.hubID + ":" +
		w.boundary.ID() + ":" + w.def.ID()
}

// ProcessEvent is called by a producer on its OWN goroutine when the
// boundary's event fires. It hands the fire to the per-instance loop as evBoundary
// (carrying the watch, whose host only the loop knows, and the fired boundary node) and returns once
// enqueued, not once applied — the loop owns the interruption (eventproc.EventProcessor).
func (w *boundaryWatch) ProcessEvent(
	_ context.Context,
	eDef flow.EventDefinition,
) error {
	w.inst.emit(trackEvent{
		kind:  evBoundary,
		node:  w.boundary,
		eDef:  eDef,
		watch: w,
	})

	return nil
}

// planBoundary fixes a timer boundary's firing plan at arm time (ADR-007,
// §2.4), preferring the RECORDED plan when this arm follows a restore.
//
// A recorded plan is consumed on use: the boundary it belongs to is being
// re-armed exactly once, at the position the checkpoint captured. If the same
// activity is entered again later — a loop, a retry — that is a genuinely new
// window and its deadline is resolved afresh, which is what BPMN means by
// entering an activity.
//
// A definition that resolves to nothing (a non-timer boundary, or a timer whose
// expression cannot be evaluated yet) leaves the plan zero and hints nothing;
// the waiter then works without a hint.
func (ls *loopState) planBoundary(w *boundaryWatch) {
	if rec, ok := ls.inst.takeBoundaryPlan(w.key()); ok {
		w.met = rec.Met

		if rec.Timer != nil {
			w.deadline, w.cycles = rec.Timer.Deadline, rec.Timer.CyclesLeft
			w.hinted, w.fired = true, rec.Fired
		}
	}

	if w.def.Type() != flow.TriggerTimer || w.fired {
		return
	}

	if !w.hinted {
		deadline, cycles, err := waiters.TimerPlan(w.def, w, ls.inst)
		if err != nil {
			return
		}

		w.deadline, w.cycles = deadline, cycles
	}

	if w.cycles <= 1 {
		return
	}

	// An interval that can't be read fails the registration of the timer, which
	// reads it too.
	if d, err := waiters.TimerInterval(w.def, w, ls.inst); err == nil {
		w.interval = d
	}
}

// occurred reports whether the event of a boundary has happened before its arm: a
// recorded deadline has passed, or the wake of the instance came for this boundary.
func (ls *loopState) occurred(ctx context.Context, w *boundaryWatch) bool {
	if w.fired {
		return false
	}

	if a := ls.inst.firedArm; a != nil && w.stands(*a) {
		if isMessage(a.eDef) {
			if ls.addressee(ctx, a.eDef, []messageWatch{w}) == nil {
				return false
			}

			// one message is for one event (ADR-006, §2.9.2)
			ls.inst.firedArm = nil
		}

		w.trigger = a.eDef

		return true
	}

	return w.hinted && !w.deadline.After(ls.inst.now())
}

// armWatch gives the boundary the one source of its trigger: the engine's durable
// holder, or the hub if no holder takes it. An arm without a holder keeps the
// instance in memory (dehydratableParked), so a declined hold never loses a trigger.
//
// The boundary of an iteration that is told from others by its key fails instead, as the
// wait of a track does (holdSubscription): one message could go to two of them if a
// holder served one and the hub another.
func (ls *loopState) armWatch(w *boundaryWatch) error {
	var err error

	w.held, err = ls.holdBoundary(w)
	if w.held || err != nil {
		return err
	}

	if err := ls.inst.RegisterEvent(w, w.def); err != nil {
		return err
	}

	w.registered = true

	return nil
}

// spendDeadline counts one firing of a timer boundary, and reports whether it was
// due: a timer that has fired its last time doesn't fire again, whoever says so.
func (ls *loopState) spendDeadline(w *boundaryWatch) bool {
	if w.def.Type() != flow.TriggerTimer {
		return true
	}

	if w.fired {
		return false
	}

	w.cycles--
	if w.cycles <= 0 {
		w.fired = true

		return true
	}

	w.deadline = ls.inst.now().Add(w.interval)

	return true
}

// holdBoundary offers one armed boundary to the engine's durable holders (ADR-007,
// §2.4), reporting whether one took it.
//
// The hold is keyed to the HOST TRACK, like every other wait the track owns, and it
// says that it is a boundary's: its trigger fires the boundary, of a live instance
// through FireBoundary and of a released one through the arm of the rebuilt instance.
//
// A repeating timer isn't held, as for a track: a hold fires once, and the cycles
// after it would be lost.
//
// A loop-owned Conditional boundary is never holdable: its trigger is the
// instance's own data commits, so nothing outside the loop could evaluate it —
// exactly as a Conditional catch is unholdable (holdWait).
func (ls *loopState) holdBoundary(w *boundaryWatch) (bool, error) {
	inst := ls.inst
	if inst.waitHolders == nil || w.loopOwned {
		return false, nil
	}

	switch {
	case w.def.Type() == flow.TriggerTimer:
		if w.deadline.IsZero() || w.cycles > 1 {
			return false, nil
		}

		return inst.waitHolders.HoldTimer(
			inst.ID(), w.host.ID(), w.def, w.deadline, w.cycles,
			exec.WaitBoundary) == nil, nil

	case holdableSubscriptions.Has(w.def.Type()):
		known, iteration := inst.corr.conversation(), w.iteration()

		if err := inst.waitHolders.HoldSubscription(
			inst.ID(), w.host.ID(), w.def, w.CorrelationKeys(),
			exec.WaitBoundary, iteration); err != nil {
			if iteration != nil {
				return false, err
			}

			return false, nil
		}

		inst.corr.catchUp(w.def, known)

		return true, nil
	}

	return false, nil
}

// releaseBoundaryHolds withdraws the engine-level holds this track's armed
// boundaries registered, if any took one.
func (ls *loopState) releaseBoundaryHolds(trackID string) {
	inst := ls.inst
	if inst.waitHolders == nil {
		return
	}

	held := false

	for _, w := range ls.watchers[trackID] {
		// what is due has been held too, in the run of the instance before this
		held = held || w.held || w.due
		w.held = false
	}

	if held {
		inst.waitHolders.ReleaseWaits(inst.ID(), trackID)
	}
}

// retakeBoundaryHolds holds the boundaries of a failed track again. They stay armed
// over its incident (ADR-036, §2.4), but the withdrawal of the track's own wait
// takes every hold of the track, theirs included. One that no holder takes this time waits
// at the hub.
func (ls *loopState) retakeBoundaryHolds(trackID string) {
	for _, w := range ls.watchers[trackID] {
		if !w.held {
			continue
		}

		if err := ls.armWatch(w); err != nil {
			ls.failArm(w, ls.position[trackID], err)

			return
		}
	}
}

// boundariesHeld reports whether every boundary armed over trackID can wake a
// RELEASED instance (ADR-007, §2.4). A track with no boundaries trivially
// qualifies; one guarded by an arm no holder took keeps its instance resident. A
// timer that has fired its last time has nothing left to wake for.
func (ls *loopState) boundariesHeld(trackID string) bool {
	for _, w := range ls.watchers[trackID] {
		if !w.held && !w.fired {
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

// armBoundaries arms a boundaryWatch for every boundary event guarding node that
// waits for a trigger — interrupting and non-interrupting alike — once the track t
// has arrived on it (ADR-018, §2.1); planOne names the kinds that wait for none.
// Non-activity nodes carry no boundaries and are skipped. A registration failure
// can't honor the activity's declared boundary, so it faults the instance
// (fail+stopAll), mirroring spawnForks' build-failure handling. fireBoundary
// discriminates interrupting vs non-interrupting on fire. Called only from the
// loop goroutine.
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
	// failed attempt (ADR-036, §2.4) — rebuilding them here would reset a
	// running SLA timer. One-shot: the track's later moves arm normally.
	if t.skipInitialArm {
		t.skipInitialArm = false

		return
	}

	var ws []*boundaryWatch

	for _, bev := range host.BoundaryEvents() {
		armed, ok := ls.planOne(ctx, t, node, bev)
		ws = append(ws, armed...)

		if !ok {
			// the instance is failing — planOne reported it, and nothing is
			// armed yet.
			return
		}
	}

	if len(ws) > 0 {
		ls.watchers[t.ID()] = ws
	}

	// A boundary whose event happened before the arm — its recorded deadline has
	// passed, or the wake of the instance came for it (occurred) — fires NOW, for
	// the same reason and by the same route as an arm-time-true conditional: the
	// token forks at the boundary with the guarded track as its parent —
	// interrupting cancels that parent, non-interrupting leaves it running.
	// Waiting for a re-armed waiter to notice a deadline that is already behind us
	// would only add a window in which the instance could release again with the
	// fire still pending (ADR-007, §2.3), and a trigger that the wake has consumed
	// doesn't come a second time. One that interrupts goes first: it ends the
	// window, and a subscription that is refused can't stop it. The others fire
	// when all are armed, so that nothing is missed meanwhile.
	if ls.fireAllDue(ctx, t, ws, true) && ls.armPlanned(ctx, t, node, ws) {
		ls.fireAllDue(ctx, t, ws, false)
	}
}

// fireAllDue fires the due boundaries that interrupt, or those that don't. False means
// that the instance is failing.
func (ls *loopState) fireAllDue(
	ctx context.Context, t *track, ws []*boundaryWatch, interrupting bool,
) bool {
	for _, w := range ws {
		if w.due && w.boundary.CancelActivity() == interrupting && !ls.fireDue(ctx, t, w) {
			return false
		}
	}

	return true
}

// armPlanned gives every planned watch its source. The conditional ones come last: they
// may fire at once, which may disarm the rest. False means that the instance is failing.
func (ls *loopState) armPlanned(
	ctx context.Context, t *track, node flow.Node, ws []*boundaryWatch,
) bool {
	stands := func(w *boundaryWatch) bool {
		return armedFor(ls.watchers[t.ID()], w.boundary)
	}

	for _, w := range ws {
		// a timer that is due waits for its next cycle only when it has fired
		if !stands(w) || w.fired || w.due && w.def.Type() == flow.TriggerTimer {
			continue
		}

		if !w.loopOwned {
			if err := ls.armWatch(w); err != nil {
				ls.failArm(w, node, err)

				return false
			}
		}

		// The boundary now guards the activity's execution window.
		ls.reportBoundaryPhase(w, observability.PhaseArmed)
	}

	for _, w := range ws {
		if w.loopOwned && stands(w) && !ls.armCondBoundary(ctx, w) {
			return false // evaluation failure — the instance is stopping
		}
	}

	return true
}

// fireDue fires a boundary whose event happened before its arm. A repeating timer
// that has cycles left waits for the next one, which it couldn't do earlier: the
// deadline of the arm would have been the passed one. False means that the instance
// is failing.
func (ls *loopState) fireDue(
	ctx context.Context, t *track, w *boundaryWatch,
) bool {
	eDef := w.def
	if w.trigger != nil {
		eDef = w.trigger
	}

	ls.fireBoundary(ctx, trackEvent{track: t, node: w.boundary, eDef: eDef})

	if ls.stopping {
		return false
	}

	if w.held || w.registered || w.fired ||
		!armedFor(ls.watchers[t.ID()], w.boundary) {
		return true
	}

	if err := ls.armWatch(w); err != nil {
		ls.failArm(w, t.currentStep().node, err)

		return false
	}

	ls.reportBoundaryPhase(w, observability.PhaseArmed)

	return true
}

// failArm fails the instance over a boundary that can't be armed: the activity
// can't honor what it declares.
func (ls *loopState) failArm(w *boundaryWatch, node flow.Node, err error) {
	ls.failWatch(errs.New(
		errs.M("arm boundary %q on activity %q failed",
			w.boundary.ID(), node.ID()),
		errs.C(errorClass, errs.OperationFailed),
		errs.E(err)))
}

// failWatch stops an instance that can't arm a watch. If the instance is canceled, that is
// why the watch couldn't be armed, and the instance hasn't failed.
func (ls *loopState) failWatch(err error) {
	if ls.inst.ctx == nil || ls.inst.ctx.Err() == nil {
		ls.inst.fail(err)
	}

	// it withdraws what was armed before
	ls.stopAll()
}

// planOne builds the watches for ONE boundary event's definitions, reporting
// false when one has no address (the instance is then failing). Split
// out of armBoundaries to keep each within the complexity budget.
func (ls *loopState) planOne(
	ctx context.Context, t *track, node flow.Node, bev flow.BoundaryEvent,
) ([]*boundaryWatch, bool) {
	defs := bev.Definitions()
	ws := make([]*boundaryWatch, 0, len(defs))

	for di, d := range defs {
		// An Error boundary is not a waiting catch — an error is not a published
		// trigger that arrives on the hub. It is matched against the failing
		// activity in the loop's evFailed handling (matchErrorBoundary), so it is
		// never armed as a hub waiter (ADR-007, §2.4). An Escalation boundary is
		// the same: an escalation is not a hub-published trigger but climbs the
		// throwing execution's scope chain, resolved at the throw site by
		// matchEscalationScopeChain (ADR-018, §2.7). A Compensation boundary is not
		// even a live subscription (ADR-006, §2.3) — it becomes ELIGIBLE at the
		// activity's completion, recorded into the completion ledger and resolved
		// at throw time. A Cancel boundary is the same class: Cancel is a
		// direct-resolution event, not a hub-published trigger — it is a
		// model-declared Transaction exit the abort routes to via
		// finalizeTransaction / cancelBoundaryOn (ADR-028, §2.4), never a hub
		// waiter.
		if d.Type() == flow.TriggerError ||
			d.Type() == flow.TriggerEscalation ||
			d.Type() == flow.TriggerCompensation ||
			d.Type() == flow.TriggerCancel {
			continue
		}

		w := &boundaryWatch{
			inst: ls.inst, hubID: t.ID(),
			host: t, boundary: bev, def: d, defIndex: di,
		}

		if err := ls.addressWatch(w, bev, t.scopePath); err != nil {
			ls.failArm(w, node, err)

			return ws, false
		}

		// Pin the firing plan BEFORE registering: the waiter reads the hint while
		// it builds.
		ls.planBoundary(w)

		ws = append(ws, w)

		// One whose event happened while the instance was released or down fires
		// once the watch list is in place (armBoundaries).
		w.due = ls.occurred(ctx, w)
		// A Conditional boundary is loop-owned (ADR-006, §2.7): it has no hub
		// registration.
		w.loopOwned = d.Type() == flow.TriggerConditional
	}

	return ws, true
}

// reportBoundaryPhase emits one KindBoundary fact for a watch — the shared shape
// of the arm and disarm reports (ADR-013, §2.6). fireBoundary builds its own.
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
// ended, was interrupted, or failed without an incident; or its incident was
// closed), so its boundaries no longer guard anything (ADR-018, §2.1).
// UnregisterEvent is idempotent, so a watch the hub already removed is a no-op.
// Called only from the loop goroutine.
func (ls *loopState) disarmBoundaries(trackID string) {
	// The arms' engine-level holds go with them: the guarded window has closed,
	// so a deadline or subscription standing for one of these boundaries must
	// not outlive it — a stale hold would wake a later cycle for a guard that no
	// longer exists.
	//
	// ReleaseWaits is all-or-nothing per track, and that is correct here
	// rather than merely convenient: every path that disarms — the track left
	// the activity, ended, failed, or its scope was torn down — is a path on
	// which the track's OWN wait is over too, and already surrendered on
	// delivery. A non-interrupting boundary fire, the one case where the host
	// keeps its wait, does not disarm.
	ls.releaseBoundaryHolds(trackID)

	for _, w := range ls.watchers[trackID] {
		// A loop-owned (Conditional) watch has no hub entry — its condWatch is
		// cleared below (ADR-006, §2.7).
		if w.loopOwned {
			ls.reportBoundaryPhase(w, observability.PhaseDisarmed)

			continue
		}

		// The hub owns the waiter's lifecycle; a miss (waiter/processor already
		// gone) is the expected idempotent case, not a fault — best-effort
		// (ADR-022, §2.3(2)): log at Debug with its error and move on. A held
		// boundary has nothing on the hub.
		if !w.registered {
			ls.reportBoundaryPhase(w, observability.PhaseDisarmed)

			continue
		}

		if err := ls.inst.UnregisterEvent(w, w.def.ID()); err != nil {
			ls.inst.Logger().Debug("boundary watch disarm failed",
				observability.AttrTrackID, trackID, observability.AttrWaiterID, w.ID(),
				observability.AttrEventDefinitionID, w.def.ID(), observability.AttrError, err.Error())
		}

		// The activity's window closed — the boundary no longer guards it.
		ls.reportBoundaryPhase(w, observability.PhaseDisarmed)
	}

	delete(ls.watchers, trackID)
	ls.clearCondBoundaries(trackID)
}

// fireBoundary applies a boundary fire on the loop goroutine. The loop is the
// single writer, so it arbitrates the completion-vs-fire race: if the host's window
// already closed (its watchers were torn down between the watch emitting evBoundary
// and this point), the fire lost and is dropped (ADR-018, §2.1). Otherwise it
// continues the instance on the boundary's outgoing flow as a fresh track lineaged
// from the host, then discriminates on cancelActivity:
//
//   - interrupting: also cancel the guarded track (ADR-018, §2.2) — its execution is
//     abandoned at its cancellation checkpoint — and tear the watchers down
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

	// the hub was still delivering when the host left, and it has come here again since
	if ev.watch != nil && !slices.Contains(ls.watchers[hostID], ev.watch) {
		return
	}

	if w := watchOf(ls.watchers[hostID], ev); w != nil && !ls.spendDeadline(w) {
		return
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

	// shared interrupting budget (ADR-023, §2.10): an interrupting boundary on a
	// composite competes with the composite's Event Sub-Processes for the ONE
	// interruption its scope allows. If an event-sub already interrupted that
	// scope, this boundary fire is suppressed — the two cooperate rather than
	// double-fire.
	child, opened := ls.hostChildScope(ev.track)
	if be.CancelActivity() && opened && ls.scopeInterrupted[child] {
		return
	}

	// the step of the host ends before the event writes, and so do those in it (endSteps)
	if be.CancelActivity() {
		ev.track.cancelRun()
		ls.endSteps(ls.scopesOf(ev.track)...)
	}

	changes, err := ls.bindBoundaryItem(ctx, ev.track, ev.node, ev.eDef)
	if err != nil {
		ls.inst.fail(errs.New(
			errs.M("couldn't bind what boundary %q has got", ev.node.ID()),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err)))
		ls.stopAll()

		return
	}

	// both kinds spawn a token on the boundary's outgoing (exception / parallel) flow.
	ls.leaveBy(ctx, ev.track, be)

	// The boundary fired and continued the instance on its outgoing flow.
	ls.inst.report(observability.Fact{
		Kind:     observability.KindBoundary,
		Phase:    observability.PhaseFired,
		NodeID:   ev.node.ID(),
		NodeName: ev.node.Name(),
	})

	if be.CancelActivity() {
		// a composite host's open child scope dies with it (ADR-023, §2.5):
		// cancel the subtree before the host, so the inner tracks stop and
		// the scope closes as a unit. Its Event Sub-Processes are disarmed with it,
		// so none of them fires after this event.
		ls.cancelHostScope(ctx, ev.track)

		ls.interrupt(ev.track)

		// an interrupting fire on an incident-holding node overtakes the
		// incident — the model made the operator's decision (ADR-036, §2.4).
		ls.closeIncidentsOvertaken(ctx, hostID)
	}

	ls.dataChanged(ctx, ev.node, changes)
}

// hostChildScope returns the scope that host has opened for its Sub-Process, and whether it
// is open. Another token at the same activity computes the same path, so the owner is
// compared: a token that waits for the place has no scope yet (ADR-025, §2.9.3a). An
// iterated host has scopes of other names (iterationScopesOf).
func (ls *loopState) hostChildScope(host *track) (scope.DataPath, bool) {
	node, ok := ls.position[host.ID()].(scopeHost)
	if !ok {
		return "", false
	}

	child, err := host.scopePath.Append(scopeSegment(node))
	if err != nil {
		return "", false // an unopenable path can't hold an open scope.
	}

	entry, open := ls.scopes[child]

	return child, open && entry.host == host
}

// cancelHostScope cancels the open child scope of a composite host, if any —
// the interrupting-fire and error-catch companion (ADR-023, §2.5). Runs on
// the loop goroutine.
func (ls *loopState) cancelHostScope(ctx context.Context, host *track) {
	for _, p := range ls.scopesOf(host) {
		ls.vacateScope(ctx, p)
	}
}

// scopesOf gives the open child scopes of a composite host.
func (ls *loopState) scopesOf(host *track) []scope.DataPath {
	// a FANNED-OUT host has N distinct instance scopes, not the single default
	// sp-<id> segment hostChildScope computes. The lookup is the entries
	// themselves, which is what makes a teardown of them the same one that a fired
	// completionCondition asks for.
	if open := ls.iterationScopesOf(host); len(open) > 0 {
		return open
	}

	if child, ok := ls.hostChildScope(host); ok {
		return []scope.DataPath{child}
	}

	return nil
}

// exitThrough ends a composite host because of what happened in its scope at path:
// the scope is canceled, and the flow of bev replaces the host's continuation; a
// nil bev has none. The other iterations of a fanned-out host end with it, since
// nobody is left to collect them. Runs on the loop goroutine.
func (ls *loopState) exitThrough(
	ctx context.Context, path scope.DataPath, host *track, bev flow.BoundaryEvent,
) {
	ls.vacateScope(ctx, path)

	for _, p := range ls.iterationScopesOf(host) {
		ls.vacateScope(ctx, p)
	}

	if bev != nil {
		ls.leaveBy(ctx, host, bev)
	}

	ls.interrupt(host)
}

// matchErrorBoundary handles the Error-catch path on the loop goroutine
// (ADR-018, §2.4): an Error boundary is not a waiting catch but a match against the
// failing activity at the moment the track fails. If the track failed with a typed
// BpmnError and the activity it failed on carries an Error boundary whose errorRef
// code equals the BpmnError's Code, the loop routes to that boundary's outgoing
// (exception) flow — the failed track being the canceled guarded activity — and
// returns true. A plain (untyped) error, a failing node that holds no boundaries
// (e.g. an Error End Event), or no code match returns false: the caller goes on
// up the scope chain, and what nobody catches ends as ADR-036, §2.1 says. Called
// only from the loop goroutine.
func (ls *loopState) matchErrorBoundary(ctx context.Context, t *track) bool {
	var be *events.BpmnError
	if !errors.As(t.lastErr, &be) {
		return false // no boundary catches an untyped failure.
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

				// The boundary caught the thrown fault.
				ls.inst.report(observability.Fact{
					Kind:     observability.KindFault,
					Phase:    observability.PhaseCaught,
					NodeID:   bev.ID(),
					NodeName: bev.Name(),
					Details:  map[string]string{observability.AttrError: be.Code},
				})

				ls.leaveBy(ctx, t, bev)

				return true
			}
		}
	}

	return false
}

// reportUncaught emits the Uncaught fault fact once the WHOLE catch chain —
// the failing activity's own boundary and every enclosing composite's
// (ADR-023, §2.6) — missed. The caller then opens an incident or faults the
// instance (ADR-036, §2.1). An untyped failure carries no code detail.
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
// innermost first (the innermost enclosing catcher, ADR-023, §2.6): at each
// open scope, an Error boundary on the composite host whose errorRef code
// matches catches — the scope cancels as a unit and the exception flow
// continues in the HOST's context (the host itself is canceled: the exception
// routing replaces its continuation). Fired directly rather than through
// fireBoundary — an Error boundary is never armed as a watch (ADR-007, §2.4),
// so armedFor cannot guard it. Returns false when the chain misses up to the
// root. Runs on the loop goroutine.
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
		// boundary ON the scope host (ADR-023, §2.10 — the inline handler is the
		// more inner catcher): it absorbs the fault and the scope runs the handler.
		// Skipped once the scope is already interrupted (its budget is spent).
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
// errorBoundaryOn (ADR-023, §2.10). An Error handler is armed with no hub
// waiter (armScopeHandlers), so like the Error boundary it is resolved here,
// at the throw site, not delivered.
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

// watchOf finds the watch that a fire came through: by the boundary, and by the
// definition, since one boundary may wait for several events. nil if the fire names
// no definition.
func watchOf(ws []*boundaryWatch, ev trackEvent) *boundaryWatch {
	if ev.eDef == nil {
		return nil
	}

	for _, w := range ws {
		if w.boundary.ID() == ev.node.ID() && w.def.ID() == ev.eDef.ID() {
			return w
		}
	}

	return nil
}
