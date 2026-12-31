package thresher_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// enters waits until the test gets a word from in.
func enters[T any](t *testing.T, in <-chan T) {
	t.Helper()

	select {
	case <-in:
	case <-time.After(5 * time.Second):
		require.Fail(t, "nothing has come")
	}
}

// plain runs the steps one after another. The process has no correlation keys: with them, a
// message narrows the subscription of the instance that has got it.
func plain(t *testing.T, id string, steps ...flow.Element) *process.Process {
	t.Helper()

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	return branching(t, id, append(append([]flow.Element{}, steps...), end)...)
}

// branching is plain without an end: the last step gets its flows from the test.
func branching(t *testing.T, id string, steps ...flow.Element) *process.Process {
	t.Helper()

	p, err := process.New(id, foundation.WithID(id), data.WithProperties(
		data.MustProperty("items", data.MustItemDefinition(
			values.NewArray(id), foundation.WithID("items")), data.ReadyDataState)))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	addChain(t, p, append([]flow.Element{start}, steps...)...)

	return p
}

// catching waits for the message "confirm" and tells what has come. In a Sub-Process, the
// wait ends by the signal "stop".
func catching(
	t *testing.T, key string, nested bool, got chan<- string,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	catch, err := events.NewIntermediateCatchEvent("catch",
		messageOf("confirm", "confirm_in"))
	require.NoError(t, err)

	told := tell(t, key+"-tell", "items", "confirm_in", got)
	if !nested {
		return plain(t, key, catch, told)
	}

	body, err := activities.NewSubProcess("body")
	require.NoError(t, err)

	start, err := events.NewStartEvent("b-start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("b-end")
	require.NoError(t, err)
	addChain(t, body, start, catch, told, end)

	sig, err := events.NewSignal("stop", data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)

	stop, err := events.NewBoundaryEvent("stop", body,
		events.MustSignalEventDefinition(sig), true)
	require.NoError(t, err)

	away, err := events.NewEndEvent("away")
	require.NoError(t, err)

	p := plain(t, key, body)
	addChain(t, p, stop, away)

	return p
}

// FIX-069 T-1: an instance has ended its wait, one way or another. The next message is for
// the instance that waits then.
func TestAnEndedWaitTakesNoMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		end    func(t *testing.T, th *thresher.Thresher, h *thresher.InstanceHandle)
		nested bool
		served bool
		task   bool
	}{
		"canceled": {end: func(t *testing.T, _ *thresher.Thresher, h *thresher.InstanceHandle) {
			_, err := h.Cancel(shortCtx(t))
			require.NoError(t, err)
		}},
		"served": {served: true, end: func(t *testing.T, _ *thresher.Thresher, h *thresher.InstanceHandle) {
			completes(t, h)
		}},
		"interrupted": {nested: true,
			end: func(t *testing.T, th *thresher.Thresher, h *thresher.InstanceHandle) {
				require.NoError(t, th.PropagateEvent(shortCtx(t), sigDef(t, "stop")))
				completes(t, h)
			}},
		"a Receive Task": {task: true,
			end: func(t *testing.T, _ *thresher.Thresher, h *thresher.InstanceHandle) {
				_, err := h.Cancel(shortCtx(t))
				require.NoError(t, err)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			got, broker := make(chan string, 2), membroker.New()
			p, next := catching(t, "ew", tc.nested, got), catching(t, "ew-next", false, got)

			if tc.task {
				rt, err := activities.NewReceiveTask("receive",
					messageOf("confirm", "confirm_in").Message(), activities.WithoutParams())
				require.NoError(t, err)

				p = plain(t, "ew", rt)
			}

			th := receiveEngine(t, broker, nil, p, next)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			waitsAt(t, h)

			if tc.served {
				confirm(t, broker, "own", "")
				served(t, got, "[ew]=own")
			}

			tc.end(t, th, h)

			h, err = th.StartLatest(next.ID())
			require.NoError(t, err)
			waitsAt(t, h)
			confirm(t, broker, "m", "")
			served(t, got, "[ew-next]=m")
			completes(t, h)
		})
	}
}

// FIX-069 T-2: an instance has got its message. The next one comes before anybody waits
// for it, and the broker keeps it.
func TestAMessageAfterTheWaitIsKept(t *testing.T) {
	got, broker := make(chan string, 2), membroker.New()
	p := catching(t, "ek", false, got)
	th := receiveEngine(t, broker, nil, p)

	for _, early := range []bool{false, true} {
		if early {
			confirm(t, broker, "second", "")
		}

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		if early {
			served(t, got, "[ek]=second")
		} else {
			waitsAt(t, h)
			confirm(t, broker, "first", "")
			served(t, got, "[ek]=first")
		}

		completes(t, h)
	}
}

// FIX-069 T-3: two tokens of one instance wait for messages at two events. The end of one
// wait leaves the other.
func TestTheEndOfOneWaitLeavesTheOther(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	got, broker := make(chan string, 2), membroker.New()
	chain := func(name string) []flow.Element {
		c, err := events.NewIntermediateCatchEvent(name, messageOf(name, name+"_in"))
		require.NoError(t, err)

		return []flow.Element{c, tell(t, "tell-"+name, "items", name+"_in", got)}
	}

	split, err := gateways.NewParallelGateway()
	require.NoError(t, err)

	p := branching(t, "x", split)

	for _, name := range []string{"one", "two"} {
		els := chain(name)
		end, err := events.NewEndEvent("end-" + name)
		require.NoError(t, err)
		addChain(t, p, append(els, end)...)
		link(t, split, els[0].(flow.SequenceTarget))
	}

	h, err := receiveEngine(t, broker, nil, p).StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)

	for _, name := range []string{"one", "two"} {
		require.NoError(t, broker.Publish(shortCtx(t), messaging.Envelope{
			Name: name, Payload: "m-" + name,
		}))
		served(t, got, "[x]=m-"+name)
	}

	completes(t, h)
}

// watching is a User Task with an event of the kind over it, which waits for "confirm".
func watching(t *testing.T, k watchKind, got chan<- string) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	ut, add := watched(t, "ww", k, messageOf("confirm", "confirm_in"),
		tell(t, "ww-tell", "items", "confirm_in", got))
	p := plain(t, "ww", ut)
	add(p)

	return p
}

// FIX-069 T-4: a canceled instance had a boundary event or an Event Sub-Process that waited.
func TestACanceledWatchTakesNoMessage(t *testing.T) {
	for _, k := range watchKinds() {
		t.Run(k.String(), func(t *testing.T) {
			got, broker := make(chan string, 2), membroker.New()
			p, next := watching(t, k, got), catching(t, "ww-next", false, got)
			th := receiveEngine(t, broker, nil, p, next)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool { return len(h.Tokens()) > 0 },
				5*time.Second, 5*time.Millisecond)
			time.Sleep(50 * time.Millisecond)

			_, err = h.Cancel(shortCtx(t))
			require.NoError(t, err)

			h, err = th.StartLatest(next.ID())
			require.NoError(t, err)
			waitsAt(t, h)
			confirm(t, broker, "m", "")
			served(t, got, "[ww-next]=m")
			completes(t, h)
		})
	}
}

// FIX-069 T-5: the same for an instance that has left memory.
func TestACanceledStoredWaitTakesNoMessage(t *testing.T) {
	got, broker := make(chan string, 2), membroker.New()
	p, next := catching(t, "es", false, got), catching(t, "es-next", false, got)
	th := receiveEngine(t, broker, memrepo.New(), p, next)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)

	_, err = h.Cancel(shortCtx(t))
	require.NoError(t, err)

	h, err = th.StartLatest(next.ID())
	require.NoError(t, err)
	waitsAt(t, h)
	confirm(t, broker, "m", "")
	served(t, got, "[es-next]=m")
}

// hookBroker calls onSubscribe before each subscription, and an error of it refuses the
// subscription.
type hookBroker struct {
	messaging.MessageBroker
	onSubscribe func(name string) error
}

func (b *hookBroker) Subscribe(
	ctx context.Context, name string, keys ...string,
) (messaging.Subscription, error) {
	if err := b.onSubscribe(name); err != nil {
		return nil, err
	}

	return b.MessageBroker.Subscribe(ctx, name, keys...)
}

// FIX-069 T-7: the instance is canceled while its wait is being subscribed.
func TestAWaitCanceledWhileItIsArmed(t *testing.T) {
	got := make(chan string, 2)
	entered, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)

	var once sync.Once

	b := &hookBroker{MessageBroker: membroker.New(), onSubscribe: func(string) error {
		once.Do(func() {
			close(entered)
			<-release
		})

		return nil
	}}
	p, next := catching(t, "ca", false, got), catching(t, "ca-next", false, got)
	th := receiveEngine(t, b, nil, p, next)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	enters(t, entered)

	done := make(chan error, 1)
	go func() {
		_, err := h.Cancel(shortCtx(t))
		done <- err
	}()
	require.Eventually(t, func() bool {
		return h.State() != thresher.StateActive
	}, 3*time.Second, time.Millisecond)
	free()
	enters(t, done)
	require.Equal(t, thresher.StateTerminated, h.State())

	h, err = th.StartLatest(next.ID())
	require.NoError(t, err)
	waitsAt(t, h)
	confirm(t, b, "m", "")
	served(t, got, "[ca-next]=m")
}

// FIX-069 T-8: an Event-Based Gateway can't subscribe one of its arms and fails. The other
// arms don't stay.
func TestAGateArmedInPartKeepsNoArm(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	got := make(chan string, 2)
	b := &hookBroker{MessageBroker: membroker.New(), onSubscribe: func(name string) error {
		if name == "bad" {
			return errors.New("the broker is down")
		}

		return nil
	}}

	p := racing(t, "hg", "confirm", "bad")

	next := catching(t, "hg-next", false, got)
	th := receiveEngine(t, b, nil, p, next)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return len(h.Incidents()) == 1
	}, 3*time.Second, time.Millisecond)

	// the broker picks one of its subscribers, so one message proves little
	for range 5 {
		h, err = th.StartLatest(next.ID())
		require.NoError(t, err)
		waitsAt(t, h)
		confirm(t, b, "m", "")
		served(t, got, "[hg-next]=m")
		completes(t, h)
	}
}

// FIX-099 T-1: a wait is subscribed with the keys of the conversation and of its own
// iteration. The key of another wait would keep its message away.
func TestAWaitDoesNotTakeTheKeyOfAnother(t *testing.T) {
	got, broker := make(chan string, 4), membroker.New()

	split, err := gateways.NewParallelGateway()
	require.NoError(t, err)

	later, err := events.NewIntermediateCatchEvent("later", messageOf("later", "later_in"))
	require.NoError(t, err)

	lateEnd, err := events.NewEndEvent("later-end")
	require.NoError(t, err)

	// the token of the other branch goes on when the iteration waits
	ready := make(chan string)
	step := recordTask(t, "ok-step", ready)
	p := iterCorrAround(t, "ok", []string{"a"}, split, byItem(t, "ok", got))
	addChain(t, p, step, later, tell(t, "ok-tell", "items", "later_in", got), lateEnd)
	link(t, split, step)

	h, err := receiveEngine(t, broker, nil, p).StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)
	enters(t, ready)
	awaitParked(t, h, 2)
	time.Sleep(50 * time.Millisecond) // as in waitsAt

	require.NoError(t, broker.Publish(shortCtx(t), messaging.Envelope{
		Name: "later", Payload: "m", CorrelationKey: "other"}))
	served(t, got, "[a]=m")
	confirm(t, broker, "a", "a")
	served(t, got, "a=a")
	completes(t, h)
}

// byItem is a parallel activity whose iterations wait for the message with their item.
func byItem(t *testing.T, id string, got chan<- string) *activities.SubProcess {
	t.Helper()

	return iterCorrBody(t, id, got, true,
		func(r dataByName) (string, error) { return r("item") },
		func(s string) string { return s })
}

// FIX-099 T-2: an instance whose iterations have got their messages lives on, and takes
// no message with the same key from the next instances, of its process or of another one.
func TestAServedIterationTakesNoMessage(t *testing.T) {
	for name, repo := range map[string]repository.Repository{
		"in memory": nil, "stored": memrepo.New(),
	} {
		t.Run(name, func(t *testing.T) {
			got, broker := make(chan string, 4), membroker.New()
			later, err := events.NewIntermediateCatchEvent("later",
				messageOf("later", "later_in"))
			require.NoError(t, err)

			p := iterCorrAround(t, "si", []string{"a", "b"}, byItem(t, "si", got), later)
			next := iterCorrAround(t, "si-next", []string{"a"}, byItem(t, "si-next", got))
			th := receiveEngine(t, broker, repo, p, next)

			start := func(id string) *thresher.InstanceHandle {
				h, err := th.StartLatest(id)
				require.NoError(t, err)
				waitsAt(t, h)

				return h
			}

			first := start(p.ID())
			confirm(t, broker, "a", "a")
			served(t, got, "a=a")
			confirm(t, broker, "b", "b")
			served(t, got, "b=b")
			waitsAt(t, first)

			start(p.ID())
			confirm(t, broker, "a", "a")
			served(t, got, "a=a")

			h := start(next.ID())
			confirm(t, broker, "a", "a")
			served(t, got, "a=a")
			completes(t, h)
		})
	}
}

// racing has a gateway that waits for the first of the messages.
func racing(t *testing.T, id string, messages ...string) *process.Process {
	t.Helper()

	gate, err := gateways.NewEventBasedGateway()
	require.NoError(t, err)

	p := branching(t, id, gate)

	for _, name := range messages {
		c, err := events.NewIntermediateCatchEvent(name, messageOf(name, name+"_in"))
		require.NoError(t, err)
		end, err := events.NewEndEvent("end-" + name)
		require.NoError(t, err)
		addChain(t, p, c, end)
		link(t, gate, c)
	}

	return p
}

// FIX-099 T-11: the key expression of a wait lasts until its context ends. A cancellation
// ends it, and the wait isn't a failure.
func TestACancellationEndsTheKeyExpression(t *testing.T) {
	for name, build := range map[string]func(*testing.T, events.CatchOption) *process.Process{
		"a catch event": func(t *testing.T, key events.CatchOption) *process.Process {
			catch, err := events.NewIntermediateCatchEvent("wait",
				messageOf("confirm", "confirm_in"), key)
			require.NoError(t, err)

			return iterCorrAround(t, "kx", []string{"a"}, catch)
		},
		"a boundary event": func(t *testing.T, key events.CatchOption) *process.Process {
			host := receiveOf(t, "host")
			p := iterCorrAround(t, "kx", []string{"a"}, host)

			wait, err := events.NewBoundaryEvent("wait", host.(*activities.ReceiveTask),
				messageOf("confirm", "confirm_in"), true, key)
			require.NoError(t, err)
			away, err := events.NewEndEvent("away")
			require.NoError(t, err)
			addChain(t, p, wait, away)

			return p
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			entered := make(chan struct{})
			key := events.WithIterationCorrelation("iterKey",
				goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
					func(ctx context.Context, _ data.Source) (data.Value, error) {
						close(entered)
						<-ctx.Done()

						return nil, ctx.Err()
					}))

			p := build(t, key)
			th := receiveEngine(t, membroker.New(), nil, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			enters(t, entered)

			_, err = h.Cancel(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateTerminated, h.State())
			require.Empty(t, h.Incidents())

			_, err = h.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
		})
	}
}
