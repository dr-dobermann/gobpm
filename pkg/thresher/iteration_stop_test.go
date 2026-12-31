package thresher_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// approveEach offers a task for each of three items at once. The condition ends the
// activity.
func approveEach(
	t *testing.T, key string, got chan<- string, cond data.FormalExpression,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(activities.WithCompletionCondition(cond),
		activities.WithInputCollection("items", "item"),
		activities.WithOutputCollection("results", "result"))
	require.NoError(t, err)

	ut, err := activities.NewUserTask("approve", activities.WithCandidateUsers("operator"),
		activities.WithOutput("result", "string", true), activities.WithoutParams(),
		activities.WithLoop(mi), foundation.WithID(key+"-approve"))
	require.NoError(t, err)

	return iterCorrAround(t, key, []string{"a", "b", "c"}, ut, reportResults(t, key, got))
}

// offered waits for three tasks that aren't known yet. A task is announced again when the
// instance comes back to memory.
func offered(t *testing.T, dist *annCollector, known ...string) []string {
	t.Helper()

	var ids []string

	require.Eventually(t, func() bool {
		ids = nil

		for _, id := range dist.taskIDs() {
			if !slices.Contains(known, id) && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}

		return len(ids) == 3
	}, 5*time.Second, 5*time.Millisecond)

	return ids
}

// FIX-064 T-2: the completionCondition ends the tasks that are still open.
func TestTheConditionWithdrawsTheOtherTasks(t *testing.T) {
	got, dist := make(chan string, 1), &annCollector{}
	p := approveEach(t, "cw", got, completedAtLeast(t, 1))
	th, _, stop := bootTaskEngine(t, "engine", memrepo.New(), dist, p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	ids := offered(t, dist)
	completeTask(t, th, ids[1])
	served(t, got, "[<nil> ok <nil>]")
	completes(t, h)

	for _, id := range []string{ids[0], ids[2]} {
		require.True(t, dist.isWithdrawn(id))
		require.ErrorContains(t, th.Claim(shortCtx(t), id, utActor{id: "operator"}), "not found")
	}

	require.Len(t, offered(t, dist), 3)
}

// FIX-064 T-3: the same for messages: the next one goes to another instance.
func TestTheConditionEndsTheOtherWaits(t *testing.T) {
	got, broker := make(chan string, 1), membroker.New()
	p := receiveEach(t, "cm", got, []string{"a", "b"},
		activities.WithCompletionCondition(completedAtLeast(t, 1)))
	next := receiveEach(t, "cm-next", got, []string{"a"})
	th := receiveEngine(t, broker, nil, p, next)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)
	confirm(t, broker, "b", "b")
	served(t, got, "[<nil> b]")
	completes(t, h)

	h, err = th.StartLatest(next.ID())
	require.NoError(t, err)
	waitsAt(t, h)
	confirm(t, broker, "a", "a")
	served(t, got, "[a]")
	completes(t, h)
}

// FIX-064 T-4: the engine crashes between the completion that ends the activity and its
// end. The next one offers nothing again.
func TestAnActivityThatIsOverEndsAfterARestart(t *testing.T) {
	got, repo, dist := make(chan string, 1), memrepo.New(), &annCollector{}
	cord := &storeLink{Repository: repo}
	enough := completedAtLeast(t, 1)

	var (
		id      string
		crashed atomic.Bool
	)

	// the first engine loses its store when the position is saved and the condition is
	// asked
	cond := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			if crashed.CompareAndSwap(false, true) {
				savedPosition(t, repo, id, 1)
				cord.cut.Store(true)
			}

			return enough.Evaluate(ctx, ds)
		})

	p := approveEach(t, "cr", got, cond)
	th := bndEngine(t, "engine-1", cord, 80*time.Millisecond, dist, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	id = h.ID()

	ids := offered(t, dist)
	completeTask(t, th, ids[0])
	require.Eventually(t, cord.cut.Load, 5*time.Second, 5*time.Millisecond)

	time.Sleep(120 * time.Millisecond) // the lease is over

	got2, dist2 := make(chan string, 1), &annCollector{}
	bndEngine(t, "engine-2", repo, time.Minute, dist2, approveEach(t, "cr", got2, cond))
	served(t, got2, "[ok <nil> <nil>]")

	fresh := slices.DeleteFunc(dist2.taskIDs(),
		func(id string) bool { return slices.Contains(ids, id) })
	require.Empty(t, fresh)
	require.NotContains(t, dist2.taskIDs(), ids[0])

	for _, id := range ids[1:] {
		require.True(t, dist2.isWithdrawn(id))
	}
}

// FIX-064 T-5: a condition that fails is an incident of the activity. Its open tasks are
// withdrawn, because the retry runs the activity anew.
func TestAFailedConditionWithdrawsTheTasks(t *testing.T) {
	var broken atomic.Bool

	broken.Store(true)

	cond := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
		func(context.Context, data.Source) (data.Value, error) {
			if broken.Load() {
				return nil, errors.New("broken condition")
			}

			return values.NewVariable(false), nil
		})

	got, dist := make(chan string, 1), &annCollector{}
	p := approveEach(t, "cf", got, cond)
	th, _, stop := bootTaskEngine(t, "engine", memrepo.New(), dist, p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	ids := offered(t, dist)
	completeTask(t, th, ids[0])
	require.Eventually(t, func() bool { return len(h.Incidents()) == 1 },
		5*time.Second, 5*time.Millisecond)

	for _, id := range ids[1:] {
		require.True(t, dist.isWithdrawn(id))
		require.ErrorContains(t, th.Claim(shortCtx(t), id, utActor{id: "operator"}), "not found")
	}

	broken.Store(false)
	require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))

	for _, id := range offered(t, dist, ids...) {
		completeTask(t, th, id)
	}

	served(t, got, "[ok ok ok]")
	completes(t, h)
}

// moreDoneThanOpen holds when more iterations are complete than active.
func moreDoneThanOpen() data.FormalExpression {
	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			n := map[string]int{}

			for _, name := range []string{
				data.NumberOfCompletedInstancesName, data.NumberOfActiveInstancesName,
			} {
				d, err := ds.Find(ctx, name)
				if err != nil {
					return nil, err
				}

				n[name], _ = d.Value().Get(ctx).(int)
			}

			return values.NewVariable(n[data.NumberOfCompletedInstancesName] >
				n[data.NumberOfActiveInstancesName]), nil
		})
}

// FIX-064 T-7: an instance leaves memory between two completions. The condition that
// didn't hold before doesn't hold because of it.
func TestAReleaseDoesNotEndTheActivity(t *testing.T) {
	got, dist := make(chan string, 1), &annCollector{}
	p := approveEach(t, "cl", got, moreDoneThanOpen())
	th, _, stop := bootTaskEngine(t, "engine", memrepo.New(), dist, p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	ids := offered(t, dist)

	released := func() {
		t.Helper()
		require.Eventually(t, func() bool { return h.State() == thresher.StateDehydrated },
			5*time.Second, 5*time.Millisecond)
	}

	released()
	completeTask(t, th, ids[0])
	time.Sleep(50 * time.Millisecond) // it comes back to memory first
	released()
	completeTask(t, th, ids[1])
	served(t, got, "[ok ok <nil>]")
	completes(t, h)
}

// FIX-064 T-8: the iterations that the condition has ended are counted as terminated.
func TestTheConditionCountsTheTerminated(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	got, dist := make(chan string, 1), &annCollector{}
	mi, err := activities.NewMultiInstance(
		activities.WithCompletionCondition(completedAtLeast(t, 1)),
		activities.WithInputCollection("items", "item"))
	require.NoError(t, err)

	ut, err := activities.NewUserTask("approve", activities.WithCandidateUsers("operator"),
		activities.WithOutput("result", "string", true), activities.WithoutParams(),
		activities.WithLoop(mi), foundation.WithID("ct-approve"))
	require.NoError(t, err)

	p := iterCorrAround(t, "ct", []string{"a", "b", "c"}, ut,
		reportOf(t, "ct", "RUNTIME/ITERATIONS", got))
	th, _, stop := bootTaskEngine(t, "engine", memrepo.New(), dist, p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	completeTask(t, th, offered(t, dist)[0])
	served(t, got, "map[ct-approve:{mi_parallel 3 1 2}]")
	completes(t, h)
}

// FIX-064 T-9: an activity that has no iteration publishes an empty collection.
func TestAnActivityWithoutIterationsPublishesItsOutput(t *testing.T) {
	got := make(chan string, 1)
	p := receiveEach(t, "ez", got, nil)
	h, err := receiveEngine(t, membroker.New(), nil, p).StartLatest(p.ID())
	require.NoError(t, err)
	served(t, got, "[]")
	completes(t, h)
}
