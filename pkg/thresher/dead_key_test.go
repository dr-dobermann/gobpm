package thresher_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// refusingBroker refuses the next subscriptions.
type refusingBroker struct {
	messaging.MessageBroker

	refused func()       // runs in each refusal
	adding  func() error // answers for the broker when a key is added
	next    atomic.Int32
}

type refusingSub struct {
	messaging.Subscription

	b *refusingBroker
}

func (s refusingSub) AddKey(key string) error {
	if s.b.adding != nil {
		return s.b.adding()
	}

	return s.Subscription.AddKey(key)
}

func (b *refusingBroker) Subscribe(
	ctx context.Context, name string, keys ...string,
) (messaging.Subscription, error) {
	if b.next.Add(-1) >= 0 {
		if b.refused != nil {
			b.refused()
		}

		return nil, errors.New("the broker refuses")
	}

	s, err := b.MessageBroker.Subscribe(ctx, name, keys...)
	if err != nil {
		return nil, err
	}

	return refusingSub{Subscription: s, b: b}, nil
}

// waitForEach are the two activities that wait for a message of each item.
var waitForEach = map[string]func(
	t *testing.T, key string, got chan<- string, items []string,
) *process.Process{
	"Receive Task": func(
		t *testing.T, key string, got chan<- string, items []string,
	) *process.Process {
		return receiveEach(t, key, got, items)
	},
	"Sub-Process": func(
		t *testing.T, key string, got chan<- string, items []string,
	) *process.Process {
		return iterCorrOver(t, key, got, true, items)
	},
}

// eachWay runs a test for both activities, with a repository and without one.
func eachWay(t *testing.T, test func(
	t *testing.T, key string, repo repository.Repository,
	build func(key string, got chan<- string, items ...string) *process.Process,
)) {
	t.Helper()

	for name, wait := range waitForEach {
		for i, stored := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " stored=", stored), func(t *testing.T) {
				var repo repository.Repository
				if stored {
					repo = memrepo.New()
				}

				test(t, fmt.Sprintf("dk%d", i), repo, func(
					key string, got chan<- string, items ...string,
				) *process.Process {
					return wait(t, key, got, items)
				})
			})
		}
	}
}

// FIX-063 T-11: an iteration that has got its message takes no other one: the next message
// with its key goes to an instance that waits for it.
func TestAServedIterationLeavesItsKeyToOthers(t *testing.T) {
	eachWay(t, func(t *testing.T, key string, repo repository.Repository,
		build func(string, chan<- string, ...string) *process.Process,
	) {
		broker := membroker.New()
		got, gotNext := make(chan string, 4), make(chan string, 4)
		p, next := build(key, got, "a", "b", "c"), build(key+"-next", gotNext, "a")
		th := receiveEngine(t, broker, repo, p, next)

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)
		waitsAt(t, h)
		confirm(t, broker, "a", "a")
		time.Sleep(100 * time.Millisecond) // the key leaves after the delivery

		other, err := th.StartLatest(next.ID())
		require.NoError(t, err)
		waitsAt(t, other)
		confirm(t, broker, "a", "a")
		completes(t, other)

		confirm(t, broker, "b", "b")
		confirm(t, broker, "c", "c")
		completes(t, h)
	})
}

// FIX-063 T-12: a key stays as long as one iteration waits by it.
func TestAKeyStaysWithTheSecondIteration(t *testing.T) {
	eachWay(t, func(t *testing.T, key string, repo repository.Repository,
		build func(string, chan<- string, ...string) *process.Process,
	) {
		broker, got := membroker.New(), make(chan string, 4)
		p := build(key, got, "a#0", "b", "a#1")
		h, err := receiveEngine(t, broker, repo, p).StartLatest(p.ID())
		require.NoError(t, err)
		waitsAt(t, h)

		for _, k := range []string{"a", "b", "a"} {
			confirm(t, broker, k, k)
			time.Sleep(50 * time.Millisecond)
		}

		completes(t, h)
	})
}

// FIX-063 T-14: if the broker refuses the subscription without the key of a served
// iteration, the others can't wait any more, and that is an incident.
func TestALostSubscriptionIsAnIncident(t *testing.T) {
	eachWay(t, func(t *testing.T, key string, repo repository.Repository,
		build func(string, chan<- string, ...string) *process.Process,
	) {
		broker := &refusingBroker{MessageBroker: membroker.New()}
		p := build(key, make(chan string, 4), "a", "b")
		h, err := receiveEngine(t, broker, repo, p).StartLatest(p.ID())
		require.NoError(t, err)
		waitsAt(t, h)

		broker.next.Store(100)
		confirm(t, broker, "a", "a")

		require.Eventually(t, func() bool { return len(h.Incidents()) == 1 },
			5*time.Second, 5*time.Millisecond)
		require.Contains(t, h.Incidents()[0].Cause, "the broker refuses")
	})
}

// FIX-063 T-14: an instance that has left memory comes back and subscribes anew. If the
// broker refuses that too, the wake has failed, as with every other trigger.
func TestAReleasedInstanceSubscribesAnew(t *testing.T) {
	for _, refusals := range []int32{1, 100} {
		t.Run(fmt.Sprint("refusals ", refusals), func(t *testing.T) {
			broker := &refusingBroker{MessageBroker: membroker.New()}
			got, repo := make(chan string, 2), memrepo.New()
			p := iterCorrOver(t, "anew", got, true, []string{"a"},
				activities.WithSequential())
			th := receiveEngine(t, broker, repo, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			settledOut(t, h)

			facts := &factWatch{}
			defer th.Observe(facts).Cancel()

			id, undo := thresher.Rekey(th, "z")
			// the hold is the same as the one that the instance makes again
			broker.refused = undo

			broker.next.Store(refusals)
			require.NoError(t, th.RefreshEventKeys(id))

			if refusals > 1 {
				require.Eventually(t, func() bool {
					return facts.saw(observability.KindInstanceState, observability.PhaseFailed)
				}, 5*time.Second, 5*time.Millisecond)
				require.Equal(t, thresher.StateDehydrated, h.State())

				return
			}

			require.Eventually(t, func() bool {
				keys := thresher.HeldKeys(th)

				return len(keys) == 1 && keys[0][0] == "a"
			}, 5*time.Second, 5*time.Millisecond)
			confirm(t, broker, "a", "a")
			served(t, got, "a=a")
			completes(t, h)
		})
	}
}

// FIX-063 T-14: a rebuilt instance that has found its hold hears that it is lost, also when
// the engine doesn't know the instance yet.
func TestAWaitLostDuringAWake(t *testing.T) {
	p := iterCorrOver(t, "mid", make(chan string, 2), true, []string{"a"},
		activities.WithSequential())
	th := receiveEngine(t, membroker.New(), memrepo.New(), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	told := make(chan struct{})

	require.NoError(t, thresher.WakeAround(th, h.ID(), func() {
		hold := thresher.Holds(th)[0]

		go func() {
			defer close(told)
			hold.WaitLost(nil, errors.New("the broker refuses"))
		}()

		require.Eventually(t, func() bool { return thresher.HeldSubscriptions(th) == 0 },
			5*time.Second, time.Millisecond)
		time.Sleep(20 * time.Millisecond) // it looks for the instance
	}))

	<-told

	// the instance hears it in memory, or it has left memory again and subscribes anew
	require.Eventually(t, func() bool {
		return len(h.Incidents()) == 1 || thresher.HeldSubscriptions(th) == 1
	}, 5*time.Second, 5*time.Millisecond)
}

// FIX-063 T-14: a rebuilt instance doesn't rely on a hold whose subscription is lost
// already.
func TestAWakeReplacesADeafHold(t *testing.T) {
	broker := membroker.New()
	p := iterCorrOver(t, "deaf", make(chan string, 2), true, []string{"a"},
		activities.WithSequential())
	th := receiveEngine(t, broker, memrepo.New(), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	old := thresher.Holds(th)[0]
	require.NoError(t, thresher.Deafen(th))
	require.NoError(t, thresher.WakeAround(th, h.ID(), func() {}))
	require.NotSame(t, old, thresher.Holds(th)[0])
	settledOut(t, h)

	// the news of the old one comes when the instance has left memory again
	facts := &factWatch{}
	defer th.Observe(facts).Cancel()

	require.NoError(t, thresher.TellLate(th, h.ID(), errors.New("the broker refuses")))
	require.False(t, facts.saw(observability.KindInstanceState, observability.PhaseHydrated))

	confirm(t, broker, "a", "a")
	completes(t, h)
}

// If the broker refuses the new subscription too, the deaf hold doesn't come back.
func TestADeafHoldDoesNotComeBack(t *testing.T) {
	broker := &refusingBroker{MessageBroker: membroker.New()}
	p := iterCorrOver(t, "deaf-twice", make(chan string, 2), true, []string{"a"},
		activities.WithSequential())
	th := receiveEngine(t, broker, memrepo.New(), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	kept := thresher.Holds(th)[0]
	require.NoError(t, thresher.HoldAgain(th))
	require.Same(t, kept, thresher.Holds(th)[0], "a hold that listens stays")

	require.NoError(t, thresher.Deafen(th))
	broker.next.Store(1)
	require.ErrorContains(t, thresher.HoldAgain(th), "the broker refuses")
	require.Zero(t, thresher.HeldSubscriptions(th))
}

// Nor does one that loses its subscription while the broker refuses the new one.
func TestAHoldLostDuringItsReplacementDoesNotComeBack(t *testing.T) {
	broker := &refusingBroker{MessageBroker: membroker.New()}
	p := iterCorrOver(t, "lost-meanwhile", make(chan string, 2), true, []string{"a"},
		activities.WithSequential())
	th := receiveEngine(t, broker, memrepo.New(), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	old := thresher.Holds(th)[0]
	broker.adding = func() error {
		old.WaitLost(nil, errors.New("the broker fails"))

		return errors.New("the broker refuses")
	}
	require.ErrorContains(t, thresher.HoldFor(th, "z"), "the broker refuses")
	require.Zero(t, thresher.HeldSubscriptions(th))
}

// FIX-063 T-14: one refusal costs an instance all its waits for the message. It subscribes
// anew once, for all of them, and the news of the second wait changes nothing any more.
func TestAReleasedInstanceWithTwoWaitsSubscribesAnew(t *testing.T) {
	for range 10 {
		broker := &refusingBroker{MessageBroker: membroker.New()}
		got := make(chan string, 2)
		p := iterCorrOver(t, "two-anew", got, true, []string{"a", "b"})
		th := receiveEngine(t, broker, memrepo.New(), p)

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)
		settledOut(t, h)
		require.Len(t, thresher.HeldKeys(th), 2)

		facts := &factWatch{}
		cancel := th.Observe(facts).Cancel

		id, undo := thresher.Rekey(th, "z")
		broker.refused = undo
		broker.next.Store(1)
		require.NoError(t, th.RefreshEventKeys(id))

		require.Eventually(t, func() bool {
			keys := thresher.HeldKeys(th)

			return len(keys) == 2 && keys[0][0] != "z" && keys[1][0] != "z" &&
				facts.saw(observability.KindInstanceState, observability.PhaseHydrated)
		}, 5*time.Second, time.Millisecond)
		settledOut(t, h)

		confirm(t, broker, "a", "a")
		confirm(t, broker, "b", "b")
		completes(t, h)
		require.Empty(t, h.Incidents())
		require.False(t,
			facts.saw(observability.KindInstanceState, observability.PhaseFailed))
		cancel()
	}
}

// The holds of an instance learn the keys of its conversation, and only they.
func TestAHoldLearnsTheKeysOfTheConversation(t *testing.T) {
	p := iterCorrOver(t, "learn", make(chan string, 2), true, []string{"a"},
		activities.WithSequential())
	th := receiveEngine(t, membroker.New(), memrepo.New(), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	for _, id := range []string{h.ID(), h.ID(), "another"} {
		th.ExtendHolds(id, "ORD-"+id)
	}

	require.Equal(t, [][]string{{"a", "ORD-" + h.ID()}}, thresher.HeldKeys(th))
	require.Error(t, th.RefreshEventKeys(" "))
	require.NoError(t, th.RefreshEventKeys("unknown"))
}

// FIX-063 T-14: a boundary event whose message the engine holds can lose its wait too, and
// the instance fails.
func TestALostHoldOfABoundaryEvent(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	begun, end := make(chan struct{}), make(chan struct{})
	defer close(end)

	op, err := gooper.New("lb-op", func(ctx context.Context, _ service.DataReader,
		_ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		close(begun)

		select {
		case <-end:
		case <-ctx.Done():
		}

		return nil, nil
	})
	require.NoError(t, err)

	work, err := activities.NewServiceTask("work", op, activities.WithoutParams(),
		foundation.WithID("lb-work"))
	require.NoError(t, err)

	p := iterCorrAround(t, "lb", []string{"a"}, work)
	bnd, err := events.NewBoundaryEvent("stop", work, events.MustMessageEventDefinition(
		bpmncommon.MustMessage("stop", data.MustItemDefinition(values.NewVariable(""))),
		nil), true, foundation.WithID("lb-stop"))
	require.NoError(t, err)
	over, err := events.NewEndEvent("over", foundation.WithID("lb-over"))
	require.NoError(t, err)
	require.NoError(t, p.Add(bnd))
	require.NoError(t, p.Add(over))
	link(t, bnd, over)

	th := receiveEngine(t, membroker.New(), memrepo.New(), p)
	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	<-begun
	require.Eventually(t, func() bool { return thresher.HeldSubscriptions(th) == 1 },
		5*time.Second, time.Millisecond)

	thresher.Holds(th)[0].WaitLost(nil, errors.New("the broker refuses"))

	st, err := h.WaitCompletion(shortCtx(t))
	require.ErrorContains(t, err, "the broker refuses")
	require.Equal(t, thresher.StateTerminated, st)
}

// The news of a wait that is over changes nothing.
func TestAnOldHoldHasLostNothing(t *testing.T) {
	broker, got := membroker.New(), make(chan string, 2)
	p := iterCorrOver(t, "old", got, true, []string{"a", "b"},
		activities.WithSequential())
	th := receiveEngine(t, broker, memrepo.New(), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	old := thresher.Holds(th)[0]

	confirm(t, broker, "a", "a")
	served(t, got, "a=a")
	settledOut(t, h)

	facts := &factWatch{}
	defer th.Observe(facts).Cancel()

	old.WaitLost(nil, errors.New("the broker refuses"))
	require.Never(t, func() bool {
		return facts.saw(observability.KindInstanceState, observability.PhaseHydrated)
	}, 50*time.Millisecond, 5*time.Millisecond)

	confirm(t, broker, "b", "b")
	served(t, got, "b=b")
	completes(t, h)
}

// A wait that the engine holds is found by a key that the conversation has learned while
// the instance works.
func TestAHeldWaitIsFoundByALearnedKey(t *testing.T) {
	broker, got := membroker.New(), make(chan string) // the work goes on when it is read
	p := iterCorrOver(t, "found", got, true, []string{"a", "b"})
	th := receiveEngine(t, broker, memrepo.New(), p)
	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	confirm(t, broker, "a/ORD-1", "a")
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(thresher.HeldKeys(th), func(keys []string) bool {
			return slices.Contains(keys, "b") && slices.Contains(keys, "ORD-1")
		})
	}, 5*time.Second, time.Millisecond)

	confirm(t, broker, "b/ORD-1", "ORD-1")
	require.ElementsMatch(t, []string{"a=a/ORD-1", "b=b/ORD-1"},
		[]string{<-got, <-got})
	completes(t, h)
}
