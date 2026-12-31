package thresher_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// orderItem is the definition that the message of an operation and the item share.
func orderItem() *data.ItemDefinition {
	return data.MustItemDefinition(values.NewVariable(""), foundation.WithID("order_in"))
}

// inBody is the step itself, or a Sub-Process with it, that runs for each item.
func inBody(
	t *testing.T, nested bool, mi *activities.MultiInstanceLoopCharacteristics,
	step func(opts ...options.Option) flow.Element,
) flow.Element {
	t.Helper()

	if !nested {
		return step(activities.WithLoop(mi))
	}

	body, err := activities.NewSubProcess("body", activities.WithLoop(mi))
	require.NoError(t, err)

	start, err := events.NewStartEvent("b-start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("b-end")
	require.NoError(t, err)
	addChain(t, body, start, step(), end)

	return body
}

// itemNamed is a definition that has the name of the item as its id.
func itemNamed() *data.ItemDefinition {
	return data.MustItemDefinition(values.NewVariable(""), foundation.WithID("item"))
}

// FIX-067 T-1, FIX-097 T-2: the input message of an operation takes the item of its
// iteration by the id of the definition that the model gives, and otherwise by the name.
func TestAnOperationTakesTheItemOfItsIteration(t *testing.T) {
	for _, nested := range []bool{false, true} {
		for shape := range 4 {
			sequential, named := shape&1 != 0, shape&2 != 0

			t.Run(fmt.Sprint("nested=", nested, " sequential=", sequential,
				" by name=", named), func(t *testing.T) {
				require.NoError(t, data.CreateDefaultStates())

				wanted := itemNamed()
				opts := []activities.MultiInstanceOption{
					activities.WithInputCollection("items", "item"),
				}

				if !named {
					wanted = orderItem()
					opts = append(opts, activities.WithInputItemDefinition(orderItem()))
				}

				if sequential {
					opts = append(opts, activities.WithSequential())
				}

				mi, err := activities.NewMultiInstance(opts...)
				require.NoError(t, err)

				got := make(chan string, 9)
				op, err := gooper.New("take", func(ctx context.Context,
					r service.DataReader, in *data.ItemDefinition,
				) (*data.ItemDefinition, error) {
					n, err := r.GetData("loopCounter")
					if err != nil {
						return nil, err
					}

					got <- fmt.Sprint(n.Value().Get(ctx), "=", in.Structure().Get(ctx))

					return nil, nil
				}, gooper.WithInMessage(bpmncommon.MustMessage("in", wanted)))
				require.NoError(t, err)

				p := iterCorrAround(t, "oi", []string{"a", "b", "c"}, inBody(t, nested, mi,
					func(more ...options.Option) flow.Element {
						st, err := activities.NewServiceTask("take", op,
							append(more, activities.WithoutParams())...)
						require.NoError(t, err)

						return st
					}))

				h, err := receiveEngine(t, membroker.New(), nil, p).StartLatest(p.ID())
				require.NoError(t, err)
				completes(t, h)
				close(got)

				taken := slices.Collect(func(yield func(string) bool) {
					for g := range got {
						if !yield(g) {
							return
						}
					}
				})
				if !sequential {
					slices.Sort(taken)
				}

				require.Equal(t, []string{"0=a", "1=b", "2=c"}, taken)
			})
		}
	}
}

// FIX-067 T-2: a worker gets the item of the iteration as the payload of its job.
func TestAWorkerGetsTheItemOfItsIteration(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(
		activities.WithInputCollection("items", "item"),
		activities.WithInputItemDefinition(orderItem()))
	require.NoError(t, err)

	p := iterCorrAround(t, "ow", []string{"a", "b"}, inBody(t, true, mi,
		func(more ...options.Option) flow.Element {
			st, err := activities.NewServiceTask("ask",
				service.MustOperation("op",
					bpmncommon.MustMessage("in", orderItem()), nil, nil),
				append(more, activities.WithWorker("orders"),
					activities.WithoutParams())...)
			require.NoError(t, err)

			return st
		}))

	disp := &capDispatcher{}
	th, err := thresher.New("engine", thresher.WithoutBanner(),
		thresher.WithoutStartupConfig(), thresher.WithWorkerDispatcher(disp))
	require.NoError(t, err)

	_, err = th.RegisterProcess(p)
	require.NoError(t, err)
	require.NoError(t, th.Run(t.Context()))

	_, err = th.StartLatest(p.ID())
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		disp.mu.Lock()
		defer disp.mu.Unlock()

		var got []string
		for _, j := range disp.jobs {
			got = append(got, fmt.Sprint(j.Input.Structure().Get(t.Context())))
		}

		slices.Sort(got)

		return slices.Equal(got, []string{"a", "b"})
	}, 5*time.Second, 5*time.Millisecond)
}

// FIX-068 T-1: an instance has left memory before an operation takes a datum by the id of
// its definition: the property of the process, or the item of an iteration.
func TestAnOperationTakesADatumAfterARestore(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprint("nested=", nested), func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			id := "items" // the definition of the property
			if nested {
				id = "order_in"
			}

			got, dist := make(chan string, 9), &annCollector{}
			op, err := gooper.New("take", func(ctx context.Context,
				r service.DataReader, _ *data.ItemDefinition,
			) (*data.ItemDefinition, error) {
				d, err := r.GetDataByID(id)
				if err != nil {
					return nil, err
				}

				got <- fmt.Sprint(d.Name(), "=", d.Value().Get(ctx))

				return nil, nil
			})
			require.NoError(t, err)

			ut, err := activities.NewUserTask("wait", activities.WithCandidateUsers("operator"),
				activities.WithOutput("result", "string", true), activities.WithoutParams())
			require.NoError(t, err)

			take, err := activities.NewServiceTask("take", op, activities.WithoutParams())
			require.NoError(t, err)

			steps, want := []flow.Element{ut, take}, "items=[a]"

			if nested {
				mi, err := activities.NewMultiInstance(
					activities.WithInputCollection("items", "item"),
					activities.WithInputItemDefinition(orderItem()))
				require.NoError(t, err)

				body, err := activities.NewSubProcess("body", activities.WithLoop(mi))
				require.NoError(t, err)

				start, err := events.NewStartEvent("b-start")
				require.NoError(t, err)

				end, err := events.NewEndEvent("b-end")
				require.NoError(t, err)
				addChain(t, body, start, ut, take, end)

				steps, want = []flow.Element{body}, "item=a"
			}

			p := iterCorrAround(t, "od", []string{"a"}, steps...)
			th, _, stop := bootTaskEngine(t, "engine", memrepo.New(), dist, p)
			defer stop()

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return dist.count() > 0 && h.State() == thresher.StateDehydrated
			}, 5*time.Second, 5*time.Millisecond)

			completeTask(t, th, dist.taskIDs()[0])
			served(t, got, want)
			completes(t, h)
		})
	}
}
