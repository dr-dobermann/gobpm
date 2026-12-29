package thresher

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// regWithStarters builds a registration whose starter-slice length is n, so a
// promoted/returned slice is identifiable by length in the assertions below.
func regWithStarters(key string, version, n int) *ProcessRegistration {
	return &ProcessRegistration{
		key:      key,
		version:  version,
		starters: make([]*instanceStarter, n),
	}
}

// TestRemoveVersionLockedContract: a version that isn't there, one in the middle, the
// latest, and the last one, with which the counter is forgotten.
func TestRemoveVersionLockedContract(t *testing.T) {
	th, err := New("lk-remove-version")
	require.NoError(t, err)

	const key = "p"

	v1, v2, v3 := regWithStarters(key, 1, 1), regWithStarters(key, 2, 2),
		regWithStarters(key, 3, 3)
	th.registrations[key] = []*ProcessRegistration{v1, v2, v3}
	th.nextVersion[key] = 3

	after := func(reg *ProcessRegistration, found bool, next *ProcessRegistration) {
		t.Helper()

		gotFound, gotNext := th.versionAfterLocked(reg)
		require.Equal(t, found, gotFound)
		require.Same(t, next, gotNext)
	}

	unknown := &ProcessRegistration{key: key, version: 9}
	after(unknown, false, nil)
	require.False(t, th.removeVersionLocked(unknown))
	require.Equal(t, []*ProcessRegistration{v1, v2, v3}, th.versionsLocked(key))

	after(v2, true, nil)
	after(v3, true, v2)
	require.True(t, th.removeVersionLocked(v2))
	require.Equal(t, []*ProcessRegistration{v1, v3}, th.versionsLocked(key))

	after(v3, true, v1)
	require.True(t, th.removeVersionLocked(v3))

	after(v1, true, nil)
	require.True(t, th.removeVersionLocked(v1))
	require.Empty(t, th.keysLocked())
	require.NotContains(t, th.nextVersion, key)
}

// TestRemoveKeyLockedContract: all versions and the counter go; an unknown key is no error.
func TestRemoveKeyLockedContract(t *testing.T) {
	th, err := New("lk-remove-key")
	require.NoError(t, err)

	th.removeKeyLocked("nope")

	const key = "p"

	th.registrations[key] = []*ProcessRegistration{
		regWithStarters(key, 1, 1), regWithStarters(key, 2, 2)}
	th.nextVersion[key] = 2

	th.removeKeyLocked(key)
	require.Empty(t, th.keysLocked())
	require.NotContains(t, th.nextVersion, key)
}

// TestReserveReleaseKeyLocked pins the correlation-key reservation contract:
// the first reserve wins, a second is refused (a join), and releasing lets a
// later reserve win again.
func TestReserveReleaseKeyLocked(t *testing.T) {
	th, err := New("lk-reserve")
	require.NoError(t, err)

	require.True(t, th.reserveKeyLocked("k"))
	require.False(t, th.reserveKeyLocked("k"))

	th.releaseKeyLocked("k")
	require.True(t, th.reserveKeyLocked("k"))
}

// TestReservationIgnoresAnUntrackedOwner covers the takeover rule's other
// branch (FIX-036 §1.2): a reservation naming an id the registry no longer
// knows — forgotten, or lost with the engine that ran it — is not a live
// conversation, so the key is free.
func TestReservationIgnoresAnUntrackedOwner(t *testing.T) {
	th, err := New("ghost", WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)

	th.m.Lock()
	th.seenKeys["p\x1fORD-1"] = "an-instance-this-engine-never-heard-of"
	th.m.Unlock()

	require.True(t, th.reserveKeyLocked("p\x1fORD-1"),
		"a reservation whose owner is gone must not block a new conversation")
}

// TestRebindSkipsEmptyKeyValues: a checkpoint may carry a declared conversation
// key that was never derived (ADR-033, §2.1 records the map, not only the
// populated entries). An empty value identifies no conversation, so rebinding
// it would reserve the namespaced key "" for the instance and swallow the next
// unkeyed start.
func TestRebindSkipsEmptyKeyValues(t *testing.T) {
	th, err := New("rebind", WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)

	th.rebindKeysLocked("p", "i-1", map[string]string{
		"orderKey": "",
		"caseKey":  "C-9",
	})

	th.m.Lock()
	defer th.m.Unlock()

	require.Equal(t, map[string]string{nsKeyFor("p", "C-9"): "i-1"}, th.seenKeys,
		"only the derived key is reserved")
}

// TestRebuildReleasesThePreviousContext is FIX-037 T-4: every launch derives a
// child of the engine context and retains its cancel in instanceReg.stop. A
// rebuild REPLACES that registration, and the cancel it displaces must be run —
// otherwise the old child stays attached to the engine context's children for
// the engine's whole lifetime, and a dehydrating instance replaces its
// registration on every wake, so the leak is one context per CYCLE.
//
// FIX-036 §8.2 fixed the same defect in Forget and missed this path.
func TestRebuildReleasesThePreviousContext(t *testing.T) {
	th, err := New("track-displace", WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, th.Run(ctx))

	proc := noneStartProcess(t, "p-track-displace")
	_, err = th.RegisterProcess(proc)
	require.NoError(t, err)

	handle, err := th.StartLatest(proc.ID())
	require.NoError(t, err)

	inst, err := th.instanceByID(handle.ID())
	require.NoError(t, err)

	// re-register the SAME instance, which is what a rebuild does.
	first, firstCancel := context.WithCancel(context.Background())
	h, displaced := th.trackInstanceLocked(inst, firstCancel, make(chan struct{}))
	require.NotNil(t, h)
	require.NotNil(t, displaced,
		"the launch's own cancel is displaced by this re-registration")
	stopDisplaced(displaced)

	// a rebuild of the SAME id hands back the previous cancel
	second, secondCancel := context.WithCancel(context.Background())
	defer secondCancel()

	_, displaced = th.trackInstanceLocked(inst, secondCancel, make(chan struct{}))
	require.NotNil(t, displaced,
		"a rebuild must hand back the cancel it replaced")

	require.NoError(t, first.Err(), "the displaced context is still live")
	stopDisplaced(displaced)
	require.Error(t, first.Err(),
		"running the displaced cancel must end the previous context")
	require.NoError(t, second.Err(), "the current context is untouched")
}
