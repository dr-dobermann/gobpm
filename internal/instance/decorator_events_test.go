package instance

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
)

// sigDefN builds a distinct signal definition, for a subscription set that
// must tell one definition from another.
func sigDefN(t *testing.T, name string) *events.SignalEventDefinition {
	t.Helper()

	sig, err := events.NewSignal(name, nil)
	require.NoError(t, err)

	def, err := events.NewSignalEventDefinition(sig)
	require.NoError(t, err)

	return def
}

// TestTheDecoratorsIdentityIsTheActivitys (SRD-090.B FR-1/FR-2): the hub tells
// subscribers apart by ID (`waiters/waiters.go:147`), so the decorator's
// identity decides whether a second registration JOINS the existing
// subscription or creates another.
//
// It must be stable across the activity's passes — a fresh id per pass would
// produce one subscription per pass, which is the N-subscriptions design
// ADR-006, §2.9.5 rejects — and distinct per process instance, because a
// snapshot clone preserves element ids and two instances of one process would
// otherwise unregister each other's waits.
func TestTheDecoratorsIdentityIsTheActivitys(t *testing.T) {
	a := newEventSubs("inst-1", "node-A")
	b := newEventSubs("inst-1", "node-A")
	c := newEventSubs("inst-2", "node-A")
	d := newEventSubs("inst-1", "node-B")

	require.Equal(t, a.ID(), b.ID(),
		"the same activity of the same instance is ONE subscriber, however "+
			"many passes build it")
	require.NotEqual(t, a.ID(), c.ID(),
		"two instances of one process are distinct subscribers — a clone "+
			"preserves element ids")
	require.NotEqual(t, a.ID(), d.ID(),
		"two activities of one instance are distinct subscribers")
}

// TestTheSubscriptionLivesWhileAnyIterationAwaits (SRD-090.B FR-2): the
// decorator registers when its FIRST instance waits and unregisters when the
// LAST stops — not per pass, and not for the activity's whole execution.
func TestTheSubscriptionLivesWhileAnyIterationAwaits(t *testing.T) {
	es := newEventSubs("inst", "node")
	def := sigDefN(t, "sig")

	require.True(t, es.awaiting(def, 0), "the first waiter registers")
	require.False(t, es.awaiting(def, 1), "the second joins, silently")
	require.False(t, es.awaiting(def, 2))

	require.False(t, es.stopped(def, 1), "a sibling still waits")
	require.False(t, es.stopped(def, 0))
	require.True(t, es.stopped(def, 2), "the last one out unregisters")

	// and the activity can wait again — a later pass re-registers rather
	// than finding a stale entry.
	require.True(t, es.awaiting(def, 3))
}

// TestOneSubscriptionPerDefinition: two definitions are two subscriptions,
// and neither's lifetime touches the other's.
func TestOneSubscriptionPerDefinition(t *testing.T) {
	es := newEventSubs("inst", "node")
	a, b := sigDefN(t, "sig-a"), sigDefN(t, "sig-b")

	require.True(t, es.awaiting(a, 0))
	require.True(t, es.awaiting(b, 0),
		"a second definition is its own subscription, not a join")

	require.True(t, es.stopped(a, 0))
	require.Equal(t, []int{0}, es.waitingOn(b.ID()),
		"unregistering one definition leaves the other's waiter parked")
}

// TestTheWaitingSetIsInOrdinalOrder (SRD-090.B FR-3): the dispatch order is
// ascending ordinal, whatever order the instances happened to park in.
//
// It is the only order available when nothing distinguishes the instances,
// and therefore the specified one: two runs of one model must not disagree
// about which instance an indistinguishable envelope reached.
func TestTheWaitingSetIsInOrdinalOrder(t *testing.T) {
	es := newEventSubs("inst", "node")
	def := sigDefN(t, "sig")

	// parked out of order, as a parallel fan-out does.
	for _, ord := range []int{4, 0, 3, 1} {
		es.awaiting(def, ord)
	}

	require.Equal(t, []int{0, 1, 3, 4}, es.waitingOn(def.ID()))

	es.stopped(def, 3)
	require.Equal(t, []int{0, 1, 4}, es.waitingOn(def.ID()),
		"a departure keeps the rest ordered")
}

// TestTheWaitingSetIsACopy: the loop reads it while the decorator may still
// be arming, so a returned slice must not alias the set's own.
func TestTheWaitingSetIsACopy(t *testing.T) {
	es := newEventSubs("inst", "node")
	def := sigDefN(t, "sig")

	es.awaiting(def, 0)
	es.awaiting(def, 1)

	got := es.waitingOn(def.ID())
	got[0] = 99

	require.Equal(t, []int{0, 1}, es.waitingOn(def.ID()),
		"a caller mutating what it read must not corrupt the set")
}

// TestAnUnknownWithdrawalIsNotAnError: an instance that faulted before it
// parked has nothing to withdraw, and says so rather than reporting that the
// last waiter left.
func TestAnUnknownWithdrawalIsNotAnError(t *testing.T) {
	es := newEventSubs("inst", "node")
	def := sigDefN(t, "sig")

	require.False(t, es.stopped(def, 0), "a definition nobody waits on")

	es.awaiting(def, 0)
	require.False(t, es.stopped(def, 7), "an ordinal that never parked")
	require.Equal(t, []int{0}, es.waitingOn(def.ID()))

	require.Nil(t, es.waitingOn("no-such-definition"))
}

// TestWhoOwnsAnActivitysWaits (SRD-090.B FR-1): the executor answers who
// subscribes, and a driver never tests the node.
//
// A leaf and a composite instance own their own wait and answer nil, leaving
// armWaiters' per-trigger rule exactly as it was — which is what NFR-1 turns
// on. Both decorators answer themselves: one subscriber per iterated
// activity, held across its passes.
func TestWhoOwnsAnActivitysWaits(t *testing.T) {
	_, _, node, host := decoratorFixture(t)
	step := &stepInfo{node: node}

	require.Nil(t, newNodeExec(host, step, 0).subscriber(),
		"a leaf execution is its own subscriber")
	require.Nil(t, newPlainScopeExec(host, step).subscriber(),
		"a composite registers nothing — its body's tracks own their waits")

	iter := newIterDecorator(host, step, nil, false)
	require.Equal(t, activitySubscriber(iter), iter.subscriber(),
		"an iterated activity subscribes as itself")

	loop := newLoopDecorator(host, step, nil, false)
	require.Equal(t, activitySubscriber(loop), loop.subscriber())
}

// TestTheExecutorIsResolvedOncePerStep (SRD-090.B FR-1): one object from
// arrival until the step ends, and a NEW one when the token moves.
//
// Both halves are load-bearing. Reusing it within a step is what lets arming
// and execution address the same subscription set — two objects would carry
// one identity, and the set would live on whichever was not dispatching.
// Rebuilding on a move is what the Ad-Hoc suites caught when the first
// version of this cache was keyed to nothing: an advancing track was handed
// the previous node's executor and re-ran it.
func TestTheExecutorIsResolvedOncePerStep(t *testing.T) {
	_, _, node, host := decoratorFixture(t)

	first := host.resolveExec(&stepInfo{node: node})
	require.Same(t, first, host.resolveExec(&stepInfo{node: node}),
		"the same step resolves to the same executor")

	other, err := activities.NewSubProcess("elsewhere")
	require.NoError(t, err)

	moved := host.resolveExec(&stepInfo{node: other})
	require.NotSame(t, first, moved,
		"a token that moved gets its NEW node's executor, never the old one")
}

// TestTheHoldOutlivesEveryIterationButTheLast (SRD-090.B FR-2, M4): the engine
// hold belongs to the ACTIVITY, so one instance finishing must not withdraw
// what its siblings are waiting on.
//
// A hold is keyed (instanceID, trackID) and `ReleaseWaits` withdraws EVERY
// hold taken for a track — there is no room in that key for an ordinal. With
// several instances of one activity waiting against one host track, releasing
// on the first delivery would leave the rest waiting with nothing able to
// wake a released instance: the sibling-teardown failure ADR-006, §2.9.5
// names, one layer below the hub, where the subscription bookkeeping does not
// reach.
//
// anyWaiting is what the release consults, so this pins the predicate rather
// than the plumbing that reads it.
func TestTheHoldOutlivesEveryIterationButTheLast(t *testing.T) {
	es := newEventSubs("inst", "node")
	def := sigDefN(t, "sig")

	require.False(t, es.anyWaiting(),
		"an activity that has not parked holds nothing")

	for _, ord := range []int{0, 1, 2} {
		es.awaiting(def, ord)
	}

	require.True(t, es.anyWaiting())

	es.stopped(def, 0)
	require.True(t, es.anyWaiting(),
		"instance 0 delivered — its siblings still need the hold")

	es.stopped(def, 1)
	require.True(t, es.anyWaiting())

	es.stopped(def, 2)
	require.False(t, es.anyWaiting(),
		"the last instance out releases the activity's hold")
}

// TestTheHoldSpansDefinitions: an activity waiting on two definitions holds
// until BOTH are done, because ReleaseWaits does not name one.
func TestTheHoldSpansDefinitions(t *testing.T) {
	es := newEventSubs("inst", "node")
	a, b := sigDefN(t, "sig-a"), sigDefN(t, "sig-b")

	es.awaiting(a, 0)
	es.awaiting(b, 0)

	require.True(t, es.stopped(a, 0), "a's own subscription is done")
	require.True(t, es.anyWaiting(),
		"but the activity still waits on b, and one ReleaseWaits would take "+
			"both")

	require.True(t, es.stopped(b, 0))
	require.False(t, es.anyWaiting())
}

// TestADeliveryNamesTheInstanceItIsFor (ADR-025, §2.15a): a delivery carries
// the ordinal it belongs to, and waits in the DECORATOR's queue until the
// decorator applies it.
//
// One queue for the activity rather than a channel per instance, because the
// decorator is what executes them — the instances are state it owns, not
// goroutines with mailboxes of their own. What an arriving delivery needs is
// an ordinal and a place to wait its turn.
func TestADeliveryNamesTheInstanceItIsFor(t *testing.T) {
	es := newEventSubs("inst", "node")
	def := sigDefN(t, "sig")

	require.False(t, es.deliverTo(0, def),
		"an instance that is not waiting takes no delivery")

	es.awaiting(def, 0)
	es.awaiting(def, 1)

	require.True(t, es.deliverTo(1, def))

	held := es.takeDeliveries()
	require.Len(t, held, 1)
	require.Equal(t, 1, held[0].ord, "instance 1's, and nobody else's")
	require.Same(t, def, held[0].def)

	require.Empty(t, es.takeDeliveries(),
		"taken once — the decorator that took it is applying it")

	es.stopped(def, 1)
	require.False(t, es.deliverTo(1, def),
		"a delivery to an instance that stopped waiting is dropped, not an "+
			"error — a losing arm, or a sibling that completed in flight")
}

// TestAnInstanceStaysDeliverableWhileItWaitsOnAnyDefinition: an instance
// parked on two definitions takes deliveries until it has stopped waiting on
// both — an Event-Based Gateway races its arms this way.
func TestAnInstanceStaysDeliverableWhileItWaitsOnAnyDefinition(t *testing.T) {
	es := newEventSubs("inst", "node")
	a, b := sigDefN(t, "sig-a"), sigDefN(t, "sig-b")

	es.awaiting(a, 0)
	es.awaiting(b, 0)

	es.stopped(a, 0)
	require.True(t, es.deliverTo(0, b), "still parked on b")

	es.stopped(b, 0)
	require.False(t, es.deliverTo(0, b), "and now on nothing")
}

// TestTheLoopNeverStallsOnADecorator: the LOOP is the sender, so queuing a
// delivery must never block on the activity's goroutine — however far behind
// the decorator is.
//
// Nothing is dropped for want of room either. A dropped completion is work
// somebody performed that the engine then waits forever for, which is the
// failure the per-instance channels kept producing at their edges.
func TestTheLoopNeverStallsOnADecorator(t *testing.T) {
	es := newEventSubs("inst", "node")
	def := sigDefN(t, "sig")

	es.awaiting(def, 0)

	const many = eventBufferDepth + 2

	for range many {
		require.True(t, es.deliverTo(0, def),
			"the queue takes it and the loop moves on")
	}

	require.Len(t, es.takeDeliveries(), many,
		"every one is there for the decorator to apply")
}

// TestTheDecoratorsDoorbellEmitsToTheLoop (ADR-006, §2.9.5): ProcessEvent runs
// on the HUB's goroutine and delivers nothing itself — it hands the
// occurrence to the loop, which owns routing. Same contract
// track.ProcessEvent already has, which is the point: the decorator
// substitutes into a chain that exists.
func TestTheDecoratorsDoorbellEmitsToTheLoop(t *testing.T) {
	_, _, node, host := decoratorFixture(t)
	step := &stepInfo{node: node}
	def := sigDefN(t, "sig")

	for name, proc := range map[string]eventproc.EventProcessor{
		"multi-instance": newIterDecorator(host, step, nil, false),
		"standard loop":  newLoopDecorator(host, step, nil, false),
	} {
		t.Run(name, func(t *testing.T) {
			got := make(chan trackEvent, 1)

			go func() { got <- <-host.instance.events }()

			require.NoError(t, proc.ProcessEvent(t.Context(), def))

			ev := <-got
			require.Equal(t, evDeliver, ev.kind)
			require.Same(t, def, ev.eDef)
			require.Nil(t, ev.track,
				"the loop finds the iteration, which may be another decorator's")
		})
	}
}

// fakeIterProc is a stand-in decorator: it records what the loop hands it.
type fakeIterProc struct {
	delivered []int
	refuses   bool
}

func (f *fakeIterProc) deliverTo(ord int, _ flow.EventDefinition) bool {
	if f.refuses {
		return false
	}

	f.delivered = append(f.delivered, ord)

	return true
}

// waitingOn returns the ordinals parked on a definition, ascending.
func (es *eventSubs) waitingOn(defID string) []int {
	es.mu.Lock()
	defer es.mu.Unlock()

	s, ok := es.subs[defID]
	if !ok {
		return nil
	}

	return append([]int(nil), s.waiting...)
}

// TestAMessageGoesToOneIteration (SRD-090.B FR-3, FIX-063 T-8): the loop hands a message
// to the one iteration it is for, ends the wait of this iteration, and leaves the track
// parked while another waits.
func TestAMessageGoesToOneIteration(t *testing.T) {
	_, tr, ls := userTaskArmed(t)
	def := sigDefN(t, "sig")
	proc := &fakeIterProc{}

	ls.dispatchMessage(t.Context(), def)
	require.Contains(t, ls.waiting, tr.ID(), "a message that nobody awaits changes nothing")

	ls.msgIdx[def.ID()] = []msgSub{{track: tr, iterProc: proc, ord: 1}}

	ls.dispatchMessage(t.Context(), def)
	require.Equal(t, []int{1}, proc.delivered)
	require.NotContains(t, ls.waiting, tr.ID(), "nobody waits any more")
	require.Empty(t, ls.msgIdx)

	// a second decorator of the node brings the same message
	ls.waiting[tr.ID()] = struct{}{}
	ls.msgIdx[def.ID()] = []msgSub{
		{track: tr, iterProc: proc, ord: 2}, {track: tr, iterProc: proc, ord: 4},
	}
	ls.served[def.ID()] = def

	ls.dispatchMessage(t.Context(), def)
	require.Equal(t, []int{1}, proc.delivered, "one message serves one iteration")

	ls.deliverToIteration(ls.msgIdx[def.ID()][0], def.ID(), def)
	require.Equal(t, []int{1, 2}, proc.delivered)
	require.Contains(t, ls.waiting, tr.ID(), "the other iteration still waits")
	require.Len(t, ls.msgIdx[def.ID()], 1)
}

// FIX-077 T-13: the iteration has stopped waiting, and the loop doesn't know it yet. Its
// message isn't taken.
func TestAMessageForAnIterationThatIsOver(t *testing.T) {
	_, tr, ls := userTaskArmed(t)
	def := firedConfirm(t, "d", "m")
	ls.msgIdx[def.ID()] = []msgSub{
		{track: tr, iterProc: &fakeIterProc{refuses: true}, ord: 1}}

	require.False(t, ls.dispatchMessage(t.Context(), def))
	require.NotContains(t, ls.served, def.ID())
}

// TestTheOrdinalComesFromTheExecutor (SRD-090.B FR-2): the ordinal a waiter
// is recorded under is asked of the executor, which is the only thing that
// knows — a decorator's live instance reports its own, and a plain activity
// is instance zero of one.
func TestTheOrdinalComesFromTheExecutor(t *testing.T) {
	_, _, node, host := decoratorFixture(t)
	step := &stepInfo{node: node}

	require.Zero(t, host.execOrdinal(),
		"a track between steps executes nothing, so it reports zero")

	host.exec.Store(&execHandle{e: newNodeExec(host, step, 3), node: node})
	require.Equal(t, 3, host.execOrdinal())
}

// decoratedWaiter puts a track at a ReceiveTask under a sequential
// Multi-Instance, with the decorator installed as its executor — the state a
// pass is in when it arms, parks and withdraws.
func decoratedWaiter(
	t *testing.T, ord int,
) (*Instance, *track, *iterDecorator, flow.EventDefinition) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(activities.WithSequential(),
		activities.WithCardinality(cardExpr(t, 2)))
	require.NoError(t, err)

	recv, err := activities.NewReceiveTask("await",
		bpmncommon.MustMessage("confirm", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("arm-confirm"))),
		activities.WithoutParams(), activities.WithLoop(mi))
	require.NoError(t, err)

	p, err := process.New("arm-proc")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, recv, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, recv)
	link(t, recv, end)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	inst, err := New(s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil)
	require.NoError(t, err)
	inst.tracks = map[string]*track{}

	node := findNode(t, inst.s, "await")

	tr, err := newTrack(node, inst, nil)
	require.NoError(t, err)

	d := newIterDecorator(tr, &stepInfo{node: node}, multiInstanceOf(node), false)
	d.live.Store(&execHandle{e: newNodeExec(tr, &stepInfo{node: node}, ord)})
	tr.exec.Store(&execHandle{e: d, node: node})

	return inst, tr, d, node.(flow.EventNode).Definitions()[0]
}

// TestArmingRegistersTheDecoratorOncePerActivity (SRD-090.B FR-1/FR-2): the
// first instance to wait registers the DECORATOR with the hub; a sibling
// joins the subscription that already exists and registers nothing.
func TestArmingRegistersTheDecoratorOncePerActivity(t *testing.T) {
	_, tr, d, def := decoratedWaiter(t, 0)

	en, ok := tr.currentStep().node.(flow.EventNode)
	require.True(t, ok)

	require.NoError(t, tr.armWaiters(nil, en, en.Definitions()))
	require.Equal(t, []int{0}, d.waitingOn(def.ID()),
		"the pass that armed is recorded under its own ordinal")
	require.True(t, d.anyWaiting(),
		"and the activity's engine hold is due")

	// a second instance of the SAME activity arms while the first waits.
	d.live.Store(&execHandle{
		e: newNodeExec(tr, &stepInfo{node: tr.currentStep().node}, 1),
	})

	require.NoError(t, tr.armWaiters(nil, en, en.Definitions()))
	require.Equal(t, []int{0, 1}, d.waitingOn(def.ID()),
		"the sibling joins — one subscription, two waiters")
}

// TestAPassTakesItsDeliveryFromTheDecorator (ADR-025, §2.15a): a pass of an
// iterated activity takes the delivery the DECORATOR routed to it.
//
// A sequential activity runs ONE pass at a time, so that pass is parked on the
// track's own channel and the decorator routes there. A parallel fan-out is
// the shape that cannot: N instances share one node, so their deliveries are
// queued and applied serially instead (TestADeliveryNamesTheInstanceItIsFor).
func TestAPassTakesItsDeliveryFromTheDecorator(t *testing.T) {
	_, tr, d, def := decoratedWaiter(t, 1)

	en, ok := tr.currentStep().node.(flow.EventNode)
	require.True(t, ok)
	require.NoError(t, tr.armWaiters(nil, en, en.Definitions()))

	tr.updateState(TrackWaitForEvent)

	done := make(chan error, 1)

	go func() {
		_, err := tr.parkForDelivery(t.Context(), tr.currentStep(), nil)
		done <- err
	}()

	require.Eventually(t, func() bool { return d.deliverTo(1, def) },
		2*time.Second, 5*time.Millisecond)

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("the pass never took the delivery the decorator routed to it")
	}

	require.Empty(t, tr.evtCh, "and it was consumed, not left sitting there")
}

// TestTheWithdrawalNamesTheOrdinal (SRD-090.B FR-2): a pass finishing
// withdraws ITS wait; the activity's subscription and hold go only when the
// last instance stops.
func TestTheWithdrawalNamesTheOrdinal(t *testing.T) {
	_, tr, d, def := decoratedWaiter(t, 0)

	en, ok := tr.currentStep().node.(flow.EventNode)
	require.True(t, ok)

	require.NoError(t, tr.armWaiters(nil, en, en.Definitions()))

	d.live.Store(&execHandle{
		e: newNodeExec(tr, &stepInfo{node: tr.currentStep().node}, 1),
	})
	require.NoError(t, tr.armWaiters(nil, en, en.Definitions()))

	// instance 1 delivers and withdraws.
	require.NoError(t, tr.unregisterEvent(nil, en))
	require.Equal(t, []int{0}, d.waitingOn(def.ID()),
		"instance 0 still waits — its wait is not 1's to withdraw")
	require.True(t, d.anyWaiting())

	tr.releaseHolds()
	require.True(t, d.anyWaiting(),
		"and the engine hold stands while it does")

	// instance 0 follows.
	d.live.Store(&execHandle{
		e: newNodeExec(tr, &stepInfo{node: tr.currentStep().node}, 0),
	})
	require.NoError(t, tr.unregisterEvent(nil, en))
	require.False(t, d.anyWaiting(),
		"the last one out releases the activity's subscription and hold")
}
