package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/expression/lite"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
	"github.com/stretchr/testify/require"
)

// In this file are the end-to-end tests of FIX-043: lists, records and wrapped
// structs through the public engine.

// step builds a task that runs fn; a non-nil value becomes the output out.
func step(
	t *testing.T, name, out string,
	fn func(ctx context.Context, r service.DataReader) (data.Value, error),
	opts ...options.Option,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(name,
		func(ctx context.Context, r service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			v, err := fn(ctx, r)
			if err != nil || v == nil {
				return nil, err
			}

			return data.MustItemDefinition(v, foundation.WithID(out)), nil
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(name, op,
		append([]options.Option{activities.WithoutParams(),
			foundation.WithID(name)}, opts...)...)
	require.NoError(t, err)

	return st
}

// gives is the body of a step that outputs the value mk builds.
func gives(mk func() data.Value) func(
	context.Context, service.DataReader) (data.Value, error) {
	return func(context.Context, service.DataReader) (data.Value, error) {
		return mk(), nil
	}
}

func prop(t *testing.T, name string, v data.Value) *data.Property {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	return data.MustProperty(name,
		data.MustItemDefinition(v, foundation.WithID(name)), data.ReadyDataState)
}

// chain fills c with start → nodes… → end.
func chain(
	t *testing.T, id string, add func(flow.Element) error, nodes ...flow.Element,
) {
	t.Helper()

	start, err := events.NewStartEvent(id+"-start", foundation.WithID(id+"-start"))
	require.NoError(t, err)
	end, err := events.NewEndEvent(id+"-end", foundation.WithID(id+"-end"))
	require.NoError(t, err)

	all := append(append([]flow.Element{start}, nodes...), end)
	for _, n := range all {
		require.NoError(t, add(n))
	}

	for i := range len(all) - 1 {
		link(t, all[i], all[i+1])
	}
}

func chainProc(
	t *testing.T, id string, props []*data.Property, nodes ...flow.Element,
) *process.Process {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(id, foundation.WithID(id), data.WithProperties(props...))
	require.NoError(t, err)
	chain(t, id, p.Add, nodes...)

	return p
}

// TestEmptyListInCondition (FIX-043 T-17): a condition over an empty list is an
// error of this instance; the engine goes on serving others.
func TestEmptyListInCondition(t *testing.T) {
	bad, err := process.New("bad-cond", data.WithProperties(
		prop(t, "orders", values.NewArray[string]())))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)
	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	other, err := events.NewEndEvent("other")
	require.NoError(t, err)
	route, err := gateways.NewExclusiveGateway()
	require.NoError(t, err)

	for _, n := range []flow.Element{start, route, end, other} {
		require.NoError(t, bad.Add(n))
	}

	link(t, start, route)

	cond, err := lite.Cond(`orders == "x"`)
	require.NoError(t, err)
	_, err = flow.Link(route, end, flow.WithCondition(cond))
	require.NoError(t, err)
	def, err := flow.Link(route, other)
	require.NoError(t, err)
	require.NoError(t, route.UpdateDefaultFlow(def))

	good := chainProc(t, "good", nil,
		step(t, "noop", "", gives(func() data.Value { return nil })))

	th, err := thresher.New("list-cond", thresher.WithoutBanner())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, th.Run(ctx))

	run := func(p *process.Process) error {
		_, err := th.RegisterProcess(p)
		require.NoError(t, err)
		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		return waitCompletionOrIncident(t, ctx, h)
	}

	require.ErrorContains(t, run(bad), "orders")
	require.NoError(t, run(good))
}

type hostPart struct {
	Name string `gobpm:"name"`
}

type hostBox struct {
	Cust  *hostPart   `gobpm:"cust"`
	Parts []*hostPart `gobpm:"parts"`
}

// TestRecommitNilElement (FIX-043 T-18): a wrapped struct with a nil element is
// committed twice.
func TestRecommitNilElement(t *testing.T) {
	box := func() data.Value {
		return adapters.MustWrap(&hostBox{Parts: []*hostPart{nil, {"a"}}})
	}

	require.NoError(t, runFlows(t, chainProc(t, "nil-element", nil,
		step(t, "one", "box", gives(box)), step(t, "two", "box", gives(box)))))
}

// TestListThroughAssociation (FIX-043 T-19): a list travels whole into a Data
// Object; a list of another type faults the instance.
func TestListThroughAssociation(t *testing.T) {
	run := func(id string, out data.Value) (any, error) {
		require.NoError(t, data.CreateDefaultStates())

		do, err := dataobjects.New("obj",
			data.MustItemDefinition(values.NewArray[int](),
				foundation.WithID("list-id")), data.ReadyDataState)
		require.NoError(t, err)

		op, err := gooper.New("make", func(context.Context, service.DataReader,
			*data.ItemDefinition) (*data.ItemDefinition, error) {
			return data.MustItemDefinition(out, foundation.WithID("list-id")), nil
		})
		require.NoError(t, err)

		producer, err := activities.NewServiceTask("make", op,
			activities.WithParameters(data.Output, data.MustParameter("out",
				data.MustItemAwareElement(data.MustItemDefinition(
					out.Clone(), foundation.WithID("list-id")),
					data.UnavailableDataState))))
		require.NoError(t, err)
		require.NoError(t, do.AssociateSource(producer, []string{"list-id"}, nil))

		var got atomic.Value

		p := chainProc(t, id, nil, producer, step(t, "read", "",
			func(ctx context.Context, r service.DataReader) (data.Value, error) {
				d, err := r.GetData("obj")
				if err != nil {
					return nil, err
				}

				got.Store(d.Value().Get(ctx))

				return nil, nil
			}))
		require.NoError(t, p.Add(do))

		return got.Load, runFlows(t, p)
	}

	for id, list := range map[string][]int{
		"list-empty": {}, "list-one": {1}, "list-many": {1, 2, 3},
	} {
		t.Run(id, func(t *testing.T) {
			load, err := run(id, values.NewArray(list...))
			require.NoError(t, err)
			require.Equal(t, list, load.(func() any)())
		})
	}

	t.Run("another element type", func(t *testing.T) {
		_, err := run("list-strings", values.NewArray("a"))
		require.ErrorContains(t, err, "isn't a list of")
	})
}

// priced is a step that turns `item.price` into the output r of the given kind.
func priced(t *testing.T, name, kind string, opts ...options.Option) *activities.ServiceTask {
	t.Helper()

	return step(t, name, "r",
		func(ctx context.Context, r service.DataReader) (data.Value, error) {
			d, err := r.GetData("item.price")
			if err != nil {
				return nil, err
			}

			p := values.NewVariable(d.Value().Get(ctx).(int) * 10)

			return map[string]data.Value{
				"scalar": p,
				"record": values.MustRecord(values.F("price", p)),
				"list":   values.NewArray(p.GetT()),
				"map":    values.MustMap(map[string]int{"price": p.GetT()}),
			}[kind], nil
		}, opts...)
}

// resultPath leads to the first result of the given kind.
var resultPath = map[string]string{
	"scalar": "results[0]", "record": "results[0].price",
	"list": "results[0][0]", "map": `results[0]["price"]`,
}

func pricedItems(t *testing.T) []*data.Property {
	rec := func(n int) data.Value {
		return values.MustRecord(values.F("price", values.NewVariable(n)))
	}

	return []*data.Property{prop(t, "items", values.NewArray(rec(1), rec(2)))}
}

func readInto(t *testing.T, path string, got *atomic.Value) *activities.ServiceTask {
	t.Helper()

	return step(t, "read", "",
		func(ctx context.Context, r service.DataReader) (data.Value, error) {
			d, err := r.GetData(path)
			if err != nil {
				return nil, err
			}

			got.Store(d.Value().Get(ctx))

			return nil, nil
		})
}

// TestIterationResultsKeepKind (FIX-043 T-27, T-28): an iteration reads into its
// item by a path, and a path leads into its result.
func TestIterationResultsKeepKind(t *testing.T) {
	for kind, path := range resultPath {
		for _, sequential := range []bool{true, false} {
			for _, leaf := range []bool{true, false} {
				id := kind
				opts := []activities.MultiInstanceOption{
					activities.WithInputCollection("items", "item"),
					activities.WithOutputCollection("results", "r")}

				if sequential {
					id += "-seq"
					opts = append(opts, activities.WithSequential())
				}

				if leaf {
					id += "-leaf"
				}

				t.Run(id, func(t *testing.T) {
					mi, err := activities.NewMultiInstance(opts...)
					require.NoError(t, err)

					var (
						host flow.Element
						got  atomic.Value
					)

					if leaf {
						host = priced(t, "calc", kind, activities.WithLoop(mi))
					} else {
						body, err := activities.NewSubProcess("body",
							activities.WithLoop(mi))
						require.NoError(t, err)
						chain(t, "body", body.Add, priced(t, "calc", kind))
						host = body
					}

					require.NoError(t, runFlows(t, chainProc(t, "keep-"+id,
						pricedItems(t), host, readInto(t, path, &got))))
					require.Equal(t, 10, got.Load())
				})
			}
		}
	}
}

// TestIterationDataSurvivesRestore (FIX-043 T-27, T-28): the instance is released
// in every iteration, with the results of the earlier ones staged, and once more
// after the activity published them.
func TestIterationDataSurvivesRestore(t *testing.T) {
	for kind, path := range resultPath {
		t.Run(kind, func(t *testing.T) { restoredIterations(t, kind, path) })
	}
}

// restoredIterations runs one case of TestIterationDataSurvivesRestore.
func restoredIterations(t *testing.T, kind, path string) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(activities.WithSequential(),
		activities.WithInputCollection("items", "item"),
		activities.WithOutputCollection("results", "r"))
	require.NoError(t, err)

	body, err := activities.NewSubProcess("body",
		activities.WithLoop(mi), foundation.WithID("body"))
	require.NoError(t, err)

	approve := func(id string) *activities.UserTask {
		ut, err := activities.NewUserTask(id,
			activities.WithCandidateUsers("alice"),
			activities.WithOutput("result", "string", true),
			activities.WithoutParams(), foundation.WithID(id))
		require.NoError(t, err)

		return ut
	}

	// approved first: the item is read after the restore
	chain(t, "body", body.Add, approve("in"), priced(t, "calc", kind))

	var got atomic.Value

	dist := &annCollector{}
	p := chainProc(t, "restore-"+kind, pricedItems(t),
		body, approve("after"), readInto(t, path, &got))

	th, fw, cancel := bootTaskEngine(t, "engine-"+kind, memrepo.New(), dist, p)
	defer cancel()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	approved := data.MustParameter("result", data.MustItemAwareElement(
		data.MustItemDefinition(values.NewVariable("ok")),
		data.ReadyDataState))
	done := map[string]bool{}

	require.Eventually(t, func() bool {
		for _, id := range dist.taskIDs() {
			if done[id] || fw.count(
				observability.KindInstanceState,
				observability.PhaseDehydrated) <= len(done) {
				continue
			}

			done[id] = true

			require.NoError(t, th.Claim(context.Background(), id,
				utActor{id: "alice"}))
			require.NoError(t, th.Complete(context.Background(), id,
				utActor{id: "alice"}, []data.Data{approved}))
		}

		return h.State() == thresher.StateCompleted
	}, 10*time.Second, 5*time.Millisecond)

	require.Len(t, done, 3)
	require.Equal(t, 10, got.Load())
}

// customer is a host struct whose name lies behind a pointer.
type customer struct {
	Cust *hostPart `gobpm:"cust"`
}

// TestConditionalSeesPointerChange (FIX-043 T-29): a change behind a pointer of a
// wrapped struct shows in the commit and wakes a Conditional event.
func TestConditionalSeesPointerChange(t *testing.T) {
	cond, err := lite.Cond(`box.cust.name == "new"`)
	require.NoError(t, err)
	def, err := events.NewConditionalEventDefinition(cond)
	require.NoError(t, err)
	wait, err := events.NewIntermediateCatchEvent("wait", def)
	require.NoError(t, err)

	host := &customer{Cust: &hostPart{Name: "old"}}

	var parked atomic.Bool

	// the task writes through the pointer of the struct it reads from the
	// scope, and outputs the struct again.
	change := step(t, "change", "box",
		func(ctx context.Context, r service.DataReader) (data.Value, error) {
			for !parked.Load() {
				time.Sleep(time.Millisecond)
			}

			d, err := r.GetData("box")
			if err != nil {
				return nil, err
			}

			next := d.Value().Clone()
			if err := values.SetPath(ctx, next, "cust.name",
				values.NewVariable("new")); err != nil {
				return nil, err
			}

			return next, nil
		})

	p := chainProc(t, "cond-pointer",
		[]*data.Property{prop(t, "box", adapters.MustWrap(host))}, wait)
	end, err := events.NewEndEvent("changed")
	require.NoError(t, err)
	require.NoError(t, p.Add(change))
	require.NoError(t, p.Add(end))
	link(t, change, end)

	for _, n := range p.Nodes() {
		if n.Name() == "cond-pointer-start" {
			link(t, n, change)
		}
	}

	th, err := thresher.New("cond-pointer", thresher.WithoutBanner())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, th.Run(ctx))
	_, err = th.RegisterProcess(p)
	require.NoError(t, err)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	awaitParked(t, h, 1)
	parked.Store(true)

	require.NoError(t, waitCompletionOrIncident(t, ctx, h))
	require.Equal(t, "old", host.Cust.Name, "the host's struct is not written")
}
