package thresher_test

// FIX-047 — a fork straight into a node that waits, and what a restart does with
// the job of an external worker.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/adhoc"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/tasks"
	"github.com/dr-dobermann/gobpm/pkg/tasks/localdispatcher"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

const forkTopic = tasks.Topic("fork-topic")

// forkInto builds start with one flow into each of the nodes that mk returns, and
// an end behind each.
func forkInto(
	t *testing.T, key string, mk func(t *testing.T, id string) flow.Element,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)
	require.NoError(t, p.Add(start))

	for _, id := range []string{key + "-a", key + "-b"} {
		node := mk(t, id)

		end, err := events.NewEndEvent("end", foundation.WithID(id+"-end"))
		require.NoError(t, err)

		require.NoError(t, p.Add(node))
		require.NoError(t, p.Add(end))
		link(t, start, node)
		link(t, node, end)
	}

	return p
}

func humanNode(t *testing.T, id string) flow.Element {
	t.Helper()

	ut, err := activities.NewUserTask(id,
		activities.WithCandidateUsers("operator"),
		activities.WithOutput("result", "string", true),
		activities.WithoutParams(), foundation.WithID(id))
	require.NoError(t, err)

	return ut
}

func workerNode(t *testing.T, id string) flow.Element {
	t.Helper()

	st, err := activities.NewServiceTask(id,
		service.MustOperation(id+"-op", nil, nil, nil),
		activities.WithWorker(string(forkTopic)),
		activities.WithoutParams(), foundation.WithID(id))
	require.NoError(t, err)

	return st
}

func catchNode(
	mk func(t *testing.T, id string) flow.EventDefinition,
) func(*testing.T, string) flow.Element {
	return func(t *testing.T, id string) flow.Element {
		t.Helper()

		c, err := events.NewIntermediateCatchEvent(id, mk(t, id),
			foundation.WithID(id))
		require.NoError(t, err)

		return c
	}
}

func forkEngine(
	t *testing.T, name string, repo repository.Repository, clk *clocktest.Clock,
	dist *annCollector, disp tasks.WorkerDispatcher, procs ...*process.Process,
) *thresher.Thresher {
	t.Helper()

	opts := []thresher.Option{
		thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
		thresher.WithClock(clk), thresher.WithTaskDistributor(dist),
		thresher.WithWorkerDispatcher(disp),
		thresher.WithMessageBroker(membroker.New()),
		thresher.WithEngineGroup("fork"), thresher.WithLeaseTTL(time.Minute),
	}
	if repo != nil {
		opts = append(opts, thresher.WithRepository(repo))
	}

	th, err := thresher.New(name, opts...)
	require.NoError(t, err)

	for _, p := range procs {
		_, err = th.RegisterProcess(p)
		require.NoError(t, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, th.Run(ctx))

	return th
}

func TestAForkIntoWaitingNodesLeavesTheInstanceAlive(t *testing.T) {
	var (
		hit   atomic.Bool
		flag  bool
		evals int
	)

	callee := longTimerProc(t, "fork-callee",
		dehydrationEpoch.Add(2*time.Hour), &hit)

	kinds := map[string]func(*testing.T, string) flow.Element{
		"human task":  humanNode,
		"worker task": workerNode,
		"call": func(t *testing.T, id string) flow.Element {
			c, err := activities.NewCallActivity(id, callee.ID(),
				foundation.WithID(id))
			require.NoError(t, err)

			return c
		},
		"message": catchNode(func(t *testing.T, id string) flow.EventDefinition {
			return events.MustMessageEventDefinition(
				bpmncommon.MustMessage(id, data.MustItemDefinition(
					values.NewVariable(""), foundation.WithID(id+"-in"))), nil)
		}),
		"signal": catchNode(func(t *testing.T, id string) flow.EventDefinition {
			return sigDef(t, id)
		}),
		"timer": catchNode(func(t *testing.T, _ string) flow.EventDefinition {
			d, err := events.NewTimerEventDefinition(
				timeExpr(t, dehydrationEpoch.Add(2*time.Hour)), nil, nil)
			require.NoError(t, err)

			return d
		}),
		"conditional": catchNode(func(t *testing.T, _ string) flow.EventDefinition {
			d, err := events.NewConditionalEventDefinition(
				condFlagExpr(t, &flag, &evals))
			require.NoError(t, err)

			return d
		}),
	}

	for name, mk := range kinds {
		for store, repo := range map[string]repository.Repository{
			"volatile": nil, "stored": memrepo.New(),
		} {
			t.Run(name+"/"+store, func(t *testing.T) {
				p := forkInto(t, "fork-alive", mk)
				th := forkEngine(t, "engine-fa", repo,
					clocktest.New(dehydrationEpoch), &annCollector{},
					localdispatcher.New(nil, 0), callee, p)

				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					// it leaves memory only when both branches wait
					if h.State() == thresher.StateDehydrated {
						return true
					}

					waits := 0

					for _, tok := range h.Tokens() {
						if tok.State == thresher.TokenWaitForEvent {
							waits++
						}
					}

					return waits == 2
				}, 5*time.Second, 5*time.Millisecond, "both branches wait")

				st, err := h.Cancel(shortCtx(t))
				require.NoError(t, err)
				require.Equal(t, thresher.StateTerminated, st)
			})
		}
	}
}

func TestForkedHumanTasksAreCompleted(t *testing.T) {
	dist := &annCollector{}
	p := forkInto(t, "fork-human", humanNode)
	th := forkEngine(t, "engine-fh", nil, clocktest.New(dehydrationEpoch), dist,
		localdispatcher.New(nil, 0), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return dist.count() == 2 },
		5*time.Second, 5*time.Millisecond)

	for _, id := range dist.taskIDs() {
		completeTask(t, th, id)
	}

	st, err := h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
}

func taskResult(t *testing.T) []data.Data {
	t.Helper()

	return []data.Data{data.MustParameter("result", data.MustItemAwareElement(
		data.MustItemDefinition(values.NewVariable("ok")), data.ReadyDataState))}
}

func completeTask(t *testing.T, th *thresher.Thresher, id string) {
	t.Helper()

	require.NoError(t, th.Claim(context.Background(), id,
		utActor{id: "operator"}))
	require.NoError(t, th.Complete(context.Background(), id,
		utActor{id: "operator"}, taskResult(t)))
}

// fetchJobs takes n jobs of the fork's topic, in the order of their ids.
func fetchJobs(t *testing.T, d tasks.WorkerDispatcher, n int) []tasks.JobID {
	t.Helper()

	var ids []tasks.JobID

	for len(ids) < n {
		jobs, err := d.FetchAndLock(shortCtx(t), "w",
			[]tasks.Topic{forkTopic}, time.Minute)
		require.NoError(t, err)

		for _, j := range jobs {
			ids = append(ids, j.ID)
		}
	}

	slices.Sort(ids)

	return ids
}

func TestAJobInFlightIsEnqueuedAgainAfterARestart(t *testing.T) {
	repo := memrepo.New()
	p := forkInto(t, "fork-job", workerNode)

	first := localdispatcher.New(nil, 0)
	th := forkEngine(t, "engine-1", repo, clocktest.New(dehydrationEpoch),
		&annCollector{}, first, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	before := fetchJobs(t, first, 2)

	// both jobs are in the record: it is written after the event that parks
	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok &&
			slices.IndexFunc(before, func(id tasks.JobID) bool {
				return !bytes.Contains(rec.Payload, []byte(id))
			}) == -1
	}, 5*time.Second, 5*time.Millisecond)

	second := localdispatcher.New(nil, 0)
	th2 := forkEngine(t, "engine-2", repo,
		clocktest.New(dehydrationEpoch.Add(time.Hour)), &annCollector{}, second, p)

	after := fetchJobs(t, second, 2)
	require.Equal(t, before, after, "the job is the same for its worker")

	for _, id := range after {
		require.NoError(t, second.Complete(shortCtx(t), id, "w", nil))
	}

	h2, ok := th2.Instance(h.ID())
	require.True(t, ok)

	st, err := h2.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
}

// The queue outlives the first engine, and a worker is at the jobs all the time.
func TestAJobInASurvivingQueueIsKept(t *testing.T) {
	repo := memrepo.New()
	p := forkInto(t, "fork-queue", workerNode)
	queue := localdispatcher.New(nil, 0)

	th := forkEngine(t, "engine-1", repo, clocktest.New(dehydrationEpoch),
		&annCollector{}, queue, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	jobs := fetchJobs(t, queue, 2)
	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok &&
			bytes.Contains(rec.Payload, []byte(jobs[0])) &&
			bytes.Contains(rec.Payload, []byte(jobs[1]))
	}, 5*time.Second, 5*time.Millisecond)

	th2 := forkEngine(t, "engine-2", repo,
		clocktest.New(dehydrationEpoch.Add(time.Hour)), &annCollector{}, queue, p)

	h2, ok := th2.Instance(h.ID())
	require.True(t, ok)

	for _, id := range jobs {
		require.NoError(t, queue.Complete(shortCtx(t), id, "w", nil))
	}

	st, err := h2.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
	require.Empty(t, h2.Incidents())
}

// refusingDispatcher takes no job.
type refusingDispatcher struct{ tasks.WorkerDispatcher }

func (refusingDispatcher) Enqueue(context.Context, tasks.Job) error {
	return errors.New("the queue is full")
}

func TestARefusedJobOfAForkIsAnIncident(t *testing.T) {
	p := forkInto(t, "fork-refused", workerNode)
	th := forkEngine(t, "engine-fr", nil, clocktest.New(dehydrationEpoch),
		&annCollector{}, refusingDispatcher{localdispatcher.New(nil, 0)}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return h.OpenIncidents() == 2 },
		5*time.Second, 5*time.Millisecond)
}

func TestTasksInARowHaveTheirOwnIDs(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	const key = "tasks-in-a-row"

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	first, second := humanNode(t, key+"-1"), humanNode(t, key+"-2")

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, first, second, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, first)
	link(t, first, second)
	link(t, second, end)

	dist := &annCollector{}
	th := forkEngine(t, "engine-tr", nil, clocktest.New(dehydrationEpoch), dist,
		localdispatcher.New(nil, 0), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return dist.count() == 1 },
		5*time.Second, 5*time.Millisecond)

	done := dist.taskIDs()[0]
	completeTask(t, th, done)

	require.Eventually(t, func() bool { return dist.count() == 2 },
		5*time.Second, 5*time.Millisecond)
	require.NotEqual(t, done, dist.taskIDs()[1])
	require.Error(t, th.Complete(context.Background(), done,
		utActor{id: "operator"}, taskResult(t)),
		"a repeated completion doesn't reach the next task")
	require.Equal(t, thresher.StateActive, h.State())
}

// savedPayloads keeps every record that is written.
type savedPayloads struct {
	repository.Repository
	mu    sync.Mutex
	saved [][]byte
}

func (r *savedPayloads) Save(
	ctx context.Context, rec repository.InstanceRecord,
) error {
	r.mu.Lock()
	r.saved = append(r.saved, bytes.Clone(rec.Payload))
	r.mu.Unlock()

	return r.Repository.Save(ctx, rec)
}

// A record that knew one branch of a fork and not the other would lose the other
// at a restart (ADR-033, §2.2).
func TestARecordKnowsAllBranchesOfAFork(t *testing.T) {
	repo := &savedPayloads{Repository: memrepo.New()}
	dist := &annCollector{}
	p := forkInto(t, "fork-record", humanNode)
	th := forkEngine(t, "engine-rec", repo, clocktest.New(dehydrationEpoch),
		dist, localdispatcher.New(nil, 0), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return dist.count() == 2 && thresher.LoopEnded(h)
	}, 5*time.Second, 5*time.Millisecond)

	repo.mu.Lock()
	defer repo.mu.Unlock()

	both := 0

	for _, payload := range repo.saved {
		a := bytes.Contains(payload, []byte(`"fork-record-a"`))
		b := bytes.Contains(payload, []byte(`"fork-record-b"`))
		require.Equal(t, a, b, "%s", payload)

		if a {
			both++
		}
	}

	require.Positive(t, both)
}

// A branch that is born on a waiting node reports nothing when it parks, and the
// other branch may be busy for long. What the first waits for is recorded at once.
func TestAForkRecordsWhatABranchIsBornWaitingFor(t *testing.T) {
	gate := make(chan struct{})
	defer close(gate)

	disp := localdispatcher.New(nil, 0)
	repo := memrepo.New()
	busy := true
	p := forkInto(t, "fork-born", func(t *testing.T, id string) flow.Element {
		if !busy {
			return workerNode(t, id)
		}

		busy = false

		op, err := gooper.New(id,
			func(context.Context, service.DataReader, *data.ItemDefinition,
			) (*data.ItemDefinition, error) {
				<-gate

				return nil, nil
			})
		require.NoError(t, err)

		st, err := activities.NewServiceTask(id, op,
			activities.WithoutParams(), foundation.WithID(id))
		require.NoError(t, err)

		return st
	})
	th := forkEngine(t, "engine-born", repo, clocktest.New(dehydrationEpoch),
		&annCollector{}, disp, p)

	// either branch may be the one that goes on with the token, so the fork is
	// made several times
	for range 10 {
		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		job := fetchJobs(t, disp, 1)[0]

		require.Eventually(t, func() bool {
			rec, ok, err := repo.Load(context.Background(), h.ID())

			return err == nil && ok && bytes.Contains(rec.Payload, []byte(job))
		}, 5*time.Second, 5*time.Millisecond)
	}
}

// iteratedWorker is a worker task that runs three times, one after another.
func iteratedWorker(
	t *testing.T, id string, lc activities.LoopCharacteristics,
) flow.Element {
	t.Helper()

	st, err := activities.NewServiceTask(id,
		service.MustOperation(id+"-op", nil, nil, nil),
		activities.WithWorker(string(forkTopic)), activities.WithLoop(lc),
		activities.WithoutParams(), foundation.WithID(id))
	require.NoError(t, err)

	return st
}

// iterations are the kinds of iteration that run one pass at a time.
func iterations(t *testing.T) map[string]activities.LoopCharacteristics {
	t.Helper()

	always := goexpr.Must(nil,
		data.MustItemDefinition(values.NewVariable(false)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(true), nil
		})

	loop, err := activities.NewStandardLoop(always, activities.WithLoopMaximum(3))
	require.NoError(t, err)

	mi, err := activities.NewMultiInstance(activities.WithSequential(),
		activities.WithCardinality(goexpr.Must(nil,
			data.MustItemDefinition(values.NewVariable(0)),
			func(context.Context, data.Source) (data.Value, error) {
				return values.NewVariable(3), nil
			})))
	require.NoError(t, err)

	return map[string]activities.LoopCharacteristics{
		"loop": loop, "sequential": mi,
	}
}

// Each pass of an iterated worker task has one job, whichever way the token came.
// The pass that a restart interrupts keeps the id of its job, and no other does.
func TestAnIteratedWorkerTaskHasAJobForEachPass(t *testing.T) {
	for name, lc := range iterations(t) {
		t.Run(name, func(t *testing.T) {
			repo := memrepo.New()
			key := "fork-iterated-" + name
			p := forkInto(t, key, func(t *testing.T, id string) flow.Element {
				return iteratedWorker(t, id, lc)
			})

			d := localdispatcher.New(nil, 0)
			th := forkEngine(t, "engine-1", repo, clocktest.New(dehydrationEpoch),
				&annCollector{}, d, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			seen := map[tasks.JobID]bool{}
			pass := func(d tasks.WorkerDispatcher) []tasks.JobID {
				jobs := fetchJobs(t, d, 2)
				require.Len(t, jobs, 2, "a job for the pass of each branch")

				for _, id := range jobs {
					require.False(t, seen[id], "a pass has a job of its own")
					seen[id] = true
				}

				return jobs
			}

			for _, id := range pass(d) {
				require.NoError(t, d.Complete(shortCtx(t), id, "w", nil))
			}

			second := pass(d)
			require.Eventually(t, func() bool {
				rec, ok, err := repo.Load(context.Background(), h.ID())

				return err == nil && ok &&
					bytes.Contains(rec.Payload, []byte(second[0])) &&
					bytes.Contains(rec.Payload, []byte(second[1]))
			}, 5*time.Second, 5*time.Millisecond)

			d2 := localdispatcher.New(nil, 0)
			th2 := forkEngine(t, "engine-2", repo,
				clocktest.New(dehydrationEpoch.Add(time.Hour)),
				&annCollector{}, d2, p)

			require.Equal(t, second, fetchJobs(t, d2, 2))

			for _, id := range second {
				require.NoError(t, d2.Complete(shortCtx(t), id, "w", nil))
			}

			for _, id := range pass(d2) {
				require.NoError(t, d2.Complete(shortCtx(t), id, "w", nil))
			}

			h2, ok := th2.Instance(h.ID())
			require.True(t, ok)

			st, err := h2.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateCompleted, st)
		})
	}
}

// The passes of a loop are counted from its own first one.
func TestLoopsInARowRunAllTheirPasses(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	const key = "loops-in-a-row"

	loop := iterations(t)["loop"]

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	first := iteratedWorker(t, key+"-1", loop)
	second := iteratedWorker(t, key+"-2", loop)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, first, second, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, first)
	link(t, first, second)
	link(t, second, end)

	disp := localdispatcher.New(nil, 0)
	th := forkEngine(t, "engine-lr", nil, clocktest.New(dehydrationEpoch),
		&annCollector{}, disp, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	for range 6 {
		require.Equal(t, thresher.StateActive, h.State())
		require.NoError(t, disp.Complete(shortCtx(t), fetchJobs(t, disp, 1)[0],
			"w", nil))
	}

	st, err := h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
}

// An activity that a host starts by hand may wait from its birth, and what it waits
// for is recorded at once.
func TestAnActivityStartedByHandIsRecorded(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	const key = "by-hand"

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	triage, err := activities.NewSubProcess("triage",
		activities.WithAdHoc(&handRouter{}), activities.WithAdHocManualSelection(),
		foundation.WithID(key+"-triage"))
	require.NoError(t, err)
	require.NoError(t, triage.Add(workerNode(t, key+"-job")))

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, triage, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, triage)
	link(t, triage, end)

	repo := memrepo.New()
	disp := localdispatcher.New(nil, 0)
	th := forkEngine(t, "engine-hand", repo, clocktest.New(dehydrationEpoch),
		&annCollector{}, disp, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	ah, err := h.AdHoc(triage.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return ah.Activate(shortCtx(t), key+"-job") == nil
	}, 5*time.Second, 5*time.Millisecond)

	job := fetchJobs(t, disp, 1)[0]
	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok && bytes.Contains(rec.Payload, []byte(job))
	}, 5*time.Second, 5*time.Millisecond)
}

// handRouter offers the job once.
type handRouter struct{ offered atomic.Bool }

func (r *handRouter) Next(context.Context, adhoc.State) ([]string, error) {
	if r.offered.Swap(true) {
		return nil, nil
	}

	return []string{"by-hand-job"}, nil
}

// ownResult keys an iteration by what it has given.
func ownResult(t *testing.T) data.FormalExpression {
	t.Helper()

	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, src data.Source) (data.Value, error) {
			d, err := src.Find(ctx, "result")
			if err != nil {
				return nil, err
			}

			return values.NewVariable(d.Value().Get(ctx)), nil
		})
}

// answerTask completes the task id with the answer.
func answerTask(t *testing.T, th *thresher.Thresher, id, answer string) {
	t.Helper()

	actor := utActor{id: "operator"}
	require.NoError(t, th.Claim(shortCtx(t), id, actor))
	require.NoError(t, th.Complete(shortCtx(t), id, actor,
		[]data.Data{data.MustParameter("result", data.MustItemAwareElement(
			data.MustItemDefinition(values.NewVariable(answer)),
			data.ReadyDataState))}))
}

// iteratedHuman builds start, a human task with three iterations and an end.
func iteratedHuman(
	t *testing.T, key string, lc activities.LoopCharacteristics,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	ask, err := activities.NewUserTask("ask",
		activities.WithCandidateUsers("operator"),
		activities.WithOutput("result", "string", true),
		activities.WithoutParams(), activities.WithLoop(lc),
		foundation.WithID(key+"-ask"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, ask, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, ask)
	link(t, ask, end)

	return p
}

// An iterated human task lets its instance leave memory after each answer. The
// result that it declares has the answers of all iterations, and each task keeps
// its id, also in another engine.
func TestAnIteratedHumanTaskKeepsWhatItHasGot(t *testing.T) {
	always := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(true), nil
		})

	loop := func(o ...activities.StandardLoopOption) activities.LoopCharacteristics {
		l, err := activities.NewStandardLoop(always,
			append(o, activities.WithLoopMaximum(3))...)
		require.NoError(t, err)

		return l
	}

	multi := func(o ...activities.MultiInstanceOption) activities.LoopCharacteristics {
		m, err := activities.NewMultiInstance(append(o,
			activities.WithCardinality(goexpr.Must(nil,
				data.MustItemDefinition(values.NewVariable(0)),
				func(context.Context, data.Source) (data.Value, error) {
					return values.NewVariable(3), nil
				})))...)
		require.NoError(t, err)

		return m
	}

	list := []any{"a0", "a1", "a2"}
	dict := map[string]any{"a0": "a0", "a1": "a1", "a2": "a2"}

	for name, tc := range map[string]struct {
		lc   activities.LoopCharacteristics
		want any
		// parallel iterations are announced together
		parallel bool
	}{
		"loop": {lc: loop()},
		"loop, array": {
			lc: loop(activities.WithLoopResultArray("all", "result")), want: list,
		},
		"loop, map": {
			lc: loop(activities.WithLoopResultMap("all", "result", ownResult(t),
				activities.ErrorOnKeyRewrite())),
			want: dict,
		},
		"sequential": {lc: multi(activities.WithSequential())},
		"parallel":   {lc: multi(), parallel: true},
		"parallel, array": {
			lc: multi(activities.WithOutputCollection("all", "result")), want: list,
			parallel: true,
		},
		"sequential, map": {
			lc: multi(activities.WithSequential(),
				activities.WithResultMap("all", "result", ownResult(t),
					activities.ErrorOnKeyRewrite())),
			want: dict,
		},
		"parallel, map": {
			lc: multi(activities.WithResultMap("all", "result", ownResult(t),
				activities.ErrorOnKeyRewrite())),
			want: dict, parallel: true,
		},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart %t", name, restart), func(t *testing.T) {
				repo := memrepo.New()
				p := iteratedHuman(t, "iterated-human", tc.lc)
				dist := &annCollector{}

				th := forkEngine(t, "engine-1", repo,
					clocktest.New(dehydrationEpoch), dist,
					localdispatcher.New(nil, 0), p)

				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)

				seen := map[string]bool{}
				asked := func() []string {
					var fresh []string

					for _, id := range dist.taskIDs() {
						if !seen[id] && !slices.Contains(fresh, id) {
							fresh = append(fresh, id)
						}
					}

					return fresh
				}

				for i := range 3 {
					open := 1
					if tc.parallel {
						open = 3 - i
					}

					require.Eventually(t, func() bool {
						rec, ok, err := repo.Load(context.Background(), h.ID())

						return err == nil && ok && len(asked()) == open &&
							thresher.LoopEnded(h) &&
							(i == 0 || tc.want == nil || bytes.Contains(
								rec.Payload, fmt.Appendf(nil, "a%d", i-1)))
					}, 5*time.Second, time.Millisecond)

					ids := asked()

					if restart && i > 0 {
						dist = &annCollector{}
						th = forkEngine(t, fmt.Sprintf("engine-%d", i+1), repo,
							clocktest.New(dehydrationEpoch.Add(
								time.Duration(i)*time.Hour)), dist,
							localdispatcher.New(nil, 0), p)

						require.Eventually(t, func() bool {
							return len(asked()) == open
						}, 5*time.Second, time.Millisecond)
						require.ElementsMatch(t, ids, asked(),
							"a task keeps its id")

						var ok bool

						h, ok = th.Instance(h.ID())
						require.True(t, ok)
					}

					seen[ids[0]] = true
					answerTask(t, th, ids[0], fmt.Sprintf("a%d", i))
				}

				st, err := h.WaitCompletion(shortCtx(t))
				require.NoError(t, err)
				require.Equal(t, thresher.StateCompleted, st)

				if tc.want == nil {
					return
				}

				d, err := h.Data().GetData("all")
				require.NoError(t, err)

				if c, ok := d.Value().(data.Collection); ok {
					require.Equal(t, tc.want, c.GetAll(context.Background()))

					return
				}

				require.Equal(t, tc.want, d.Value().Get(context.Background()))
			})
		}
	}
}

// A position outlives any number of engines: nothing that is done is done again,
// and an iterated activity doesn't take over the position of the one before it.
func TestAnIterationGoesOnAfterManyRestarts(t *testing.T) {
	loop := iterations(t)["loop"]
	seq := iterations(t)["sequential"]

	ask := func(t *testing.T, id string, o ...options.Option) flow.Element {
		t.Helper()

		ut, err := activities.NewUserTask(id, append(o,
			activities.WithCandidateUsers("operator"),
			activities.WithOutput("result", "string", true),
			activities.WithoutParams(), foundation.WithID(id))...)
		require.NoError(t, err)

		return ut
	}

	sub := func(t *testing.T, id string, lc activities.LoopCharacteristics) flow.Element {
		t.Helper()

		sp, err := activities.NewSubProcess(id, activities.WithLoop(lc),
			foundation.WithID(id))
		require.NoError(t, err)

		start, err := events.NewStartEvent("start", foundation.WithID(id+"-start"))
		require.NoError(t, err)

		end, err := events.NewEndEvent("end", foundation.WithID(id+"-end"))
		require.NoError(t, err)

		in := ask(t, id+"-ask")

		for _, e := range []flow.Element{start, in, end} {
			require.NoError(t, sp.Add(e))
		}

		link(t, start, in)
		link(t, in, end)

		return sp
	}

	for name, tc := range map[string]struct {
		nodes   func(t *testing.T) []flow.Element
		answers int
		// quiet answers come before the first restart
		quiet int
	}{
		"two sequential tasks": {
			nodes: func(t *testing.T) []flow.Element {
				return []flow.Element{
					ask(t, "one", activities.WithLoop(seq)),
					ask(t, "two", activities.WithLoop(seq)),
				}
			},
			answers: 6,
		},
		"two sequential tasks, one restart": {
			nodes: func(t *testing.T) []flow.Element {
				return []flow.Element{
					ask(t, "one", activities.WithLoop(seq)),
					ask(t, "two", activities.WithLoop(seq)),
				}
			},
			answers: 6, quiet: 5,
		},
		"a loop, a task and a sequential task": {
			nodes: func(t *testing.T) []flow.Element {
				return []flow.Element{
					ask(t, "one", activities.WithLoop(loop)),
					ask(t, "two"),
					ask(t, "three", activities.WithLoop(seq)),
				}
			},
			answers: 7,
		},
		"a looped sub-process and a looped task": {
			nodes: func(t *testing.T) []flow.Element {
				return []flow.Element{
					sub(t, "one", loop), ask(t, "two", activities.WithLoop(loop)),
				}
			},
			answers: 6,
		},
		"a sequential sub-process": {
			nodes: func(t *testing.T) []flow.Element {
				return []flow.Element{sub(t, "one", seq)}
			},
			answers: 3,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			p, err := process.New("many-restarts", foundation.WithID("many-restarts"))
			require.NoError(t, err)

			start, err := events.NewStartEvent("start", foundation.WithID("start"))
			require.NoError(t, err)

			end, err := events.NewEndEvent("end", foundation.WithID("end"))
			require.NoError(t, err)

			chain := append(append([]flow.Element{start}, tc.nodes(t)...), end)
			for i, e := range chain {
				require.NoError(t, p.Add(e))

				if i > 0 {
					link(t, chain[i-1], e)
				}
			}

			repo := memrepo.New()
			engines := 0
			boot := func() (*thresher.Thresher, *annCollector) {
				engines++
				dist := &annCollector{}

				return forkEngine(t, fmt.Sprintf("engine-%d", engines), repo,
					clocktest.New(dehydrationEpoch.Add(
						time.Duration(engines)*time.Hour)), dist,
					localdispatcher.New(nil, 0), p), dist
			}

			th, dist := boot()

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			done := map[string]bool{}
			open := func() string {
				for _, id := range dist.taskIDs() {
					if !done[id] {
						return id
					}
				}

				return ""
			}
			parked := func() bool {
				return thresher.LoopEnded(h) &&
					h.State() == thresher.StateDehydrated && open() != ""
			}

			for i := range tc.answers {
				require.Eventually(t, parked, 5*time.Second, time.Millisecond)

				id := open()

				for range 2 {
					if i < tc.quiet {
						break
					}

					th, dist = boot()

					var ok bool

					h, ok = th.Instance(h.ID())
					require.True(t, ok)
					require.Eventually(t, parked, 5*time.Second, time.Millisecond)
					require.Equal(t, id, open(), "the same task is open")
				}

				done[id] = true
				answerTask(t, th, id, "ok")
			}

			st, err := h.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateCompleted, st)
		})
	}
}

// A declared result belongs to its activity: the next one begins its own.
func TestTwoDeclaredResultsInARow(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	always := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(true), nil
		})

	p, err := process.New("two-results", foundation.WithID("two-results"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("start"))
	require.NoError(t, err)

	chain := []flow.Element{start}

	for _, name := range []string{"first", "second"} {
		loop, err := activities.NewStandardLoop(always,
			activities.WithLoopMaximum(2),
			activities.WithLoopResultArray(name, "result"))
		require.NoError(t, err)

		ut, err := activities.NewUserTask(name, activities.WithLoop(loop),
			activities.WithCandidateUsers("operator"),
			activities.WithOutput("result", "string", true),
			activities.WithoutParams(), foundation.WithID(name))
		require.NoError(t, err)

		chain = append(chain, ut)
	}

	end, err := events.NewEndEvent("end", foundation.WithID("end"))
	require.NoError(t, err)

	chain = append(chain, end)
	for i, e := range chain {
		require.NoError(t, p.Add(e))

		if i > 0 {
			link(t, chain[i-1], e)
		}
	}

	dist := &annCollector{}
	th := forkEngine(t, "engine-2r", nil, clocktest.New(dehydrationEpoch), dist,
		localdispatcher.New(nil, 0), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	for i := range 4 {
		require.Eventually(t, func() bool { return dist.count() == i+1 },
			5*time.Second, time.Millisecond)
		answerTask(t, th, dist.taskIDs()[i], fmt.Sprintf("a%d", i))
	}

	_, err = h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)

	for name, want := range map[string][]any{
		"first": {"a0", "a1"}, "second": {"a2", "a3"},
	} {
		d, err := h.Data().GetData(name)
		require.NoError(t, err)

		c, ok := d.Value().(data.Collection)
		require.True(t, ok)
		require.Equal(t, want, c.GetAll(context.Background()))
	}
}

// The position of an activity isn't taken over by the next one on the same track,
// also when the instance stays in memory between them.
func TestTwoSequentialWorkerTasksInARow(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	seq := iterations(t)["sequential"]

	p, err := process.New("two-seq", foundation.WithID("two-seq"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("start"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID("end"))
	require.NoError(t, err)

	chain := []flow.Element{
		start, iteratedWorker(t, "one", seq), iteratedWorker(t, "two", seq), end,
	}
	for i, e := range chain {
		require.NoError(t, p.Add(e))

		if i > 0 {
			link(t, chain[i-1], e)
		}
	}

	repo := memrepo.New()
	d := localdispatcher.New(nil, 0)
	th := forkEngine(t, "engine-1", repo, clocktest.New(dehydrationEpoch),
		&annCollector{}, d, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	for range 5 {
		require.NoError(t, d.Complete(shortCtx(t), fetchJobs(t, d, 1)[0], "w", nil))
	}

	last := fetchJobs(t, d, 1)
	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok && bytes.Contains(rec.Payload, []byte(last[0]))
	}, 5*time.Second, time.Millisecond)

	d = localdispatcher.New(nil, 0)
	th = forkEngine(t, "engine-2", repo,
		clocktest.New(dehydrationEpoch.Add(time.Hour)), &annCollector{}, d, p)

	require.Equal(t, last, fetchJobs(t, d, 1))
	require.NoError(t, d.Complete(shortCtx(t), last[0], "w", nil))

	h, ok := th.Instance(h.ID())
	require.True(t, ok)

	st, err := h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
}

// An instance that came back for an action leaves memory again when the action is
// done, whether it has changed anything or not.
func TestAnInstanceLeavesMemoryAfterAnAction(t *testing.T) {
	p := rowProc(t, "after-action", humanNode(t, "aa-first"), humanNode(t, "aa-next"))
	dist := &annCollector{}
	th := forkEngine(t, "engine-1", memrepo.New(), clocktest.New(dehydrationEpoch),
		dist, localdispatcher.New(nil, 0), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	parked := func() bool { return thresher.LoopEnded(h) }

	require.Eventually(t, parked, 5*time.Second, time.Millisecond)

	first := dist.taskIDs()[0]
	operator := utActor{id: "operator"}

	require.NoError(t, th.Claim(shortCtx(t), first, operator))

	for range 20 {
		_, err = th.Take(shortCtx(t), first, operator)
		require.NoError(t, err)
		require.Eventually(t, parked, 5*time.Second, time.Millisecond)
	}

	completeTask(t, th, first)
	require.Eventually(t, parked, 5*time.Second, time.Millisecond)
	require.Equal(t, thresher.StateDehydrated, h.State())
}

// An action that comes between the state Dehydrated and the last save waits for the
// save: the record before it is not the one to go on from.
func TestAnActionWaitsForTheLastSave(t *testing.T) {
	repo := &slowLastSave{
		Repository: memrepo.New(),
		reached:    make(chan struct{}), goOn: make(chan struct{}),
	}
	p := rowProc(t, "action-save", humanNode(t, "as-human"))
	dist := &annCollector{}
	th := forkEngine(t, "engine-1", repo, clocktest.New(dehydrationEpoch), dist,
		localdispatcher.New(nil, 0), p)
	fw := &factWatch{}
	t.Cleanup(th.Observe(fw).Cancel)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	<-repo.reached
	require.Equal(t, thresher.StateDehydrated, h.State())

	id := dist.taskIDs()[0]
	operator := utActor{id: "operator"}
	require.NoError(t, th.Claim(shortCtx(t), id, operator))

	taken := make(chan error, 1)

	go func() {
		_, err := th.Take(shortCtx(t), id, operator)
		taken <- err
	}()

	time.Sleep(50 * time.Millisecond)
	require.Empty(t, taken, "the action waits for the save")
	close(repo.goOn)
	require.NoError(t, <-taken)

	completeTask(t, th, id)

	st, err := h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
	require.False(t, fw.saw(observability.KindInstanceState,
		observability.PhaseDetached))
}
