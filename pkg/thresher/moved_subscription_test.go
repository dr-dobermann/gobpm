package thresher_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// movingBroker counts how often a message has been published. As plain it doesn't offer
// messaging.WaitSubscriber.
type movingBroker struct {
	*membroker.Broker
	published atomic.Int32
}

func (b *movingBroker) Publish(ctx context.Context, e messaging.Envelope) error {
	b.published.Add(1)

	return b.Broker.Publish(ctx, e)
}

type plainBroker struct{ messaging.MessageBroker }

// receivesOrTimes builds a process that waits for the message "mv-msg" and goes into a
// lane at each full hour without giving that wait up.
func receivesOrTimes(t *testing.T, lane *atomic.Int32) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	recv, err := activities.NewReceiveTask("recv", bpmncommon.MustMessage("mv-msg",
		data.MustItemDefinition(values.NewVariable(""), foundation.WithID("mv-in"))),
		activities.WithoutParams(), foundation.WithID("mv-recv"))
	require.NoError(t, err)

	return guarded(t, "mv", recv,
		timerAt(t, dehydrationEpoch.Add(time.Hour)), false, lane, nil)
}

// movedBed is an instance that engine A has started and engine B has taken over. Both
// have it out of memory.
type movedBed struct {
	repo       repository.Repository
	a, b       *thresher.Thresher
	clkA, clkB *clocktest.Clock
	h          *thresher.InstanceHandle
	lane       *atomic.Int32
}

func takenOver(t *testing.T, broker messaging.MessageBroker) *movedBed {
	t.Helper()

	m := &movedBed{
		repo: memrepo.New(), lane: &atomic.Int32{},
		clkA: clocktest.New(dehydrationEpoch), clkB: clocktest.New(dehydrationEpoch),
	}

	var err error

	m.a, _ = waitEngine(t, "engine-a", m.repo, m.clkA, broker, &annCollector{},
		receivesOrTimes(t, m.lane))
	m.h, err = m.a.StartLatest("mv")
	require.NoError(t, err)
	settledOut(t, m.h)
	require.Equal(t, 1, thresher.HeldSubscriptions(m.a))

	before := m.free(t, -1)
	m.b, _ = waitEngine(t, "engine-b", m.repo, m.clkB, broker, &annCollector{},
		receivesOrTimes(t, m.lane))
	m.free(t, before)
	require.Eventually(t, func() bool { return thresher.HeldSubscriptions(m.b) == 1 },
		5*time.Second, time.Millisecond)

	return m
}

// free waits until no engine has the instance and it has been claimed more than before
// times. It returns the number of the last claim.
func (m *movedBed) free(t *testing.T, before int64) (claims int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		rec, ok, err := m.repo.Load(context.Background(), m.h.ID())

		claims = rec.Lease.Incarnation

		return err == nil && ok && rec.Lease.Owner == "" && claims > before
	}, 5*time.Second, time.Millisecond)

	return claims
}

func (m *movedBed) finished(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		rec, ok, err := m.repo.Load(context.Background(), m.h.ID())

		return err == nil && ok && rec.Status == repository.StatusCompleted
	}, 5*time.Second, time.Millisecond)
}

// FIX-080 T-1: the subscription moves with the instance, so its message goes to the engine
// that has it now, without a detour.
func TestASubscriptionMovesWithItsInstance(t *testing.T) {
	broker := &movingBroker{Broker: membroker.New()}
	m := takenOver(t, broker)

	require.Eventually(t, func() bool { return thresher.HeldSubscriptions(m.a) == 0 },
		5*time.Second, time.Millisecond, "the first engine forgets the wait")

	publish(t, broker, "mv-msg", "x")
	m.finished(t)
	require.EqualValues(t, 1, broker.published.Load(), "nobody has returned it")
	require.Equal(t, thresher.StateDehydrated, m.h.State(), "the first engine isn't asked")
}

// FIX-080 T-2: the instance returns to the first engine, by a timer that this one has kept.
// Its subscription comes back too.
func TestASubscriptionReturnsWithItsInstance(t *testing.T) {
	for _, moves := range []bool{true, false} {
		t.Run(fmt.Sprint("the broker moves subscriptions: ", moves), func(t *testing.T) {
			var (
				moving                         = &movingBroker{Broker: membroker.New()}
				broker messaging.MessageBroker = moving
			)

			if !moves {
				broker = plainBroker{moving}
			}

			m := takenOver(t, broker)

			m.clkA.Advance(2 * time.Hour)
			running(t, m.lane, 1)
			settledOut(t, m.h)
			require.Eventually(t, func() bool {
				return thresher.HeldSubscriptions(m.a) == 1
			}, 5*time.Second, time.Millisecond)

			if moves {
				require.Eventually(t, func() bool {
					return thresher.HeldSubscriptions(m.b) == 0
				}, 5*time.Second, time.Millisecond, "the second engine forgets the wait")
			}

			publish(t, broker, "mv-msg", "x")
			m.finished(t)
			require.EqualValues(t, 1, m.lane.Load())

			if moves {
				require.EqualValues(t, 1, moving.published.Load(), "nobody has returned it")
			}
		})
	}
}

// FIX-080 T-3: the message comes while the instance moves. It is served.
func TestAMessageDuringAMoveIsServed(t *testing.T) {
	for range 20 {
		broker := &movingBroker{Broker: membroker.New()}
		m := &movedBed{repo: memrepo.New(), lane: &atomic.Int32{}}
		clk := clocktest.New(dehydrationEpoch)

		m.a, _ = waitEngine(t, "engine-a", m.repo, clk, broker, &annCollector{},
			receivesOrTimes(t, m.lane))

		var err error

		m.h, err = m.a.StartLatest("mv")
		require.NoError(t, err)
		settledOut(t, m.h)

		var wg sync.WaitGroup

		wg.Go(func() { publish(t, broker, "mv-msg", "x") })
		m.b, _ = waitEngine(t, "engine-b", m.repo, clk, broker, &annCollector{},
			receivesOrTimes(t, m.lane))
		wg.Wait()
		m.finished(t)
	}
}
