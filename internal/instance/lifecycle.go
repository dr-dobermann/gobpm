package instance

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// State represents the process instance state.
// uint32-backed so it can live in an atomic.Uint32 without a narrowing
// conversion (the instance's run state is read lock-free via State()).
type State uint32

// Instance lifecycle states — the in-memory runtime lifecycle the instance
// actually exercises (mirrors ADR-001, §4.2). The error branch and suspend are
// owned by their future ADRs, not this runtime, and are absent here.
const (
	// Created is a created instance, not yet running.
	Created State = iota
	// Active is a running instance executing its tracks.
	Active
	// Completed is an instance that finished when all tracks ended normally.
	Completed
	// Terminating is an instance canceling its tracks after ctx cancel.
	Terminating
	// Terminated is an instance that finished via cancellation.
	Terminated
	// Dehydrated is an instance that released ALL its goroutines while every
	// track is parked on a held, dehydratable wait (ADR-007, §2.2). NOT terminal
	// — a trigger hydrates it back to Active; its checkpoint is the hydration
	// source.
	Dehydrated
	// Detached is an instance that this engine doesn't run any more, because its
	// record belongs to another one or is gone (ADR-033, §2.8). It is over here
	// and nowhere else.
	Detached
)

// String returns the human-readable name of the instance state.
func (s State) String() string {
	return []string{
		"Created",
		"Active",
		"Completed",
		"Terminating",
		"Terminated",
		"Dehydrated",
		"Detached",
	}[s]
}

// State returns current state of the Instance.
func (inst *Instance) State() State {
	return State(inst.state.Load())
}

// setState sets a new instance state. Written only from loop() (the single
// owner of lifecycle state) and from Run(); State() readers see it via the
// atomic, so no lock is needed.
func (inst *Instance) setState(newState State) {
	inst.setStateDetailed(newState, nil)
}

// setStateDetailed is setState for a transition that carries detail — the
// residency transitions (ADR-007, §2.7) are lifecycle facts an operator groups
// and counts by, so their payload rides the state change itself rather than a
// second fact for the same transition.
func (inst *Instance) setStateDetailed(
	newState State, details map[string]string,
) {
	inst.state.Store(uint32(newState))
	inst.report(observability.Fact{
		Kind:    observability.KindInstanceState,
		Phase:   observability.Phase(newState.String()),
		Details: details,
	})
}

// LastErr returns the fatal error that stopped the instance (e.g. a fork
// whose target node could not be constructed), or nil. Set only by loop().
func (inst *Instance) LastErr() error {
	if e := inst.lastErr.Load(); e != nil {
		return *e
	}

	return nil
}

// Done returns a channel closed when the instance's loop exits: at a terminal
// state (Completed or Terminated), or when the instance leaves memory before it
// has finished. A closed channel is a non-blocking, broadcast end-of-loop signal
// — never dropped, unlike the lossy observation stream — and State says which
// of the two it was.
func (inst *Instance) Done() <-chan struct{} {
	return inst.loopDone
}

// Run starts the process instance execution. Execution could be stopped by
// cancel function of the context.
func (inst *Instance) Run(
	ctx context.Context,
) error {
	if err := inst.Bind(ctx); err != nil {
		return err
	}

	inst.Start()

	return nil
}

// Bind gives the instance the context that it will run in. An engine registers the
// instance after it and before Start, so that nobody finds an instance that runs and
// isn't registered, or one that is registered and can't be canceled.
func (inst *Instance) Bind(ctx context.Context) error {
	if ctx == nil {
		return errs.New(
			errs.M("empty context for instance"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if inst.State() != Created {
		return errs.New(
			errs.M("invalid instance state to run"),
			errs.C(errorClass, errs.InvalidState),
			errs.D("current_state", inst.State().String()))
	}

	// Derive the instance's own cancellable context so Cancel() can terminate it
	// (ADR-001, §4.6). The parent ctx (the engine's, via the Thresher) still
	// cascades — canceling either drives the loop's ctx.Done() termination path.
	inst.ctx, inst.cancel = context.WithCancel(ctx)

	// a rebuilt instance has the time at which the process began
	if inst.startTime.IsZero() {
		inst.startTime = inst.now()
	}

	return nil
}

// Start starts the loop of an instance that has its context.
func (inst *Instance) Start() {
	inst.setState(Active)

	// initial tracks were built by createTracks() during New; hand them to the
	// loop, which becomes the sole owner of lifecycle state from here on.
	initial := slices.Collect(maps.Values(inst.tracks))

	go inst.loop(inst.ctx, initial)
}

// Cancel requests termination of the instance: it cancels the instance context,
// which the loop observes (ctx.Done()) and walks Active → Terminating →
// Terminated, withdrawing its tracks. Idempotent and non-blocking — a host that
// wants to await the terminal state uses the InstanceHandle's Cancel/
// WaitCompletion. Safe before Run (no-op until the context exists).
func (inst *Instance) Cancel() {
	if inst.cancel != nil {
		inst.cancel()
	}
}

// Terminate abnormally ends the instance for a Terminate End Event
// (renv.RuntimeEnvironment, ADR-006, §2.2): it emits an evTerminate trackEvent
// onto the loop's own channel — the single-writer lane every signal uses — and
// the loop tears the instance down (stopAll). Once the loop has exited the call
// does nothing; idempotent — repeat events hit stopAll's stopping guard. A
// caller ends its child instance through Cancel, not through this.
func (inst *Instance) Terminate() {
	inst.emit(trackEvent{kind: evTerminate})
}

// startedAtRFC3339 renders the instance's original start time for the checkpoint,
// or "" when it has not started yet.
func (inst *Instance) startedAtRFC3339() string {
	if inst.startTime.IsZero() {
		return ""
	}

	return inst.startTime.Format(time.RFC3339Nano)
}

// restoreStartedAt adopts the start time a checkpoint recorded, so a hydrated
// instance reports when the PROCESS began rather than when it was last rebuilt.
// An empty or unparsable value leaves the rebuild's own stamp in place — a
// checkpoint written before the field existed must not zero the clock.
func (inst *Instance) restoreStartedAt(stamp string) {
	if stamp == "" {
		return
	}

	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		inst.Logger().Warn("checkpoint carried an unparsable start time",
			observability.AttrInstanceID, inst.ID(), "started_at", stamp, observability.AttrError, err.Error())

		return
	}

	inst.startTime = t
}
