package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// subscriber waits for the messages of a claim case, as another engine does.
func subscriber(t *testing.T, b messaging.MessageBroker) messaging.Subscription {
	t.Helper()

	sub, err := b.Subscribe(context.Background(), "cl-msg")
	require.NoError(t, err)

	return sub
}

// getsOne checks that the subscriber gets the message, and gets it once.
func getsOne(t *testing.T, sub messaging.Subscription) {
	t.Helper()

	select {
	case env := <-sub.C():
		require.Equal(t, messaging.Envelope{Name: "cl-msg", Payload: "x"}, env)
	case <-time.After(5 * time.Second):
		t.Fatal("the message is lost")
	}

	require.Never(t, func() bool { return len(sub.C()) > 0 },
		50*time.Millisecond, 5*time.Millisecond)
}

// keptByBroker checks that the message of the case waits for a new subscriber.
func (b *claimBed) keptByBroker(t *testing.T) {
	t.Helper()

	sub := subscriber(t, b.broker)
	getsOne(t, sub)
	require.NoError(t, sub.Unsubscribe())
}

// FIX-048 T-1, T-2, T-3: engines that have had an instance get the message that the
// owner waits for. It reaches the owner, and only once.
func TestAMessageReachesTheOwner(t *testing.T) {
	c := claimCases()["message"]

	for name, tc := range map[string]struct {
		engines int
		late    bool
	}{
		"the owner is subscribed":         {engines: 1},
		"the owner subscribes later":      {engines: 1, late: true},
		"two engines were subscribed too": {engines: 2},
	} {
		t.Run(name, func(t *testing.T) {
			broker := membroker.New()
			beds := make([]*claimBed, tc.engines)

			for i := range beds {
				beds[i] = c.bedAt(t, broker)
				beds[i].change(t, owned("engine-9"))
			}

			var owner messaging.Subscription
			if !tc.late {
				owner = subscriber(t, broker)
			}

			require.NoError(t, c.raise(t, beds[0]))

			for _, b := range beds {
				require.Eventually(t, func() bool {
					return thresher.HeldWaits(b.th) == 0
				}, 5*time.Second, time.Millisecond, "the wait is given up")
			}

			if tc.late {
				owner = subscriber(t, broker)
			}

			getsOne(t, owner)

			for _, b := range beds {
				b.neverFails(t)
				require.Equal(t, thresher.StateDehydrated, b.h.State())
			}
		})
	}
}

// Only the wait that got the message is given up: the others find out by themselves.
func TestTheOtherWaitsOfTheInstanceStay(t *testing.T) {
	c := claimCase{
		build: func(t *testing.T, lane *atomic.Int32) *process.Process {
			other, err := events.NewIntermediateCatchEvent("other",
				msgDef(t, "cl-other"), foundation.WithID("cl-two-other"))
			require.NoError(t, err)

			return guarded(t, "cl-two", humanNode(t, "cl-two-task").(flow.ActivityNode),
				msgDef(t, "cl-msg"), true, lane, other)
		},
		raise: claimCases()["message"].raise,
	}
	b := c.bed(t)
	require.Equal(t, 2, thresher.HeldSubscriptions(b.th))

	b.change(t, owned("engine-9"))
	require.NoError(t, b.raised(t, c))
	b.keptByBroker(t)
	require.Equal(t, 1, thresher.HeldSubscriptions(b.th))
}

// The instance comes back while the engine still handles the refusal: the wait stays held,
// and the message is for this engine.
func TestAWaitThatIsHeldAgainDuringARefusalStays(t *testing.T) {
	c := claimCases()["message"]
	b := c.bed(t)
	b.change(t, owned("engine-9"))

	comeBack := func() {
		b.change(t, func(r *repository.InstanceRecord) {
			r.Lease = repository.Lease{Incarnation: r.Lease.Incarnation}
		})
		require.NoError(t, thresher.HoldAgain(b.th))
	}
	b.repo.onRead.Store(&comeBack)

	require.NoError(t, c.raise(t, b))
	b.done(t, "message")
}

// stopStore stops the engine at the next access to the store: before a reading, which
// fails then or not, or after a save.
type stopStore struct {
	repository.Repository
	stop      atomic.Pointer[context.CancelFunc]
	fails     bool
	afterSave bool
}

func (s *stopStore) Load(
	ctx context.Context, id string,
) (repository.InstanceRecord, bool, error) {
	if stop := s.stop.Load(); stop != nil && !s.afterSave {
		(*stop)()

		if s.fails {
			return repository.InstanceRecord{}, false, context.Canceled
		}
	}

	return s.Repository.Load(ctx, id)
}

func (s *stopStore) Save(ctx context.Context, rec repository.InstanceRecord) error {
	err := s.Repository.Save(ctx, rec)

	if stop := s.stop.Load(); stop != nil {
		(*stop)()
	}

	return err
}

// FIX-048 T-21: the engine stops while the message wakes the instance. Another engine
// can still take the message and the instance, whether the store notices the stop or not.
func TestAMessageInHandAtTheStopIsReturned(t *testing.T) {
	for name, repo := range map[string]*stopStore{
		"the store fails":    {fails: true},
		"the store goes on":  {},
		"the claim has come": {afterSave: true},
	} {
		t.Run(name, func(t *testing.T) {
			repo.Repository = memrepo.New()
			broker := membroker.New()
			p := claimCases()["message"].build(t, &atomic.Int32{})
			th, stop := waitEngine(t, "engine-1", repo,
				clocktest.New(dehydrationEpoch), broker, &annCollector{}, p)

			fw := &factWatch{}
			sub := th.Observe(fw)
			t.Cleanup(sub.Cancel)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
				5*time.Second, time.Millisecond)

			repo.stop.Store(&stop)
			require.NoError(t, broker.Publish(context.Background(),
				messaging.Envelope{Name: "cl-msg", Payload: "x"}))
			getsOne(t, subscriber(t, broker))

			rec, _, err := repo.Repository.Load(context.Background(), h.ID())
			require.NoError(t, err)
			require.Equal(t, repository.StatusActive, rec.Status)
			require.Empty(t, rec.Lease.Owner, "another engine may take it")
			require.False(t, fw.saw(observability.KindInstanceState,
				observability.PhaseFailed), "a stop is no failure")
		})
	}
}

// FIX-048 T-4: an engine that has had the instance gets the message for a boundary first.
// The boundary fires once, on the engine that has the instance.
func TestABoundaryFiresOnceOnTheOwner(t *testing.T) {
	var lanes [2]atomic.Int32

	repo, broker := memrepo.New(), membroker.New()
	build := func(lane *atomic.Int32) *process.Process {
		return guarded(t, "cl-own", humanNode(t, "cl-own-task").(flow.ActivityNode),
			msgDef(t, "cl-msg"), false, lane, nil)
	}

	p := build(&lanes[0])
	first, _ := waitEngine(t, "engine-1", repo, clocktest.New(dehydrationEpoch),
		broker, &annCollector{}, p)
	h, err := first.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
		5*time.Second, time.Millisecond)

	second, _ := waitEngine(t, "engine-2", repo, clocktest.New(dehydrationEpoch),
		broker, &annCollector{}, build(&lanes[1]))
	require.Eventually(t, func() bool {
		own, ok := second.Instance(h.ID())

		return ok && thresher.LoopEnded(own)
	}, 5*time.Second, time.Millisecond)

	wake, release := thresher.HoldWakeLatch(second, h.ID())
	require.NoError(t, wake()) // and it stays in memory there
	release()

	require.NoError(t, broker.Publish(context.Background(),
		messaging.Envelope{Name: "cl-msg", Payload: "x"}))
	require.Eventually(t, func() bool {
		return lanes[1].Load() == 1 && thresher.HeldSubscriptions(first) == 0
	}, 5*time.Second, time.Millisecond)
	require.Never(t, func() bool { return lanes[0].Load()+lanes[1].Load() != 1 },
		50*time.Millisecond, 5*time.Millisecond)
}

// Two engines are subscribed for one non-interrupting boundary, since their broker can't
// move a subscription. Every message fires it once, whoever wakes the instance.
func TestEachMessageFiresABoundaryOnceInAGroup(t *testing.T) {
	const messages = 5

	var lane atomic.Int32

	repo, broker := memrepo.New(), plainBroker{membroker.New()}
	clk := clocktest.New(dehydrationEpoch)
	build := func() *process.Process {
		return guarded(t, "cl-grp", humanNode(t, "cl-grp-task").(flow.ActivityNode),
			msgDef(t, "cl-msg"), false, &lane, nil)
	}

	p := build()
	first, _ := waitEngine(t, "engine-1", repo, clk, broker, &annCollector{}, p)
	h, err := first.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
		5*time.Second, time.Millisecond)

	second, _ := waitEngine(t, "engine-2", repo, clk, broker, &annCollector{}, build())
	require.Eventually(t, func() bool {
		return thresher.HeldSubscriptions(second) == 1
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, 1, thresher.HeldSubscriptions(first))

	for n := int32(1); n <= messages; n++ {
		require.NoError(t, broker.Publish(context.Background(),
			messaging.Envelope{Name: "cl-msg", Payload: "x"}))
		require.Eventually(t, func() bool { return lane.Load() == n },
			5*time.Second, time.Millisecond)
	}

	require.Never(t, func() bool { return lane.Load() != messages },
		50*time.Millisecond, 5*time.Millisecond)
}

// FIX-048 T-4, T-10: an engine gives up the wait of a non-interrupting boundary and
// holds it again when the instance comes back. Then each message fires it once.
func TestAnInstanceThatComesBackHoldsItsWaitsAgain(t *testing.T) {
	c := claimCase{
		build: func(t *testing.T, lane *atomic.Int32) *process.Process {
			tick, err := events.NewIntermediateCatchEvent("tick",
				timerAt(t, dehydrationEpoch.Add(2*time.Hour)),
				foundation.WithID("cl-back-tick"))
			require.NoError(t, err)

			return guarded(t, "cl-back", humanNode(t, "cl-back-task").(flow.ActivityNode),
				msgDef(t, "cl-msg"), false, lane, tick)
		},
		raise: claimCases()["message"].raise,
	}
	b := c.bed(t)
	held := thresher.HeldSubscriptions(b.th)
	require.Equal(t, 1, held)

	b.change(t, owned("engine-9"))
	require.NoError(t, b.raised(t, c))
	require.Eventually(t, func() bool {
		return thresher.HeldSubscriptions(b.th) == 0
	}, 5*time.Second, time.Millisecond)
	b.keptByBroker(t)
	b.neverFails(t)

	b.change(t, func(r *repository.InstanceRecord) {
		r.Lease = repository.Lease{Incarnation: r.Lease.Incarnation}
	})
	b.clk.Advance(3 * time.Hour) // the timer beside it wakes the instance
	require.Eventually(t, func() bool {
		return thresher.HeldSubscriptions(b.th) == held
	}, 5*time.Second, time.Millisecond)

	for fired := int32(1); fired <= 2; fired++ {
		require.NoError(t, c.raise(t, b))
		require.Eventually(t, func() bool { return b.lane.Load() == fired },
			5*time.Second, time.Millisecond)
	}
}
