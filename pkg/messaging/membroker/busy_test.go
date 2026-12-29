package membroker

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
)

const more = 3 * subBuffer

// numbered publishes the messages from..to-1 with the key, each with its number.
func numbered(t *testing.T, b *Broker, key string, from, to int) {
	t.Helper()

	for i := from; i < to; i++ {
		require.NoError(t, b.Publish(context.Background(), messaging.Envelope{
			Name: "m", CorrelationKey: key, Payload: strconv.Itoa(i)}))
	}
}

// inOrder reads the messages from..to-1.
func inOrder(t *testing.T, ch <-chan messaging.Envelope, from, to int) {
	t.Helper()

	for i := from; i < to; i++ {
		select {
		case e := <-ch:
			require.Equal(t, strconv.Itoa(i), e.Payload)
		case <-time.After(5 * time.Second):
			t.Fatalf("message %d hasn't come", i)
		}
	}
}

// FIX-079 T-1: a subscriber gets what the inbox had no room to give it, in order.
func TestABusySubscriberGetsAll(t *testing.T) {
	for name, key := range map[string]string{"keyed": "k", "wildcard": ""} {
		t.Run(name, func(t *testing.T) {
			b := New()

			numbered(t, b, key, 0, more)

			ch := subscribe(t, b, "m", key).C()

			numbered(t, b, key, more, 2*more)
			inOrder(t, ch, 0, 2*more)

			// it is served directly again
			numbered(t, b, key, 0, more)
			inOrder(t, ch, 0, more)
		})
	}
}

// FIX-079 T-1: also those that a new key lets in.
func TestAKeyBringsAllItsMessages(t *testing.T) {
	b := New()
	sub := subscribe(t, b, "m", "k")

	numbered(t, b, "late", 0, more)
	require.NoError(t, sub.AddKey("late"))
	inOrder(t, sub.C(), 0, more)
}

// A message for a busy conversation is never given to a wildcard.
func TestAWildcardGetsNothingOfABusyConversation(t *testing.T) {
	b := New()
	keyed := subscribe(t, b, "m", "k").C()
	wild := subscribe(t, b, "m").C()

	numbered(t, b, "k", 0, more)

	_, ok := recv(wild)
	require.False(t, ok)

	inOrder(t, keyed, 0, more)
}

// FIX-079 T-2: after Unsubscribe nothing comes into the channel any more, and what it had
// no room for goes to the next subscriber.
func TestABusySubscriberLeaves(t *testing.T) {
	for range 200 {
		b := New()
		first := subscribe(t, b, "m")

		numbered(t, b, "", 0, more)

		got := make(chan int)

		go func() { got <- len(drain(first.C())) }() // it reads as it leaves

		require.NoError(t, first.Unsubscribe())
		require.NoError(t, first.Unsubscribe())

		read := <-got + len(drain(first.C()))

		time.Sleep(time.Microsecond)
		require.Empty(t, drain(first.C()))

		second := subscribe(t, b, "m").C()
		for range more - read {
			select {
			case <-second:
			case <-time.After(5 * time.Second):
				t.Fatal("a message is lost")
			}
		}
	}
}
