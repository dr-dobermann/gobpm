package membroker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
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
