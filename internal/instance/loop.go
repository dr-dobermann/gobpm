package instance

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/observability"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/dr-dobermann/gobpm/pkg/set"

	// aliased: the loop's human-task registry field is named `tasks`, which would
	// otherwise shadow the package name where the job map type is referenced.
	wtasks "github.com/dr-dobermann/gobpm/pkg/tasks"
)

// loopState is the single-writer loop's registry state (ADR-001, ADR-017). It
// is created by loop() and lives only on the loop goroutine: no locks —
// goroutine confinement is the synchronization. It must never be stored on
// Instance or escape the loop; every method below runs on the loop goroutine
// only.
type loopState struct {
	inst *Instance

	// firedWait is inst.firedWait until the message in it is settled.
	firedWait *firedWait

	// renewC fires when the lease may have to be renewed; nil without checkpointing.
	renewC <-chan time.Time

	// waiting holds tracks parked on their evtCh and not yet delivered: presence ⟺
	// parked-and-undelivered. evWaiting adds a track; the first evDeliver for it removes
	// it and sends the event (the winner); a later evDeliver for it finds it absent and
	// drops (a losing arm of an Event-Based gateway, or a duplicate fire). The track of an
	// iterated activity stays until none of its iterations waits (dispatchToIterations).
	waiting map[string]struct{}
	// msgIdx maps a waited Message catch-definition id → the ORDERED subscription list of
	// parked tracks: one keyless entry routes directly (the single-waiter case); several
	// entries route by the iteration-correlation match, and a second entry is refused outright
	// when either is keyless — ambiguous delivery is a loud modeling error (ADR-006, §2.9.3). A
	// track-less Message evDeliver (from Instance.ProcessEvent) is resolved through it; it is
	// seeded alongside waiting (by evWaiting / spawn) and a track is cleared from it the moment
	// it flips out of waiting or ends, so an index entry never outlives its track.
	msgIdx map[string][]msgSub
	// served is the last message that a wait or a watch got, by the id of its
	// definition (dispatchMessage, fireMessage). It stays when nobody waits any more: the
	// second subscriber of the message may begin to wait before its copy comes.
	served map[string]flow.EventDefinition
	// position is the loop-owned token-position view (ADR-017, §2): live trackID → its current
	// node. Seeded at spawn, advanced by evMoved, and cleared when a track ends, is merged away,
	// or fails without opening an incident: the node of an open incident keeps its position
	// (ADR-036, §2.2). The reachability and join machinery read THIS map, never another track's
	// currentStep cross-goroutine (Rule 2).
	position map[string]flow.Node
	// parked is the loop-owned parked-at-join view (ADR-017, §2): trackID → join node, for tracks
	// suspended at a reachability/Complex join (TrackAwaitSync). Seeded on evParked from position,
	// cleared when the track resumes-and-moves, is merged away, or ends. recheckJoins
	// iterates this map instead of scanning inst.tracks for the AwaitSync state.
	parked map[string]flow.Node
	// watchers is the loop-owned boundary-subscription view (ADR-006, §2.3): trackID → the
	// boundaryWatch list armed while that track occupies a guarded activity. Armed when a track
	// arrives on an activity with boundaries (spawn / evMoved), torn down when it leaves or
	// ends, or fails without opening an incident.
	watchers map[string][]*boundaryWatch
	// retryC delivers the earliest scheduled incident-retry deadline (ADR-036,
	// §2.3) — ONE Clock.After per instance, re-armed on every incident mutation;
	// nil (blocking its select case) when nothing is scheduled.
	retryC <-chan time.Time
	// tasks is the loop-owned human-task registry: taskID → the parked UserTask
	// track and node. Populated on evTaskWaiting (and at spawn for a task parked
	// at construction), read by a Take/Complete taskReq, and cleared when the task
	// completes or its track ends.
	tasks map[string]taskEntry
	// jobs is the loop-owned worker-job registry: JobID → the parked
	// worker-dispatched ServiceTask track. Populated on evJobWaiting (when the loop
	// enqueues the job), read by a worker's jobReq to resume the track, and cleared
	// when the job completes or its track ends.
	jobs map[wtasks.JobID]*track
	// calls is the loop-owned in-flight Call Activity registry: child instance
	// id → the parked caller track, its CallActivity node, and the child handle.
	// Populated on evCallWaiting (when the loop launches the child), read by the
	// watcher's callReq to resume the track, and cleared when the call completes
	// or its caller track ends.
	calls map[string]*callEntry
	// scopeHandlers is the loop-owned Event Sub-Process registry (ADR-023,
	// §2.10): a scope path → the handlers armed while that scope is open (the
	// boundary-watch pattern at scope granularity). Armed on scope open
	// (armScopeHandlers), torn down on scope drain/cancel (disarmScopeHandlers).
	scopeHandlers map[scope.DataPath][]*scopeHandlerWatch
	// scopeInterrupted is the loop-owned shared interrupting budget (ADR-023,
	// §2.10): a scope path → whether an interrupting handler has already fired in
	// it. The FIRST interrupting fire — an event sub-process (fireScopeHandler)
	// OR a boundary event on the scope host (fireBoundary via cancelHostScope) —
	// flips the scope, and every later interrupting fire in the same scope is
	// suppressed. Keyed by the composite's INNER scope path, the one both
	// constructs reference, so the two cooperate rather than double-fire.
	scopeInterrupted map[scope.DataPath]bool
	// scopes is the loop-owned nested-scope registry (ADR-023, §2.4): open child
	// path → its entry (parked host, composite node, drain counter, re-entry
	// queue). Opened by an activity instance's executor, drained by the
	// terminal-event accounting, closed + host-resumed at zero.
	scopes map[scope.DataPath]*scopeEntry
	// dueScopes are the runs of scopes whose joins have to be asked again (askJoins).
	dueScopes map[string]struct{}
	// ledgers is the per-scope compensation completion ledger (ADR-026, §2.1):
	// completion-ordered compensable entries with their data snapshots, keyed by
	// the scope path they completed in (the root path included — it has no
	// scopeEntry but its completions ledger the same way). Loop-owned; folded
	// child→parent at completeScope, discarded when the enclosing scope finishes
	// or cancels.
	ledgers map[scope.DataPath][]*ledgerEntry
	// sweeps ties each in-flight compensation-handler track to its sweep: the
	// sweep advances on the handler's evEnded and aborts on its evFailed.
	// Loop-owned.
	sweeps map[string]*sweepRun
	// aborts are the aborts whose own sweep is over, by the scope of the Transaction: they
	// wait for the other sweeps in it.
	aborts map[scope.DataPath]*compSweep
	// iter mirrors each own-iteration host's decorator position for the
	// checkpoint capture (ADR-033, §2.10), keyed by host track id. Loop-owned;
	// dropped when the host track ends.
	iter map[string]*iterMirror

	// answered are the adopted tasks that were completed before their iteration
	// came to them again (onTaskWaiting).
	answered map[string]struct{}
	// forking holds the tracks that have moved and still owe the event of their
	// fork. A record written now would lose the other branches at a restart, and a
	// release would leave them without a goroutine, so both wait for the event.
	forking map[string]struct{}
	// conds is the loop-owned armed-conditional registry: a SLICE, because arming
	// order is the multi-fire contract (fires from one commit apply in arming
	// order — ADR-006, §2.7). Armed by evWaiting / recordBornWaiter, swept on
	// evDataCommit, torn down when the owning track flips out of waiting, ends, or
	// fails (flipNotParked → clearConds).
	conds []*condWatch

	// handlerSeq mints a unique child-scope segment for each non-interrupting
	// Event Sub-Process fire (ADR-023, §2.10), so concurrent handler instances
	// of the same node open distinct scopes instead of queueing behind one path.
	// Monotonic, loop-owned.
	handlerSeq int
	// scopeRuns counts the scopes that have been opened, to number their runs.
	scopeRuns int
	// active counts the tracks whose run goroutine has not yet reported a
	// terminal event; the loop exits when it returns to zero.
	active int
	// stopping is set once by stopAll: the instance is Terminating, late parks
	// and fires are dropped, and the loop only drains the remaining track ends.
	stopping bool
	// dehydrating is set by maybeDehydrate once the instance is fully idle and
	// every parked track has been released (ADR-007, §2.2): the loop tail then
	// parks the instance (Dehydrated) instead of settling it Completed/Terminated.
	dehydrating bool
	// detached says that the instance is lost: the loop only waits for its steps to
	// end. abandoned says besides that this engine has to give the lease back.
	detached  bool
	abandoned bool
	// releasing says that the instance leaves memory and its record gets no owner.
	releasing bool

	// saveDue asks for a checkpoint after any event: a track was born on a waiting
	// node, which sends no event of its own, or a checkpoint has waited for a fork.
	saveDue bool

	// unsaved says that the store has failed to take the last checkpoint. The next
	// renewal of the lease writes one again.
	unsaved bool
}

// newLoopState builds the loop's empty registry state over its instance.
func newLoopState(inst *Instance) *loopState {
	return &loopState{
		inst:             inst,
		firedWait:        inst.firedWait,
		waiting:          map[string]struct{}{},
		msgIdx:           map[string][]msgSub{},
		served:           map[string]flow.EventDefinition{},
		position:         map[string]flow.Node{},
		parked:           map[string]flow.Node{},
		watchers:         map[string][]*boundaryWatch{},
		tasks:            map[string]taskEntry{},
		jobs:             map[wtasks.JobID]*track{},
		calls:            map[string]*callEntry{},
		scopeHandlers:    map[scope.DataPath][]*scopeHandlerWatch{},
		scopeInterrupted: map[scope.DataPath]bool{},
		scopes:           map[scope.DataPath]*scopeEntry{},
		iter:             map[string]*iterMirror{},
		answered:         map[string]struct{}{},
		forking:          map[string]struct{}{},
		dueScopes:        map[string]struct{}{},
		ledgers:          map[scope.DataPath][]*ledgerEntry{},
		sweeps:           map[string]*sweepRun{},
		aborts:           map[scope.DataPath]*compSweep{},
	}
}

// commitWakeInputs stores what the triggers have brought for the woken tracks. It waits for
// the scopes, because a scope decides where the results of its steps go.
func (ls *loopState) commitWakeInputs(initial []*track) error {
	for _, t := range initial {
		if len(t.wakeInput) == 0 {
			continue
		}

		if _, err := ls.inst.sc.plane.CommitResults(
			t.scopePath, t.wakeInput...); err != nil {
			return errs.New(
				errs.M("couldn't commit the input of a woken track"),
				errs.C(errorClass, errs.OperationFailed),
				errs.D(observability.AttrTrackID, t.ID()),
				errs.E(err))
		}

		t.wakeInput = nil
	}

	return nil
}

// adoptRestored applies the checkpoint-rebuilt state the loop adopts at start
// (ADR-033, §2.10): the compensation ledger, the derived composite scope
// entries (BEFORE the spawns count tracks into them), the routing states of the
// Ad-Hoc containers, the re-linked in-flight calls and the human tasks of an
// iterated activity. False means the adoption failed loud: the instance is
// abandoned and none of its tracks is spawned.
func (inst *Instance) adoptRestored(
	ctx context.Context, ls *loopState, initial []*track,
) bool {
	if inst.restoredLedgers != nil {
		ls.ledgers = inst.restoredLedgers
	}

	err := ls.adoptRestoredScopes(initial)
	if err == nil {
		err = ls.commitWakeInputs(initial)
	}

	if err == nil {
		err = ls.adoptRestoredAdHoc(initial)
	}

	if err == nil {
		err = ls.adoptRestoredCalls(ctx)
	}

	// after the scopes: registering a task resolves its eligibility triad,
	// which reads process data through the scope chain the adoption above
	// rebuilt.
	if err == nil {
		ls.adoptRestoredTasks(ctx, initial)
	}

	if err != nil {
		ls.abandon(err)

		return false
	}

	return true
}

// spawnInitial spawns the initial tracks and then resumes the restored
// compensation sweeps (ADR-033, §2.10) — after the spawns, so the handler
// tracks count into their scopes' drain accounting like live ones. False
// means the sweep adoption failed loud and terminal.
func (inst *Instance) spawnInitial(
	ctx context.Context, ls *loopState, initial []*track,
) bool {
	for _, t := range initial {
		ls.spawn(ctx, t)
	}

	if err := ls.adoptRestoredIncidents(ctx); err != nil {
		ls.abandon(err)

		return false
	}

	// The restored boundaries are armed, and the one that the wake named has
	// fired. A later visit to its activity is a new window.
	inst.firedArm = nil

	if err := ls.adoptRestoredSweeps(ctx); err != nil {
		ls.abandon(err)

		return false
	}

	// a scope with nothing live is over — the spawns above have counted every
	// restored track into its scope, so the check is over the real accounting.
	ls.drainRestoredScopes()

	return true
}

// start brings the loop to its first event: what the checkpoint holds is adopted, the
// tracks run, the handlers of the process are armed, and the request that came with a
// rebuild is applied. False means that there is nothing to run. An instance that can't
// take over what its record holds is abandoned, and the loop only waits for the steps
// that have begun.
func (inst *Instance) start(
	ctx context.Context, ls *loopState, initial []*track,
) bool {
	// A restored instance adopts its checkpoint-rebuilt state; a fresh
	// one adopts nothing and proceeds.
	if !inst.adoptRestored(ctx, ls, initial) ||
		!inst.spawnInitial(ctx, ls, initial) {
		return true
	}

	// arm the process's top-level Event Sub-Process handlers at the instance
	// root scope — they guard the whole instance's window (ADR-023, §2.10).
	ls.armScopeHandlers(ctx, rootNodes(inst), inst.sc.root)

	ls.applyPendingOps(ctx)

	return ls.loopPreflight(ctx)
}

// goesOn reports whether the loop has something to wait for.
func (ls *loopState) goesOn() bool {
	return ls.active > 0 || ls.awaitsRetry() || ls.awaitsArm() ||
		ls.awaitsOperator()
}

// awaitsOperator reports whether an incident keeps the loop alive although nothing
// runs. Without a repository there is no record to come back from, so the instance
// has to stay where the operator reaches it (ADR-036, §2.2).
func (ls *loopState) awaitsOperator() bool {
	return !ls.stopping && ls.inst.cpOwner == "" &&
		(ls.inst.openIncidents() > 0 || ls.inst.deadLetters() > 0)
}

// loop is the single owner of the Instance's lifecycle state (the tracks
// registry and the run state). Tracks never mutate that state directly — they
// emit events here, applied in order in this one goroutine, so no lock guards
// lifecycle state. The instance finishes when all tracks have ended.
func (inst *Instance) loop(ctx context.Context, initial []*track) {
	defer close(inst.loopDone)

	ls := newLoopState(inst)

	if !inst.start(ctx, ls, initial) {
		return
	}

	// The activation checkpoint (ADR-033, §2.2): the instance's first durable
	// record — created-and-running with its seeded data.
	ls.checkpointNow(ctx)
	ls.armRenewal()

	// An instance can be fully idle the moment it starts: every initial track
	// BORN parked on a held, dehydratable wait (an event-born instance whose
	// fired start leads straight to a catch; a UserTask as the entry node). No
	// event will ever arrive to trigger the post-event check below — the loop
	// would simply block forever holding goroutines it does not need — so the
	// detector runs once here too (ADR-007, §2.2).
	ls.maybeDehydrate(ctx)

	done := ctx.Done()
	for ls.goesOn() {
		done = ls.drainCancel(done)

		// the cancel may have taken the only reason to wait, and then no event
		// would come to end the select
		if !ls.goesOn() {
			break
		}

		select {
		case <-done:
			done = nil
			ls.stopAll()

		case <-ls.retryC:
			// a scheduled incident retry came due (ADR-036, §2.3): respawn, then
			// persist the new attempt under the incident transition.
			ls.applyDueIncidentRetries(ctx)
			ls.maybeCheckpoint(ctx, evIncident)

		case <-ls.renewC:
			ls.renewLease(ctx)

		case ev := <-ls.triggers():
			ls.apply(ctx, ev)
			ls.maybeCheckpoint(ctx, ev.kind)
			ls.maybeDehydrate(ctx)

		case ev := <-inst.events:
			// Lock-free attrs only (ID is immutable): this runs per event, and the
			// observability.Logger has no Enabled() gate, so the args are built even
			// at INFO. Node-level detail lives in the fire/abort logs below. A Message
			// evDeliver may carry no track, so the id is resolved defensively.
			inst.Logger().Debug("track event",
				observability.AttrInstanceID, inst.ID(),
				"kind", ev.kind.String(),
				observability.AttrTrackID, eventTrackID(ev))

			ls.apply(ctx, ev)
			ls.maybeCheckpoint(ctx, ev.kind)
			ls.maybeDehydrate(ctx)

		case <-inst.idle:
			ls.maybeDehydrate(ctx)

		case req := <-inst.taskReq:
			// A human acting on a parked UserTask (Take/Complete). Serviced on the
			// loop goroutine so authorization/validation, scope access, and the resume
			// all stay single-writer.
			ls.handleTaskRequest(ctx, req)

		case req := <-inst.jobReq:
			// A worker's terminal report (Complete/Fail) for a parked ServiceTask.
			// Serviced on the loop goroutine so the job→track resolution and the
			// resume stay single-writer, mirroring taskReq.
			ls.handleJobCompletion(req)

		case req := <-inst.callReq:
			// A watcher's report that a Call Activity's child instance ended. Serviced
			// on the loop goroutine so the output binding and the resume stay
			// single-writer, mirroring jobReq.
			ls.handleCallCompletion(req)

		case req := <-inst.incidentReq:
			// An operator incident operation (ADR-036, §2.6): retry-now, resolve,
			// drop. Serviced on the loop goroutine so the incident table, the spawns
			// and the checkpoint stay single-writer.
			ls.handleIncidentRequest(ctx, req)

		case req := <-inst.scopeReq:
			// An off-loop iteration decorator's scope request (ADR-025, §2.12): open a
			// child scope, report its position, or tear scopes down. Serviced on the
			// loop goroutine so OpenScope / seed / arm stay single-writer, mirroring
			// taskReq.
			ls.handleScopeRequest(ctx, req)
		}

		// a request may have ended a sweep or taken a token off its node too
		ls.finishAborts(ctx)
		ls.askJoins()
	}

	ls.exitLoop(ctx)
}

// triggers is the channel of the holders' triggers, or nil while the instance leaves
// memory: whoever sends one waits for the end of the loop and wakes the instance.
func (ls *loopState) triggers() <-chan trackEvent {
	if ls.dehydrating {
		return nil
	}

	return ls.inst.triggers
}

// exitLoop settles the loop's end: a dehydration or an incident park returns
// without settling — the instance is not finishing, it is waiting — and only
// a genuinely finished instance tears down, settles its final state and
// writes the terminal checkpoint.
func (ls *loopState) exitLoop(ctx context.Context) {
	inst := ls.inst

	if ls.detached {
		if ls.abandoned {
			inst.giveBack(context.WithoutCancel(ctx))
		}

		return
	}

	// Dehydration exit (ADR-007, §2.2): the loop released every goroutine while
	// idle — the instance is not finishing, it is parking. Set Dehydrated —
	// which emits the KindInstanceState/Dehydrated fact at Info (ADR-007, §2.7;
	// the wake counterpart Hydrated rides the engine's wake) — and take the
	// consistent-cut checkpoint (its tracks are now TrackDehydrated, the
	// hydration source); do NOT disarm handlers, discard ledgers, or settle a
	// terminal state — a trigger hydrates it back.
	if ls.dehydrating {
		inst.setStateDetailed(Dehydrated, ls.dehydrationDetails())
		ls.release(ctx)

		return
	}

	if ls.parkOnIncidents(ctx) {
		return
	}

	ls.finish(ctx)
}

// finish brings the instance to its end. The end is reported after its save. If the
// record belongs to another engine, the instance hasn't finished here at all. If the end
// can't be saved, it is reported all the same, and whoever waits for it is told so
// (ADR-033, §2.8).
func (ls *loopState) finish(ctx context.Context) {
	inst := ls.inst

	if !ls.stopping {
		if err := ls.leftAtJoins(inst.sc.root); err != nil {
			inst.fail(err)
			ls.stopping = true
		}
	}

	// the main flow is done — disarm any still-armed Event Sub-Process handlers
	// (ADR-023, §2.10): a normal completion never runs drop, so root-scope
	// handlers are torn down here; idempotent if a terminate already dropped
	// them.
	ls.disarmAllScopeHandlers()

	// the enclosing scope of every remaining ledger — the instance itself — is
	// finishing: the eligibility window closes, remaining entries discard
	// (ADR-006, §2.3).
	ls.breakOffSweeps(inst.sc.root, "")
	ls.discardLedgers(inst.sc.root)

	// The result, at the one moment after the last token ended (ADR-040, §2.9):
	// a normal completion reads the declared outputs; a required one the flow
	// never produced faults the instance here, in the existing terminal shape —
	// Terminated, LastErr set, no result.
	if !ls.stopping {
		if err := ls.collectOutputs(); err != nil {
			inst.fail(err)
			ls.stopping = true
		}
	}

	final := Completed
	if ls.stopping {
		final = Terminated
	}

	// WithoutCancel: a Terminate arrives BY canceling ctx, and the terminal
	// record is the one write that must not be lost to that cancellation.
	switch ls.saveEnd(context.WithoutCancel(ctx), final) {
	case saveLost:
		ls.detach()

		return

	case saveUndecided, saveImpossible:
		inst.unsavedEnd.Store(true)
	}

	inst.setState(final)

	// The instance is genuinely FINISHED — release anyone waiting on
	// completion. A released instance doesn't come here: it has not finished,
	// it has merely stopped occupying goroutines (ADR-007, §2.1).
	inst.markSettled()
}

// interrupt ends one track from outside: an interrupting event, or the cancel of
// the scope it runs in. Called only on the loop goroutine.
//
// The track's goroutine notices the cancel later, and until then its state still
// reads as live. A checkpoint written in between must not carry it, or a restart
// would bring the interrupted work back beside the flow that replaced it; that is
// what the mark is for.
//
// What the track waits for goes with it at once, and not when its goroutine
// reports its end: until then a message, a completed task or a boundary would be
// spent on a dead activity, and a crash would leave a called instance running with
// nobody to stop it.
//
// A restored track has no cancel until it is spawned, and a track spawned before
// it may already interrupt it.
func (ls *loopState) interrupt(t *track) {
	t.cancelRun()

	// a dead track has nothing at a join, and it has no position
	if _, live := ls.position[t.ID()]; live {
		ls.withdrawArrival(t)
	}

	delete(ls.parked, t.ID())

	// a running track may have moved on already, and the event of that move needs the
	// position for the compensation ledger
	if !t.running {
		cancelAtJoin(t)
		ls.dropPosition(t.ID())
	}

	ls.flipNotParked(t)
	// not the context of the track, which has just been canceled
	ls.cleanupTask(context.Background(), t)
	ls.cleanupJob(t)
	ls.cleanupCall(t)
	ls.disarmBoundaries(t.ID())
}

// continuations are the events by which a track goes on with its work.
var continuations = set.New(
	evFork, evParked, evWaiting, evTaskWaiting, evJobWaiting, evCallWaiting)

// scopeThrows are the events that a track throws at the scope it runs in.
var scopeThrows = set.New(
	evScopeTerminate, evTransactionCancel, evEscalate, evCompensate)

// settled adjusts an event that a track sent before it noticed that it was
// interrupted, and reports whether the event still counts. Work it would begin is
// dropped, and a failure is only its end: nobody is left to catch it.
func (ls *loopState) settled(ev trackEvent) (trackEvent, bool) {
	// an interrupted track doesn't fork, but it owes no branches either
	if ev.kind == evFork {
		delete(ls.forking, ev.track.ID())
	}

	if ev.track == nil || !ev.track.interrupted {
		return ev, true
	}

	if ev.kind == evFailed {
		ev.kind = evEnded
	}

	if ev.track.scopeGone && scopeThrows.Has(ev.kind) {
		ls.inst.Logger().Warn("a throw of a canceled scope is dropped",
			observability.AttrTrackID, ev.track.ID(),
			observability.AttrScopePath, string(ev.track.scopePath),
			"event", ev.kind.String())

		return ev, false
	}

	return ev, !continuations.Has(ev.kind)
}

// spawn registers a track, adds it to the read snapshot, counts it active, and
// runs it in its own goroutine. Called only on the loop goroutine.
//
// A track of a stopping instance, or one interrupted before its turn, isn't
// started: a restored instance knows all its tracks before the first of them runs.
func (ls *loopState) spawn(ctx context.Context, t *track) {
	ls.inst.tracks[t.ID()] = t
	ls.inst.addToSnap(t)

	if ls.stopping || t.interrupted {
		// no end will be reported, so the holds of a restored wait go here, and the
		// subscriptions of a wait that was armed with the track
		t.releaseHolds()
		t.withdrawWait(t.currentStep().node)
		ls.withdrawRestoredTask(ctx, t)
		t.stop()
		t.updateState(TrackCanceled)

		return
	}

	ls.active++
	t.running = true
	t.scopeID = ls.runIDOf(t.scopePath)
	ls.incScope(t)

	// Seed the track's initial position on the loop goroutine, BEFORE its run goroutine starts
	// (the `go` below). The track has no other goroutine yet, so this read is sequential — not
	// a Rule-2 cross-read; every later move arrives as evMoved.
	ls.position[t.ID()] = t.currentStep().node

	// A track that begins already parked (a start-event waiter, or a UserTask
	// reached as the initial node) is recorded here — on the loop goroutine,
	// before its run goroutine starts — so it is in `waiting` (and its message
	// defs are in msgIdx) before any evDeliver can target it. Mid-run waits emit
	// evWaiting from checkNodeType instead.
	ls.recordBornWaiter(ctx, t)

	// Per-track cancellable context, derived here on the loop goroutine so
	// t.cancel is loop-owned — the loop is the sole caller that interrupts a
	// single track for an interrupting boundary (ADR-018, §2.2). inst.ctx stays
	// the parent, so instance terminate (inst.cancel) still cascades to every
	// track. Set BEFORE armBoundaries: an arm-time-true interrupting Conditional
	// boundary fires during arming and cancels the host at once (ADR-006, §2.7).
	tctx, cancel := context.WithCancel(ctx)
	t.cancel = cancel

	// Arm any boundary guarding the track's initial node — on the loop
	// goroutine, before its run goroutine starts — so the watcher exists before
	// the activity can complete or fire. Subsequent moves arm via evMoved. A
	// non-activity initial node (a StartEvent) is a no-op.
	ls.armBoundaries(ctx, t, t.currentStep().node)

	// run the track and report back to the loop. A track that reached a
	// synchronizing join without completing it ends its goroutine in
	// AwaitingMerge — reported as evAwaiting, not evEnded, so the loop keeps
	// it as awaiting (its run() will not resume).
	go func(t *track) {
		defer cancel()

		t.run(tctx)

		ls.inst.emit(trackEvent{kind: trackEndKind(t), track: t})
	}(t)
}

// applyPendingOps runs the operator requests that rode a rebuild, BEFORE the
// park decision — so neither is lost to an immediate re-park. A parked
// instance has no loop to receive them, which is why they travel with the
// rebuild instead of being delivered to one.
func (ls *loopState) applyPendingOps(ctx context.Context) {
	inst := ls.inst

	// An incident op: a retry/resolve spawns tracks that keep the loop alive,
	// a drop parks again — either way the op is applied first.
	if req := inst.pendingIncidentOp; req != nil {
		inst.pendingIncidentOp = nil
		ls.handleIncidentRequest(ctx, *req)
	}

	// A cancel. stopAll — not inst.Cancel — is what makes it stick: it sets
	// ls.stopping, which maybeDehydrate checks, so the instance cannot park
	// again before observing the request. Canceling the context alone would
	// race the re-park and be lost exactly as the pre-rebuild cancel was.
	if req := inst.pendingCancel; req != nil {
		inst.pendingCancel = nil

		ls.stopAll()

		if req.resp != nil {
			req.resp <- nil
		}
	}
}

// stopAll moves the instance to Terminating (once) and signals every live
// track to stop. Called only on the loop goroutine.
func (ls *loopState) stopAll() {
	if ls.stopping {
		return
	}

	ls.stopping = true
	ls.inst.setState(Terminating)
	ls.stopTracks()
	ls.drop()
}

// stopTracks ends every track. A step that ignores the cancellation runs to its end.
func (ls *loopState) stopTracks() {
	for _, t := range ls.inst.tracks {
		// withdraw any engine-level holds this wait registered: the instance is
		// finishing, so neither its deadlines nor its subscriptions may outlive it.
		t.releaseHolds()

		t.stop()
		// Cancel the track context so a running ctx-honoring activity (a ServiceTask
		// blocked in Exec) is interrupted — stopIt is only checked between nodes, not
		// mid-Exec (the cooperative cancellation of ADR-018, §2.2). On the
		// abort/fault paths the instance ctx is already canceled, so this is a no-op
		// there (CancelFunc is idempotent). A restored track that spawn has not
		// reached yet has nothing to cancel.
		if t.cancel != nil {
			t.cancel()
		}
		// Wake a track parked on evtCh: the loop is its sole sender, so closing here is
		// safe and doubles as teardown. stopIt covers the between-node path, t.cancel() the
		// running one, the closed channel the parked one.
		close(t.evtCh)
	}
}

// drop tears down the loop-owned maps when the instance stops (stopAll): after stop
// no track is dispatched to (a parked track is woken by its closed evtCh, not an
// evDeliver), so waiting/msgIdx are dropped to prevent a send on a closed channel;
// the position/join view is no longer consulted; parked UserTasks are withdrawn; and
// the worker-job registry is dropped — a terminating instance's jobs are no longer
// resumable, the enqueued jobs stay with the dispatcher (ADR-021, §2.4).
func (ls *loopState) drop() {
	ls.withdrawAllTasks()
	// terminate every in-flight Call Activity's child before dropping the
	// registry: a child instance runs under the engine's context (not the
	// parent's), so a terminating parent does NOT auto-cancel it — the cascade
	// is explicit (ADR-023, §2.7).
	for _, entry := range ls.calls {
		entry.child.Terminate()
	}

	ls.forget()
}

// forget clears what the loop knows of the running instance, and gives up what the
// engine watches for it.
func (ls *loopState) forget() {
	clear(ls.waiting)
	clear(ls.msgIdx)
	ls.conds = nil
	ls.retryC = nil
	for path := range ls.scopes {
		ls.removeScope(path)
	}

	clear(ls.scopeInterrupted)
	clear(ls.position)
	clear(ls.parked)
	clear(ls.tasks)
	clear(ls.jobs)
	clear(ls.calls)
	// a boundary over an open incident has no running track to report its end
	for id := range ls.watchers {
		ls.disarmBoundaries(id)
	}
	// unregister every armed Event Sub-Process handler's hub waiter — the
	// instance is terminating, or it does not belong to this engine any more.
	ls.disarmAllScopeHandlers()
}

// apply applies one track→loop event to the loop-owned state on the loop
// goroutine. Called only by loop().
func (ls *loopState) apply(ctx context.Context, ev trackEvent) {
	// what no branch has taken goes back to the broker (ADR-006, §2.4)
	defer ev.reply(eventproc.ErrNotTaken)

	ls.settleFiredWait(ctx, ev)

	if trackEnds.Has(ev.kind) {
		ev.track.running = false
	}

	if ls.detached {
		ls.applyDetached(ev)

		return
	}

	ls.applyOwned(ctx, ev)
	ls.finishAborts(ctx)
	ls.askJoins()
}

// applyOwned is apply for an instance that this engine has.
func (ls *loopState) applyOwned(ctx context.Context, ev trackEvent) {
	ev, ok := ls.settled(ev)
	if !ok {
		return
	}

	switch ev.kind {
	case evFork:
		ls.spawnForks(ctx, ev)

	case evMoved:
		// the position belongs to the activity that the track has left
		delete(ls.iter, ev.track.ID())
		ls.applyMoved(ctx, ev)

	case evEnded:
		// the track has done its work. What follows may end its scope, and that would
		// close its incident as overtaken.
		ls.closeIncidentsAtTheEnd(ev.track)

		// the end of a compensation handler advances its sweep, before the standard
		// accounting
		ls.compensationTrackEnded(ctx, ev.track)
		ls.active--
		delete(ls.iter, ev.track.ID())
		ls.decScope(ctx, ev.track)
		ls.flipNotParked(ev.track)
		ls.clearPosition(ev.track)
		// a track that ended WITHOUT its wait firing — canceled by an interrupting
		// boundary, most often — still owns whatever that wait held, and a deadline
		// or subscription outliving the wait it belongs to would wake a later cycle
		// for a track that no longer exists. A normal completion already released
		// on delivery, and releaseHolds is idempotent, so this is a no-op there.
		ev.track.releaseHolds()
		// a track that ended while owning a parked UserTask (canceled by an
		// interrupting boundary or instance terminate) has its task withdrawn and
		// dropped. A normal completion already removed it.
		ls.cleanupTask(ctx, ev.track)
		// a track that ended while owning a parked worker job drops its job entry
		// (the enqueued job stays with the dispatcher — the engine has no withdraw;
		// a late report finds no job entry and is refused, ADR-021, §2.4).
		ls.cleanupJob(ev.track)
		// a track that ended while owning an in-flight Call Activity terminates its
		// child (the cascade — the child ends with the caller) and drops the entry;
		// a late watcher report then finds no entry and is dropped (ADR-023, §2.7).
		ls.cleanupCall(ev.track)
		// the track's run() returned — its activity window (if any) is over, so
		// tear down the boundaries that guarded it.
		ls.disarmBoundaries(ev.track.ID())

	case evAwaiting:
		ls.applyAwaiting(ctx, ev.track)

	case evMerged:
		ls.applyMerged(ev)

	case evParked:
		ls.applyParked(ev)

	case evFailed:
		ls.applyFailed(ctx, ev)

	case evWaiting, evWaitArmed, evTaskWaiting, evJobWaiting, evCallWaiting,
		evDeliver, evDataCommit, evDehydrated:
		// the wait/deliver plane — parks, deliveries, and the signals that
		// re-evaluate or resume them; sub-dispatched to keep apply under the
		// complexity limit (the applyParked precedent).
		ls.applyWaitPlane(ctx, ev)

	case evBoundary:
		ls.applyBoundary(ctx, ev)

	case evScopeHandlerFire:
		// a scope-armed Event Sub-Process handler's trigger fired — the scope-level
		// peer of evBoundary (ADR-023, §2.10).
		ls.applyHandlerFire(ctx, ev)

	case evEscalate, evCompensate:
		// a non-fault throw propagation: an escalation walks the scope chain
		// (ADR-023, §2.6), a compensation resolves against the completion ledger
		// (ADR-026, §2.2); neither tears down the throwing track.
		ls.applyThrowPropagation(ctx, ev)

	case evScopeTerminate, evTransactionCancel:
		// an end event inside a sub-process resolved loop-locally — sub-dispatched
		// to keep apply under the complexity limit (the applyThrowPropagation
		// precedent).
		ls.applyScopeAbort(ctx, ev)

	case evGiveUp, evTerminate:
		ls.applyStop(ev)
	}
}

// applyAwaiting handles a track that has reached a synchronizing join and did not complete
// it: its goroutine has returned, so it is no longer active, but it is retained as awaiting
// until the join fires (ADR-005, §2.4). Its token is still Alive at the join, so it STAYS
// in position (not in parked — AwaitingMerge is a Parallel join, not the AwaitSync
// reachability park), unless the track was canceled meanwhile. The index entry is cleared
// so that it never outlives the track. Called only from apply.
func (ls *loopState) applyAwaiting(ctx context.Context, t *track) {
	ls.active--

	// before the scope is asked what is left in it
	if t.interrupted {
		cancelAtJoin(t)
		ls.clearPosition(t)
	}

	ls.decScope(ctx, t)
	ls.clearMsgIdx(t)
}

// applyStop ends the work of the whole instance.
func (ls *loopState) applyStop(ev trackEvent) {
	if ev.kind == evGiveUp {
		ls.giveUp(ev.err)

		return
	}

	// a Terminate End Event was reached — abnormally terminate the instance.
	// stopAll sets stopping, tears down parked/between-node tracks, and cancels
	// each track's context to interrupt a running activity. It does NOT touch active:
	// the terminate track's own evEnded (FIFO-after this event) accounts for it.
	ls.stopAll()
}

// applyMoved handles a track's step onto its next node. Called only from apply.
func (ls *loopState) applyMoved(ctx context.Context, ev trackEvent) {
	// the track advanced onto a new node — update the loop-owned position view and
	// clear any parked-at-join record (moving ⟹ not parked anymore). The track left
	// its previous node, so tear down any boundaries that guarded it there and arm
	// those guarding the new node. Moving off a node is its successful completion —
	// if it is a leaf with a Compensation boundary, it enters the completion ledger
	// (ADR-026, §2.1; a failed node arrives as evFailed, so only successes ledger).
	if departed := ls.position[ev.track.ID()]; departed != nil {
		ls.recordLeafCompletion(ev, departed)
	}
	ls.disarmBoundaries(ev.track.ID())
	ls.position[ev.track.ID()] = ev.node
	ls.joinsDue(ev.track.ID())
	delete(ls.parked, ev.track.ID())
	ls.armBoundaries(ctx, ev.track, ev.node)
	// a retry attempt moving past its incident's node closed the incident — the
	// retry succeeded (ADR-036, §2.3).
	ls.closeIncidentsOnProgress(ev.track)

	if ev.owed {
		ev.track.movesOwed.Add(-1)
	}

	if ev.forks {
		ls.forking[ev.track.ID()] = struct{}{}
	}
}

// applyScopeAbort dispatches the scope-local end-event resolutions: a scoped
// Terminate kills only its own scope while the parent continues (ADR-023,
// §2.5); a Transaction Cancel aborts its enclosing Transaction — compensate
// the completed activities, terminate the residuals, exit via the Cancel
// boundary (ADR-028, §2.3). Called only by apply, on the loop goroutine.
func (ls *loopState) applyScopeAbort(ctx context.Context, ev trackEvent) {
	switch ev.kind {
	case evScopeTerminate:
		ls.terminateScope(ctx, ev.track.scopePath)

	case evTransactionCancel:
		ls.cancelTransaction(ctx, ev.track)
	}
}

// applyWaitPlane dispatches the wait/deliver-plane events (parks,
// deliveries, the commit signal, the scope open) — the apply sub-switch.
// Called only by apply, on the loop goroutine.
func (ls *loopState) applyWaitPlane(ctx context.Context, ev trackEvent) {
	switch ev.kind {
	case evDehydrated:
		// a track's long-wait goroutine was released: account it out, retain its
		// wait record.
		ls.applyDehydrated(ev.track)

	case evWaiting:
		ls.onWaiting(ctx, ev)

	case evWaitArmed:
		// the parked track's holders are registered — nothing to apply; the loop
		// tail's maybeDehydrate is what this event is for.

	case evTaskWaiting:
		// a UserTask parked as a human task — register + announce it.
		ls.onTaskWaiting(ctx, ev)

	case evJobWaiting:
		// a worker-dispatched ServiceTask parked — bind its input, enqueue the job,
		// and record it so the worker's report can resume it.
		ls.onJobWaiting(ctx, ev)

	case evCallWaiting:
		// a Call Activity parked — resolve its inputs at the caller's scope, launch
		// the child instance, and record it so the watcher's completion report can
		// resume the track.
		ls.onCallWaiting(ctx, ev)

	case evDeliver:
		ls.dispatchToParked(ctx, ev)

	case evDataCommit:
		// a node's frame commit changed data — sweep the armed conditionals:
		// re-evaluate the due ones, fire on false→true edges in arming order.
		ls.sweepConditionals(ctx, ev.changes)
	}
}

// onWaiting records a track that parked on its evtCh as parked-and-undelivered and
// indexes its Message catch defs → track. Skipped during shutdown: a parked track
// is then woken by its closed evtCh, not an evDeliver, and recording it would risk
// a send on the closed channel. Runs on the loop goroutine.
func (ls *loopState) onWaiting(ctx context.Context, ev trackEvent) {
	if ls.stopping {
		return
	}

	ls.waiting[ev.track.ID()] = struct{}{}

	for _, id := range ev.msgDefIDs {
		ls.addMsgSub(id, msgSub{
			track: ev.track, ord: ev.ord, iterProc: ev.iterProc, key: ev.msgKey,
		})
	}

	// arm the track's conditional subscriptions AFTER it is recorded parked, so
	// an arm-time fire can deliver through the normal parked-dispatch contract.
	// The subscribed node rides the emit.
	ls.armConditionalsAt(ctx, ev.track, ev.node)
}

// msgSub is one waiting subscription for a message definition (ADR-006,
// §2.9.3): the parked track and the iteration correlation of the waiting execution.
type msgSub struct {
	track *track
	// iterProc is the decorator that takes the message for the iteration ord. It is
	// nil if the track itself waits.
	iterProc iterProcessor
	key      messageKey
	// ords are the ordinals of the iterations the wait belongs to, the outer ones
	// first. A wait without a key has none.
	ords []int
	ord  int
}

// addMsgSub records the message subscription of a waiting execution. Ambiguity refuses
// loud: a SECOND subscription for one definition when either entry is keyless
// leaves delivery with no rule to pick by — a modeling error the instance
// faults on rather than an arbitrary pick (ADR-006, §2.9.3). Runs on the loop
// goroutine.
func (ls *loopState) addMsgSub(id string, sub msgSub) {
	subs := ls.msgIdx[id]

	for _, s := range subs {
		if s.track == sub.track && s.ord == sub.ord {
			return // re-parked — already indexed
		}
	}

	// keyless means NO DECLARATION (an empty name) — never an
	// evaluated value that happens to be "": an iteration whose split
	// item is the empty string is correlated like any other, and
	// reading it as keyless would fault a well-formed model.
	if len(subs) > 0 && (sub.key.name == "" || subs[0].key.name == "") {
		ls.inst.fail(errs.New(
			errs.M("message definition %q has %d concurrent waiters but "+
				"no iteration correlation on every one of them — "+
				"delivery would be ambiguous (declare "+
				"WithIterationCorrelation on the catch)",
				id, len(subs)+1),
			errs.C(errorClass, errs.InvalidState)))
		ls.stopAll()

		return
	}

	if sub.key.name != "" {
		sub.ords = ls.inst.iterationOrdinals(sub.track.scopePath)

		if sub.iterProc != nil {
			sub.ords = append(sub.ords, sub.ord)
		}
	}

	ls.msgIdx[id] = append(subs, sub)
}

// resolveMsgSub picks the ONE subscription an arriving message serves
// (ADR-006, §2.9.2): a single keyless subscription routes directly; keyed
// subscriptions route by deriving the declared key's envelope-side value and
// matching it — no match leaves every waiter parked for the next message. Of
// several that match, the one with the lowest ordinals gets it (ADR-006,
// §2.9.3), as with the holders of a released instance. All subscriptions of
// one definition belong to one catch, so they have one key. Runs on the loop
// goroutine.
func (ls *loopState) resolveMsgSub(
	ctx context.Context, subs []msgSub, eDef flow.EventDefinition,
) (msgSub, bool) {
	if len(subs) == 0 {
		return msgSub{}, false
	}

	if len(subs) == 1 && subs[0].key.name == "" {
		return subs[0], true
	}

	derived, ok := ls.inst.corr.deriveNamed(ctx, eDef, subs[0].key.name)

	var first *msgSub

	for i, sub := range subs {
		if ok && derived == sub.key.value &&
			(first == nil || slices.Compare(sub.ords, first.ords) < 0) {
			first = &subs[i]
		}
	}

	if first == nil {
		ls.inst.Logger().Debug("no iteration waits for the message",
			observability.AttrInstanceID, ls.inst.ID(),
			observability.AttrEventDefinitionID, eDef.ID())

		return msgSub{}, false
	}

	return *first, true
}

// dispatchToParked sends a fired event to its parked-and-undelivered track. The target is
// ev.track for a Signal/Timer evDeliver, or, for a track-less Message evDeliver, the wait
// that dispatchMessage finds. On a match the flip (flipNotParked on first delivery) makes
// deferred choice atomic: a later event for the same track finds it absent and is dropped (a
// losing Event-Based-gateway arm or a duplicate fire). The loop is the sole sender to evtCh,
// and the single buffered slot keeps this send from blocking it. Called only by loop(), so
// it touches the loop-owned maps without a lock.
func (ls *loopState) dispatchToParked(ctx context.Context, ev trackEvent) {
	if ev.track == nil {
		if ls.dispatchMessage(ctx, ev.eDef) {
			ev.taken()
		}

		return
	}

	if _, parked := ls.waiting[ev.track.ID()]; !parked {
		return // losing arm / already delivered → drop
	}

	ls.flipNotParked(ev.track)
	ev.track.evtCh <- ev.eDef
}

// dispatchMessage hands a message to the one execution that it is for (ADR-006, §2.9.2),
// found by the id of the definition, and by the iteration correlation if several wait. If
// none waits any more, it reports false, and the message goes back to the broker (ADR-006,
// §2.4). One whose correlation does not match this conversation or a waiting iteration is
// dropped. That is gated here, on the loop goroutine, the sole owner of instance
// conversation state: the execution stays parked for the next message (ADR-017, §2).
func (ls *loopState) dispatchMessage(
	ctx context.Context, eDef flow.EventDefinition,
) bool {
	id := eDef.ID()

	// two waits at one node, in two iterations of an outer activity, are two
	// subscribers, and the hub gives each the same message
	if ls.served[id] == eDef {
		return true
	}

	waits := ls.msgIdx[id]
	if len(waits) == 0 {
		return false // a losing arm, or the wait has got its event already
	}

	sub, ok := ls.resolveMsgSub(ctx, waits, eDef)
	if !ok {
		return true
	}

	if _, parked := ls.waiting[sub.track.ID()]; !parked {
		return false
	}

	// Before the delivery: the receiver goes on at once, and its next wait needs the keys.
	if ls.inst.corr.validateAndAssociate(ctx, eDef) {
		return true
	}

	if sub.iterProc != nil && !ls.deliverToIteration(sub, id, eDef) {
		return false // its activity has ended meanwhile
	}

	ls.served[id] = eDef

	if sub.iterProc == nil {
		ls.flipNotParked(sub.track)
		sub.track.evtCh <- eDef
	}

	return true
}

// deliverToIteration hands a message to the decorator of the iteration that waits for it
// (ADR-006, §2.9.5) and ends this wait. The track stays parked while another iteration of
// its activity waits: it is one entry that stands for all of them. It reports false if the
// iteration doesn't wait any more.
func (ls *loopState) deliverToIteration(
	sub msgSub, id string, eDef flow.EventDefinition,
) bool {
	ls.msgIdx[id] = slices.DeleteFunc(ls.msgIdx[id], func(s msgSub) bool {
		return s.track == sub.track && s.ord == sub.ord
	})

	taken := sub.iterProc.deliverTo(sub.ord, eDef)

	if !slices.ContainsFunc(ls.msgIdx[id], func(s msgSub) bool {
		return s.track == sub.track
	}) {
		ls.flipNotParked(sub.track)
	}

	return taken
}

// flipNotParked removes tr from the parked set and clears its message-index and
// armed-conditional entries — the atomic flip that makes deferred choice
// single-winner: a later event for tr finds it absent and is dropped. Also used on
// track end so no entry outlives its track.
func (ls *loopState) flipNotParked(tr *track) {
	delete(ls.waiting, tr.ID())
	ls.clearMsgIdx(tr)
	ls.clearConds(tr.ID())
}

// clearMsgIdx removes every subscription of tr, so a fired message can no
// longer resolve to a track that has flipped out of waiting or ended; tr's
// iteration key leaves the hub-facing filter with it.
func (ls *loopState) clearMsgIdx(tr *track) {
	for id, subs := range ls.msgIdx {
		kept := subs[:0]

		for _, sub := range subs {
			if sub.track != tr {
				kept = append(kept, sub)
			}
		}

		if len(kept) == 0 {
			delete(ls.msgIdx, id)

			continue
		}

		ls.msgIdx[id] = kept
	}

	ls.inst.corr.dropIterKey(tr.ID())
}

// clearPosition drops tr from the loop-owned position and parked views — a dead track
// (Ended / Failed / Merged-absorbed) no longer holds a token, so it must not count as an
// occupied node or a parked-at-join arrival.
func (ls *loopState) clearPosition(tr *track) {
	ls.dropPosition(tr.ID())
	delete(ls.parked, tr.ID())
}

// noneLabel marks an absent subject (a track-less event, a nil node) in log
// and fact attributes.
const noneLabel = "<none>"

// eventTrackID returns the subject track's id for logging, or noneLabel for a track-less
// Message evDeliver (its target is resolved later via msgIdx).
func eventTrackID(ev trackEvent) string {
	if ev.track == nil {
		return noneLabel
	}

	return ev.track.ID()
}

// nodeIDOf returns n.ID(), or noneLabel for a nil node — a defensive guard for log lines that
// read the loop-owned position map, where a miss yields a nil flow.Node.
func nodeIDOf(n flow.Node) string {
	if n == nil {
		return noneLabel
	}

	return n.ID()
}

// trackEndKind classifies a track that returned from run() into the loop event
// kind: evDehydrated if its wait was released, evAwaiting if it parked at a
// synchronizing join, evFailed if a node error left it TrackFailed (the loop then
// has it caught, opens an incident or faults the instance, ADR-036, §2.1), else
// the normal evEnded.
func trackEndKind(t *track) trackEventKind {
	switch {
	case t.inState(TrackDehydrated):
		return evDehydrated

	case t.inState(TrackAwaitingMerge):
		return evAwaiting

	case t.inState(TrackFailed):
		return evFailed

	default:
		return evEnded
	}
}

// drainCancel records a cancellation the loop can ALREADY see, before any
// further terminal-event accounting. `select` chooses uniformly among ready
// cases (Go spec), so a canceled — and therefore permanently ready — done can
// lose every turn while evEnded drives ls.active to zero; the loop would then
// exit with ls.stopping false and settle Completed for an instance that was
// torn down (ADR-001, §4.6). Returns nil once canceled, so the check costs
// nothing afterwards.
func (ls *loopState) drainCancel(done <-chan struct{}) <-chan struct{} {
	if done == nil {
		return nil
	}

	select {
	case <-done:
		ls.stopAll()

		return nil

	default:
		return done
	}
}

// loopPreflight decides the loop's entry after the initial spawns. A restored
// incident instance may start with no live track at all — its continuations
// are the incident records: scheduled retries drive it into the loop, an
// operator-waiting one parks again without settling, and only a truly empty
// instance completes. It also arms the incident-retry timer (a restored
// deadline may already be due). Reports whether the loop should run.
func (ls *loopState) loopPreflight(ctx context.Context) bool {
	ls.rearmIncidentRetryTimer()

	// A cancel that came with the rebuild must reach the settling exit: an
	// instance with nothing but incidents would otherwise park again and lose
	// the request (ADR-013, §2.3).
	if ls.active > 0 || ls.stopping {
		return true
	}

	if ls.inst.openIncidents() == 0 && ls.inst.deadLetters() == 0 {
		ls.finish(ctx)

		return false
	}

	if ls.awaitsRetry() || ls.awaitsArm() {
		return true
	}

	// it leaves memory again, with the record that it came from
	ls.inst.giveBack(context.WithoutCancel(ctx))

	return false
}

// parkOnIncidents is the loop's incident exit (ADR-036, §2.2): when every
// remaining continuation is an open incident, the instance is not finishing —
// it is waiting for a retry or an operator. Like the dehydration exit: no
// settle, no handler teardown, no ledger discard; the incident records carry
// the continuations. A stopping instance settles normally — a terminate
// overrides waiting. Reports whether the loop parked.
func (ls *loopState) parkOnIncidents(ctx context.Context) bool {
	if ls.stopping ||
		(ls.inst.openIncidents() == 0 && ls.inst.deadLetters() == 0) {
		return false
	}

	ls.release(ctx)

	return true
}

// release writes the last record of an instance that leaves memory, without an owner. A
// stop of the engine doesn't keep it back, or the others would wait for the lease to end.
func (ls *loopState) release(ctx context.Context) {
	ls.releasing = true
	ls.checkpointNow(context.WithoutCancel(ctx))
}

// failFromTrack surfaces a TrackFailed track's error as an instance failure: it
// records lastErr via Instance.fail (which also cancels the ctx so sibling tracks
// stop) and calls stopAll so the Terminating flag is set synchronously. When this
// is the last active track the ctx cancel alone would race the active--→loop-exit
// and the instance would settle on Completed instead of Terminated; stopAll makes
// the terminal state deterministic. Runs on the loop goroutine, the single writer
// of lastErr.
func (ls *loopState) failFromTrack(t *track) {
	err := t.lastErr
	if err == nil {
		err = errs.New(
			errs.M("track %s failed", t.ID()),
			errs.C(errorClass, errs.OperationFailed))
	}

	ls.inst.fail(err)
	ls.stopAll()
}

// spawnForks builds and spawns one track per extra forked outgoing flow, runs
// each via spawn, and stops it immediately if the instance is already stopping.
// A build error is recorded and triggers stopAll. Called only from the loop
// goroutine.
func (ls *loopState) spawnForks(ctx context.Context, ev trackEvent) {
	for _, s := range ev.succs {
		nt, err := newTrack(s.node, ls.inst, ev.track)
		if err != nil {
			// A fork target that can't be built is a genuine instance fault —
			// route it through fail() (the single logging fault boundary,
			// ADR-022, §2.3) instead of storing lastErr silently, mirroring
			// failFromTrack / armBoundaries. fail() also cancels the ctx.
			ls.inst.fail(err)
			ls.stopAll()

			return
		}

		// the new track reached its node via a sequence flow; record it so a
		// synchronizing-join target knows the arriving incoming flow. A
		// Router-chosen successor carries none and leaves it nil.
		nt.steps[0].inFlow = s.inFlow
		nt.trailing = maps.Clone(ev.track.trailing)

		ls.inst.trackCount.Add(1)
		ls.spawn(ctx, nt)

		if ls.stopping {
			nt.stop()
		}
	}
}

// applyParked records a track that blocked at a reachability join (OR-join) in the
// loop-owned parked view and rechecks it (ADR-017, §2). Its goroutine is alive, so
// active is unchanged. Two guards:
//   - during shutdown stopAll has cleared the view and joins do not fire while
//     terminating; a late park is woken by ctx.Done(), not recorded here (mirrors
//     evWaiting);
//   - the track must still be live in the position view. If it is absent, the
//     completing arrival's evMerged was applied FIRST and already merged this
//     co-arriving track at the join (clearing its position) — its fate is settled, so
//     recording it now would re-insert a stale parked entry.
//
// Extracted from apply to keep that switch under the complexity limit. Called
// only from apply.
func (ls *loopState) applyParked(ev trackEvent) {
	if ls.stopping {
		return
	}

	if _, live := ls.position[ev.track.ID()]; !live {
		return
	}

	ls.parked[ev.track.ID()] = ev.node

	// the arrival may complete the join, or a never-taken branch may already be
	// unreachable: the join decides after this event
	if ls.takeArrival(ev.track, ev.node) {
		ls.joinsDue(ev.track.ID())
	}
}

// applyFailed handles a track failure on the loop goroutine (ADR-018, §2.4). It
// first tries to catch a typed BpmnError at an Error boundary on the failing
// activity (matchErrorBoundary, run before clearPosition so position still holds
// the failing node): a match routes to the boundary's exception flow and the
// instance runs on. An uncaught failure opens an incident or faults the instance
// (ADR-036, §2.1). Unless an incident opened, the track is then cleared from the
// loop-owned views and its boundaries disarmed; an incident keeps both (ADR-036,
// §2.4). Called only from apply.
func (ls *loopState) applyFailed(ctx context.Context, ev trackEvent) {
	ls.dropUnattached(ctx, ev.track)

	// By ADR-036, §2.4 the other iterations go on beside the failed one. They can't yet,
	// because a retry runs the whole activity again (#339), so their tasks are withdrawn:
	// nobody would take the results.
	ls.cleanupTask(ctx, ev.track)

	caught := ls.catchError(ctx, ev.track)

	incident := false

	// an Error boundary interrupts the step: if this was a retry, the model has
	// decided what the operator would have (ADR-036, §2.4).
	if caught {
		// if it was a compensation handler with a boundary event of its own, its sweep is
		// still there and goes on (ADR-026, §2.11)
		ls.endHandler(ctx, ev.track.ID(), observability.PhaseFailed)
		ls.closeIncidentsOvertaken(ctx, ev.track.ID())
	}

	if !caught {
		ls.reportUncaught(ev.track)

		// The failure taxonomy: an invariant violation denies the engine's own
		// state; an Error End Event's uncaught throw is the model's own verdict;
		// and a CHILD instance propagates every uncaught failure across the call
		// boundary — to its caller the whole called process is a single task, and
		// the incident arises only at the top-level call node. All three keep the
		// fatal path; every other uncaught failure — technical or an activity's
		// uncaught BpmnError — becomes a durable incident and the instance runs on.
		if isInvariantFailure(ev.track.lastErr) ||
			isModeledErrorEnd(ev.track) ||
			ls.inst.parentInstanceID != "" {
			ls.markFailing(ev.track)
			ls.failFromTrack(ev.track)
			ls.endHandler(ctx, ev.track.ID(), observability.PhaseFailed)
		} else {
			ls.raiseIncident(ctx, ev.track)
			incident = true

			// the raise is a persist point of its own (ADR-036, §2.5): evFailed is not
			// in checkpointTransitions, so the incident checkpoint is requested
			// explicitly under its own kind.
			ls.maybeCheckpoint(ctx, evIncident)
		}
	}

	ls.active--

	// An open incident pins its scope (ADR-036, §2.2): retry re-enters against
	// that data, so the scope must not drain while the incident holds it. The
	// deferred release is part of the incident's close (the resolution slice).
	if !incident {
		ls.decScope(ctx, ev.track)
	}

	ls.flipNotParked(ev.track)

	// An incident-holding node keeps its recorded position and its armed
	// boundaries (ADR-036, §2.4): the node was entered and did not complete, so
	// an SLA timer must keep ticking against it and an interrupting boundary
	// may still overtake it.
	if !incident {
		ls.clearPosition(ev.track)
	}

	// The wait of a failed track is over. Its boundaries stay held over an incident.
	ev.track.endHeldWait()

	if !incident {
		ls.disarmBoundaries(ev.track.ID())
	}
}

// applyMerged flips the tracks the surviving track absorbed at a synchronizing
// join to Merged (their token projects Consumed). It resolves the absorbed ids
// against the loop-owned tracks map; the awaiting goroutines have already
// returned, so the loop is the sole writer of their state. Called only from the
// loop goroutine.
func (ls *loopState) applyMerged(ev trackEvent) {
	survivor := ev.track.ID()

	for _, id := range ev.mergedIDs {
		m := ls.inst.tracks[id]
		if m == nil {
			continue
		}

		ev.track.keepCommonTrailing(m)

		m.mergedInto.Store(&survivor)
		m.updateState(TrackMerged)

		// the absorbed track is now dead (Merged) — drop it from the loop-owned position/
		// parked views so it stops counting as occupied or parked.
		ls.clearPosition(m)

		// Wake the merged track unconditionally. If it is parked at a
		// reachability/Complex join (AwaitSync) it resumes and returns; if it has
		// not yet reached the park select, the buffered(1) signal waits for it; if
		// it already returned (Parallel AwaitingMerge) the signal is simply never
		// read. Gating this on "is it AwaitSync now" races the track's own
		// transition into AwaitSync and could miss it, hanging the instance.
		m.parkCh <- struct{}{}
	}

	if ev.owed {
		ev.track.movesOwed.Add(-1)
	}
}

// recheckJoins re-evaluates every reachability join at which a token of one of the scopes
// waits (ADR-005, §2.10, fixing Camunda 7's arrival-only hang). Each join is asked once
// for each scope. Called only by askJoins.
func (ls *loopState) recheckJoins(scopeIDs map[string]struct{}) {
	type joinInScope struct{ nodeID, scopeID string }

	seen := map[joinInScope]bool{}

	// parked holds exactly the AwaitSync tracks (id → join node), so the loop reads its own
	// view instead of scanning inst.tracks for the state cross-goroutine.
	for id, node := range ls.parked {
		t := ls.inst.tracks[id]
		if t == nil {
			continue
		}

		if _, due := scopeIDs[t.scopeID]; !due {
			continue
		}

		key := joinInScope{nodeID: node.ID(), scopeID: t.scopeID}
		if seen[key] {
			continue
		}

		seen[key] = true
		ls.recheckJoin(node, t)
	}
}

// recheckJoin re-evaluates a reachability join (OR-join) at which t waits against the
// live token positions of the scope of t (ADR-005, §2.4.1) and fires it when no un-marked
// incoming flow can still receive a token (ADR-005, §2.10), or — for a complex
// (activation) join — aborts the instance when the rule is unsatisfiable (ADR-005,
// §2.11). stopAll is the loop's terminate
// action, invoked on an abort so termination does not race the resulting track-end
// events (inst.fail alone only cancels ctx, leaving `stopping` unset). Called only
// from the loop goroutine.
func (ls *loopState) recheckJoin(node flow.Node, t *track) {
	// The loop-owned position/parked maps drive BOTH the in-transit guard and the reachability
	// the decision below uses (joinPositions), so they can't disagree — and neither reads a
	// track cross-goroutine. An imminent arrival — a live token already on the join node but
	// not yet parked (between its evMoved onto the join and its evParked) — is invisible to
	// the backward reachability (it sits at the excluded join) and is not yet marked. Defer:
	// its own evParked asks the join again once it parks.
	occupied, inTransit := joinPositions(
		node, ls.expectedAt(node, t.scopeID), ls.parked)
	if inTransit {
		return
	}

	fc := fixedFlowChecker{occupied: occupied, links: ls.inst.joinGraph().links}

	switch j := node.(type) {
	case exec.ActivationJoin:
		// Complex gateway: the loop owns the fire/abort decision (with guard
		// evaluation). A token that leaves can only make the activation unsatisfiable — never
		// newly fire it — so the abort path lives here; firing resumes the parked
		// survivor via fireOrJoin.
		dec, err := j.Recheck(t.scopeID,
			ls.inst.guardEval(ls.inst.ctx, t.scopePath), fc)

		switch {
		case err != nil:
			ls.inst.fail(err)
			ls.stopAll()

		case dec.Aborted:
			ls.inst.fail(
				errs.New(
					errs.M("complex gateway activation rule is unsatisfiable"),
					errs.C(errorClass, errs.InvalidState),
					errs.D(observability.AttrNodeID, node.ID())))
			ls.stopAll()

		case dec.Fired:
			ls.markTrailing(node, t.scopeID, dec)
			ls.fireOrJoin(dec.Survivor, dec.Merged)
		}

	case exec.ReachabilityJoin:
		if complete, survivor, merged := j.Recheck(t.scopeID, fc); complete {
			ls.fireOrJoin(survivor, merged)
		}
	}
}

// fireOrJoin completes a reachability join: applyMerged flips the absorbed tracks to
// Merged and wakes any that are parked; here we only resume the survivor's blocked
// goroutine into the node. parkCh is buffered(1), so the signal never blocks the
// loop. Called only from the loop goroutine.
func (ls *loopState) fireOrJoin(survivorID string, merged []string) {
	survivor := ls.inst.tracks[survivorID]
	if survivor == nil {
		return
	}

	ls.inst.Logger().Debug("synchronizing join fired",
		observability.AttrInstanceID, ls.inst.ID(),
		observability.AttrNodeID, nodeIDOf(ls.position[survivorID]),
		observability.AttrTrackID, survivorID,
		"merged", len(merged))

	survivor.markSurvivor()
	// until it leaves the join nobody knows where it goes, so the tokens that stay there
	// wait for it as for one that is on its way (joinPositions)
	delete(ls.parked, survivorID)
	ls.applyMerged(trackEvent{track: survivor, mergedIDs: merged})

	survivor.parkCh <- struct{}{}
}

// applyDehydrated accounts a track that returned in TrackDehydrated (ADR-007,
// §2.1): its long-wait goroutine was released. It decrements the active count
// like any terminal event, but — unlike evEnded/evAwaiting — RETAINS every
// piece of the track's bookkeeping (position, waiting/msgIdx registries, scope
// counter): the wait is held externally and a trigger re-materializes the track
// as a continuation fork. The goroutine is gone; the record stays. The track
// argument is ignored.
func (ls *loopState) applyDehydrated(_ *track) {
	ls.active--
}

// dehydrateTrack releases a parked track's goroutine (ADR-007, §2.1): it
// closes the track's dehydrateCh, which the parked run() select observes to
// exit in TrackDehydrated. Called only on the loop goroutine. The track record
// and its wait registries are left intact; the goroutine's return emits
// evDehydrated.
func (ls *loopState) dehydrateTrack(t *track) {
	close(t.dehydrateCh)
}

// maybeDehydrate releases the instance's goroutines when it is FULLY IDLE
// (ADR-007, §2.2): every live track is parked on a Dehydratable wait that an
// engine holder has taken, or hosts a scope whose body is, no short-lived
// internal work is outstanding, and the capture guards are clear. It releases
// the goroutine of each such track, which ends in TrackDehydrated; the loop
// drains the resulting evDehydrated events to ls.active == 0 and the tail parks
// the instance.
//
// Any of these keeps the instance resident:
//   - it has no checkpointing, or an interaction pins it;
//   - the message that it was brought back for isn't delivered yet;
//   - a wait or a boundary is un-held, or a wait is non-dehydratable;
//   - a track executes, is parked at a join or has a trigger on its way, or an
//     iteration is busy;
//   - a fork, a call or a compensation sweep is in flight;
//   - an Event Sub-Process handler is armed that only this loop can fire;
//   - it has an open or a dead-lettered incident, which parks it in its own way.
func (ls *loopState) maybeDehydrate(ctx context.Context) {
	inst := ls.inst
	if inst.cpOwner == "" || ls.dehydrating || ls.stopping ||
		len(ls.forking) > 0 || inst.pinnedResident() || ls.firedWait != nil {
		return
	}

	// the capture guards: a cut can't be taken mid-construct.
	if len(ls.calls) > 0 || len(ls.sweeps) > 0 {
		return
	}

	// An OPEN INCIDENT owns the park (ADR-036, §2.2). The loop's tail tries
	// dehydration before parkOnIncidents, so the two exits are not mutually
	// exclusive by position — a failing track ends TrackIncident, which is
	// absent from liveTrackStates and therefore read as a terminal record, and
	// its composite HOST parked on the drain does not disqualify the instance.
	// So the guard has to be stated: an instance waiting for a retry or an
	// operator parks as itself, with the incident records carrying its
	// continuations, and not as Dehydrated.
	if ls.inst.openIncidents() > 0 || ls.inst.deadLetters() > 0 {
		return
	}

	if ls.handlersArmed() {
		return
	}

	parked := ls.dehydratableParked(ctx)
	if parked == nil {
		return // not fully idle, or nothing to release
	}

	ls.dehydrating = true
	for _, t := range parked {
		ls.dehydrateTrack(t)
	}
}

// dehydrationDetails describes the residency transition for the operator
// (ADR-007, §2.7): WHAT the instance is waiting on and how many waits, plus
// the point of the whole feature — it now holds zero goroutines. "How many of
// my instances are dehydrated, and on what" is the question this fact exists
// to answer, so counting transitions is not enough. Names and counts only,
// never payload.
func (ls *loopState) dehydrationDetails() map[string]string {
	kinds := set.New[string]()
	waits := 0

	for _, t := range ls.inst.tracks {
		if !t.inState(TrackDehydrated) {
			continue
		}

		waits++

		kinds.Add(waitKindOf(t.currentStep().node))
	}

	names := kinds.All()
	sort.Strings(names)

	return map[string]string{
		"wait_kinds": strings.Join(names, ","),
		"waits":      strconv.Itoa(waits),
		"goroutines": "0",
	}
}

// waitKindOf names the kind of wait a node parks on, for the residency facts.
// A node's own trigger names it where there is one; everything else falls back
// to the node's Go type, which reads well enough for an operator (UserTask,
// EventBasedGateway, …).
func waitKindOf(node flow.Node) string {
	if en, ok := node.(flow.EventNode); ok {
		kinds := set.New[string]()
		for _, d := range en.Definitions() {
			kinds.Add(string(d.Type()))
		}

		if names := kinds.All(); len(names) > 0 {
			sort.Strings(names)

			return strings.Join(names, "+")
		}
	}

	return strings.TrimPrefix(fmt.Sprintf("%T", node), "*")
}

// dehydratableParked returns the parked tracks to release when the instance is
// fully idle, or nil if it is not: every live track must be a held, dehydratable
// TrackWaitForEvent (an executing/join-parked track, or an un-held/
// non-dehydratable wait, disqualifies the whole instance).
func (ls *loopState) dehydratableParked(ctx context.Context) []*track {
	inst := ls.inst

	var parked, hosts []*track

	for _, t := range inst.tracks {
		switch {
		case t.inState(TrackWaitForEvent):
			// A track already DISPATCHED to is not idle, even though its state
			// still reads WaitForEvent: the flip to Ready happens on the track's
			// own goroutine when it consumes the event. dispatchToParked clears
			// the waiting entry BEFORE the send, so this is the loop-owned
			// "a trigger is already on its way" signal. Releasing here would
			// leave the track selecting between a closed dehydrateCh and a full
			// evtCh — and a lost trigger every time the former won.
			if _, stillParked := ls.waiting[t.ID()]; !stillParked {
				return nil
			}

			// Every ARMED BOUNDARY guarding this track must be HELD (ADR-007, §2.4). A
			// boundary watch is not a track, so it never reaches waitReleasable — yet
			// an unheld one dies with the released instance, and "approve within 24h
			// or escalate" would simply never escalate. This is the same per-arm rule
			// an Event-Based Gateway already applies to its arms, at the granularity a
			// boundary needs. The kinds that resolve directly — Error, Escalation,
			// Compensation, Cancel — never enter this map at all (armOne skips
			// them), so they cost no residency; a loop-owned Conditional watch is
			// never holdable and correctly keeps its instance resident.
			if !ls.boundariesHeld(t.ID()) {
				return nil
			}

			// AN ITERATION OF A FAN-OUT IS WORKING. The track reads
			// WaitForEvent because its other iterations are parked, and its
			// single `waiting` entry stands for all N — so neither says that
			// one of them has just been handed a completion and is running.
			//
			// It cannot leave `waiting` to signal this the way a lone
			// dispatch does: that entry is what later deliveries are gated
			// on, and dropping it on the first would drop every one after
			// (dispatchToIterations states the same rule from the other side).

			if t.iterationsBusy() {
				return nil
			}

			if !ls.waitReleasable(ctx, t) {
				return nil
			}

			parked = append(parked, t)

		case t.inState(TrackDehydrated):
			// already released (a partial prior pass) — retained record.

		case !liveTrackStates[t.currentState()]:
			// terminal (Ended/Merged/Canceled/Failed) — a retained record.
			//
			// Asked BEFORE the executor question below, and the order is
			// load-bearing: a track's terminal state is the last word on
			// whether it is doing anything, while its executor answers
			// from the other goroutine and can lag. A host canceled by an
			// interrupting boundary still reports awaitScope until its own
			// goroutine processes the cancel — and releasing it there would
			// record it as dehydrated instead of canceled.

		case t.awaits() == awaitScope:
			// A host parked for its body's drain is NOT doing work — the body's own
			// tracks are, and they answer for themselves in the arms above. In the
			// default arm it would disqualify its whole instance, and an iterated
			// Sub-Process holding parked User Tasks would pin it for as long as the
			// approvals take (ADR-025, §2.13).
			//
			// Its boundaries still have to be held, for the same reason a
			// parked track's do: an unheld boundary dies with the released
			// instance, and "approve within 24h or escalate" would never
			// escalate. The guarded activity here is the composite itself.
			if !ls.boundariesHeld(t.ID()) {
				return nil
			}

			// Released, but NOT counted as a reason to release. A host
			// holds no wait — ADR-007, §2.4 is per-WAIT — so nothing
			// external can wake it, and an instance whose only "wait" is
			// a scope host would park on a drain that was about to
			// arrive from inside. It rides along with the body's waits
			// or it does not go at all.
			hosts = append(hosts, t)

		default:
			// live but not a long wait (executing, or a join barrier) — the
			// instance is doing work; stay resident.
			return nil
		}
	}

	// at least one REAL wait, or there is nothing to hydrate this instance
	// back: a released instance wakes on a trigger, and only a held wait
	// has one.
	if len(parked) == 0 {
		return nil
	}

	// a track that has ended reads as terminal before the loop has applied its
	// end: until then its scope is open and its host waits in the record. The
	// loop still counts it, and looks again after the event.
	if ls.active != len(parked)+len(hosts) {
		return nil
	}

	return append(parked, hosts...)
}

// waitReleasable reports whether a parked track's wait is both eligible
// (its node declares Dehydratable) and wakeable (an engine holder exists).
func (ls *loopState) waitReleasable(ctx context.Context, t *track) bool {
	node := t.currentStep().node

	// the current implementors (UserTask, catches, EBG, ServiceTask) decide
	// from element data alone and ignore re; a data-driven decision that needs
	// it would thread a real environment here.
	d, ok := node.(renv.Dehydratable)
	if !ok || !d.Dehydratable(ctx, nil) {
		return false
	}

	if ls.inst.waitHeld != nil && ls.inst.waitHeld(t) {
		return true
	}

	// The element SAYS it may be released but nothing can wake it (ADR-007,
	// §2.4). Staying resident is the safe answer — never a lost trigger — but
	// it is silent by nature: the instance simply never releases, and an
	// operator has no way to tell a deliberate choice from a missing holder.
	// So say so, once per park, naming the node.
	ls.inst.Logger().Debug(
		"a dehydratable wait has no holder — the instance stays resident",
		observability.AttrInstanceID, ls.inst.ID(),
		observability.AttrTrackID, t.ID(),
		observability.AttrNodeID, node.ID(),
		observability.AttrNodeName, node.Name(),
		"wait_kind", waitKindOf(node))

	return false
}

// failInvariant faults the instance on a broken engine-internal contract and
// stops every track. It returns false so a bool-returning caller can `return
// ls.failInvariant(...)` in one line — the shape the diff-coverage gate excludes
// as unreachable.
func (ls *loopState) failInvariant(format string, args ...any) bool {
	ls.inst.fail(errs.Invariant(format, args...))
	ls.stopAll()

	return false
}
