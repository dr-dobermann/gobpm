package thresher

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// An engine that is stopping takes nothing over: it would end what it has just claimed.
func TestAStoppingEngineRecoversNothing(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-sr")
	defer stop()

	require.NoError(t, th.cfg.Repository().Save(
		t.Context(), waitingRecord(t, th, "i-sr")))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	th.recoverInstances(ctx)
	require.False(t, th.hasInstance("i-sr"))
	require.Zero(t, leaseOf(t, th, "i-sr"))

	th.recoverInstances(t.Context())
	require.True(t, th.hasInstance("i-sr"))
}
