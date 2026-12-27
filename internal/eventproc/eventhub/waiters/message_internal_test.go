package waiters

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
)

// TestMessageWaiterAddKeyNilSub covers AddKey before Service has subscribed: a
// nil broker subscription makes it a no-op (SRD-017 §4.5).
func TestMessageWaiterAddKeyNilSub(t *testing.T) {
	if err := (&messageWaiter{}).AddKey("K1"); err != nil {
		t.Fatalf("AddKey on a pre-Service waiter: %v", err)
	}
}

// The service may pick a message although the waiter has been stopped or the engine is
// stopping. Nobody gets it.
func TestAWaiterThatIsOverTakesNoMessage(t *testing.T) {
	stopped := &messageWaiter{state: eventproc.WSStopped}
	require.ErrorIs(t,
		stopped.processMessageEvent(t.Context(), messaging.Envelope{}),
		eventproc.ErrNotTaken)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	running := &messageWaiter{state: eventproc.WSRunned}
	require.ErrorIs(t, running.processMessageEvent(ctx, messaging.Envelope{}),
		eventproc.ErrNotTaken)
	require.Equal(t, eventproc.WSStopped, running.State())
}
