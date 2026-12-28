package thresher_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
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
	"github.com/dr-dobermann/gobpm/pkg/tasks"
	"github.com/dr-dobermann/gobpm/pkg/tasks/localdispatcher"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// Every task here gets what was delivered to its own execution, and never what was
// delivered to another one (ADR-006, §2.9.1; FIX-050).

// crowd is the number of iterations that get their deliveries at once.
const crowd = 8

// ledger notes what each iteration has seen, by the value of its input item.
type ledger struct {
	seen map[int]string
	mu   sync.Mutex
}

func (l *ledger) note(v int, what string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.seen == nil {
		l.seen = map[int]string{}
	}

	if was, ok := l.seen[v]; ok {
		what = was + " and " + what
	}

	l.seen[v] = what
}

func (l *ledger) all() map[int]string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return maps.Clone(l.seen)
}

// noting is a task that notes the datum name for the iteration that runs it; a datum
// that isn't there is noted as "none". An empty name notes only that the task ran.
func noting(t *testing.T, id, name string, l *ledger) flow.Element {
	t.Helper()

	op, err := gooper.New(id,
		func(ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			own, err := r.GetData("v")
			if err != nil {
				return nil, err
			}

			v, _ := own.Value().Get(ctx).(int)

			if name == "" {
				l.note(v, id)

				return nil, nil
			}

			d, err := r.GetData(name)
			if err != nil {
				l.note(v, "none")

				return nil, nil
			}

			l.note(v, fmt.Sprint(d.Value().Get(ctx)))

			return nil, nil
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(id, op, activities.WithoutParams(),
		foundation.WithID(id))
	require.NoError(t, err)

	return st
}

func itemInput(t *testing.T, name string) activities.ActivityOption {
	t.Helper()

	return activities.WithParameters(data.Input,
		data.MustParameter(name, data.MustItemAwareElement(
			data.MustItemDefinition(values.NewVariable(0),
				foundation.WithID(name)), data.ReadyDataState)))
}

// crowdProcess runs wait → after in a parallel Sub-Process, once for each v of
// 1…crowd. more adds elements to its body; before runs ahead of wait.
func crowdProcess(
	t *testing.T, key string, wait, after flow.Element,
	more func(sp *activities.SubProcess), before ...flow.Element,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(
		activities.WithInputCollection("all-v", "v"))
	require.NoError(t, err)

	sp, err := activities.NewSubProcess("body", activities.WithLoop(mi),
		foundation.WithID(key+"-body"))
	require.NoError(t, err)

	inStart, err := events.NewStartEvent("in-start", foundation.WithID(key+"-is"))
	require.NoError(t, err)

	inEnd, err := events.NewEndEvent("in-end", foundation.WithID(key+"-ie"))
	require.NoError(t, err)

	for _, e := range []flow.Element{inStart, wait, after, inEnd} {
		require.NoError(t, sp.Add(e))
	}

	var last flow.Element = inStart

	for _, e := range before {
		require.NoError(t, sp.Add(e))
		link(t, last, e)
		last = e
	}

	link(t, last, wait)
	link(t, wait, after)
	link(t, after, inEnd)

	if more != nil {
		more(sp)
	}

	vv := make([]int, crowd)
	for i := range vv {
		vv[i] = i + 1
	}

	p, err := process.New(key, foundation.WithID(key),
		data.WithProperties(
			data.MustProperty("all-v",
				data.MustItemDefinition(values.NewArray(vv...),
					foundation.WithID("all-v")), data.ReadyDataState),
			data.MustProperty("few",
				data.MustItemDefinition(values.NewArray(101, 102),
					foundation.WithID("few")), data.ReadyDataState)))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-s"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-e"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, sp, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, sp)
	link(t, sp, end)

	return p
}

// atOnce calls do for 0…n-1 at the same moment and waits for all.
func atOnce(t *testing.T, n int, do func(i int) error) {
	t.Helper()

	var wg sync.WaitGroup

	gate := make(chan struct{})
	failed := make([]error, n)

	for i := range n {
		wg.Go(func() {
			<-gate

			failed[i] = do(i)
		})
	}

	close(gate)
	wg.Wait()
	require.NoError(t, errors.Join(failed...))
}

// named is a list with one ready datum.
func named(name string, v any) []data.Data {
	return []data.Data{data.MustParameter(name, data.MustItemAwareElement(
		data.MustItemDefinition(values.NewVariable(v), foundation.WithID(name)),
		data.ReadyDataState))}
}

// itemAsMessage puts the input item of the iteration under the id "mine", by which the
// message of an operation finds it.
func itemAsMessage(t *testing.T) flow.Element {
	t.Helper()

	out := data.MustItemDefinition(values.NewVariable(0), foundation.WithID("mine"))
	op, err := gooper.New("own",
		func(ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			d, err := r.GetData("v")
			if err != nil {
				return nil, err
			}

			v, _ := d.Value().Get(ctx).(int)

			return data.NewItemDefinition(values.NewVariable(v),
				foundation.WithID("mine"))
		}, gooper.WithOutMessage(bpmncommon.MustMessage("out", out)))
	require.NoError(t, err)

	st, err := activities.NewServiceTask("own", op, activities.WithoutParams(),
		foundation.WithID("own"))
	require.NoError(t, err)

	return st
}

// FIX-050 T-1, FIX-051 T-2: the reports of eight jobs arrive at once, and each iteration
// gets the one about its own job.
func TestEachIterationGetsTheReportOfItsWorker(t *testing.T) {
	result := func(v int, id tasks.JobID) (*tasks.WorkerOutcome, string) {
		return tasks.NewWorkerComplete(id, named("res", fmt.Sprint("r", v))),
			fmt.Sprint("r", v)
	}
	status := func(v int, id tasks.JobID) (*tasks.WorkerOutcome, string) {
		return tasks.NewWorkerStatus(id,
			values.NewVariable(fmt.Sprint("s", v))), "none"
	}
	refusal := func(_ int, id tasks.JobID) (*tasks.WorkerOutcome, string) {
		return tasks.NewWorkerBpmnError(id, "refused", "no"), "refused"
	}

	type report = func(int, tasks.JobID) (*tasks.WorkerOutcome, string)

	for name, kinds := range map[string][]report{
		"results": {result},
		"a mix":   {result, status, refusal},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			item := data.MustItemDefinition(values.NewVariable(0),
				foundation.WithID("mine"))
			wait, err := activities.NewServiceTask("ask",
				service.MustOperation("op",
					bpmncommon.MustMessage("in", item), nil, nil),
				activities.WithWorker("crowd"), activities.WithoutParams(),
				activities.WithStatus("state", true), foundation.WithID("ask"))
			require.NoError(t, err)

			var got, states, refused ledger

			after := noting(t, "after", "res", &got)
			p := crowdProcess(t, "crowd-w", wait, after,
				func(sp *activities.SubProcess) {
					bpErr, err := bpmncommon.NewError("refused", "refused", nil)
					require.NoError(t, err)

					def, err := events.NewErrorEventDefinition(bpErr)
					require.NoError(t, err)

					bnd, err := events.NewBoundaryEvent("no", wait, def, true,
						foundation.WithID("no"))
					require.NoError(t, err)

					lane := noting(t, "refused", "", &refused)
					out, err := events.NewEndEvent("no-end",
						foundation.WithID("no-end"))
					require.NoError(t, err)

					state := noting(t, "state", "state", &states)

					for _, e := range []flow.Element{bnd, lane, out, state} {
						require.NoError(t, sp.Add(e))
					}

					link(t, bnd, lane)
					link(t, lane, out)
					link(t, after, state)
					link(t, state, out)
				}, itemAsMessage(t))

			disp := &capDispatcher{}
			th, err := thresher.New("crowd-w", thresher.WithoutBanner(),
				thresher.WithoutStartupConfig(),
				thresher.WithWorkerDispatcher(disp))
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			require.NoError(t, th.Run(ctx))

			_, err = th.RegisterProcess(p)
			require.NoError(t, err)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			var jobs []tasks.Job

			require.Eventually(t, func() bool {
				disp.mu.Lock()
				defer disp.mu.Unlock()

				jobs = slices.Clone(disp.jobs)

				return len(jobs) == crowd
			}, 5*time.Second, time.Millisecond)

			reports := make([]*tasks.WorkerOutcome, crowd)
			want, wantState, wantRefused := map[int]string{}, map[int]string{},
				map[int]string(nil)

			for i, j := range jobs {
				v, ok := j.Input.Structure().Get(ctx).(int)
				require.True(t, ok)

				rep, sees := kinds[v%len(kinds)](v, j.ID)
				reports[i] = rep

				if sees == "refused" {
					if wantRefused == nil {
						wantRefused = map[int]string{}
					}

					wantRefused[v] = sees

					continue
				}

				want[v], wantState[v] = sees, "none"
				if sees == "none" {
					wantState[v] = fmt.Sprint("s", v)
				}
			}

			atOnce(t, crowd, func(i int) error {
				return th.ReportJobCompletion(ctx, reports[i])
			})

			completes(t, h)
			require.Equal(t, want, got.all())
			require.Equal(t, wantState, states.all())
			require.Equal(t, wantRefused, refused.all())
		})
	}
}

// ofItem names the assignee after the input item of the iteration.
func ofItem(t *testing.T) data.FormalExpression {
	t.Helper()

	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, src data.Source) (data.Value, error) {
			d, err := src.Find(ctx, "v")
			if err != nil {
				return nil, err
			}

			return values.NewVariable(fmt.Sprint("op-", d.Value().Get(ctx))), nil
		})
}

// assigneeDist keeps the id of the task of each assignee.
type assigneeDist struct {
	ids map[string]string
	mu  sync.Mutex
	// tasks counts all that were announced.
	tasks int
}

func (d *assigneeDist) Distribute(_ context.Context, ti interactor.TaskInfo) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.ids == nil {
		d.ids = map[string]string{}
	}

	d.tasks++

	for _, who := range ti.Eligible.Assignee.IDs {
		d.ids[who] = ti.TaskID
	}

	return nil
}

func (d *assigneeDist) Withdraw(context.Context, string) error { return nil }

func (d *assigneeDist) byAssignee() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return maps.Clone(d.ids)
}

// FIX-050 T-2, FIX-051 T-3: eight people answer at once, and each iteration gets the answer to its
// own task.
func TestEachIterationGetsTheAnswerToItsTask(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("stored %t", stored), func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			ask, err := activities.NewUserTask("ask",
				activities.WithAssigneeExpr(ofItem(t)),
				activities.WithOutput("result", "string", true),
				activities.WithoutParams(), foundation.WithID("ask"))
			require.NoError(t, err)

			var got ledger

			p := crowdProcess(t, "crowd-h", ask,
				noting(t, "after", "result", &got), nil)
			dist := &assigneeDist{}
			opts := []thresher.Option{
				thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
				thresher.WithTaskDistributor(dist),
			}

			if stored {
				opts = append(opts, thresher.WithRepository(memrepo.New()))
			}

			th, err := thresher.New("crowd-h", opts...)
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			require.NoError(t, th.Run(ctx))

			_, err = th.RegisterProcess(p)
			require.NoError(t, err)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool { return len(dist.byAssignee()) == crowd },
				5*time.Second, time.Millisecond, "each iteration has its own assignee")

			ids := dist.byAssignee()
			want := map[int]string{}
			answers := make([][]data.Data, crowd)

			for i := range crowd {
				want[i+1] = fmt.Sprint("a", i+1)
				answers[i] = named("result", want[i+1])
			}

			atOnce(t, crowd, func(i int) error {
				who := fmt.Sprint("op-", i+1)

				return th.Complete(ctx, ids[who], utActor{id: who}, answers[i])
			})

			completes(t, h)
			require.Equal(t, want, got.all())
		})
	}
}

// FIX-051 T-4: the human task iterates inside an iterated Sub-Process, and both call
// their item "v". The assignee comes from the item of the task.
func TestTheItemOfTheTaskComesBeforeThatOfItsSubProcess(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(activities.WithInputCollection("few", "v"))
	require.NoError(t, err)

	ask, err := activities.NewUserTask("ask", activities.WithLoop(mi),
		activities.WithAssigneeExpr(ofItem(t)),
		activities.WithOutput("result", "string", true),
		activities.WithoutParams(), foundation.WithID("ask"))
	require.NoError(t, err)

	dist := &assigneeDist{}
	th, err := thresher.New("crowd-i", thresher.WithoutBanner(),
		thresher.WithoutStartupConfig(), thresher.WithTaskDistributor(dist))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, th.Run(ctx))

	p := crowdProcess(t, "crowd-i", ask, noting(t, "after", "", &ledger{}), nil)
	_, err = th.RegisterProcess(p)
	require.NoError(t, err)

	_, err = th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		dist.mu.Lock()
		defer dist.mu.Unlock()

		return dist.tasks == 2*crowd
	}, 5*time.Second, time.Millisecond)

	require.ElementsMatch(t, []string{"op-101", "op-102"},
		slices.Collect(maps.Keys(dist.byAssignee())))
}

// FIX-050 T-3: of eight called processes that end at once one fails, and exactly the
// iteration that called it fails.
func TestEachIterationGetsTheOutcomeOfItsCall(t *testing.T) {
	const bad = 3

	require.NoError(t, data.CreateDefaultStates())

	var here atomic.Int32

	together := make(chan struct{})
	op, err := gooper.New("work",
		func(ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			d, err := r.GetData("v")
			if err != nil {
				return nil, err
			}

			if here.Add(1) == crowd {
				close(together)
			}

			select {
			case <-together:
			case <-ctx.Done():
				return nil, ctx.Err()
			}

			if d.Value().Get(ctx) == bad {
				return nil, &events.BpmnError{Code: "refused"}
			}

			return nil, nil
		})
	require.NoError(t, err)

	work, err := activities.NewServiceTask("work", op, activities.WithoutParams(),
		foundation.WithID("work"))
	require.NoError(t, err)

	child, err := process.New("crowd-child", foundation.WithID("crowd-child"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("ch-s"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID("ch-e"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, work, end} {
		require.NoError(t, child.Add(e))
	}

	link(t, start, work)
	link(t, work, end)

	call, err := activities.NewCallActivity("call", child.ID(), itemInput(t, "v"),
		foundation.WithID("call"))
	require.NoError(t, err)

	var got, refused ledger

	p := crowdProcess(t, "crowd-c", call, noting(t, "after", "", &got),
		func(sp *activities.SubProcess) {
			bpErr, err := bpmncommon.NewError("refused", "refused", nil)
			require.NoError(t, err)

			def, err := events.NewErrorEventDefinition(bpErr)
			require.NoError(t, err)

			bnd, err := events.NewBoundaryEvent("no", call, def, true,
				foundation.WithID("no"))
			require.NoError(t, err)

			lane := noting(t, "refused", "", &refused)

			out, err := events.NewEndEvent("no-end", foundation.WithID("no-end"))
			require.NoError(t, err)

			for _, e := range []flow.Element{bnd, lane, out} {
				require.NoError(t, sp.Add(e))
			}

			link(t, bnd, lane)
			link(t, lane, out)
		})

	th, _ := waitEngine(t, "crowd-c", nil, clocktest.New(dehydrationEpoch),
		membroker.New(), &annCollector{}, child, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	completes(t, h)

	want := map[int]string{}
	for v := 1; v <= crowd; v++ {
		if v != bad {
			want[v] = "after"
		}
	}

	require.Equal(t, want, got.all())
	require.Equal(t, map[int]string{bad: "refused"}, refused.all())
}

// spiedProcess runs wait, whose own Exec evaluates cond on one of its two outgoing
// flows after it has bound what was delivered.
func spiedProcess(
	t *testing.T, key string, wait flow.Element, cond data.FormalExpression,
	after ...flow.Element,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-s"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-e"))
	require.NoError(t, err)

	never, err := events.NewEndEvent("never", foundation.WithID(key+"-n"))
	require.NoError(t, err)

	for _, e := range append([]flow.Element{start, wait, end, never}, after...) {
		require.NoError(t, p.Add(e))
	}

	link(t, start, wait)

	src, ok := wait.(flow.SequenceSource)
	require.True(t, ok)

	var next flow.SequenceTarget = end
	if len(after) > 0 {
		next, ok = after[0].(flow.SequenceTarget)
		require.True(t, ok)
		link(t, after[0], end)
	}

	_, err = flow.Link(src, next, flow.WithCondition(cond))
	require.NoError(t, err)

	_, err = flow.Link(src, never, flow.WithCondition(goexpr.Must(nil,
		data.MustItemDefinition(values.NewVariable(false)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(false), nil
		})))
	require.NoError(t, err)

	return p
}

// readResult keeps the datum "result" that it finds in got.
func readResult(t *testing.T, got *atomic.Value) flow.Element {
	t.Helper()

	op, err := gooper.New("read",
		func(ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			d, err := r.GetData("result")
			if err != nil {
				return nil, err
			}

			got.Store(fmt.Sprint(d.Value().Get(ctx)))

			return nil, nil
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask("read", op, activities.WithoutParams(),
		foundation.WithID("read"))
	require.NoError(t, err)

	return st
}

// FIX-050 T-5: an accepted answer lives in memory until the step is done. After a crash
// in between the task waits again under its id and takes another answer. An answer to a
// released or restored instance is in TestAnIteratedHumanTaskKeepsWhatItHasGot and here,
// where the first engine has let the instance go.
func TestACrashAfterTheAnswerAsksAgain(t *testing.T) {
	var got atomic.Value

	entered, gate := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(gate) })

	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	store := &storeLink{Repository: repo}

	hang := yes(func(context.Context) error {
		close(entered)
		<-gate

		return nil
	})

	dist := &annCollector{}
	p := spiedProcess(t, "crash", humanNode(t, "ask"), hang, readResult(t, &got))
	th, stop := waitEngine(t, "crash-1", store, clk, membroker.New(), dist, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	id := dist.taskIDs()[0]
	answerTask(t, th, id, "A")

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the step doesn't run with the answer")
	}

	crash(store, stop)
	clk.Advance(2 * time.Minute)

	again := &annCollector{}
	p2 := spiedProcess(t, "crash", humanNode(t, "ask"),
		yes(func(context.Context) error { return nil }), readResult(t, &got))
	th2, _ := waitEngine(t, "crash-2", repo, clk, membroker.New(), again, p2)

	require.Eventually(t, func() bool { return again.count() == 1 },
		5*time.Second, 5*time.Millisecond)
	require.Equal(t, []string{id}, again.taskIDs(), "the task keeps its id")

	answerTask(t, th2, id, "B")
	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok && rec.Status == repository.StatusCompleted
	}, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, "B", got.Load())
}

// FIX-050 T-9, FIX-052 T-4: the own step of a task fails after it has taken a delivery. The retry
// waits anew and takes the next one.
func TestARetriedTaskTakesTheNextDelivery(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for name, tc := range map[string]struct {
		node func(t *testing.T) flow.Element
		// finish delivers the n-th completion, n = 1, 2.
		finish func(t *testing.T, b *retryBed, n int)
		want   string
		// steps is how often the own step of the task has got to its condition.
		steps int32
	}{
		"human task": {
			node: func(t *testing.T) flow.Element { return humanNode(t, "wait") },
			finish: func(t *testing.T, b *retryBed, n int) {
				// a task that is woken by its answer is announced once more.
				ids := func() []string { return slices.Compact(b.dist.taskIDs()) }
				require.Eventually(t, func() bool { return len(ids()) == n },
					5*time.Second, time.Millisecond)
				answerTask(t, b.th, ids()[n-1], fmt.Sprint("r", n))
			},
			want: "r2", steps: 2,
		},
		"worker": {
			node: func(t *testing.T) flow.Element { return workerNode(t, "wait") },
			finish: func(t *testing.T, b *retryBed, n int) {
				require.NoError(t, b.jobs.Complete(shortCtx(t),
					fetchJobs(t, b.jobs, 1)[0], "w",
					data.MustItemDefinition(values.NewVariable(fmt.Sprint("r", n)),
						foundation.WithID("result"))))
			},
			want: "r2", steps: 2,
		},
		// the first call succeeds and the second is refused: it is the outcome of the
		// second that the retry takes, so it doesn't get to the condition.
		"call": {
			node: func(t *testing.T) flow.Element {
				call, err := activities.NewCallActivity("wait", "retry-child",
					foundation.WithID("wait"))
				require.NoError(t, err)

				return call
			},
			finish: func(t *testing.T, b *retryBed, n int) {
				require.Eventually(t, func() bool { return b.calls.Load() == int32(n) },
					5*time.Second, time.Millisecond)
			},
			want: "refused", steps: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				got   atomic.Value
				tries atomic.Int32
			)

			b := &retryBed{dist: &annCollector{}, jobs: localdispatcher.New(nil, 0)}

			once := yes(func(context.Context) error {
				if tries.Add(1) == 1 {
					return errors.New("the step fails after the delivery")
				}

				return nil
			})

			wait := tc.node(t)
			p := spiedProcess(t, "retry", wait, once, readResult(t, &got))
			child := oneStep(t, "retry-child", refusesTheSecond(t, &b.calls))

			if host, ok := wait.(*activities.CallActivity); ok {
				whenRefused(t, p, host, &got)
			}

			b.th = forkEngine(t, "retry", memrepo.New(),
				clocktest.New(dehydrationEpoch), b.dist, b.jobs, child, p)

			h, err := b.th.StartLatest(p.ID())
			require.NoError(t, err)

			tc.finish(t, b, 1)
			require.Eventually(t, func() bool {
				return h.OpenIncidents() == 1 && thresher.LoopEnded(h)
			}, 5*time.Second, 5*time.Millisecond)

			require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))
			tc.finish(t, b, 2)
			completes(t, h)

			require.Equal(t, tc.steps, tries.Load())
			require.Equal(t, tc.want, got.Load())
		})
	}
}

type retryBed struct {
	th    *thresher.Thresher
	dist  *annCollector
	jobs  *localdispatcher.Dispatcher
	calls atomic.Int32
}

// refusesTheSecond is a task that succeeds in its first run and ends the second with a
// BPMN error.
func refusesTheSecond(t *testing.T, runs *atomic.Int32) flow.Element {
	t.Helper()

	op, err := gooper.New("called",
		func(context.Context, service.DataReader, *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			if runs.Add(1) == 2 {
				return nil, &events.BpmnError{Code: "refused"}
			}

			return nil, nil
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask("called", op, activities.WithoutParams(),
		foundation.WithID("called"))
	require.NoError(t, err)

	return st
}

// whenRefused adds a boundary to host that keeps "refused" in got.
func whenRefused(
	t *testing.T, p *process.Process, host *activities.CallActivity, got *atomic.Value,
) {
	t.Helper()

	bpErr, err := bpmncommon.NewError("refused", "refused", nil)
	require.NoError(t, err)

	def, err := events.NewErrorEventDefinition(bpErr)
	require.NoError(t, err)

	bnd, err := events.NewBoundaryEvent("no", host, def, true, foundation.WithID("no"))
	require.NoError(t, err)

	op, err := gooper.New("lane",
		func(context.Context, service.DataReader, *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			got.Store("refused")

			return nil, nil
		})
	require.NoError(t, err)

	lane, err := activities.NewServiceTask("lane", op, activities.WithoutParams(),
		foundation.WithID("lane"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("no-end", foundation.WithID("no-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{bnd, lane, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, bnd, lane)
	link(t, lane, end)
}

func oneStep(t *testing.T, key string, step flow.Element) *process.Process {
	t.Helper()

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-s"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-e"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, step, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, step)
	link(t, step, end)

	return p
}
