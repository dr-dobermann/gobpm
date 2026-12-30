package membroker

import (
	"context"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
)

// FIX-080 T-6: a subscription that is over gets nothing for a key that is added to it, be it
// replaced or ended by its owner. The message stays for others.
func TestAKeyAddedTooLate(t *testing.T) {
	for name, end := range map[string]func(*testing.T, *Broker, brokerSub){
		"replaced": func(t *testing.T, b *Broker, _ brokerSub) {
			_, err := b.SubscribeWait(context.Background(), "w", "m", "k1")
			require.NoError(t, err)
		},
		"ended": func(t *testing.T, _ *Broker, s brokerSub) {
			require.NoError(t, s.Unsubscribe())
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := New()
			numbered(t, b, "k2", 0, 1)

			s, err := b.SubscribeWait(context.Background(), "w", "m", "k1")
			require.NoError(t, err)

			end(t, b, s.(brokerSub))
			require.NoError(t, s.AddKey("k2"))
			require.Empty(t, s.C())

			next, err := b.Subscribe(context.Background(), "m", "k2")
			require.NoError(t, err)
			inOrder(t, next.C(), 0, 1)
		})
	}
}

// FIX-080 T-8: a wait moves while its messages are on the way. Its new subscription gets all
// that the old one hasn't read, in order.
func TestAWaitMovesUnderLoad(t *testing.T) {
	const all = 60

	for range 200 {
		b := New()

		old, err := b.SubscribeWait(context.Background(), "w", "m", "k")
		require.NoError(t, err)

		var wg sync.WaitGroup

		wg.Go(func() { numbered(t, b, "k", 0, all) })

		inOrder(t, old.C(), 0, 5) // the feeder of the full channel goes on

		next, err := b.SubscribeWait(context.Background(), "w", "m", "k")
		require.NoError(t, err)
		require.NoError(t, old.Unsubscribe())

		_, open := <-old.C()
		require.False(t, open, "nothing is left in the old channel")

		inOrder(t, next.C(), 5, all)
		wg.Wait()
	}
}

// FIX-080 T-9: what the successor doesn't match goes to another one that waits for it. It
// counts for the limit of the inbox when the next message comes.
func TestWhatAMovedWaitLeaves(t *testing.T) {
	b := New(WithMaxInbox(3))

	_, err := b.SubscribeWait(context.Background(), "w", "m", "k1", "k2")
	require.NoError(t, err)
	numbered(t, b, "k1", 0, 1)
	numbered(t, b, "k2", 0, 5)

	other := subscribe(t, b, "m", "k1")
	require.Empty(t, other.C())

	_, err = b.SubscribeWait(context.Background(), "w", "m", "k3")
	require.NoError(t, err)
	inOrder(t, other.C(), 0, 1)
	require.Len(t, b.inbox, 5, "the move drops nothing")
	numbered(t, b, "k2", 5, 6)
	require.Len(t, b.inbox, 3)
	inOrder(t, subscribe(t, b, "m", "k2").C(), 3, 6)
}

// FIX-080 T-10: a message for a busy subscriber with its key isn't given to a wildcard, until
// the busy one is over.
func TestAWildcardTakesNoMessageWithASubscriber(t *testing.T) {
	b := New()
	busy := subscribe(t, b, "m", "k")

	numbered(t, b, "k", 0, subBuffer+3)

	wild := subscribe(t, b, "m")
	require.Empty(t, wild.C())

	require.NoError(t, busy.Unsubscribe())
	require.Len(t, busy.C(), subBuffer)

	inOrder(t, wild.C(), subBuffer, subBuffer+3)
}

// FIX-080 T-14: another subscription with the key of a wait takes nothing of what the wait
// leaves to its successor.
func TestTheSuccessorComesFirst(t *testing.T) {
	b := New()
	other := subscribe(t, b, "m", "k1")

	_, err := b.SubscribeWait(context.Background(), "w", "m", "k2")
	require.NoError(t, err)
	numbered(t, b, "k2", 0, 3)
	require.NoError(t, other.AddKey("k2"))

	next, err := b.SubscribeWait(context.Background(), "w", "m", "k2")
	require.NoError(t, err)
	require.Empty(t, other.C())
	inOrder(t, next.C(), 0, 3)
}

// FIX-080 T-15: the holder of the old subscription ends it while the wait moves. When its
// Unsubscribe is over, nothing is left for it to return.
func TestTheOldOneEndsWhileTheWaitMoves(t *testing.T) {
	for range 200 {
		b := New()

		old, err := b.SubscribeWait(context.Background(), "w", "m", "k")
		require.NoError(t, err)
		numbered(t, b, "k", 0, subBuffer+3)

		moved := make(chan messaging.Subscription, 1)

		go func() {
			next, err := b.SubscribeWait(context.Background(), "w", "m", "k")
			assert.NoError(t, err)
			moved <- next
		}()

		for open := true; open; { // until it is replaced
			select {
			case <-old.(brokerSub).sub.over:
				open = false
			default:
				runtime.Gosched()
			}
		}

		require.NoError(t, old.Unsubscribe())
		_, open := <-old.C()
		require.False(t, open)
		inOrder(t, (<-moved).C(), 0, subBuffer+3)
	}
}
