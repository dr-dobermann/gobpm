// Process Initiator is built from Process object. If there are any building errors
// then no Initiator is created.
// While creation a list of process initiation events is built. After creation
// Process Initiator takes Ready state and awaits for initial events to run an
// Process Instance.
//
// After receiving initial event, Process Initiator creates a new Process
// Instance with data from initial event.
//
// Instance consists of nodes and flows and runtime environment.

// For every entry node creates a separate token track which is runs in single
// go-routine.
// Entry node is the node which has no incoming sequence flow.
// Every node has an Executor which configures by node model data.
// Node execution is a single Execute step (the track loads incoming data, runs
// the node's Exec, and uploads outgoing data).
//
// Every node execution parameters and results are stored to Instance History.
// Saved History could be used as an Input for new Instance run.
//
// Instance runtime environment (IRE) holds Data Scope objects which holds actual
// accessible data objects: Properties, DataObjects, ...
// Scope could dynamically expand and sharing according to executing nodes.
// Scope tracks data objects updates and generates appropriate notification events.
//
// IRE also have instance's Event Processor.
// Event Processor accept all external and internal events and process them
// according to their types.
// Event Processor supports Message Correlation for incoming and outgoing
// instance Messages.

// Package thresher provides the main BPMN process execution engine.
package thresher

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub"
	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/expression"
	"github.com/dr-dobermann/gobpm/pkg/model/expression/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/expression/lite"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/dr-dobermann/gobpm/pkg/script"
)

const (
	errorClass = "THRESHER_ERRORS"

	defaultThresherID = "MegaThresher"
)

// State of the Thresher.
type State uint8

const (
	// Invalid represents an invalid thresher state.
	Invalid State = iota
	// NotStarted represents a thresher that has not been started.
	NotStarted
	// Starting represents a thresher whose Run has claimed the start transition
	// but whose EventHub is not yet accepting: a transient state between
	// NotStarted and Started. Run publishes Started only after the hub is up.
	Starting
	// Started represents a thresher that has been started and is accepting
	// launches.
	Started
	// Paused represents a thresher that has been paused.
	Paused
	// Stopping represents a thresher whose Shutdown has claimed the stop
	// transition while teardown is in progress: a transient state between Started
	// and Stopped. Stopped is published only once teardown completes.
	Stopping
	// Stopped represents a thresher that has been gracefully shut down. It is
	// terminal: a Stopped thresher rejects RegisterProcess/StartProcess/Run.
	Stopped
)

// Validate checks State to be valid.
func (s State) Validate() error {
	if s > Stopped {
		return errs.New(
			errs.M("invalid thresher state %d", uint8(s)))
	}

	return nil
}

// String implement Stringer interface for the State. If s is invalid, then
// error message returned as State name.
func (s State) String() string {
	if err := s.Validate(); err != nil {
		return err.Error()
	}

	return []string{
		"Invalid",
		"NotStarted",
		"Starting",
		"Started",
		"Paused",
		"Stopping",
		"Stopped",
	}[s]
}

// instanceReg holds single Instance registration.
type instanceReg struct {
	stop   context.CancelFunc
	inst   *instance.Instance
	handle *InstanceHandle
}

// Thresher represents the main BPMN process execution engine.
//
// Concurrency contract:
//   - m guards ONLY the four registry maps (registrations, nextVersion,
//     instances, seenKeys). Methods that mix registry access with EventHub or
//     launchInstance work confine the registry access to a "...Locked" helper
//     (locked.go) that returns plain data, so the lock is never held across an
//     engine-subsystem call (FIX-002 RC2). The simple lock-and-return discovery
//     accessors (Instance, Instances, Registrations) are themselves such
//     confined sections.
//   - state is atomic and lock-free — never read or written under m. This is
//     what makes State() safe to call while m is held and removes the FIX-002
//     RC2 self-deadlock vector by construction. Run/Shutdown drive it with
//     compare-and-swap through the transitional Starting/Stopping states.
//   - eventHub is an independent subsystem: it MUST NOT be touched while m is
//     held. cfg is immutable after New.
//   - keyLocks is a per-key serialization lock, DISTINCT from m, held across a
//     whole RegisterProcess / UnregisterVersion / UnregisterProcess method —
//     registry mutation plus the paired hub work — so register and unregister of
//     the same key cannot orphan a starter (FIX-013 §1.4). Lock order is per-key
//     (outer) -> m (inner, inside the "...Locked" helpers) -> hub work (under the
//     per-key lock, never under m). State() never takes a per-key lock, so it
//     adds no RC2 vector.
type Thresher struct {
	// engine holds the engine's own context and its cancel as ONE immutable
	// pair, published atomically by Run and loaded by every user (FIX-036
	// §1.1). It is deliberately NOT guarded by m — like state, and for the
	// same reason: the launch paths read it while m may be held elsewhere,
	// and a mutex taken on only one side of a shared write is not
	// synchronization at all, which is what this replaces.
	engine   atomic.Pointer[engineCtx]
	eventHub eventproc.EventHub
	// cancelParkSeam runs inside Cancel between the lookup of the instance and the
	// cancel itself. Only tests set it, before anything can cancel.
	cancelParkSeam func()
	registrations  map[string][]*ProcessRegistration
	nextVersion    map[string]int
	instances      map[string]instanceReg
	// seenKeys maps a namespaced correlation key → the id of the instance that
	// owns that conversation (keyInFlight while its launch is still running).
	// Knowing the OWNER is what lets a repeat business key start a new
	// conversation once the old one finished, instead of joining a ghost
	// (FIX-036 §1.2). Guarded by m; reaped by Forget.
	seenKeys map[string]string
	// tasks maps a parked UserTask id → its engine-level record: where it lives,
	// who may act on it, and who currently holds it (SRD-034, SRD-073 FR-2).
	// Guarded by m. Populated/cleared by taskDist as tasks are announced and
	// withdrawn, and mutated in place by the ownership operations.
	//
	// It deliberately outlives its instance's residency (ADR-020, §2.1.1): a
	// claim, release or handover during a long human wait must not hydrate anything.
	tasks    map[string]*taskRecord
	taskDist interactor.TaskDistributor
	keyLocks *keyLockManager
	// producer is the engine's single observable-event sink (SRD-041): it backs
	// t.cfg.reporter (so every instance/hub/dispatcher emits through it) and the
	// engine-scope Observe registry.
	producer *producer
	id       string
	// group is the engine's resolved group (SRD-078 FR-2, ADR-033,
	// §2.8): the configured WithEngineGroup/WithExistingEngineGroup
	// name, or — the solo default — the engine id. Stamped on every
	// record; recovery and claims are scoped to it.
	group string
	// timerSvc is the engine-level durable timer holder (SRD-071 FR-6): a
	// dehydratable timer registers its deadline here at arm and the service
	// wakes the released instance on fire. nil until Run when a Repository is
	// configured (a volatile engine holds nothing). Implements exec.WaitHolders.
	timerSvc *timerService
	// waking latches per-instance wakes so concurrent triggers hydrate an
	// instance exactly once (single-flight, SRD-071 §4.6). Guarded by wakeMu,
	// distinct from m.
	// waking maps an instance whose wake is IN FLIGHT to a channel closed when
	// that wake finishes. A loser waits on it and then retries its own path:
	// the latch transfers responsibility for rebuilding the INSTANCE, never for
	// the caller's own payload — a trigger, a residency pin, an operator's
	// operation (FIX-037 §2). Guarded by wakeMu.
	waking map[string]chan struct{}
	// subs are the hub subscriptions the engine holds on released instances'
	// behalf (SRD-071 FR-7) — one per armed message/signal wait, so a track may
	// own several (the Event-Based Gateway set). Guarded by subMu, distinct
	// from m: the hub is touched on release, never under an engine lock.
	subs map[subKey]*subHolder
	// settled holds the per-instance-ID TERMINAL signal (SRD-071): closed only
	// when the instance genuinely finishes, and shared with every rebuild, so a
	// WaitCompletion survives dehydration cycles. Guarded by m.
	settled map[string]chan struct{}
	cfg     thresherConfig
	m       sync.Mutex
	wakeMu  sync.Mutex
	subMu   sync.Mutex
	state   atomic.Uint32 // a State; lock-free, NEVER accessed under m
}

// resolveIdentity settles the engine's id and group (SRD-078 FR-2): a
// blank id falls back to the default, an unset group forms the solo
// default — a single-engine group under the engine's own stable id
// (§4.7), so clustering is explicit opt-in, never accidental. Asserting
// membership in an existing group is a repository fact, so join-only
// mode demands an explicitly configured Repository.
func resolveIdentity(id string, cfg *thresherConfig) (string, string, error) {
	if cfg.groupJoinOnly && !cfg.repoSet {
		return "", "", errs.New(
			errs.M("WithExistingEngineGroup needs an explicitly configured"+
				" Repository (WithRepository)"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	id = strings.TrimSpace(id)
	if id == "" {
		id = defaultThresherID
	}

	group := cfg.engineGroup
	if group == "" {
		group = id
	}

	return id, group, nil
}

// New creates a new empty Thresher in NotStarted state. Engine-level extensions
// default to their bundled core implementations; each WithXxx option overrides
// one (a zero-option New produces a fully working engine — no NewDefault).
// Function only initializes inner structures. To run Thresher, Run method
// should be called.
func New(id string, opts ...Option) (*Thresher, error) {
	cfg := defaultConfig()
	for i, o := range opts {
		if o == nil {
			return nil, errs.New(
				errs.M("New: option #%d is nil", i),
				errs.C(errorClass, errs.InvalidParameter))
		}

		if err := o(&cfg); err != nil {
			return nil,
				errs.New(
					errs.M("invalid thresher option"),
					errs.C(errorClass, errs.InvalidParameter),
					errs.E(err))
		}
	}

	id, group, err := resolveIdentity(id, &cfg)
	if err != nil {
		return nil, err
	}

	reg, err := script.NewRegistry(cfg.scriptEngines...)
	if err != nil {
		return nil,
			errs.New(
				errs.M("couldn't build the script-engine registry"),
				errs.C(errorClass, errs.InvalidParameter),
				errs.E(err))
	}

	cfg.scriptRegistry = reg

	// the expression registry (ADR-032, §2.1): the batteries prepend unless
	// suppressed, user engines append — a user engine claiming a battery
	// language conflicts loudly instead of silently shadowing it.
	exprEngines := cfg.exprEngines
	if !cfg.noDefaultExprEngines {
		exprEngines = append(
			[]expression.Engine{goexpr.New(), lite.New()}, exprEngines...)
	}

	exprReg, err := expression.NewRegistry(exprEngines...)
	if err != nil {
		return nil,
			errs.New(
				errs.M("couldn't build the expression-engine registry"),
				errs.C(errorClass, errs.InvalidParameter),
				errs.E(err))
	}

	cfg.exprRegistry = exprReg

	t := &Thresher{
		id:            id,
		group:         group,
		cfg:           cfg,
		registrations: map[string][]*ProcessRegistration{},
		nextVersion:   map[string]int{},
		instances:     map[string]instanceReg{},
		seenKeys:      map[string]string{},
		tasks:         map[string]*taskRecord{},
		keyLocks:      newKeyLockManager(),
		waking:        map[string]chan struct{}{},
		subs:          map[subKey]*subHolder{},
		settled:       map[string]chan struct{}{},
	}
	t.state.Store(uint32(NotStarted))

	// The routing distributor records taskID → instanceID on Distribute (so
	// Take/Complete find the owning instance) and forwards to the embedder's
	// TaskDistributor. Built after t so it can reference the registry (SRD-034).
	t.taskDist = &routingDistributor{thr: t, next: cfg.TaskDistributor()}

	// The single observable-event producer (SRD-041 FR-4): bound to the
	// configured logger, with the visibility capabilities asserted once against
	// the authorizer. Installed as the engine's Reporter so every
	// instance/hub/dispatcher emits through it and Thresher.Observe registers on
	// it. Replaces the echo-only default the config carries pre-assembly.
	t.producer = newProducer(cfg.Logger(), cfg.AuthorizationProvider())
	t.cfg.reporter = t.producer

	t.bindCapabilities()

	// The EventHub receives the engine's resolved runtime (&t.cfg implements
	// renv.EngineRuntime) so the waiters it builds reach Clock / ExpressionEngine
	// (ADR-002, §4.3, Solution B). Built after t so it shares t's cfg pointer.
	eh, err := eventhub.New(&t.cfg)
	if err != nil {
		return nil,
			errs.New(
				errs.M("eventHub building failed"),
				errs.C(errorClass, errs.BulidingFailed),
				errs.E(err))
	}

	t.eventHub = eh

	t.logStartupConfig()

	t.shareRuntime()

	return t, nil
}

// logStartupConfig prints the engine banner, build metadata and every resolved
// engine-level extension on its own INFO line, so the full wiring is readable at
// startup instead of crammed into one dense record (ADR-002, §4.4.1). The
// banner and the configuration dump are each suppressible (WithoutBanner /
// WithoutStartupConfig); the closing separator prints only when a block did.
func (t *Thresher) logStartupConfig() {
	log := t.cfg.logger
	printed := false

	if !t.cfg.suppressBanner {
		bi := readBuildInfo()

		for line := range strings.SplitSeq(banner, "\n") {
			log.Info(line)
		}

		log.Info("GoBPM — BPMN v2 process engine")
		log.Info(fmt.Sprintf("version:     %s", bi.version))
		log.Info(fmt.Sprintf("last commit: %s (%s)", bi.shortRevision(), bi.revTime))

		printed = true
	}

	if !t.cfg.suppressStartupConfig {
		log.Info(fmt.Sprintf("thresher id: %s", t.id))

		module := func(name string, impl any) {
			log.Info(fmt.Sprintf("  %-22s %T", name+":", impl))
		}

		log.Info("configuration:")
		module("repository", t.cfg.repository)
		module("logger", t.cfg.logger)
		module("tracer", t.cfg.tracer)
		module("metricsRecorder", t.cfg.metrics)
		module("clock", t.cfg.clock)
		module("messageBroker", t.cfg.msgBroker)
		module("expressionEngine", t.cfg.exprRegistry)
		log.Info(fmt.Sprintf("  %-22s %s", "expressionEngines:",
			t.cfg.exprRegistry.Type()))

		// the expression-language routing table (ADR-032, §2.1).
		for _, lang := range t.cfg.exprRegistry.Languages() {
			if e, ok := t.cfg.exprRegistry.EngineFor(lang); ok {
				log.Info(fmt.Sprintf("  exprLanguage %s: %s",
					lang, e.Type()))
			}
		}
		module("authorizationProvider", t.cfg.authz)
		module("workerDispatcher", t.cfg.dispatcher)
		module("ruleEngine", t.cfg.ruleEngine)
		module("scriptEngine", t.cfg.scriptRegistry)
		log.Info(fmt.Sprintf("  %-22s %s", "scriptEngines:",
			t.cfg.scriptRegistry.Type()))

		// the script-format routing table (ADR-031, §2.1): which engine
		// answers which scriptFormat.
		for _, f := range t.cfg.scriptRegistry.Formats() {
			if e, ok := t.cfg.scriptRegistry.EngineFor(f); ok {
				log.Info(fmt.Sprintf("  scriptFormat %s: %s", f, e.Type()))
			}
		}

		printed = true
	}

	// The separator closes the report only when a block printed; suppressing
	// both blocks yields a fully silent startup (ADR-002, §4.4.1).
	if printed {
		log.Info(separator)
	}
}

// engineCtx is the engine's derived context and the cancel that ends it — one
// immutable value so a reader can never see a context from one Run paired with
// the cancel of another (FIX-036 §1.1). Replaced wholesale on every Run.
type engineCtx struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// engineContext returns the context every instance is launched under. ok is
// false before the first Run — the engine has no lifetime to hang work on yet,
// and callers turn that into a classified error instead of dereferencing nil.
func (t *Thresher) engineContext() (context.Context, bool) {
	ec := t.engine.Load()
	if ec == nil {
		return nil, false
	}

	return ec.ctx, true
}

// instanceContext derives the context an instance owns for its lifetime, from
// the engine's own. Every launch path needs exactly this — the engine pair,
// checked, then a cancel the caller retains in instanceReg.stop — so it lives
// in one place rather than four copies of the same guard, three of which no
// caller can reach (InvokeProcess and launchInstanceFromEvent are both gated on
// a started engine long before they get here).
//
// The cancel MUST NOT be deferred by the caller: inst.Run is non-blocking, so a
// deferred cancel would terminate the instance the moment the launch returns.
func (t *Thresher) instanceContext(
	op string,
) (context.Context, context.CancelFunc, error) {
	engCtx, running := t.engineContext()
	if !running {
		return nil, nil, t.errEngineNotRunning(op)
	}

	ctx, cancel := context.WithCancel(engCtx)

	return ctx, cancel, nil
}

// errEngineNotRunning is the classified refusal for work that needs the engine
// context before Run established one.
func (t *Thresher) errEngineNotRunning(op string) error {
	return errs.New(
		errs.M("%s: the thresher isn't running (state %q)", op, t.State()),
		errs.C(errorClass, errs.InvalidState))
}

// State returns current state of the Threasher. It is lock-free (atomic load),
// so it is safe to call while t.m is held — the property that removes the
// FIX-002 RC2 re-entrant self-deadlock.
func (t *Thresher) State() State {
	//nolint:gosec // bounded State enum, no overflow
	return State(t.state.Load())
}

// UpdateState sets new State ns for the Threasher if there is no any error. It
// is lock-free (atomic store): state is never guarded by t.m.
func (t *Thresher) UpdateState(ns State) error {
	if err := ns.Validate(); err != nil {
		return errs.New(
			errs.M("couldn't set new state %q of the Thresher", ns.String()),
			errs.C(errorClass, errs.InvalidState),
			errs.E(err))
	}

	// Claim the transition with a CAS, for the same reason Run and Shutdown
	// claim theirs: between reading the current state and writing the new one, a
	// concurrent Shutdown may have moved the engine on, and a plain Store would
	// resurrect the state it left behind.
	//
	// A lost CAS re-reads and re-judges rather than failing. The question this
	// method answers is "may the engine go there from where it IS", so the
	// answer must be computed from where it is now — if a concurrent Shutdown
	// moved it to Stopping, the retry refuses with that state named, which is
	// the useful error; if another operator merely resumed it, pausing it again
	// is a legitimate request that has no reason to fail.
	for {
		cur := t.State()
		if !operatorTransitions[stateChange{from: cur, to: ns}] {
			return errs.New(
				errs.M("couldn't move the Thresher from %q to %q: UpdateState"+
					" admits only the operator transitions (Started↔Paused);"+
					" starting and stopping belong to Run and Shutdown",
					cur.String(), ns.String()),
				errs.C(errorClass, errs.InvalidState))
		}

		if t.state.CompareAndSwap(uint32(cur), uint32(ns)) {
			break
		}
	}

	t.reportEngineState(ns)

	return nil
}

// stateChange is one from→to pair of the engine lifecycle.
type stateChange struct {
	from State
	to   State
}

// operatorTransitions are the ONLY changes UpdateState admits: pausing a
// running engine and resuming a paused one (FIX-036 §1.6).
//
// Everything else belongs to the CAS ladder in Run and Shutdown. The method
// used to accept any legal enum MEMBER, which is a different question from
// whether the engine may go there from where it is: storing Started on an
// engine that never ran opened RegisterEvent's `State() != Started` guard onto
// a hub that was never started. Paused is a real operator state — Shutdown
// accepts it as a live one — so the defect was the absence of a transition
// rule, not the existence of the method.
var operatorTransitions = map[stateChange]bool{
	{from: Started, to: Paused}: true,
	{from: Paused, to: Started}: true,
}

// enginePhase maps a Thresher state to its observable phase (SRD-041 §3.4). A
// transient or absent state (Invalid, NotStarted — including the Run rollback)
// has no phase and does not report.
var enginePhase = map[State]observability.Phase{
	Starting: observability.PhaseStarting,
	Started:  observability.PhaseStarted,
	Paused:   observability.PhasePaused,
	Stopping: observability.PhaseStopping,
	Stopped:  observability.PhaseStopped,
}

// reportEngineState announces a Thresher lifecycle transition through the engine
// Reporter (SRD-041 §3.4): EngineState carries only the phase, no node/instance.
func (t *Thresher) reportEngineState(s State) {
	phase, ok := enginePhase[s]
	if !ok {
		return
	}

	t.producer.Report(observability.Fact{
		Kind:  observability.KindEngineState,
		Phase: phase,
	})
}

// reportProcessLifecycle announces a process-registration transition through the
// engine Reporter (SRD-041 §3.4): the process id and version travel in details.
func (t *Thresher) reportProcessLifecycle(
	phase observability.Phase,
	details map[string]string,
) {
	t.producer.Report(observability.Fact{
		Kind:    observability.KindProcessLifecycle,
		Phase:   phase,
		Details: details,
	})
}

// Run starts Thresher event queue processing.
func (t *Thresher) Run(ctx context.Context) error {
	if ctx == nil {
		return errs.New(
			errs.M("empty context"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// Claim the start transition atomically: NotStarted -> Starting. A concurrent
	// or repeat Run loses this CAS and is rejected. Starting is transient and not
	// yet accepting — Started is published only after the hub is up, so no
	// observer of Started ever sees a not-yet-ready hub.
	if !t.state.CompareAndSwap(uint32(NotStarted), uint32(Starting)) {
		return errs.New(
			errs.M("couldn't start thresher from state %q (should be in NotStarted)",
				t.State()),
			errs.C(errorClass, errs.InvalidState))
	}

	t.reportEngineState(Starting)

	// Derive the engine's own cancellable context: Shutdown cancels it to
	// cascade-terminate every instance (launched under t.ctx) and unblock the
	// hub Run, without touching the caller's ctx (SRD-019). The caller canceling
	// their ctx still propagates here.
	// engineCancel is stored on the Thresher and called by Shutdown (and both Run
	// rollbacks) — the engine context lives for the engine's lifetime (SRD-019).
	// Published as one immutable pair (FIX-036 §1.1); the rollbacks below use
	// the local `ec` rather than re-loading, so a retry that has already
	// replaced the pair can never cancel the newer engine.
	engCtx, engCancel := context.WithCancel(ctx)
	ec := &engineCtx{ctx: engCtx, cancel: engCancel}
	t.engine.Store(ec)

	runCtx := ec.ctx

	// Synchronously initialize the EventHub so that any subsequent
	// RegisterEvent / UnregisterEvent / PropagateEvent call sees a fully
	// constructed hub. The return of Start establishes a happens-before
	// edge for all writes the hub performs during initialization. See
	// FIX-001 for the race this replaces (previously the hub was spun up
	// in a goroutine guarded only by a 1ms sleep, which is not a memory
	// barrier under the Go memory model).
	if err := t.eventHub.Start(runCtx); err != nil {
		// The start failed: cancel the engine context we just derived (it is
		// otherwise abandoned — a retry Run reassigns t.ctx/engineCancel) and roll
		// the claim back to NotStarted so a retry stays possible.
		ec.cancel()
		t.state.Store(uint32(NotStarted))

		return errs.New(
			errs.M("couldn't start eventHub"),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	go func() {
		// Use the context captured at spawn (runCtx), not t.ctx: a rollback
		// (hub-start or starter-registration failure) followed by a retry Run
		// reassigns t.ctx, and this goroutine must keep running against the
		// context it was started with rather than racing that write.
		//
		// A context.Canceled return is the expected shutdown path (engineCancel
		// or the caller's ctx); any other error is a genuine hub-loop failure and
		// must not be swallowed (FIX-013 §1.5).
		if err := t.eventHub.Run(runCtx); err != nil &&
			!errors.Is(err, context.Canceled) {
			t.cfg.logger.Error("event hub run loop failed", observability.AttrError, err.Error())
		}
	}()

	// Publish readiness: the hub is up and accepting.
	t.state.Store(uint32(Started))
	t.reportEngineState(Started)

	// Register the persistent instance-starters for processes registered before
	// Run (the hub only accepts registrations once Started; SRD-015 FR-2).
	// Processes registered after Run wire their starters in RegisterProcess.
	if err := t.registerAllStarters(); err != nil {
		// Reached Started but cannot auto-start the registered processes — roll
		// the lifecycle back so a half-started engine is never observable and a
		// retry stays possible (the hub-Start path above does the same). The
		// engine context is canceled to stop the live hub goroutine and the
		// state returns to NotStarted. registerStarters is all-or-nothing
		// (FIX-013 §1.3), so no partial subscriptions linger to unwind here.
		ec.cancel()
		t.state.Store(uint32(NotStarted))

		return errs.New(
			errs.M("couldn't register instance-starters at startup"),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	// Extension startup (ADR-002, §8.3, SRD-088 FR-2): every wired seam
	// implementing renv.Starter is started before the engine accepts work, in
	// the order lifecycleSeams fixes. It precedes the migration hook below
	// because an adapter that cannot start must not then be asked to prepare
	// its storage.
	if err := t.startSeams(runCtx); err != nil {
		ec.cancel()
		t.state.Store(uint32(NotStarted))

		return errs.New(
			errs.M("an extension refused to start"),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	// The storage migration hook (SRD-078 FR-3, ADR-033, §2.7): a
	// Repository that implements renv.Migrator prepares its own objects
	// BEFORE the group registry is touched and recovery lists anything —
	// a half-created schema must never look like an empty store. Its
	// error aborts the start loud.
	if t.cfg.repoSet {
		if m, ok := t.cfg.Repository().(renv.Migrator); ok {
			if err := m.Migrate(runCtx); err != nil {
				ec.cancel()
				t.state.Store(uint32(NotStarted))

				return errs.New(
					errs.M("the repository migration failed"),
					errs.C(errorClass, errs.OperationFailed),
					errs.E(err))
			}
		}
	}

	// The engine group (SRD-078 FR-2, ADR-033, §2.8): establish it in
	// the repository's registry — or, under WithExistingEngineGroup,
	// assert it is already established, so a misspelled group refuses
	// here instead of silently minting a fresh partition. Only with a
	// Repository: a volatile engine writes no records.
	if t.cfg.repoSet {
		if err := t.ensureGroup(runCtx); err != nil {
			ec.cancel()
			t.state.Store(uint32(NotStarted))

			return err
		}
	}

	// The engine timer service (SRD-071 FR-6, closes #84): the durable holder
	// a dehydratable timer hands its deadline to, so a released instance still
	// fires. Started BEFORE recovery — a recovered instance re-arms its timers
	// through this seam. Only with a Repository: without one there is no
	// checkpoint to wake from, so nothing dehydrates and nothing needs holding.
	if t.cfg.repoSet {
		t.timerSvc = newTimerService(
			t.cfg.Clock(), t.cfg.wakeBackoff, t.hydrateFromTimer)
		go t.timerSvc.run(runCtx)
	}

	// Restart recovery (SRD-070 FR-7): with an explicitly configured
	// Repository, claim and rehydrate the claimable in-flight instances.
	// Every failure is per-instance and loud — recovery never blocks the
	// start (an empty/fresh store recovers nothing).
	if t.cfg.repoSet {
		t.recoverInstances(runCtx)

		// the leases of an engine that has just crashed are valid still
		again := t.cfg.Clock().After(t.cfg.leaseTTL)

		go t.recoverLater(runCtx, again)
	}

	return nil
}

// Shutdown gracefully stops the engine (ADR-013, §2.5): it flips to the terminal
// Stopped state (rejecting further RegisterProcess/StartProcess/Run), cancels
// the engine context — which cascade-terminates every running instance and
// unblocks the hub Run — waits (bounded by ctx) for each instance to reach a
// terminal state, then drains the EventHub's waiters (EventHub.Shutdown,
// realizing ADR-006, §2.5). Idempotent; returns ctx.Err() if the deadline hits
// before all instances settle.
func (t *Thresher) Shutdown(ctx context.Context) error {
	// Claim the stop transition atomically. Idempotent: a second Shutdown that
	// finds Stopping/Stopped returns nil; one that finds NotStarted marks Stopped
	// (nothing to tear down); Starting is rejected (cannot shut down mid-start —
	// unreachable under the single-caller lifecycle). Started and Paused both own
	// live engine resources, so both claim teardown.
	switch st := t.State(); st {
	case Stopped, Stopping:
		return nil

	case NotStarted:
		t.state.Store(uint32(Stopped))
		t.reportEngineState(Stopped)

		return nil

	case Starting:
		return errs.New(
			errs.M("couldn't shut down thresher while it is starting"),
			errs.C(errorClass, errs.InvalidState))

	case Started, Paused:
		if !t.state.CompareAndSwap(uint32(st), uint32(Stopping)) {
			// Lost the race to a concurrent Shutdown that already claimed
			// teardown; that caller owns publishing Stopped.
			return nil
		}

		t.reportEngineState(Stopping)

	default: // Invalid — unreachable in the current lifecycle.
		return errs.New(
			errs.M("couldn't shut down thresher from state %q", st),
			errs.C(errorClass, errs.InvalidState))
	}

	// Teardown is claimed (Stopping). Publish the terminal Stopped once complete,
	// on every exit path below (including the ctx-deadline path).
	defer func() {
		t.state.Store(uint32(Stopped))
		t.reportEngineState(Stopped)
	}()

	// The engine pair is atomic, never guarded by m (FIX-036 §1.1): loading it
	// here — outside the registry lock — is both correct and the only way to
	// read what Run published without racing it.
	var cancel context.CancelFunc
	if ec := t.engine.Load(); ec != nil {
		cancel = ec.cancel
	}

	// Cancel the engine context: every instance (launched under t.ctx) observes
	// it and walks to Terminated; the hub Run unblocks.
	if cancel != nil {
		cancel()
	}

	if err := t.drainInstances(ctx); err != nil {
		return err
	}

	// Drain the event machinery: stop waiters and wait for their goroutines.
	hubErr := t.eventHub.Shutdown(ctx)

	// Extension teardown (ADR-002, §8.3, SRD-088 FR-2), last and in reverse
	// start order. It follows the hub drain because waiters hold the broker's
	// subscriptions, and it follows drainInstances because a draining instance
	// still checkpoints through the Repository — stopping either first would
	// pull the floor out from under work that is still finishing.
	return errors.Join(hubErr, t.stopSeams(ctx))
}

// drainInstances awaits every instance the engine tracks, bounded by ctx.
//
// It RE-SNAPSHOTS after each pass (FIX-036 §1.7). A single snapshot taken
// before the cancel misses every instance born in the window between the two —
// an event-triggered start the hub was already dispatching, a Call Activity
// child its parent was already creating — and Shutdown would return leaving
// them running. Births stop once the cancel above propagates, so a pass that
// adds nothing new is the fixed point that ends the loop.
func (t *Thresher) drainInstances(ctx context.Context) error {
	settled := map[string]struct{}{}

	for {
		pending := t.pendingInstancesLocked(settled)
		if len(pending) == 0 {
			return nil
		}

		for _, r := range pending {
			select {
			case <-r.inst.Done():
				settled[r.inst.ID()] = struct{}{}

			case <-ctx.Done():
				return t.errShutdownTimeout(ctx, settled)
			}
		}
	}
}

// errShutdownTimeout builds the timeout refusal, NAMING the instances that did
// not settle so an operator can find them rather than being told only that
// something did not finish.
//
// The deferred publish still marks the engine Stopped: its context is canceled
// and its hub is being torn down, so it must go on rejecting new work — the
// state is right even though the stop was not clean. What would be wrong is
// letting that read as a NORMAL stop, so the abandonment is stated in the
// operator log too, not only in the returned error.
func (t *Thresher) errShutdownTimeout(
	ctx context.Context, settled map[string]struct{},
) error {
	unsettled := t.unsettledIDsLocked(settled)

	t.cfg.logger.Warn(
		"thresher shutdown timed out; marking it stopped with instances"+
			" still running",
		observability.AttrInstanceID, strings.Join(unsettled, ","),
		observability.AttrError, ctx.Err().Error())

	return errs.New(
		errs.M("thresher shutdown timed out before %d instance(s) settled: %s",
			len(unsettled), strings.Join(unsettled, ", ")),
		errs.C(errorClass, errs.OperationFailed),
		errs.E(ctx.Err()))
}

// ------------------ EventProducer interface ----------------------------------

// RegisterEvent registered eventDefinition and its processor in the Thresher.
func (t *Thresher) RegisterEvent(
	ep eventproc.EventProcessor,
	eDef flow.EventDefinition,
) error {
	if ep == nil {
		return errs.New(
			errs.M("empty event processor"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if t.State() != Started {
		return errs.New(
			errs.M("thresher is not started"),
			errs.C(errorClass, errs.InvalidState))
	}

	return t.eventHub.RegisterEvent(ep, eDef)
}

// UnregisterEvent removes link EventDefinition to EventProcessor from
// EventProducer.
func (t *Thresher) UnregisterEvent(
	ep eventproc.EventProcessor,
	eDefID string,
) error {
	if ep == nil {
		return errs.New(
			errs.M("empty event processor"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if t.State() != Started {
		return errs.New(
			errs.M("thresher is not started"),
			errs.C(errorClass, errs.InvalidState))
	}

	return t.eventHub.UnregisterEvent(ep, eDefID)
}

// AddEventKey grows a live message waiter's broker subscription with a
// newly-learned correlation value (SRD-017 §4.5, SRD-085 FR-3) — the
// engine-level passthrough of the EventHub's optional capability. The
// correlator reaches it structurally through the instance's parent
// EventProducer; without this forward, an instance running under the
// engine could never extend a live subscription (the probe silently
// no-opped — the parked sibling-iteration case SRD-085 surfaced).
func (t *Thresher) AddEventKey(eDefID, key string) error {
	if strings.TrimSpace(eDefID) == "" {
		return errs.New(
			errs.M("AddEventKey: an empty event definition id isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	ka, ok := t.eventHub.(interface {
		AddEventKey(eDefID, key string) error
	})
	if !ok {
		return nil
	}

	return ka.AddEventKey(eDefID, key)
}

// PropagateEvent sends a fired throw event's eventDefinition
// up to chain of EventProducers
func (t *Thresher) PropagateEvent(
	ctx context.Context,
	eDef flow.EventDefinition,
) error {
	st := t.State()
	if st != Started {
		return errs.New(
			errs.M("thresher is not started"),
			errs.C(errorClass, errs.InvalidState))
	}

	if eDef == nil {
		return errs.New(
			errs.M("empty event definition"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if err := t.eventHub.PropagateEvent(ctx, eDef); err != nil {
		return errs.New(
			errs.M("event propagation failed"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()),
			errs.D(observability.AttrEventDefinitionType, string(eDef.Type())),
			errs.E(err))
	}

	return nil
}

// --------------- exec.Runner interface ---------------------------------------

// RegisterProcess registers a process directly, creating its snapshot
// internally. By default the process is registered for auto-instantiation: a
// persistent instance-starter is registered for each instantiating start
// trigger (a message StartEvent with no incoming flow), so a matching message
// spawns a new instance. WithManualStart (SRD-015 FR-9) opts out: no starter is
// registered and the process is instantiated only via StartProcess.
//
// Re-registering an already-registered key mints a NEW version (ADR-019), it is
// not an idempotent no-op: the latest version supersedes for auto-instantiation,
// and a superseded version only finishes its already-running instances.
func (t *Thresher) RegisterProcess(
	p *process.Process,
	opts ...RegisterOption,
) (*ProcessRegistration, error) {
	if p == nil {
		return nil, errs.New(
			errs.M("empty process"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if st := t.State(); st == Stopped {
		return nil, errs.New(
			errs.M("thresher is shut down; process registration rejected"),
			errs.C(errorClass, errs.InvalidState),
			errs.D("current_state", st.String()))
	}

	rc, err := applyRegisterOptions(opts)
	if err != nil {
		return nil, err
	}

	// Snapshot the process: an isolated, immutable version of the definition
	// (ADR-019, §2.3). Re-registering the same key mints a NEW version rather than
	// a silent no-op, so editing the process and registering again is meaningful.
	s, err := snapshot.New(p)
	if err != nil {
		return nil, errs.New(
			errs.M("failed to create snapshot from process"),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err))
	}

	// Refuse a model this engine cannot run: a Script Task whose format no
	// configured engine claims would otherwise fail deep inside a running
	// instance, long after the caller was told the process registered fine.
	if err := t.validateScriptCoverage(s); err != nil {
		return nil, err
	}

	// Likewise a Transaction whose abort method no coordinator this engine has
	// can perform (ADR-028, §2.7): the scope would bind to nothing when it
	// opened, long after registration reported success.
	if err := t.validateTransactionCoverage(s); err != nil {
		return nil, err
	}

	// Serialize this whole key operation against a concurrent unregister of the
	// same key: the per-key lock spans the registry mutation AND the hub work
	// below, so an UnregisterVersion/UnregisterProcess cannot drop the new
	// version from the registry in the window before its starters reach the hub
	// and leave them orphaned (FIX-013 §1.4). Acquired here (the key is known
	// from the pure snapshot) and held to return.
	defer t.lockKey(s.ProcessID)()

	// Auto mode (default) registers a persistent instance-starter per
	// instantiating start trigger; manual-start (FR-9) registers none.
	var starters []*instanceStarter
	if !rc.manualStart {
		starters = scanInstantiatingStarts(s, t)
	}

	reg, prevLatest := t.appendVersionLocked(s, starters, rc.manualStart)

	// The registry now holds a new latest version; if it displaced one, that
	// prior latest is superseded (its auto-start stops — ADR-019, §2.5). A
	// registry fact, independent of whether the hub is wired yet (SRD-041 §3.4).
	if prevLatest != nil {
		t.reportProcessLifecycle(observability.PhaseVersionSuperseded,
			map[string]string{
				observability.AttrProcessID: s.ProcessID,
				observability.AttrVersion:   strconv.Itoa(prevLatest.version),
			})
	}

	// Touch the EventHub OUTSIDE t.m: the hub path is independent of t.m, and
	// holding the engine lock across an engine-subsystem call is the deadlock
	// class FIX-002 RC2 warns about. Before Run the hub isn't started yet, so
	// registration is deferred to Run (registerAllStarters wires latest-only).
	//
	// The claim makes this path and Run's sweep idempotent against each other:
	// Run publishes Started before it sweeps, so a registration landing between
	// the two is visible to both, and without the claim both would wire it
	// (FIX-036 §1.8).
	if t.State() == Started && t.claimWiringLocked(reg) {
		// Latest-supersedes (ADR-019, §2.5): the new version takes over auto-start,
		// so the previous latest's starters stop firing. A superseded version only
		// finishes its already-running instances.
		if prevLatest != nil {
			if err := t.unregisterStarters(prevLatest.starters); err != nil {
				// The previous version is still live on the hub; only the
				// half-made registration has to go.
				t.releaseWiringLocked(reg)
				t.removeVersionLocked(reg)

				return nil, err
			}

			t.releaseWiringLocked(prevLatest)
		}

		if err := t.registerStarters(starters); err != nil {
			return nil, t.rollbackRegistration(reg, prevLatest, err)
		}
	}

	t.reportProcessLifecycle(observability.PhaseRegistered,
		map[string]string{
			observability.AttrProcessID: reg.key,
			observability.AttrVersion:   strconv.Itoa(reg.version),
		})

	return reg, nil
}

// rollbackRegistration returns a key to its pre-call state after
// registerStarters failed, and it is the difference between a failed
// registration and a DEAD key (FIX-038 §1.5).
//
// By this point the previous version's starters have already been withdrawn to
// make way for the new ones, and the new ones did not go on. Returning here
// left the key with no live starters at all — nothing auto-starts — and with
// the failed version sitting as `latest`, so every later RegisterProcess for
// that key tried to unregister starters that were never registered, got
// ObjectNotFound, and failed. The key was permanently unusable.
//
// So: drop the version just appended, and put the previous latest back on the
// hub. The version counter deliberately stays advanced — a failed version
// number is not reused.
func (t *Thresher) rollbackRegistration(
	reg, prevLatest *ProcessRegistration, cause error,
) error {
	// registerStarters is all-or-nothing (FIX-013 §1.3), so nothing of this
	// version reached the hub: only the bookkeeping needs undoing.
	t.releaseWiringLocked(reg)
	t.removeVersionLocked(reg)

	if prevLatest == nil {
		return cause
	}

	if err := t.registerStarters(prevLatest.starters); err != nil {
		// A rollback failure JOINS the cause rather than replacing it
		// (ADR-022, §2.2): the caller needs to know both that the
		// registration failed and that the key is now without auto-start.
		return errors.Join(cause, errs.New(
			errs.M("couldn't restore the previous starters of %q after a"+
				" failed registration — the key has no auto-start", reg.key),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err)))
	}

	t.setLatestWiredLocked(reg.key, true)

	return cause
}

// UnregisterVersion removes ONE registered version — the one named by reg — by
// tearing down its live instance-starter subscriptions (if any) and dropping it
// from the registry. To remove the whole process (every version of a key) use
// UnregisterProcess. Running instances of that version are unaffected — they keep
// executing against their own frozen snapshot; stop everything via Shutdown
// (SRD-019 FR-8).
//
// Only the latest version of a key has live starters (latest-supersedes), so a
// superseded version has nothing on the hub to tear down. Removing the latest
// version PROMOTES the now-newest remaining version to live auto-start, so the
// invariant "latest registration == live starter set" keeps holding
// (ADR-019, §2.5; promote-on-removal).
func (t *Thresher) UnregisterVersion(reg *ProcessRegistration) error {
	if reg == nil {
		return errs.New(
			errs.M("UnregisterVersion: a nil ProcessRegistration isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// Serialize against a concurrent register/unregister of the same key: the
	// per-key lock spans the registry removal AND the hub teardown, closing the
	// TOCTOU window of FIX-013 §1.4.
	defer t.lockKey(reg.key)()

	// promote holds the now-newest remaining version's starters when the latest
	// is removed — it is promoted to the live auto-start version so the invariant
	// "latest registration == live starter set" keeps holding (FR-8).
	found, wasLatest, promote := t.removeVersionLocked(reg)
	if !found {
		return errs.New(
			errs.M("registration %q (process %q v%d) isn't registered in this engine",
				reg.id, reg.key, reg.version),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	// The version is out of the registry (the unregister fact); the hub teardown
	// below is its consequence (SRD-041 §3.4).
	t.reportProcessLifecycle(observability.PhaseUnregistered,
		map[string]string{
			observability.AttrProcessID: reg.key,
			observability.AttrVersion:   strconv.Itoa(reg.version),
		})

	// Maintain the hub subscriptions OUTSIDE t.m. Only the latest version's
	// starters are live (latest-supersedes), so removing a superseded version
	// touches nothing; before Run nothing is on the hub at all.
	if t.State() == Started && wasLatest {
		if err := t.unregisterStarters(reg.starters); err != nil {
			return err
		}

		t.setLatestWiredLocked(reg.key, false)

		// promote the now-newest remaining version to live auto-start (empty for
		// a manual-start version or when the key had a single version).
		if len(promote) > 0 {
			if err := t.registerStarters(promote); err != nil {
				return err
			}

			// the promoted version now owns the live starter set.
			t.setLatestWiredLocked(reg.key, true)
		}
	}

	return nil
}

// UnregisterProcess removes the WHOLE process — every registered version of key
// — dropping them all from the registry and resetting the version counter (a
// later registration of this key is v1 again). It is the bulk counterpart of
// RegisterProcess; to remove a single version use UnregisterVersion. Running
// instances of any version survive on their own frozen snapshots (stop them via
// Shutdown). Only the latest version holds live starters, so only those are torn
// down from the hub. Errors ObjectNotFound if key is unknown, EmptyNotAllowed if
// key is empty.
func (t *Thresher) UnregisterProcess(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errs.New(
			errs.M("UnregisterProcess: an empty process key isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// Serialize against a concurrent register/unregister of the same key: the
	// per-key lock spans the registry removal AND the hub teardown, closing the
	// TOCTOU window of FIX-013 §1.4.
	defer t.lockKey(key)()

	// removeKeyLocked takes the key's versions out and forgets its counter. The
	// latest version's starters are the only live ones (latest-supersedes); tear
	// them down OUTSIDE the lock (FIX-002 RC2).
	liveStarters, existed := t.removeKeyLocked(key)
	if !existed {
		return errs.New(
			errs.M("no registered version for process key %q", key),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	// Every version of the process is out of the registry (SRD-041 §3.4).
	t.reportProcessLifecycle(observability.PhaseUnregistered,
		map[string]string{observability.AttrProcessID: key})

	if t.State() == Started {
		return t.unregisterStarters(liveStarters)
	}

	return nil
}

// registerStarters registers each instance-starter as a persistent subscription
// on the engine EventHub. Called at the later of RegisterProcess (auto mode,
// engine already Started) and Run (for processes registered before Run).
//
// It is all-or-nothing (FIX-013 §1.3): if any subscription fails, the ones this
// call already subscribed are best-effort unsubscribed before the error returns,
// so a partial subscription set never persists.
func (t *Thresher) registerStarters(starters []*instanceStarter) error {
	applied := make([]*instanceStarter, 0, len(starters))

	for _, st := range starters {
		if err := t.eventHub.RegisterPersistentEvent(st, st.eDef); err != nil {
			// roll back the ones already subscribed in this call; a rollback
			// failure joins the cause rather than being swallowed (ADR-022,
			// §2.2), so a partial-rollback leak is not silent.
			var rollback error
			for _, done := range applied {
				rollback = errors.Join(rollback,
					t.eventHub.UnregisterEvent(done, done.eDef.ID()))
			}

			return errs.New(
				errs.M("couldn't register instance-starter subscription"),
				errs.C(errorClass, errs.OperationFailed),
				errs.D(observability.AttrProcessID, st.snapshot.ProcessID),
				errs.D(observability.AttrEventDefinitionID, st.eDef.ID()),
				errs.E(errors.Join(err, rollback)))
		}

		applied = append(applied, st)
	}

	return nil
}

// unregisterStarters tears down each instance-starter's persistent subscription
// on the engine EventHub. Shared by UnregisterProcess and the latest-supersedes
// teardown in RegisterProcess.
//
// It is all-or-nothing (FIX-013 §1.3): if any teardown fails, the ones this call
// already unsubscribed are best-effort re-subscribed before the error returns,
// so a partial teardown never persists.
func (t *Thresher) unregisterStarters(starters []*instanceStarter) error {
	applied := make([]*instanceStarter, 0, len(starters))

	for _, st := range starters {
		if err := t.eventHub.UnregisterEvent(st, st.eDef.ID()); err != nil {
			// roll back the ones already unsubscribed in this call; a rollback
			// failure joins the cause rather than being swallowed (ADR-022,
			// §2.2), so a partial-teardown leak is not silent.
			var rollback error
			for _, done := range applied {
				rollback = errors.Join(rollback,
					t.eventHub.RegisterPersistentEvent(done, done.eDef))
			}

			return errs.New(
				errs.M("couldn't unregister instance-starter subscription"),
				errs.C(errorClass, errs.OperationFailed),
				errs.D(observability.AttrProcessID, st.snapshot.ProcessID),
				errs.D(observability.AttrEventDefinitionID, st.eDef.ID()),
				errs.E(errors.Join(err, rollback)))
		}

		applied = append(applied, st)
	}

	return nil
}

// registerAllStarters registers, at Run, the instance-starters of the LATEST
// version of every process registered before Run (only the latest auto-starts —
// latest-supersedes; the hub accepts registrations once Started).
func (t *Thresher) registerAllStarters() error {
	claimed := t.claimLatestRegistrationsLocked()

	var starters []*instanceStarter
	for _, reg := range claimed {
		starters = append(starters, reg.starters...)
	}

	if err := t.registerStarters(starters); err != nil {
		// Give every claim back. registerStarters is all-or-nothing (FIX-013
		// §1.3) and Run rolls the whole start back, so leaving these versions
		// marked wired would make the RETRY wire nothing — an engine that
		// starts cleanly with no auto-start at all, which is worse than the
		// double-wiring the claim exists to prevent.
		for _, reg := range claimed {
			t.releaseWiringLocked(reg)
		}

		return err
	}

	return nil
}

// resolveAndLaunch performs the create-or-route-or-join decision per correlation
// key (ADR-016, §2.3). An empty key always instantiates (name-match, no
// dedup — the M3 behavior). A non-empty key instantiates a new instance only if
// it is unseen for this process, recording it so a subsequent same-key start
// **joins** the existing instance (no duplicate) rather than spawning a second.
// The check-and-record is atomic under t.m; the launch runs after the lock is
// released (launchInstance re-acquires t.m — FIX-002 RC2).
func (t *Thresher) resolveAndLaunch(
	ctx context.Context,
	s *snapshot.Snapshot,
	startNode flow.Node,
	eDef flow.EventDefinition,
	keyName, key string,
) error {
	if key == "" {
		t.cfg.logger.Debug(
			"instance-starter: creating instance (no correlation key)",
			observability.AttrProcessID, s.ProcessID, observability.AttrStartNodeID, startNode.ID())

		return t.launchInstanceFromEvent(ctx, s, startNode, eDef, keyName, key)
	}

	nsKey := nsKeyFor(s.ProcessID, key)

	t.freeEndedKey(ctx, nsKey)

	if !t.reserveKeyLocked(nsKey) {
		t.cfg.logger.Debug("instance-starter: joined existing instance (key seen)",
			observability.AttrProcessID, s.ProcessID, observability.AttrCorrelationValue, key)

		return nil // an instance already exists for this key: join, no duplicate
	}

	if err := t.launchInstanceFromEvent(
		ctx, s, startNode, eDef, keyName, key); err != nil {
		// the launch failed — drop the reservation so a later message can retry.
		t.releaseKeyLocked(nsKey)

		return err
	}

	t.cfg.logger.Debug("instance-starter: created new instance",
		observability.AttrProcessID, s.ProcessID, observability.AttrCorrelationValue, key)

	return nil
}

// freeEndedKey gives a correlation key up if the instance that has it is over, and this
// engine can't know that by itself: the instance has left memory here, and another engine
// may have finished it. One that goes on elsewhere keeps its key, because the conversation
// goes on. If this engine has lost it and the other one has left it, it comes back here:
// the start joins it, so somebody has to run it.
func (t *Thresher) freeEndedKey(ctx context.Context, nsKey string) {
	inst := t.keyOwnerLocked(nsKey)
	if inst == nil || !t.cfg.repoSet || endStates.Has(inst.State()) ||
		!loopEnded(inst) && inst.State() != instance.Detached {
		return
	}

	rec, found, err := t.cfg.Repository().Load(ctx, inst.ID())
	if err != nil {
		t.cfg.logger.Warn("can't tell whether a conversation goes on",
			observability.AttrInstanceID, inst.ID(),
			observability.AttrError, err.Error())

		return
	}

	if !found || rec.Status.IsTerminal() {
		t.freeKeyLocked(nsKey, inst.ID())

		return
	}

	if inst.State() != instance.Detached {
		return // it waits here
	}

	// it runs longer than the delivery of the message that starts it
	engCtx, running := t.engineContext()
	if !running {
		return
	}

	// a valid lease refuses the claim
	if err := t.recoverListed(engCtx, inst.ID()); err != nil {
		t.reportRecoveryFailure(inst.ID(), err)
	}
}

// launchInstanceFromEvent creates a new instance born from an event-triggered
// start (the persistent instance-starter fired): the start node is treated as
// already fired and the message payload carried by eDef is bound into the new
// instance, which then runs from the start node's outgoing flow(s) (ADR-015,
// §2.2, SRD-015 §4.4). It mirrors launchInstance but uses instance.NewFromEvent.
func (t *Thresher) launchInstanceFromEvent(
	_ context.Context,
	s *snapshot.Snapshot,
	startNode flow.Node,
	eDef flow.EventDefinition,
	keyName, keyVal string,
) error {
	// The conversation key (keyName/keyVal) is seeded inside NewFromEvent BEFORE
	// createTracks parks any receiver, so an in-instance receiver reached
	// directly off the born start subscribes keyed to it (SRD-017 §4.5).
	settled := make(chan struct{})

	inst, err := instance.NewFromEvent(
		s, scope.EmptyDataPath, &t.cfg, t, t.taskDist, startNode.ID(), eDef,
		keyName, keyVal, t.instanceOptions(settled)...)
	if err != nil {
		return errs.New(
			errs.M("couldn't create an event-born Instance for process %q",
				s.ProcessID),
			errs.C(errorClass, errs.BulidingFailed),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()),
			errs.E(err))
	}

	// The instance owns this context for its whole lifetime; cancel is retained
	// in instanceReg.stop for later teardown (see launchInstance for why it is
	// not deferred). The engine pair is loaded atomically (FIX-036 §1.1).
	ctx, cancel, err := t.instanceContext("launchInstanceFromEvent")
	if err != nil {
		return err
	}

	if _, err := t.launch(ctx, inst, cancel, settled); err != nil {
		return errs.New(
			errs.M("event-born instance %q of process %q failed to run",
				inst.ID(), s.ProcessID),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	// Bind the correlation reservation to the instance that now owns it
	// (FIX-036 §1.2): until this point the entry only says "a start is in
	// flight", which is what suppresses a concurrent duplicate; from here it
	// names the conversation, so a later message can tell a live instance
	// (join) from a finished one (start again).
	if keyVal != "" {
		t.bindKeyLocked(nsKeyFor(s.ProcessID, keyVal), inst.ID())
	}

	return nil
}

// nsKeyFor namespaces a correlation value by its process, so two processes
// correlating on the same value remain distinct conversations. The one
// definition both the reservation and its binding use.
func nsKeyFor(processID, key string) string {
	return processID + "\x1f" + key
}

// StartProcess launches a new instance of the exact registered version named by
// reg — the receipt RegisterProcess returned — and returns its read-only
// observation handle. A nil reg is rejected. To start by key instead, use
// StartLatest (the newest version) or StartVersion (a specific one).
func (t *Thresher) StartProcess(
	reg *ProcessRegistration, opts ...StartOption,
) (*InstanceHandle, error) {
	if reg == nil {
		return nil, errs.New(
			errs.M("StartProcess: a nil ProcessRegistration isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	rootData, err := applyStartOptions("StartProcess", opts)
	if err != nil {
		return nil, err
	}

	if err := t.ensureStarted(); err != nil {
		return nil, err
	}

	// launchInstance re-acquires t.m, so reg.snapshot is read lock-free here: a
	// registration handle is immutable, and its snapshot is frozen (ADR-019).
	return t.launchInstance(reg.snapshot, rootData)
}

// StartLatest launches a new instance of the LATEST registered version of the
// process key, returning its observation handle. It errors if the key is empty
// or no version is registered for it. This is the "just run the current one"
// path; hold a ProcessRegistration and use StartProcess to pin an exact version.
func (t *Thresher) StartLatest(
	key string, opts ...StartOption,
) (*InstanceHandle, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errs.New(
			errs.M("StartLatest: empty process key isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	rootData, err := applyStartOptions("StartLatest", opts)
	if err != nil {
		return nil, err
	}

	if err := t.ensureStarted(); err != nil {
		return nil, err
	}

	// The lookup is lock-confined in latestSnapshotLocked and returns plain data,
	// so the lock is released BEFORE launchInstance (which re-acquires t.m and
	// would self-deadlock a non-reentrant mutex if held across it — FIX-002 RC2).
	s := t.latestSnapshotLocked(key)
	if s == nil {
		return nil, errs.New(
			errs.M("no registered version for process key %q", key),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	return t.launchInstance(s, rootData)
}

// StartVersion launches a new instance of a SPECIFIC registered version (1-based)
// of the process key, returning its observation handle. It errors if the key is
// empty, the version is below 1, or no such key/version is registered. Use it to
// re-run an older version by its (key, version) without holding its handle.
func (t *Thresher) StartVersion(
	key string, version int, opts ...StartOption,
) (*InstanceHandle, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errs.New(
			errs.M("StartVersion: empty process key isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if version < 1 {
		return nil, errs.New(
			errs.M("StartVersion: version must be >= 1, got %d", version),
			errs.C(errorClass, errs.InvalidParameter))
	}

	rootData, err := applyStartOptions("StartVersion", opts)
	if err != nil {
		return nil, err
	}

	if err := t.ensureStarted(); err != nil {
		return nil, err
	}

	// The lookup is lock-confined in snapshotForVersionLocked (FIX-002 RC2, as in
	// StartLatest). It addresses by version NUMBER, not slice position: removals
	// can leave gaps (v1, v3, …), so it scans rather than indexing regs[version-1].
	s := t.snapshotForVersionLocked(key, version)
	if s == nil {
		return nil, errs.New(
			errs.M("no version %d registered for process key %q", version, key),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	return t.launchInstance(s, rootData)
}

// ensureStarted returns an InvalidState error unless the engine is Started — the
// precondition every Start* entry point shares.
func (t *Thresher) ensureStarted() error {
	if st := t.State(); st != Started {
		return errs.New(
			errs.M("thresher isn't started"),
			errs.C(errorClass, errs.InvalidState),
			errs.D("current_state", st.String()))
	}

	return nil
}

// Instance returns the observation handle of a running instance by its id, or
// false if no such instance is tracked (SRD-018). The handle is read-only.
func (t *Thresher) Instance(instanceID string) (*InstanceHandle, bool) {
	t.m.Lock()
	defer t.m.Unlock()

	reg, ok := t.instances[instanceID]
	if !ok {
		return nil, false
	}

	return reg.handle, true
}

// instanceOptions are the engine-supplied options EVERY instance this engine
// launches receives — however it was born (a plain start, an event-triggered
// start, a Call Activity child). Keeping them in one place is what stops a
// launch path from silently missing durability: an event-born instance once
// went un-checkpointed because its call site listed the options separately.
//
// An explicitly configured Repository is the state of record: the instance
// checkpoints into it under this engine's lease (SRD-070 FR-4/FR-7) and its
// dehydratable waits register with the engine's durable holders (SRD-071 FR-3),
// so it can release its goroutines and be woken. The zero-config default stays
// volatile and always-resident.
func (t *Thresher) instanceOptions(settled chan struct{}) []instance.Option {
	opts := []instance.Option{
		instance.WithInvoker(t),
		instance.WithSettledSignal(settled),
		instance.WithCallReattacher(t.reattachChild),
		instance.WithChildRelease(t.releaseChild),
	}

	if engCtx, running := t.engineContext(); running {
		opts = append(opts, instance.WithEngineStop(engCtx.Done()))
	}

	if t.cfg.repoSet {
		opts = append(opts,
			instance.WithCheckpointing(t.id, t.group, t.cfg.leaseTTL),
			instance.WithWaitHolders(t))
	}

	return opts
}

// launchInstance creates a new Instance from the Snapshot s, runs it, appends it
// to the running instances of the Thresher, and returns its read-only handle.
func (t *Thresher) launchInstance(
	s *snapshot.Snapshot, rootData []data.Data,
) (*InstanceHandle, error) {
	settled := make(chan struct{})

	// The host's start request rides the same root-data door as a Call
	// Activity's inputs (SRD-093 FR-6); the instance binds it through the
	// declared contract, or commits it as is for a contract-less process.
	opts := t.instanceOptions(settled)
	if len(rootData) != 0 {
		opts = append(opts, instance.WithRootData(rootData))
	}

	inst, err := instance.New(s, scope.EmptyDataPath, &t.cfg, t, t.taskDist,
		opts...)
	if err != nil {
		return nil, errs.New(
			errs.M("couldn't create an Instance for process %q",
				s.ProcessID),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err))
	}

	// The instance owns this context for its whole lifetime; cancel is retained
	// in instanceReg.stop for later teardown (engine stop / instance cleanup).
	// It must NOT be deferred here — inst.Run is non-blocking, so a deferred
	// cancel would terminate the instance the moment launchInstance returns.
	// The engine pair is loaded atomically (FIX-036 §1.1).
	ctx, cancel, err := t.instanceContext("launchInstance")
	if err != nil {
		return nil, err
	}

	h, err := t.launch(ctx, inst, cancel, settled)
	if err != nil {
		return nil, errs.New(
			errs.M("instance %q of process %q failed to run",
				inst.ID(), s.ProcessID),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	return h, nil
}

// launch registers an instance and starts it, in this order: a trigger or the end of
// the instance may come at once, and whoever looks for the instance then must find this
// object.
func (t *Thresher) launch(
	ctx context.Context,
	inst *instance.Instance,
	cancel context.CancelFunc,
	settled chan struct{},
) (*InstanceHandle, error) {
	if err := inst.Bind(ctx); err != nil {
		cancel()

		return nil, err
	}

	h, displaced := t.trackInstanceLocked(inst, cancel, settled)
	stopDisplaced(displaced)
	h.reattachObservers()

	inst.Start()

	return h, nil
}

// =============================================================================
// Interface implementation check

var _ eventproc.EventProducer = (*Thresher)(nil)
