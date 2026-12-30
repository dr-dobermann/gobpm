package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// callsEach is a process that calls callee for each of the amounts 1, 2 and 3.
func callsEach(
	t *testing.T, callee *process.Process, sequential bool,
	guard flow.EventDefinition, opts ...options.Option,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("caller", foundation.WithID("each-of-"+callee.ID()),
		data.WithProperties(data.MustProperty("amounts",
			data.MustItemDefinition(values.NewArray(1, 2, 3), foundation.WithID("amounts")),
			data.ReadyDataState)))
	require.NoError(t, err)

	mio := []activities.MultiInstanceOption{
		activities.WithInputCollection("amounts", "amount"),
		activities.WithOutputCollection("results", "result"),
	}
	if sequential {
		mio = append(mio, activities.WithSequential())
	}

	mi, err := activities.NewMultiInstance(mio...)
	require.NoError(t, err)

	ca, err := activities.NewCallActivity("call", callee.ID(),
		append(opts, activities.WithLoop(mi))...)
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)
	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, ca, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, ca)
	link(t, ca, end)

	if guard != nil {
		be, berr := events.NewBoundaryEvent("late", ca, guard, true)
		require.NoError(t, berr)
		late, lerr := events.NewEndEvent("late-end")
		require.NoError(t, lerr)

		require.NoError(t, p.Add(be))
		require.NoError(t, p.Add(late))
		link(t, be, late)
	}

	return p
}

// callsOf waits until the record of an instance has n calls, and returns their children.
func callsOf(t *testing.T, repo repository.Repository, id string, n int) []string {
	t.Helper()

	var ids []string

	require.Eventually(t, func() bool {
		rec, ok, _ := repo.Load(context.Background(), id)
		if !ok {
			return false
		}

		doc, err := checkpoint.Unmarshal(rec.Payload)
		if err != nil || len(doc.Calls) != n {
			return false
		}

		ids = doc.Children()

		for _, c := range ids {
			if crec, saved, _ := repo.Load(context.Background(), c); !saved ||
				crec.Status != repository.StatusActive {
				return false
			}
		}

		return true
	}, 5*time.Second, 5*time.Millisecond, "the calls are recorded")

	return ids
}

func requireRecords(
	t *testing.T, repo repository.Repository, want repository.Status, ids ...string,
) {
	t.Helper()

	for _, id := range ids {
		require.Eventually(t, func() bool {
			rec, ok, _ := repo.Load(context.Background(), id)

			return ok && rec.Status == want
		}, 5*time.Second, 5*time.Millisecond, "the record of %s says %v", id, want)
	}
}

// FIX-096 T-8: the item of each iteration goes to an instance of its own, and what that
// gives comes back into the slot of the iteration.
func TestAnIteratedCallRunsAnInstancePerItem(t *testing.T) {
	for name, sequential := range map[string]bool{"sequential": true, "parallel": false} {
		t.Run(name, func(t *testing.T) {
			callee := scaleCallee(t, "each-"+name, 10)
			caller := callsEach(t, callee, sequential, nil,
				activities.WithParameters(data.Input, ioParam(t, "amount")),
				activities.WithParameters(data.Output, ioParam(t, "result")))

			th, fw, cancel := bootCallEngine(t, "engine", memrepo.New(), time.Minute,
				callee, caller)
			defer cancel()

			h, err := th.StartLatest(caller.ID())
			require.NoError(t, err)

			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()

			state, err := h.WaitCompletion(ctx)
			require.NoError(t, err)
			require.Equal(t, thresher.StateCompleted, state)
			require.Len(t, fw.callStarts(), 3)

			d, err := h.Data().GetData("results")
			require.NoError(t, err)

			col, ok := d.Value().(data.Collection)
			require.True(t, ok)
			require.Equal(t, []any{10, 20, 30}, col.GetAll(ctx))
		})
	}
}

// FIX-096 T-9: an engine that takes over a caller with three running calls goes on with
// the same three instances.
func TestAnotherEngineKeepsTheCallsOfTheIterations(t *testing.T) {
	var gate atomic.Int32

	repo := memrepo.New()
	callee := parkingCallee(t, "each-parks", &gate)
	caller := callsEach(t, callee, false, nil, activities.WithoutParams())

	cord := &storeLink{Repository: repo}
	th, _, cancel := bootCallEngine(t, "engine-1", cord, 80*time.Millisecond,
		callee, caller)
	defer cancel()

	h, err := th.StartLatest(caller.ID())
	require.NoError(t, err)

	ids := callsOf(t, repo, h.ID(), 3)

	cord.cut.Store(true)
	time.Sleep(120 * time.Millisecond)
	gate.Store(1)

	_, fw, cancel2 := bootCallEngine(t, "engine-2", repo, time.Minute, callee, caller)
	defer cancel2()

	requireRecords(t, repo, repository.StatusCompleted, append(ids, h.ID())...)

	var again []string
	for _, f := range fw.callStarts() {
		again = append(again, f.Details[observability.AttrChildInstanceID])
	}

	require.ElementsMatch(t, ids, again)
}

// FIX-096 T-10: an interrupting boundary event ends the called instances of all iterations,
// and their records say so.
func TestAnInterruptionEndsTheCallsOfTheIterations(t *testing.T) {
	for name, sequential := range map[string]bool{"sequential": true, "parallel": false} {
		t.Run(name, func(t *testing.T) {
			var gate atomic.Int32

			repo := memrepo.New()
			callee := parkingCallee(t, "each-late-"+name, &gate)
			caller := callsEach(t, callee, sequential,
				durationDef(t, "late-after", 300*time.Millisecond),
				activities.WithoutParams())

			th, _, cancel := bootCallEngine(t, "engine", repo, time.Minute, callee, caller)
			defer cancel()

			h, err := th.StartLatest(caller.ID())
			require.NoError(t, err)

			running := 3
			if sequential {
				running = 1
			}

			ids := callsOf(t, repo, h.ID(), running)

			requireRecords(t, repo, repository.StatusCompleted, h.ID())
			requireRecords(t, repo, repository.StatusTerminated, ids...)
		})
	}
}
