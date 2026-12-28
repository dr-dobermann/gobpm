package thresher_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// inParallel builds a Sub-Process with n parallel iterations of the steps.
func inParallel(
	t *testing.T, id string, n int, opts []activities.MultiInstanceOption,
	steps ...flow.Element,
) *activities.SubProcess {
	t.Helper()

	return subProcess(t, id, times(t, append(opts,
		activities.WithCardinality(mixCard(t, n)))...), steps...)
}

// ranTimes waits until a step has run n times.
func ranTimes(t *testing.T, step *atomic.Int32, n int) {
	t.Helper()

	require.Eventually(t, func() bool { return step.Load() == int32(n) },
		5*time.Second, time.Millisecond, "the step runs %d times", n)
}

// staysInMemory checks that the instance isn't released for a while.
func staysInMemory(t *testing.T, h *thresher.InstanceHandle) {
	t.Helper()
	require.Never(t, func() bool { return h.State() == thresher.StateDehydrated },
		60*time.Millisecond, time.Millisecond)
}

// FIX-049 T-1: the instance leaves memory before each answer, and each iteration runs
// once.
func TestAParallelSubProcessIsReleased(t *testing.T) {
	const n = 3

	var kept sync.Map

	var after atomic.Int32

	dist := &annCollector{}
	p := inRow(t, "released", inParallel(t, "body", n, nil,
		humanNode(t, "ask"), answersByOrdinal(t, &kept)),
		countingTask(t, "after", &after, nil))
	th, stop := waitEngine(t, "engine", memrepo.New(), clocktest.New(dehydrationEpoch),
		membroker.New(), dist, p)

	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	var done []string

	for i := range n {
		task := waitTasks(t, dist, n-i, done...)[0]
		settledOut(t, h)
		answerTask(t, th, task, fmt.Sprint("a", i))
		done = append(done, task)
	}

	completes(t, h)
	require.EqualValues(t, 1, after.Load())

	for i := range n {
		_, ran := kept.Load(i)
		require.True(t, ran, "the iteration %d has run", i)
	}
}

// FIX-049 T-2: what the iterations wait for doesn't matter. For a message see
// TestAMessageIsForOneIteration, for a nested activity
// TestAReleasedSubProcessSurvivesRestarts.
func TestWhatTheIterationsOfAReleasedSubProcessWaitFor(t *testing.T) {
	catch := func(def flow.EventDefinition) flow.Element {
		e, err := events.NewIntermediateCatchEvent("wait", def,
			foundation.WithID("wait"))
		require.NoError(t, err)

		return e
	}

	for name, c := range map[string]struct {
		wait  func() flow.Element
		raise func(th *thresher.Thresher, clk *clocktest.Clock)
	}{
		"a timer": {
			func() flow.Element {
				return catch(timerAt(t, dehydrationEpoch.Add(2*time.Hour)))
			},
			func(_ *thresher.Thresher, clk *clocktest.Clock) {
				clk.Advance(3 * time.Hour)
			},
		},
		"a signal": {
			func() flow.Element { return catch(sigDef(t, "go")) },
			func(th *thresher.Thresher, _ *clocktest.Clock) {
				require.NoError(t, th.PropagateEvent(context.Background(),
					sigDef(t, "go")))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var in, after atomic.Int32

			clk := clocktest.New(dehydrationEpoch)
			p := inRow(t, "waits", inParallel(t, "body", 3, nil,
				c.wait(), countingTask(t, "in", &in, nil)),
				countingTask(t, "after", &after, nil))
			th, stop := waitEngine(t, "engine", memrepo.New(), clk,
				membroker.New(), &annCollector{}, p)

			defer stop()

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			settledOut(t, h)
			c.raise(th, clk)
			completes(t, h)
			require.EqualValues(t, 3, in.Load())
			require.EqualValues(t, 1, after.Load())
		})
	}
}

// FIX-049 T-3: an iteration that works, or waits for a condition, keeps the instance.
func TestABusyIterationKeepsTheInstance(t *testing.T) {
	for name, mk := range map[string]func(goOn *atomic.Bool) flow.Element{
		"it works": func(goOn *atomic.Bool) flow.Element {
			op, err := gooper.New("late", func(
				ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
			) (*data.ItemDefinition, error) {
				d, err := r.GetData("loopCounter")
				if err != nil {
					return nil, err
				}

				for d.Value().Get(ctx) == 2 && !goOn.Load() {
					time.Sleep(time.Millisecond)
				}

				return nil, nil
			})
			require.NoError(t, err)

			st, err := activities.NewServiceTask("late", op,
				activities.WithoutParams(), foundation.WithID("late"))
			require.NoError(t, err)

			return st
		},
		"it waits for a condition": func(goOn *atomic.Bool) flow.Element {
			def, err := events.NewConditionalEventDefinition(goexpr.Must(nil,
				data.MustItemDefinition(values.NewVariable(false)),
				func(ctx context.Context, src data.Source) (data.Value, error) {
					d, err := src.Find(ctx, "loopCounter")
					if err != nil {
						return nil, err
					}

					return values.NewVariable(d.Value().Get(ctx) != 2 ||
						goOn.Load()), nil
				}))
			require.NoError(t, err)

			e, err := events.NewIntermediateCatchEvent("late", def,
				foundation.WithID("late"))
			require.NoError(t, err)

			return e
		},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				in   atomic.Int32
				goOn atomic.Bool
				done []string
			)

			dist := &annCollector{}
			p := inRow(t, "busy", inParallel(t, "body", 3, nil, mk(&goOn),
				humanNode(t, "ask"), countingTask(t, "in", &in, nil)))
			th, stop := waitEngine(t, "engine", memrepo.New(),
				clocktest.New(dehydrationEpoch), membroker.New(), dist, p)

			defer stop()

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			first := waitTasks(t, dist, 2)[0]
			staysInMemory(t, h)

			goOn.Store(true)

			// a condition is looked at again when data change
			answerTask(t, th, first, "yes")
			done = append(done, first)

			for i := range 2 {
				task := waitTasks(t, dist, 2-i, done...)[0]
				settledOut(t, h)
				answerTask(t, th, task, "yes")
				done = append(done, task)
			}

			completes(t, h)
			require.EqualValues(t, 3, in.Load())
		})
	}
}

// FIX-049 T-7: a boundary that doesn't interrupt leaves the tasks to their people, and
// one over the task of an iteration takes that task only.
func TestABoundaryLeavesTheOtherTasks(t *testing.T) {
	t.Run("over the Sub-Process", func(t *testing.T) {
		var lane, in atomic.Int32

		clk, dist := clocktest.New(dehydrationEpoch), &annCollector{}
		p := guarded(t, "stays", inParallel(t, "body", 3, nil,
			humanNode(t, "ask"), countingTask(t, "in", &in, nil)),
			timerAt(t, dehydrationEpoch.Add(2*time.Hour)), false, &lane, nil)
		th, stop := waitEngine(t, "engine", memrepo.New(), clk, membroker.New(),
			dist, p)

		defer stop()

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		tasks := waitTasks(t, dist, 3)
		settledOut(t, h)
		clk.Advance(3 * time.Hour)
		laneRuns(t, &lane, 1)

		for i, id := range tasks {
			settledOut(t, h)
			answerTask(t, th, id, "yes")
			ranTimes(t, &in, i+1)
		}

		completes(t, h)
	})

	t.Run("over the task of an iteration", func(t *testing.T) {
		var lane, in atomic.Int32

		def, err := events.NewTimerEventDefinition(nil, nil, durExpr(t, "in-time", 2*time.Hour))
		require.NoError(t, err)

		clk, dist := clocktest.New(dehydrationEpoch), &annCollector{}
		ask := humanNode(t, "ask")
		body := inParallel(t, "body", 3, nil, humanNode(t, "before"), ask,
			countingTask(t, "in", &in, nil))
		bnd, err := events.NewBoundaryEvent("bnd", ask.(flow.ActivityNode), def, true,
			foundation.WithID("bnd"))
		require.NoError(t, err)

		ln := countingTask(t, "lane", &lane, nil)
		end, err := events.NewEndEvent("lane-end", foundation.WithID("lane-end"))
		require.NoError(t, err)

		for _, e := range []flow.Element{bnd, ln, end} {
			require.NoError(t, body.Add(e))
		}

		link(t, bnd, ln)
		link(t, ln, end)

		th, stop := waitEngine(t, "engine", memrepo.New(), clk, membroker.New(), dist,
			inRow(t, "one-task", body))

		defer stop()

		h, err := th.StartLatest("one-task")
		require.NoError(t, err)

		// one iteration gets to the task with the boundary, and only its task is taken
		answered := waitTasks(t, dist, 3)[:1]

		settledOut(t, h)
		answerTask(t, th, answered[0], "yes")
		waitTasks(t, dist, 3, answered...)
		settledOut(t, h)
		clk.Advance(3 * time.Hour)
		laneRuns(t, &lane, 1)

		// each of the others answers both its tasks
		for left := 2; left > 0; left-- {
			for range 2 {
				settledOut(t, h)

				id := waitTasks(t, dist, left, answered...)[left-1]
				answerTask(t, th, id, "yes")
				answered = append(answered, id)
			}

			ranTimes(t, &in, 3-left)
		}

		completes(t, h)
		require.EqualValues(t, 1, lane.Load())
	})
}

// FIX-049 T-10: when enough iterations have completed, the tasks of the others are
// taken back, also of a released instance and while something beside waits.
func TestEnoughIterationsOfAReleasedSubProcess(t *testing.T) {
	for range 20 {
		var in, lane, after atomic.Int32

		dist := &annCollector{}
		body := inParallel(t, "body", 6, []activities.MultiInstanceOption{
			activities.WithCompletionCondition(completedAtLeast(t, 2))},
			humanNode(t, "ask"), countingTask(t, "in", &in, nil))
		wait, err := events.NewIntermediateCatchEvent("wait", sigDef(t, "go"),
			foundation.WithID("wait"))
		require.NoError(t, err)

		p := guarded(t, "enough", body, sigDef(t, "never"), true, &lane,
			subProcess(t, "beside", nil, wait,
				countingTask(t, "after", &after, nil)))
		th, stop := waitEngine(t, "engine", memrepo.New(),
			clocktest.New(dehydrationEpoch), membroker.New(), dist, p)

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		answered := waitTasks(t, dist, 6)[:2]

		for i, id := range answered {
			settledOut(t, h)
			answerTask(t, th, id, "yes")
			ranTimes(t, &in, i+1)
		}

		waitTasks(t, dist, 0, answered...)
		settledOut(t, h)
		require.NoError(t, th.PropagateEvent(context.Background(), sigDef(t, "go")))
		completes(t, h)
		require.EqualValues(t, 2, in.Load())
		require.EqualValues(t, 1, after.Load())
		stop()
	}
}

// FIX-049 T-2, T-15: nested parallel activities survive a restart of the engine while
// they are released, and a second one; no iteration runs twice.
func TestAReleasedSubProcessSurvivesRestarts(t *testing.T) {
	const n = 4

	var (
		in, mid, after atomic.Int32
		id             string
		done           []string
	)

	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	build := func() *process.Process {
		return inRow(t, "restarts", inParallel(t, "outer", 2, nil,
			inParallel(t, "inner", 2, nil, humanNode(t, "ask"),
				countingTask(t, "in", &in, nil)),
			countingTask(t, "mid", &mid, nil)),
			countingTask(t, "after", &after, nil))
	}

	for round := range n {
		dist := &annCollector{}
		store := &storeLink{Repository: repo}
		p := build()
		th, stop := waitEngine(t, fmt.Sprint("engine-", round), store, clk,
			membroker.New(), dist, p)

		if round == 0 {
			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			id = h.ID()
		}

		task := waitTasks(t, dist, n-round, done...)[0]
		done = append(done, task)
		answerTask(t, th, task, "yes")
		ranTimes(t, &in, round+1)

		if round < n-1 {
			require.Eventually(t, func() bool {
				h, ok := th.Instance(id)

				return ok && h.State() == thresher.StateDehydrated &&
					thresher.LoopEnded(h)
			}, 5*time.Second, time.Millisecond, "released again")
		} else {
			require.Eventually(t, func() bool {
				rec, ok, err := repo.Load(context.Background(), id)

				return err == nil && ok &&
					rec.Status == repository.StatusCompleted
			}, 5*time.Second, time.Millisecond)
		}

		crash(store, stop)
		clk.Advance(2 * time.Minute)
	}

	require.EqualValues(t, n, in.Load())
	require.EqualValues(t, 2, mid.Load())
	require.EqualValues(t, 1, after.Load())
}
