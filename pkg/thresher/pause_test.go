package thresher_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

func pause(t *testing.T, th *thresher.Thresher) {
	t.Helper()
	require.NoError(t, th.UpdateState(thresher.Paused))
}

func goOn(t *testing.T, th *thresher.Thresher) {
	t.Helper()
	require.NoError(t, th.UpdateState(thresher.Started))
}

// FIX-074 T-1: a paused engine leaves the messages with the broker.
func TestAPausedEngineStartsNothing(t *testing.T) {
	got, broker := make(chan string, 2), membroker.New()
	th := receiveEngine(t, broker, nil, ordered(t, "paused", "order", got))

	pause(t, th)
	publish(t, broker, "order", "m")
	silent(t, got)

	goOn(t, th)
	served(t, got, "[paused]=m")
	silent(t, got)
}

// FIX-074 T-2 and T-7: the engine is paused, or stops, while a start event reads the
// message.
func TestAStartIsOvertakenByAPause(t *testing.T) {
	for name, paused := range map[string]bool{"pause": true, "stop": false} {
		t.Run(name, func(t *testing.T) {
			got, broker := make(chan string, 2), membroker.New()
			reads, gate := make(chan struct{}, 4), make(chan struct{})
			th := receiveEngine(t, broker, nil, correlated(t, "overtaken", func() {
				reads <- struct{}{}
				<-gate
			}, got))

			publish(t, broker, "order", "m")
			<-reads

			done := make(chan error, 1)

			go func() {
				if paused {
					done <- th.UpdateState(thresher.Paused)
				} else {
					done <- th.Shutdown(context.Background())
				}
			}()

			require.Eventually(t, func() bool { return th.State() != thresher.Started },
				5*time.Second, time.Millisecond)
			close(gate)
			require.NoError(t, <-done)
			silent(t, got)

			if paused {
				goOn(t, th)
			} else {
				receiveEngine(t, broker, nil, correlated(t, "overtaken", nil, got))
			}

			served(t, got, "[overtaken]=m")
			silent(t, got)
		})
	}
}

// FIX-074 T-3: a signal can't be thrown into a paused engine.
func TestASignalIsRefusedInAPause(t *testing.T) {
	got := make(chan string, 2)
	th := receiveEngine(t, membroker.New(), nil,
		signalStartProcess(t, "signaled", "wake", "woken", got))

	pause(t, th)
	refused(t, th.PropagateEvent(shortCtx(t), sigDef(t, "wake")))
	silent(t, got)

	goOn(t, th)
	require.NoError(t, th.PropagateEvent(shortCtx(t), sigDef(t, "wake")))
	served(t, got, "woken")
	silent(t, got)
}

// FIX-074 T-4: the versions change in a pause. The latest one starts afterwards.
func TestVersionsChangeInAPause(t *testing.T) {
	got, broker := make(chan string, 2), membroker.New()
	th := receiveEngine(t, broker, nil)

	version := func(says string) *thresher.ProcessRegistration {
		t.Helper()

		reg, err := th.RegisterProcess(ordered(t, "versions", "order", got,
			ebMarkerService(t, says, says, got)))
		require.NoError(t, err)

		return reg
	}

	order := func(says string) {
		t.Helper()
		publish(t, broker, "order", "m")
		served(t, got, says)
		served(t, got, "[versions]=m")
		silent(t, got)
	}

	version("v1")
	order("v1")

	pause(t, th)

	v2 := version("v2")

	goOn(t, th)
	order("v2")

	pause(t, th)
	require.NoError(t, th.UnregisterVersion(v2))
	goOn(t, th)
	order("v1")
}

// FIX-074 T-5: a start event can't subscribe when the engine goes on.
func TestAnEngineThatCantGoOn(t *testing.T) {
	got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
	th := steppedEngine(t, steps, memrepo.New(), broker,
		ordered(t, "a", "a", got), ordered(t, "b", "b", got))
	run(t, th)
	pause(t, th)

	steps.refuseOnce("subscribe b")
	require.ErrorContains(t, th.UpdateState(thresher.Started), "subscribe b refused")
	require.Equal(t, thresher.Paused, th.State())
	publish(t, broker, "a", "m")
	silent(t, got)

	goOn(t, th)
	served(t, got, "[a]=m")
	publish(t, broker, "b", "m")
	served(t, got, "[b]=m")
	silent(t, got)
}

// FIX-074 T-6: an instance ends its wait in a pause. The message is for the next one.
func TestAWaitEndsInAPause(t *testing.T) {
	got, broker := make(chan string, 2), membroker.New()
	p := catching(t, "pw", false, got)
	th := receiveEngine(t, broker, nil, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)

	pause(t, th)
	_, err = h.Cancel(shortCtx(t))
	require.NoError(t, err)
	confirm(t, broker, "m", "")
	goOn(t, th)

	h, err = th.StartLatest(p.ID())
	require.NoError(t, err)
	served(t, got, "[pw]=m")
	completes(t, h)
}

// FIX-074 T-8: an engine that is paused at the same moment is stopped all the same.
func TestShutdownMeetsAPause(t *testing.T) {
	for range 50 {
		th := receiveEngine(t, membroker.New(), nil)
		done := make(chan struct{})

		go func() {
			defer close(done)

			_ = th.UpdateState(thresher.Paused)
			_ = th.UpdateState(thresher.Started)
		}()

		require.NoError(t, th.Shutdown(shortCtx(t)))
		<-done
		require.Equal(t, thresher.Stopped, th.State())
	}
}
