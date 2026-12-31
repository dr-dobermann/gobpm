package eventhub

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// firedCount is a processor that counts its events. leave is called with each of them.
type firedCount struct {
	leave func()
	err   error
	id    string
	n     atomic.Int32
}

func (c *firedCount) ID() string { return c.id }

func (c *firedCount) ProcessEvent(context.Context, flow.EventDefinition) error {
	if c.leave != nil {
		c.leave()
	}

	c.n.Add(1)

	return c.err
}

func literal[T any](v T) data.FormalExpression {
	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(v)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(v), nil
		})
}

// timerHub is a hub with a clock of the test and a timer that fires n times, an hour apart.
func timerHub(t *testing.T, n int) (*EventHub, *clocktest.Clock, flow.EventDefinition) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	clk := clocktest.New(time.Now())
	hub, err := New(enginert.Default().WithClock(clk))
	require.NoError(t, err)
	require.NoError(t, hub.Start(t.Context()))

	return hub, clk, events.MustTimerEventDefinition(nil, literal(n), literal(time.Hour))
}

// hasFired waits until p has got n events, and checks that it gets no more.
func hasFired(t *testing.T, p *firedCount, n int32) {
	t.Helper()

	require.Eventually(t, func() bool { return p.n.Load() == n },
		5*time.Second, time.Millisecond, "%s gets %d events", p.id, n)
	require.Never(t, func() bool { return p.n.Load() > n },
		20*time.Millisecond, time.Millisecond, "%s gets no more events", p.id)
}

func waitersOf(hub *EventHub) (waiters, keys int) {
	hub.m.RLock()
	defer hub.m.RUnlock()

	return len(hub.waiters), len(hub.timerKeys)
}

// FIX-095 T-1, T-3: each subscriber of a timer waits its own duration, and the end of one
// doesn't touch the other.
func TestEachTimerIsItsOwn(t *testing.T) {
	hub, clk, def := timerHub(t, 1)
	first, second := &firedCount{id: "first"}, &firedCount{id: "second"}

	require.NoError(t, hub.RegisterEvent(first, def))
	clk.Advance(40 * time.Minute)
	require.NoError(t, hub.RegisterEvent(second, def))
	require.NoError(t, hub.RegisterEvent(second, def), "a second time changes nothing")

	clk.Advance(20 * time.Minute)
	hasFired(t, first, 1)
	hasFired(t, second, 0)

	clk.Advance(40 * time.Minute)
	hasFired(t, second, 1)
	require.Eventually(t, func() bool {
		w, k := waitersOf(hub)

		return w == 0 && k == 0
	}, 5*time.Second, time.Millisecond, "both have gone")
}

// FIX-095 T-2: each subscriber of a repeating timer gets all its cycles.
func TestEachTimerHasItsCycles(t *testing.T) {
	hub, clk, def := timerHub(t, 3)
	first, second := &firedCount{id: "first"}, &firedCount{id: "second"}

	require.NoError(t, hub.RegisterEvent(first, def))
	clk.Advance(time.Hour)
	hasFired(t, first, 1)
	require.NoError(t, hub.RegisterEvent(second, def))

	// The next wait is set after the delivery, so the clock moves in small steps.
	require.Eventually(t, func() bool {
		clk.Advance(5 * time.Minute)

		return first.n.Load() == 3 && second.n.Load() == 3
	}, 5*time.Second, time.Millisecond)
	clk.Advance(3 * time.Hour)
	hasFired(t, first, 3)
	hasFired(t, second, 3)
}

// FIX-095 T-3: a subscriber leaves alone, also on its event.
func TestALeavingTimerIsAlone(t *testing.T) {
	hub, clk, def := timerHub(t, 1)
	seen := &seenByHost{}
	hub.rt = enginert.Default().WithClock(clk).WithReporter(seen).
		WithLogger(slog.New(seen))

	gone, last, stays := &firedCount{id: "gone"}, &firedCount{id: "last"},
		&firedCount{id: "stays"}
	last.leave = func() {
		// it waits for the event again at once
		last.leave = nil

		if err := errors.Join(hub.UnregisterEvent(last, def.ID()),
			hub.RegisterEvent(last, def)); err != nil {
			t.Error(err)
		}
	}

	require.NoError(t, hub.RegisterEvent(gone, def))
	require.NoError(t, hub.RegisterEvent(last, def))
	clk.Advance(time.Minute)
	require.NoError(t, hub.RegisterEvent(stays, def))
	require.NoError(t, hub.UnregisterEvent(gone, def.ID()))
	require.Error(t, hub.UnregisterEvent(gone, def.ID()))

	clk.Advance(59 * time.Minute)
	hasFired(t, last, 1)

	clk.Advance(time.Minute)
	hasFired(t, stays, 1)
	hasFired(t, last, 1)
	hasFired(t, gone, 0)

	clk.Advance(time.Hour)
	hasFired(t, last, 2)
	require.Eventually(t, func() bool { return seen.fired.Load() == 3 },
		5*time.Second, time.Millisecond, "each of the three events is a fact")
	require.Zero(t, seen.errors.Load())
}

// seenByHost counts the facts Fired and the errors in the log.
type seenByHost struct {
	slog.Handler
	fired, errors atomic.Int32
}

func (s *seenByHost) Report(f observability.Fact) {
	if f.Phase == observability.PhaseFired {
		s.fired.Add(1)
	}
}

func (s *seenByHost) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		s.errors.Add(1)
	}

	return nil
}

func (*seenByHost) Enabled(context.Context, slog.Level) bool { return true }

// A timer whose processor fails has ended, and the hub forgets it.
func TestAFailedTimerIsForgotten(t *testing.T) {
	hub, clk, def := timerHub(t, 3)
	p := &firedCount{id: "p", err: errors.New("no")}

	require.NoError(t, hub.RegisterEvent(p, def))
	clk.Advance(time.Hour)
	require.Eventually(t, func() bool {
		w, k := waitersOf(hub)

		return w == 0 && k == 0
	}, 5*time.Second, time.Millisecond)
	hasFired(t, p, 1)
}

// FIX-095 T-7: a timer that is stopped at the moment when it comes delivers nothing.
func TestAStoppedTimerIsSilent(t *testing.T) {
	for range 100 {
		hub, clk, def := timerHub(t, 1)
		p := &firedCount{id: "p"}

		require.NoError(t, hub.RegisterEvent(p, def))

		hub.m.RLock()
		w := hub.waiters[waiterKey(def, p)]
		hub.m.RUnlock()

		// its goroutine finds both the stop and the event
		require.NoError(t, w.Stop())
		clk.Advance(time.Hour)
		<-w.Done()
		require.Zero(t, p.n.Load())
	}
}

// Registrations of one timer at the same time get a waiter each. Run under -race.
func TestTimersRegisterTogether(t *testing.T) {
	const n = 12

	hub, clk, def := timerHub(t, 1)
	procs := make([]*firedCount, n)

	var wg sync.WaitGroup

	for i := range procs {
		procs[i] = &firedCount{id: string(rune('a' + i))}

		// each twice, as a lost race for one place would do it
		for range 2 {
			wg.Go(func() {
				if err := hub.RegisterEvent(procs[i], def); err != nil {
					t.Error(err)
				}
			})
		}
	}

	wg.Wait()

	w, k := waitersOf(hub)
	require.Equal(t, n, w)
	require.Equal(t, n, k)

	clk.Advance(time.Hour)

	for _, p := range procs {
		hasFired(t, p, 1)
	}
}

// A timer that has ended takes nobody any more, so its processor gets a new one.
func TestAnEndedTimerIsReplaced(t *testing.T) {
	hub, clk, def := timerHub(t, 1)
	p := &firedCount{id: "p"}

	require.NoError(t, hub.RegisterEvent(p, def))

	hub.m.RLock()
	w := hub.waiters[waiterKey(def, p)]
	hub.m.RUnlock()

	// the hub gets no report while its lock is held
	hub.m.Lock()
	clk.Advance(time.Hour)
	require.Eventually(t, func() bool { return w.State() == eventproc.WSEnded },
		5*time.Second, time.Millisecond)
	require.ErrorIs(t, w.AddEventProcessor(p), eventproc.ErrWaiterOver)
	hub.m.Unlock()

	require.NoError(t, hub.RegisterEvent(p, def))
	clk.Advance(time.Hour)
	hasFired(t, p, 2)
}
