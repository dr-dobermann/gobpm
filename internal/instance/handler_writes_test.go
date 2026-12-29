package instance

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
)

// What a handler reads and writes (ADR-023, §2.10 and ADR-026, §2.5).

// put is a step that writes a datum.
func put(t *testing.T, name string, val int) *activities.ServiceTask {
	t.Helper()

	return hitTask(t, "put-"+name, &atomic.Int32{}, name, val)
}

// look is a step that remembers what it reads under each name; opts add to the task.
func look(
	t *testing.T, name string, saw map[string]any, names []string, opts ...options.Option,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(name, func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		for _, n := range names {
			d, err := r.GetData(n)
			if err != nil {
				return nil, err
			}

			saw[n] = d.Value().Get(ctx)
		}

		return nil, nil
	})
	require.NoError(t, err)

	if len(opts) == 0 {
		opts = []options.Option{activities.WithoutParams()}
	}

	st, err := activities.NewServiceTask(name, op, opts...)
	require.NoError(t, err)

	return st
}

// intItem is an item with its own name as the id.
func intItem(name string, val int) *data.ItemDefinition {
	return data.MustItemDefinition(values.NewVariable(val), foundation.WithID(name))
}

// processWith is a process with int properties.
func processWith(
	t *testing.T, props map[string]int, flows ...[2]flow.Element,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	pp := make([]*data.Property, 0, len(props))
	for n, v := range props {
		pp = append(pp, data.MustProperty(n, intItem(n, v), data.ReadyDataState))
	}

	p, err := process.New("writes", data.WithProperties(pp...))
	require.NoError(t, err)
	wire(t, p, flows...)

	return p
}

// eventSub is an Event Sub-Process that runs the steps one after another.
func eventSub(
	t *testing.T, name string, trigger []options.Option, steps ...flow.Element,
) *activities.SubProcess {
	t.Helper()

	es, err := activities.NewSubProcess(name, activities.WithTriggeredByEvent())
	require.NoError(t, err)
	start, err := events.NewStartEvent(name+"-start", trigger...)
	require.NoError(t, err)
	chain(t, es, start, steps...)

	return es
}

// chain runs the steps of a container one after another, up to an End Event.
func chain(
	t *testing.T, c elementAdder, start flow.Element, steps ...flow.Element,
) {
	t.Helper()

	var ff [][2]flow.Element

	last := start
	for _, s := range steps {
		ff = append(ff, [2]flow.Element{last, s})
		last = s
	}

	wire(t, c, append(ff, [2]flow.Element{last, endEvent(t, "chain-end")})...)
}

func onCompensation(t *testing.T) []options.Option {
	t.Helper()

	ced, err := events.NewCompensationEventDefinition(nil, true)
	require.NoError(t, err)

	return []options.Option{events.WithCompensationTrigger(ced)}
}

func onError(t *testing.T, code string) []options.Option {
	t.Helper()

	return []options.Option{events.WithErrorTrigger(catching(t, code))}
}

func onEscalation(t *testing.T, interrupting bool) []options.Option {
	t.Helper()

	kind := events.WithNonInterrupting()
	if interrupting {
		kind = events.WithInterrupting()
	}

	return []options.Option{events.WithEscalationTrigger(escalationDef(t, "S")), kind}
}

// compensatedSub is a completed Sub-Process that the handler undoes.
func compensatedSub(t *testing.T, handler flow.Element) *activities.SubProcess {
	t.Helper()

	sub, err := activities.NewSubProcess("body")
	require.NoError(t, err)
	chain(t, sub, startEvent(t, "bs"), put(t, "done", 1))
	require.NoError(t, sub.Add(handler))

	return sub
}

func rootValue(t *testing.T, inst *Instance, name string) any {
	t.Helper()

	d, err := inst.sc.plane.GetData(inst.sc.root, name)
	require.NoError(t, err, name)

	return d.Value().Get(t.Context())
}

// FIX-071 T-1: the scope around an Event Sub-Process has what the handler has written.
func TestAHandlerWritesToTheScopeAroundIt(t *testing.T) {
	for name, build := range map[string]func(t *testing.T) *process.Process{
		"error": func(t *testing.T) *process.Process {
			p := processWith(t, map[string]int{"flag": 0},
				[2]flow.Element{startEvent(t, "s"), failing(t, "E")})
			require.NoError(t, p.Add(eventSub(t, "h", onError(t, "E"), put(t, "flag", 7))))

			return p
		},
		"non-interrupting": func(t *testing.T) *process.Process {
			p := processWith(t, map[string]int{"flag": 0},
				[2]flow.Element{startEvent(t, "s"), escalateEnd(t, "S")})
			require.NoError(t, p.Add(
				eventSub(t, "h", onEscalation(t, false), put(t, "flag", 7))))

			return p
		},
		"compensation": func(t *testing.T) *process.Process {
			sub := compensatedSub(t, eventSub(t, "h", onCompensation(t), put(t, "flag", 7)))
			throw := compThrow(t, "throw", sub, true)

			return processWith(t, map[string]int{"flag": 0},
				[2]flow.Element{startEvent(t, "s"), sub}, [2]flow.Element{sub, throw},
				[2]flow.Element{throw, endEvent(t, "e")})
		},
	} {
		t.Run(name, func(t *testing.T) {
			inst := runInstance(t, build(t))
			require.Equal(t, Completed, inst.State())
			require.Equal(t, 7, rootValue(t, inst, "flag"))
		})
	}
}

// FIX-071 T-2: a step of a compensation handler sees what the one before has written, and
// the snapshot for the rest.
func TestAHandlerStepReadsTheStepBefore(t *testing.T) {
	saw := map[string]any{}
	sub := compensatedSub(t, eventSub(t, "h", onCompensation(t),
		put(t, "flag", 7), look(t, "look", saw, []string{"flag", "other"})))
	late, throw := put(t, "other", 2), compThrow(t, "throw", sub, true)

	inst := runInstance(t, processWith(t, map[string]int{"flag": 0, "other": 1},
		[2]flow.Element{startEvent(t, "s"), sub}, [2]flow.Element{sub, late},
		[2]flow.Element{late, throw}, [2]flow.Element{throw, endEvent(t, "e")}))
	require.Equal(t, Completed, inst.State())
	require.Equal(t, map[string]any{"flag": 7, "other": 1}, saw)
	require.Equal(t, 7, rootValue(t, inst, "flag"))
	require.Equal(t, 2, rootValue(t, inst, "other"))
}

// FIX-071 T-3: what belongs to the handler stays in it, and the results of an iterated and
// of a calling activity go out.
func TestWhatStaysInAHandler(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(activities.WithCardinality(cardExpr(t, 2)),
		activities.WithOutputCollection("outs", "res"))
	require.NoError(t, err)

	op, err := gooper.New("many", func(
		context.Context, service.DataReader, *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		return intItem("res", 5), nil
	})
	require.NoError(t, err)
	many, err := activities.NewServiceTask("many", op, activities.WithoutParams(),
		activities.WithLoop(mi))
	require.NoError(t, err)

	call, err := activities.NewCallActivity("call", "callee",
		activities.WithParameters(data.Output, namedParam("result")))
	require.NoError(t, err)

	saw := map[string]any{}
	es := eventSub(t, "h", onEscalation(t, false),
		put(t, "own", 3), many, call, look(t, "look", saw, []string{"own"}))
	own, err := dataobjects.New("own", intItem("own", 0), data.ReadyDataState)
	require.NoError(t, err)
	require.NoError(t, es.Add(own))

	p := processWith(t, nil, [2]flow.Element{startEvent(t, "s"), escalateEnd(t, "S")})
	require.NoError(t, p.Add(es))

	child := newFakeChild("child", 1)
	child.outputs = map[string]data.Data{"result": namedDatum("result", 99)}
	child.finish()
	inst := runCall(t, p, &fakeInvoker{child: child})
	waitState(t, inst, Completed)

	require.Equal(t, 3, saw["own"])
	require.Equal(t, 99, rootValue(t, inst, "result"))

	outs, err := inst.sc.plane.GetData(inst.sc.root, "outs")
	require.NoError(t, err)
	require.Equal(t, 2, outs.Value().(data.Collection).Count())

	for _, name := range []string{"own", "loopCounter"} {
		_, err = inst.sc.plane.GetData(inst.sc.root, name)
		require.Error(t, err, name)
	}
}

// FIX-071 T-4: a Sub-Process inside a handler keeps its data. A handler inside a handler
// writes through both.
func TestNestedInAHandler(t *testing.T) {
	inner, err := activities.NewSubProcess("inner")
	require.NoError(t, err)
	chain(t, inner, startEvent(t, "is"), put(t, "kept", 1))

	outer := eventSub(t, "outer", onEscalation(t, false), inner, failing(t, "E"))
	require.NoError(t, outer.Add(eventSub(t, "nested", onError(t, "E"), put(t, "flag", 7))))

	p := processWith(t, map[string]int{"flag": 0, "kept": 0},
		[2]flow.Element{startEvent(t, "s"), escalateEnd(t, "S")})
	require.NoError(t, p.Add(outer))

	inst := runInstance(t, p)
	require.Equal(t, Completed, inst.State())
	require.Equal(t, 7, rootValue(t, inst, "flag"))
	require.Equal(t, 0, rootValue(t, inst, "kept"))
}

// FIX-071 T-5: a handler at a boundary reads a snapshot of properties and Data Objects,
// also if one of its inputs has a name of the snapshot. The input is its own then, as in any
// other activity.
func TestABoundaryHandlerReadsPropertiesAndObjects(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	saw := map[string]any{}
	a := put(t, "done", 1)
	undo := look(t, "undo", saw, []string{"flag", "obj", "in"},
		activities.WithParameters(data.Input, namedParam("in")),
		activities.WithCompensation())
	late, throw := put(t, "flag", 5), compThrow(t, "throw", a, true)

	p := processWith(t, map[string]int{"flag": 1, "in": 8},
		[2]flow.Element{startEvent(t, "s"), a}, [2]flow.Element{a, late},
		[2]flow.Element{late, throw}, [2]flow.Element{throw, endEvent(t, "e")})
	obj, err := dataobjects.New("obj", intItem("obj", 4), data.ReadyDataState)
	require.NoError(t, err)
	require.NoError(t, p.Add(obj))

	for _, e := range guardWith(t, a, undo) {
		require.NoError(t, p.Add(e))
	}

	inst := runInstance(t, p)
	require.NoError(t, inst.LastErr())
	require.Equal(t, Completed, inst.State())
	require.Equal(t, map[string]any{"flag": 1, "obj": 4, "in": 0}, saw)
	require.Equal(t, 5, rootValue(t, inst, "flag"))
}

// FIX-071 T-6: after a restart a handler goes on writing to the scope around it.
func TestARestoredHandlerWritesToTheScopeAroundIt(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	held, tick, split := holdCalls(1), newTicker(), fork(t)
	es := eventSub(t, "h", onEscalation(t, false), held.task(t, "held"), put(t, "flag", 7))

	p := processWith(t, map[string]int{"flag": 0}, append([][2]flow.Element{
		{startEvent(t, "s"), split}, {split, escalateEnd(t, "S")},
	}, tick.flows(t, split)...)...)
	require.NoError(t, p.Add(es))

	_, s, store, stop := recorded(t, p)
	eventually(t, "the handler runs", func() bool { return held.calls.Load() == 1 })
	doc := tick.record(t, store, stop)
	require.Len(t, doc.Scopes, 2, "the scope of the handler is recorded")

	inst := afterRestart(t, doc, s)
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, 7, rootValue(t, inst, "flag"))
}
