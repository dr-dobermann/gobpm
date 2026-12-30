package thresher_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// subProcess builds a Sub-Process with the steps in a row.
func subProcess(
	t *testing.T, id string, opts []options.Option, steps ...flow.Element,
) *activities.SubProcess {
	t.Helper()

	sp, err := activities.NewSubProcess(id,
		append([]options.Option{
			foundation.WithID(id)}, opts...)...)
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(id+"-start"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(id+"-end"))
	require.NoError(t, err)

	row := append(append([]flow.Element{start}, steps...), end)

	for _, e := range row {
		require.NoError(t, sp.Add(e))
	}

	for i := range len(row) - 1 {
		link(t, row[i], row[i+1])
	}

	return sp
}

// inRow builds a process with the steps in a row.
func inRow(t *testing.T, key string, steps ...flow.Element) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	row := append(append([]flow.Element{start}, steps...), end)

	for _, e := range row {
		require.NoError(t, p.Add(e))
	}

	for i := range len(row) - 1 {
		link(t, row[i], row[i+1])
	}

	return p
}

// times makes an activity a Multi-Instance.
func times(
	t *testing.T, opts ...activities.MultiInstanceOption,
) []options.Option {
	t.Helper()

	mi, err := activities.NewMultiInstance(opts...)
	require.NoError(t, err)

	return []options.Option{activities.WithLoop(mi)}
}

// openTasks lists the tasks that people have, in the order they were announced.
func openTasks(d *annCollector, answered ...string) []string {
	var open []string

	for _, id := range d.taskIDs() {
		if !d.isWithdrawn(id) && !slices.Contains(open, id) &&
			!slices.Contains(answered, id) {
			open = append(open, id)
		}
	}

	return open
}

// waitTasks waits until people have n tasks beside the answered ones.
func waitTasks(t *testing.T, d *annCollector, n int, answered ...string) []string {
	t.Helper()

	require.Eventually(t, func() bool { return len(openTasks(d, answered...)) == n },
		5*time.Second, time.Millisecond, "%d tasks are open", n)

	return openTasks(d, answered...)
}

// FIX-049 T-5: a Sub-Process that ends while a task beside it waits isn't run again
// after the release.
func TestASubProcessBesideATaskRunsOnce(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for range 20 {
		var inner, after atomic.Int32

		const key = "beside-a-task"

		p, err := process.New(key, foundation.WithID(key))
		require.NoError(t, err)

		start, err := events.NewStartEvent("start", foundation.WithID("start"))
		require.NoError(t, err)

		body := subProcess(t, "body", nil, countingTask(t, "work", &inner, nil))
		next := countingTask(t, "after", &after, nil)
		ask := humanNode(t, "ask")

		for _, e := range []flow.Element{start, body, next, ask} {
			require.NoError(t, p.Add(e))
		}

		link(t, start, body)
		link(t, body, next)
		link(t, start, ask)

		dist := &annCollector{}
		th, stop := waitEngine(t, "engine", memrepo.New(),
			clocktest.New(dehydrationEpoch), membroker.New(), dist, p)

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		settledOut(t, h)
		answerTask(t, th, waitTasks(t, dist, 1)[0], "yes")
		completes(t, h)

		require.EqualValues(t, 1, inner.Load())
		require.EqualValues(t, 1, after.Load())
		stop()
	}
}

// waitingHosts are the activities whose tasks a boundary over them, or the end of the
// instance, takes back; each with the number of its open tasks.
func waitingHosts(t *testing.T) map[string]struct {
	host  flow.ActivityNode
	tasks int
} {
	t.Helper()

	var none atomic.Int32

	iterated := func(opts ...activities.MultiInstanceOption) flow.Element {
		ut, err := activities.NewUserTask("ask",
			append(times(t, append(opts,
				activities.WithCardinality(mixCard(t, 3)))...),
				activities.WithCandidateUsers("operator"),
				activities.WithOutput("result", "string", true),
				activities.WithoutParams(), foundation.WithID("ask"))...)
		require.NoError(t, err)

		return ut
	}

	return map[string]struct {
		host  flow.ActivityNode
		tasks int
	}{
		"plain": {subProcess(t, "body", nil, humanNode(t, "ask")), 1},
		"sequential": {subProcess(t, "body",
			times(t, activities.WithSequential(),
				activities.WithCardinality(mixCard(t, 3))),
			humanNode(t, "ask"), countingTask(t, "in", &none, nil)), 1},
		"parallel": {inParallel(t, "body", 3, nil, humanNode(t, "ask"),
			countingTask(t, "in", &none, nil)), 3},
		"a parallel task inside":   {subProcess(t, "body", nil, iterated()), 3},
		"a sequential task inside": {subProcess(t, "body", nil, iterated(activities.WithSequential())), 1},
	}
}

// FIX-049 T-6: the tasks of a released instance are taken back when their activity is
// canceled.
func TestACanceledActivityTakesItsTasksBack(t *testing.T) {
	for _, how := range []string{"a boundary", "Cancel"} {
		for name, c := range waitingHosts(t) {
			t.Run(how+", "+name, func(t *testing.T) {
				var lane atomic.Int32

				clk, dist := clocktest.New(dehydrationEpoch), &annCollector{}
				// the task beside keeps the instance alive after the boundary
				p := guarded(t, "takes-back", c.host,
					timerAt(t, dehydrationEpoch.Add(2*time.Hour)), true, &lane,
					humanNode(t, "beside"))
				th, _ := waitEngine(t, "engine", memrepo.New(), clk,
					membroker.New(), dist, p)

				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)

				open := waitTasks(t, dist, c.tasks+1)
				settledOut(t, h)

				want := thresher.StateCompleted

				if how == "Cancel" {
					want = thresher.StateTerminated

					_, err = h.Cancel(shortCtx(t))
					require.NoError(t, err)
				} else {
					clk.Advance(3 * time.Hour)
					laneRuns(t, &lane, 1)
					answerTask(t, th, waitTasks(t, dist, 1)[0], "yes")
				}

				st, err := h.WaitCompletion(shortCtx(t))
				require.NoError(t, err)
				require.Equal(t, want, st)
				for _, id := range open {
					require.True(t, dist.isWithdrawn(id))
					require.Error(t, th.Claim(shortCtx(t), id, utActor{id: "operator"}))
				}
			})
		}
	}
}

// readsAll builds a step that keeps the elements of the collection all.
func readsAll(t *testing.T, got *atomic.Value) flow.Element {
	t.Helper()

	op, err := gooper.New("read", func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		d, err := r.GetData("all")
		if err != nil {
			return nil, err
		}

		c, ok := d.Value().(data.Collection)
		if !ok {
			return nil, fmt.Errorf("%T isn't a collection", d.Value())
		}

		got.Store(fmt.Sprint(c.GetAll(ctx)))

		return nil, nil
	})
	require.NoError(t, err)

	st, err := activities.NewServiceTask("read", op, activities.WithoutParams(),
		foundation.WithID("read"))
	require.NoError(t, err)

	return st
}

// answersByOrdinal builds a step that keeps the answer of each iteration.
func answersByOrdinal(t *testing.T, got *sync.Map) flow.Element {
	t.Helper()

	op, err := gooper.New("keep", func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		answer, err := r.GetData("result")
		if err != nil {
			return nil, err
		}

		ord, err := r.GetData("loopCounter")
		if err != nil {
			return nil, err
		}

		if _, twice := got.LoadOrStore(ord.Value().Get(ctx),
			answer.Value().Get(ctx)); twice {
			return nil, errors.New("the iteration has run already")
		}

		return nil, nil
	})
	require.NoError(t, err)

	st, err := activities.NewServiceTask("keep", op, activities.WithoutParams(),
		foundation.WithID("keep"))
	require.NoError(t, err)

	return st
}

// recordedResults tells how many iterations the record of an instance has as
// completed.
func recordedResults(t *testing.T, repo repository.Repository, id string) int {
	t.Helper()

	rec, ok, err := repo.Load(context.Background(), id)
	require.NoError(t, err)

	if !ok {
		return 0
	}

	doc, err := checkpoint.Unmarshal(rec.Payload)
	require.NoError(t, err)

	for _, tr := range doc.Tracks {
		if tr.Iteration != nil {
			return tr.Iteration.Completed
		}
	}

	return 0
}

// iterationOf reads from the record in which iteration of the Sub-Process body a task
// waits.
func iterationOf(t *testing.T, repo repository.Repository, id, taskID string) int {
	t.Helper()

	var (
		path string
		err  error
	)

	// a failure is told outside: the condition runs on a goroutine of its own
	require.Eventually(t, func() bool {
		path, err = scopeOfTask(repo, id, taskID)

		return path != "" || err != nil
	}, 5*time.Second, time.Millisecond, "the task is recorded")
	require.NoError(t, err)

	_, last, found := strings.Cut(path, "/sp-body-")
	require.True(t, found, path)

	ord, err := strconv.Atoi(last)
	require.NoError(t, err)

	return ord
}

// scopeOfTask reads the scope of a task from the record; it is empty until the task is
// recorded.
func scopeOfTask(repo repository.Repository, id, taskID string) (string, error) {
	rec, ok, err := repo.Load(context.Background(), id)
	if err != nil || !ok {
		return "", err
	}

	doc, err := checkpoint.Unmarshal(rec.Payload)
	if err != nil {
		return "", err
	}

	for _, tr := range doc.Tracks {
		if tr.TaskID == taskID {
			return tr.ScopePath, nil
		}
	}

	return "", nil
}

// FIX-049 T-8, T-9: the results of the iterations are at their ordinals after a
// release and a restart between any two of them; one that never ran has an empty slot.
func TestTheResultsOfASubProcessSurviveARestart(t *testing.T) {
	const n = 3

	for name, c := range map[string]struct {
		mi     []activities.MultiInstanceOption
		answer []int // the ordinals of the iterations, in the order of the answers
	}{
		"parallel":             {nil, []int{0, 1, 2}},
		"parallel, last first": {nil, []int{2, 1, 0}},
		"sequential": {[]activities.MultiInstanceOption{
			activities.WithSequential()}, []int{0, 1, 2}},
		"sequential, ends early": {[]activities.MultiInstanceOption{
			activities.WithSequential(),
			activities.WithCompletionCondition(completedAtLeast(t, 2))},
			[]int{0, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				got  atomic.Value
				kept sync.Map
				id   string
				done []string
			)

			repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
			opts := append([]activities.MultiInstanceOption{
				activities.WithCardinality(mixCard(t, n)),
				activities.WithOutputCollection("all", "result")}, c.mi...)
			p := inRow(t, "results", subProcess(t, "body", times(t, opts...),
				humanNode(t, "ask"), answersByOrdinal(t, &kept)),
				readsAll(t, &got))

			want := make([]any, n)

			for round, ord := range c.answer {
				dist := &annCollector{}
				store := &storeLink{Repository: repo}
				th, stop := waitEngine(t, fmt.Sprint("engine-", round), store, clk,
					membroker.New(), dist, p)

				if round == 0 {
					h, err := th.StartLatest(p.ID())
					require.NoError(t, err)

					id = h.ID()
				}

				open := 1
				if c.mi == nil {
					open = n - round
				}

				tasks := waitTasks(t, dist, open, done...)
				task := tasks[0]

				if c.mi == nil {
					at := slices.IndexFunc(tasks, func(task string) bool {
						return iterationOf(t, repo, id, task) == ord
					})
					require.GreaterOrEqual(t, at, 0)
					task = tasks[at]
				}

				want[ord] = fmt.Sprint("a", round)
				done = append(done, task)
				answerTask(t, th, task, fmt.Sprint("a", round))

				if round == len(c.answer)-1 {
					break
				}

				require.Eventually(t, func() bool {
					return recordedResults(t, repo, id) == round+1
				}, 5*time.Second, time.Millisecond, "the result is recorded")

				h, known := th.Instance(id)
				require.True(t, known)
				settledOut(t, h)
				crash(store, stop)
				clk.Advance(2 * time.Minute)
			}

			require.Eventually(t, func() bool { return got.Load() != nil },
				5*time.Second, time.Millisecond)

			for i := range c.answer {
				answer, _ := kept.Load(i)
				require.Equal(t, want[i], answer, "the answer to the iteration %d", i)
			}

			require.Equal(t, fmt.Sprint(want), got.Load())
		})
	}
}
