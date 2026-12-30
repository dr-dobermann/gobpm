package eventhub

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dr-dobermann/gobpm/generated/mockeventproc"
	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixedClock reports a constant time — used to make a timer waiter's
// construction-time "not in the past" check pass while its real-time Service
// duration is non-positive (so Service fails deterministically).
type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

func (c fixedClock) After(d time.Duration) <-chan time.Time {
	return time.After(d)
}

// timerAt builds a Time-triggered timer definition firing at fireAt.
func timerAt(fireAt time.Time) flow.EventDefinition {
	return events.MustTimerEventDefinition(
		goexpr.Must(
			nil,
			data.MustItemDefinition(values.NewVariable(time.Now())),
			func(_ context.Context, _ data.Source) (data.Value, error) {
				return values.NewVariable(fireAt), nil
			}),
		nil, nil)
}

// TestRegisterEventConcurrent is the regression for the RegisterEvent TOCTOU
// (audit 1.5 / FIX-003 C): N goroutines register distinct processors for the
// SAME event definition. Under the old check-then-insert split they each
// created a waiter and the inserts clobbered each other (one surviving waiter
// holding a single processor, N-1 orphaned serving goroutines). Under the
// single critical section there is exactly ONE waiter holding ALL processors.
// Run under -race.
func TestRegisterEventConcurrent(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	hub, err := New(enginert.Default())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, hub.Start(ctx))

	// a far-future timer shared by all registrations.
	eDef := timerAt(time.Now().Add(time.Hour))

	const n = 12

	procs := make([]eventproc.EventProcessor, n)
	for i := range procs {
		p := mockeventproc.NewMockEventProcessor(t)
		p.EXPECT().ID().Return(fmt.Sprintf("proc-%d", i)).Maybe()
		procs[i] = p
	}

	errCh := make(chan error, n)

	var wg sync.WaitGroup

	for i := range procs {
		wg.Go(func() {
			errCh <- hub.RegisterEvent(procs[i], eDef)
		})
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		require.NoError(t, err)
	}

	// exactly one waiter for the shared event definition...
	hub.m.RLock()
	defer hub.m.RUnlock()

	require.Len(t, hub.waiters, 1, "concurrent same-id registration -> 1 waiter")

	for _, w := range hub.waiters {
		require.Len(t, w.EventProcessors(), n,
			"the single waiter must hold every processor")
	}
}

// TestRegisterEventServiceFailure proves a waiter whose Service() fails is
// never left in the map (FIX-003 C): Service runs before the insert. The
// fixed clock makes construction accept a timer firing "now" while Service
// computes a non-positive real duration and fails.
func TestRegisterEventServiceFailure(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	// fixed clock in the real past: construction's "fireAt not before
	// clock.Now()" passes (fireAt == clock.Now()), but Service's real
	// time.Until(fireAt) is negative -> "duration is not positive".
	past := time.Now().Add(-time.Hour)
	rt := enginert.Default().WithClock(fixedClock{t: past})

	hub, err := New(rt)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, hub.Start(ctx))

	p := mockeventproc.NewMockEventProcessor(t)
	p.EXPECT().ID().Return("p").Maybe()

	err = hub.RegisterEvent(p, timerAt(past))
	require.Error(t, err, "Service must fail on a non-positive duration")

	hub.m.RLock()
	defer hub.m.RUnlock()

	require.Empty(t, hub.waiters,
		"a waiter that failed to start must not be left in the map")
}

// TestUnregisterEventFullChain proves the now-real unregistration chain
// (FIX-003 B): unregistering the only processor of a running waiter removes
// the now-empty waiter from the hub (the empty->Stop->RemoveWaiter path that
// was dead while RemoveEventProcessor was a no-op).
func TestUnregisterEventFullChain(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	hub, err := New(enginert.Default())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, hub.Start(ctx))

	p := mockeventproc.NewMockEventProcessor(t)
	p.EXPECT().ID().Return("p").Maybe()

	eDef := timerAt(time.Now().Add(time.Hour))
	require.NoError(t, hub.RegisterEvent(p, eDef))

	hub.m.RLock()
	require.Len(t, hub.waiters, 1)
	hub.m.RUnlock()

	require.NoError(t, hub.UnregisterEvent(p, eDef.ID()))

	hub.m.RLock()
	require.Empty(t, hub.waiters,
		"the last processor leaving stops and removes the waiter")
	hub.m.RUnlock()
}

// firedFacts keeps the ids of the waiters that have fired. It asks the hub at each fact, as
// a filter of the host may do.
type firedFacts struct {
	hub  *EventHub
	free []bool
	ids  []string
}

func (f *firedFacts) Report(fact observability.Fact) {
	if fact.Phase != observability.PhaseFired {
		return
	}

	free := f.hub.m.TryLock()
	if free {
		f.hub.m.Unlock()
	}

	f.free = append(f.free, free)
	f.ids = append(f.ids, fact.Details[observability.AttrWaiterID])
}

// TestWaiterFired covers the hub-owned removal contract (SRD-015 FR-1,
// ADR-006, §2.5): the EventHub is the sole remover and reaps a waiter
// only when it reports a terminal state. An empty id and an unknown waiter
// are rejected; a terminal waiter (Ended/Failed) is removed; a still-running
// one is kept.
func TestWaiterFired(t *testing.T) {
	facts := &firedFacts{}
	hub, err := New(enginert.Default().WithReporter(facts))
	require.NoError(t, err)

	facts.hub = hub

	t.Run("empty id rejected", func(t *testing.T) {
		for _, ids := range [][2]string{{"   ", "w"}, {"def", "  "}} {
			err := hub.WaiterFired(ids[0], ids[1])
			require.Error(t, err)

			var ae *errs.ApplicationError

			require.ErrorAs(t, err, &ae)
			require.True(t, ae.HasClass(errs.EmptyNotAllowed))
		}
	})

	t.Run("unknown waiter rejected", func(t *testing.T) {
		err := hub.WaiterFired("nope", "w")
		require.Error(t, err)

		var ae *errs.ApplicationError

		require.ErrorAs(t, err, &ae)
		require.True(t, ae.HasClass(errs.ObjectNotFound))
	})

	terminal := []eventproc.EventWaiterState{
		eventproc.WSEnded, eventproc.WSFailed,
	}
	for _, st := range terminal {
		t.Run("terminal "+st.String()+" removed", func(t *testing.T) {
			w := mockeventproc.NewMockEventWaiter(t)
			w.EXPECT().State().Return(st)
			// WaiterFired reports an EventFlow/Fired fact carrying the waiter id.
			w.EXPECT().ID().Return("term").Maybe()
			// WaiterFired now drops a removed waiter from the signal index; a
			// non-signal definition makes that a no-op (SRD-027 FR-6).
			w.EXPECT().EventDefinition().Return(nil)

			hub.m.Lock()
			hub.waiters["term"] = w
			hub.m.Unlock()

			require.NoError(t, hub.WaiterFired("term", "term"))

			hub.m.RLock()
			_, ok := hub.waiters["term"]
			hub.m.RUnlock()
			require.False(t, ok, "a terminal waiter must be removed")
		})
	}

	// FIX-049 T-22: a waiter that has been replaced tells of itself only
	t.Run("the waiter in its place kept", func(t *testing.T) {
		w := mockeventproc.NewMockEventWaiter(t)
		w.EXPECT().State().Return(eventproc.WSEnded).Maybe()
		w.EXPECT().ID().Return("second")

		hub.m.Lock()
		hub.waiters["replaced"] = w
		hub.m.Unlock()

		facts.ids = nil
		require.NoError(t, hub.WaiterFired("replaced", "first"))
		require.Equal(t, []string{"first"}, facts.ids, "it tells who has fired")

		hub.m.RLock()
		_, ok := hub.waiters["replaced"]
		hub.m.RUnlock()
		require.True(t, ok, "the second one hasn't reported yet")
	})

	t.Run("running waiter kept", func(t *testing.T) {
		w := mockeventproc.NewMockEventWaiter(t)
		w.EXPECT().State().Return(eventproc.WSRunned)
		w.EXPECT().ID().Return("run").Maybe() // reported on the EventFlow/Fired fact

		hub.m.Lock()
		hub.waiters["run"] = w
		hub.m.Unlock()

		require.NoError(t, hub.WaiterFired("run", "run"))

		hub.m.RLock()
		_, ok := hub.waiters["run"]
		hub.m.RUnlock()
		require.True(t, ok, "a running waiter must be kept")
	})

	require.NotEmpty(t, facts.free)
	require.NotContains(t, facts.free, false,
		"the host is told without the lock of the hub")
}

// FIX-080 T-5: registrations for one definition at the same time build one waiter, since a
// second one would end the subscription of the first.
func TestOneWaiterIsBuiltForADefinition(t *testing.T) {
	hub, err := New(enginert.Default())
	require.NoError(t, err)
	require.NoError(t, hub.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, hub.Shutdown(context.Background())) })

	def, err := events.NewTerminateEventDefinition()
	require.NoError(t, err)

	var built, asked atomic.Int32

	build := func(_ eventproc.EventHub, ep eventproc.EventProcessor,
		_ flow.EventDefinition, _ renv.EngineRuntime,
	) (eventproc.EventWaiter, error) {
		built.Add(1)

		for asked.Load() < 5 {
			time.Sleep(time.Millisecond)
		}

		time.Sleep(20 * time.Millisecond) // the others look for the waiter meanwhile

		w := newCountingWaiter(def)

		return w, w.AddEventProcessor(ep)
	}

	var wg sync.WaitGroup

	for i := range 5 {
		ep := mockeventproc.NewMockEventProcessor(t)
		ep.EXPECT().ID().Return(fmt.Sprint("ep-", i)).Maybe()

		wg.Go(func() {
			asked.Add(1)
			assert.NoError(t, hub.registerWaiter(ep, def, build))
		})
	}

	wg.Wait()
	require.EqualValues(t, 1, built.Load())
	require.Len(t, hub.waiters[def.ID()].EventProcessors(), 5)
}

// FIX-080 T-7: the hub is stopped while a registration waits for the waiter that another one
// builds. It builds none of its own then.
func TestAStoppedHubBuildsNoWaiter(t *testing.T) {
	hub, err := New(enginert.Default())
	require.NoError(t, err)
	require.NoError(t, hub.Start(context.Background()))

	def, err := events.NewTerminateEventDefinition()
	require.NoError(t, err)

	hub.m.Lock()
	hub.starting[def.ID()] = 1
	hub.m.Unlock()

	ep := mockeventproc.NewMockEventProcessor(t)
	ep.EXPECT().ID().Return("late").Maybe()

	failed := make(chan error, 1)
	go func() {
		failed <- hub.registerWaiter(ep, def, func(eventproc.EventHub,
			eventproc.EventProcessor, flow.EventDefinition, renv.EngineRuntime,
		) (eventproc.EventWaiter, error) {
			t.Error("a stopped hub builds a waiter")

			return newCountingWaiter(def), nil
		})
	}()

	time.Sleep(20 * time.Millisecond)
	require.Empty(t, failed)
	require.NoError(t, hub.Shutdown(context.Background()))

	// the other one still builds
	select {
	case err := <-failed:
		require.ErrorContains(t, err, "shut down")
	case <-time.After(5 * time.Second):
		t.Fatal("the registration still waits")
	}
}
