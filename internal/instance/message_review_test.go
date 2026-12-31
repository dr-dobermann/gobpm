package instance

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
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
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// correlated is an instance with one receiver of "reply" and the given correlation keys.
func correlated(
	t *testing.T, keys ...*bpmncommon.CorrelationKey,
) (*Instance, *fakeEventProducer, flow.EventDefinition) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	def := msgEDef(t, "reply", "")
	catch, err := events.NewIntermediateCatchEvent("catch", def)
	require.NoError(t, err)

	hub := &fakeEventProducer{added: map[string]string{}}
	inst := &Instance{
		EngineRuntime:       enginert.Default(),
		parentEventProducer: hub,
		s: &snapshot.Snapshot{
			CorrelationKeys: keys,
			Nodes:           map[string]flow.Node{"catch": catch},
		},
	}
	inst.corr = correlator{inst: inst, keys: map[string]string{}}

	return inst, hub, def
}

// FIX-098 T-1: a key that the instance learns from its own first message reaches the
// subscriptions that already wait.
func TestASentKeyReachesTheWaits(t *testing.T) {
	inst, hub, def := correlated(t)

	inst.AssociateConversationKey("orderKey", "ORD-1")
	require.Equal(t, map[string]string{def.ID(): "ORD-1"}, hub.added)

	inst.AssociateConversationKey("orderKey", "ORD-2")
	require.Equal(t, map[string]string{def.ID(): "ORD-1"}, hub.added)

	inst.s.IterationKeys = []string{"iterKey"}
	inst.AssociateConversationKey("iterKey", "b")
	require.Equal(t, []string{"ORD-1"}, inst.corr.conversation())
}

// FIX-098 T-2: a track names the conversation while the loop still reads the message of
// another one.
func TestAConversationNamedMeanwhile(t *testing.T) {
	for _, c := range []struct {
		first   func(t *testing.T, msgs ...string) *bpmncommon.CorrelationKey
		own     string
		foreign bool
	}{
		{testCorrKey, "ORD-1", true},
		{testCorrKey, "ORD-2", false},
		{func(t *testing.T, _ ...string) *bpmncommon.CorrelationKey {
			t.Helper()

			return failingCorrKey(t, "reply")
		}, "ORD-2", true},
	} {
		var (
			inst *Instance
			hub  *fakeEventProducer
		)

		path := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
			func(context.Context, data.Source) (data.Value, error) {
				inst.corr.associate("orderKey", c.own)

				return values.NewVariable("ORD-2"), nil
			})
		re, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(path,
			bpmncommon.MustMessage("reply", data.MustItemDefinition(
				values.NewVariable(""), foundation.WithID("order_in"))))
		require.NoError(t, err)

		// the second key is read after the first has been compared
		second, err := bpmncommon.NewCorrelationProperty("orderId", "string",
			[]bpmncommon.CorrelationPropertyRetrievalExpression{*re})
		require.NoError(t, err)

		late := &bpmncommon.CorrelationKey{Name: "late",
			Properties: []bpmncommon.CorrelationProperty{*second}}

		inst, hub, _ = correlated(t, c.first(t, "reply"), late)
		require.Equal(t, c.foreign, inst.corr.validateAndAssociate(
			t.Context(), msgEDef(t, "reply", "ORD-2")), c.own)
		require.Equal(t, c.own, inst.corr.keys["orderKey"])

		// a refused message leaves nothing behind
		_, stored := inst.corr.keys["late"]
		require.Equal(t, !c.foreign, stored)
		require.Equal(t, c.foreign, len(hub.added) == 0)
	}
}

// FIX-098 T-14: a message whose key can't be read isn't one of the conversation that is
// named already.
func TestAnUnreadableKeyMatchesNoConversation(t *testing.T) {
	inst, _, _ := correlated(t, failingCorrKey(t, "reply"))
	msg := msgEDef(t, "reply", "ORD-1")
	require.False(t, inst.corr.validateAndAssociate(t.Context(), msg))

	inst.AssociateConversationKey("orderKey", "ORD-1")
	require.True(t, inst.corr.validateAndAssociate(t.Context(), msg))
}

// FIX-098 T-3: the key of an iteration in the record of an older engine names no
// conversation.
func TestAnIterationKeyOfAnOldRecordIsLeftOut(t *testing.T) {
	inst, _, _ := correlated(t)
	inst.s.IterationKeys = []string{"iterKey"}

	inst.corr.restoreKeys(map[string]string{"orderKey": "ORD-1", "iterKey": "b"})
	require.Equal(t, []string{"ORD-1"}, inst.corr.conversation())
}

// messageLoop is a loop with an instance whose messages carry "<iteration>/<order>".
func messageLoop(t *testing.T) *loopState {
	t.Helper()

	inst, err := New(watchedItems(t, false, make(chan string, 1), itemExpr()),
		scope.EmptyDataPath, enginert.Default(), &recordingProducer{}, nil)
	require.NoError(t, err)

	return newLoopState(inst)
}

// FIX-098 T-4: one message fires one of two events with one definition, and none if the
// track has come to its activity again with another item.
func TestAHeldMessageFiresOneEvent(t *testing.T) {
	for _, c := range []struct {
		first, second messageKey
		payload       string
		left          int
	}{
		{messageKey{"iterKey", "b"}, messageKey{"iterKey", "b"}, "b/ORD-1", 1},
		{messageKey{"orderKey", "ORD-9"}, messageKey{"iterKey", "b"}, "b/ORD-1", 1},
		{messageKey{"iterKey", "b"}, messageKey{"iterKey", "b"}, "a/ORD-1", 2},
	} {
		ls := messageLoop(t)
		tr := bareTrack(t, ls.inst, nil)
		other := bareTrack(t, ls.inst, nil)
		w, second := keyedWatch(t, ls.inst, tr), keyedWatch(t, ls.inst, other)
		w.messageAddress.key, second.messageAddress.key = c.first, c.second
		second.formerHosts, second.def = []string{tr.ID()}, w.def
		ls.watchers[tr.ID()] = []*boundaryWatch{w}
		ls.watchers[other.ID()] = []*boundaryWatch{second}

		ls.fireHeldBoundary(t.Context(), heldArm{trackID: tr.ID(), defID: w.def.ID(),
			eDef: firedConfirm(t, w.def.ID(), c.payload)})
		require.NoError(t, ls.inst.LastErr())
		require.Len(t, ls.watchers, c.left, c)

		// the event with a key of another name isn't the one
		if c.first.name == "orderKey" {
			require.Contains(t, ls.watchers, tr.ID())
		}
	}
}

// confirming is a boundary event that waits for the message "confirm".
func confirming(t *testing.T, interrupting bool) flow.BoundaryEvent {
	t.Helper()

	host, err := activities.NewUserTask("guarded",
		activities.WithCandidateUsers("op"),
		activities.WithOutput("result", "string", true), activities.WithoutParams())
	require.NoError(t, err)

	bnd, err := events.NewBoundaryEvent("confirmed", host,
		events.MustMessageEventDefinition(bpmncommon.MustMessage("confirm",
			data.MustItemDefinition(values.NewVariable(""),
				foundation.WithID("confirm_in"))), nil), interrupting)
	require.NoError(t, err)

	return bnd
}

// FIX-098 T-5: what a message brings is a change of data: the conditions are evaluated
// again, for a boundary event and for an Event Sub-Process of both kinds.
func TestTheItemOfAnEventMovesConditions(t *testing.T) {
	for _, interrupting := range []bool{false, true} {
		for _, handler := range []bool{false, true} {
			ls := messageLoop(t)
			root := ls.inst.sc.root
			tr := bareTrack(t, ls.inst, nil)
			tr.scopePath = root

			asked, stood, told := 0, false, 0
			defer ls.inst.AddObserver(func(f observability.Fact) {
				if f.Kind == observability.KindDataChange {
					told++
				}
			})()

			waiter := bareTrack(t, ls.inst, nil)
			waiter.scopePath = root
			ls.conds = []*condWatch{{track: waiter, node: aBoundary(t), def: mustCondDef(t,
				goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
					func(context.Context, data.Source) (data.Value, error) {
						asked++
						stood = len(ls.watchers)+len(ls.scopeHandlers) != 0

						return values.NewVariable(false), nil
					}))}}

			bnd := confirming(t, interrupting)
			def := bnd.Definitions()[0]
			fired := firedConfirm(t, def.ID(), "b/ORD-1")

			if handler {
				w := &scopeHandlerWatch{inst: ls.inst, path: root, def: def,
					interrupting: interrupting, handler: ls.inst.s.Nodes[anyNode(ls.inst)]}
				ls.scopeHandlers[root] = []*scopeHandlerWatch{w}
				w.fire(t.Context(), ls, fired)
			} else {
				w := &boundaryWatch{inst: ls.inst, host: tr, boundary: bnd, def: def}
				ls.watchers[tr.ID()] = []*boundaryWatch{w}
				w.fire(t.Context(), ls, fired)
			}

			require.NoError(t, ls.inst.LastErr())
			require.Equal(t, 1, asked, "interrupting=%v handler=%v", interrupting, handler)
			require.Equal(t, 1, told)
			require.Equal(t, !interrupting, stood, "the event is brought to its end first")
		}
	}
}

// anyNode is the id of a node of the instance.
func anyNode(inst *Instance) string {
	for id := range inst.s.Nodes {
		return id
	}

	return ""
}

// askingUpload is a boundary that looks at its host when it writes its item.
type askingUpload struct {
	flow.BoundaryEvent
	hosts       []*track
	interrupted []bool
}

func (a *askingUpload) UploadData(context.Context, exec.Frame) error {
	for _, h := range a.hosts {
		a.interrupted = append(a.interrupted, h.interrupted)
	}

	return nil
}

// FIX-098 T-6: an interrupted step can't write over what the event has brought, and
// neither can a step inside the interrupted activity.
func TestTheStepEndsBeforeTheItemIsWritten(t *testing.T) {
	for _, interrupting := range []bool{false, true} {
		ls := messageLoop(t)
		tr := bareTrack(t, ls.inst, nil)
		tr.scopePath = ls.inst.sc.root
		inner := bareTrack(t, ls.inst, nil)
		inner.scopePath = tr.scopePath + "/pass"
		require.NoError(t, ls.inst.sc.plane.OpenScope(inner.scopePath))
		ls.scopes[inner.scopePath] = &scopeEntry{
			host: tr, node: endEvent(t, "in").(flow.Node), parent: tr.scopePath, instance: true}
		ls.inst.tracks = map[string]*track{tr.ID(): tr, inner.ID(): inner}
		bnd := &askingUpload{
			BoundaryEvent: confirming(t, interrupting), hosts: []*track{tr, inner}}
		def := bnd.Definitions()[0]
		w := &boundaryWatch{inst: ls.inst, host: tr, boundary: bnd, def: def}
		ls.watchers[tr.ID()] = []*boundaryWatch{w}

		w.fire(t.Context(), ls, firedConfirm(t, def.ID(), "b/ORD-1"))
		require.NoError(t, ls.inst.LastErr())
		require.Equal(t, []bool{interrupting, interrupting}, bnd.interrupted)
	}
}

// FIX-098 T-7: a boundary whose event has come already needs no subscription first.
func TestAComeEventNeedsNoSubscription(t *testing.T) {
	inst, host, _, _, def := guardedHostInstance(t,
		&recordingProducer{regErr: errRegRejected},
		func(host flow.ActivityNode, p *process.Process) {
			// another event of the activity, which the broker refuses as well
			be, err := events.NewBoundaryEvent("other", host, sigDefN(t, "other"), false)
			require.NoError(t, err)

			end, err := events.NewEndEvent("other-end")
			require.NoError(t, err)
			require.NoError(t, p.Add(be))
			require.NoError(t, p.Add(end))
			link(t, be, end)
		})
	ls := newLoopState(inst)
	tr := bareTrack(t, inst, host)
	inst.firedArm = &heldArm{trackID: tr.ID(), defID: def.ID(), eDef: def}

	ls.armBoundaries(t.Context(), tr, host)
	require.NoError(t, inst.LastErr())
	require.True(t, tr.interrupted)
	require.Empty(t, ls.watchers)
}

// restoredWith gives a host with the boundary events that more adds, and the loop of its
// instance.
func restoredWith(
	t *testing.T, hub *recordingProducer, bounds ...flow.EventDefinition,
) (*loopState, *track, flow.ActivityNode) {
	t.Helper()

	inst, host, _, _, _ := guardedHostInstance(t, hub,
		func(host flow.ActivityNode, p *process.Process) {
			for i, d := range bounds {
				be, err := events.NewBoundaryEvent("b"+strconv.Itoa(i), host, d, false)
				require.NoError(t, err)

				end, err := events.NewEndEvent("e" + strconv.Itoa(i))
				require.NoError(t, err)
				require.NoError(t, p.Add(be))
				require.NoError(t, p.Add(end))

				link(t, be, end)
			}
		})

	return newLoopState(inst), bareTrack(t, inst, host), host
}

// FIX-098 T-15: the message that has woken an instance fires one of two events with one
// definition. Both go on waiting.
func TestAWakingMessageFiresOneEvent(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	def := msgEDef(t, "reply", "ORD-1")
	hub := &recordingProducer{}
	ls, tr, host := restoredWith(t, hub, def, def)
	ls.inst.firedArm = &heldArm{trackID: tr.ID(), defID: def.ID(), eDef: def}
	before := ls.inst.trackCount.Load()

	ls.armBoundaries(t.Context(), tr, host)
	require.NoError(t, ls.inst.LastErr())
	require.Equal(t, before+1, ls.inst.trackCount.Load())
	require.Len(t, ls.watchers[tr.ID()], 3)

	for _, w := range ls.watchers[tr.ID()] {
		require.True(t, w.registered)
	}
}

// FIX-098 T-18: a timer whose time has passed while the instance was down fires once and
// waits for its next cycle, which an observer sees.
func TestADueTimerIsShownWhenItIsArmedAgain(t *testing.T) {
	def, err := events.NewTimerEventDefinition(nil, literal(2), literal(time.Hour))
	require.NoError(t, err)

	ls, tr, host := restoredWith(t, &recordingProducer{}, def)
	bnd := host.(boundaryHoster).BoundaryEvents()[1]
	ls.inst.seedBoundaryPlans([]checkpoint.BoundaryRecord{{
		HostTrack: tr.ID(), BoundaryID: bnd.ID(),
		Timer: &checkpoint.TimerDescriptor{
			Deadline: ls.inst.now().Add(-time.Minute), CyclesLeft: 2},
	}})

	var seen []observability.Phase

	defer ls.inst.AddObserver(func(f observability.Fact) {
		if f.Kind == observability.KindBoundary && f.NodeID == bnd.ID() {
			seen = append(seen, f.Phase)
		}
	})()

	ls.armBoundaries(t.Context(), tr, host)
	require.NoError(t, ls.inst.LastErr())
	require.Equal(t,
		[]observability.Phase{observability.PhaseFired, observability.PhaseArmed}, seen)

	w := ls.watchers[tr.ID()][1]
	require.True(t, w.registered)
	require.Equal(t, 1, w.cycles)
	require.True(t, w.deadline.After(ls.inst.now()))
}

// FIX-098 T-19: two activities of one node, in two iterations of an outer one, are both
// restored from an old record, each with its own iterations.
func TestTwoFanOutsOfOneNodeInAnOldRecord(t *testing.T) {
	inst, host, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)

	rec := func(id, path string, ordinal int) checkpoint.TrackRecord {
		return checkpoint.TrackRecord{
			ID: id, NodeID: host.ID(), ScopePath: path, LoopCounter: ordinal}
	}

	legacy, ordinals := legacyLeafIterations(inst, &checkpoint.Document{
		MIGroups: []checkpoint.MIGroupRecord{{HostTrack: "a"}, {HostTrack: "b"}},
		Tracks: []checkpoint.TrackRecord{
			rec("a", "/p/0", 0), rec("b", "/p/1", 0),
			rec("a2", "/p/0", 2), rec("a1", "/p/0", 1), rec("b0", "/p/1", 0),
		},
	})
	require.Equal(t, map[string]bool{"a1": true, "a2": true, "b0": true}, legacy)
	require.Equal(t, map[string][]int{"a": {1, 2}, "b": {0}}, ordinals)

	legacy, _ = legacyLeafIterations(inst, &checkpoint.Document{
		MIGroups: []checkpoint.MIGroupRecord{{HostTrack: "a"}, {HostTrack: "b"}},
		Tracks:   []checkpoint.TrackRecord{rec("a", "/p", 0), rec("b", "/p", 0)},
	})
	require.Empty(t, legacy, "a host is no iteration of another one")
}

// FIX-098 T-20: two events may wait for one message without a key, and one event may not
// wait for it twice.
func TestTwoEventsOfOneDefinitionWait(t *testing.T) {
	ls := messageLoop(t)
	first := confirming(t, false)
	def := first.Definitions()[0]
	stands := bareTrack(t, ls.inst, nil)
	ls.watchers[stands.ID()] = []*boundaryWatch{
		{inst: ls.inst, host: stands, boundary: first, def: def}}

	for _, c := range []struct {
		bnd    flow.BoundaryEvent
		refuse bool
	}{{first, true}, {confirming(t, false), false}} {
		w := &boundaryWatch{inst: ls.inst, host: bareTrack(t, ls.inst, nil),
			boundary: c.bnd, def: def}
		err := ls.addressWatch(w, c.bnd, ls.inst.sc.root)
		require.Equal(t, c.refuse, err != nil, "%v", err)
	}
}

// FIX-098 T-16: a watch keeps the message for another iteration.
func TestAWakingMessageOfAnotherIteration(t *testing.T) {
	ls := messageLoop(t)
	tr := bareTrack(t, ls.inst, nil)
	w := keyedWatch(t, ls.inst, tr)

	for payload, due := range map[string]bool{"a/ORD-1": false, "b/ORD-1": true} {
		ls.inst.firedArm = &heldArm{trackID: tr.ID(), defID: w.def.ID(),
			eDef: firedConfirm(t, w.def.ID(), payload)}
		require.Equal(t, due, ls.occurred(t.Context(), w))
		require.Equal(t, due, ls.inst.firedArm == nil)
	}
}

// FIX-098 T-17: steps that an Event Sub-Process interrupts end before it writes, those of
// the scopes below too.
func TestTheSiblingsEndBeforeTheHandlerWrites(t *testing.T) {
	ls := messageLoop(t)
	// no such scope is open, so nothing can be written and nothing after the write runs
	gone := ls.inst.sc.root + "/gone"
	near, below := bareTrack(t, ls.inst, nil), bareTrack(t, ls.inst, nil)
	near.scopePath, below.scopePath = gone, gone+"/below"
	ls.inst.tracks = map[string]*track{near.ID(): near, below.ID(): below}

	ls.runScopeHandler(t.Context(),
		&scopeHandlerWatch{inst: ls.inst, path: gone, interrupting: true},
		firedConfirm(t, "d", "b/ORD-1"))
	require.Error(t, ls.inst.LastErr())
	require.True(t, near.interrupted)
	require.True(t, below.interrupted)
}

// FIX-098 T-8: a boundary that can't give its item ends the instance, and nothing is
// armed after that.
func TestAFailedFireArmsNothing(t *testing.T) {
	hub := &recordingProducer{}
	inst, host, _, _, _ := guardedHostInstance(t, hub, nil)
	ls := newLoopState(inst)
	tr := bareTrack(t, inst, host)
	bnd := refusingUpload{confirming(t, false)}
	w := &boundaryWatch{inst: inst, host: tr, boundary: bnd, def: bnd.Definitions()[0],
		due: true, trigger: firedConfirm(t, "d", "b")}
	ls.watchers[tr.ID()] = []*boundaryWatch{w}

	require.False(t, ls.fireDue(t.Context(), tr, w))
	require.ErrorContains(t, inst.LastErr(), "no upload")
	require.Empty(t, hub.regIDs)
}

// FIX-098 T-9: a retry takes the boundary over while the event comes. The hub knows it by
// the same id, and the event finds the new track. The race detector guards the fields.
func TestAnEventComesDuringARetry(t *testing.T) {
	inst, host, _, _, def := guardedHostInstance(t, &recordingProducer{}, nil)
	ls := newLoopState(inst)
	failed, again := bareTrack(t, inst, host), bareTrack(t, inst, host)
	ls.armBoundaries(t.Context(), failed, host)

	w := ls.watchers[failed.ID()][0]
	id := w.ID()

	var wg sync.WaitGroup

	wg.Go(func() {
		_ = w.ID()
		_ = w.ProcessEvent(context.Background(), def)
		w.WaitLost(def, errors.New("gone"))
	})
	ls.transferWatches(failed.ID(), again)

	ev := <-inst.events
	require.Equal(t, evWaitLost, (<-inst.events).kind)
	wg.Wait()
	require.Equal(t, id, w.ID())

	ls.apply(t.Context(), ev)
	require.True(t, again.interrupted)
	require.False(t, failed.interrupted)
}
