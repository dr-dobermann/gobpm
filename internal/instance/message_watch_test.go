package instance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/exec"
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
)

// watchHub keeps who has subscribed for a message, as the hub of the engine does.
type watchHub struct {
	recordingProducer
	mu   sync.Mutex
	subs map[string][]eventproc.EventProcessor
}

func (h *watchHub) RegisterEvent(
	p eventproc.EventProcessor, d flow.EventDefinition,
) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if d.Type() == flow.TriggerMessage {
		if h.subs == nil {
			h.subs = map[string][]eventproc.EventProcessor{}
		}

		h.subs[d.ID()] = append(h.subs[d.ID()], p)
	}

	return nil
}

// waiting returns the subscribers of the only message.
func (h *watchHub) waiting() (id string, ps []eventproc.EventProcessor) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for id, ps := range h.subs {
		return id, append([]eventproc.EventProcessor{}, ps...)
	}

	return "", nil
}

// deliver gives one message to all subscribers.
func (h *watchHub) deliver(t *testing.T, payload string) {
	t.Helper()

	id, ps := h.waiting()
	def := firedConfirm(t, id, payload)

	for _, p := range ps {
		require.NoError(t, p.ProcessEvent(t.Context(), def))
	}
}

// partKey declares a key: one part of the payload "item/order".
func partKey(t *testing.T, name string, at int) *bpmncommon.CorrelationSubscription {
	t.Helper()

	read := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			d, err := ds.Find(ctx, "confirm_in")
			if err != nil {
				return nil, err
			}

			parts := strings.Split(fmt.Sprint(d.Value().Get(ctx)), "/")
			if at >= len(parts) {
				return nil, errors.New("no " + name)
			}

			return values.NewVariable(parts[at]), nil
		})

	re, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(read,
		bpmncommon.MustMessage("confirm", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("confirm_in"))))
	require.NoError(t, err)

	prop, err := bpmncommon.NewCorrelationProperty(name+"Prop", "string",
		[]bpmncommon.CorrelationPropertyRetrievalExpression{*re})
	require.NoError(t, err)

	k, err := bpmncommon.NewCorrelationKey(name,
		[]bpmncommon.CorrelationProperty{*prop})
	require.NoError(t, err)

	return &bpmncommon.CorrelationSubscription{Key: k}
}

// watchedItems runs a body for a and b at once. A boundary event of its waiting step, or
// an Event Sub-Process, waits for the message with the key of the item.
func watchedItems(
	t *testing.T, handler bool, got chan<- string, key data.FormalExpression,
) *snapshot.Snapshot {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("watched", data.WithProperties(data.MustProperty("items",
		data.MustItemDefinition(values.NewArray("a", "b"), foundation.WithID("items")),
		data.ReadyDataState)))
	require.NoError(t, err)

	p.CorrelationSubscriptions = []*bpmncommon.CorrelationSubscription{
		partKey(t, "iterKey", 0), partKey(t, "orderKey", 1),
	}

	add := func(to interface{ Add(flow.Element) error }, chain ...flow.Element) {
		for i, e := range chain {
			require.NoError(t, to.Add(e))

			if i > 0 {
				link(t, chain[i-1].(flow.SequenceSource), e.(flow.SequenceTarget))
			}
		}
	}
	start := func(name string) flow.Element {
		s, err := events.NewStartEvent(name)
		require.NoError(t, err)

		return s
	}
	end := func(name string) flow.Element {
		e, err := events.NewEndEvent(name)
		require.NoError(t, err)

		return e
	}
	sub := func(name string, opts ...options.Option) *activities.SubProcess {
		sp, err := activities.NewSubProcess(name, opts...)
		require.NoError(t, err)

		return sp
	}

	op, err := gooper.New("tell", func(ctx context.Context, r service.DataReader,
		_ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		// FIX-067: the item has the definition that the model gives
		item, err := r.GetDataByID("the_item")
		if err != nil {
			return nil, err
		}

		pay, err := r.GetDataByID("confirm_in")
		if err != nil {
			return nil, err
		}

		got <- fmt.Sprint(item.Value().Get(ctx), "=", pay.Value().Get(ctx))

		return nil, nil
	})
	require.NoError(t, err)

	tell, err := activities.NewServiceTask("tell", op, activities.WithoutParams())
	require.NoError(t, err)

	mi, err := activities.NewMultiInstance(activities.WithInputCollection("items", "item"),
		activities.WithInputItemDefinition(data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("the_item"))))
	require.NoError(t, err)

	hold, err := events.NewIntermediateCatchEvent("hold", sigDefN(t, "go"))
	require.NoError(t, err)

	step := sub("step")
	add(step, start("s-start"), hold, end("s-end"))

	body := sub("body", activities.WithLoop(mi))
	add(body, start("b-start"), step, end("b-end"))

	def := events.MustMessageEventDefinition(bpmncommon.MustMessage("confirm",
		data.MustItemDefinition(values.NewVariable(""),
			foundation.WithID("confirm_in"))), nil)
	corr := events.WithIterationCorrelation("iterKey", key)

	if handler {
		h := sub("handler", activities.WithTriggeredByEvent())
		on, err := events.NewStartEvent("watch", events.WithMessageTrigger(def), corr)
		require.NoError(t, err)
		add(h, on, tell, end("h-end"))
		add(body, h)
	} else {
		b, err := events.NewBoundaryEvent("watch", step, def, true, corr)
		require.NoError(t, err)
		add(body, b, tell, end("w-end"))
	}

	add(p, start("start"), body, end("end"))

	s, err := snapshot.New(p)
	require.NoError(t, err)

	return s
}

// runWatched starts an instance over the hub.
func runWatched(t *testing.T, s *snapshot.Snapshot, hub *watchHub) *Instance {
	t.Helper()

	inst, err := New(s, scope.EmptyDataPath, enginert.Default(), hub, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst
}

func ends(t *testing.T, inst *Instance, want State) {
	t.Helper()

	select {
	case <-inst.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the instance didn't end")
	}

	require.Equal(t, want, inst.State())
}

// FIX-066 T-1, T-2 without an engine: every event over an iteration gets the message from
// the hub, and that of its key fires. A message of another conversation fires none.
func TestTheWatchOfOneIterationFires(t *testing.T) {
	for _, handler := range []bool{false, true} {
		t.Run(fmt.Sprint("handler=", handler), func(t *testing.T) {
			got, hub := make(chan string, 9), &watchHub{}
			inst := runWatched(t, watchedItems(t, handler, got, itemExpr()), hub)
			require.Eventually(t, func() bool {
				_, ps := hub.waiting()

				return len(ps) == 2
			}, 3*time.Second, time.Millisecond)

			hub.deliver(t, "z/ORD-1")
			hub.deliver(t, "b/ORD-1")

			select {
			case g := <-got:
				require.Equal(t, "b=b/ORD-1", g)
			case <-time.After(3 * time.Second):
				t.Fatal("nobody has got the message")
			}

			// the conversation belongs to ORD-1 now
			hub.deliver(t, "a/ORD-2")
			require.Never(t, func() bool { return len(got) > 0 },
				60*time.Millisecond, 5*time.Millisecond)

			hub.deliver(t, "a/ORD-1")
			ends(t, inst, Completed)
			require.Equal(t, "a=a/ORD-1", <-got)
			require.Empty(t, got)
		})
	}
}

// FIX-066 T-5: an event whose key can't be told isn't armed, and the instance fails.
func TestAWatchWithoutAKeyFailsTheInstance(t *testing.T) {
	broken := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(context.Context, data.Source) (data.Value, error) {
			return nil, errors.New("no key today")
		})

	for _, handler := range []bool{false, true} {
		t.Run(fmt.Sprint("handler=", handler), func(t *testing.T) {
			inst := runWatched(t,
				watchedItems(t, handler, make(chan string, 9), broken), &watchHub{})
			ends(t, inst, Terminated)
			require.ErrorContains(t, inst.LastErr(), "no key today")
		})
	}
}

// keyedWatch is an armed boundary that belongs to the iteration of the key b.
func keyedWatch(t *testing.T, inst *Instance, host *track) *boundaryWatch {
	t.Helper()

	bnd := aBoundary(t)

	return &boundaryWatch{
		host: host, boundary: bnd,
		def: events.MustMessageEventDefinition(
			bpmncommon.MustMessage("confirm", data.MustItemDefinition(
				values.NewVariable(""), foundation.WithID("confirm_in"))), nil),
		messageAddress: messageAddress{
			corr: &inst.corr, key: messageKey{name: "iterKey", value: "b"},
			ords: []int{1},
		},
	}
}

// FIX-066 T-6: the hold of a boundary names its iteration. One that no holder takes is
// refused: the hub can't tell the iterations of two instances apart.
func TestAHeldBoundaryNamesItsIteration(t *testing.T) {
	inst, host, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	holders := newFakeHolders()
	inst.waitHolders = holders
	inst.corr.associate("orderKey", "ORD-1")

	ls := newLoopState(inst)
	w := keyedWatch(t, inst, bareTrack(t, inst, host))
	require.True(t, holdsBoundary(t, ls, w))
	require.Equal(t, [][]string{{"ORD-1", "b"}}, holders.keys)
	require.Equal(t, "b", w.iteration().Value)
	require.Equal(t, []int{1}, w.iteration().Ordinals)

	holders.decline = true

	_, err := ls.holdBoundary(w)
	require.ErrorContains(t, err, "declined")

	require.Empty(t, (&messageAddress{}).CorrelationKeys())
	require.Nil(t, (&messageAddress{}).iteration())
}

// FIX-066 T-9: the holder of a boundary brings a message of another conversation, and the
// boundary goes on waiting.
func TestAHeldBoundaryKeepsToItsConversation(t *testing.T) {
	inst, err := New(watchedItems(t, false, make(chan string, 1), itemExpr()),
		scope.EmptyDataPath, enginert.Default(), &recordingProducer{}, nil)
	require.NoError(t, err)
	inst.corr.associate("orderKey", "ORD-1")

	ls := newLoopState(inst)
	w := keyedWatch(t, inst, bareTrack(t, inst, nil))
	w.held = true
	ls.watchers[w.host.ID()] = []*boundaryWatch{w}

	bring := func(order string) {
		ls.fireHeldBoundary(t.Context(), heldArm{
			trackID: w.host.ID(), defID: w.def.ID(),
			eDef: firedConfirm(t, w.def.ID(), "b/"+order),
		})
	}

	bring("ORD-2")
	require.NotEmpty(t, ls.watchers)

	bring("ORD-1")
	require.Empty(t, ls.watchers)
}

// FIX-066 T-2: a wake for a boundary keeps the message for it, and one of another
// conversation is refused.
func TestAWakeForABoundaryKeepsItsMessage(t *testing.T) {
	got := make(chan string, 1)
	inst, err := New(watchedItems(t, false, got, itemExpr()), scope.EmptyDataPath,
		enginert.Default(), &recordingProducer{}, nil)
	require.NoError(t, err)
	inst.corr.associate("orderKey", "ORD-1")

	wake := func(payload string) *PendingTrigger {
		return &PendingTrigger{
			TrackID: "t", Boundary: true, EDef: firedConfirm(t, "d", payload),
		}
	}

	_, err = inst.takeFiredArm(wake("b/ORD-2"))
	require.ErrorContains(t, err, "another conversation")
	require.Nil(t, inst.firedArm)

	p := wake("b/ORD-1")
	node, err := inst.takeFiredArm(p)
	require.NoError(t, err)
	require.Nil(t, node)
	require.Equal(t, heldArm{trackID: "t", defID: "d", eDef: p.EDef}, *inst.firedArm)

	host, err := New(watchedItems(t, false, got, itemExpr()), scope.EmptyDataPath,
		enginert.Default(), &recordingProducer{}, nil)
	require.NoError(t, err)

	host.firedArm = inst.firedArm
	w := &boundaryWatch{host: bareTrack(t, host, nil), def: firedConfirm(t, "d", "")}
	w.formerHosts = []string{"t"}

	require.True(t, newLoopState(host).occurred(w))
	require.Same(t, p.EDef, w.trigger)
}

// refusingUpload is a boundary that can't give its item.
type refusingUpload struct{ flow.BoundaryEvent }

func (refusingUpload) UploadData(context.Context, exec.Frame) error {
	return errors.New("no upload")
}

// FIX-066 T-7: an event whose message can't be read has no token to send on, so the
// instance fails.
func TestAnItemThatCannotBeBoundFailsTheInstance(t *testing.T) {
	inst, host, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	ls := newLoopState(inst)
	tr := bareTrack(t, inst, host)
	bnd := refusingUpload{aBoundary(t)}
	def := firedConfirm(t, "d", "b")
	w := &boundaryWatch{host: tr, boundary: bnd, def: def}
	ls.watchers[tr.ID()] = []*boundaryWatch{w}

	w.fire(t.Context(), ls, def)
	require.ErrorContains(t, inst.LastErr(), "no upload")

	lost := bareTrack(t, inst, host)
	lost.scopePath = "/no/such/scope"
	require.Error(t, ls.bindBoundaryItem(t.Context(), lost, bnd, def))
	require.NoError(t, ls.bindBoundaryItem(t.Context(), lost, bnd, sigDefN(t, "s")))

	catch, err := events.NewIntermediateCatchEvent("c", def,
		events.WithIterationCorrelation("iterKey", itemExpr()))
	require.NoError(t, err)

	_, _, err = inst.iterationKeyAt(nil, nil, catch, "/no/such/scope")
	require.Error(t, err)
}

// FIX-077 T-12: another event has interrupted the activity, so neither its boundary event nor
// its Event Sub-Process can run any more. Their message isn't taken; one that doesn't
// interrupt takes its message.
func TestAMessageForAnInterruptedScope(t *testing.T) {
	for name, tc := range map[string]struct{ interrupting, spent, taken bool }{
		"over":            {interrupting: true, spent: true},
		"not interrupted": {interrupting: true, taken: true},
		"it runs beside":  {spent: true, taken: true},
	} {
		t.Run(name, func(t *testing.T) {
			sp, err := activities.NewSubProcess("sp")
			require.NoError(t, err)

			inst, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
			def := firedConfirm(t, "d", "b")
			host := bareTrack(t, inst, sp)

			bnd, err := events.NewBoundaryEvent("bnd", sp,
				def.(*events.MessageEventDefinition), tc.interrupting)
			require.NoError(t, err)

			ls := newLoopState(inst)
			ls.position[host.ID()] = sp

			child, _ := ls.hostChildScope(host)
			ls.scopeInterrupted[child] = tc.spent

			watch := &boundaryWatch{host: host, boundary: bnd, def: def}
			ls.watchers[host.ID()] = []*boundaryWatch{watch}
			require.Equal(t, tc.taken, !watch.spent(ls))

			handler := &scopeHandlerWatch{path: child, interrupting: tc.interrupting}
			require.Equal(t, tc.taken, !handler.spent(ls))

			if tc.taken {
				return
			}

			require.False(t, ls.fireMessage(t.Context(), def))
			require.False(t, ls.fireHeldBoundary(t.Context(),
				heldArm{trackID: host.ID(), defID: def.ID(), eDef: def}))
		})
	}
}
