package waiters_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/generated/mockeventproc"
	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub/waiters"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/messagingtest"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// keyedWaiter runs a waiter for processors with the keys "a" and "b".
func keyedWaiter(
	t *testing.T, ctx context.Context, broker messaging.MessageBroker,
) (eventproc.KeyedWaiter, *keyedProcessor) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	ended := newKeyedProcessor("a", "a")
	w, err := waiters.NewMessageWaiter(mockeventproc.NewMockEventHub(t), ended,
		msgEventDef(t), "", brokerRT{enginert.Default(), broker})
	require.NoError(t, err)
	require.NoError(t, w.AddEventProcessor(newKeyedProcessor("b", "b")))
	require.NoError(t, w.Service(ctx))
	t.Cleanup(func() { _ = w.Stop() })

	return keyed(t, w), ended
}

// FIX-063 T-11: the subscription without the dead key takes the place of the one with it.
func TestTheWaiterReplacesItsSubscription(t *testing.T) {
	broker := &messagingtest.FailingBroker{}
	w, ended := keyedWaiter(t, t.Context(), broker)

	// the old channel is closed and there is no new one yet: the waiter waits for it
	broker.OnSubscribe = func() { time.Sleep(20 * time.Millisecond) }

	require.NoError(t, w.RefreshKeys())
	require.Len(t, broker.Subscriptions(), 1, "both keys are alive")

	require.NoError(t, w.RemoveEventProcessor(ended))
	require.NoError(t, w.RefreshKeys())

	subs := broker.Subscriptions()
	require.Len(t, subs, 2)
	require.True(t, subs[0].Unsubscribed())
	require.Equal(t, []string{"b"}, subs[1].Keys)

	require.NoError(t, w.AddKey("a"))
	require.NoError(t, w.ApplyProcessorKeys(ended), "its wait is over")
	require.Empty(t, subs[1].Added(), "nobody names the key")
	require.Equal(t, eventproc.WSRunned, w.State())

	require.NoError(t, w.Stop())
	require.True(t, subs[1].Unsubscribed())
	require.Equal(t, eventproc.WSStopped, w.State())
	require.NoError(t, w.RefreshKeys(), "nothing to change any more")
}

// FIX-063 T-13, T-14: what a refused subscription means depends on who still waits.
func TestARefusedSubscriptionInAChange(t *testing.T) {
	refused := errors.New("refused")

	for name, tc := range map[string]struct {
		meanwhile func(w eventproc.KeyedWaiter, stop func())
		state     eventproc.EventWaiterState
		fails     bool
	}{
		"the waits are lost": {
			meanwhile: func(eventproc.KeyedWaiter, func()) {},
			state:     eventproc.WSFailed, fails: true,
		},
		"the waiter has been stopped": {
			meanwhile: func(w eventproc.KeyedWaiter, _ func()) { _ = w.Stop() },
			state:     eventproc.WSStopped,
		},
		"the engine stops": {
			meanwhile: func(_ eventproc.KeyedWaiter, stop func()) { stop() },
			state:     eventproc.WSStopped,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()

			var (
				w     eventproc.KeyedWaiter
				again atomic.Bool
			)

			broker := &messagingtest.FailingBroker{}
			broker.OnUnsubscribe = func() {
				// the waiter ends the subscription once more when it is over
				if again.Swap(true) {
					return
				}

				broker.SubscribeErr = refused
				tc.meanwhile(w, stop)
			}

			w, ended := keyedWaiter(t, ctx, broker)
			require.NoError(t, w.RemoveEventProcessor(ended))

			err := w.RefreshKeys()
			if tc.fails {
				require.ErrorIs(t, err, refused)
				require.ErrorIs(t, w.AddKey("later"), refused, "it says why it is over")
			} else {
				require.NoError(t, err)
			}

			require.Equal(t, tc.state, w.State())
		})
	}
}

// FIX-063 T-14: a change that comes while the broker takes a key is done by the one who
// brings the key, and it reports the refusal.
func TestTheBringerOfAKeyDoesTheChange(t *testing.T) {
	refused := errors.New("refused")

	for name, bring := range map[string]func(w eventproc.KeyedWaiter) error{
		"a learned key": func(w eventproc.KeyedWaiter) error { return w.AddKey("c") },
		"a new processor": func(w eventproc.KeyedWaiter) error {
			p := newKeyedProcessor("c", "c")
			if err := w.AddEventProcessor(p); err != nil {
				return err
			}

			return w.ApplyProcessorKeys(p)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				w     eventproc.KeyedWaiter
				ended *keyedProcessor
			)

			broker := &messagingtest.FailingBroker{}
			broker.OnAddKey = func(string) {
				broker.SubscribeErr = refused

				require.NoError(t, w.RemoveEventProcessor(ended))
				require.NoError(t, w.RefreshKeys())
			}

			w, ended = keyedWaiter(t, t.Context(), broker)
			require.NoError(t, w.AddEventProcessor(newKeyedProcessor("d", "c")))
			require.ErrorIs(t, bring(w), refused)
			require.Equal(t, eventproc.WSFailed, w.State())
		})
	}
}

// FIX-063 T-13: a waiter that is stopped keeps no subscription, whenever that happens.
func TestAStoppedWaiterKeepsNoSubscription(t *testing.T) {
	t.Run("before the change", func(t *testing.T) {
		broker := &messagingtest.FailingBroker{}
		w, ended := keyedWaiter(t, t.Context(), broker)

		require.NoError(t, w.RemoveEventProcessor(ended))
		require.NoError(t, w.Stop())
		require.NoError(t, w.RefreshKeys())
		require.Len(t, broker.Subscriptions(), 1)
	})

	t.Run("during the change", func(t *testing.T) {
		var w eventproc.KeyedWaiter

		broker := &messagingtest.FailingBroker{}
		w, ended := keyedWaiter(t, t.Context(), broker)
		broker.OnSubscribe = func() {
			require.NoError(t, w.Stop())
			<-w.Done()
		}

		require.NoError(t, w.RemoveEventProcessor(ended))
		require.NoError(t, w.RefreshKeys())
		require.True(t, broker.Subscriptions()[1].Unsubscribed())
	})
}

// closingBroker doesn't end a subscription for the engine, and closes it by itself.
type closingBroker struct {
	messaging.MessageBroker

	ch chan messaging.Envelope
}

func (b *closingBroker) Subscribe(
	context.Context, string, ...string,
) (messaging.Subscription, error) {
	return b, nil
}

func (b *closingBroker) C() <-chan messaging.Envelope { return b.ch }
func (b *closingBroker) AddKey(string) error          { return nil }
func (b *closingBroker) Unsubscribe() error           { return errors.New("not now") }

// A change that the broker has prevented is over: if the broker closes the subscription
// later, the waiter ends.
func TestAPreventedChangeIsOver(t *testing.T) {
	broker := &closingBroker{ch: make(chan messaging.Envelope)}
	w, ended := keyedWaiter(t, t.Context(), broker)

	require.NoError(t, w.RemoveEventProcessor(ended))
	require.NoError(t, w.RefreshKeys())
	require.Equal(t, eventproc.WSRunned, w.State())

	close(broker.ch)

	select {
	case <-w.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter waits for a change that nobody makes")
	}
}
