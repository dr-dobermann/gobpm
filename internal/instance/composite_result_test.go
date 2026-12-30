package instance

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/adhoc"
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
)

// The declared result of an iterated Sub-Process (ADR-025, §2.6.1), FIX-057.

// iterCount reads loopCounter.
func iterCount(ctx context.Context, src data.Source) (int, error) {
	d, err := src.Find(ctx, data.LoopCounterName)
	if err != nil {
		return 0, err
	}

	n, _ := d.Value().Get(ctx).(int)

	return n, nil
}

// writesOut leaves "v<iteration>" under the name out, but nothing in the iterations of
// skip. runs counts the bodies of each iteration.
func writesOut(
	t *testing.T, runs *[3]atomic.Int32, skip ...int,
) service.Operation {
	t.Helper()

	op, err := gooper.New("write-out",
		func(ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			d, err := r.GetData(data.LoopCounterName)
			if err != nil {
				return nil, err
			}

			n, _ := d.Value().Get(ctx).(int)
			runs[n].Add(1)

			if slices.Contains(skip, n) {
				return nil, nil
			}

			return data.MustItemDefinition(
				values.NewVariable(fmt.Sprintf("v%d", n)),
				foundation.WithID("out")), nil
		})
	require.NoError(t, err)

	return op
}

// outKey makes the key "<iteration>/<out>", or an empty one for the iteration blank.
func outKey(t *testing.T, blank int) data.FormalExpression {
	t.Helper()

	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, src data.Source) (data.Value, error) {
			n, err := iterCount(ctx, src)
			if err != nil {
				return nil, err
			}

			if n == blank {
				return values.NewVariable(""), nil
			}

			d, err := src.Find(ctx, "out")
			if err != nil {
				return nil, err
			}

			num, err := src.Find(ctx, IterationNumber)
			if err != nil {
				return nil, err
			}

			return values.NewVariable(fmt.Sprintf("%v/%v",
				num.Value().Get(ctx), d.Value().Get(ctx))), nil
		})
}

const noBlank = -1

// mappedKinds are the three kinds of iteration, each with three iterations and a map
// under the name all.
func mappedKinds(
	t *testing.T, blank int, more ...activities.MultiInstanceOption,
) map[string]activities.LoopCharacteristics {
	t.Helper()

	sl, err := activities.NewStandardLoop(loopCondLt(t, 3),
		activities.WithLoopResultMap("all", "out", outKey(t, blank)))
	require.NoError(t, err)

	mi := func(opts ...activities.MultiInstanceOption,
	) activities.LoopCharacteristics {
		res, err := activities.NewMultiInstance(append(append(opts,
			activities.WithCardinality(cardExpr(t, 3)),
			activities.WithResultMap("all", "out", outKey(t, blank))),
			more...)...)
		require.NoError(t, err)

		return res
	}

	return map[string]activities.LoopCharacteristics{
		"standard loop": sl,
		"sequential":    mi(activities.WithSequential()),
		"parallel":      mi(),
	}
}

func resultInstance(t *testing.T, s *snapshot.Snapshot) *Instance {
	t.Helper()

	inst, err := New(s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil)
	require.NoError(t, err)

	return inst
}

// openGate lets every catch of the body through at once.
func openGate() *atomic.Int32 {
	var gate atomic.Int32

	gate.Store(100)

	return &gate
}

func requireMap(t *testing.T, inst *Instance, want map[string]any) {
	t.Helper()

	d, err := inst.DataReader().GetData("all")
	require.NoError(t, err)

	m, ok := d.Value().(data.Map)
	require.True(t, ok)

	got := map[string]any{}

	for _, k := range m.Keys() {
		v, err := m.Entry(context.Background(), k)
		require.NoError(t, err)

		if val, ok := v.(data.Value); ok {
			v = val.Get(context.Background())
		}

		got[k] = v
	}

	require.Equal(t, want, got)
}

func requireSlots(t *testing.T, inst *Instance, name string, want ...any) {
	t.Helper()

	d, err := inst.DataReader().GetData(name)
	require.NoError(t, err)

	col, ok := d.Value().(data.Collection)
	require.True(t, ok)
	require.Equal(t, want, col.GetAll(context.Background()))
}

var allThree = map[string]any{"0/v0": "v0", "1/v1": "v1", "2/v2": "v2"}

// FIX-057 T-1, and T-4 for an array.
func TestALoopedSubProcessFillsItsArray(t *testing.T) {
	for name, tc := range map[string]struct {
		skip []int
		want []any
	}{
		"every pass has a result":  {want: []any{"v0", "v1", "v2"}},
		"the middle pass has none": {skip: []int{1}, want: []any{"v0", nil, "v2"}},
		"the last pass has none":   {skip: []int{2}, want: []any{"v0", "v1", nil}},
	} {
		t.Run(name, func(t *testing.T) {
			var runs [3]atomic.Int32

			sl, err := activities.NewStandardLoop(loopCondLt(t, 3),
				activities.WithLoopResultArray("all", "out"))
			require.NoError(t, err)

			inst := resultInstance(t, gatedBodyProcess(t, "res-array",
				writesOut(t, &runs, tc.skip...), openGate(), sl))
			runToDone(t, inst)

			require.Equal(t, Completed, inst.State())
			requireSlots(t, inst, "all", tc.want...)
		})
	}
}

// FIX-057 T-2, and T-4 for a map.
func TestAnIteratedSubProcessFillsItsMap(t *testing.T) {
	for name, lc := range mappedKinds(t, noBlank) {
		t.Run(name, func(t *testing.T) {
			var runs [3]atomic.Int32

			inst := resultInstance(t, gatedBodyProcess(t, "res-map",
				writesOut(t, &runs), openGate(), lc))
			runToDone(t, inst)

			require.Equal(t, Completed, inst.State())
			requireMap(t, inst, allThree)
		})

		t.Run(name+", an iteration without a result", func(t *testing.T) {
			var runs [3]atomic.Int32

			inst := resultInstance(t, gatedBodyProcess(t, "res-map-gap",
				writesOut(t, &runs, 1), openGate(), lc))
			runToDone(t, inst)

			require.Equal(t, Completed, inst.State())
			requireMap(t, inst, map[string]any{"0/v0": "v0", "2/v2": "v2"})
		})
	}
}

// FIX-057 T-3: a refused key is a failure of the activity, not of the instance.
func TestAnEmptyKeyOfASubProcessOpensAnIncident(t *testing.T) {
	for name, lc := range mappedKinds(t, 1) {
		t.Run(name, func(t *testing.T) {
			var runs [3]atomic.Int32

			inst := resultInstance(t, gatedBodyProcess(t, "res-blank",
				writesOut(t, &runs), openGate(), lc))
			runToLoopExit(t, inst)

			require.Equal(t, Active, inst.State())

			inc := requireOpenIncidentAt(t, inst, "res-blank-body")
			require.Contains(t, inc.cause, "empty result key")

			_, err := inst.DataReader().GetData("all")
			require.Error(t, err, "nothing is published")
		})
	}
}

// FIX-057 T-5: iteration 1 waits inside its scope when the instance is saved.
func TestTheMapOfASubProcessSurvivesARestart(t *testing.T) {
	for name, lc := range mappedKinds(t, noBlank) {
		t.Run(name, func(t *testing.T) {
			var (
				runs [3]atomic.Int32
				gate atomic.Int32
			)

			gate.Store(1) // iteration 0 passes, the others wait

			s := gatedBodyProcess(t, "res-restart", writesOut(t, &runs), &gate, lc)

			doc := captureAt(t, s, func(d *checkpoint.Document) bool {
				rec := hostMI(d, "res-restart")

				return rec != nil && rec.Completed == 1 && openScope(d) &&
					atCatch(d, "res-restart") >= 1 &&
					(name != "parallel" || atCatch(d, "res-restart") == 2)
			})

			gate.Store(100)
			requireMap(t, restoreToDone(t, doc, s), allThree)
			require.EqualValues(t, 1, runs[0].Load())
		})
	}
}

// FIX-057 T-6: the collection of the standard and a map are independent.
func TestAParallelSubProcessFillsCollectionAndMap(t *testing.T) {
	var runs [3]atomic.Int32

	lc := mappedKinds(t, noBlank,
		activities.WithOutputCollection("list", "out"))["parallel"]
	inst := resultInstance(t, gatedBodyProcess(t, "res-both",
		writesOut(t, &runs), openGate(), lc))
	runToDone(t, inst)

	requireMap(t, inst, allThree)
	requireSlots(t, inst, "list", "v0", "v1", "v2")
}

// FIX-057 T-7: select takes a ready case at random, so one try proves nothing.
func TestADrainedIterationIsNotCanceled(t *testing.T) {
	_, _, _, host := decoratorFixture(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for range 100 {
		e := newScopeExec(host, host.currentStep(), 0)
		e.segment = "sp-0"
		close(e.drain)
		require.NoError(t, e.awaitDrain(ctx))
	}

	e := newScopeExec(host, host.currentStep(), 0)
	e.segment = "sp-0"
	require.ErrorIs(t, e.awaitDrain(ctx), context.Canceled)

	// a pass in turn may be canceled with the whole activity, and stays canceled
	canceled := false

	for range 100 {
		e := newScopeExec(host, host.currentStep(), 0)
		close(e.drain)
		canceled = canceled || e.awaitDrain(ctx) != nil
	}

	require.True(t, canceled)
}

// FIX-057 T-3: a pass counts as completed when its result is taken, and an instance that
// fails at the taking doesn't go on with the scope.
func TestAPassWithoutItsResultIsNotCompleted(t *testing.T) {
	_, ls, node, host := decoratorFixture(t)
	m := ls.ensureIterMirror(host, iterKindStdLoop)
	entry := &scopeEntry{host: host, node: node, iterating: true}

	// no scope is open there, so nothing can be read
	entry.capture = newIterationCapture("",
		newResultAssembly(mappedResult(t), 1), 0)
	require.True(t, ls.takeIteration(context.Background(), entry, "/gone"))
	require.Error(t, entry.capture.failed())
	require.Zero(t, m.completed)

	// the slot that the result belongs to doesn't exist
	entry.capture = nil
	host.miState = &miState{
		staging:    values.NewArray[any](),
		outputItem: "result",
	}
	require.NoError(t, ls.inst.sc.bindDataItemAt(host.scopePath, "result", 1))
	host.setLoopCounter(5)
	require.False(t, ls.takeIteration(context.Background(), entry, host.scopePath))
	require.True(t, ls.stopping)
	require.Zero(t, m.completed)
}

// A result that can't be read from its scope is an error of the capture.
func TestTakeResultWithoutAScope(t *testing.T) {
	_, ls, node, _ := decoratorFixture(t)
	c := newIterationCapture("", newResultAssembly(mappedResult(t), 1), 0)

	require.Error(t, ls.takeResult(context.Background(), c, node, "/nowhere"))
	require.Nil(t, newIterationCapture("", nil, 0))
}

func mappedResult(t *testing.T) *activities.ResultStrategy {
	t.Helper()

	mi, err := activities.NewMultiInstance(
		activities.WithCardinality(cardExpr(t, 1)),
		activities.WithResultMap("all", "out", outKey(t, noBlank)))
	require.NoError(t, err)

	return mi.Result()
}

// endedEarly builds a process whose iterated Sub-Process never drains: a Terminate End
// Event ends it, or the completion condition of an Ad-Hoc one while "slow" runs.
func endedEarly(
	t *testing.T, key string, adHoc bool, op service.Operation,
	lch activities.LoopCharacteristics,
) *snapshot.Snapshot {
	t.Helper()

	var r adhoc.Router
	if adHoc {
		r = atOnce{"work", "slow"}
	}

	return endedEarlyBy(t, key, r, op, lch, nil)
}

// endedEarlyBy takes the Router, nil for the Terminate End Event. With a gate the event
// comes after a catch that waits for it, and "slow" doesn't run.
func endedEarlyBy(
	t *testing.T, key string, r adhoc.Router, op service.Operation,
	lch activities.LoopCharacteristics, gate *atomic.Int32,
) *snapshot.Snapshot {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	opts := []options.Option{
		foundation.WithID(key + "-body"), activities.WithLoop(lch),
	}
	if r != nil {
		opts = append(opts, activities.WithAdHoc(r),
			activities.WithAdHocCompletion(boolExpr(t, true)))
	}

	body, err := activities.NewSubProcess("body", opts...)
	require.NoError(t, err)

	work, err := activities.NewServiceTask("work", op,
		activities.WithoutParams(), foundation.WithID("work"))
	require.NoError(t, err)

	hangs, err := gooper.New("slow", func(ctx context.Context, _ service.DataReader,
		_ *data.ItemDefinition) (*data.ItemDefinition, error) {
		<-ctx.Done()

		return nil, ctx.Err()
	})
	require.NoError(t, err)

	slow, err := activities.NewServiceTask("slow", hangs,
		activities.WithoutParams(), foundation.WithID("slow"))
	require.NoError(t, err)

	require.NoError(t, body.Add(work))

	if gate == nil {
		require.NoError(t, body.Add(slow))
	}

	if r == nil {
		bStart, err := events.NewStartEvent("b-start")
		require.NoError(t, err)

		stop := terminateEnd(t, "b-stop")

		for _, e := range []flow.Element{bStart, stop} {
			require.NoError(t, body.Add(e))
		}

		link(t, bStart, work)

		if gate == nil {
			link(t, bStart, slow)
			link(t, work, stop)
		} else {
			catch, err := events.NewIntermediateCatchEvent("b-catch",
				gatedCond(t, gate), foundation.WithID(key+"-b-catch"))
			require.NoError(t, err)
			require.NoError(t, body.Add(catch))

			link(t, work, catch)
			link(t, catch, stop)
		}
	}

	for _, e := range []flow.Element{start, body, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, body)
	link(t, body, end)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	return s
}

// atOnce starts its activities together, and nothing more.
type atOnce []string

func (r atOnce) Next(_ context.Context, s adhoc.State) ([]string, error) {
	if len(s.Completed)+len(s.Running) > 0 {
		return nil, nil
	}

	return r, nil
}

// FIX-057 T-8: an iteration that ends from inside is completed and gives what it has.
func TestAnIterationThatEndsEarlyGivesItsResult(t *testing.T) {
	for end, adHoc := range map[string]bool{"terminate": false, "ad-hoc": true} {
		t.Run(end+", array", func(t *testing.T) {
			var runs [3]atomic.Int32

			sl, err := activities.NewStandardLoop(loopCondLt(t, 3),
				activities.WithLoopResultArray("all", "out"))
			require.NoError(t, err)

			inst := resultInstance(t,
				endedEarly(t, "early", adHoc, writesOut(t, &runs, 1), sl))
			runToDone(t, inst)

			require.Equal(t, Completed, inst.State())
			requireSlots(t, inst, "all", "v0", nil, "v2")
		})

		for kind, lc := range mappedKinds(t, noBlank) {
			t.Run(end+", map, "+kind, func(t *testing.T) {
				var runs [3]atomic.Int32

				inst := resultInstance(t,
					endedEarly(t, "early", adHoc, writesOut(t, &runs), lc))
				runToDone(t, inst)

				require.Equal(t, Completed, inst.State())
				requireMap(t, inst, allThree)
			})
		}

		for kind, lc := range mappedKinds(t, noBlank,
			activities.WithOutputCollection("list", "out")) {
			if kind == "standard loop" {
				continue
			}

			t.Run(end+", output collection, "+kind, func(t *testing.T) {
				var runs [3]atomic.Int32

				inst := resultInstance(t,
					endedEarly(t, "early", adHoc, writesOut(t, &runs, 1), lc))
				runToDone(t, inst)

				require.Equal(t, Completed, inst.State())
				requireSlots(t, inst, "list", "v0", nil, "v2")
			})
		}
	}
}

// FIX-057 T-9: an earlier engine recorded an array without any slot.
func TestAnArrayWithoutTheEarlierPassesIsFilledUp(t *testing.T) {
	sl, err := activities.NewStandardLoop(loopCondLt(t, 3),
		activities.WithLoopResultArray("all", "out"))
	require.NoError(t, err)

	a := newResultAssembly(sl.Result(), 0)
	rec, err := a.record(context.Background(), "t")
	require.NoError(t, err)

	b := newResultAssembly(sl.Result(), 0)
	require.NoError(t, b.restore(context.Background(), rec))
	require.NoError(t, b.set(2, "v2"))
	require.Equal(t, []any{nil, nil, "v2"},
		b.byOrdinal.GetAll(context.Background()))
}

// FIX-057 T-8: what a track of the last pass still reports isn't about the scope that the
// next pass has opened under the same path.
func TestALateTrackDoesNotTouchTheNextPass(t *testing.T) {
	_, ls, node, host := decoratorFixture(t)
	path := scope.DataPath("/std-loop-sp/sp-body")
	entry := &scopeEntry{host: host, node: node, active: 1}
	ls.scopes[path] = entry

	late, err := newTrack(node, ls.inst, nil)
	require.NoError(t, err)

	late.scopePath, late.interrupted, late.scopeGone = path, true, true

	for _, kind := range []trackEventKind{
		evScopeTerminate, evTransactionCancel, evEscalate, evCompensate,
	} {
		_, counts := ls.settled(trackEvent{kind: kind, track: late})
		require.False(t, counts)
	}

	ls.decScope(context.Background(), late)
	require.Equal(t, 1, entry.active)

	// nor does the activity that it has left belong to the ledger of the next pass
	var ran atomic.Int32

	left := hitTask(t, "left", &ran, "", 0)
	guard(t, left, "undo", &ran)

	moved := trackEvent{kind: evMoved, track: late, compSnapshot: []data.Data{}}
	ls.recordLeafCompletion(moved, left)
	require.Empty(t, ls.ledgers[path])

	late.scopeGone = false
	ls.recordLeafCompletion(moved, left)
	require.Len(t, ls.ledgers[path], 1)
}

// FIX-057 T-8: the condition ends an iteration also if nothing else runs.
func TestAConditionMetByTheLastActivityLeavesAGap(t *testing.T) {
	for kind, lc := range mappedKinds(t, noBlank,
		activities.WithOutputCollection("list", "out")) {
		if kind == "standard loop" {
			continue
		}

		t.Run(kind, func(t *testing.T) {
			var runs [3]atomic.Int32

			inst := resultInstance(t, endedEarlyBy(t, "alone", atOnce{"work"},
				writesOut(t, &runs, 1), lc, nil))
			runToDone(t, inst)

			require.Equal(t, Completed, inst.State())
			requireSlots(t, inst, "list", "v0", nil, "v2")
		})
	}
}

// FIX-057 T-10: the wait of a restored body is over at once, so the Terminate End Event
// is mostly reached before the host has attached to the scope.
func TestARestoredPassThatTerminatesIsNotRunAgain(t *testing.T) {
	for kind, lc := range mappedKinds(t, noBlank) {
		if kind == "parallel" {
			continue
		}

		t.Run(kind, func(t *testing.T) {
			var (
				runs [3]atomic.Int32
				gate atomic.Int32
			)

			s := endedEarlyBy(t, "again", nil, writesOut(t, &runs), lc, &gate)
			doc := captureAt(t, s, func(d *checkpoint.Document) bool {
				return openScope(d) && atCatch(d, "again") == 1
			})

			gate.Store(1000)

			for range 30 {
				requireMap(t, restoreToDone(t, doc, s), allThree)
			}

			require.EqualValues(t, 1, runs[0].Load())
		})
	}
}
