// Track represents a single execution flow of a process.
// Every process has one or more entry points (e.g., events or nodes with no
// incoming sequence flows). These entry points become the beginning of a
// track.
//
// A track starts execution from a start node.
//
//   - If a node awaits an event to continue, its event definition is
//     registered in the instance, and the track state changes to TrackAwaitEvent.
//     Once the event is sent to the track via ProcessEvent, the track continues.
//
//   - Node execution is a single Execute step: the track loads the node's
//     incoming data, runs the node's Exec, and uploads its outgoing data. On
//     success, Exec returns a list of outgoing flows.
//
// If the number of outgoing flows is not zero, they are processed as follows:
//
//   - The first flow becomes the next step of the track.
//     If there is a cyclic flow to the node itself, the first one will
//     be the next step of the track. If there is more than one cyclic flow,
//     GoBPM has no mechanism to set priority between them.
//
//   - For the rest of the outgoing flows, new child tracks are created and
//     added to the instance.
//
//   - The token in the track splits according to the number of flows. The first
//     token is assigned to the current track for the next step, and the rest
//     are assigned to the newly created child tracks.
//
// If there are no outgoing flows, the track ends and the token dies.
//
// ## Human interaction
//
// If a node needs to interact with a human, it should support the
// interactor.HumanTask interface.
//

package instance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub/waiters"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/msgflow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/set"
	"github.com/dr-dobermann/gobpm/pkg/tasks"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
)

// trackState represent the state of the whole track
type trackState uint8

// Track state constants define the possible states of a track during
// process execution.
const (
	// TrackCreated represents a newly created track
	TrackCreated trackState = iota
	// TrackReady represents a track ready for execution
	TrackReady

	// Intermediate
	// TrackExecutingStep represents a track currently executing a step
	TrackExecutingStep
	// TrackProcessStepResults represents a track processing step results
	TrackProcessStepResults
	// TrackWaitForEvent represents a track waiting for an event
	TrackWaitForEvent
	// TrackAwaitingMerge represents a track that reached a synchronizing join,
	// did not complete it, and whose goroutine has returned — it is retained as
	// a record until the join fires (ADR-005, §2.4). Its token projects Alive.
	TrackAwaitingMerge
	// TrackAwaitSync is the reachability-join (OR-join) counterpart of
	// TrackAwaitingMerge: the track parked at a converging InclusiveGateway or
	// ComplexGateway and may yet be **resumed** as the survivor (or merged away)
	// once the loop's reachability recheck fires the join (ADR-005, §2.10 and
	// §2.11). Its token projects Alive.
	TrackAwaitSync

	// Final statuses
	// TrackMerged represents a track that has been merged
	TrackMerged
	// TrackEnded represents a track that has ended normally
	TrackEnded
	// TrackCanceled represents a track that has been canceled
	TrackCanceled
	// TrackFailed represents a track that has failed
	TrackFailed

	// TrackDehydrated represents a track whose long wait was externalized and
	// whose goroutine has RETURNED (ADR-007, §2.1) — terminal for the
	// goroutine, NOT for the flow: the wait outlives the goroutine as the loop's
	// bookkeeping and the checkpoint record, and a trigger re-materializes it as
	// a continuation fork. Retained as a live record (like TrackAwaitingMerge);
	// its token projects Alive at the wait node.
	TrackDehydrated

	// TrackIncident represents a track whose technical failure raised an
	// incident (ADR-036, §2.2): terminal for the track — the incident record
	// carries the continuation, and a retry is a fresh track spawned from it,
	// never a resumption. While the incident is open the node's token stays
	// visible and the track's boundaries stay armed.
	TrackIncident

	// TrackIterating represents a track whose activity is running its node MORE
	// THAN ONCE — a Multi-Instance or a Standard Loop (ADR-025, §2.13b.1e). It
	// is a live, working state, like TrackExecutingStep, and it exists because
	// an activity is ONE step of its token however many instances run it:
	// without it, each instance's execution would report a step of its own, and
	// a decorator would have to reach into every instance and suppress the
	// transition.
	//
	// Per-instance executions fall BELOW this state's granularity — the machine
	// simply does not accept a step transition while a track is iterating (see
	// stepTransitionsVisible). What each instance is doing travels as attributes
	// rather than as states (ADR-025, §2.13b.1f).
	TrackIterating

	// TrackHostingScope represents a track whose activity has forked its
	// token into a child scope and is waiting for that scope to drain — an
	// embedded Sub-Process (ADR-025, §2.13b.1e).
	//
	// It reads as EXECUTING today, which is the same defect ADR-025, §2.13
	// named one level down and fixed only inside the runtime: "parked for a
	// child's drain was, from outside the runner's own stack,
	// indistinguishable from executing". The executor learned the
	// difference; the token never did. It is NOT a wait in the
	// TrackWaitForEvent sense — nothing external will wake it, its own body
	// will — which is why it is a state of its own rather than a reuse.
	TrackHostingScope
)

// String returns the human-readable name of the track state.
func (t trackState) String() string {
	return []string{
		"TrackCreated",
		"TrackReady",
		"TrackExecutingStep",
		"TrackProcessStepResults",
		"TrackWaitForEvent",
		"TrackAwaitingMerge",
		"TrackAwaitSync",
		"TrackMerged",
		"TrackEnded",
		"TrackCanceled",
		"TrackFailed",
		"TrackDehydrated",
		"TrackIncident",
		"TrackIterating",
		"TrackHostingScope",
	}[t]
}

// stepState describes the state of the single tack step currently executing
// or previously executed.
type stepState uint8

const (
	// StepCreated represents a newly created step state.
	StepCreated stepState = iota
	// StepStarted represents a step that has been started.
	StepStarted
	// StepExecuting represents a step that is currently executing.
	StepExecuting
	// StepAwaitsResults represents a step awaiting results.
	StepAwaitsResults
	// StepEnded represents a step that has ended.
	StepEnded
	// StepFailed represents a step that has failed.
	StepFailed
)

// String returns the human-readable name of the step state.
func (ss stepState) String() string {
	return []string{
		"Created",
		"Started",
		"Executing",
		"AwaitsResults",
		"Ended",
		"Failed",
	}[ss]
}

// stepInfo keeps information about single track step
type stepInfo struct {
	node flow.Node
	// inFlow is the sequence flow the track traversed to reach this node (nil
	// for an entry node). A synchronizing join reads its id to record which
	// incoming flow delivered the arriving token.
	inFlow *flow.SequenceFlow
	state  stepState
	// joined says that the token is past the synchronization of the join at node: it is
	// the survivor. It holds until the token leaves the node.
	joined bool
}

// execHandle carries an activityExec through an atomic.Pointer — the
// interface value needs a concrete box to live in.
//
// node is what the executor was built FOR. The handle outlives a single call
// (arrival resolves it, execution reuses it), so a reader has to be able to
// tell whether the executor it finds belongs to the step it is asking about:
// a track that advanced would otherwise be handed the previous node's
// executor and re-run it.
type execHandle struct {
	e    activityExec
	node flow.Node
}

// track processed single line of the process from start noed or
// from fork of sequence flow.
type track struct {
	lastErr error
	ctx     context.Context
	hist    atomic.Pointer[[]stepUpdate]
	// exec is the executor currently running this track's step, or nil between
	// steps. The track's OWN goroutine writes it; the LOOP reads it to ask what
	// the activity awaits (ADR-025, §2.13) — which is why it is atomic and why
	// the answer comes from the executor rather than from a mirror the loop
	// would have to keep in step.
	//
	// A pointer to a one-field struct because the value is an interface:
	// atomic.Pointer needs a concrete type to point at.
	exec       atomic.Pointer[execHandle]
	instance   *Instance
	cancel     context.CancelFunc
	miState    *miState
	mergedInto atomic.Pointer[string]
	// results are what the iterations of the current activity have given to its
	// declared result; the loop records them.
	results atomic.Pointer[resultAssembly]
	// trailing are the Complex joins that have fired without this token. Loop-owned.
	trailing    trailingJoins
	parkCh      chan struct{}
	dehydrateCh chan struct{} // closed by the loop to release a parked wait's goroutine (ADR-007, §2.1)
	evtCh       chan flow.EventDefinition
	taskID      string
	scopePath   scope.DataPath
	// scopeID names the run of the scope at scopePath for the joins (ADR-005, §2.4.1).
	// The loop sets it before the goroutine of the track starts.
	scopeID string
	// delivery is what THIS track has received (ADR-006, §2.9.1):
	// deliver() keeps the fired definition on the track's own goroutine, and
	// the pass that waited for it, or the arm of the gate that did, takes it
	// into its execution frame and clears it. Track-goroutine owned — never
	// read off-goroutine.
	delivery flow.EventDefinition

	// adHocActivity names the inner activity this track was routed to inside an
	// Ad-Hoc scope, empty for every other track. Set pre-spawn on the loop
	// goroutine and read after the track is terminal, so it needs no
	// synchronization: it is how the settling loop knows which activity to count
	// as completed.
	adHocActivity string
	scopeSeg      string
	foundation.BaseElement
	prev      []string
	msgDefIDs []string
	// msgIterKeyName/msgIterKey are the iteration-correlation pair the
	// registration evaluated for a catch that declares one (ADR-006, §2.9.3):
	// the declared key's NAME and this execution's subscription VALUE, derived
	// from the iteration's own scope. Guarded by t.m with msgDefIDs; read by the
	// loop when indexing the wait.
	msgIterKeyName string
	msgIterKey     string
	condDefs       []*events.ConditionalEventDefinition
	steps          []*stepInfo
	// compWaitRef holds the target ref of the wait-for-completion Compensation
	// throw this track is parked on (ADR-026, §2.2); informational.
	compWaitRef string
	// pendingCompensate is the evCompensate a parkCompensationThrow deferred:
	// checkFlows emits it AFTER its evMoved, so the predecessor's ledger entry
	// (on that evMoved) is applied before the sweep resolves.
	pendingCompensate *trackEvent
	// compFrameSeed, on a compensation-handler track, is the ledger entry's data
	// snapshot: seeded into each frame's INPUTS so reads are snapshot-first
	// while Put/outputs still commit to the live scope (ADR-026, §2.5). Set by
	// the loop before spawn.
	compFrameSeed []data.Data
	// miSeed is a RESTORED own-iteration position (ADR-033, §2.10): the
	// decorator resumes at the recorded pass with the recorded outputs instead
	// of iterating from zero. Set by restore before spawn, consumed once by the
	// runner.
	miSeed *checkpoint.MIRecord

	// iterSeed is a RESTORED activity's executor set (ADR-025, §2.13): which
	// ordinals were still live when the capture was taken. A sequential
	// decorator needs only the completed count (miSeed carries it), but a
	// parallel one completes out of order — the count alone cannot say WHICH
	// ordinals are done, and re-running a completed instance is exactly what a
	// restore must never do. Consumed once, by the activity the track was
	// restored on (takeIterSeed).
	iterSeed *checkpoint.IterationRecord
	// iterRecord is the position that a restored activity was recorded at. It
	// stands until the activity reports one of its own.
	iterRecord *checkpoint.IterationRecord
	// passSeed is the restored pass of a task whose passes follow one another.
	// The loop reads it when it adopts the restored tracks.
	passSeed *checkpoint.IterationEntry

	// parkedTaskIDs are the fan-out's parked-work identities as they stood
	// at the moment the loop released the track, keyed by ordinal
	// (ADR-020, §2.12).
	//
	// The capture cannot read them off the executor, because there is none
	// left to read: the executor is cleared when executeStep returns, which
	// for a dehydration is BEFORE the cut that records the wait. Every
	// capture taken mid-run therefore saw the ids, and the one that mattered
	// — the persisted one — saw nothing, so a restored fan-out minted fresh
	// ids and every handle the distributor was holding named nothing.
	//
	// Written by dehydrateTrack and read by the capture, both on the loop
	// goroutine, so it needs no lock of its own.
	parkedTaskIDs map[int]string

	// pendingCompletions are completions that arrived for an iterated
	// activity whose decorator is not running yet, keyed by ordinal.
	//
	// A restored fan-out is rebuilt by the very action being applied to it,
	// and the loop is serving requests before the track's goroutine has
	// reached its step — so the ordinary case is that the first completion
	// arrives with no executor to receive it. It cannot be refused (the
	// instance is resident, so there is no hydration to replay after) and it
	// cannot be resolved lazily either: that builds an executor nobody runs
	// and loses the completion inside it.
	//
	// Held here, on the TRACK, which outlives every decorator run, and taken
	// by the decorator when it starts.
	//
	// Guarded by iterMu: the LOOP writes it (deliverCompletion) while the
	// TRACK's own goroutine takes it (the decorator, as it starts).
	pendingCompletions map[int]flow.EventDefinition
	// compScopeSeed, on a compensation event-sub handler host, is the snapshot
	// committed into the handler's fresh child scope at open (shadowing
	// reads). Set by the loop before spawn.
	// timers are the firing plans of the wait by the id of its definition: an
	// Event-Based Gateway waits for several timers at once, each with a deadline
	// of its own (ADR-033, §2.5). timerHinted marks RESTORED plans: the
	// DeadlineHinter capability then overrides the waiter's evaluation.
	timers        map[string]timerPlan
	compScopeSeed []data.Data
	loopCounter   int
	m             sync.RWMutex

	// iterMu guards the fan-out registers below (parkedTaskIDs,
	// pendingCompletions). Its own lock rather than m, because the capture
	// reads them while holding m's read lock.
	iterMu sync.Mutex
	// joinGate makes the check of interrupted and the arrival at a join one step, so a
	// canceled token never marks a join (ADR-005, §2.4.1). The loop alone writes
	// interrupted, and holds the gate for that; the track holds it to arrive.
	joinGate sync.Mutex
	// movesOwed counts the moves that the record can already show and the loop has not
	// applied yet, if a record without them would lose something: a branch of a fork,
	// or a completed activity that can be compensated (ADR-033, §2.2).
	movesOwed atomic.Int32
	// ahead counts the executions of this track that have begun to write their data and
	// that its position doesn't show as over yet (ADR-033, §2.2). The parallel iterations
	// of a task share the track, so it is a count.
	ahead  atomic.Int32
	stopIt atomic.Bool
	// held is set at arm time when this track's wait registered an engine-level
	// holder that can wake a released instance (ADR-007, §2.4): a timer's
	// deadline, a message or signal subscription, or a human task. It gates the
	// idle detector — an unheld wait keeps the instance resident (no wait
	// releases without something that can wake it). atomic: the loop's detector
	// reads it across goroutines from the arming track.
	held atomic.Bool
	// holding says that the engine may have holds of this track, whether or not
	// they cover its whole wait: held answers "may the instance leave memory",
	// holding answers "is there anything to withdraw". They differ when only a
	// part of the arms was taken, and after a rebuild, where the track finds the
	// holds of its earlier life and may not take them again.
	holding     atomic.Bool
	timerHinted bool
	// compWaitRestored marks a RESTORED wait-throw thrower (ADR-033, §2.10): it
	// re-parks without re-throwing — its adopted sweep is already running and
	// will deliver the sentinel. Set at restore, before the track goroutine
	// exists; consumed once.
	compWaitRestored bool
	// callRestored marks a RESTORED Call Activity caller (ADR-033, §2.10): it
	// re-parks without re-invoking — the adoption re-links to the recorded
	// child. Same lifecycle as compWaitRestored.
	callRestored bool
	// skipInitialArm suppresses the spawn-time boundary arming ONCE — for an
	// incident-retry respawn, whose watches transfer from the failed attempt
	// instead of re-arming (ADR-036, §2.4: a repeated failure must not reset an
	// SLA clock). Consumed by armBoundaries; later moves arm normally.
	skipInitialArm bool
	// interrupted says that the loop has ended this track from outside
	// (loopState.interrupt). Loop-owned, like cancel.
	interrupted bool
	// scopeGone says that the scope of this track was canceled with it. The next
	// iteration may have opened one under the same path, and what this track still
	// reports doesn't concern that one. Loop-owned.
	scopeGone bool
	// resumesPass says that a restored Standard Loop finds the scope of its pass open.
	// Set before the track is spawned, taken by its own goroutine.
	resumesPass bool
	// running says that the goroutine of this track was started and that the loop has not
	// heard of its end. The loop alone reads and writes it.
	running bool
	// woken marks a continuation-fork track spawned to WAKE a dehydrated wait
	// (ADR-007, §2.3): it re-enters the wait node with the trigger already
	// present in evtCh and fires through it, so it must NOT be re-armed as a
	// waiter — recordBornWaiter skips it. Its persisted prev inherits the
	// dehydrated track's lineage without appending it (bounded across cycles).
	woken bool
	state trackState

	// restored says that the track comes from a record. Its wait began before the
	// instance left memory, so people may have its task.
	restored bool
}

// record appends a track-state transition to the history, copy-on-write, and
// publishes it atomically. The goroutine of the track calls it, and the loop too when it
// ends a merged track (applyMerged, takeArrival). The two may meet: a token that has
// just arrived at a join may be absorbed before it has noted that it waits. So the history
// is written under t.m, and readers load it without the lock.
func (t *track) record(state trackState) {
	t.m.Lock()
	node := t.noteState(state)
	t.m.Unlock()

	t.publishState(state, node)
}

// noteState appends the state to the history and returns the node of the step. The caller
// holds t.m.
func (t *track) noteState(state trackState) flow.Node {
	node := t.steps[len(t.steps)-1].node

	old := t.hist.Load()

	var base []stepUpdate
	if old != nil {
		base = *old
	}

	next := make([]stepUpdate, len(base), len(base)+1)
	copy(next, base)
	next = append(next, stepUpdate{node: node, state: state, at: t.instance.now()})

	t.hist.Store(&next)

	return node
}

// publishState tells the observers of a state of the track.
func (t *track) publishState(state trackState, node flow.Node) {
	// To host observers (ADR-013, §2.2): identity + the
	// real node phase, never payload. Non-blocking at the sink; a no-op when no
	// one is observing. The phase is the un-collapsed track state (ADR-013,
	// §2.10), not the 3-value token projection — that projection stays on the
	// handle's token view (Tokens()/History()).
	t.instance.report(observability.Fact{
		Kind:     observability.KindNodeProgress,
		Phase:    nodePhaseFor(state),
		NodeID:   node.ID(),
		NodeName: node.Name(),
	})
}

// trackPhase maps each track state to its observable node phase (ADR-013, §2.6) —
// a data table, not a switch. Several internal states share one phase (the three
// wait states → Parked, the active states → Executing), so the stream reports
// node progress without leaking the track's internal state machine.
var trackPhase = map[trackState]observability.Phase{
	TrackCreated:            observability.PhaseEntered,
	TrackReady:              observability.PhaseEntered,
	TrackExecutingStep:      observability.PhaseExecuting,
	TrackProcessStepResults: observability.PhaseExecuting,
	TrackWaitForEvent:       observability.PhaseParked,
	TrackAwaitingMerge:      observability.PhaseParked,
	TrackAwaitSync:          observability.PhaseParked,
	TrackMerged:             observability.PhaseMerged,
	TrackEnded:              observability.PhaseCompleted,
	TrackCanceled:           observability.PhaseCanceled,
	TrackFailed:             observability.PhaseFailed,
	TrackDehydrated:         observability.PhaseDehydrated,
	TrackIncident:           observability.PhaseIncident,
	// TrackIterating and TrackHostingScope map onto the EXISTING executing phase
	// (ADR-025, §2.13b.1f): an iterating or scope-hosting token IS executing its
	// activity, so no new value reaches a host and the added precision stays
	// internal. A distinct phase would be a later decision, made with the token
	// projection in hand.
	TrackIterating:    observability.PhaseExecuting,
	TrackHostingScope: observability.PhaseExecuting,
}

// nodePhaseFor returns the observable node phase for a track state. Every valid
// track state is in trackPhase, so a real state always maps; an out-of-range
// state (never produced by the engine) yields the zero phase rather than
// panicking on trackState.String()'s bounds.
func nodePhaseFor(state trackState) observability.Phase {
	return trackPhase[state]
}

// Token returns the track's current token projection (lock-free).
func (t *track) Token() Token {
	h := t.hist.Load()
	if h == nil || len(*h) == 0 {
		return Token{}
	}

	last := (*h)[len(*h)-1]

	return Token{Node: last.node, State: tokenStateFor(last.state)}
}

// path returns the recorded token path of this track (lock-free).
func (t *track) path() TokenPath {
	parent := ""
	if n := len(t.prev); n != 0 {
		parent = t.prev[n-1]
	}

	tp := TokenPath{TrackID: t.ID(), ParentID: parent}

	if mi := t.mergedInto.Load(); mi != nil {
		tp.MergedInto = *mi
	}

	h := t.hist.Load()
	if h != nil {
		for _, u := range *h {
			ts := tokenStateFor(u.state)
			tp.Steps = append(tp.Steps, StepVisit{Node: u.node, At: u.at, State: ts})
			tp.Terminal = ts
		}
	}

	return tp
}

// eventBufferDepth is the per-track inbound event-channel (evtCh) capacity. One slot is exactly
// enough: the loop dispatches at most one event per parked episode (it removes the track from
// its waiting set on first delivery), and a single slot decouples the loop's send from the
// track's scheduling so the loop never blocks. Unbuffered would risk blocking the loop in the
// window between the track's evWaiting and its receive. ADR-017, §2.
const eventBufferDepth = 1

// newTrack creates the new track from the start flow.Node and sets it
// in TrackReady state.
// newTrack retruns created track's pointer on success or error on failure.
//
// For processes initial nodes, token is empty. It creates only if node
// gets control over event or direct execution.
func newTrack(
	start flow.Node,
	inst *Instance,
	prevTrack *track,
) (*track, error) {
	_, ok := start.(exec.NodeExecutor)
	if !ok {
		return nil, errs.New(
			errs.M("%q node hasn't NodeExecutor interface", start.Name()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	if inst == nil {
		return nil,
			errs.New(
				errs.M("no instance"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	be, err := foundation.NewBaseElement()
	if err != nil {
		return nil, fmt.Errorf("failed to create base element for track: %w", err)
	}

	t := track{
		BaseElement: *be,
		prev:        []string{},
		steps: []*stepInfo{
			{
				node:  start,
				state: StepCreated,
			},
		},
		state:       TrackReady,
		instance:    inst,
		parkCh:      make(chan struct{}, 1),
		dehydrateCh: make(chan struct{}),
		evtCh:       make(chan flow.EventDefinition, eventBufferDepth),
	}

	if prevTrack != nil {
		t.prev = append(t.prev, append(prevTrack.prev, prevTrack.ID())...)
		// a fork stays in its spawning track's scope; scope seeds get their child
		// path from the loop pre-spawn.
		t.scopePath = prevTrack.scopePath
	} else {
		t.scopePath = inst.sc.root
	}

	// History is recorded once the track runs (per-node visits + state
	// transitions), so it uses the running clock; before Run, Token() returns
	// the zero projection. checkNodeType below may add a WaitForEvent entry
	// for event-start nodes.
	if err := t.checkNodeType(start, true); err != nil {
		// nobody else knows of what one arm of a gateway holds already
		t.releaseHolds()

		return nil, err
	}

	return &t, nil
}

// resolveExec returns the executor this track addresses for the given step,
// building it on first use and retaining it.
//
// ONE object per step, from arrival until the step ends: classification,
// arming, execution and unregistration all address it. Two constructions
// would produce two objects with one identity — the hub compares subscribers
// by ID — and the subscription set would live on whichever was not
// dispatching.
func (t *track) resolveExec(step *stepInfo) activityExec {
	if h := t.exec.Load(); h != nil && h.node == step.node {
		return h.e
	}

	e := execFor(t, step)
	t.exec.Store(&execHandle{e: e, node: step.node})

	return e
}

// checkNodeType determines if node awaits for event or human interaction and
// updates track state on positive comparison. atConstruction marks the
// newTrack call: it may run ON THE LOOP GOROUTINE (spawnForks builds a
// fork-born track there), where emitting evWaiting would deadlock the loop on
// its own channel — the born-parked track is recorded by spawn's
// recordBornWaiter instead. Only the mid-run path (the track's own goroutine)
// emits.
func (t *track) checkNodeType(node flow.Node, atConstruction bool) error {
	return t.checkNodeTypeFor(nil, node, atConstruction)
}

// checkNodeTypeFor classifies node on behalf of ONE execution.
//
// A CONCURRENT instance classifies its own node, because parking is per
// execution: the activity is classified once when the token arrives, so
// without this N instances of a fan-out would announce one task between them
// and the rest would complete without anyone doing them. `e` is nil for every
// other caller, whose execution and track are the same thing.
func (t *track) checkNodeTypeFor(
	e *nodeExec, node flow.Node, atConstruction bool,
) error {
	// Non-event wait nodes (human task / composite / call / worker) park via
	// their capability, dispatched in checkActivityWaitKind.
	if done, err := t.checkActivityWaitKind(e, node, atConstruction); done {
		return err
	}

	// A throw event (EndEvent, IntermediateThrowEvent) emits its definitions in
	// Exec and must not be parked as a waiter for the event it is about to throw
	// — with ONE exception: a wait-for-completion Compensation throw IS a wait
	// node (ADR-026, §2.2). Dispatched in checkThrowNode.
	if done, err := t.checkThrowNode(node, atConstruction); done {
		return err
	}

	en, err := t.declareWait(e, node, atConstruction)
	if err != nil || en == nil {
		return err
	}

	err = t.armWaiters(e, en, en.Definitions())
	if err != nil {
		return err
	}

	// The wait is now holdable: tell the loop, so its dehydration check runs
	// once more with the holder in place. Same gating as the evWaiting emit
	// of declareWait: at construction the loop is not draining yet, and a fork-born
	// track's checkNodeType runs on the loop goroutine.
	if !atConstruction && t.instance.State() == Active {
		t.instance.emit(trackEvent{kind: evWaitArmed, track: t, node: en})
	}

	return nil
}

// eventWaitOf returns node if the execution e waits there for an event, and nil if not.
func eventWaitOf(e *nodeExec, node flow.Node) flow.EventNode {
	en, ok := node.(flow.EventNode)
	if !ok {
		return nil
	}

	// Only a node that can PROCESS a fired event waits for one.
	if _, ok := node.(eventproc.EventProcessor); !ok || len(en.Definitions()) == 0 {
		return nil
	}

	// an iterated activity is parked by its iterations and not by the arrival at it
	// (see checkActivityWaitKind). The arrival has no data of an iteration to take a
	// key from either.
	if e == nil && drivesOwnIteration(node) {
		return nil
	}

	return en
}

// declareWait tells the loop that an execution waits for the events of node, before
// anything can deliver one. It returns the node, or nil if the execution doesn't wait
// there for an event.
func (t *track) declareWait(
	e *nodeExec, node flow.Node, atConstruction bool,
) (flow.EventNode, error) {
	en := eventWaitOf(e, node)
	if en == nil {
		return nil, nil
	}

	defs := en.Definitions()

	// Record the Message catch-definition ids so the loop can index them → this track
	// (ADR-017, §2): carried in the evWaiting emit below for a mid-run wait, and read by
	// spawn for a track that starts parked before the loop drains events. Conditional
	// definitions are recorded the same way (ADR-006, §2.7) — the loop arms them itself.
	msgIDs := messageDefIDs(defs)

	// a catch declaring iteration correlation (ADR-006, §2.9.3) evaluates its
	// subscription-side value HERE, over the data of this execution, where the
	// iteration's split item is bound, so the loop's routing and the hub's
	// subscription filter read one value.
	keyName, keyValue, err := t.iterationKey(e, node, msgIDs)
	if err != nil {
		return nil, err
	}

	owner := t.activityOwner()
	ord := t.ordinalOf(e)

	// Only now may the broker hear of the key: a message that comes for the iteration
	// before the loop knows the wait finds nobody and is lost (ADR-006, §2.4). The
	// registration of the wait, that of the decorator and the hold bring it there.
	if keyName != "" && owner != nil {
		owner.keyed(ord, keyValue)
	}

	// The iterations of a fan-out share the track, and the loop may be reading what the
	// one before has declared. They tell the loop by the event alone.
	var condDefs []*events.ConditionalEventDefinition

	if e == nil || !e.concurrent {
		condDefs = conditionalDefs(defs)

		t.m.Lock()
		t.msgDefIDs = msgIDs
		t.condDefs = condDefs
		t.msgIterKeyName = keyName
		t.msgIterKey = keyValue
		t.m.Unlock()
	}

	// Stash the timer plan BEFORE the wait is declared: the evWaiting emit below
	// lets the loop checkpoint immediately, and the captured record must already
	// carry the deadline descriptor — stashing after the emit races the capture
	// (caught under -race).
	//
	// A restored wait has its plan already. A new one would start a duration anew.
	if !t.timerHinted {
		for _, d := range defs {
			t.stashTimerPlan(d, t)
		}
	}

	// Declare the wait BEFORE registering: a waiter may deliver an event
	// synchronously on registration (a MessageWaiter draining a message the
	// broker already buffered fires at once), and ProcessEvent only accepts an
	// event while the track is in TrackWaitForEvent. Setting the state first
	// removes that race; timers, which fire later, are unaffected.
	t.updateState(TrackWaitForEvent)

	// Tell the loop this track is parked BEFORE registering its waiters, so a fired
	// event (dispatched by the loop as evDeliver) can never reach the loop before the
	// track is recorded as parked-and-undelivered (ADR-025, §2.13b.1). The emit carries
	// the Message catch-definition IDs so the loop can index them → this track. Gated on
	// Active AND on a mid-run call: at construction the loop records the track via
	// spawn's recordBornWaiter instead — for a pre-loop track the events channel is not
	// yet draining, and for a fork-born track checkNodeType runs ON the loop goroutine,
	// where this emit would deadlock the loop on its own channel.
	if !atConstruction && t.instance.State() == Active {
		t.instance.emit(trackEvent{
			kind:      evWaiting,
			track:     t,
			node:      en,
			msgDefIDs: msgIDs,
			condDefs:  condDefs,
			ord:       ord,
			iterProc:  iterProcessorOf(owner),
			msgKey:    messageKey{name: keyName, value: keyValue},
		})
	}

	return en, nil
}

// iterProcessorOf is owner as the loop sees it: nil for a node without a decorator.
func iterProcessorOf(owner activitySubscriber) iterProcessor {
	if owner == nil {
		return nil
	}

	return owner
}

// iterationKey evaluates a catch's declared iteration correlation over the data
// of the execution e: its scope, and what a leaf iteration has of its own (ADR-006,
// §2.9.3). A node without the capability — or without message definitions — yields
// ("", "").
func (t *track) iterationKey(
	e *nodeExec, node flow.Node, msgIDs []string,
) (string, string, error) {
	if len(msgIDs) == 0 {
		return "", "", nil
	}

	return t.instance.iterationKeyAt(t, iterationDataOf(e), node, t.scopePath)
}

// armWaiters subscribes the node's definitions. Per-trigger registration is the
// one place the hybrid boundary is chosen (ADR-017, §2): a Message catch
// registers a messageWait, which speaks for the Instance (it owns correlation),
// every other trigger registers the track. A Conditional catch registers NOTHING — its trigger source is the
// instance's own commits, so the subscription is loop-owned, carried on the
// evWaiting emit (ADR-006, §2.7). A wait the ENGINE can hold is handed over
// instead, so it survives dehydration (ADR-007, §2.4).
//
// A wait that can't be armed whole isn't a wait: what it has subscribed is withdrawn.
func (t *track) armWaiters(
	e *nodeExec, en flow.EventNode, defs []flow.EventDefinition,
) (err error) {
	defer func() {
		if err != nil {
			t.withdrawWait(en)
		}
	}()

	// A node may arm SEVERAL waits at once — an Event-Based Gateway races its
	// arms, so Definitions() is their union. The track counts as held only if
	// EVERY one of them found a holder: releasing the instance while a single arm
	// still depends on an in-process waiter would strand that arm — it could
	// never fire again (ADR-007, §2.4, the per-arm guard). A conditional arm is
	// never holdable at all (its trigger is the instance's own data), so an EBG
	// carrying one always stays resident.
	allHeld := true

	owner := t.activityOwner()

	for _, d := range defs {
		// A SIBLING ALREADY ARMED THIS DEFINITION. Its hold and its hub
		// subscription serve this instance too, because both belong to the activity
		// rather than to one of its instances (ADR-006, §2.9.5) — so recording the
		// waiter is all this pass owes. Arming again would take a second hold under
		// the same (instance, track) key, and the first delivery's ReleaseWaits
		// would then withdraw the lot.
		if owner != nil && !owner.awaiting(d, t.ordinalOf(e)) {
			continue
		}

		held, err := t.holdWait(d)
		if err != nil {
			return registrationErr(en, d, err)
		}

		if held {
			t.holding.Store(true)

			continue
		}

		allHeld = false

		if d.Type() == flow.TriggerConditional {
			continue
		}

		// WHO registers is the executor's answer (ADR-025, §2.13). A decorator
		// subscribes for the whole ACTIVITY and holds one subscription across every
		// pass, where a track's registration is keyed to an arrival an in-place
		// iteration never repeats. A leaf owns its own wait and answers nil,
		// leaving the per-trigger rule below to apply: a Message registers the wait
		// of the track in the name of the Instance, which owns correlation, anything
		// else registers the track.
		proc := eventproc.EventProcessor(t)

		switch {
		case owner != nil:
			proc = owner

		case d.Type() == flow.TriggerMessage:
			proc = messageWait{t: t, key: t.msgIterKey}
		}

		if err := t.instance.RegisterEvent(proc, d); err != nil {
			return registrationErr(en, d, err)
		}
	}

	t.held.Store(allHeld && len(defs) > 0)

	return nil
}

// registrationErr tells that a wait of en couldn't be registered.
func registrationErr(
	en flow.Node, d flow.EventDefinition, cause error,
) error {
	return errs.New(
		errs.M("couldn't register event definitions"),
		errs.C(errorClass, errs.BulidingFailed),
		errs.D(observability.AttrNodeID, en.ID()),
		errs.D(observability.AttrNodeName, en.Name()),
		errs.D(observability.AttrEventDefinitionID, d.ID()),
		errs.E(cause))
}

// execOrdinal is the ordinal of the iteration parking right now — the join key
// the subscription set records a waiter under.
//
// Asked of the executor, which is the only thing that knows: a decorator's
// live iteration reports its own ordinal, and a plain activity is iteration
// zero of one.
func (t *track) execOrdinal() int {
	h := t.exec.Load()
	if h == nil {
		return 0
	}

	return h.e.state().ordinal
}

// ordinalOf is the ordinal of the iteration that e runs. Several run at once in a
// fan-out, and only e knows which it is; without e the executor is asked.
func (t *track) ordinalOf(e *nodeExec) int {
	if e != nil {
		return e.ord
	}

	return t.execOrdinal()
}

// activityOwner reports the executor that subscribes for this track's current
// activity, or nil when the per-trigger rule stands.
func (t *track) activityOwner() activitySubscriber {
	step := t.currentStep()
	if step == nil || step.node == nil {
		return nil
	}

	// Resolved from the track's OWN step, not from a synthesized one: the
	// executor built here is the object executeStep will reuse, so it must be
	// built from the same step or it would lose what the step carries (the
	// arrival flow, the pass state). Resolving lazily also keeps every plain
	// node's path untouched — its executor answers nil, so nothing about arming
	// changes for it.
	return t.resolveExec(step).subscriber()
}

// seededTaskIDs returns the parked-work identities a RESTORED fan-out recorded
// for the instances that still hold work, keyed by ordinal (ADR-020, §2.12).
//
// Read from the seed rather than from an executor because there is none yet:
// this runs on the loop goroutine before the track's own starts. The seed is
// still in place — the decorator takes it later, on the track's goroutine.
//
// A COMPLETED instance is skipped: its task was withdrawn when it was done,
// and re-registering it would offer work nobody can do.
func (t *track) seededTaskIDs() map[int]string {
	if p := t.passSeed; p != nil && p.TaskID != "" {
		return map[int]string{p.Ordinal: p.TaskID}
	}

	if t.iterSeed == nil {
		return nil
	}

	ids := map[int]string{}

	for _, in := range t.iterSeed.Instances {
		if in.TaskID == "" || in.State == iterationCompleted {
			continue
		}

		ids[in.Ordinal] = in.TaskID
	}

	return ids
}

// seededEligibility returns the verdict the checkpoint recorded for instance
// ord's announcement, or nil if it recorded none — a document written before
// the field existed, which restores as it always did.
func (t *track) seededEligibility(ord int) *checkpoint.TaskEligibility {
	if p := t.passSeed; p != nil && p.Ordinal == ord {
		return p.Eligible
	}

	if t.iterSeed == nil {
		return nil
	}

	for _, in := range t.iterSeed.Instances {
		if in.Ordinal == ord {
			return in.Eligible
		}
	}

	return nil
}

// iterationsBusy reports whether an iterated activity on this track has an
// instance executing rather than parked — one being handed a completion, or
// one already awake and running its node.
//
// The loop asks before releasing a track for dehydration. The track's own
// state cannot answer: it reads WaitForEvent because its OTHER instances are
// parked, and its single `waiting` entry stands for all N, so neither can say
// that one of them is working.
//
// A completion the track still holds for a decorator that has not drained it is
// work in progress too: the iterations park first, and in that window the
// activity looked idle, was released, and the completions were lost with the
// track. It is read BEFORE the decorator's queue, because the drain queues a
// completion before it forgets it.
func (t *track) iterationsBusy() bool {
	if t.holdsCompletions() {
		return true
	}

	h := t.exec.Load()
	if h == nil {
		return false
	}

	sub := h.e.subscriber()

	return sub != nil && sub.busy()
}

// holdCompletion keeps a completion for an iterated activity that is not
// running its instances yet — see track.pendingCompletions.
func (t *track) holdCompletion(ord int, def flow.EventDefinition) {
	t.iterMu.Lock()
	defer t.iterMu.Unlock()

	if t.pendingCompletions == nil {
		t.pendingCompletions = map[int]flow.EventDefinition{}
	}

	t.pendingCompletions[ord] = def
}

// holdsCompletions reports whether the track still holds a completion.
func (t *track) holdsCompletions() bool {
	t.iterMu.Lock()
	defer t.iterMu.Unlock()

	return len(t.pendingCompletions) > 0
}

// drainCompletions hands the held completions to the decorator that is
// starting, and only then forgets them: at every moment a completion is either
// held here or queued there, so the activity never reads as idle (see
// iterationsBusy).
func (t *track) drainCompletions(
	deliver func(ord int, def flow.EventDefinition),
) {
	t.iterMu.Lock()
	defer t.iterMu.Unlock()

	for ord, def := range t.pendingCompletions {
		deliver(ord, def)
	}

	t.pendingCompletions = nil
}

// offerToPass hands an occurrence to the single pass parked on this track,
// reporting whether it landed.
//
// Non-blocking: the LOOP is the sender, so a channel that cannot take another
// occurrence must never stall the single writer.
func (t *track) offerToPass(eDef flow.EventDefinition) bool {
	select {
	case t.evtCh <- eDef:
		return true
	default:
		return false
	}
}

// recordIterationOwner notes who completed instance ord of the iterated
// activity at node (ADR-025, §2.9.2).
//
// On the track rather than in the decorator's own state because the register
// outlives the activity: the question it answers — who approved item 2 — is
// asked by nodes downstream of an activity that has finished and taken its
// decorator with it.
func (t *track) recordIterationOwner(node flow.Node, ord int, owner string) {
	if node == nil || t.instance == nil {
		return
	}

	t.instance.iterationOwners.record(node.ID(), ord, owner)
}

// bindIterationLocals makes what an iteration has of its own readable in f.
func bindIterationLocals(f *scope.Frame, local []data.Data) error {
	if len(local) == 0 {
		return nil
	}

	return f.BindLocal(local...)
}

// iterationDataOf is the data an ITERATION carries of its own — the element it
// was seeded with, and the engine's per-iteration names. Empty for a plain
// node, which has nothing to distinguish.
func iterationDataOf(e *nodeExec) []data.Data {
	if e == nil {
		return nil
	}

	return e.local
}

// rememberTaskID records instance ord's parked-work identity as it is minted
// or adopted, so the checkpoint records what each instance was announced under
// (ADR-020, §2.12).
func (t *track) rememberTaskID(ord int, id string) {
	if id == "" {
		return
	}

	t.iterMu.Lock()
	defer t.iterMu.Unlock()

	if t.parkedTaskIDs == nil {
		t.parkedTaskIDs = map[int]string{}
	}

	t.parkedTaskIDs[ord] = id
}

// forgetTaskID drops instance ord's identity once it is accounted for: a later
// pass of the same activity mints its own rather than reusing a handle that
// now names nothing.
func (t *track) forgetTaskID(ord int) {
	t.iterMu.Lock()
	defer t.iterMu.Unlock()

	delete(t.parkedTaskIDs, ord)
}

// forgetTaskIDs drops the identities of an activity that the track leaves: the
// iterations of the next one have the same ordinals.
func (t *track) forgetTaskIDs() {
	t.iterMu.Lock()
	defer t.iterMu.Unlock()

	t.parkedTaskIDs = nil
}

// taskIDRegister copies the live identities for the capture to record.
func (t *track) taskIDRegister() map[int]string {
	t.iterMu.Lock()
	defer t.iterMu.Unlock()

	if len(t.parkedTaskIDs) == 0 {
		return nil
	}

	out := make(map[int]string, len(t.parkedTaskIDs))
	for k, v := range t.parkedTaskIDs {
		out[k] = v
	}

	return out
}

// ownerIfResolved is activityOwner without the resolution: it answers only
// when an executor already exists, and never builds one.
//
// The LOOP uses it. activityOwner resolves lazily and STORES what it built,
// so calling it off the track's own goroutine mutates the track's executor
// handle — which once handed an advancing track the previous node's executor
// and re-ran a node. A reader that only wants to know whether an activity
// owns waits must not be able to cause that.
func (t *track) ownerIfResolved() activitySubscriber {
	h := t.exec.Load()
	if h == nil {
		return nil
	}

	return h.e.subscriber()
}

// holdWait offers a definition to the engine's durable holders (ADR-007, §2.4),
// reporting whether one took it — in which case NO in-hub waiter is created for it. A
// timer hands over its absolute deadline, a message/signal its hub subscription.
// Declining (no registry, a sub-threshold or repeating timer, a conditional) falls
// through to the in-hub waiter, never a lost trigger. Whether the TRACK counts as
// held is armWaiters' call: every one of its waits must be held, not just this one.
// An error is a wait that can neither be held nor stay resident (holdSubscription).
func (t *track) holdWait(d flow.EventDefinition) (bool, error) {
	switch {
	case d.Type() == flow.TriggerTimer:
		return t.holdTimer(d), nil

	case holdableSubscriptions.Has(d.Type()):
		return t.holdSubscription(d)
	}

	return false, nil
}

// dehydrationTimerThreshold is the minimum remaining time a timer wait must
// carry to be worth releasing the instance's goroutines for (ADR-007, §2.4):
// a short wait is not worth a checkpoint + hydrate round-trip, so it stays
// resident on an in-hub waiter. A deadline farther out than this dehydrates.
const dehydrationTimerThreshold = time.Hour

// holdTimer tries to register a dehydratable timer's deadline with the engine
// timer service (ADR-007, §2.4): the durable holder that fires it even after
// the instance releases its goroutines. It returns true only when the deadline
// was handed off — no in-hub waiter is then created for it, and the track is
// marked held so the idle detector may release the instance. It returns false
// (keep the in-hub waiter) when there is no holder, the deadline was not
// stashed, it is within the threshold (too short to be worth it), or the
// holder declined — never losing the timer.
func (t *track) holdTimer(d flow.EventDefinition) bool {
	inst := t.instance
	if inst.waitHolders == nil {
		return false
	}

	plan, planned := t.timerPlanFor(d)

	// Only one-shot timers are released (cycles == 0 — a bare Time/Duration
	// timer). A repeating timer (cycles > 0) would lose its later cycles to the
	// fire-once wake, so it stays resident on its in-hub waiter.
	if !planned || plan.cycles > 0 {
		return false
	}

	if plan.deadline.Before(inst.now().Add(dehydrationTimerThreshold)) {
		return false
	}

	if err := inst.waitHolders.HoldTimer(
		inst.ID(), t.ID(), d, plan.deadline, plan.cycles,
		exec.WaitNode); err != nil {
		// the holder declined — keep the wait resident on an in-hub waiter rather
		// than lose the timer (the never-a-lost-trigger invariant).
		return false
	}

	return true
}

// holdTask hands a parked human task to the engine's durable holders (ADR-007,
// §2.4): the task already lives in the distributor's inbox independent of the
// instance's residency, so the hold only has to tell the engine WHICH track the
// task belongs to — an action on it then wakes that instance. Returns false (the
// wait stays resident) without a holder registry.
func (t *track) holdTask(flow.Node) bool {
	inst := t.instance
	if inst.waitHolders == nil {
		return false
	}

	return inst.waitHolders.HoldTask(inst.ID(), t.ID(), t.taskID) == nil
}

// releaseHolds withdraws every engine-level hold this track's wait registered —
// its timer deadline, its subscriptions, the whole set an Event-Based Gateway
// armed (ADR-007, §2.4). It is the ONE place that withdrawal happens, and every
// path a wait can exit by calls it: the wait fired (deliver), the track ended or
// failed without delivery (the loop's evEnded/evFailed — an interrupting boundary
// canceling its host lands here), the track was dropped before it started (spawn),
// or the instance tore down (stopTracks). The one path that deliberately does NOT
// call it is dehydration: there the hold is the wake source and must outlive the
// goroutine.
//
// Idempotent — the flag is swapped, so a teardown following a delivery is a
// no-op. A hold that outlives its wait is never benign: a stale deadline or
// subscription wakes a later cycle for a wait that no longer exists.
func (t *track) releaseHolds() {
	// The hold belongs to the ACTIVITY, not to the iteration that just delivered.
	// ReleaseWaits withdraws every hold taken for this track, so releasing while
	// a sibling still waits would leave that sibling with nothing able to wake a
	// released instance — the sibling-teardown failure ADR-006, §2.9.5 names,
	// one layer below the hub.
	if owner := t.activityOwner(); owner != nil && owner.anyWaiting() {
		return
	}

	t.held.Store(false)

	if t.holding.Swap(false) && t.instance.waitHolders != nil {
		t.instance.waitHolders.ReleaseWaits(t.instance.ID(), t.ID())
	}
}

// holdableSubscriptions are the triggers whose hub subscription the engine can
// hold on a released instance's behalf (ADR-007, §2.4). A Conditional is
// absent by construction — it never reaches here (its subscription is
// loop-owned).
var holdableSubscriptions = set.New[flow.EventTrigger](
	flow.TriggerMessage,
	flow.TriggerSignal,
)

// holdSubscription tries to hand a message/signal wait's hub subscription to the engine
// holder (ADR-007, §2.4) — the durable subscriber that survives the instance's release.
// It returns true only when the holder took it, in which case the instance registers NO
// subscription of its own and the track is marked held so the idle detector may release
// the instance. It returns false (register as before, stay resident) when there is no
// holder registry or the holder declined — never losing the trigger.
//
// The wait of an iteration that is told from others by its key fails instead. Beside
// the holds of its siblings a subscription of the instance would be a second place that
// chooses an iteration, and one message could go to two of them (ADR-006, §2.9.3).
func (t *track) holdSubscription(d flow.EventDefinition) (bool, error) {
	inst := t.instance
	if inst.waitHolders == nil {
		return false, nil
	}

	// The holder subscribes to the conversation of the instance and to its own
	// iteration. The key of another iteration comes with the hold of that one: until
	// then nobody would take its message.
	known, iteration := inst.corr.conversation(), t.waitIteration(d)

	keys := slices.Clone(known)
	if iteration != nil && iteration.Value != "" {
		keys = append(keys, iteration.Value)
	}

	if err := inst.waitHolders.HoldSubscription(
		inst.ID(), t.ID(), d, keys, exec.WaitNode, iteration); err != nil {
		if iteration != nil {
			return false, err
		}

		return false, nil
	}

	inst.corr.catchUp(d, known)

	return true, nil
}

// waitIteration names the iteration that waits for d, or gives nil if the catch
// doesn't tell its iterations apart.
func (t *track) waitIteration(d flow.EventDefinition) *exec.WaitIteration {
	t.m.RLock()
	defer t.m.RUnlock()

	if d.Type() != flow.TriggerMessage || t.msgIterKeyName == "" {
		return nil
	}

	return &exec.WaitIteration{
		Key:      t.instance.corr.declaredKey(t.msgIterKeyName),
		Value:    t.msgIterKey,
		Ordinals: t.instance.iterationOrdinals(t.scopePath),
	}
}

// stashTimerPlan records a timer wait's firing plan for the checkpoint
// (ADR-033, §2.1): the ABSOLUTE deadline captured at arming is the restore
// authority — re-evaluating a Duration would restart it. A non-timer
// definition or an unevaluable plan stashes nothing (the checkpoint simply
// carries no descriptor).
func (t *track) stashTimerPlan(
	d flow.EventDefinition, proc eventproc.EventProcessor,
) {
	if d == nil || d.Type() != flow.TriggerTimer {
		return
	}

	deadline, cycles, err := waiters.TimerPlan(d, proc, t.instance)
	if err != nil {
		return
	}

	// Under the track mutex: the checkpoint capture (the loop goroutine) reads
	// these while this track's goroutine arms.
	t.m.Lock()
	defer t.m.Unlock()

	if t.timers == nil {
		t.timers = map[string]timerPlan{}
	}

	t.timers[d.ID()] = timerPlan{deadline: deadline, cycles: cycles}
}

// timerPlan is when a timer of a wait fires next, and how many firings are left.
type timerPlan struct {
	deadline time.Time
	cycles   int
}

// anyTimer is the key of a plan recorded for a wait with one timer, which needs no
// name.
const anyTimer = ""

// timerPlanFor returns the plan of one timer of the wait.
func (t *track) timerPlanFor(d flow.EventDefinition) (timerPlan, bool) {
	if d == nil {
		return timerPlan{}, false
	}

	t.m.RLock()
	defer t.m.RUnlock()

	return t.lookupTimer(d.ID())
}

// lookupTimer finds a plan by the id of its definition. The caller holds t.m, or
// owns the track.
func (t *track) lookupTimer(eDefID string) (timerPlan, bool) {
	if p, ok := t.timers[eDefID]; ok {
		return p, true
	}

	p, ok := t.timers[anyTimer]

	return p, ok
}

// recordTimers writes the plans of the wait into its record: one of them stands
// alone, several are told apart by their definitions. The caller holds t.m.
func (t *track) recordTimers(rec *checkpoint.TrackRecord) {
	if len(t.timers) > 1 {
		rec.Timers = make(map[string]checkpoint.TimerDescriptor, len(t.timers))
	}

	for id, p := range t.timers {
		d := checkpoint.TimerDescriptor{
			Deadline: p.deadline, CyclesLeft: p.cycles,
		}

		if rec.Timers != nil {
			rec.Timers[id] = d
		}

		if rec.Timer == nil || d.Deadline.Before(rec.Timer.Deadline) {
			rec.Timer = &d
		}
	}
}

// restoreTimers takes the recorded plans of the wait.
func (t *track) restoreTimers(rec *checkpoint.TrackRecord) {
	if rec.Timer == nil {
		return
	}

	t.timerHinted = true
	t.timers = make(map[string]timerPlan, len(rec.Timers)+1)

	for id, d := range rec.Timers {
		t.timers[id] = timerPlan{deadline: d.Deadline, cycles: d.CyclesLeft}
	}

	if len(rec.Timers) == 0 {
		t.timers[anyTimer] = timerPlan{
			deadline: rec.Timer.Deadline, cycles: rec.Timer.CyclesLeft,
		}
	}
}

// checkActivityWaitKind classifies the non-event wait nodes (done=true when
// the node was recognized and handled): a UserTask parks for a human Complete
// (ADR-020, §2.1); a Call Activity parks for its child instance (ADR-023,
// §2.7); a ServiceTask marked WithWorker parks for the worker's report
// (ADR-021, §2.4; checked after the call capability, a CallActivity is not an
// ExternalWorker). Each is recognized by capability, keeping the runtime
// model-agnostic.
//
// A COMPOSITE is deliberately absent: entering a Sub-Process is no wait — the
// token forks into a child scope and the body's own tracks do the waiting
// (ADR-025, §2.13b.1e). Its executor opens the scope from the step instead,
// like every other activity instance.
func (t *track) checkActivityWaitKind(
	e *nodeExec,
	node flow.Node,
	atConstruction bool,
) (bool, error) {
	if _, ok := node.(interactor.HumanTask); ok {
		// An ITERATED activity is parked by its INSTANCES, not by the arrival
		// that reaches the activity. Arrival happens once however many times
		// the node runs, so parking here would announce one task for the
		// activity on top of the one each instance announces for itself —
		// and that activity-level task belongs to no execution, so nothing
		// would ever complete it.
		//
		// e != nil means an instance IS the caller, which is the case that
		// must go through.
		if e == nil && drivesOwnIteration(node) {
			return true, nil
		}

		return true, t.parkHumanTask(e, node, atConstruction)
	}

	if _, ok := node.(interface{ CalledKey() string }); ok {
		// each iteration makes a call of its own, as above
		if e == nil && drivesOwnIteration(node) {
			return true, nil
		}

		return true, t.parkCallActivity(e, node, atConstruction)
	}

	if ew, ok := node.(tasks.ExternalWorker); ok {
		if _, isWorker := ew.WorkerTopic(); isWorker {
			// each pass enqueues a job of its own, as above
			if e == nil && drivesOwnIteration(node) {
				return true, nil
			}

			return true, t.parkServiceTask(e, node, atConstruction)
		}
	}

	return false, nil
}

// checkThrowNode classifies a throw event (only throwEvent carries the
// CompensationWaitRef capability): a wait-for-completion Compensation throw
// parks as a wait node (ADR-026, §2.2); every other throw never parks — it
// emits its definitions in Exec (done=true, no error). done=false for a
// non-throw node.
func (t *track) checkThrowNode(
	node flow.Node,
	atConstruction bool,
) (bool, error) {
	tw, ok := node.(interface{ CompensationWaitRef() (string, bool) })
	if !ok {
		return false, nil
	}

	if ref, wait := tw.CompensationWaitRef(); wait {
		return true, t.parkCompensationThrow(node, ref, atConstruction)
	}

	return true, nil
}

// parkCompensationThrow parks the track on a wait-for-completion Compensation
// throw (ADR-026, §2.2): the thrower waits on evtCh until the loop's sweep
// drains and delivers the completion sentinel. Mid-run the loop is told via
// evCompensate; at construction (a fork born ON the throw, which runs on the
// loop goroutine, where an emit would deadlock) the spawn path starts the
// sweep via recordBornWaiter instead.
func (t *track) parkCompensationThrow(
	node flow.Node,
	ref string,
	atConstruction bool,
) error {
	t.compWaitRef = ref
	t.updateState(TrackWaitForEvent)

	if !atConstruction && t.instance.State() == Active {
		// DEFERRED: checkFlows emits this AFTER its evMoved, so the ledger entry of
		// the just-completed predecessor (carried on that evMoved) lands before the
		// sweep resolves — FIFO makes the completion visible to its own downstream
		// throw.
		t.pendingCompensate = &trackEvent{
			kind:     evCompensate,
			track:    t,
			node:     node,
			compRef:  ref,
			compWait: true,
		}
	}

	return nil
}

// parkCallActivity parks the track on a Call Activity (ADR-023, §2.7): the host
// waits on evtCh for the child instance's completion. Mid-run the loop is told
// via evCallWaiting; at construction (a fork born ON a Call Activity, which runs
// on the loop goroutine, where an emit would deadlock) the spawn path launches
// the call via recordBornWaiter instead. An iteration e waits for a call of its own
// (ADR-025, §2.13).
func (t *track) parkCallActivity(
	e *nodeExec, node flow.Node, atConstruction bool,
) error {
	ord := 0

	if owner := t.activityOwner(); owner != nil {
		ord = t.ordinalOf(e)
		owner.parking(ord)
	}

	if e != nil {
		e.parked.Store(true)
	}

	t.updateState(TrackWaitForEvent)

	if !atConstruction && t.instance.State() == Active {
		t.instance.emit(trackEvent{
			kind:      evCallWaiting,
			track:     t,
			node:      node,
			ord:       ord,
			iterLocal: iterationDataOf(e),
		})
	}

	return nil
}

// parkHumanTask parks the track on a UserTask (ADR-020, §2.1): it mints a task id, marks the track
// WaitForEvent (so run parks it on evtCh), and mid-run emits evTaskWaiting so the loop registers
// the task and announces it to the TaskDistributor. At construction it must not: a forked track is
// built on the loop goroutine, which would wait for itself. recordBornWaiter registers the task
// instead. The UserTask registers NO hub waiter — completion arrives via Complete, delivered to
// evtCh as a synthetic event, not fired through the hub.
func (t *track) parkHumanTask(
	e *nodeExec, node flow.Node, atConstruction bool,
) error {
	taskID, ord := t.humanTaskIdentity(e)

	// THIS execution is what is waiting (ADR-025, §2.13b.1b). A concurrent
	// instance records it on itself, so the decorator's await is the conjunction
	// over its instances rather than one instance's answer standing for all of
	// them.
	if e != nil {
		e.parked.Store(true)
	}

	t.updateState(TrackWaitForEvent)

	// hand the task to the engine's holder, so an action on it can wake a
	// released instance (ADR-007, §2.4). Declined (no registry) → the wait
	// simply stays resident.
	taken := t.holdTask(node)
	t.held.Store(taken)

	if taken {
		t.holding.Store(true)
	}

	if !atConstruction && t.instance.State() == Active {
		t.instance.emit(trackEvent{
			kind:      evTaskWaiting,
			track:     t,
			node:      node,
			taskID:    taskID,
			ord:       ord,
			iterLocal: iterationDataOf(e),
		})
	}

	return nil
}

// humanTaskIdentity gives this execution its parked-work identity and returns
// it with the ordinal that owns it.
//
// An ITERATED activity's identity belongs to the INSTANCE, not to the track
// they share: N instances parked at once must announce N addressable tasks, or
// only one is reachable and the rest complete without anyone doing them
// (ADR-020, §2.12). The decorator also learns the instance is parked, which is
// what opens its delivery box — a capability wait has no event definition to
// open one as a side effect of.
//
// A LONE activity keeps the track's single slot, so nothing about the
// non-iterated path changes.
//
// Either way the id is minted once and reused while the instance stays parked:
// a RESTORED execution carries its recorded id (ADR-020, §2.1), because the
// task outlives the instance's residency in the distributor's inbox and
// re-minting would invalidate the reference someone is about to act on.
func (t *track) humanTaskIdentity(e *nodeExec) (string, int) {
	owner := t.activityOwner()
	if owner == nil {
		t.m.Lock()
		defer t.m.Unlock()

		if t.taskID == "" {
			t.taskID = foundation.GenerateID()
		}

		return t.taskID, 0
	}

	ord := t.ordinalOf(e)

	// a restored instance adopts the id its checkpoint recorded before it is
	// asked for one, so the recorded value wins over a fresh mint.
	t.m.RLock()
	recorded := t.taskID
	t.m.RUnlock()

	if recorded == "" {
		recorded = t.taskIDRegister()[ord]
	}

	owner.adoptTaskID(ord, recorded)
	owner.parking(ord)

	id := owner.taskIDFor(ord)
	t.rememberTaskID(ord, id)

	return id, ord
}

// parkServiceTask parks a worker-dispatched ServiceTask as an external-worker wait
// node (ADR-021, §2.4): it mints a JobID (embedding the instance id so a
// completion routes back to this instance), enters TrackWaitForEvent, and emits
// evJobWaiting so the loop binds the operation input and enqueues the job. The
// track then waits on its evtCh for the worker's outcome, exactly like a UserTask
// waits for a Complete. A track born on the task — a fork straight into it, or a
// restored one — emits nothing, and recordBornWaiter hands the job over instead.
//
// The id is kept in the track, so the record names the job, and a restored track
// takes it back: it is the worker's idempotency key (ADR-021, §2.5). It is cleared
// when the track leaves the node or the pass. One slot is enough, because a worker
// task can't be a parallel Multi-Instance (snapshot.New refuses it).
func (t *track) parkServiceTask(
	e *nodeExec, node flow.Node, atConstruction bool,
) error {
	t.m.Lock()
	if t.taskID == "" {
		t.taskID = string(tasks.MakeJobID(t.instance.ID()))
	}

	jobID := t.taskID
	t.m.Unlock()

	t.updateState(TrackWaitForEvent)

	if !atConstruction && t.instance.State() == Active {
		t.instance.emit(trackEvent{
			kind:      evJobWaiting,
			track:     t,
			node:      node,
			taskID:    jobID,
			iterLocal: iterationDataOf(e),
		})
	}

	return nil
}

// messageDefIDs returns the ids of the Message-triggered definitions in defs (ADR-017,
// §2): the loop indexes these → the parked track so a fired message resolves back to
// it. Returns nil when none are Message-triggered (a Signal/Timer-only wait).
func messageDefIDs(defs []flow.EventDefinition) []string {
	var ids []string

	for _, d := range defs {
		if d.Type() == flow.TriggerMessage {
			ids = append(ids, d.ID())
		}
	}

	return ids
}

// inState checks if track state is equal to any track state from the ss.
// inState reports whether the track's current state is any of ss.
func (t *track) inState(ss ...trackState) bool {
	t.m.RLock()
	state := t.state
	t.m.RUnlock()

	return slices.Contains(ss, state)
}

// updateState sets a new state of the track and notes it in the history. TrackMerged is
// final: a token that another one has absorbed at a join must not go on, even if it has yet
// to note that it waits there.
func (t *track) updateState(newState trackState) {
	t.m.Lock()

	if t.state == newState || t.state == TrackMerged {
		t.m.Unlock()

		return
	}

	t.state = newState

	// Per-node Executing entries are recorded in prepareNodeExecution so each
	// visited node appears even when the track stays in ExecutingStep across
	// consecutive nodes; here we record the other (wait / terminal) states.
	if newState == TrackExecutingStep {
		t.m.Unlock()

		return
	}

	node := t.noteState(newState)
	t.m.Unlock()

	t.publishState(newState, node)
}

// currentState returns the track's state under the read lock.
func (t *track) currentState() trackState {
	t.m.RLock()
	defer t.m.RUnlock()

	return t.state
}

// currentStep returns current step of the track.
func (t *track) currentStep() *stepInfo {
	t.m.RLock()
	defer t.m.RUnlock()

	return t.steps[len(t.steps)-1]
}

// alive reports whether this track can still act — it has not reached a
// terminal state and has not been asked to stop.
//
// Read by the LOOP about another goroutine's track, which is safe because the
// state is mutex-guarded and the answer is only ever used to decline work: a
// track that dies immediately after this returns true simply gets work it
// then abandons, exactly as it would have without the check.
func (t *track) alive() bool {
	if t.stopIt.Load() {
		return false
	}

	return liveTrackStates[t.currentState()]
}

// stop terminates track execution.
func (t *track) stop() {
	t.stopIt.Store(true)
}

// cancelRun marks the track as interrupted and cancels its context, so that what its step
// still returns is thrown away. Loop goroutine only.
func (t *track) cancelRun() {
	t.joinGate.Lock()
	t.interrupted = true
	t.joinGate.Unlock()

	if t.cancel != nil {
		t.cancel()
	}
}

// errStopped unwinds a unit whose track was taken away while it waited — a
// cancellation, a terminate, or the loop closing its channel. awaitTrigger
// has already set the terminal state; the goroutine's remaining job is to
// stop existing, which is what the run loop does with this.
var errStopped = errors.New("the track was stopped while it waited")

// errRedispatch unwinds a unit whose step is no longer the track's current
// one, which delivery can do: an Event-Based Gateway advances onto the arm
// that fired (deliver → advanceToArm), so the gate's unit must yield rather
// than execute a node the token has moved past.
var errRedispatch = errors.New("the delivery moved this token")

// parkForDelivery blocks until this pass's trigger arrives, when the track is
// parked for one. A no-op for every node that does not wait, which is nearly
// all of them.
//
// The unit that runs a node is the thing that waits for it (ADR-025, §2.13),
// so an activity running its node N times waits N times rather than once.
func (t *track) parkForDelivery(
	ctx context.Context, step *stepInfo, e *nodeExec,
) (flow.EventDefinition, error) {
	// AN INSTANCE OF A FAN-OUT DOES NOT WAIT HERE. Its wait is the
	// DECORATOR's, which holds every instance's and applies their
	// completions serially on its own goroutine (ADR-025, §2.15a) — by the
	// time this runs, the delivery has already arrived and is being applied.
	//
	// It waited here while each instance was a goroutine of its own, and
	// that is the arrangement the ADR rules out: the node, the step list and
	// the track's own fields are the TOKEN's, not an instance's, and N
	// goroutines traversing them is a race with no natural owner.
	if e != nil && e.concurrent {
		return nil, nil
	}

	// The arm of an Event-Based Gateway doesn't wait: the gate did, and what it
	// received is the arm's (advanceToArm). Any other node has nothing here.
	if !t.inState(TrackWaitForEvent) {
		return t.takeDelivery(), nil
	}

	if !t.awaitTrigger(ctx, t.evtCh, e) {
		return nil, errStopped
	}

	// THIS EXECUTION IS RUNNING AGAIN. The flag is what a sequential
	// decorator reads to refuse advancing past a waiting iteration
	// (refuseIfParked), so leaving it set after the delivery arrived would
	// stop the iteration one pass in.
	if e != nil {
		e.parked.Store(false)
	}

	// and the handover this pass was counted for is over — see
	// iterDecorator.completeIteration. Balanced rather than reset: the count
	// belongs to the activity, not to this one wait.
	if sub := t.ownerIfResolved(); sub != nil {
		sub.delivered()
	}

	if cur := t.currentStep(); cur != nil && cur.node != step.node {
		return nil, errRedispatch
	}

	// THE DELIVERY IS THIS EXECUTION'S, and leaves the track with the unit
	// that received it (ADR-006, §2.9.1: the receiving execution captures the
	// item into its own frame).
	//
	// `deliver` stages it on the track, which is a single slot — fine while
	// one execution waits at a time, and wrong the moment N instances of one
	// activity wait concurrently: each would overwrite the others' item
	// before binding it, off its own goroutine, on a field whose own comment
	// says it is track-goroutine owned. Taking it here puts it on the unit's
	// stack, where it belongs to exactly one execution by construction.
	return t.takeDelivery(), nil
}

// takeDelivery hands over what the track has received and empties its slot.
// Track goroutine only.
func (t *track) takeDelivery() flow.EventDefinition {
	delivery := t.delivery
	t.delivery = nil

	return delivery
}

// awaitTrigger parks the track on its event channel until a trigger arrives, the
// loop releases it (dehydration, ADR-007, §2.1), the loop closes evtCh on stop,
// or the context is canceled. Zero CPU while parked (ADR-017, §2): the loop is
// the sole sender and sole closer, so a delivered event is applied on this
// goroutine. It returns true to continue the run loop (event delivered), false
// when the goroutine must return — setting the terminal state (Canceled /
// Dehydrated / Failed) accordingly.
func (t *track) awaitTrigger(
	ctx context.Context, box chan flow.EventDefinition, e *nodeExec,
) (proceed bool) {
	concurrent := e != nil && e.concurrent

	select {
	case <-ctx.Done():
		t.updateState(TrackCanceled)

		// lastErr IS THE TRACK GOROUTINE'S. A concurrent instance never waits here
		// (parkForDelivery returns first); the guard only keeps the field's single
		// writer if one ever did.
		//
		// updateState is mutex-guarded and idempotent, so it needs no guard.
		if !concurrent {
			t.lastErr = ctx.Err()
		}

		return false

	case <-t.dehydrateCh:
		// the loop released this wait's goroutine: the wait is externalized to its
		// holder; exit terminal for the goroutine, retained as a TrackDehydrated
		// record.
		t.updateState(TrackDehydrated)

		return false

	case eDef, ok := <-box:
		if !ok {
			// the loop closed evtCh on stop — terminate like a cancellation.
			t.updateState(TrackCanceled)

			return false
		}

		return t.applyTrigger(ctx, eDef, e)

	// THE TRACK'S OWN CHANNEL. The only caller passes it as box too, so this
	// case and the one above read one channel. A concurrent instance never waits
	// here (parkForDelivery).
	case eDef, ok := <-t.evtCh:
		if !ok {
			t.updateState(TrackCanceled)

			return false
		}

		return t.applyTrigger(ctx, eDef, e)
	}
}

// withdrawWait takes back the subscriptions of the wait at node if no event has ended it:
// the track was canceled or has failed. Nobody would take what comes later, and a message
// would be lost for the others who wait for it (ADR-017, §2). A decorated activity does it
// itself (endWaits).
func (t *track) withdrawWait(node flow.Node) {
	n, ok := node.(flow.EventNode)
	if !ok || t.activityOwner() != nil {
		return
	}

	if err := t.unregisterEvent(nil, n); err != nil {
		t.instance.Logger().Debug("couldn't withdraw a canceled wait",
			observability.AttrInstanceID, t.instance.ID(),
			observability.AttrTrackID, t.ID(),
			observability.AttrNodeID, n.ID(),
			observability.AttrError, err.Error())
	}
}

// applyTrigger delivers a fired definition on the track's own goroutine,
// reporting whether the run loop continues.
func (t *track) applyTrigger(
	ctx context.Context, eDef flow.EventDefinition, e *nodeExec,
) (proceed bool) {
	if err := t.deliver(ctx, eDef, e); err != nil {
		t.lastErr = err
		t.updateState(TrackFailed)

		return false
	}

	return true
}

// run is the execution loop of the track. It ends when no flow leads on from the
// node, when the track is stopped or ctx is canceled, when a step fails, when the
// loop releases the track (dehydration), or at a synchronizing join that this token
// doesn't complete or that has consumed it.
func (t *track) run(
	ctx context.Context,
) {
	// the one place for every way out: a stop may come while the wait is being armed, and
	// then nothing below ever waits for it
	defer func() {
		if t.inState(TrackCanceled, TrackFailed) {
			t.withdrawWait(t.currentStep().node)
		}
	}()

	// A stop that came before this goroutine started is seen below, as any other: the
	// track must end canceled, or it would seem to wait for ever.
	if !t.inState(TrackReady, TrackWaitForEvent) {
		return
	}

	t.ctx = ctx

	for {
		if t.stopIt.Load() {
			t.updateState(TrackCanceled)

			return
		}

		select {
		case <-ctx.Done():
			t.updateState(TrackCanceled)
			t.lastErr = ctx.Err()

			return

		default:
		}

		// Read the current step anew on each pass: for an Event-Based gateway,
		// deliver() (on THIS goroutine, in the pass before) advanced the track onto the
		// winning arm before returning Ready, so currentStep() observes the arm step,
		// not the stale gate step (ADR-005, §2.12.1).
		step := t.currentStep()

		// run while there is a step to take
		if step.state != StepCreated {
			// if the last step is finished
			// stop track running, inactivate token and return
			t.updateState(TrackEnded)

			return
		}

		// at a synchronizing join the node decides whether this token proceeds
		// (the completing arrival, the survivor) or waits (AwaitingMerge — the
		// goroutine returns). Synchronization settles before the node executes.
		proceed, err := t.synchronize(step)
		if err != nil {
			t.lastErr = err
			t.updateState(TrackFailed)

			return
		}

		if !proceed {
			return
		}

		nextFlows, err := t.executeStep(ctx, step)
		if err != nil {
			// the loop released this executor while it held something open (ADR-025,
			// §2.13). Not a discard and not a failure: the activity is mid-flight and
			// stays that way durably, the release already set TrackDehydrated, and the
			// goroutine's only remaining job is to stop existing.
			if errors.Is(err, errDehydrated) || errors.Is(err, errStopped) {
				return
			}

			// the delivery moved this token — an Event-Based Gateway
			// advances onto its winning arm inside deliver — so the unit
			// yielded rather than executing a step that is no longer
			// current. Re-dispatch on the step that IS.
			if errors.Is(err, errRedispatch) {
				continue
			}

			t.discardOrFail(ctx, err)

			return
		}

		err = t.checkFlows(nextFlows)
		if err != nil {
			t.lastErr = err

			// a cancellation breaks off the key expression of the next wait
			if ctx.Err() != nil {
				t.updateState(TrackCanceled)

				return
			}

			t.updateState(TrackFailed)

			return
		}
	}
}

// discardOrFail classifies a non-nil executeNode error (ADR-018, §2.2): a
// canceled context is a DISCARD — a boundary fire (or instance terminate)
// interrupted the activity in its execution phase, so the track ends
// TrackCanceled and the result is abandoned; the exception flow, if any, is the
// loop's own action (it applied the fire), so the discard never needs to know
// why it was canceled. Any other error is a genuine failure (TrackFailed) for
// the loop's Error-boundary / instance-fault path.
func (t *track) discardOrFail(ctx context.Context, err error) {
	if ctx.Err() != nil {
		t.updateState(TrackCanceled)
		t.lastErr = ctx.Err()

		return
	}

	t.lastErr = err

	// A typed BpmnError is a thrown BPMN fault (ADR-013, §2.10): announce Thrown
	// before the track flips to Failed, so the stream carries the fault triple
	// Thrown → (Caught | Uncaught). An untyped error is a technical failure, not
	// a BPMN fault, and has no Thrown fact.
	var be *events.BpmnError
	if errors.As(err, &be) {
		node := t.currentStep().node
		t.instance.report(observability.Fact{
			Kind:     observability.KindFault,
			Phase:    observability.PhaseThrown,
			NodeID:   node.ID(),
			NodeName: node.Name(),
			Details:  map[string]string{observability.AttrError: be.Code},
		})
	}

	// the per-step failure record: the failing step is marked before the
	// track-level terminal state, so the step history names where the failure
	// happened, not just that it did.
	t.currentStep().state = StepFailed

	t.updateState(TrackFailed)
}

// synchronize handles a synchronizing-join node (ADR-005, §2.4). For a node that
// is not a synchronizing join, or has at most one incoming flow, it returns true
// (proceed) immediately. Otherwise it calls the node's atomic Arrive with the
// incoming flow this token arrived on:
//
//   - not complete: the track becomes AwaitingMerge, tells the loop (evAwaiting)
//     and returns false — the run goroutine then returns (no goroutine is kept);
//   - complete: this track is the survivor — it declares the merge (evMerged,
//     which flips the absorbed tracks to Merged) before the node executes, then
//     returns true to proceed.
//
// The survivor's prev (its creation lineage) is left untouched: a token at a
// join has many parents, but TokenPath.ParentID holds one. The convergence is
// represented by the absorbed tracks' own path entries — each terminating at
// the join, Consumed — not by folding their ids into the survivor's parent slot.
//
// The attempt of a retry is past the join already, and proceeds.
//
// An error means that the engine has given the join wrong parameters.
func (t *track) synchronize(step *stepInfo) (proceed bool, err error) {
	if step.joined || len(step.node.Incoming()) <= 1 {
		return true, nil
	}

	// at a Complex join the loop notes the arrival too (ADR-005, §2.11)
	if _, ok := step.node.(exec.ActivationJoin); ok {
		return t.awaitVerdict(step.node), nil
	}

	sj, ok := step.node.(exec.SynchronizingJoin)
	if !ok {
		return true, nil
	}

	var inFlowID string
	if step.inFlow != nil {
		inFlowID = step.inFlow.ID()
	}

	var (
		complete bool
		merged   []string
	)

	// a record that shows the survivor behind the join has to show the merge too, and
	// the loop has yet to hear of it
	t.movesOwed.Add(1)

	arrived, err := t.arrive(func() (err error) {
		complete, merged, err = sj.Arrive(t.scopeID, inFlowID, t.ID())

		return err
	})
	if !complete {
		t.movesOwed.Add(-1)
	}

	if err != nil {
		return false, arrivalRefused(step.node, err)
	}

	if !arrived {
		return false, nil
	}

	if complete {
		// the completing arrival is the survivor: declare the merge (the loop
		// flips the absorbed tracks to Merged) and proceed. prev is not touched —
		// see the doc comment on why convergence is not a parent edge.
		t.markSurvivor()
		t.instance.emit(trackEvent{
			kind: evMerged, track: t, mergedIDs: merged, owed: true,
		})

		return true, nil
	}

	// A non-completing arrival at a reachability join (OR-join) cannot decide
	// alone — the loop owns the reachability test and may yet resume this very
	// goroutine as the survivor. So it parks: suspend mid-run, blocked on parkCh,
	// until the loop signals its fate (ADR-005, §2.10). A plain join (Parallel)
	// instead returns and lets the goroutine end (AwaitingMerge).
	if _, isReach := step.node.(exec.ReachabilityJoin); isReach {
		return t.awaitVerdict(step.node), nil
	}

	t.updateState(TrackAwaitingMerge)

	return false, nil
}

// arrivalRefused is the error of a join that has refused an arrival. The parameters come
// from the engine alone, so it is a broken invariant and fails the instance: an arrival
// can't fail otherwise (ADR-033, §2.10).
func arrivalRefused(node flow.Node, err error) error {
	return errs.New(
		errs.M("broken invariant: join %q has refused an arrival", node.ID()),
		errs.C(errs.BrokenInvariant),
		errs.E(err))
}

// markSurvivor says that the track goes on from the join at which it stands. The record
// reads the mark, so it is written under the mutex.
func (t *track) markSurvivor() {
	t.m.Lock()
	t.steps[len(t.steps)-1].joined = true
	t.m.Unlock()
}

// arrive reports the token to a join, unless the loop has canceled the track: such a track
// ends as canceled, and the join never hears of it.
func (t *track) arrive(report func() error) (arrived bool, err error) {
	t.joinGate.Lock()
	canceled := t.interrupted

	if !canceled {
		err = report()
	}
	t.joinGate.Unlock()

	if canceled {
		t.updateState(TrackCanceled)
	}

	return !canceled, err
}

// awaitVerdict parks the track at a join that the loop decides about, until the loop
// signals its fate (ADR-005, §2.10). It reports whether the track goes on as the survivor;
// one that was merged away or canceled ends.
func (t *track) awaitVerdict(join flow.Node) bool {
	t.updateState(TrackAwaitSync)
	// Carry the join node so the loop records the park from the event itself, never
	// inferring it from its position view (ADR-017, §2).
	t.instance.emit(trackEvent{kind: evParked, track: t, node: join})

	select {
	case <-t.parkCh:
		return !t.inState(TrackMerged)

	case <-t.ctx.Done():
		t.updateState(TrackCanceled)

		return false
	}
}

// executeNode tries to execute flow.Node n.
// On succes it returns a list (probably empty) of outgoing sequence flows.
// On failure it returns error.
//
// The execution runs on its own frame (ADR-010, §2.3): the consumer role
// loads into it, the node executes against the per-execution environment,
// the producer role fills it, and the frame commits atomically on success.
// The deferred Discard is a no-op after a successful commit, so a failure at
// ANY stage leaves the container scope untouched.
func (t *track) executeNode(
	ctx context.Context,
	step *stepInfo,
) ([]*flow.SequenceFlow, error) {
	// through a UNIT, not straight into the sequence (ADR-025, §2.13b). Its
	// callers — a decorator's exit, a composite's exit — are running the
	// node as the activity's single instance, which is precisely what a
	// unit is, and routing them through it leaves ONE path from "execute
	// this node" to the sequence that does it.
	return newNodeExec(t, step, 0).run(ctx)
}

// executeNodeAs runs the node as ONE instance of its activity.
//
// **The whole sequence belongs to the unit** (ADR-025, §2.13b) — opening the
// frame, seeding it, binding the instance's own data, loading the declared
// inputs, running the node, the cancellation checkpoint, the commit — which
// is why this reads as one function rather than as steps a caller strings
// together. A decorator wraps THIS, not a sequence it has to reproduce.
//
// It remains a track method because every phase legitimately touches track
// state (the compensation seed, the received item, the step, the history);
// the unit owns the ORDER, which is what makes it wrappable.
//
// ai carries what distinguishes this instance from its siblings: the data
// only it sees, and the capture that takes its result before the commit makes
// the output's name a shared one. A plain node is the degenerate case — one
// instance, no local data.
func (t *track) executeNodeAs(
	ctx context.Context,
	step *stepInfo,
	ai activityIteration,
) ([]*flow.SequenceFlow, error) {
	// THE UNIT PARKS ITS OWN PASS (ADR-025, §2.13). Parking once per STEP, above
	// executeStep, would let every pass of an iterated activity after the first
	// delivery execute its node without waiting at all (#313).
	//
	// Ahead of the frame open, because the delivery's payload is captured
	// INTO that frame (ADR-006, §2.9.1): the receiving execution binds its own
	// item, so it must have received it by the time the frame exists.
	delivery, err := t.parkForDelivery(ctx, step, ai.exec)
	if err != nil {
		return nil, err
	}

	// a fan-out's instance arrives with its payload already in hand: the
	// decorator took the delivery and is applying it (ADR-025, §2.15a).
	if delivery != nil {
		ai.delivery = delivery
	}

	ne, ok := step.node.(exec.NodeExecutor)
	if !ok {
		return nil,
			errs.New(
				errs.M("node doesn't provide exec.NodeExecutor interface"),
				errs.C(errorClass, errs.TypeCastingError),
				errs.D(observability.AttrNodeID, step.node.ID()),
				errs.D(observability.AttrNodeName, step.node.Name()))
	}

	f, err := t.instance.sc.openFrameAt(t.ID(), step.node.ID(), t.scopePath)
	if err != nil {
		return nil,
			errs.New(
				errs.M("couldn't create the execution frame for node %q",
					step.node.Name()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
	}

	// Stage this instance's payload as soon as its frame exists, not at
	// finalize: the node's own Exec reads it through the execution environment
	// (execEnv.ReceivedItem), which resolves from the FRAME — per execution —
	// before falling back to the track's single slot. A ReceiveTask produces its
	// output from it, so binding it later would starve the node that needs it.
	if ai.delivery != nil {
		f.SetDelivery(ai.delivery)
		f.SetReceived(msgflow.CaptureItem(ai.delivery))
	}
	defer f.Discard()

	// A compensation-handler track reads the ledger entry's snapshot, not the
	// current scope (ADR-026, §2.5): the snapshot params are seeded as frame
	// INPUTS — resolved frame-first on reads, and never committed (Commit pushes
	// only outputs and puts, so writes go live).
	if t.compFrameSeed != nil {
		if serr := seedFrameInputs(f, t.compFrameSeed); serr != nil {
			return nil, serr
		}
	}

	// ONE ITERATION of an activity carries its own data frame-local (ADR-025,
	// §2.2): binding it at the shared container scope is safe only while one
	// iteration runs at a time, and a parallel Multi-Instance runs them at once.
	// Bound before the node loads its inputs, which resolve frame-first through
	// it.
	if len(ai.local) > 0 {
		if berr := f.BindLocal(ai.local...); berr != nil {
			return nil, berr
		}
	}

	if perr := t.prepareNodeExecution(ctx, step, f); perr != nil {
		return nil, perr
	}

	nexts, err := t.executeNodeCore(ctx, step, ne, f, ai.exec.forIteration())

	// The interruption checkpoint (ADR-018, §2.2): cancellation wins over the
	// returned error AND over success. A boundary fire (or instance terminate)
	// cancels t.ctx; a ctx-honoring op returns early, a ctx-ignoring op returns
	// late — either way the result is abandoned BEFORE finalize, so no output is
	// committed (the deferred f.Discard rolls the frame back) and no flow is
	// followed. Tested on ctx.Err(), not on err: a canceled op may return
	// context.Canceled, a wrapped error, or even nil — if the context is done the
	// result is discarded. The run loop maps a done ctx to TrackCanceled, not
	// TrackFailed, so an interrupted activity is never mis-routed as a failure.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err != nil {
		return nil, err
	}

	if err := t.finalizeNodeExecution(ctx, step, f, ai); err != nil {
		return nil, err
	}

	return nexts, nil
}

// activityIteration is what distinguishes ONE instance of an activity from its
// siblings when a decorator drives several of them (ADR-025, §2.13).
type activityIteration struct {
	// exec is the EXECUTOR running this instance, when one owns it. It rides
	// here so a park is recorded against the execution that is waiting rather
	// than against the track its siblings share (ADR-025, §2.13: "a node
	// executor … owns that node's wait").
	//
	// nil for a plain activity, whose track and execution are the same thing.
	exec *nodeExec

	// capture, when set, is called with this execution's frame once the node
	// has produced its outputs and BEFORE they commit to the shared
	// container scope. It is how a decorator takes ONE instance's declared
	// output for positional assembly (ADR-025, §2.6): with no
	// per-instance scope to read it from, concurrent siblings overwrite the
	// output's name in the container scope, so the value has to be taken
	// while it is still this instance's own.
	capture func(f *scope.Frame) error

	// delivery is what THIS execution has received, taken off the track by
	// parkForDelivery and bound into this instance's own frame (ADR-006,
	// §2.9.1). nil for a node that did not wait.
	delivery flow.EventDefinition

	// local is this iteration's own data — the 0-based loopCounter and, for a
	// collection-driven Multi-Instance, its split input item. Bound frame-local,
	// so a sibling cannot overwrite it and it never reaches the shared container
	// scope (ADR-025, §2.2).
	local []data.Data
}

// prepareNodeExecution marks the step started and runs the consumer role:
// the node loads its inputs and properties into the execution frame.
func (t *track) prepareNodeExecution(
	ctx context.Context,
	step *stepInfo,
	f *scope.Frame,
) error {
	if t.stepTransitionsVisible() {
		t.updateState(TrackExecutingStep)
		t.record(TrackExecutingStep) // record this node visit (path + timing)
	}

	step.state = StepStarted

	return t.loadIncomingData(ctx, step.node, f)
}

// stepTransitionsVisible reports whether THIS execution is a step of the
// token, and so should move the track's state and add a history entry.
//
// It is false exactly while the track is ITERATING: an activity is one step
// of its token however many instances run it, so the instances fall below
// the state machine's granularity (ADR-025, §2.13b.1e). Reporting each one
// would say a five-instance activity was five step executions, and the
// history entry is a read-copy-store over an atomic pointer rather than a
// CAS — so concurrent instances would drop entries rather than miscount
// loudly.
//
// This replaced an `inSet` flag threaded from the decorator, through the
// executor, into here: a piece of "I am one of N" traveling inward through
// three layers to ask the driver to do less. The track knows its own state,
// so nothing needs to be passed.
func (t *track) stepTransitionsVisible() bool {
	return !t.inState(TrackIterating)
}

// executeNodeCore runs the node's executor against the per-execution
// environment and returns its outgoing flows.
func (t *track) executeNodeCore(
	ctx context.Context,
	step *stepInfo,
	ne exec.NodeExecutor,
	f *scope.Frame,
	iteration bool,
) ([]*flow.SequenceFlow, error) {
	step.state = StepExecuting

	env := newExecEnv(t.instance, f, t)
	env.iteration = iteration

	nexts, err := ne.Exec(ctx, env)
	if err != nil {
		return nil, err
	}

	// A diverging gateway's execution IS its branch decision (ADR-013, §2.6):
	// announce the chosen outgoing flows here, at the one node-execution site,
	// rather than coupling each gateway's Exec to observation. A converging
	// gateway (single outgoing merge/join) is a pass-through, not a decision.
	if _, isGateway := step.node.(gatewayNode); isGateway &&
		len(step.node.Outgoing()) > 1 {
		t.announceGatewayDecision(step.node, nexts)
	}

	return nexts, nil
}

// gatewayNode marks a gateway among executed nodes: only gateways carry a default
// flow. It attributes a branch decision without NodeType() (which panics on the
// bare BaseNode some tests use) and without importing the gateways package.
type gatewayNode interface {
	DefaultFlow() *flow.SequenceFlow
}

// announceGatewayDecision emits a gateway's chosen branches (ADR-013, §2.6):
// the gateway node and the ids of the outgoing flows its Exec selected.
func (t *track) announceGatewayDecision(
	node flow.Node,
	chosen []*flow.SequenceFlow,
) {
	ids := make([]string, 0, len(chosen))
	for _, cf := range chosen {
		ids = append(ids, cf.ID())
	}

	t.instance.report(observability.Fact{
		Kind:     observability.KindGatewayDecision,
		Phase:    observability.PhaseBranchesChosen,
		NodeID:   node.ID(),
		NodeName: node.Name(),
		Details:  map[string]string{observability.AttrChosenFlows: strings.Join(ids, ",")},
	})
}

// beginCommit says that a step begins to write its data. It waits while a record is read, so
// that the record has the data of a step and the position behind it, or neither. The mark
// goes when the position shows the end of the step: advance, setLoopCounter, or the
// loop's own account of the iterations (scopeIterPost).
func (t *track) beginCommit() {
	t.instance.cut.RLock()
	defer t.instance.cut.RUnlock()

	t.ahead.Add(1)
}

// finalizeNodeExecution marks the step ended, enters the results-processing
// stage, runs the producer role and commits the execution frame — the only
// moment the node's results reach the container scope, as one atomic batch.
//
// The track transitions to TrackProcessStepResults here so the ADR-001, §4.2
// state machine (… → TrackExecutingStep → TrackProcessStepResults → …) is
// real and observable in the token history, not just a declared constant. The
// stage projects TokenAlive (the token still sits on the node until the
// outgoing flows are resolved).
func (t *track) finalizeNodeExecution(
	ctx context.Context,
	step *stepInfo,
	f *scope.Frame,
	ai activityIteration,
) error {
	step.state = StepEnded

	if t.stepTransitionsVisible() {
		t.updateState(TrackProcessStepResults)
	}

	// ahead of the outputs: an association writes into a Data Object at once
	t.beginCommit()

	if err := t.uploadOutgoingData(ctx, step.node, f); err != nil {
		return err
	}

	// take this instance's own output before the commit makes the name a
	// shared one (ADR-025, §2.6).
	if ai.capture != nil {
		f.ShowOutputs()

		if cerr := ai.capture(f); cerr != nil {
			return cerr
		}
	}

	// The changed-path set is the activity-boundary change signal — one
	// DataChange fact per changed path (ADR-013, §2.10). A failed Commit returns
	// a nil set, so the report is naturally a no-op then.
	changes, err := f.Commit()
	t.reportDataChanges(step.node, changes)
	t.reportDataMovements(step.node, f)
	t.signalDataCommit(step.node, changes)

	return err
}

// checkFlows processes a node's outgoing flows. The track continues on the
// first (cyclic-preferred) flow carrying its current token; any remaining
// flows are a fork — handed to the loop, which builds one new track per extra
// flow (each new track self-creates its own token on execution). 1:1
// track:token holds: the parent keeps its single token, no split.
func (t *track) checkFlows(flows []*flow.SequenceFlow) error {
	return t.advance(succsOf(flows))
}

// advance applies a settled node's successors: no successor ends the track,
// otherwise one continues it and the rest fork. It is the single implementation
// of the continue/fork/end rules, shared by both sources of succession — a
// node's outgoing sequence flows (checkFlows) and an Ad-Hoc Router's answer
// (ADR-035, §2.2).
func (t *track) advance(succs []successor) error {
	if len(succs) == 0 {
		// parallel iterations have steps of their own and leave this one untouched: run
		// would take it for a step still to do
		t.currentStep().state = StepEnded
		t.updateState(TrackEnded)

		return nil
	}

	// if any successor is cyclic on the current node, it becomes the
	// track's next step.
	nextNode, next := 0, succs[0]
	for i, s := range succs {
		if s.node.ID() == t.currentStep().node.ID() {
			nextNode, next = i, s
			break
		}
	}

	// the track continues onto the chosen successor (it carries its single
	// position; no token object). inFlow records the flow it arrived on so a
	// synchronizing-join target knows which incoming flow this token came from;
	// it is nil for a Router-chosen activity, which arrived on no branch.
	nextStep := stepInfo{
		node:   next.node,
		inFlow: next.inFlow,
		state:  StepCreated,
	}

	// A leaf with a Compensation boundary snapshots its visible data HERE
	// (ADR-026, §2.5), on the track goroutine right after its own commit — the
	// loop's ledger append runs later, and by then a downstream node may have
	// already committed newer values (commits bypass the loop). The capture is
	// carried on the evMoved emit below.
	var compSnap []data.Data

	t.m.RLock()
	completed := t.steps[len(t.steps)-1].node
	t.m.RUnlock()

	compensable := !opensChildScope(completed) &&
		compensationBoundaryHandlerOf(completed) != nil
	if compensable {
		snap, serr := t.instance.sc.plane.SnapshotAt(t.scopePath)
		if serr != nil {
			return errs.New(
				errs.M("couldn't snapshot %q for the compensation ledger",
					completed.Name()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(serr))
		}

		compSnap = snap
	}

	// a recorded timer plan belonged to the wait that is left here: the next one
	// has its own
	t.timerHinted = false

	owed := compensable || len(succs) > 1

	// Guard the append: checkNodeType below may register a mid-flow event whose
	// waiter fires synchronously (a broker-buffered message) and reads t.steps
	// from its own goroutine via ProcessEvent -> updateState -> record.
	t.m.Lock()
	if owed {
		t.movesOwed.Add(1)
	}

	t.steps = append(t.steps, &nextStep)
	t.ahead.Store(0)
	// the id named the work of the node just left; the next node has its own
	t.taskID = ""
	// and so did the pass and the results, if that node was iterated
	t.loopCounter = 0
	t.results.Store(nil)
	t.iterRecord = nil
	t.forgetTaskIDs()
	// and the deadlines, if it waited for a timer
	t.timers = nil
	t.m.Unlock()

	// Report the advance to the loop — the sole owner of the position view
	// (ADR-017, §2). The node is carried in the event so the loop never reads
	// currentStep cross-goroutine. Reached only from run() (instance Active), so
	// no construction gating.
	//
	// Emitted BEFORE checkNodeType, and the order is load-bearing. For a wait
	// node checkNodeType declares the wait and emits evWaiting, which is a
	// checkpoint trigger; the completed predecessor's ledger entry rides on THIS
	// evMoved, so the loop applies it before it hears of the wait. A record
	// without that entry would restore an instance that never compensates the
	// activity; movesOwed holds such a record back. The emit is a channel send,
	// not a round trip, and the wait is not yet declared, so nothing here widens
	// the window in which a fired event could find no subscriber.
	extras := make([]successor, 0, len(succs)-1)
	for i, s := range succs {
		if i != nextNode {
			extras = append(extras, s)
		}
	}

	t.instance.emit(trackEvent{
		kind:         evMoved,
		track:        t,
		node:         nextStep.node,
		forks:        len(extras) != 0,
		owed:         owed,
		compSnapshot: compSnap,
	})

	// The remaining successors fork, and the loop constructs the new tracks: a track
	// never mutates instance state itself. They start after this branch has armed its
	// wait below, because one of them may throw the signal that this one catches, and
	// a signal is kept for nobody. The move has announced the fork, so no record is
	// written between the two (ADR-033, §2.2). Deferred, because the branches are
	// owed even if the wait can't be armed.
	if len(extras) != 0 {
		defer t.instance.emit(trackEvent{kind: evFork, track: t, succs: extras})
	}

	// The token continues on this track to nextStep's node. newTrack only
	// classified the track's initial node, so a mid-flow event node (e.g. a
	// ReceiveTask reached from an upstream node) must be classified here too —
	// otherwise it would execute without registering its event or parking the
	// track. checkNodeType is a no-op for non-event nodes.
	if err := t.checkNodeType(nextStep.node, false); err != nil {
		return err
	}

	// a wait-for-completion Compensation throw parked in checkNodeType above:
	// its deferred evCompensate goes out now, AFTER the evMoved that ledgers the
	// predecessor.
	if t.pendingCompensate != nil {
		ev := *t.pendingCompensate
		t.pendingCompensate = nil
		t.instance.emit(ev)
	}

	return nil
}

// unregisterEvent ends the wait at the event node n. e is the execution
// whose wait has ended, or nil if the track has only one.
func (t *track) unregisterEvent(e *nodeExec, n flow.Node) error {
	en, ok := n.(flow.EventNode)
	if !ok {
		return errs.New(
			errs.M("node %q[%s] doesn't implement flow.EventNode interface",
				n.Name(), n.ID()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	// one that can't be withdrawn doesn't keep the others
	var failed []error

	for _, eDef := range en.Definitions() {
		// a Conditional definition was never hub-registered (ADR-006, §2.7 —
		// loop-owned); unregistering it would be a guaranteed miss.
		if eDef.Type() == flow.TriggerConditional {
			continue
		}

		// Symmetric with arming: when the ACTIVITY owns the subscription, the
		// withdrawal is due only once none of its instances waits on the definition
		// any more. Withdrawing on the first instance to finish would take its
		// siblings' wait with it — the failure ADR-006, §2.9.5 names, and the
		// reason the entry's lifetime is stated as "while any instance awaits"
		// rather than per-pass.
		proc := eventproc.EventProcessor(t)

		if owner := t.activityOwner(); owner != nil {
			if !owner.stopped(eDef, t.ordinalOf(e)) {
				t.instance.refreshKeys(eDef.ID())

				continue
			}

			proc = owner
		} else if eDef.Type() == flow.TriggerMessage {
			proc = messageWait{t: t}
		}

		if err := t.instance.UnregisterEvent(proc, eDef.ID()); err != nil {
			failed = append(failed, errs.New(
				errs.M("failed to unregister event"),
				errs.C(errorClass, errs.OperationFailed),
				errs.D(observability.AttrTrackID, t.ID()),
				errs.D(observability.AttrEventDefinitionID, eDef.ID()),
				errs.D(observability.AttrEventDefinitionType, string(eDef.Type())),
				errs.E(err)))
		}
	}

	return errors.Join(failed...)
}

// loadIncomingData checks if the flow.Node n implements flow.NodeDataConsumer
// and if so, calls the LoadData of the Node from input DataObjects.
func (t *track) loadIncomingData(
	ctx context.Context,
	n flow.Node,
	f *scope.Frame,
) error {
	dc, ok := n.(exec.NodeDataConsumer)
	if !ok {
		return nil
	}

	return dc.LoadData(ctx, f)
}

// uploadOutgoingData checks if the flow.Node n impmements flow.NoadDataProducer
// and if so, calls the UploadData of the Node.
func (t *track) uploadOutgoingData(
	ctx context.Context,
	n flow.Node,
	f *scope.Frame,
) error {
	dp, ok := n.(exec.NodeDataProducer)
	if !ok {
		return nil
	}

	return dp.UploadData(ctx, f)
}

// --------------------- exec.EventProcessor interface -------------------------

// ProcessEvent (eventproc.EventProcessor) is called by a Signal/Timer producer on its OWN
// goroutine when an event fires (a message comes through messageWait instead —
// ADR-017, §2). It does NOT touch track state: it hands the event to the per-instance loop,
// which dispatches it to this track's evtCh, where deliver() applies it on the track's own
// goroutine. Returns once enqueued, not once applied.
func (t *track) ProcessEvent(
	_ context.Context,
	eDef flow.EventDefinition,
) error {
	if eDef == nil {
		return errs.New(
			errs.M("track.ProcessEvent: a nil EventDefinition isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed, errs.InvalidParameter))
	}

	t.instance.emit(trackEvent{kind: evDeliver, track: t, eDef: eDef})

	return nil
}

// deliver applies a fired event to the waiting node on the track's OWN goroutine: run()
// receives it from evtCh — the loop having already passed the correlation gate (ADR-017,
// §2) — and calls this. It lets the node process the payload, unregisters the node's
// event definitions, advances onto the winning arm for an Event-Based gateway, and
// returns the track to Ready so run() resumes. No event mutex and no WaitForEvent guard:
// the loop guarantees a single delivery to a parked track, so this goroutine is the only
// one touching the track's state.
func (t *track) deliver(
	ctx context.Context,
	eDef flow.EventDefinition,
	e *nodeExec,
) error {
	if ctx == nil {
		ctx = t.ctx
	}

	// Read the waiting node's position. t.steps is written only by this goroutine, but t.m is
	// held here uniformly with the other steps accessors (currentStep / record) so the loop's
	// merge-path record() — finalizing a quiescent merged track — never races an append
	// (ADR-017, §2). path() / Token() read the lock-free hist projection, not t.steps.
	t.m.RLock()
	n := t.steps[len(t.steps)-1].node
	t.m.RUnlock()

	ep, ok := n.(eventproc.EventProcessor)
	if !ok {
		return errs.New(
			errs.M("node %q(%s) doesn't support event processing",
				n.Name(), n.ID()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	if lost, ok := eDef.(*lostWait); ok {
		return registrationErr(n, lost, lost.cause)
	}

	// The node only accepts or refuses the definition; a refused one replaces nothing.
	if err := ep.ProcessEvent(ctx, eDef); err != nil {
		return err
	}

	// THIS delivery is kept by the receiving execution — never by the shared
	// node (ADR-006, §2.9.1).
	//
	// A CONCURRENT iteration takes it on ITSELF: the track's slot is one field
	// shared by the N iterations of one activity, and one taking the other's
	// delivery binds an approval to the wrong iteration.
	if e != nil && e.concurrent {
		e.delivery = eDef
	} else {
		t.delivery = eDef
	}

	// A UserTask (human task) parked without a hub waiter (parkHumanTask) — there
	// is nothing to unregister. Only an event catch (flow.EventNode) is torn down
	// from the hub after delivery.
	if _, isEvent := n.(flow.EventNode); isEvent {
		if err := t.unregisterEvent(e, n); err != nil {
			return errs.New(
				errs.M("node %q[%s] unregister events failed", n.Name(), n.ID()),
				errs.E(err))
		}
	}

	// A wait held by an engine-level holder rather than a hub waiter (ADR-007,
	// §2.4) withdraws its holds here: the wait fired, so neither its deadline
	// nor its subscriptions may outlive it — a stale hold would wake a later
	// dehydration cycle spuriously. For an Event-Based Gateway this is also the
	// withdraw-the-losing-siblings step: the whole set goes at once.
	// It comes after the unregistration, which ends the wait of an iteration: while one
	// waits, the holds stay.
	t.releaseHolds()

	// An Event-Based gateway subscribes on behalf of its arms (ADR-005, §2.12.1): the
	// fired event belongs to one of those arm nodes, not the gate. Advance the track
	// onto the winning arm so run() executes the arm — its payload is in t.delivery,
	// which the arm takes (parkForDelivery), and it is not re-registered as a waiter, so
	// it continues straight to its outgoing flow; the gate itself is never executed. A
	// plain catch event (no ArmFor) is executed in place, as before.
	if er, ok := n.(eventRouter); ok {
		t.advanceToArm(n, er, eDef)
	}

	t.updateState(TrackReady)

	return nil
}

// eventRouter is implemented by a node (the Event-Based gateway) that subscribes for
// several arm nodes at once and resolves a fired event to the arm that owns it.
type eventRouter interface {
	ArmFor(flow.EventDefinition) (flow.Node, bool)
}

// advanceToArm appends a step for the gate's winning arm so the run loop executes the
// arm (its event already in t.delivery, the arm not re-registered as a waiter) rather
// than the gate; the gate→arm sequence flow becomes the step's inFlow. It runs on the
// track's own goroutine; the t.steps append is guarded by t.m, because the loop reads
// t.steps too (currentStep).
func (t *track) advanceToArm(
	gate flow.Node,
	er eventRouter,
	eDef flow.EventDefinition,
) {
	arm, ok := er.ArmFor(eDef)
	if !ok {
		// Unreachable in practice: the gate's ProcessEvent (called just above)
		// already resolved this arm, so ArmFor cannot miss here. If it
		// somehow did, append nothing — the loop re-enters the gate, whose Exec
		// fails loudly, rather than advancing onto a nil arm.
		return
	}

	var armFlow *flow.SequenceFlow

	for _, of := range gate.Outgoing() {
		if of.Target().Node().ID() == arm.ID() {
			armFlow = of

			break
		}
	}

	t.m.Lock()
	t.steps = append(t.steps, &stepInfo{
		node:   arm,
		inFlow: armFlow,
		state:  StepCreated,
	})
	t.m.Unlock()

	// Report the arm advance to the loop, like checkFlows (ADR-017, §2): the winning arm
	// becomes this track's position in the loop's own view.
	t.instance.emit(trackEvent{kind: evMoved, track: t, node: arm})
}

// -----------------------------------------------------------------------------

// setLoopCounter publishes the pass ordinal under the track mutex: the
// decorator's runner goroutine writes it while the loop reads it — the
// capture, the iteration mirror and the scope facts.
func (t *track) setLoopCounter(i int) {
	t.m.Lock()
	defer t.m.Unlock()

	// the id names the work of one pass
	if t.loopCounter != i {
		t.taskID = ""
	}

	t.loopCounter = i
	// the passes before this one are over
	t.ahead.Store(0)
}

// loopCounterSnap reads the ordinal under the mutex — the loop-side
// reader half of setLoopCounter.
func (t *track) loopCounterSnap() int {
	t.m.RLock()
	defer t.m.RUnlock()

	return t.loopCounter
}

// takeIterSeed hands the restored executor set to the activity starting now,
// and clears it (ADR-025, §2.13).
//
// The clear is the point. A seed describes the instances of ONE activity —
// the one the track was restored on — and a restored track does not stop
// there: it finishes that activity and walks on through the graph. Left in
// place, the seed would still be sitting on the track when the token reached
// the NEXT iterated activity, whose decorator would read another activity's
// ordinals as its own and skip every instance recorded completed. Those
// instances would never run, and nothing would say so — the run would simply
// produce a shorter result.
//
// Only a decorator calls this, which is exactly the set that can be handed
// one: a seed reaches a track only when the capture wrote an IterationRecord
// for it, and only an iterated activity has one.
func (t *track) takeIterSeed() *checkpoint.IterationRecord {
	seed := t.iterSeed
	t.iterSeed = nil

	return seed
}
