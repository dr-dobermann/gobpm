package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// An instance without a record stays in memory while an incident waits for the operator
// (ADR-036, §2.2).

// volatileIncident runs p on an engine without a repository until its only step has
// failed, and checks that the loop doesn't end then.
func volatileIncident(t *testing.T, p *process.Process) (
	*thresher.Thresher, *thresher.InstanceHandle, *annCollector, context.CancelFunc,
) {
	t.Helper()

	dist := &annCollector{}
	th, stop := waitEngine(t, "volatile", nil, clocktest.New(dehydrationEpoch),
		membroker.New(), dist, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return h.OpenIncidents() == 1 },
		5*time.Second, time.Millisecond)
	keepsItsLoop(t, h)

	return th, h, dist, stop
}

func keepsItsLoop(t *testing.T, h *thresher.InstanceHandle) {
	t.Helper()

	require.Never(t, func() bool { return thresher.LoopEnded(h) },
		50*time.Millisecond, time.Millisecond)
	require.Equal(t, thresher.StateActive, h.State())
}

func requireInvalidState(t *testing.T, err error) {
	t.Helper()

	var ae *errs.ApplicationError
	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.InvalidState), "%v", err)
}

// FIX-056 T-1.
func TestAVolatileIncidentIsRetried(t *testing.T) {
	var (
		runs   atomic.Int32
		broken atomic.Bool
	)

	broken.Store(true)

	_, h, _, _ := volatileIncident(t, failingProc(t, "vol-retry", &runs, &broken))

	broken.Store(false)
	require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))
	completes(t, h)
	require.EqualValues(t, 2, runs.Load())
}

// FIX-056 T-2: resolve goes on behind the step, and the instance isn't over by that.
func TestAVolatileIncidentIsResolved(t *testing.T) {
	var runs atomic.Int32

	p, err := process.New("vol-resolve", foundation.WithID("vol-resolve"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("start"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID("end"))
	require.NoError(t, err)

	step := countingTask(t, "step", &runs, failsThen(nil))
	next := humanNode(t, "next")

	for _, e := range []flow.Element{start, step, next, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, step)
	link(t, step, next)
	link(t, next, end)

	th, h, dist, _ := volatileIncident(t, p)

	require.NoError(t, h.ResolveIncident(shortCtx(t), h.Incidents()[0].ID))
	require.Eventually(t, func() bool { return dist.count() == 1 },
		5*time.Second, time.Millisecond)
	require.Equal(t, thresher.StateActive, h.State())

	answerTask(t, th, lastTask(dist), "A")
	completes(t, h)
	require.EqualValues(t, 1, runs.Load())
}

// FIX-056 T-3 and T-4.
func TestAVolatileInstanceIsCanceled(t *testing.T) {
	for name, drop := range map[string]bool{
		"with an open incident": false,
		"after give up":         true,
	} {
		t.Run(name, func(t *testing.T) {
			var (
				runs   atomic.Int32
				broken atomic.Bool
			)

			broken.Store(true)

			_, h, _, _ := volatileIncident(t,
				failingProc(t, "vol-cancel", &runs, &broken))

			if drop {
				id := h.Incidents()[0].ID

				require.NoError(t, h.DropIncident(shortCtx(t), id))
				keepsItsLoop(t, h)
				requireInvalidState(t, h.RetryIncident(shortCtx(t), id))
				require.Equal(t, thresher.StateActive, h.State())
			}

			st, err := h.Cancel(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateTerminated, st)
			require.EqualValues(t, 1, runs.Load())
		})
	}
}

// FIX-056 T-5.
func TestAnEngineStopEndsAVolatileIncident(t *testing.T) {
	var (
		runs   atomic.Int32
		broken atomic.Bool
	)

	broken.Store(true)

	_, h, _, stop := volatileIncident(t,
		failingProc(t, "vol-stop", &runs, &broken))

	stop()
	require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
		5*time.Second, time.Millisecond)
}
