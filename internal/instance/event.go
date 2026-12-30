package instance

import (
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// trackEvent is a message a track sends to the Instance event loop, which is
// the sole owner of instance lifecycle state. Tracks never mutate that state
// directly — they emit these and loop() applies them in order.
type trackEvent struct {
	node         flow.Node
	eDef         flow.EventDefinition
	track        *track
	taskID       string
	escCode      string
	compRef      string
	mergedIDs    []string
	compSnapshot []data.Data

	// iterLocal is the ITERATION's own data, carried with an announcement so its
	// eligibility is resolved in the data context that iteration runs in
	// (ADR-025, §2.15).
	//
	// It has to travel: eligibility is assessed ONCE, when the task is
	// announced, and at that moment the iteration has no frame — parking
	// happens before its node executes. Without it a performer expression
	// resolves at the activity's scope, where the per-iteration element is
	// not visible, and every iteration of a fan-out names the same people or
	// nobody at all.
	iterLocal []data.Data
	succs     []successor
	msgDefIDs []string
	condDefs  []*events.ConditionalEventDefinition
	// iterProc is the decorator that holds the wait of an evWaiting, if the waiting
	// execution is an iteration of a leaf activity (ADR-006, §2.9.5), and nil otherwise.
	// The loop routes, and the decorator hands the event to its iteration.
	iterProc iterProcessor
	// msgKey is the iteration correlation of an evWaiting (ADR-006, §2.9.3).
	msgKey messageKey
	// arm names the boundary that an engine-level holder fires, when the event
	// comes from one. nil otherwise.
	arm *heldArm
	// handler is the armed Event Sub-Process of an evScopeHandlerFire. Its node wouldn't
	// say which scope it guards.
	handler *scopeHandlerWatch
	// answer takes what the loop says of a message, once (see Instance.askTaken). nil for
	// every other event.
	answer chan error
	// err is the reason of an evGiveUp.
	err     error
	changes []data.Change
	// ord is the ITERATION a capability wait belongs to, when the parking
	// activity iterates (ADR-020, §2.12). Zero for a lone activity, which is
	// also iteration 0's ordinal — the two are indistinguishable here and do
	// not need distinguishing: a lone activity has exactly one execution, so
	// "iteration 0" names it correctly.
	ord      int
	compWait bool
	forks    bool
	// owed says that the move or the merge is counted in track.movesOwed.
	owed bool
	kind trackEventKind
}

// message returns the message that the event brings, whichever way it came, or nil.
func (ev *trackEvent) message() flow.EventDefinition {
	eDef := ev.eDef
	if ev.arm != nil {
		eDef = ev.arm.eDef
	}

	if !isMessage(eDef) {
		return nil
	}

	return eDef
}

// taken answers that the message is served, or is for nobody in this instance and dropped
// (ADR-006, §2.4). Only the first answer counts.
func (ev *trackEvent) taken() { ev.reply(nil) }

// reply answers for the message of the event, if it brings one that nobody has answered
// for yet.
func (ev *trackEvent) reply(err error) {
	select {
	case ev.answer <- err:
	default: // answered already, or nobody asks
	}
}

// messageKey is the iteration correlation of a wait: the name of the declared key and
// the value of this execution. Without a name there is none.
type messageKey struct {
	name, value string
}

// iterProcessor is the decorator's dispatch face, as the LOOP sees it. Narrow on
// purpose: the loop learns which execution awaits something, never how many iterations
// the activity holds, or of what kind (ADR-025, §2.13a).
type iterProcessor interface {
	deliverTo(ord int, eDef flow.EventDefinition) bool
}

// successor is one next step for a track: the node to run and, when the token
// reached it over a sequence flow, that flow. inFlow is nil for a step chosen
// without one — an Ad-Hoc Router names an activity directly (ADR-035, §2.2),
// so there is no arrival branch to record, and a synchronizing join reading
// inFlow correctly sees none.
type successor struct {
	node   flow.Node
	inFlow *flow.SequenceFlow
}

// succsOf maps outgoing sequence flows to successors — the flow-driven half of
// the succession seam, where every step carries the flow it arrived on.
func succsOf(flows []*flow.SequenceFlow) []successor {
	ss := make([]successor, 0, len(flows))
	for _, f := range flows {
		ss = append(ss, successor{node: f.Target().Node(), inFlow: f})
	}

	return ss
}

// trackEventKind enumerates the track→loop event kinds.
type trackEventKind uint8

// trackEventKindNames is the kind→name table, keyed by the constant so it stays
// correct if the iota block is reordered. Keep it in sync with that block below.
var trackEventKindNames = [...]string{
	evFork:              "fork",
	evEnded:             "ended",
	evAwaiting:          "awaiting",
	evMerged:            "merged",
	evParked:            "parked",
	evFailed:            "failed",
	evWaiting:           "waiting",
	evDeliver:           "deliver",
	evMoved:             "moved",
	evBoundary:          "boundary",
	evTerminate:         "terminate",
	evGiveUp:            "giveUp",
	evTaskWaiting:       "taskWaiting",
	evJobWaiting:        "jobWaiting",
	evDataCommit:        "dataCommit",
	evScopeTerminate:    "scopeTerminate",
	evCallWaiting:       "callWaiting",
	evScopeHandlerFire:  "scopeHandlerFire",
	evEscalate:          "escalate",
	evCompensate:        "compensate",
	evTransactionCancel: "transactionCancel",
	evDehydrated:        "dehydrated",
	evIncident:          "incident",
	evWaitArmed:         "waitArmed",
}

// String returns the lower-case event-kind name for logging.
func (k trackEventKind) String() string {
	if int(k) >= len(trackEventKindNames) {
		return "unknown"
	}

	return trackEventKindNames[k]
}

const (
	// evFork: build one new track per extra active outgoing flow (ev.succs). It
	// follows the evMoved of the same step.
	evFork trackEventKind = iota
	// evEnded: a track's run() has returned.
	evEnded
	// evAwaiting: a track reached a synchronizing join, did not complete it,
	// and its goroutine returned — it is retained as a record (AwaitingMerge).
	evAwaiting
	// evMerged: the surviving track absorbed the listed awaiting tracks at a
	// synchronizing join (flip them to Merged, fold their lineage in).
	evMerged
	// evParked: a track blocked at a reachability join (OR-join), suspending its
	// goroutine. Unlike evAwaiting, the goroutine is alive (blocked), so it is NOT
	// decremented from the active count; the loop rechecks the join and may signal
	// the track to resume (survivor) or return (merged). ADR-005, §2.10.
	evParked
	// evFailed: a track's run() returned in TrackFailed (its node execution errored).
	// The loop gives the error to an Error catcher; uncaught, it becomes an incident
	// or fails the instance (ADR-036, §2.1). A plain evEnded would let the instance
	// complete silently.
	evFailed
	// evWaiting: a track entered TrackWaitForEvent and parked on its evtCh. Emitted BEFORE the
	// catch node registers its hub waiters so the loop records the track as
	// parked-and-undelivered before any evDeliver can target it; the loop adds it to the
	// waiting set and indexes its msgDefIDs (Message catch defs) → track (ADR-017, §2).
	evWaiting
	// evDeliver: a producer handed a fired event (eDef) to the loop (ADR-017, §2). A
	// track-carried evDeliver (Signal/Timer via track.ProcessEvent) targets ev.track directly;
	// a track-less one (Message via Instance.ProcessEvent) is resolved through the
	// msgEDef→track index and correlation-gated before the flip. The loop dispatches to the
	// track's evtCh iff it is parked-and-undelivered, else drops it (the losing arm of an
	// Event-Based gateway / a duplicate fire / a correlation mismatch). An iteration
	// decorator's one carries its track and iterProc, for a Message too.
	evDeliver
	// evMoved: a track advanced onto a new node (ev.node carries it). The loop sets its own
	// position view (position[track] = node) so reachability and joins read the loop-owned map
	// instead of the track's currentStep cross-goroutine (ADR-017, §2). ev.forks says that the
	// token has forked too, and that the evFork is still to come.
	evMoved
	// evBoundary: a boundary event fired over its guarded activity (ev.node is the boundary,
	// ev.track the guarded host). Emitted by a boundaryWatch off the hub goroutine; the loop
	// arbitrates the completion-vs-fire race, cancels the host track if the boundary interrupts,
	// and continues on the boundary's flow (ADR-018, §2.1). The boundary-watch peer of evDeliver.
	// A holder's trigger comes through FireBoundary and carries only ev.arm.
	evBoundary
	// evTerminate: a Terminate End Event was reached (ADR-006, §2.2). Instance.Terminate emits
	// it onto the loop's own channel — the single-writer lane every signal uses — and the loop
	// abnormally terminates the instance (stopAll). Emitted from the terminate track before its
	// own evEnded, so FIFO guarantees stopping is set first; it carries no track and does NOT
	// touch the active count (the terminate track's evEnded accounts for it).
	evTerminate

	// evGiveUp: the engine drops an instance that it has claimed and rebuilt, and
	// gives it back to the group (ADR-033, §2.8). err is the reason.
	evGiveUp
	// evTaskWaiting: a track reached a UserTask and parked it as a human task (ev.taskID is the
	// minted task id, ev.node the UserTask). The loop records it in the task registry and
	// announces it to the TaskDistributor; completion arrives later via a taskReq (ADR-020,
	// §2.1). It is the human-task peer of evWaiting — the UserTask registers no hub waiter.
	evTaskWaiting
	// evJobWaiting: a track reached a worker-dispatched ServiceTask and parked it (ev.taskID is
	// the minted JobID, ev.node the ServiceTask). The loop binds the operation input from scope,
	// enqueues a job on the WorkerDispatcher, and records jobID → track; the worker's terminal
	// report arrives later via a jobReq and resumes the track (ADR-021, §2.1). It is the
	// external-worker peer of evTaskWaiting — the ServiceTask registers no hub waiter.
	evJobWaiting
	// evDataCommit: a node's frame commit produced a non-empty changed-path set (ev.changes;
	// ev.node the committing node, ev.track the committing track). Emitted only when the
	// snapshot precomputed HasConditionals, so a conditional-free process never pays for it.
	// The loop sweeps its armed conditionals: re-evaluate those whose dependency statement
	// is absent or overlaps the diff, fire on a false→true edge, apply fires in arming order
	// (ADR-006, §2.7).
	evDataCommit
	// evScopeTerminate: a Terminate End Event was reached INSIDE a sub-process (ev.track is
	// the terminating track; its scope path names the dying scope). The loop cancels only
	// that scope's tracks, closes it, and resumes the parked host — the parent continues
	// (ADR-023, §2.5). A root-scope Terminate keeps evTerminate/stopAll.
	evScopeTerminate
	// evCallWaiting: a track reached a Call Activity and parked it (ev.node is the
	// CallActivity). The loop resolves the declared inputs at the caller's scope, launches
	// the child instance through the ProcessInvoker, records the call → track, and starts a
	// watcher that reports the child's completion via a callReq to resume the track (ADR-023,
	// §2.7). It is the child-instance peer of evJobWaiting — a Call Activity registers no hub
	// waiter and parks for a whole child instance, not one job.
	evCallWaiting
	// evScopeHandlerFire: a scope-armed Event Sub-Process handler's trigger fired
	// (ev.handler is its watch, ev.eDef the fired definition). Emitted by a
	// scopeHandlerWatch off the hub goroutine (or the loop-local conditional sweep).
	// The loop cancels the enclosing scope and runs the handler in it — the
	// scope-level peer of evBoundary (ADR-023, §2.10).
	evScopeHandlerFire
	// evEscalate: an escalation throw (Escalation Intermediate Throw or End
	// Event) raised a non-critical escalation on ev.track (ev.escCode is the
	// code). Emitted from the throwing node's Exec via renv.Escalate, BEFORE the
	// throwing track's own evMoved/evEnded, so FIFO lets the loop resolve the
	// escalation first. The loop walks ev.track's scope chain to the innermost
	// matching catcher — an Escalation boundary or event-sub-process start
	// (ADR-023, §2.6). Unlike evFailed it does NOT tear down the throwing track:
	// the token continues (Intermediate Throw) or ends normally (End Event) on
	// its own; only an interrupting catcher cancels its scope. Unmatched at the
	// root, it is logged (not faulted, never silently dropped, ADR-006, §2.2).
	evEscalate
	// evCompensate: a Compensation throw asked for compensation of completed
	// work (ev.compRef targets one activity, "" the enclosing scope; ADR-026,
	// §2.2). Emitted by the wait-throw's park (compWait=true — ev.track is
	// parked and the loop resumes it when the sweep drains) or by
	// renv.Compensate for a fire-and-forget throw (compWait=false). The loop
	// resolves it directly against the completion ledger — reverse completion
	// order, sequential handlers; unresolved is logged, never a fault (ADR-026,
	// §2.6).
	evCompensate
	// evTransactionCancel: a Cancel End Event was reached inside a Transaction
	// Sub-Process (ev.track is the aborting track). The loop aborts the enclosing
	// Transaction scope — compensate completed activities, terminate residuals,
	// exit via the Cancel boundary (ADR-028, §2.3). Resolved loop-locally, never
	// through the hub; mirrors evScopeTerminate.
	evTransactionCancel
	// evDehydrated: a track's run() returned in TrackDehydrated — its long-wait
	// goroutine was released (ADR-033, §2.4). Decrements ls.active like the
	// other terminal events, but the track is RETAINED as a live record (its
	// wait is held externally), not torn down.
	evDehydrated
	// evIncident: the loop turned a track failure into an incident (ADR-036,
	// §2.5) — the loop's own signal, used to gate the incident-raise checkpoint
	// (it is one of checkpointTransitions).
	evIncident
	// evWaitArmed: a parked track finished registering its wait's waiters and
	// holders. Applied as a no-op; it exists so the loop tail re-runs
	// maybeDehydrate AFTER the holder is in place. evWaiting must precede that
	// registration (a synchronously fired event has to find the track recorded
	// as parked), so the loop's first dehydration check can run before the wait
	// is holdable — and, with evMoved emitted before the wait is declared,
	// nothing else would arrive to re-run it. A composite host that waits for
	// its body emits it for the same reason.
	evWaitArmed
)
