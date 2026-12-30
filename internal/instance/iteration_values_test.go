package instance

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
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
	"github.com/dr-dobermann/gobpm/pkg/tasks"
)

const unbound = "-"

var (
	countNames = []string{
		data.NumberOfInstancesName, data.NumberOfActiveInstancesName,
		data.NumberOfCompletedInstancesName, data.NumberOfTerminatedInstancesName,
	}

	iterationNames = append([]string{
		data.LoopCounterName, IterationNumber, IterationID, IterationMode, "item",
	}, countNames...)
)

// seen collects what the readers of a test have read.
type seen struct {
	got []string
	m   sync.Mutex
}

func (s *seen) add(v string) {
	s.m.Lock()
	defer s.m.Unlock()

	s.got = append(s.got, v)
}

func (s *seen) all() []string {
	s.m.Lock()
	defer s.m.Unlock()

	return slices.Clone(s.got)
}

// readNames prints the values of names, "-" for one that isn't found.
func readNames(
	ctx context.Context, find func(name string) (data.Data, error), names ...string,
) string {
	out := make([]string, len(names))

	for i, n := range names {
		out[i] = unbound

		if d, err := find(n); err == nil {
			out[i] = fmt.Sprint(d.Value().Get(ctx))
		}
	}

	return fmt.Sprint(out)
}

// reader is a task that reads the names of an iteration, waits for others to write theirs
// and reads them again. Both readings have to be equal.
func reader(
	t *testing.T, id string, s *seen, names []string, opts ...options.Option,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New("read", func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		before := readNames(ctx, r.GetData, names...)
		time.Sleep(2 * time.Millisecond)

		if after := readNames(ctx, r.GetData, names...); after != before {
			before += " then " + after
		}

		s.add(before)

		return data.MustItemDefinition(
			values.NewVariable("ok"), foundation.WithID("res")), nil
	})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(id, op,
		append([]options.Option{activities.WithoutParams(), foundation.WithID(id)},
			opts...)...)
	require.NoError(t, err)

	return st
}

// around is a Sub-Process with one step.
func around(
	t *testing.T, id string, step flow.Element, opts ...options.Option,
) *activities.SubProcess {
	t.Helper()

	sp, err := activities.NewSubProcess(id, append(opts, foundation.WithID(id))...)
	require.NoError(t, err)
	wire(t, sp, [2]flow.Element{startEvent(t, id+"-s"), step},
		[2]flow.Element{step, endEvent(t, id+"-e")})

	return sp
}

// withItems is a process that has the list "items".
func withItems(t *testing.T, items []string, flows ...[2]flow.Element) *process.Process {
	t.Helper()

	return withData(t, map[string]data.Value{"items": values.NewArray(items...)}, flows...)
}

// withData is a process with the given data.
func withData(
	t *testing.T, vars map[string]data.Value, flows ...[2]flow.Element,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	props := make([]*data.Property, 0, len(vars))
	for name, v := range vars {
		props = append(props, data.MustProperty(name,
			data.MustItemDefinition(v, foundation.WithID(name)), data.ReadyDataState))
	}

	p, err := process.New("items", foundation.WithID("items-p"),
		data.WithProperties(props...))
	require.NoError(t, err)
	wire(t, p, flows...)

	return p
}

// iterates makes the loop characteristics of a kind over the list "items" of n elements.
func iterates(
	t *testing.T, kind string, n int, opts ...activities.MultiInstanceOption,
) options.Option {
	t.Helper()

	if kind == iterKindStdLoop {
		return loopTimes(t, n)
	}

	if kind == iterKindMISequential {
		opts = append(opts, activities.WithSequential())
	}

	mi, err := activities.NewMultiInstance(
		append(opts, activities.WithInputCollection("items", "item"))...)
	require.NoError(t, err)

	return activities.WithLoop(mi)
}

// wantSeen is what iteration ord of n reads at its start.
func wantSeen(kind, path, id string, items []string, ord int) string {
	if kind == iterKindStdLoop {
		return fmt.Sprint([]any{ord, ord, fmt.Sprintf("%s/%s#%d", path, id, ord), kind,
			unbound, unbound, unbound, unbound, unbound})
	}

	active, completed := len(items), 0
	if kind == iterKindMISequential {
		active, completed = 1, ord
	}

	return fmt.Sprint([]any{ord, ord, fmt.Sprintf("%s/%s#%d", path, id, ord), kind,
		items[ord], len(items), active, completed, 0})
}

var iterationKinds = []string{iterKindStdLoop, iterKindMISequential, iterKindMIParallel}

func ran(t *testing.T, p *process.Process) (*Instance, State) {
	t.Helper()

	inst, _, _, _ := recorded(t, p)

	return inst, ended(t, inst)
}

// FIX-096 T-1, T-2: two iterated activities at one moment don't see the values of each
// other, and nothing of them is left behind.
func TestIteratedActivitiesKeepTheirValuesApart(t *testing.T) {
	items := []string{"a", "b", "c", "d"}

	for _, kind := range iterationKinds {
		for _, composite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, composite %v", kind, composite), func(t *testing.T) {
				var (
					got   = map[string]*seen{"one": {}, "two": {}}
					after seen
				)

				activity := func(id string) flow.Element {
					loop := iterates(t, kind, len(items))
					if !composite {
						return reader(t, id, got[id], iterationNames, loop)
					}

					return around(t, id, reader(t, id+"-in", got[id], iterationNames), loop)
				}

				split, join := fork(t), fork(t)
				one, two := activity("one"), activity("two")
				last := reader(t, "after", &after, iterationNames)

				inst, state := ran(t, withItems(t, items,
					[2]flow.Element{startEvent(t, "s"), split},
					[2]flow.Element{split, one}, [2]flow.Element{split, two},
					[2]flow.Element{one, join}, [2]flow.Element{two, join},
					[2]flow.Element{join, last}, [2]flow.Element{last, endEvent(t, "e")}))
				require.Equal(t, Completed, state)

				for id, s := range got {
					want := make([]string, len(items))
					for i := range want {
						want[i] = wantSeen(kind, inst.sc.root.String(), id, items, i)
					}

					require.ElementsMatch(t, want, s.all())
				}

				require.Equal(t, []string{
					fmt.Sprint(slices.Repeat([]string{unbound}, len(iterationNames)))},
					after.all())

				total := len(items)
				if kind == iterKindStdLoop {
					total = 0
				}

				require.Equal(t, iterationFact{
					Kind: kind, Total: total, Completed: len(items),
				}, inst.iterations.byActivity["one"])
			})
		}
	}
}

// FIX-096 T-3: the account of an activity is there from its first iteration on.
func TestTheAccountStartsWithTheActivity(t *testing.T) {
	for _, kind := range iterationKinds {
		t.Run(kind, func(t *testing.T) {
			var s seen

			work := reader(t, "work", &s, []string{"RUNTIME/" + Iterations},
				iterates(t, kind, 1))
			_, state := ran(t, withItems(t, []string{"a"},
				[2]flow.Element{startEvent(t, "s"), work},
				[2]flow.Element{work, endEvent(t, "e")}))
			require.Equal(t, Completed, state)

			total := 1
			if kind == iterKindStdLoop {
				total = 0
			}

			require.Equal(t, []string{
				fmt.Sprintf("[map[work:{%s %d 0 0}]]", kind, total)}, s.all())
		})
	}
}

// FIX-096 T-4: the expressions of a Multi-Instance read the counts of their moment, and
// the values of the iteration that has just completed.
func TestTheExpressionsReadThePresentCounts(t *testing.T) {
	names := append([]string{data.LoopCounterName, "item", "res"}, countNames...)

	for _, kind := range iterationKinds[1:] {
		for _, composite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, composite %v", kind, composite), func(t *testing.T) {
				var cond, behavior, exit seen

				reads := func(s *seen, res bool, names []string) data.FormalExpression {
					return joinCond(func(ctx context.Context, ds data.Source) bool {
						s.add(readNames(ctx, func(n string) (data.Data, error) {
							return ds.Find(ctx, n)
						}, names...))

						return res
					})
				}

				ite, err := events.NewImplicitThrowEvent("cx", signalDef(t, "cx"))
				require.NoError(t, err)

				cbd, err := activities.NewComplexBehaviorDefinition(
					reads(&behavior, false, names), ite)
				require.NoError(t, err)

				loop := iterates(t, kind, 3,
					activities.WithOutputCollection("all", "res"),
					activities.WithCompletionCondition(joinCond(
						func(ctx context.Context, ds data.Source) bool {
							cond.add(readNames(ctx, func(n string) (data.Data, error) {
								return ds.Find(ctx, n)
							}, names...))

							d, ferr := ds.Find(ctx, data.NumberOfCompletedInstancesName)

							return ferr == nil && d.Value().Get(ctx) == 2
						})),
					activities.WithBehavior(activities.BehaviorComplex),
					activities.WithComplexBehavior(cbd))

				var work flow.Element
				if composite {
					work = around(t, "work", lastOneRuns(t, "in"), loop)
				} else {
					work = lastOneRuns(t, "work", loop)
				}

				p := withItems(t, []string{"a", "b", "c"},
					[2]flow.Element{startEvent(t, "s"), work})

				for i, c := range []data.FormalExpression{
					reads(&exit, true, countNames), reads(&seen{}, true, nil),
				} {
					e := endEvent(t, fmt.Sprint("e", i))
					require.NoError(t, p.Add(e))

					_, err = flow.Link(work.(flow.SequenceSource),
						e.(flow.SequenceTarget), flow.WithCondition(c))
					require.NoError(t, err)
				}

				inst, state := ran(t, p)
				require.Equal(t, Completed, state)

				require.Len(t, cond.all(), 2)
				require.Equal(t, cond.all(), behavior.all())

				for i, got := range cond.all() {
					active := 2 - i
					if kind == iterKindMISequential {
						active = 0
					}

					want := func(ord int) string {
						return fmt.Sprint([]any{ord, string(rune('a' + ord)), "ok",
							3, active, i + 1, 0})
					}

					if kind == iterKindMISequential {
						require.Equal(t, want(i), got)
					} else {
						require.Contains(t, []string{want(0), want(1)}, got)
					}
				}

				require.Equal(t, []string{"[3 0 2 1]"}, exit.all())
				require.Equal(t, iterationFact{
					Kind: kind, Total: 3, Completed: 2, Terminated: 1,
				}, inst.iterations.byActivity["work"])
			})
		}
	}
}

// lastOneRuns is a task whose third iteration runs until it is canceled.
func lastOneRuns(
	t *testing.T, id string, opts ...options.Option,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New("run", func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		if readNames(ctx, r.GetData, data.LoopCounterName) == "[2]" {
			<-ctx.Done()

			return nil, ctx.Err()
		}

		return data.MustItemDefinition(
			values.NewVariable("ok"), foundation.WithID("res")), nil
	})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(id, op,
		append([]options.Option{activities.WithoutParams(), foundation.WithID(id)},
			opts...)...)
	require.NoError(t, err)

	return st
}

// FIX-096 T-4: a loop has only its ordinal.
func TestALoopConditionReadsOnlyTheOrdinal(t *testing.T) {
	for _, before := range []bool{false, true} {
		var s seen

		sl, err := activities.NewStandardLoop(joinCond(
			func(ctx context.Context, ds data.Source) bool {
				s.add(readNames(ctx, func(n string) (data.Data, error) {
					return ds.Find(ctx, n)
				}, append([]string{data.LoopCounterName}, countNames...)...))

				return len(s.all()) < 2
			}), append([]activities.StandardLoopOption{}, testBefore(before)...)...)
		require.NoError(t, err)

		work := reader(t, "work", &seen{}, nil, activities.WithLoop(sl))
		_, state := ran(t, joinProcess(t,
			[2]flow.Element{startEvent(t, "s"), work},
			[2]flow.Element{work, endEvent(t, "e")}))
		require.Equal(t, Completed, state)

		want := []string{"[1 - - - -]", "[2 - - - -]"}
		if before {
			want = []string{"[0 - - - -]", "[1 - - - -]"}
		}

		require.Equal(t, want, s.all())
	}
}

func testBefore(before bool) []activities.StandardLoopOption {
	if before {
		return []activities.StandardLoopOption{activities.WithTestBefore()}
	}

	return nil
}

// FIX-096 T-5: an iteration without a result has an empty slot, whatever the scope around
// the activity holds under the name of the result: here it is that of the list around.
func TestAnIterationWithoutAResultLeavesAGap(t *testing.T) {
	results := map[string]func() *data.ItemDefinition{
		"none": func() *data.ItemDefinition { return nil },
		"null": func() *data.ItemDefinition {
			return data.MustItemDefinition(
				values.NewVariable[any](nil), foundation.WithID("items"))
		},
	}

	for _, kind := range iterationKinds {
		for name, result := range results {
			for _, composite := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, composite %v", kind, name, composite),
					func(t *testing.T) { leavesAGap(t, kind, result, composite) })
			}
		}
	}
}

func leavesAGap(
	t *testing.T, kind string, result func() *data.ItemDefinition, composite bool,
) {
	t.Helper()

	op, err := gooper.New("give", func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		ord := readNames(ctx, r.GetData, data.LoopCounterName)
		if ord == "[1]" {
			return result(), nil
		}

		return data.MustItemDefinition(
			values.NewVariable(ord), foundation.WithID("items")), nil
	})
	require.NoError(t, err)

	var loop options.Option

	if kind == iterKindStdLoop {
		sl, lerr := activities.NewStandardLoop(
			loopCondLt(t, 3), activities.WithLoopResultArray("all", "items"))
		require.NoError(t, lerr)

		loop = activities.WithLoop(sl)
	} else {
		loop = iterates(t, kind, 3, activities.WithOutputCollection("all", "items"),
			activities.WithResultMap("declared", "items", ordinalKey(t)))
	}

	give := func(opts ...options.Option) flow.Element {
		st, terr := activities.NewServiceTask("give", op,
			append(opts, activities.WithoutParams())...)
		require.NoError(t, terr)

		return st
	}

	work := give(loop)
	if composite {
		work = around(t, "work", give(), loop)
	}

	inst, state := ran(t, withItems(t, []string{"a", "b", "c"},
		[2]flow.Element{startEvent(t, "s"), work},
		[2]flow.Element{work, endEvent(t, "e")}))
	require.Equal(t, Completed, state)

	d, err := inst.sc.plane.GetData(inst.sc.root, "all")
	require.NoError(t, err)

	col, ok := d.Value().(data.Collection)
	require.True(t, ok)
	require.Equal(t, []any{"[0]", nil, "[2]"}, col.GetAll(t.Context()))

	if kind == iterKindStdLoop {
		return
	}

	d, err = inst.sc.plane.GetData(inst.sc.root, "declared")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"i0": "[0]", "i2": "[2]"}, d.Value().Get(t.Context()))
}

// ordinalKey is a key made of the ordinal of the iteration.
func ordinalKey(t *testing.T) data.FormalExpression {
	t.Helper()

	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			d, err := ds.Find(ctx, data.LoopCounterName)
			if err != nil {
				return nil, err
			}

			return values.NewVariable(fmt.Sprint("i", d.Value().Get(ctx))), nil
		})
}

// FIX-096 T-6: a negative cardinality is an error that names the activity and the value.
func TestANegativeCardinalityIsAnError(t *testing.T) {
	work := reader(t, "work", &seen{}, nil, parallelMI(t, -2))
	s := withItems(t, nil, [2]flow.Element{startEvent(t, "s"), work},
		[2]flow.Element{work, endEvent(t, "e")})
	inst, _, _, _ := recorded(t, s)

	eventually(t, "the activity has an incident", func() bool {
		return len(inst.IncidentViews()) == 1
	})

	require.Contains(t, inst.IncidentViews()[0].Cause, `"work" is negative: -2`)
}

// FIX-096 T-7: a restored iteration of a Sub-Process has its values.
func TestARestoredIterationHasItsValues(t *testing.T) {
	items := []string{"a", "b", "c"}

	for _, kind := range iterationKinds {
		t.Run(kind, func(t *testing.T) {
			var s seen

			held, tick := holdCalls(2), newTicker()
			hold, read := held.task(t, "hold"), reader(t, "read", &s, iterationNames)

			sub, err := activities.NewSubProcess("work", foundation.WithID("work"),
				iterates(t, kind, len(items)))
			require.NoError(t, err)
			wire(t, sub, [2]flow.Element{startEvent(t, "is"), hold},
				[2]flow.Element{hold, read}, [2]flow.Element{read, endEvent(t, "ie")})

			split := fork(t)
			inst, snap, store, stop := recorded(t, withItems(t, items,
				append([][2]flow.Element{
					{startEvent(t, "s"), split},
					{split, sub}, {sub, endEvent(t, "e")},
				}, tick.flows(t, split)...)...))

			done := 1
			if kind == iterKindMIParallel {
				done = 2
			}

			eventually(t, "one iteration is held", func() bool {
				return len(s.all()) == done && held.calls.Load() == int32(done+1) &&
					completedIterations(inst) == done
			})

			doc := tick.record(t, store, stop)

			require.Equal(t, Completed, ended(t, afterRestart(t, doc, snap)))

			want := make([]string, len(items))
			for i := range want {
				want[i] = wantSeen(kind, inst.sc.root.String(), "work", items, i)
			}

			require.ElementsMatch(t, want, s.all())
		})
	}
}

// FIX-096 T-4: a restore evaluates the condition over the iteration that completed last,
// and not over the one that its number would suggest.
func TestARestoredConditionReadsTheLastIteration(t *testing.T) {
	var (
		free atomic.Bool
		cond seen
	)

	op, err := gooper.New("run", func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		if readNames(ctx, r.GetData, "item") != "[c]" && !free.Load() {
			<-ctx.Done()

			return nil, ctx.Err()
		}

		return nil, nil
	})
	require.NoError(t, err)

	body, err := activities.NewServiceTask("in", op, activities.WithoutParams())
	require.NoError(t, err)

	work := around(t, "work", body, iterates(t, iterKindMIParallel, 3,
		activities.WithCompletionCondition(joinCond(
			func(ctx context.Context, ds data.Source) bool {
				cond.add(readNames(ctx, func(n string) (data.Data, error) {
					return ds.Find(ctx, n)
				}, "item", data.NumberOfCompletedInstancesName))

				return false
			}))))

	split, tick, later := fork(t), newTicker(), holdCalls(1, 2)
	beside := later.task(t, "beside")
	inst, snap, store, stop := recorded(t, withItems(t, []string{"a", "b", "c"},
		append([][2]flow.Element{
			{startEvent(t, "s"), split},
			{split, work}, {work, endEvent(t, "e")},
			{split, beside}, {beside, endEvent(t, "be")},
		}, tick.flows(t, split)...)...))

	eventually(t, "the last iteration is counted", func() bool {
		return completedIterations(inst) == 1 && len(cond.all()) == 1 &&
			later.calls.Load() == 1
	})

	doc := tick.record(t, store, stop)

	// a second restart, before another iteration completes, asks the same
	rt := cpRuntime(t)
	store = &savesStore{Repository: rt.Repository()}
	again, _ := observedRestartOn(t, savesRuntime{rt, store}, doc, snap,
		WithCheckpointing("engine-B", "engine-A", time.Minute))
	eventually(t, "the restored iterations run", func() bool {
		return later.calls.Load() == 2 && len(cond.all()) == 2
	})
	later.release(2)

	doc = recordWith(t, store, func(d *checkpoint.Document) bool {
		return !slices.ContainsFunc(d.Tracks, func(r checkpoint.TrackRecord) bool {
			return r.NodeID == beside.ID()
		})
	})
	again.Cancel()

	free.Store(true)
	require.Equal(t, Completed, ended(t, afterRestart(t, doc, snap)))
	require.Equal(t, []string{"[c 1]", "[c 1]", "[c 1]"}, cond.all()[:3])
}

// FIX-096 T-4: an output that the iteration hasn't given is no value for the conditions, and
// they don't get the one that the scope around holds under this name.
func TestAConditionReadsNoForeignOutput(t *testing.T) {
	for _, kind := range iterationKinds[1:] {
		t.Run(kind, func(t *testing.T) {
			var cond seen

			op, err := gooper.New("none", func(
				context.Context, service.DataReader, *data.ItemDefinition,
			) (*data.ItemDefinition, error) {
				return nil, nil
			})
			require.NoError(t, err)

			work, err := activities.NewServiceTask("work", op, activities.WithoutParams(),
				iterates(t, kind, 2, activities.WithOutputCollection("all", "outer"),
					activities.WithCompletionCondition(joinCond(
						func(ctx context.Context, ds data.Source) bool {
							cond.add(readNames(ctx, func(n string) (data.Data, error) {
								return ds.Find(ctx, n)
							}, "outer"))

							return false
						}))))
			require.NoError(t, err)

			_, state := ran(t, withData(t, map[string]data.Value{
				"items": values.NewArray("a", "b"), "outer": values.NewVariable("foreign"),
			}, [2]flow.Element{startEvent(t, "s"), work},
				[2]flow.Element{work, endEvent(t, "e")}))
			require.Equal(t, Completed, state)
			require.Equal(t, []string{"[<nil>]"}, cond.all())
		})
	}
}

// The condition of a Complex behavior reads the values too, also without a
// completionCondition and after the last iteration.
func TestAComplexBehaviorReadsTheValues(t *testing.T) {
	for _, kind := range iterationKinds[1:] {
		t.Run(kind, func(t *testing.T) {
			var got seen

			ite, err := events.NewImplicitThrowEvent("cx", signalDef(t, "cx"))
			require.NoError(t, err)
			cbd, err := activities.NewComplexBehaviorDefinition(joinCond(
				func(ctx context.Context, ds data.Source) bool {
					got.add(readNames(ctx, func(n string) (data.Data, error) {
						return ds.Find(ctx, n)
					}, "item", "res"))

					return false
				}), ite)
			require.NoError(t, err)

			work := reader(t, "work", &seen{}, nil, iterates(t, kind, 2,
				activities.WithOutputCollection("all", "res"),
				activities.WithBehavior(activities.BehaviorComplex),
				activities.WithComplexBehavior(cbd)))

			_, state := ran(t, withItems(t, []string{"a", "b"},
				[2]flow.Element{startEvent(t, "s"), work},
				[2]flow.Element{work, endEvent(t, "e")}))
			require.Equal(t, Completed, state)
			require.ElementsMatch(t, []string{"[a ok]", "[b ok]"}, got.all())
		})
	}
}

// Without a condition nobody asks for the item again, so a list that has become shorter
// meanwhile is no error.
func TestAShorterListIsNoErrorAfterTheWork(t *testing.T) {
	op, err := gooper.New("take", func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		if readNames(ctx, r.GetData, "item") == "[b]" {
			d, err := r.GetData("items")
			if err != nil {
				return nil, err
			}

			return nil, d.Value().(data.Collection).Delete(ctx, 1)
		}

		return nil, nil
	})
	require.NoError(t, err)

	work, err := activities.NewServiceTask("work", op, activities.WithoutParams(),
		iterates(t, iterKindMISequential, 2))
	require.NoError(t, err)

	inst, state := ran(t, withItems(t, []string{"a", "b"},
		[2]flow.Element{startEvent(t, "s"), work},
		[2]flow.Element{work, endEvent(t, "e")}))
	require.Equal(t, Completed, state, "%v", inst.IncidentViews())
}

// FIX-096 T-10: the condition reads the item that the iteration has worked with, whatever the
// model has put in its place meanwhile.
func TestAConditionReadsTheItemOfTheWork(t *testing.T) {
	var cond seen

	op, err := gooper.New("replace", func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		d, err := r.GetData("items")
		if err != nil {
			return nil, err
		}

		return nil, d.Value().(data.Collection).SetAt(ctx, 0, "z")
	})
	require.NoError(t, err)

	work, err := activities.NewServiceTask("work", op, activities.WithoutParams(),
		iterates(t, iterKindMISequential, 2, activities.WithCompletionCondition(joinCond(
			func(ctx context.Context, ds data.Source) bool {
				cond.add(readNames(ctx, func(n string) (data.Data, error) {
					return ds.Find(ctx, n)
				}, "item"))

				return true
			}))))
	require.NoError(t, err)

	_, state := ran(t, withItems(t, []string{"a", "b"},
		[2]flow.Element{startEvent(t, "s"), work},
		[2]flow.Element{work, endEvent(t, "e")}))
	require.Equal(t, Completed, state)
	require.Equal(t, []string{"[a]"}, cond.all())
}

// A restored activity asks its condition again. RUNTIME/ITERATIONS has the count then that
// the condition reads as numberOfCompletedInstances, whichever of them the record had first.
func TestARestoredConditionReadsOneCount(t *testing.T) {
	_, _, _, host := decoratorFixture(t)
	node := host.currentStep().node

	mi, err := activities.NewMultiInstance(activities.WithCardinality(cardExpr(t, 3)),
		activities.WithSequential(), activities.WithCompletionCondition(joinCond(
			func(context.Context, data.Source) bool {
				require.Equal(t, 1,
					host.instance.iterations.records()[node.ID()].Completed)

				return false
			})))
	require.NoError(t, err)

	host.miState = &miState{}
	start, err := host.seedSequentialStart(t.Context(), miIterator{mi: mi}, mi,
		host.currentStep(), &checkpoint.MIRecord{N: 3, Completed: 1}, 3)
	require.NoError(t, err)
	require.Equal(t, 1, start)
}

// A result that is refused leaves the earlier one of its iteration.
func TestARefusedResultChangesNothing(t *testing.T) {
	r, err := activities.NewMultiInstance(activities.WithInputCollection("items", "item"),
		activities.WithResultMap("declared", "res", ordinalKey(t),
			activities.ErrorOnKeyRewrite()))
	require.NoError(t, err)

	a := newResultAssembly(r.Result(), 2)
	require.NoError(t, a.put(0, "k0", "x"))
	require.NoError(t, a.put(1, "k1", "y"))
	require.ErrorContains(t, a.put(1, "k0", "z"), "the same result key")
	require.Equal(t, map[string]any{"k0": "x", "k1": "y"}, a.byKey)
	require.NoError(t, a.put(1, "k1", "w"))
	require.Equal(t, map[string]any{"k0": "x", "k1": "w"}, a.byKey)
}

// An iteration that a restart runs again and that gives no result this time leaves nothing
// of the earlier one.
func TestARepeatedIterationTakesItsResultBack(t *testing.T) {
	r, err := activities.NewMultiInstance(activities.WithInputCollection("items", "item"),
		activities.WithResultMap("declared", "res", ordinalKey(t)))
	require.NoError(t, err)

	a := newResultAssembly(r.Result(), 2)
	require.NoError(t, a.put(0, "k0", "x"))
	require.NoError(t, a.put(1, "k1", "y"))

	none := func(string) (data.Data, error) { return nil, errLost }
	require.NoError(t, a.take(t.Context(), nil, nil, none, 1))
	require.Equal(t, map[string]any{"k0": "x"}, a.byKey)
}

// The activity may leave memory again before another iteration completes.
func TestTheLastIterationStaysInTheRecord(t *testing.T) {
	_, ls, _, host := decoratorFixture(t)
	last := 2
	host.iterRecord = &checkpoint.IterationRecord{Last: &last}

	require.Same(t, &last, ls.ensureIterMirror(host, iterKindMIParallel).last)
}

// FIX-096 T-14: the input of an external worker may be a value of the iteration.
func TestAWorkerGetsTheValuesOfItsPass(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	disp := &capDispatcher{}
	work, err := activities.NewServiceTask("work",
		service.MustOperation("op", bpmncommon.MustMessage("in", data.MustItemDefinition(
			values.NewVariable(-1), foundation.WithID(data.LoopCounterName))), nil, nil),
		activities.WithWorker("topic"), activities.WithoutParams(),
		activities.WithLoop(mustSeqMI(t, activities.WithCardinality(cardExpr(t, 2)))))
	require.NoError(t, err)

	s, err := snapshot.New(inProcess(t, work))
	require.NoError(t, err)

	inst, err := New(s, scope.EmptyDataPath,
		enginert.Default().WithWorkerDispatcher(disp), laxEP(t), nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	savesItsRecord(t, inst)
	require.NoError(t, inst.Run(ctx))

	known := tasks.JobID("")

	for i := range 2 {
		var job tasks.Job

		eventually(t, "a job is there", func() bool {
			j, ok := disp.lastJob()
			job = j

			return ok && j.ID != known
		})

		require.Equal(t, i, job.Input.Structure().Get(ctx))
		known = job.ID
		require.NoError(t, inst.ReportJobCompletion(ctx,
			tasks.NewWorkerComplete(job.ID, nil)))
	}

	require.Equal(t, Completed, ended(t, inst))
}

// FIX-096 T-3: a loop that ends by its maximum counts the last pass too.
func TestALoopCountsItsLastPass(t *testing.T) {
	sl, err := activities.NewStandardLoop(
		loopCondLt(t, 100), activities.WithLoopMaximum(2))
	require.NoError(t, err)

	work := reader(t, "work", &seen{}, nil, activities.WithLoop(sl))
	inst, state := ran(t, joinProcess(t,
		[2]flow.Element{startEvent(t, "s"), work},
		[2]flow.Element{work, endEvent(t, "e")}))
	require.Equal(t, Completed, state)
	require.Equal(t, iterationFact{Kind: iterKindStdLoop, Completed: 2},
		inst.iterations.byActivity["work"])
}

// ADR-025, §2.7: nothing is left to cancel after the last iteration, so its completion asks
// no condition.
func TestTheLastIterationAsksNoCondition(t *testing.T) {
	for _, kind := range iterationKinds[1:] {
		var asked atomic.Int32

		work := reader(t, "work", &seen{}, nil, iterates(t, kind, 2,
			activities.WithCompletionCondition(joinCond(
				func(context.Context, data.Source) bool {
					asked.Add(1)

					return false
				}))))
		_, state := ran(t, withItems(t, []string{"a", "b"},
			[2]flow.Element{startEvent(t, "s"), work},
			[2]flow.Element{work, endEvent(t, "e")}))
		require.Equal(t, Completed, state)
		require.EqualValues(t, 1, asked.Load(), kind)
	}
}

// Data without a value is no result.
func TestDataWithoutAValueIsNoResult(t *testing.T) {
	d, err := data.NewParameter("x", data.MustItemAwareElement(
		data.MustItemDefinition(nil), data.ReadyDataState))
	require.NoError(t, err)
	require.Nil(t, resultOf(t.Context(),
		func(string) (data.Data, error) { return d, nil }, "x"))
}

// bindDataItemAt commits a value into a scope.
func (sc *instanceScope) bindDataItemAt(
	path scope.DataPath, name string, value any,
) error {
	return sc.bindValueAt(path, name, datumValue(value))
}
