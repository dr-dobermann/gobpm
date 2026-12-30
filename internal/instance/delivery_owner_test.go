package instance

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/dr-dobermann/gobpm/pkg/tasks"
)

// deliverable is a node that takes a delivery and then runs.
type deliverable interface {
	flow.Node
	exec.NodeExecutor
	eventproc.EventProcessor
}

// heldNode is a node of the model whose first execution stops before Exec.
type heldNode struct {
	deliverable
	entered chan struct{}
	gate    chan struct{}
	held    atomic.Bool
}

func (n *heldNode) Exec(
	ctx context.Context, re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	if n.held.CompareAndSwap(false, true) {
		close(n.entered)
		<-n.gate
	}

	return n.deliverable.Exec(ctx, re)
}

func ownedResult(v string) []data.Data {
	return []data.Data{data.MustParameter("result", data.MustItemAwareElement(
		data.MustItemDefinition(values.NewVariable(v),
			foundation.WithID("result")), data.ReadyDataState))}
}

// parkedOn is a track that waits for a delivery to n.
func parkedOn(t *testing.T, inst *Instance, n flow.Node) *track {
	t.Helper()

	tr, err := newTrack(n, inst, nil)
	require.NoError(t, err)

	tr.updateState(TrackWaitForEvent)

	return tr
}

// FIX-050 T-7: two iterations share the node. The completion of A is accepted, A stops
// before Exec, that of B is accepted and B runs, and then A goes on. Each has its own.
func TestADeliveryStaysWithTheIterationThatGotIt(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	boom := errors.New("the call of A fails")

	for name, tc := range map[string]struct {
		node func(t *testing.T) deliverable
		a, b flow.EventDefinition
		errA error
		data bool
	}{
		"human task": {
			node: func(t *testing.T) deliverable {
				n, err := activities.NewUserTask("n",
					activities.WithOutput("result", "string", true),
					activities.WithoutParams())
				require.NoError(t, err)

				return n
			},
			a:    interactor.NewTaskCompletion(ownedResult("A")),
			b:    interactor.NewTaskCompletion(ownedResult("B")),
			data: true,
		},
		"worker": {
			node: func(t *testing.T) deliverable {
				n, err := activities.NewServiceTask("n",
					service.MustOperation("op", nil, nil, nil),
					activities.WithWorker("w"), activities.WithoutParams())
				require.NoError(t, err)

				return n
			},
			a:    tasks.NewWorkerComplete("a", ownedResult("A")),
			b:    tasks.NewWorkerComplete("b", ownedResult("B")),
			data: true,
		},
		"call": {
			node: func(t *testing.T) deliverable {
				n, err := activities.NewCallActivity("n", "called")
				require.NoError(t, err)

				return n
			},
			a:    exec.NewCallOutcome(nil, boom),
			b:    exec.NewCallOutcome(nil, nil),
			errA: boom,
		},
	} {
		t.Run(name, func(t *testing.T) {
			inst, _ := lineInstance(t, enginert.Default(), flakyOp(t, 0))
			n := &heldNode{
				deliverable: tc.node(t),
				entered:     make(chan struct{}),
				gate:        make(chan struct{}),
			}

			type outcome struct {
				err  error
				seen string
			}

			run := func(tr *track, eDef flow.EventDefinition) <-chan outcome {
				tr.evtCh <- eDef

				done := make(chan outcome, 1)

				go func() {
					var out outcome

					_, out.err = tr.executeNodeAs(context.Background(),
						tr.steps[0], activityIteration{
							capture: func(f *scope.Frame) error {
								if d, err := f.GetData("result"); err == nil {
									out.seen = fmt.Sprint(
										d.Value().Get(context.Background()))
								}

								return nil
							},
						})
					done <- out
				}()

				return done
			}

			wait := func(c <-chan outcome) outcome {
				select {
				case o := <-c:
					return o
				case <-time.After(5 * time.Second):
					t.Fatal("the iteration doesn't end")

					return outcome{}
				}
			}

			a := run(parkedOn(t, inst, n), tc.a)

			select {
			case <-n.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("A doesn't reach its step")
			}

			b := wait(run(parkedOn(t, inst, n), tc.b))

			close(n.gate)

			got := wait(a)

			require.NoError(t, b.err)
			require.ErrorIs(t, got.err, tc.errA)

			if tc.data {
				require.Equal(t, "B", b.seen)
				require.Equal(t, "A", got.seen)
			}
		})
	}
}

// probeNode keeps what each of its executions was told about its delivery.
type probeNode struct {
	deliverable
	refuse error
	fails  error
	seen   []flow.EventDefinition
	items  []*data.ItemDefinition
}

func (n *probeNode) ProcessEvent(context.Context, flow.EventDefinition) error {
	return n.refuse
}

func (n *probeNode) Exec(
	_ context.Context, re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	dc, ok := re.(exec.DeliveryCarrier)
	if !ok {
		return nil, errors.New("the environment carries no delivery")
	}

	n.seen = append(n.seen, dc.Delivery())

	if rc, ok := re.(interface {
		ReceivedItem() *data.ItemDefinition
	}); ok {
		n.items = append(n.items, rc.ReceivedItem())
	}

	return nil, n.fails
}

// The arm of an Event-Based Gateway runs with what its gate has received, and leaves
// nothing on the track, also when it fails.
func TestTheArmHasTheDeliveryOfItsGate(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	item := data.MustItemDefinition(values.NewVariable("arrived"),
		foundation.WithID("item"))
	sig, err := events.NewSignal("sig", item)
	require.NoError(t, err)

	eDef, err := events.NewSignalEventDefinition(sig)
	require.NoError(t, err)

	for name, fails := range map[string]error{
		"it runs": nil, "it fails": errors.New("the arm fails"),
	} {
		t.Run(name, func(t *testing.T) {
			inst, _ := lineInstance(t, enginert.Default(), flakyOp(t, 0))
			ca, err := activities.NewCallActivity("n", "called")
			require.NoError(t, err)

			arm := &probeNode{deliverable: ca, fails: fails}
			tr, err := newTrack(arm, inst, nil)
			require.NoError(t, err)

			tr.delivery = eDef

			_, err = tr.executeNodeAs(context.Background(), tr.steps[0],
				activityIteration{})
			require.ErrorIs(t, err, fails)
			require.Equal(t, []flow.EventDefinition{eDef}, arm.seen)
			require.Equal(t, []*data.ItemDefinition{item}, arm.items)
			require.Nil(t, tr.delivery)
		})
	}
}

// FIX-050 T-4: a delivery belongs to one pass. The next pass of the same track has none
// until something is delivered to it, and a refused definition isn't kept.
func TestADeliveryBelongsToOnePass(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	inst, _ := lineInstance(t, enginert.Default(), flakyOp(t, 0))

	ca, err := activities.NewCallActivity("n", "called")
	require.NoError(t, err)

	n := &probeNode{deliverable: ca}
	tr := parkedOn(t, inst, n)
	ctx, step := context.Background(), tr.steps[0]
	first, third := exec.NewCallOutcome(nil, nil), exec.NewCallOutcome(nil, nil)

	tr.evtCh <- first
	_, err = tr.executeNodeAs(ctx, step, activityIteration{})
	require.NoError(t, err)

	_, err = tr.executeNodeAs(ctx, step, activityIteration{})
	require.NoError(t, err)

	tr.updateState(TrackWaitForEvent)
	tr.evtCh <- third
	_, err = tr.executeNodeAs(ctx, step, activityIteration{})
	require.NoError(t, err)

	require.Len(t, n.seen, 3)
	require.Same(t, first, n.seen[0])
	require.Nil(t, n.seen[1])
	require.Same(t, third, n.seen[2])

	// a refused definition replaces nothing.
	n.refuse = errors.New("not mine")
	tr.delivery = third
	require.ErrorIs(t, tr.deliver(ctx, first, nil), n.refuse)
	require.Same(t, third, tr.delivery)

	e := &nodeExec{concurrent: true, delivery: third}
	require.ErrorIs(t, tr.deliver(ctx, first, e), n.refuse)
	require.Same(t, third, e.delivery)

	tr.delivery, e.delivery = nil, nil

	// an iteration of a parallel activity takes it on itself, not on the track.
	n.refuse = nil
	require.NoError(t, tr.deliver(ctx, first, e))
	require.Same(t, first, e.delivery)
	require.Nil(t, tr.delivery)
}
