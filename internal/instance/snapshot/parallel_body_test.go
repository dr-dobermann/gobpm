package snapshot_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
)

// bodyMessage is the message of the waits in a body.
func bodyMessage() *bpmncommon.Message {
	return bpmncommon.MustMessage("m",
		data.MustItemDefinition(values.NewVariable("")))
}

func bodyTrigger() *events.MessageEventDefinition {
	return events.MustMessageEventDefinition(bodyMessage(), nil)
}

// bodyBoundary puts a boundary event on a new task and returns the task.
func bodyBoundary(
	t *testing.T, sp *activities.SubProcess, opts ...options.Option,
) flow.Node {
	t.Helper()

	host := nTask(t, "host")
	b, err := events.NewBoundaryEvent("bnd", host, bodyTrigger(), true, opts...)
	require.NoError(t, err)

	end, err := events.NewEndEvent("b-end")
	require.NoError(t, err)
	require.NoError(t, sp.Add(host))
	require.NoError(t, sp.Add(b))
	require.NoError(t, sp.Add(end))
	_, err = flow.Link(b, end)
	require.NoError(t, err)

	return nil
}

// bodyHandler adds an Event Sub-Process that a message starts.
func bodyHandler(
	t *testing.T, sp *activities.SubProcess, opts ...options.Option,
) flow.Node {
	t.Helper()

	h, err := activities.NewSubProcess("handler", activities.WithTriggeredByEvent())
	require.NoError(t, err)

	start, err := events.NewStartEvent("h-start", append(opts,
		events.WithMessageTrigger(bodyTrigger()))...)
	require.NoError(t, err)

	end, err := events.NewEndEvent("h-end")
	require.NoError(t, err)
	require.NoError(t, h.Add(start))
	require.NoError(t, h.Add(end))
	_, err = flow.Link(start, end)
	require.NoError(t, err)
	require.NoError(t, sp.Add(h))

	return nTask(t, "work")
}

func bodyReceive(
	t *testing.T, _ *activities.SubProcess, _ ...options.Option,
) flow.Node {
	t.Helper()

	r, err := activities.NewReceiveTask("recv", bodyMessage(),
		activities.WithoutParams())
	require.NoError(t, err)

	return r
}

func bodyCatch(
	t *testing.T, _ *activities.SubProcess, opts ...options.Option,
) flow.Node {
	t.Helper()

	c, err := events.NewIntermediateCatchEvent("catch", bodyTrigger(), opts...)
	require.NoError(t, err)

	return c
}

func bodyThrow(
	t *testing.T, _ *activities.SubProcess, _ ...options.Option,
) flow.Node {
	t.Helper()

	e, err := events.NewIntermediateThrowEvent("throw", bodyTrigger())
	require.NoError(t, err)

	return e
}

// bodyGateway waits for one of two messages.
func bodyGateway(
	t *testing.T, sp *activities.SubProcess, _ ...options.Option,
) flow.Node {
	t.Helper()

	g, err := gateways.NewEventBasedGateway()
	require.NoError(t, err)
	require.NoError(t, sp.Add(g))

	for _, name := range []string{"left", "right"} {
		arm, err := events.NewIntermediateCatchEvent(name,
			events.MustMessageEventDefinition(bpmncommon.MustMessage(name,
				data.MustItemDefinition(values.NewVariable(""))), nil))
		require.NoError(t, err)

		end, err := events.NewEndEvent(name + "-end")
		require.NoError(t, err)
		require.NoError(t, sp.Add(arm))
		require.NoError(t, sp.Add(end))
		_, err = flow.Link(g, arm)
		require.NoError(t, err)
		_, err = flow.Link(arm, end)
		require.NoError(t, err)
	}

	start, err := events.NewStartEvent("g-start")
	require.NoError(t, err)
	require.NoError(t, sp.Add(start))
	_, err = flow.Link(start, g)
	require.NoError(t, err)

	return nil
}

// FIX-066 T-3: each wait for a message in the body of a parallel activity, at any depth,
// needs a key. A body that isn't parallel needs none, and neither does a throw event.
func TestAParallelBodyNeedsKeys(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	key := events.WithIterationCorrelation("iterKey",
		goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
			func(context.Context, data.Source) (data.Value, error) {
				return values.NewVariable("a"), nil
			}))

	type build func(*testing.T, *activities.SubProcess, ...options.Option) flow.Node

	for name, c := range map[string]struct {
		add    build
		opts   []options.Option
		single bool
		text   string
	}{
		"catch":             {add: bodyCatch, text: `"catch"`},
		"receive":           {add: bodyReceive, text: `"recv"`},
		"boundary":          {add: bodyBoundary, text: `"bnd"`},
		"handler":           {add: bodyHandler, text: `"h-start"`},
		"keyed catch":       {add: bodyCatch, opts: []options.Option{key}},
		"keyed boundary":    {add: bodyBoundary, opts: []options.Option{key}},
		"keyed handler":     {add: bodyHandler, opts: []options.Option{key}},
		"throw":             {add: bodyThrow},
		"gateway":           {add: bodyGateway},
		"catch, sequence":   {add: bodyCatch, single: true},
		"handler, sequence": {add: bodyHandler, single: true},
	} {
		for _, deep := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				var how []activities.MultiInstanceOption
				if c.single {
					how = append(how, activities.WithSequential())
				}

				mi, err := activities.NewMultiInstance(append(how,
					activities.WithInputCollection("items", "item"))...)
				require.NoError(t, err)

				outer, err := activities.NewSubProcess("outer", activities.WithLoop(mi))
				require.NoError(t, err)

				holder := outer
				if deep {
					holder, err = activities.NewSubProcess("inner")
					require.NoError(t, err)
				}

				if n := c.add(t, holder, c.opts...); n != nil {
					spBody(t, holder, n)
				}

				if deep {
					spBody(t, outer, holder)
				}

				p, err := process.New("parallel-body")
				require.NoError(t, err)

				start, err := events.NewStartEvent("start")
				require.NoError(t, err)
				require.NoError(t, p.Add(start))
				require.NoError(t, p.Add(outer))
				_, err = flow.Link(start, outer)
				require.NoError(t, err)

				_, err = snapshot.New(p)
				if c.text == "" {
					require.NoError(t, err)

					return
				}

				require.ErrorContains(t, err, c.text)
				require.ErrorContains(t, err, "declares no iteration correlation")
			})
		}
	}
}
