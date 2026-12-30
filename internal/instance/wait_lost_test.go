package instance

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
)

var errLost = errors.New("the broker has refused the subscription")

// losingHub remembers who waits for what, and which keys it was asked to compare.
type losingHub struct {
	recordingProducer

	waits     []lostSub
	refreshed []string
	subMu     sync.Mutex
}

type lostSub struct {
	proc eventproc.EventProcessor
	def  flow.EventDefinition
}

func (h *losingHub) RegisterEvent(
	p eventproc.EventProcessor, d flow.EventDefinition,
) error {
	if err := h.recordingProducer.RegisterEvent(p, d); err != nil {
		return err
	}

	h.subMu.Lock()
	defer h.subMu.Unlock()

	h.waits = append(h.waits, lostSub{p, d})

	return nil
}

func (h *losingHub) RefreshEventKeys(id string) error {
	h.subMu.Lock()
	defer h.subMu.Unlock()

	h.refreshed = append(h.refreshed, id)

	return errLost // it is only logged
}

// subs waits for n subscriptions.
func (h *losingHub) subs(t *testing.T, n int) []lostSub {
	t.Helper()
	eventually(t, "the instance waits", func() bool {
		h.subMu.Lock()
		defer h.subMu.Unlock()

		return len(h.waits) >= n
	})

	h.subMu.Lock()
	defer h.subMu.Unlock()

	return append([]lostSub{}, h.waits...)
}

// lose tells every subscriber that its wait is lost.
func (h *losingHub) lose(t *testing.T, n int) {
	t.Helper()

	for _, s := range h.subs(t, n) {
		l, ok := s.proc.(eventproc.WaitLoser)
		require.True(t, ok, "%T doesn't hear of a lost wait", s.proc)
		l.WaitLost(s.def, errLost)
	}
}

// awaits is a Receive Task for the message that is called like the task.
func awaits(t *testing.T, name string, opts ...options.Option) flow.Element {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	recv, err := activities.NewReceiveTask(name,
		bpmncommon.MustMessage(name, data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID(name+"-in"))),
		append(opts, activities.WithoutParams(), foundation.WithID(name))...)
	require.NoError(t, err)

	return recv
}

func waitingInstance(
	t *testing.T, hub eventproc.EventProducer, p *process.Process,
) *Instance {
	t.Helper()

	s, err := snapshot.New(p)
	require.NoError(t, err)

	inst, err := New(s, scope.EmptyDataPath, cpRuntime(t), hub, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst
}

func incidents(inst *Instance, n int) func() bool {
	return func() bool { return inst.OpenIncidents() == n }
}

// FIX-063 T-14: each activity whose wait is lost gets an incident, of whatever kind its
// iteration is. One that waits for something else goes on.
func TestALostWaitIsAnIncident(t *testing.T) {
	kinds := map[string]func(*testing.T) []options.Option{
		"once": func(*testing.T) []options.Option { return nil },
	}
	for _, kind := range iterationKinds {
		kinds[kind] = func(t *testing.T) []options.Option {
			opts := []options.Option{iterates(t, kind, 3)}
			if kind == iterKindMIParallel {
				opts = append(opts,
					activities.WithIterationCorrelation("iterKey", itemExpr()))
			}

			return opts
		}
	}

	for name, opts := range kinds {
		t.Run(name, func(t *testing.T) {
			hub, split := &losingHub{}, fork(t)
			one, two := awaits(t, "one", opts(t)...), awaits(t, "two", opts(t)...)
			other := newTicker()

			p := withData(t,
				map[string]data.Value{"items": values.NewArray("a", "b", "c")},
				append([][2]flow.Element{
					{startEvent(t, "s"), split},
					{split, one}, {one, endEvent(t, "e1")},
					{split, two}, {two, endEvent(t, "e2")},
				}, other.flows(t, split)...)...)
			p.CorrelationSubscriptions = []*bpmncommon.CorrelationSubscription{
				iterKeySubscription(t)}
			inst := waitingInstance(t, hub, p)

			hub.lose(t, 2)
			eventually(t, "both activities fail", incidents(inst, 2))

			for _, v := range inst.IncidentViews() {
				require.Contains(t, v.Cause, errLost.Error())
			}

			// the second message finds nobody who waits
			hub.lose(t, 2)
			other.release(1)
			require.Never(t, func() bool { return inst.OpenIncidents() != 2 },
				30*time.Millisecond, 5*time.Millisecond)
			require.Equal(t, Active, inst.State())

			// a retry waits anew, and finds nothing of the loss
			had := len(hub.subs(t, 2))
			operate(t, inst, IncidentRetry, inst.IncidentViews()[0].ID)
			hub.subs(t, had+1)
			require.Never(t, func() bool {
				vv := inst.IncidentViews()

				return len(vv) != 2 || vv[0].Attempts+vv[1].Attempts != 2
			}, 30*time.Millisecond, 5*time.Millisecond, "a wait has failed again")
		})
	}
}

// FIX-063 T-14: of two tokens at one iterated activity each has its own wait, and one can
// be lost without the other.
func TestTwoWaitsAtOneActivityAreLostApart(t *testing.T) {
	hub, split := &losingHub{}, fork(t)
	one := awaits(t, "one", iterates(t, iterKindMISequential, 3),
		activities.WithIterationCorrelation("iterKey", itemExpr()))
	left, right := holdCalls().task(t, "left"), holdCalls().task(t, "right")

	p := withData(t,
		map[string]data.Value{"items": values.NewArray("a", "b", "c")},
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, left}, [2]flow.Element{split, right},
		[2]flow.Element{left, one}, [2]flow.Element{right, one},
		[2]flow.Element{one, endEvent(t, "e")})
	p.CorrelationSubscriptions = []*bpmncommon.CorrelationSubscription{
		iterKeySubscription(t)}
	inst := waitingInstance(t, hub, p)

	waits := hub.subs(t, 2)

	// the instance itself has subscribed for none of them
	inst.WaitLost(waits[0].def, errLost)
	require.Never(t, incidents(inst, 1), 20*time.Millisecond, 5*time.Millisecond)

	waits[1].proc.(eventproc.WaitLoser).WaitLost(waits[1].def, errLost)
	eventually(t, "one of them fails", incidents(inst, 1))
	require.Never(t, func() bool { return inst.IncidentViews()[0].Attempts != 1 },
		30*time.Millisecond, 5*time.Millisecond, "the other fails too")
}

// FIX-063 T-14: the news that comes twice is told once, and nothing waits after it.
func TestALostWaitIsToldOnce(t *testing.T) {
	inst := newBareLoopInstance()
	ls, def := newLoopState(inst), msgEDef(t, "one", "")
	tr := subjectTrack(t, inst)

	ls.waiting[tr.ID()] = struct{}{}
	ls.msgIdx[def.ID()] = []msgSub{{track: tr}}

	for range 2 {
		ls.applyWaitLost(trackEvent{kind: evWaitLost, eDef: def, err: errLost})
	}

	require.Len(t, tr.evtCh, 1)
	require.Empty(t, ls.waiting)
}

// FIX-063 T-14: an Event Sub-Process whose scope is over has lost nothing.
func TestALostWaitOfAClosedScope(t *testing.T) {
	inst := newBareLoopInstance()
	ls := newLoopState(inst)

	ls.applyWaitLost(trackEvent{kind: evWaitLost, handler: &scopeHandlerWatch{inst: inst},
		eDef: msgEDef(t, "stop", ""), err: errLost})
	require.NoError(t, inst.LastErr())
}

// FIX-063 T-14: a boundary event or an Event Sub-Process that can't hear its message any
// more fails the instance, as when it couldn't be armed.
func TestALostWaitOfAnEventHandler(t *testing.T) {
	def := func(t *testing.T) *events.MessageEventDefinition {
		return msgEDef(t, "stop", "")
	}

	for name, build := range map[string]func(t *testing.T) *process.Process{
		"boundary event": func(t *testing.T) *process.Process {
			held := holdCalls(1).task(t, "held")
			be, err := events.NewBoundaryEvent("stop",
				held, def(t), true)
			require.NoError(t, err)

			return withData(t, nil,
				[2]flow.Element{startEvent(t, "s"), held},
				[2]flow.Element{held, endEvent(t, "e")},
				[2]flow.Element{be, endEvent(t, "ce")})
		},
		"Event Sub-Process": func(t *testing.T) *process.Process {
			require.NoError(t, data.CreateDefaultStates())

			es, err := activities.NewSubProcess("es", activities.WithTriggeredByEvent())
			require.NoError(t, err)
			start, err := events.NewStartEvent("es-s", events.WithMessageTrigger(def(t)))
			require.NoError(t, err)
			wire(t, es, [2]flow.Element{start, endEvent(t, "es-e")})

			held := holdCalls(1).task(t, "held")
			p := withData(t, nil,
				[2]flow.Element{startEvent(t, "s"), held},
				[2]flow.Element{held, endEvent(t, "e")})
			require.NoError(t, p.Add(es))

			return p
		},
	} {
		t.Run(name, func(t *testing.T) {
			hub := &losingHub{}
			inst := waitingInstance(t, hub, build(t))

			hub.lose(t, 1)
			require.Equal(t, Terminated, ended(t, inst))
			require.ErrorIs(t, inst.LastErr(), errLost)
			hub.lose(t, 1) // nobody is there any more
		})
	}
}

// FIX-063 T-14: a wait that the engine holds is lost in the same way.
func TestALostWaitThatTheEngineHolds(t *testing.T) {
	hub := &losingHub{}
	one := awaits(t, "one")
	inst := waitingInstance(t, hub, withData(t, nil,
		[2]flow.Element{startEvent(t, "s"), one},
		[2]flow.Element{one, endEvent(t, "e")}))
	def := hub.subs(t, 1)[0].def

	var at string

	eventually(t, "the task waits", func() bool {
		for _, tr := range *inst.tracksSnap.Load() {
			if tr.currentState() == TrackWaitForEvent {
				at = tr.ID()
			}
		}

		return at != ""
	})

	taken, err := inst.LoseWait("nobody", false, def, errLost)
	require.NoError(t, err)
	require.True(t, taken)

	taken, err = inst.LoseWait(at, true, def, errLost)
	require.NoError(t, err)
	require.True(t, taken, "it has no such boundary event")

	require.Never(t, incidents(inst, 1), 20*time.Millisecond, 5*time.Millisecond)

	eventually(t, "the activity fails", func() bool {
		taken, err = inst.LoseWait(at, false, def, errLost)
		require.NoError(t, err)
		require.True(t, taken)

		return inst.OpenIncidents() == 1
	})

	for _, bad := range []func() (bool, error){
		func() (bool, error) { return inst.LoseWait("", false, def, errLost) },
		func() (bool, error) { return inst.LoseWait(at, false, nil, errLost) },
		func() (bool, error) { return inst.LoseWait(at, false, def, nil) },
	} {
		_, err := bad()
		require.ErrorContains(t, err, "LoseWait")
	}
}

// FIX-063 T-14: the engine finds a held boundary event by its track and its definition.
func TestALostBoundaryThatTheEngineHolds(t *testing.T) {
	inst, host, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	inst.waitHolders = newFakeHolders()
	tr := bareTrack(t, inst, host)
	ls := newLoopState(inst)
	ls.position[tr.ID()] = host
	ls.armBoundaries(t.Context(), tr, host)

	w := ls.watchers[tr.ID()][0]
	lose := func(trackID string) {
		ls.applyWaitLost(trackEvent{kind: evWaitLost, eDef: w.def, err: errLost,
			arm: &heldArm{trackID: trackID, defID: w.def.ID()}})
	}

	lose("another")
	require.NoError(t, inst.LastErr())

	ls.stopping = true
	lose(tr.ID())
	require.NoError(t, inst.LastErr(), "an instance that ends has lost nothing")

	ls.stopping = false
	lose(tr.ID())
	require.ErrorIs(t, inst.LastErr(), errLost)
}
