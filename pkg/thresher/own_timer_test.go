package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// inTwoHours is a timer that fires two hours after it is armed.
func inTwoHours(t *testing.T) flow.EventDefinition {
	t.Helper()

	def, err := events.NewTimerEventDefinition(nil, nil,
		durExpr(t, "two-hours", 2*time.Hour))
	require.NoError(t, err)

	return def
}

// twoTokensAtOneActivity builds two tasks that lead to one activity with a timer boundary
// event.
func twoTokensAtOneActivity(t *testing.T, lane *atomic.Int32) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("two", foundation.WithID("two"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("two-start"))
	require.NoError(t, err)
	end, err := events.NewEndEvent("end", foundation.WithID("two-end"))
	require.NoError(t, err)

	host := humanNode(t, "two-host")
	bnd, err := events.NewBoundaryEvent("bnd", host.(flow.ActivityNode), inTwoHours(t),
		true, foundation.WithID("two-bnd"))
	require.NoError(t, err)

	one, two := humanNode(t, "one"), humanNode(t, "two-first")
	late := countingTask(t, "two-lane", lane, nil)

	for _, e := range []flow.Element{start, one, two, host, bnd, late, end} {
		require.NoError(t, p.Add(e))
	}

	for _, f := range [][2]flow.Element{
		{start, one}, {start, two}, {one, host}, {two, host}, {host, end},
		{bnd, late}, {late, end},
	} {
		link(t, f[0], f[1])
	}

	return p
}

// iterationsWithATimer builds two parallel iterations: a task, and then a Sub-Process with a
// timer Event Sub-Process.
func iterationsWithATimer(t *testing.T, lane *atomic.Int32) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	inner := subProcess(t, "inner", nil, humanNode(t, "inside"))

	es, err := activities.NewSubProcess("late", foundation.WithID("late"),
		activities.WithTriggeredByEvent())
	require.NoError(t, err)

	start, err := events.NewStartEvent("late-start", foundation.WithID("late-start"),
		events.WithTimerTrigger(inTwoHours(t).(*events.TimerEventDefinition)))
	require.NoError(t, err)
	end, err := events.NewEndEvent("late-end", foundation.WithID("late-end"))
	require.NoError(t, err)

	step := countingTask(t, "late-step", lane, nil)

	for _, e := range []flow.Element{start, step, end} {
		require.NoError(t, es.Add(e))
	}

	link(t, start, step)
	link(t, step, end)
	require.NoError(t, inner.Add(es))

	return inRow(t, "iter", inParallel(t, "body", 2, nil, humanNode(t, "first"), inner))
}

// timersOf counts the different deadlines in the record of the instance.
func timersOf(t *testing.T, repo repository.Repository, id string) int {
	t.Helper()

	rec, ok, err := repo.Load(context.Background(), id)
	require.NoError(t, err)

	if !ok {
		return 0
	}

	doc, err := checkpoint.Unmarshal(rec.Payload)
	require.NoError(t, err)

	deadlines := map[int64]bool{}

	for _, b := range doc.Boundaries {
		if b.Timer != nil {
			deadlines[b.Timer.Deadline.Unix()] = true
		}
	}

	for _, h := range doc.Handlers {
		if h.Timer != nil {
			deadlines[h.Timer.Deadline.Unix()] = true
		}
	}

	return len(deadlines)
}

// FIX-095 T-4, T-5: two windows of one timer that open an hour apart fire an hour apart,
// after a restart too.
func TestEachWaitHasItsOwnTimer(t *testing.T) {
	for name, build := range map[string]func(*testing.T, *atomic.Int32) *process.Process{
		"two tokens at one activity": twoTokensAtOneActivity,
		"parallel iterations":        iterationsWithATimer,
	} {
		for where, restart := range map[string]bool{"": false, ", restarted": true} {
			t.Run(name+where, func(t *testing.T) {
				var lane atomic.Int32

				p := build(t, &lane)
				clk, dist := clocktest.New(dehydrationEpoch), &annCollector{}
				repo := memrepo.New()
				cord := &storeLink{Repository: repo}

				// without a store no holder takes a timer, and all of them are in the hub
				var store repository.Repository
				if restart {
					store = cord
				}

				th, stop := waitEngine(t, "engine-1", store, clk, membroker.New(), dist, p)
				defer stop()

				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)

				first := waitTasks(t, dist, 2)
				answerTask(t, th, first[0], "go")
				waitTasks(t, dist, 2, first[0])
				clk.Advance(time.Hour)
				answerTask(t, th, first[1], "go")
				waitTasks(t, dist, 2, first...)

				if restart {
					require.Eventually(t, func() bool { return timersOf(t, repo, h.ID()) == 2 },
						5*time.Second, 5*time.Millisecond, "both deadlines are recorded")
					crash(cord, stop)
					clk.Advance(10 * time.Minute)

					dist2 := &annCollector{}
					th2, _ := waitEngine(t, "engine-2", repo, clk, membroker.New(), dist2, p)
					waitTasks(t, dist2, 2)

					var ok bool

					h, ok = th2.Instance(h.ID())
					require.True(t, ok)
				}

				clk.Set(dehydrationEpoch.Add(2*time.Hour + time.Minute))
				laneRuns(t, &lane, 1)
				require.NotEqual(t, thresher.StateCompleted, h.State())
				clk.Advance(time.Hour)
				laneRuns(t, &lane, 2)
				completes(t, h)
			})
		}
	}
}
