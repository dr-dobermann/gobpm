/*
Package instance provides process instance management for BPMN execution.

This package is part of GoBPM - Business Process Management Engine for Go.
See LICENSE file for license information.

Author: dr-dobermann (rgabitov@gmail.com)
Repository: https://github.com/dr-dobermann/gobpm
*/
package instance

import (
	"context"
	"fmt"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	engrenv "github.com/dr-dobermann/gobpm/pkg/renv"
)

const errorClass = "INSTANCE_ERROR"

// Instance represents a process instance for execution.
type Instance struct {
	startTime time.Time
	// cpTried is when the lease was last written, or was to be. Loop only.
	cpTried time.Time
	// cpExpiry is when the lease in the record runs out. Loop only.
	cpExpiry time.Time
	ctx      context.Context
	cancel   context.CancelFunc
	engrenv.EngineRuntime
	td                  interactor.TaskDistributor
	parentEventProducer eventproc.EventProducer
	events              chan trackEvent
	// triggers brings what the holders of the engine have received for this instance.
	// A loop that is releasing its tracks doesn't read it: nothing waits here any
	// more, and the trigger has to wake the instance from its record.
	triggers chan trackEvent
	// idle asks the loop to look again whether the instance can leave memory: what
	// kept it there has ended without an event.
	idle        chan struct{}
	taskReq     chan taskRequest
	jobReq      chan jobRequest
	callReq     chan callRequest
	scopeReq    chan scopeRequest
	incidentReq chan incidentRequest
	invoker     exec.ProcessInvoker
	// result holds the declared outputs read at normal completion (ADR-040,
	// §2.3): the contract's committed values, written once by the loop in
	// exitLoop; copy-on-write (the tracksSnap pattern), since a host may ask
	// Outputs() at any time and a read racing the store must see nothing or
	// the whole result. nil for a
	// contract-less process and after an abnormal end.
	result      atomic.Pointer[[]data.Data]
	waitHolders exec.WaitHolders
	sc          instanceScope
	corr        correlator
	// performers records who completed each human task, served read-only through
	// the RUNTIME subtree and carried across a hydrate (ADR-020, §2.4.2).
	performers *performers
	// iterations records what each iterated activity did — the durable half of
	// the iteration runtime attributes, keyed by activity id so two concurrent
	// iterations stay distinguishable (ADR-025, §2.9.2).
	iterations      *iterations
	iterationOwners *iterationOwners
	now             func() time.Time
	tracksSnap      atomic.Pointer[[]*track]
	lastErr         atomic.Pointer[error]
	s               *snapshot.Snapshot
	tracks          map[string]*track
	// incidents is the durable record of unhandled failures (ADR-036, §2.1),
	// keyed by incident id. Mutated only on the loop goroutine; carried into the
	// checkpoint (ADR-036, §2.5). incidentsSnap is its projection for lock-free
	// reads off the loop.
	incidents map[string]*incident
	// pendingIncidentOp is an operator op riding a rebuild, consumed once by the
	// loop before its park decision.
	pendingIncidentOp *incidentRequest
	// pendingCancel is an operator cancel riding a rebuild.
	pendingCancel *cancelRequest
	// incidentsSnap is the copy-on-write projection IncidentViews serves —
	// rebuilt by the loop after every incident mutation (the tracksSnap
	// pattern).
	incidentsSnap atomic.Pointer[[]IncidentView]
	loopDone      chan struct{}
	// settled is closed when the instance reaches a TERMINAL state — and only
	// then. loopDone closes on EVERY loop exit, dehydration included, so it
	// cannot answer "has this instance finished?": a released instance has no
	// loop but is very much still in flight. The engine owns this channel per
	// instance ID and hands the SAME one to each rebuild, so a caller waiting on
	// it waits across dehydration cycles. nil for an instance nobody is waiting
	// on.
	settled chan struct{}
	// lost is closed when the instance stops belonging to this engine (ADR-033,
	// §2.8). newOwner is the engine that has it then, empty if none does. It is
	// written before the state becomes Detached, and read after.
	lost     chan struct{}
	newOwner string
	// engineStop is closed when the engine is being stopped; nil without an engine.
	engineStop <-chan struct{}
	// parentInstanceID/callNodeID are the call linkage (ADR-023, §2.7): when
	// set, report stamps them on every fact so a child instance's trace stitches
	// back to its caller's Call Activity node. Empty for a top-level instance.
	parentInstanceID string
	callNodeID       string
	// cpOwner arms checkpointing; its int-sized siblings
	// (cpTTL/cpRecVersion/cpIncarnation) sit at the struct tail, outside the GC
	// pointer scan (fieldalignment). cpGroup is the engine's group every record
	// is stamped with (ADR-033, §2.8).
	cpOwner string
	cpGroup string
	// waitHeld reports whether a parked track's wait has an engine-level holder
	// that can wake a released instance (ADR-007, §2.4). nil (the default, and
	// production without an injected WaitHolders) means "nothing held" — the
	// instance never dehydrates a wait it cannot wake. When WithWaitHolders is
	// set, New wires this to read each track's `held` flag (set at arm time when
	// a holder accepted the wait). Tests may inject their own predicate.
	waitHeld func(*track) bool
	// restoredGroups are the checkpoint-recorded parallel Multi-Instance open
	// sets the loop adopts at start (ADR-033, §2.10); nil for a fresh instance.
	restoredGroups []checkpoint.MIGroupRecord
	// restoredLeafOrdinals maps a Schema-5 MI group's host track to the ordinals
	// its LEAF instances were still running. Those instances were recorded as
	// tracks, which is where the ordinals come from; the group's Open list names
	// scopes, which a leaf has none of. nil for a fresh instance and for a
	// Schema-6+ document.
	restoredLeafOrdinals map[string][]int
	// restoredScopes are the checkpoint-recorded open scopes, carrying the track
	// that opened each and the ordinal it stands for (Schema 7); nil for a fresh
	// instance, and carrying no host for a Schema ≤ 6 document, which the
	// adoption derives instead.
	restoredScopes []checkpoint.ScopeRecord
	// graph is what the joins need of the graph of nodes (joinGraph).
	graph *joinGraph
	// restoredSweeps are the checkpoint-recorded resolving compensation sweeps
	// the loop resumes at start (ADR-033, §2.10); nil for a fresh instance.
	restoredSweeps []checkpoint.SweepRecord
	// restoredCalls are the checkpoint-recorded in-flight Call Activities the
	// loop re-links at start (ADR-033, §2.10); nil for a fresh instance.
	restoredCalls []checkpoint.CallRecord
	// restoredAdHoc are the checkpoint-recorded Ad-Hoc containers' routing
	// states the loop adopts at start (ADR-033, §2.10); nil for a fresh
	// instance.
	restoredAdHoc []checkpoint.AdHocRecord
	// callReattach re-finds a recorded child instance through the engine
	// (ADR-033, §2.10) — nil when no engine seam was wired, which makes a
	// restored in-flight call a loud failure.
	callReattach CallReattacher
	// childRelease gives a called instance back to the group.
	childRelease func(childID string, reason error)
	// restoredLedgers is the checkpoint-rebuilt compensation ledger the loop
	// adopts at start (ADR-033, §2.1, item 6); nil for a fresh instance.
	restoredLedgers map[scope.DataPath][]*ledgerEntry
	// boundaryPlans are the armed-boundary firing plans read back from the
	// checkpoint (ADR-033, §2.1, item 5), consumed as the loop re-arms each
	// boundary. Written once by restoreTracks before the loop starts and read
	// only on the loop goroutine, so it needs no lock. Empty for a fresh
	// instance and for one restored from a Schema-1 document.
	boundaryPlans map[boundaryKey]checkpoint.BoundaryRecord
	// handlerPlans are the recorded timers and conditions of the armed Event Sub-Processes
	// (ADR-033, §2.1, item 10), consumed as the loop arms them at its start. Nil for an
	// instance that wasn't restored.
	handlerPlans map[handlerKey]checkpoint.HandlerRecord
	// interrupted are the recorded scopes that an interrupting Event Sub-Process has taken.
	// The loop takes them over at its start.
	interrupted []string
	// firedArm is the boundary that the wake came for. The arm fires it at once.
	// Written by Restore, cleared by the loop when the initial arms are done.
	firedArm *heldArm
	foundation.BaseElement
	observers  []obsReg
	trackCount atomic.Int64
	obsMu      sync.RWMutex
	// cut keeps a step from beginning to write its data while the loop reads a record
	// (ADR-033, §2.2). The loop takes it for the reading and never waits for a track under
	// it; a track takes it only to set its mark (track.beginCommit).
	cut   sync.RWMutex
	obsID uint64
	// dehydrationPins suppresses release while a synchronous interaction is in
	// flight (ADR-020, §2.1). A human task is IDLE by definition, so an instance
	// hydrated to service a Take/Complete would release again before the action
	// could land — the action would never win. The engine pins it across the
	// call; the loop's detector honors the pin.
	dehydrationPins atomic.Int32
	state           atomic.Uint32
	// unsavedEnd says that the instance has finished and its record doesn't. It is
	// written before settled is closed, and read after.
	unsavedEnd atomic.Bool
	// The checkpoint cursors (ADR-033, §2.8): the lease TTL, the CAS record
	// version, the lease fencing incarnation (grows with every claim).
	// Non-pointer tail — see cpOwner above.
	cpTTL         time.Duration
	cpRecVersion  int64
	cpIncarnation int64
}

// validatedTemplate checks New's required collaborators and returns the
// instance's PRIVATE clone of the node graph: concurrent instances of one
// process never share a node (ADR-009), the passed snapshot staying the shared
// immutable template.
func validatedTemplate(
	s *snapshot.Snapshot,
	er engrenv.EngineRuntime,
	ep eventproc.EventProducer,
) (*snapshot.Snapshot, error) {
	if s == nil {
		return nil, errs.New(
			errs.M("no snapshot is given"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if er == nil {
		return nil, errs.New(
			errs.M("empty engine runtime"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if ep == nil {
		return nil, errs.New(
			errs.M("empty parent event producer"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	clone, err := s.Clone()
	if err != nil {
		return nil, errs.New(
			errs.M("snapshot clone for instance failed"),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	return clone, nil
}

// seedBoundaryPlans loads the recorded armed-boundary plans so the loop's
// re-arm can pin each deadline instead of recomputing it (ADR-033, §2.1, item
// 5). Called by restoreTracks before the loop starts.
func (inst *Instance) seedBoundaryPlans(rr []checkpoint.BoundaryRecord) {
	if len(rr) == 0 {
		return
	}

	inst.boundaryPlans = make(map[boundaryKey]checkpoint.BoundaryRecord, len(rr))

	for _, r := range rr {
		// A boundary with neither restores nothing — it re-arms from the model
		// like any fresh arm. Only a resolved deadline and a condition that has
		// been true are state the model cannot reproduce.
		if r.Timer == nil && !r.Met {
			continue
		}

		inst.boundaryPlans[boundaryKey{
			trackID:    r.HostTrack,
			boundaryID: r.BoundaryID,
			defIndex:   r.DefIndex,
		}] = r
	}
}

// handlerKey names an armed Event Sub-Process across a checkpoint.
type handlerKey struct {
	path   scope.DataPath
	nodeID string
}

// seedHandlerPlans loads the recorded timers and conditions of the armed Event
// Sub-Processes. Called by restoreTracks before the loop starts.
func (inst *Instance) seedHandlerPlans(rr []checkpoint.HandlerRecord) {
	inst.handlerPlans = make(map[handlerKey]checkpoint.HandlerRecord, len(rr))

	for _, r := range rr {
		inst.handlerPlans[handlerKey{scope.DataPath(r.ScopePath), r.NodeID}] = r
	}
}

// takeBoundaryPlan returns the recorded plan for one boundary arm and removes
// it: the plan describes the ONE window the checkpoint captured, so re-entering
// the same activity later is a new window that resolves its own deadline.
// Loop goroutine only.
func (inst *Instance) takeBoundaryPlan(
	k boundaryKey,
) (checkpoint.BoundaryRecord, bool) {
	rec, ok := inst.boundaryPlans[k]
	if ok {
		delete(inst.boundaryPlans, k)
	}

	return rec, ok
}

// PinResident suppresses dehydration until the matching UnpinResident, so a
// synchronous interaction (a human-task Take/Complete, ADR-020, §2.1) is
// guaranteed a live loop to run against. Pins nest.
func (inst *Instance) PinResident() {
	inst.dehydrationPins.Add(1)
}

// UnpinResident releases one PinResident. After the last one the instance releases
// its goroutines if it is idle.
func (inst *Instance) UnpinResident() {
	if inst.dehydrationPins.Add(-1) == 0 {
		inst.recheckIdle()
	}
}

// recheckIdle makes the loop look whether the instance is idle. One request that
// waits is enough, and an instance whose loop has ended needs none.
func (inst *Instance) recheckIdle() {
	select {
	case inst.idle <- struct{}{}:
	default:
	}
}

// ResidentPins reports how many interactions are currently holding the instance
// in memory. It exists so the engine's own tests can assert the pin BALANCE:
// every caller that takes a pin must hand back exactly one, and a path that
// returns without pinning while its caller unpins unconditionally underflows
// this counter.
func (inst *Instance) ResidentPins() int32 {
	return inst.dehydrationPins.Load()
}

// pinnedResident reports whether an interaction is holding the instance in
// memory.
func (inst *Instance) pinnedResident() bool {
	return inst.dehydrationPins.Load() > 0
}

// WithPendingIncidentOp hands a rebuild the operator's incident operation that
// caused it: a parked instance has no loop to deliver to, so the op rides the
// rebuild — the PendingTrigger shape — and the fresh loop applies it BEFORE
// deciding whether to park again. The verdict lands on resp.
func WithPendingIncidentOp(
	op IncidentOp, incidentID string, resp chan error,
) Option {
	return func(cfg *newConfig) {
		cfg.pendingIncidentOp = &incidentRequest{
			op: op, id: incidentID, resp: resp,
		}
	}
}

// WithPendingCancel hands a rebuild an operator's CANCEL, the same shape
// WithPendingIncidentOp uses: a parked instance has no loop to cancel, so the
// request rides the rebuild and the fresh loop tears the instance down BEFORE
// deciding whether to park again. Without it, canceling a dehydrated instance
// canceled a context whose loop had already exited — the request was lost and
// the next wake resumed the instance as if nothing had happened.
func WithPendingCancel(resp chan error) Option {
	return func(cfg *newConfig) {
		cfg.pendingCancel = &cancelRequest{resp: resp}
	}
}

// cancelRequest is an operator cancel riding a rebuild; resp carries the
// verdict back to the caller that asked for it.
type cancelRequest struct {
	resp chan error
}

// WithSettledSignal gives the instance the channel to close when it reaches a
// TERMINAL state. The engine owns it per instance ID and passes the same
// channel to every rebuild, so a host waiting for completion is not woken by a
// mere dehydration — which releases the loop without finishing anything.
func WithSettledSignal(ch chan struct{}) Option {
	return func(cfg *newConfig) {
		cfg.settled = ch
	}
}

// markSettled closes the terminal signal exactly once. Called only from the
// loop's TERMINAL exit — never from the dehydration exit.
func (inst *Instance) markSettled() {
	if inst.settled == nil {
		return
	}

	select {
	case <-inst.settled:
		// already closed by an earlier incarnation — nothing to do.
	default:
		close(inst.settled)
	}
}

// WithResidentPin builds the instance already pinned (ADR-020, §2.1): the
// engine rebuilds an instance to service a task action, and the rebuild must
// not release again before the action arrives. The engine unpins when it is
// done.
func WithResidentPin() Option {
	return func(cfg *newConfig) {
		cfg.residentPin = true
	}
}

// wireWaitHeld points the idle detector's "is this wait wakeable?" gate at each
// track's arm-time `held` flag (ADR-007, §2.4): with a durable holder registry
// a wait releases only if its holder accepted it. Without holders the predicate
// stays nil and no wait ever releases.
func (inst *Instance) wireWaitHeld() {
	if inst.waitHolders == nil {
		return
	}

	inst.waitHeld = func(t *track) bool { return t.held.Load() }
}

// newInstanceIdentity mints the instance's BaseElement — a restored instance
// keeps its recorded identity (ADR-033, §2.1, item 1).
func newInstanceIdentity(restoredID string) (*foundation.BaseElement, error) {
	if restoredID == "" {
		return foundation.NewBaseElement()
	}

	return foundation.NewBaseElement(foundation.WithID(restoredID))
}

// newConfig holds the optional parameters of New. Its zero value builds a
// normal instance (entry-node seeding); withBornEvent switches it to a
// born-from-event instance (ADR-015, §2.2).
type newConfig struct {
	// cpExpiry is when the lease of the claim runs out; zero for a new instance.
	cpExpiry     time.Time
	bornEvent    flow.EventDefinition
	bornStartID  string
	convKeyName  string
	convKeyValue string
	// parentInstanceID/callNodeID are the call linkage stamped on every fact a
	// child instance emits (ADR-023, §2.7); empty for a top-level instance.
	parentInstanceID string
	callNodeID       string
	// cpOwner arms consistent-cut checkpointing: the lease owner (engine id);
	// cpGroup the engine's group stamped on every record (ADR-033, §2.8). Empty
	// owner = volatile instance (the default); restoredID keeps a restored
	// instance's identity. The int-sized checkpoint cursors sit at the tail.
	cpOwner    string
	cpGroup    string
	restoredID string
	// pendingIncidentOp is an operator incident operation riding a rebuild —
	// applied by the loop before its park decision.
	pendingIncidentOp *incidentRequest
	// pendingCancel is an operator cancel riding a rebuild.
	pendingCancel *cancelRequest
	// invoker launches child instances for the Call Activities this instance
	// runs; nil for a library embedder without a thresher — a call then fails
	// fast with a classified no-invoker error.
	invoker exec.ProcessInvoker
	// waitHolders is the engine's durable wait-holder registry: a dehydratable
	// wait — a timer's deadline, a message or signal subscription, a human task —
	// is registered with it when it is armed. nil for a library embedder or a
	// volatile instance — every wait then stays resident.
	waitHolders exec.WaitHolders
	// callReattach re-finds a recorded child instance through the engine at
	// restore (ADR-033, §2.10); nil without an engine seam.
	callReattach CallReattacher
	// childRelease gives a called instance back to the group; nil without an engine.
	childRelease func(childID string, reason error)
	// settled is the engine's per-instance-ID terminal signal.
	settled chan struct{}
	// engineStop is the engine's stop signal; nil without an engine.
	engineStop <-chan struct{}
	// rootData is committed into the root scope at construction — the Call
	// Activity's inputs (ADR-023, §2.7), the same injection point as an event
	// payload (bindEventPayload). Its len/cap and the checkpoint cursors below
	// fall outside the GC pointer scan (fieldalignment): cpTTL is the lease's
	// validity window, cpRecVersion/cpIncarnation seed the restored fencing
	// chain (ADR-033, §2.8).
	rootData      []data.Data
	cpTTL         time.Duration
	cpRecVersion  int64
	cpIncarnation int64
	// residentPin starts the instance pinned against dehydration.
	residentPin bool
}

// newOption tunes New. The born-event / conversation-key options are exposed
// publicly via NewFromEvent rather than the bare option; the options that the
// engine passes directly have the exported Option type below.
type newOption func(*newConfig)

// Option is the exported handle for a New option the engine passes across the
// package boundary. It aliases the internal option type so the public
// constructors keep a single option shape.
type Option = newOption

// withBornEvent makes New build a born-from-event instance: the instantiating
// start node (startNodeID) is treated as already fired (its payload is bound,
// its outgoing flows seeded) instead of parked.
func withBornEvent(startNodeID string, eDef flow.EventDefinition) newOption {
	return func(c *newConfig) {
		c.bornStartID = startNodeID
		c.bornEvent = eDef
	}
}

// withRootData seeds data into the new instance's root scope at construction —
// the Call Activity's inputs (ADR-023, §2.7), committed at the same point as
// an event payload (bindEventPayload). Exposed publicly via NewChild. An empty
// slice is a no-op.
func withRootData(dd []data.Data) newOption {
	return func(c *newConfig) {
		c.rootData = dd
	}
}

// WithRootData is the exported twin of withRootData for the host's start
// request (ADR-040, §2.2): the values the engine binds through the process's
// declared inputs at launch — or, for a contract-less process, commits into
// the root scope as they are.
func WithRootData(dd []data.Data) Option {
	return withRootData(dd)
}

// withCallLinkage stamps the call linkage (ADR-023, §2.7) onto every fact the
// instance emits, stitching a child's trace back to its caller. Exposed via
// NewChild. Empty ids leave the instance top-level (unstamped).
func withCallLinkage(parentInstanceID, callNodeID string) newOption {
	return func(c *newConfig) {
		c.parentInstanceID = parentInstanceID
		c.callNodeID = callNodeID
	}
}

// WithInvoker sets the ProcessInvoker the instance uses to launch child
// instances for its Call Activities. The engine (thresher) passes itself; left
// unset (nil), a Call Activity fails fast with a classified no-invoker error (a
// library embedder without a thresher).
func WithInvoker(inv exec.ProcessInvoker) Option {
	return func(c *newConfig) {
		c.invoker = inv
	}
}

// CallReattacher re-finds a recorded child instance through the engine
// (ADR-033, §2.10): the returned handle behaves like the one InvokeProcess
// returned before the restart — Done from the engine's settled registry,
// outcome and outputs resolved when the child settles.
type CallReattacher func(childID string) (exec.ChildProcess, error)

// WithCallReattacher wires the engine seam a RESTORED instance re-links its
// in-flight Call Activities through (ADR-033, §2.10). The engine (thresher)
// passes its own re-attach; left unset, a restored call is a loud failure —
// never a silent drop.
func WithCallReattacher(f CallReattacher) Option {
	return func(c *newConfig) {
		c.callReattach = f
	}
}

// WithChildRelease sets what gives a called instance back to the group when its caller
// can't be rebuilt (ADR-033, §2.8).
func WithChildRelease(f func(childID string, reason error)) Option {
	return func(c *newConfig) {
		c.childRelease = f
	}
}

// WithWaitHolders sets the engine's durable wait-holder registry (ADR-007,
// §2.4): a dehydratable wait — a timer's deadline, a message or signal
// subscription, a human task — is registered with it when it is armed, so the
// engine can wake the instance after it releases its goroutines. The engine
// (thresher) passes itself; left unset (nil), every wait stays resident and no
// instance ever dehydrates (a library embedder without a thresher, or
// checkpointing off).
func WithWaitHolders(wh exec.WaitHolders) Option {
	return func(c *newConfig) {
		c.waitHolders = wh
	}
}

// withConversationKey seeds the new instance's conversation key (ADR-016, §2.4)
// before createTracks runs, so an in-instance receiver reached directly off the
// born start subscribes keyed to it (createTracks parks receivers during
// construction — the seed must precede it). An empty name/value is ignored.
func withConversationKey(name, value string) newOption {
	return func(c *newConfig) {
		c.convKeyName = name
		c.convKeyValue = value
	}
}

// loadScope opens the root scope of the instance with the data of its process.
func (inst *Instance) loadScope(parentRoot scope.DataPath) error {
	if err := inst.sc.load(
		parentRoot, inst.s.ProcessName, inst.s.Properties,
		inst.s.DataObjects, inst.DataStores(), inst.ExpressionEngine(),
		inst); err != nil {
		return errs.New(
			errs.M("couldn't load process'es properties into Instance scope"),
			errs.E(err),
			errs.C(errorClass, errs.BulidingFailed),
			errs.D(observability.AttrProcessName, inst.s.ProcessName),
			errs.D(observability.AttrProcessID, inst.s.ProcessID))
	}

	return nil
}

// New creates a new Instance from the Snapshot s and sets state to Created.
// parentRoot is the container-scope path the instance's root scope attaches
// under (sub-process / call-activity nesting, future); scope.EmptyDataPath
// roots the instance at the top. Initial tracks are seeded from the process's
// entry nodes (no-incoming, non-gateway, non-boundary); withBornEvent
// (NewFromEvent) seeds from a fired start node instead.
func New(
	s *snapshot.Snapshot,
	parentRoot scope.DataPath,
	er engrenv.EngineRuntime,
	ep eventproc.EventProducer,
	td interactor.TaskDistributor,
	opts ...newOption,
) (*Instance, error) {
	var cfg newConfig
	for _, o := range opts {
		o(&cfg)
	}

	s, err := validatedTemplate(s, er, ep)
	if err != nil {
		return nil, err
	}

	be, err := newInstanceIdentity(cfg.restoredID)
	if err != nil {
		return nil, fmt.Errorf("failed to create base element: %w", err)
	}

	if err := s.PinDefinitions(be.ID()); err != nil {
		return nil, err
	}

	inst := Instance{
		BaseElement:         *be,
		EngineRuntime:       er,
		s:                   s,
		now:                 er.Clock().Now,
		tracks:              map[string]*track{},
		incidents:           map[string]*incident{},
		pendingIncidentOp:   cfg.pendingIncidentOp,
		pendingCancel:       cfg.pendingCancel,
		events:              make(chan trackEvent),
		triggers:            make(chan trackEvent),
		idle:                make(chan struct{}, 1),
		taskReq:             make(chan taskRequest),
		jobReq:              make(chan jobRequest),
		callReq:             make(chan callRequest),
		scopeReq:            make(chan scopeRequest),
		incidentReq:         make(chan incidentRequest),
		invoker:             cfg.invoker,
		callReattach:        cfg.callReattach,
		childRelease:        cfg.childRelease,
		waitHolders:         cfg.waitHolders,
		settled:             cfg.settled,
		engineStop:          cfg.engineStop,
		loopDone:            make(chan struct{}),
		lost:                make(chan struct{}),
		parentEventProducer: ep,
		td:                  td,
		parentInstanceID:    cfg.parentInstanceID,
		callNodeID:          cfg.callNodeID,
		cpOwner:             cfg.cpOwner,
		cpGroup:             cfg.cpGroup,
		cpTTL:               cfg.cpTTL,
		cpRecVersion:        cfg.cpRecVersion,
		cpExpiry:            cfg.cpExpiry,
		cpIncarnation:       cfg.cpIncarnation,
	}
	inst.state.Store(uint32(Created))
	if cfg.residentPin {
		inst.PinResident()
	}

	inst.wireWaitHeld()
	// The correlator back-pointer refers to the same heap object New returns —
	// inst escapes via &inst below (the instanceScope loader takes it the same way).
	inst.corr = correlator{inst: &inst, keys: map[string]string{}}
	inst.performers, inst.iterations = newPerformers(), newIterations()
	inst.iterationOwners = newIterationOwners()

	if err := inst.loadScope(parentRoot); err != nil {
		return nil, err
	}

	// Restore gives a rebuilt instance its data, keys and tracks from the record.
	if cfg.restoredID == "" {
		if err := inst.launch(&cfg); err != nil {
			return nil, err
		}
	}

	// TracksCount reflects all tracks created (initial + forks); seed it with
	// the initial tracks. The loop adds forks; ended tracks are retained.
	inst.trackCount.Store(int64(len(inst.tracks)))

	return &inst, nil
}

// launch does what happens once in the life of an instance, before any token exists: it
// takes the delivered data in and binds them through the contract, announces the
// instance and creates its first tracks. A restored instance doesn't come through here:
// its inputs are in the record as data of the root scope and are never bound again
// (ADR-040, §2.9, item 3), it is not created a second time (ADR-013, §2.6), and its
// entry nodes would run twice.
func (inst *Instance) launch(cfg *newConfig) error {
	// The born-from-event payload (resolving the fired start node) and/or the
	// Call Activity inputs.
	bornStart, err := inst.seedInitialData(cfg)
	if err != nil {
		return err
	}

	// Announced only now: a launch the I/O contract refuses (ADR-040, §2.2) never
	// existed, so it must not leave a Created fact with no transition after it.
	inst.announceCreated()

	// Seed the conversation key BEFORE createTracks: createTracks parks an
	// in-instance receiver reached directly off the born start, and the receiver
	// must subscribe keyed to this conversation, so the key has to be present
	// first.
	inst.corr.associate(cfg.convKeyName, cfg.convKeyValue)

	return inst.createTracks(bornStart, cfg.bornEvent)
}

// seedInitialData commits the instance's construction-time root data and returns
// the resolved born-from-event start node (nil for a normally-seeded instance).
// Two sources, both at the root scope: a born-from-event payload (ADR-015, §2.2
// — its start node resolved so createTracks seeds from its outgoing flows
// instead of parking it) and the Call Activity inputs (bindRootData no-ops when
// empty). A child is never also born-from-event, so the two never overlap.
func (inst *Instance) seedInitialData(cfg *newConfig) (flow.Node, error) {
	var bornStart flow.Node

	if cfg.bornStartID != "" {
		bs, ok := inst.s.Nodes[cfg.bornStartID]
		if !ok {
			return nil, errs.New(
				errs.M("born-from-event start node %q not found in snapshot",
					cfg.bornStartID),
				errs.C(errorClass, errs.ObjectNotFound),
				errs.D(observability.AttrProcessID, inst.s.ProcessID))
		}

		bornStart = bs

		if err := inst.sc.bindEventPayload(cfg.bornEvent); err != nil {
			return nil, err
		}
	}

	if err := inst.sc.bindRootData(cfg.rootData); err != nil {
		return nil, err
	}

	// A born start never runs as a node, so its output associations — the
	// standard's route from a message payload into the process inputs or a data
	// object (the Start/End case) — run here, before the contract is checked
	// (ADR-040, §2.7).
	flush := noFlush

	if bornStart != nil {
		var err error

		if flush, err = inst.runBornStartAssociations(bornStart, cfg); err != nil {
			return nil, err
		}
	}

	// The declared contract, if any, binds the delivered data through its
	// input parameters — the one moment before any token exists (ADR-040,
	// §2.9); a contract-less process is untouched.
	if err := inst.bindContract(cfg); err != nil {
		return nil, err
	}

	// the launch is accepted: what the born start wrote outside the
	// instance — the engine-global Data Stores — is written now
	if err := flush(); err != nil {
		return nil, inst.seedErr(bornStart, "couldn't write the Data Stores", err)
	}

	return bornStart, nil
}

// NewFromEvent creates an Instance born from an event-triggered start (ADR-015,
// §2.2): the instantiating start node (startNodeID) is treated as already fired.
// The message payload carried by eDef is bound into the instance root scope and
// the initial track(s) start on the start node's outgoing flow target(s), rather
// than the start node being parked as a waiter. The auto-instantiation path
// (Thresher.launchInstanceFromEvent) uses this; StartProcess keeps using New.
// keyName/keyValue seed the conversation key the start trigger correlated on
// (ADR-016, §2.4); both empty for an uncorrelated start.
func NewFromEvent(
	s *snapshot.Snapshot,
	parentRoot scope.DataPath,
	er engrenv.EngineRuntime,
	ep eventproc.EventProducer,
	td interactor.TaskDistributor,
	startNodeID string,
	eDef flow.EventDefinition,
	keyName, keyValue string,
	opts ...newOption,
) (*Instance, error) {
	startNodeID = strings.TrimSpace(startNodeID)
	if startNodeID == "" {
		return nil, errs.New(
			errs.M("NewFromEvent: empty start node id isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if eDef == nil {
		return nil, errs.New(
			errs.M("NewFromEvent: a nil event definition isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// The born-event and conversation-key options are fixed for this path; any
	// extra options (WithInvoker) are appended, so a call-bearing auto-started
	// process can itself launch child instances.
	return New(s, parentRoot, er, ep, td,
		append([]newOption{
			withBornEvent(startNodeID, eDef),
			withConversationKey(keyName, keyValue),
		}, opts...)...)
}

// NewChild creates an instance launched by a Call Activity (ADR-023, §2.7): a
// CHILD instance rooted at the top (scope.EmptyDataPath — the isolation contract,
// no scope walk-up to the caller), seeded with the caller-resolved inputs
// (already cloned across the boundary) and stamped with the call linkage so its
// facts stitch back to the caller. It mirrors NewFromEvent's role as the public
// wrapper over the private options; the thresher's InvokeProcess uses it. A nil
// snapshot, an empty parent instance id, or an empty call node id is rejected —
// the linkage is the contract that makes a child's trace attributable.
func NewChild(
	s *snapshot.Snapshot,
	er engrenv.EngineRuntime,
	ep eventproc.EventProducer,
	td interactor.TaskDistributor,
	inv exec.ProcessInvoker,
	rootData []data.Data,
	parentInstanceID, callNodeID string,
	opts ...Option,
) (*Instance, error) {
	parentInstanceID = strings.TrimSpace(parentInstanceID)
	if parentInstanceID == "" {
		return nil, errs.New(
			errs.M("NewChild: empty parent instance id isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	callNodeID = strings.TrimSpace(callNodeID)
	if callNodeID == "" {
		return nil, errs.New(
			errs.M("NewChild: empty call activity node id isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	return New(s, scope.EmptyDataPath, er, ep, td,
		append([]Option{
			withRootData(rootData),
			withCallLinkage(parentInstanceID, callNodeID),
			WithInvoker(inv),
		}, opts...)...)
}

// emit delivers a track event to the loop. It never blocks forever: once the
// loop has exited (loopDone closed) it drops the event. It must NOT drop on
// ctx cancellation — the loop keeps draining events until every track has
// ended, so a canceled instance still accounts each track's terminal event and
// reaches Terminated instead of hanging.
func (inst *Instance) emit(ev trackEvent) {
	select {
	case inst.events <- ev:
	case <-inst.loopDone:
	}
}

// seedableEntry reports whether n should seed an initial track: a no-incoming,
// non-gateway, non-boundary node that is not the already-fired born start
// (ADR-015, §2.2), not a scope-armed Event Sub-Process handler (ADR-023,
// §2.10), not a Link event node — a Link catch (target) has no incoming by
// design but is reached only via the redirect, and a Link throw (source) is
// reached through its own incoming flow (ADR-006, §2.8) — and not a
// compensation handler, which is flow-less by design and runs only when
// compensation is thrown (ADR-026, §2.3).
func seedableEntry(n, bornStart flow.Node) bool {
	if bornStart != nil && n.ID() == bornStart.ID() {
		return false
	}

	if isEventSubHandler(n) {
		return false
	}

	if ln, ok := n.(flow.LinkEventNode); ok && ln.LinkName() != "" {
		return false
	}

	if _, boundary := n.(flow.BoundaryEvent); boundary {
		return false
	}

	if c, ok := n.(interface{ ForCompensation() bool }); ok &&
		c.ForCompensation() {
		return false
	}

	return len(n.Incoming()) == 0 && n.NodeType() != flow.GatewayNodeType
}

// createTracks builds the initial tracks of the instance: one for each seedable
// entry of the process graph and, for an instance born from an event, those that
// follow the fired start.
func (inst *Instance) createTracks(
	bornStart flow.Node, bornEvent flow.EventDefinition,
) error {
	for _, n := range inst.s.Nodes {
		if !seedableEntry(n, bornStart) {
			continue
		}

		t, err := newTrack(n, inst, nil)
		if err != nil {
			return err
		}

		inst.tracks[t.ID()] = t
	}

	if bornStart == nil {
		return nil
	}

	// A Parallel-start Event-Based gateway seeds differently: the arm whose event
	// instantiated the process runs its continuation while the OTHER arms re-arm as
	// in-instance waiters keyed to the seeded conversation (ADR-005, §2.12.4).
	// Completion stays automatic — a waiting arm track keeps the instance active
	// until it fires.
	if ps, ok := bornStart.(interface{ ParallelStart() bool }); ok &&
		ps.ParallelStart() {
		return inst.seedParallelStart(bornStart, bornEvent)
	}

	// Single born start (message StartEvent, instantiate ReceiveTask, or an
	// Exclusive-start gate arm): seed the initial track(s) on the already-fired
	// start node's outgoing flow target(s) — the spawnForks pattern: the track's
	// first step is the target node, recording the flow it arrived on.
	for _, f := range bornStart.Outgoing() {
		t, err := newTrack(f.Target().Node(), inst, nil)
		if err != nil {
			return err
		}

		t.steps[0].inFlow = f
		inst.tracks[t.ID()] = t
	}

	return nil
}

// seedParallelStart seeds a Parallel-start Event-Based gateway instance (ADR-005,
// §2.12.4): the arm whose event instantiated the process (resolved via the gate's ArmFor
// over the born event) is pre-fired — tracks on its outgoing target(s), its payload
// already bound at root — while every OTHER arm is seeded as a track AT the arm node,
// which newTrack->checkNodeType arms at construction as a waiter keyed to the seeded
// conversation key. The waiting arms keep the instance active until they fire, so
// BPMN's "completes only once all events have occurred" (ADR-005, §2.12.3) is
// automatic — no explicit completion counter.
func (inst *Instance) seedParallelStart(
	gate flow.Node, bornEvent flow.EventDefinition,
) error {
	router, ok := gate.(interface {
		ArmFor(flow.EventDefinition) (flow.Node, bool)
	})
	if !ok {
		return errs.New(
			errs.M("parallel-start gate %q does not resolve arms", gate.ID()),
			errs.C(errorClass, errs.InvalidState))
	}

	firing, ok := router.ArmFor(bornEvent)
	if !ok {
		return errs.New(
			errs.M("parallel-start gate %q has no arm for the instantiating event",
				gate.ID()),
			errs.C(errorClass, errs.InvalidState))
	}

	for _, of := range gate.Outgoing() {
		arm := of.Target().Node()

		if arm.ID() == firing.ID() {
			// pre-fire: run the firing arm's continuation (its payload is bound at root).
			for _, af := range arm.Outgoing() {
				t, err := newTrack(af.Target().Node(), inst, nil)
				if err != nil {
					return err
				}

				t.steps[0].inFlow = af
				inst.tracks[t.ID()] = t
			}

			continue
		}

		// re-arm: a waiting track at the other arm node (keyed to the conversation key).
		t, err := newTrack(arm, inst, nil)
		if err != nil {
			return err
		}

		inst.tracks[t.ID()] = t
	}

	return nil
}

// ParentID returns the caller instance's id for a Call Activity child, "" for
// a root instance (instance discovery tells a child from a root by it).
func (inst *Instance) ParentID() string { return inst.parentInstanceID }

// CallNodeID returns the caller's Call Activity node id for a child,
// "" for a root instance.
func (inst *Instance) CallNodeID() string { return inst.callNodeID }

// ProcessID returns the key of the process this instance runs (the key that
// instance discovery filters by).
func (inst *Instance) ProcessID() string { return inst.s.ProcessID }

// Version returns the pinned process version this instance runs.
func (inst *Instance) Version() int { return inst.s.Version }
