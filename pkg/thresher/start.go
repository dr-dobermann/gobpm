package thresher

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// undoStartTimeout bounds how long a failed Run waits for what it stops, so that an
// extension that doesn't answer can't keep the error from the host.
const undoStartTimeout = 10 * time.Second

// Run starts the engine: its extensions, the event hub, the start events of the registered
// processes, and the instances that the store has for this engine (ADR-002, §4.8). They all
// work until ctx is canceled or Shutdown is called.
//
// If something can't be started, Run stops what it has started, returns the error, and may
// be called again.
func (t *Thresher) Run(ctx context.Context) error {
	if ctx == nil {
		return errs.New(
			errs.M("empty context"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// a concurrent or a repeated Run loses this and is refused
	if !t.state.CompareAndSwap(uint32(NotStarted), uint32(Starting)) {
		return errs.New(
			errs.M("couldn't start thresher from state %q (should be in NotStarted)",
				t.State()),
			errs.C(errorClass, errs.InvalidState))
	}

	t.reportEngineState(Starting)

	// The engine has a context of its own: Shutdown cancels it, and with it every instance
	// and the hub, without touching the ctx of the caller (ADR-001, §4.6).
	engCtx, cancel := context.WithCancel(ctx)
	ec := &engineCtx{ctx: engCtx, cancel: cancel, open: make(chan struct{})}
	t.engine.Store(ec)

	if err := t.startSeams(engCtx); err != nil {
		// it has stopped those that it has started
		return t.undoStart(ctx, ec, nil, errs.New(
			errs.M("an extension refused to start"),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err)))
	}

	if err := t.prepare(engCtx); err != nil {
		return t.undoStart(ctx, ec, t.lifecycleSeams(), err)
	}

	// Nothing fails any more: a failed recovery concerns one instance and is reported
	// (ADR-033, §2.5).
	if t.cfg.repoSet {
		t.recoverInstances(engCtx)

		// the leases of an engine that has just crashed are valid still
		go t.recoverLater(engCtx, t.cfg.Clock().After(t.cfg.leaseTTL))
	}

	t.state.Store(uint32(Started))
	t.reportEngineState(Started)
	close(ec.open)

	return nil
}

// prepare does the rest of what can fail in a start.
func (t *Thresher) prepare(ctx context.Context) error {
	if err := t.prepareStore(ctx); err != nil {
		return err
	}

	return t.openHub(ctx)
}

// undoStart takes a failed start back, so that Run can be called again, and returns its
// cause together with what has failed here. started are the extensions to stop.
func (t *Thresher) undoStart(
	ctx context.Context, ec *engineCtx, started []seam, cause error,
) error {
	// the events that wait for the start are refused by this, and go back to the broker
	ec.cancel()

	// the ctx of the caller may be what has ended the start
	stopCtx, done := context.WithTimeout(
		context.WithoutCancel(ctx), undoStartTimeout)
	defer done()

	err := errors.Join(cause,
		t.closeHub(stopCtx), // before the broker, which takes the messages back
		t.stopStartedPrefix(stopCtx, started))

	t.state.Store(uint32(NotStarted))

	return err
}

// closeHub stops the hub of a failed start and puts a new one in its place, because a hub
// starts once. A hub that hasn't started stays.
func (t *Thresher) closeHub(ctx context.Context) error {
	if !t.hubOpen.CompareAndSwap(true, false) {
		return nil
	}

	// A registration that has seen the hub open has the lock of its key, so after this
	// nobody uses the hub. The subscriptions end with it.
	t.eachVersion(t.releaseWiringLocked)

	hub, err := eventhub.New(&t.cfg)
	if err != nil {
		return fmt.Errorf("making a new event hub: %w", err)
	}

	err = t.eventHub.Shutdown(ctx)
	t.eventHub = hub

	return err
}

// prepareStore gets the store ready before anything reads it: a half-created schema must
// not look like an empty store (ADR-033, §2.7). An engine without a store has nothing to do.
func (t *Thresher) prepareStore(ctx context.Context) error {
	if !t.cfg.repoSet {
		return nil
	}

	if m, ok := t.cfg.Repository().(renv.Migrator); ok {
		if err := m.Migrate(ctx); err != nil {
			return errs.New(
				errs.M("the repository migration failed"),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}
	}

	if err := t.ensureGroup(ctx); err != nil {
		return err
	}

	// it holds the timers of the instances that have left memory, those of the recovered
	// ones included (ADR-007, §2.4)
	t.timerSvc = newTimerService(
		t.cfg.Clock(), t.cfg.wakeBackoff, t.hydrateFromTimer)
	go t.timerSvc.run(ctx)

	return nil
}

// openHub starts the event hub and subscribes the start events of the registered processes.
// An event that comes to one of them waits until the engine has started (awaitOpen).
func (t *Thresher) openHub(ctx context.Context) error {
	if err := t.eventHub.Start(ctx); err != nil {
		return errs.New(
			errs.M("couldn't start eventHub"),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	hub := t.eventHub

	go func() {
		// a canceled context is how the engine stops
		if err := hub.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			t.cfg.logger.Error("event hub run loop failed",
				observability.AttrError, err.Error())
		}
	}()

	t.hubOpen.Store(true)

	if err := t.wireLatest(); err != nil {
		return errs.New(
			errs.M("couldn't register instance-starters at startup"),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	return nil
}

// awaitOpen waits until the engine has started, or has decided whether it goes on after a
// pause, and reports whether it works. An engine that is paused or stops takes no event that
// starts an instance (ADR-015, §2.2).
func (t *Thresher) awaitOpen() bool {
	ec := t.engine.Load()
	if ec == nil || !ec.await(ec.open) {
		return false
	}

	if decided := t.goingOn.Load(); decided != nil && !ec.await(*decided) {
		return false
	}

	return t.State() == Started
}

// await waits for done, and reports whether that came before the engine stopped.
func (ec *engineCtx) await(done <-chan struct{}) bool {
	select {
	case <-done:
		return true

	case <-ec.ctx.Done():
		return false
	}
}

// isOpen reports whether the start is over.
func (t *Thresher) isOpen() bool { return t.State() != Starting }
