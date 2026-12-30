package instance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
)

// loopedTask is a task with a loop that declares the given result.
func loopedTask(
	t *testing.T, opts ...activities.StandardLoopOption,
) *activities.UserTask {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	loop, err := activities.NewStandardLoop(loopCondLt(t, 3), opts...)
	require.NoError(t, err)

	ut, err := activities.NewUserTask("ask", activities.WithLoop(loop),
		activities.WithCandidateUsers("alice"),
		activities.WithOutput("result", "string", true),
		activities.WithoutParams())
	require.NoError(t, err)

	return ut
}

func encoded(t *testing.T, v any) json.RawMessage {
	t.Helper()

	raw, err := checkpoint.EncodeValue(context.Background(), "test",
		values.NewVariable(v))
	require.NoError(t, err)

	return raw
}

func TestARecordedResultThatDoesNotFitIsRefused(t *testing.T) {
	array := activities.WithLoopResultArray("all", "result")
	dict := activities.WithLoopResultMap("all", "result", ownerKey(t))

	for name, tc := range map[string]struct {
		opts []activities.StandardLoopOption
		raw  json.RawMessage
	}{
		"none is declared":  {raw: encoded(t, "a")},
		"broken map":        {opts: []activities.StandardLoopOption{dict}, raw: json.RawMessage("{")},
		"a map is declared": {opts: []activities.StandardLoopOption{dict}, raw: encoded(t, "a")},
		"a list is declared": {
			opts: []activities.StandardLoopOption{array}, raw: encoded(t, "a"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr := &track{}

			require.Error(t, tr.restoreIteration(loopedTask(t, tc.opts...),
				&checkpoint.TrackRecord{
					Results: &checkpoint.ResultRecord{Values: tc.raw},
				}))
			require.Nil(t, tr.results.Load())
		})
	}
}

// A result that the record can't hold fails the checkpoint instead of vanishing
// from it.
func TestAResultThatCannotBeRecordedIsAnError(t *testing.T) {
	loop, err := activities.NewStandardLoop(loopCondLt(t, 3),
		activities.WithLoopResultMap("all", "result", ownerKey(t)))
	require.NoError(t, err)

	a := newResultAssembly(loop.Result(), 0)

	a.byKey["k"] = make(chan int)
	_, err = a.record(context.Background(), "t")
	require.Error(t, err)

	a.byKey = map[string]any{"": 1}
	_, err = a.record(context.Background(), "t")
	require.Error(t, err)
}

// A pass that the recorded position counts as done isn't taken for a running one,
// and a record of an earlier engine names no pass at all.
func TestTheRunningPassIsTakenFromTheRecord(t *testing.T) {
	pass := &checkpoint.IterationEntry{Ordinal: 2, TaskID: "t-2"}

	for name, tc := range map[string]struct {
		rec  checkpoint.TrackRecord
		want int
		id   string
		// task is the id that the next pass finds
		task string
	}{
		"running": {rec: checkpoint.TrackRecord{Pass: pass}, want: 2, id: "t-2"},
		"done": {
			rec: checkpoint.TrackRecord{
				Pass: pass, Iteration: &checkpoint.IterationRecord{Completed: 3},
			},
		},
		"earlier engine": {rec: checkpoint.TrackRecord{LoopCounter: 2}},
		"earlier engine, with a position": {
			rec: checkpoint.TrackRecord{LoopCounter: 1, TaskID: "t-1",
				Iteration: &checkpoint.IterationRecord{Completed: 1}},
			want: 1, task: "t-1",
		},
		"still earlier engine": {
			rec: checkpoint.TrackRecord{LoopCounter: 1, TaskID: "t-1",
				MI: &checkpoint.MIRecord{Completed: 1}},
			want: 1, task: "t-1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr := &track{loopCounter: tc.rec.LoopCounter, taskID: tc.rec.TaskID}

			require.NoError(t, tr.restoreIteration(loopedTask(t), &tc.rec))
			require.Equal(t, tc.want, tr.loopCounter)
			require.Equal(t, tc.id, tr.taskIDRegister()[2])

			tr.setLoopCounter(tc.want)
			require.Equal(t, tc.task, tr.taskID)
		})
	}
}

// An iteration that runs again after a restart replaces what it gave before.
// Another one under the same key is a collision, also with a recorded entry.
func TestAnIterationThatRunsAgainReplacesItsResult(t *testing.T) {
	ctx := context.Background()

	strategy := func() *resultAssembly {
		loop, err := activities.NewStandardLoop(loopCondLt(t, 3),
			activities.WithLoopResultMap("all", "result", ownerKey(t),
				activities.ErrorOnKeyRewrite()))
		require.NoError(t, err)

		return newResultAssembly(loop.Result(), 0)
	}

	a := strategy()
	require.NoError(t, a.put(0, "a", 1))
	require.NoError(t, a.put(1, "b", 2))
	require.NoError(t, a.put(1, "c", 3))
	require.Equal(t, map[string]any{"a": 1, "c": 3}, a.byKey)

	rec, err := a.record(ctx, "t")
	require.NoError(t, err)

	restored := strategy()
	require.NoError(t, restored.restore(ctx, rec))
	require.Equal(t, a.byKey, restored.byKey)
	require.NoError(t, restored.put(1, "c", 4))
	require.Error(t, restored.put(2, "a", 5))
}

// The loop answers for the task of a restored pass before the pass runs.
func TestTheTaskOfARestoredPassIsAdopted(t *testing.T) {
	inst, ls, _, _ := fanOutFixture(t)
	inst.td = &countingDist{}
	ctx := context.Background()

	task := loopedTask(t)
	tr := bareTrack(t, inst, task)

	require.NoError(t, tr.restoreIteration(task, &checkpoint.TrackRecord{
		Pass: &checkpoint.IterationEntry{
			Ordinal: 1, TaskID: "t-1",
			Eligible: &checkpoint.TaskEligibility{
				CandidateUsers: []string{"bob"}, CandidateUsersDeclared: true,
			},
		},
	}))

	ls.adoptRestoredTasks(ctx, []*track{tr})

	entry, ok := ls.tasks["t-1"]
	require.True(t, ok)
	require.True(t, entry.adopted)
	require.Equal(t, 1, entry.ord)
	require.Equal(t, []string{"bob"}, entry.eligible.CandidateUsers.IDs,
		"who may act on it was decided when it was announced")

	reply := make(chan taskReply, 1)
	ls.handleTaskRequest(ctx, taskRequest{
		kind: reqComplete, taskID: "t-1", actor: stubActor{id: "bob"},
		reply: reply,
		outputs: []data.Data{data.MustParameter("result",
			data.MustItemAwareElement(
				data.MustItemDefinition(values.NewVariable("ok")),
				data.ReadyDataState))},
	})
	require.NoError(t, (<-reply).err)
	require.Len(t, tr.evtCh, 1)

	ls.onTaskWaiting(ctx, trackEvent{
		kind: evTaskWaiting, track: tr, node: task, taskID: "t-1", ord: 1,
	})
	require.NotContains(t, ls.tasks, "t-1", "it is done, so nobody is asked again")
	require.Equal(t, map[string]map[string]string{task.ID(): {"1": "bob"}},
		inst.iterationOwners.snapshot())
}

// The recorded position stands until the activity reports its own, and is never
// that of another activity.
func TestThePositionBelongsToItsActivity(t *testing.T) {
	inst, ls, node, _ := fanOutFixture(t)
	ctx := context.Background()

	was := checkpoint.IterationRecord{
		Kind: iterKindMISequential, N: 3, Completed: 2, ConditionMet: true,
		Instances: []checkpoint.IterationEntry{{Ordinal: 2}},
	}

	tr := bareTrack(t, inst, node)
	tr.iterRecord = &was

	rec, step, err := trackRecord(ctx, ls, tr, nil)
	require.NoError(t, err)
	require.Same(t, tr.currentStep(), step)
	require.Equal(t, &was, rec.Iteration)

	m := ls.ensureIterMirror(tr, iterKindMISequential)
	require.Equal(t, 2, m.completed)
	require.True(t, m.conditionMet)
	require.Equal(t, was.Instances, m.instances)

	next := bareTrack(t, inst, loopedTask(t))

	rec, _, err = trackRecord(ctx, ls, next, m)
	require.NoError(t, err)
	require.Nil(t, rec.Iteration)
}
