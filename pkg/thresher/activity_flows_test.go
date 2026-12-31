package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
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
	"github.com/dr-dobermann/gobpm/pkg/thresher"
	"github.com/stretchr/testify/require"
)

// laneTask builds an in-process task flipping its flag when executed — the
// probe for which conditional lanes fired.
func laneTask(
	t *testing.T, name string, hit *atomic.Bool, how ...options.Option,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(name,
		func(_ context.Context, _ service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			hit.Store(true)

			return nil, nil
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(name, op,
		append([]options.Option{activities.WithoutParams()}, how...)...)
	require.NoError(t, err)

	return st
}

// totalGt builds the condition "total > n" over the process property.
func totalGt(t *testing.T, n int) data.FormalExpression {
	t.Helper()

	c, err := goexpr.New(nil,
		data.MustItemDefinition(values.NewVariable(false)),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			d, err := ds.Find(ctx, "total")
			if err != nil {
				return nil, err
			}

			v, _ := d.Value().Get(ctx).(int)

			return values.NewVariable(v > n), nil
		})
	require.NoError(t, err)

	return c
}

// flowsProcess builds: start → route(no-op task) → {premium [total>100],
// discount [total>50], review (default)} → ends.
func flowsProcess(
	t *testing.T, name string, total int,
	premium, discount, review *atomic.Bool, how ...options.Option,
) *process.Process {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	proc, err := process.New(name,
		data.WithProperties(
			data.MustProperty("total",
				data.MustItemDefinition(values.NewVariable(total),
					foundation.WithID("total")),
				data.ReadyDataState)))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	route := laneTask(t, "route", &atomic.Bool{}, how...) // the multi-flow source

	pTask := laneTask(t, "premium", premium)
	dTask := laneTask(t, "discount", discount)
	rTask := laneTask(t, "review", review)

	ends := make([]*events.EndEvent, 3)
	for i, n := range []string{"end-p", "end-d", "end-r"} {
		e, err := events.NewEndEvent(n)
		require.NoError(t, err)
		ends[i] = e
	}

	for _, e := range []flow.Element{
		start, route, pTask, dTask, rTask, ends[0], ends[1], ends[2],
	} {
		require.NoError(t, proc.Add(e))
	}

	link(t, start, route)

	_, err = flow.Link(route, pTask, flow.WithCondition(totalGt(t, 100)))
	require.NoError(t, err)
	_, err = flow.Link(route, dTask, flow.WithCondition(totalGt(t, 50)))
	require.NoError(t, err)

	rf, err := flow.Link(route, rTask)
	require.NoError(t, err)
	require.NoError(t, route.SetDefaultFlow(rf.ID()))

	link(t, pTask, ends[0])
	link(t, dTask, ends[1])
	link(t, rTask, ends[2])

	return proc
}

// flowsFaultProcess builds route with ONLY false-able conditional flows and no
// default — the FR-4 zero-selected fault case.
func flowsFaultProcess(t *testing.T, name string, total int) *process.Process {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	proc, err := process.New(name,
		data.WithProperties(
			data.MustProperty("total",
				data.MustItemDefinition(values.NewVariable(total),
					foundation.WithID("total")),
				data.ReadyDataState)))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	route := laneTask(t, "route", &atomic.Bool{})
	lane := laneTask(t, "lane", &atomic.Bool{})

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, route, lane, end} {
		require.NoError(t, proc.Add(e))
	}

	link(t, start, route)

	_, err = flow.Link(route, lane, flow.WithCondition(totalGt(t, 100)))
	require.NoError(t, err)
	_, err = flow.Link(route, end, flow.WithCondition(totalGt(t, 200)))
	require.NoError(t, err)

	link(t, lane, end)

	return proc
}

// runFlows registers and runs proc to a terminal state, returning the
// completion error.
func runFlows(t *testing.T, proc *process.Process) error {
	t.Helper()

	th, err := thresher.New(proc.Name() + "-engine")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, th.Run(ctx))

	_, err = th.RegisterProcess(proc)
	require.NoError(t, err)

	h, err := th.StartLatest(proc.ID())
	require.NoError(t, err)

	wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
	defer wcancel()

	werr := waitCompletionOrIncident(t, wctx, h)

	require.NoError(t, th.Shutdown(context.Background()))

	return werr
}

// TestActivityConditionalFlowsE2E (SRD-046 T-3): a real instance routes a
// task's conditional and default outgoing flows per the BPMN rule; the
// zero-selected case faults the instance. Every instance runs a CLONED node
// graph, so a firing default is the §4.2 by-ID robustness proof.
func TestActivityConditionalFlowsE2E(t *testing.T) {
	t.Run("total=150 — both conditionals, default suppressed", func(t *testing.T) {
		var p, d, r atomic.Bool
		require.NoError(t,
			runFlows(t, flowsProcess(t, "flows-150", 150, &p, &d, &r)))
		require.True(t, p.Load(), "premium must fire")
		require.True(t, d.Load(), "discount must fire")
		require.False(t, r.Load(), "default must be suppressed")
	})

	t.Run("total=75 — one conditional", func(t *testing.T) {
		var p, d, r atomic.Bool
		require.NoError(t,
			runFlows(t, flowsProcess(t, "flows-75", 75, &p, &d, &r)))
		require.False(t, p.Load())
		require.True(t, d.Load())
		require.False(t, r.Load())
	})

	t.Run("total=10 — default fires on a cloned instance", func(t *testing.T) {
		var p, d, r atomic.Bool
		require.NoError(t,
			runFlows(t, flowsProcess(t, "flows-10", 10, &p, &d, &r)))
		require.False(t, p.Load())
		require.False(t, d.Load())
		require.True(t, r.Load(), "the default lane must fire")
	})

	t.Run("all false, no default — the instance faults", func(t *testing.T) {
		err := runFlows(t, flowsFaultProcess(t, "flows-fault", 10))
		require.Error(t, err)
		require.ErrorContains(t, err, "no outgoing flow selected")
	})
}

// TestAnIteratedActivityChoosesItsFlowsOnce covers FIX-090 T-1: an activity chooses among its
// outgoing flows when all of its iterations are over, whatever their kind and number.
func TestAnIteratedActivityChoosesItsFlowsOnce(t *testing.T) {
	loop := func(n int) activities.LoopCharacteristics {
		sl, err := activities.NewStandardLoop(loopCounterLt(t, n),
			activities.WithTestBefore())
		require.NoError(t, err)

		return sl
	}
	mi := func(n int, opts ...activities.MultiInstanceOption) activities.LoopCharacteristics {
		lc, err := activities.NewMultiInstance(
			append(opts, activities.WithCardinality(intExpr(t, n)))...)
		require.NoError(t, err)

		return lc
	}

	for name, lc := range map[string]activities.LoopCharacteristics{
		"loop":          loop(3),
		"loop-empty":    loop(0),
		"sequential":    mi(3, activities.WithSequential()),
		"sequential-no": mi(0, activities.WithSequential()),
		"parallel":      mi(3),
		"parallel-no":   mi(0),
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				total                     int
				premium, discount, review bool
			}{
				{total: 150, premium: true, discount: true},
				{total: 75, discount: true},
				{total: 10, review: true},
			} {
				var p, d, r atomic.Bool

				require.NoError(t, runFlows(t, flowsProcess(t, "flows-"+name, tc.total,
					&p, &d, &r, activities.WithLoop(lc))))
				require.Equal(t, tc.premium, p.Load(), tc.total)
				require.Equal(t, tc.discount, d.Load(), tc.total)
				require.Equal(t, tc.review, r.Load(), tc.total)
			}
		})
	}
}

// TestAnIterationAsksNoCondition covers FIX-090 T-2: the condition of an outgoing flow is
// evaluated once for the activity, when its results are published, and not in every iteration,
// where they aren't there yet.
func TestAnIterationAsksNoCondition(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	loop, err := activities.NewStandardLoop(loopCounterLt(t, 3),
		activities.WithLoopResultArray("results", "r"))
	require.NoError(t, err)

	par, err := activities.NewMultiInstance(activities.WithCardinality(intExpr(t, 3)),
		activities.WithOutputCollection("results", "r"))
	require.NoError(t, err)

	seq, err := activities.NewMultiInstance(activities.WithCardinality(intExpr(t, 3)),
		activities.WithOutputCollection("results", "r"), activities.WithSequential())
	require.NoError(t, err)

	for name, lc := range map[string]activities.LoopCharacteristics{
		"loop": loop, "parallel": par, "sequential": seq,
	} {
		t.Run(name, func(t *testing.T) {

			var (
				asked atomic.Int32
				lane  atomic.Bool
			)

			cond, err := goexpr.New(nil,
				data.MustItemDefinition(values.NewVariable(false)),
				func(ctx context.Context, ds data.Source) (data.Value, error) {
					asked.Add(1)

					res, err := ds.Find(ctx, "results")
					if err != nil {
						return nil, err
					}

					all, ok := res.Value().(data.Collection)

					return values.NewVariable(ok && all.Count() == 3), nil
				})
			require.NoError(t, err)

			p, err := process.New("asks-" + name)
			require.NoError(t, err)

			start, err := events.NewStartEvent("start")
			require.NoError(t, err)

			op, err := gooper.New("work",
				func(context.Context, service.DataReader, *data.ItemDefinition,
				) (*data.ItemDefinition, error) {
					return data.MustItemDefinition(
						values.NewVariable(1), foundation.WithID("r")), nil
				})
			require.NoError(t, err)

			work, err := activities.NewServiceTask("work", op,
				activities.WithoutParams(), activities.WithLoop(lc))
			require.NoError(t, err)

			next, other := laneTask(t, "next", &lane), laneTask(t, "other", &atomic.Bool{})

			for _, e := range []flow.Element{start, work, next, other} {
				require.NoError(t, p.Add(e))
			}

			link(t, start, work)
			_, err = flow.Link(work, next, flow.WithCondition(cond))
			require.NoError(t, err)
			link(t, work, other)

			require.NoError(t, runFlows(t, p))
			require.True(t, lane.Load())
			require.EqualValues(t, 1, asked.Load())
		})
	}
}
