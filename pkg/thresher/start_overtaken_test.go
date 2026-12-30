package thresher_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// FIX-073 T-9: a message waits for the end of the start. Meanwhile its version loses the
// automatic start, so the message starts nothing and stays with the broker.
func TestAWaitingMessageMissesItsVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *thresher.Thresher, chan string)
		later  func(*testing.T, *thresher.Thresher, chan string)
	}{
		"removed": {
			change: func(t *testing.T, th *thresher.Thresher, _ chan string) {
				require.NoError(t, th.UnregisterProcess("late"))
			},
			later: func(t *testing.T, th *thresher.Thresher, got chan string) {
				_, err := th.RegisterProcess(ordered(t, "late", "order", got))
				require.NoError(t, err)
			},
		},
		"superseded": {
			change: func(t *testing.T, th *thresher.Thresher, got chan string) {
				_, err := th.RegisterProcess(ordered(t, "late", "other", got))
				require.NoError(t, err)
			},
			later: func(t *testing.T, th *thresher.Thresher, got chan string) {
				_, err := th.RegisterProcess(ordered(t, "late", "order", got))
				require.NoError(t, err)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
			th := steppedEngine(t, steps, memrepo.New(), broker,
				ordered(t, "late", "order", got))
			proceed := startUntil(t, th, steps, "list")

			publish(t, broker, "order", "m")
			time.Sleep(50 * time.Millisecond) // the start event has taken it
			tc.change(t, th, got)
			require.NoError(t, proceed())
			silent(t, got)

			tc.later(t, th, got)
			served(t, got, "[late]=m")
			silent(t, got)
		})
	}
}

// FIX-079 T-3: every message that has come before the engine worked starts its instance.
func TestAllWaitingMessagesStart(t *testing.T) {
	const many = 40

	for name, paused := range map[string]bool{"start": false, "pause": true} {
		t.Run(name, func(t *testing.T) {
			got, broker, steps := make(chan string, many+1), membroker.New(), &hostSteps{}
			th := steppedEngine(t, steps, memrepo.New(), broker,
				ordered(t, "many", "order", got))
			proceed := func() error { return th.UpdateState(thresher.Started) }

			if paused {
				run(t, th)
				pause(t, th)
			} else {
				proceed = startUntil(t, th, steps, "list")
			}

			for i := range many {
				publish(t, broker, "order", fmt.Sprint(i))
			}

			require.NoError(t, proceed())
			require.Eventually(t, func() bool { return len(got) == many },
				10*time.Second, 5*time.Millisecond)
			silentAt(t, got, many)
		})
	}
}

// silentAt checks that got keeps its n entries and gets no more.
func silentAt(t *testing.T, got <-chan string, n int) {
	t.Helper()
	require.Never(t, func() bool { return len(got) != n },
		100*time.Millisecond, 5*time.Millisecond)
}

// FIX-074 T-5: a message comes to the first start event while the second one can't
// subscribe. The engine doesn't go on, so nothing starts.
func TestAFailedResumptionStartsNothing(t *testing.T) {
	got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
	th := steppedEngine(t, steps, memrepo.New(), broker,
		ordered(t, "a", "a", got), ordered(t, "b", "b", got))
	run(t, th)

	refuse := func() {
		steps.on("subscribe b", func() error {
			publish(t, broker, "a", "m")
			time.Sleep(50 * time.Millisecond)
			refused(t, start(th, "a"))

			return fmt.Errorf("b refused")
		})
	}

	// the order in which the processes subscribe is open, so the other one is tried too
	for range 5 {
		pause(t, th)
		refuse()
		require.ErrorContains(t, th.UpdateState(thresher.Started), "b refused")
		require.Equal(t, thresher.Paused, th.State())
		silent(t, got)

		steps.on("subscribe b", nil)
		goOn(t, th)
		served(t, got, "[a]=m")
		silent(t, got)
	}
}

func start(th *thresher.Thresher, id string) error {
	_, err := th.StartLatest(id)

	return err
}

// FIX-074 T-10: the broker is asked to subscribe and calls the engine back. The second
// change is refused and doesn't hang.
func TestOneChangeAtATime(t *testing.T) {
	got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
	th := steppedEngine(t, steps, memrepo.New(), broker, ordered(t, "a", "a", got))
	run(t, th)
	pause(t, th)

	var calls int

	steps.on("subscribe a", func() error {
		calls++
		refused(t, th.UpdateState(thresher.Paused))

		return nil
	})
	goOn(t, th)
	require.Equal(t, 1, calls)
	require.Equal(t, thresher.Started, th.State())
}

// FIX-074 T-8: the engine is stopped while it is about to go on.
func TestShutdownMeetsAResumption(t *testing.T) {
	got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
	th := steppedEngine(t, steps, memrepo.New(), broker, ordered(t, "a", "a", got))
	run(t, th)
	pause(t, th)

	steps.on("subscribe a", func() error {
		return th.Shutdown(shortCtx(t))
	})
	require.Error(t, th.UpdateState(thresher.Started))
	require.Equal(t, thresher.Stopped, th.State())
	publish(t, broker, "a", "m")
	silent(t, got)
}
