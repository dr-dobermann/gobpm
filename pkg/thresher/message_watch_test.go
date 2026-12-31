package thresher_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// watchKind is an event that watches over a waiting task for a message.
type watchKind struct {
	handler, once bool
}

func (k watchKind) String() string {
	return fmt.Sprintf("handler=%t interrupting=%t", k.handler, k.once)
}

func watchKinds() []watchKind {
	return []watchKind{{false, true}, {false, false}, {true, true}, {true, false}}
}

func messageOf(name, item string) *events.MessageEventDefinition {
	return events.MustMessageEventDefinition(
		bpmncommon.MustMessage(name, data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID(item))), nil)
}

// tell sends the two items as "owner=got".
func tell(t *testing.T, id string, owner, item string, got chan<- string) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(id, func(ctx context.Context, r service.DataReader,
		_ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		o, err := r.GetData(owner)
		if err != nil {
			return nil, err
		}

		m, err := r.GetDataByID(item)
		if err != nil {
			return nil, err
		}

		got <- fmt.Sprint(o.Value().Get(ctx), "=", m.Value().Get(ctx))

		return nil, nil
	})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(id, op, activities.WithoutParams(),
		foundation.WithID(id))
	require.NoError(t, err)

	return st
}

// stepHolder is a process or a Sub-Process.
type stepHolder interface{ Add(flow.Element) error }

func addChain(t *testing.T, to stepHolder, chain ...flow.Element) {
	t.Helper()

	for i, e := range chain {
		require.NoError(t, to.Add(e))

		if i > 0 {
			link(t, chain[i-1].(flow.SequenceSource), e.(flow.SequenceTarget))
		}
	}
}

// watched is a User Task with an event of the kind over it, whose flow goes to then.
func watched(
	t *testing.T, id string, k watchKind, def *events.MessageEventDefinition,
	then flow.Element, opts ...options.Option,
) (task flow.Element, add func(to stepHolder)) {
	t.Helper()

	ut, err := activities.NewUserTask("wait", activities.WithCandidateUsers("operator"),
		activities.WithOutput("result", "string", true), activities.WithoutParams(),
		foundation.WithID(id+"-wait"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("w-end", foundation.WithID(id+"-w-end"))
	require.NoError(t, err)

	if !k.handler {
		b, err := events.NewBoundaryEvent("watch", ut, def, k.once,
			append(opts, foundation.WithID(id+"-watch"))...)
		require.NoError(t, err)

		return ut, func(to stepHolder) { addChain(t, to, b, then, end) }
	}

	h, err := activities.NewSubProcess("handler", activities.WithTriggeredByEvent(),
		foundation.WithID(id+"-handler"))
	require.NoError(t, err)

	mode := events.WithInterrupting()
	if !k.once {
		mode = events.WithNonInterrupting()
	}

	start, err := events.NewStartEvent("watch", append(opts, mode,
		events.WithMessageTrigger(def), foundation.WithID(id+"-watch"))...)
	require.NoError(t, err)
	addChain(t, h, start, then, end)

	return ut, func(to stepHolder) { require.NoError(t, to.Add(h)) }
}

// watchedEach runs a watched task for each item at once.
func watchedEach(
	t *testing.T, key string, k watchKind, got chan<- string, items []string,
	opts ...options.Option,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(activities.WithInputCollection("items", "item"))
	require.NoError(t, err)

	body, err := activities.NewSubProcess("body", activities.WithLoop(mi),
		foundation.WithID(key+"-body"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("b-start", foundation.WithID(key+"-b-start"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("b-end", foundation.WithID(key+"-b-end"))
	require.NoError(t, err)

	ut, add := watched(t, key, k, messageOf("confirm", "confirm_in"),
		tell(t, key+"-tell", "item", "confirm_in", got), opts...)
	addChain(t, body, start, ut, end)
	add(body)

	return iterCorrAround(t, key, items, body)
}

// watchEngine runs an engine with tasks, with a repository if it is asked for one.
func watchEngine(
	t *testing.T, broker messaging.MessageBroker, stored bool, p *process.Process,
) (*thresher.Thresher, *annCollector) {
	t.Helper()

	dist := &annCollector{}
	opts := []thresher.Option{
		thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
		thresher.WithMessageBroker(broker), thresher.WithTaskDistributor(dist),
	}

	if stored {
		opts = append(opts, thresher.WithRepository(memrepo.New()))
	}

	th, err := thresher.New("engine", opts...)
	require.NoError(t, err)

	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)

	_, err = th.RegisterProcess(p)
	require.NoError(t, err)
	require.NoError(t, th.Run(ctx))

	return th, dist
}

// rests waits until n tasks are offered and, with a repository, the instance has left
// memory, if the kind of the watch lets it.
func rests(
	t *testing.T, h *thresher.InstanceHandle, dist *annCollector, n int, leaves bool,
) {
	t.Helper()

	require.Eventually(t, func() bool {
		return dist.count() >= n && (!leaves || h.State() == thresher.StateDehydrated)
	}, 5*time.Second, 5*time.Millisecond)

	// a task is offered before the subscriptions of its neighbours are made
	time.Sleep(50 * time.Millisecond)
}

func quiet(t *testing.T, got <-chan string) {
	t.Helper()
	require.Never(t, func() bool { return len(got) > 0 },
		80*time.Millisecond, 10*time.Millisecond)
}

// FIX-066 T-1: one message fires the event of one iteration, that of its key, and the
// steps behind the event read what the message has brought.
func TestAMessageFiresTheEventOfOneIteration(t *testing.T) {
	for _, k := range watchKinds() {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprint(k, " stored=", stored), func(t *testing.T) {
				got, broker := make(chan string, 9), membroker.New()
				p := watchedEach(t, "mw", k, got, []string{"a", "b#0", "b#1"},
					events.WithIterationCorrelation("iterKey", itemKey()))
				th, dist := watchEngine(t, broker, stored, p)

				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)
				rests(t, h, dist, 3, stored && !k.handler)

				confirm(t, broker, "other", "other")
				quiet(t, got)

				for _, c := range [][2]string{
					{"b/o/1", "b#0=b/o/1"}, {"a/o/2", "a=a/o/2"},
				} {
					confirm(t, broker, c[0], c[0][:1])
					served(t, got, c[1])
					quiet(t, got)
				}

				// an event that interrupts has left its iteration, so the next one is served;
				// one that doesn't goes on waiting
				confirm(t, broker, "b/o/3", "b")

				if k.once {
					served(t, got, "b#1=b/o/3")
					completes(t, h)
				} else {
					served(t, got, "b#0=b/o/3")
				}
			})
		}
	}
}

// watchedOrder waits in the conversation of its order.
func watchedOrder(t *testing.T, k watchKind, got chan<- string) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("wo", foundation.WithID("wo"))
	require.NoError(t, err)

	key := orderAndPaymentKey(t)
	p.CorrelationSubscriptions = []*bpmncommon.CorrelationSubscription{{Key: key}}

	start, err := events.NewStartEvent("start",
		events.WithMessageTrigger(messageOf("order placed", "order_in")),
		events.WithCorrelationKey(key), foundation.WithID("wo-start"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID("wo-end"))
	require.NoError(t, err)

	ut, add := watched(t, "wo", k, messageOf("payment received", "pay_in"),
		tell(t, "wo-tell", "order_in", "pay_in", got))
	addChain(t, p, start, ut, end)
	add(p)

	return p
}

// FIX-066 T-2: the message of another conversation fires no event, and each conversation
// gets its own.
func TestAWatchBelongsToItsConversation(t *testing.T) {
	for _, k := range watchKinds() {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprint(k, " stored=", stored), func(t *testing.T) {
				got, broker := make(chan string, 9), membroker.New()
				th, dist := watchEngine(t, broker, stored, watchedOrder(t, k, got))

				send := func(name, order, key string) {
					require.NoError(t, broker.Publish(context.Background(), messaging.Envelope{
						Name: name, Payload: order, CorrelationKey: key,
					}))
				}

				send("order placed", "A", "A")
				send("order placed", "B", "B")
				require.Eventually(t, func() bool { return dist.count() == 2 },
					5*time.Second, 5*time.Millisecond)

				if stored && !k.handler {
					require.Eventually(t, func() bool {
						ids, err := th.Instances(thresher.InstanceQuery{})
						if err != nil || len(ids) != 2 {
							return false
						}

						for _, id := range ids {
							h, ok := th.Instance(id)
							if !ok || h.State() != thresher.StateDehydrated {
								return false
							}
						}

						return true
					}, 5*time.Second, 5*time.Millisecond)
				}

				time.Sleep(50 * time.Millisecond)

				send("payment received", "C", "C")
				quiet(t, got)

				// the broker knows the key, and the payload belongs to somebody else
				send("payment received", "C", "A")
				quiet(t, got)

				for _, order := range []string{"B", "A"} {
					send("payment received", order, order)
					served(t, got, order+"="+order)
					quiet(t, got)
				}
			})
		}
	}
}
