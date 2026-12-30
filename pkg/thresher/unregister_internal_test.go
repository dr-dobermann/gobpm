package thresher

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
)

// removalEngine has two versions of one process, and a hub that can refuse.
func removalEngine(t *testing.T) (th *Thresher, hub *armHookHub, v1, v2 *ProcessRegistration, start func()) {
	t.Helper()

	broker := membroker.New()
	th, err := New("removals", WithoutBanner(), WithoutStartupConfig(),
		WithMessageBroker(broker))
	require.NoError(t, err)

	hub = &armHookHub{EventHub: th.eventHub, withdrawn: map[string]int{}}
	th.eventHub = hub

	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	require.NoError(t, th.Run(ctx))

	proc := msgStartProcess(t, "p-removal", "order placed")
	v1, err = th.RegisterProcess(proc)
	require.NoError(t, err)
	v2, err = th.RegisterProcess(proc)
	require.NoError(t, err)

	return th, hub, v1, v2, func() {
		t.Helper()

		had := instanceCount(th)
		require.NoError(t, broker.Publish(ctx,
			messaging.Envelope{Name: "order placed", Payload: "m"}))
		require.Eventually(t, func() bool { return instanceCount(th) == had+1 },
			5*time.Second, time.Millisecond)
	}
}

func wired(th *Thresher, reg *ProcessRegistration) bool { return th.isWiredLocked(reg) }

// FIX-075 T-1 and T-2: a removal that fails changes nothing, and can be repeated.
func TestAFailedRemovalOfAVersion(t *testing.T) {
	for name, fail := range map[string]func(*armHookHub){
		"the version can't be withdrawn":       func(h *armHookHub) { h.dropErr = errors.New("hub refuses") },
		"the previous version can't subscribe": func(h *armHookHub) { h.failArms(errors.New("hub refuses"), 1) },
	} {
		t.Run(name, func(t *testing.T) {
			th, hub, v1, v2, start := removalEngine(t)
			fail(hub)

			require.ErrorContains(t, th.UnregisterVersion(v2), "hub refuses")
			require.Equal(t, []*ProcessRegistration{v1, v2}, th.versionsLocked(v2.key))
			require.True(t, wired(th, v2))
			require.False(t, wired(th, v1))
			start()

			require.NoError(t, th.UnregisterVersion(v2))
			require.Equal(t, []*ProcessRegistration{v1}, th.versionsLocked(v2.key))
			require.True(t, wired(th, v1))
			start()
		})
	}
}

// FIX-075 T-3: the same for all versions of a process.
func TestAFailedRemovalOfAProcess(t *testing.T) {
	th, hub, v1, v2, start := removalEngine(t)
	hub.dropErr = errors.New("hub refuses")

	require.ErrorContains(t, th.UnregisterProcess(v2.key), "hub refuses")
	require.Equal(t, []*ProcessRegistration{v1, v2}, th.versionsLocked(v2.key))
	require.True(t, wired(th, v2))
	start()

	require.NoError(t, th.UnregisterProcess(v2.key))
	require.Empty(t, th.versionsLocked(v2.key))
}

// FIX-075 T-4: the hub has lost the start event already.
func TestARemovalOfALostStarter(t *testing.T) {
	th, _, v1, v2, start := removalEngine(t)
	require.NoError(t, th.eventHub.UnregisterEvent(v2.starters[0], v2.starters[0].eDef.ID()))

	require.NoError(t, th.UnregisterVersion(v2))
	require.True(t, wired(th, v1))
	start()
}
