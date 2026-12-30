package instance

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// A scope in which nothing is left but tokens at joins (ADR-005, §2.4.1; FIX-092).

func (r *obsRecorder) stalled() []observability.Fact {
	return r.scopes(observability.PhaseStalled)
}

// scopes returns the facts of one phase of a scope.
func (r *obsRecorder) scopes(phase observability.Phase) []observability.Fact {
	r.mu.Lock()
	defer r.mu.Unlock()

	var ff []observability.Fact

	for _, f := range r.events {
		if f.Kind == observability.KindScope && f.Phase == phase {
			ff = append(ff, f)
		}
	}

	return ff
}

// without is the detail that names for each join its flow from one node: the arguments are
// the ids of the joins, each with the name of that node.
func without(t *testing.T, inst *Instance, pairs ...string) string {
	t.Helper()

	m := map[string][]string{}

	for i := 0; i < len(pairs); i += 2 {
		n, ok := inst.nodeByID(pairs[i])
		require.True(t, ok)

		for _, f := range n.Incoming() {
			if f.Source().Node().Name() == pairs[i+1] {
				m[pairs[i]] = append(m[pairs[i]], f.ID())
			}
		}

		require.Len(t, m[pairs[i]], 1)
	}

	raw, err := json.Marshal(m)
	require.NoError(t, err)

	return string(raw)
}

// requireStill checks that the scope is reported, that this is the n-th report of the
// instance and the last one, and that the instance waits without an error.
func requireStill(
	t *testing.T, inst *Instance, facts *obsRecorder, path, joins string, n int,
) {
	t.Helper()
	eventually(t, "the standstill is reported",
		func() bool { return len(facts.stalled()) >= n })
	time.Sleep(20 * time.Millisecond) // for one report too many

	ff := facts.stalled()
	require.Len(t, ff, n)
	require.Equal(t, path, ff[n-1].Details[observability.AttrScopePath])
	require.JSONEq(t, joins, ff[n-1].Details[observability.AttrWaitingJoins])
	require.Equal(t, Active, inst.State())
	require.NoError(t, inst.LastErr())
	require.Zero(t, inst.OpenIncidents())
	require.NotEmpty(t, inst.GetTokens())
}

// leaving is a Sub-Process in which b leaves before the join, once it is released.
func leaving(
	t *testing.T, b, after *heldCalls, leaves data.FormalExpression,
	name string,
) *activities.SubProcess {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	sub, err := activities.NewSubProcess(name, foundation.WithID(name))
	require.NoError(t, err)
	addLeft(t, sub, b.task(t, "b"), endEvent(t, "away"), after, leaves)

	return sub
}

// FIX-092 T-2: a Complex join whose rule can't be satisfied any more waits.
func TestAComplexJoinThatCannotFire(t *testing.T) {
	never := gateways.WithGuard(always(false))

	for name, tc := range map[string]struct {
		opts    []gateways.TripleOption
		count   int
		leaves  bool
		missing string
	}{
		"the count": {nil, 2, true, `{"join":["f-b"]}`},
		"the required flow": {
			[]gateways.TripleOption{gateways.WithRequired("f-b")}, 1, true,
			`{"join":["f-b"]}`},
		"the guard": {[]gateways.TripleOption{never}, 2, false, `{"join":[]}`},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			tr, err := gateways.NewTriple(tc.count, tc.opts...)
			require.NoError(t, err)
			join, err := gateways.NewComplexGateway(gateways.WithActivation(tr),
				gateways.WithDirection(gateways.Converging), foundation.WithID("join"))
			require.NoError(t, err)

			after, p := holdCalls(), newProcess(t)
			addLeftAt(t, p, join, holdCalls().task(t, "b"), endEvent(t, "away"), after,
				always(tc.leaves))

			inst, cp := startJoins(t, p)
			requireStill(t, inst, &cp.facts, "/joins", tc.missing, 1)
			require.Zero(t, after.calls.Load())
		})
	}
}

// FIX-092 T-3: joins of every kind wait for each other, or behind each other.
func TestJoinsThatWaitForEachOther(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	joinWith := func(kind, id string) flow.Element {
		var (
			j   flow.Element
			err error
		)

		switch kind {
		case "inclusive":
			j, err = gateways.NewInclusiveGateway(foundation.WithID(id),
				gateways.WithDirection(gateways.Converging))
		default:
			j, err = gateways.NewComplexGateway(foundation.WithID(id),
				gateways.WithActivationThreshold(2),
				gateways.WithDirection(gateways.Converging))
		}

		require.NoError(t, err)

		return j
	}

	for _, kind := range []string{"inclusive", "complex"} {
		t.Run(kind, func(t *testing.T) {
			split, j1, j2 := fork(t), joinWith(kind, "j1"), joinWith(kind, "j2")
			x, y := holdCalls().task(t, "x"), holdCalls().task(t, "y")

			inst, cp := startJoins(t, joinProcess(t,
				[2]flow.Element{startEvent(t, "s"), split},
				[2]flow.Element{split, j1}, [2]flow.Element{split, j2},
				[2]flow.Element{j1, x}, [2]flow.Element{j2, y},
				[2]flow.Element{x, j2}, [2]flow.Element{y, j1}))
			requireStill(t, inst, &cp.facts, "/joins", without(t, inst, "j1", "y", "j2", "x"), 1)
		})

		t.Run(kind+" behind a Parallel join", func(t *testing.T) {
			split, first, second := fork(t), newJoin(t, "parallel"), joinWith(kind, "j2")
			xor, away, x := xorGate(t), endEvent(t, "away"), holdCalls().task(t, "x")
			p := joinProcess(t,
				[2]flow.Element{startEvent(t, "s"), split},
				[2]flow.Element{split, first}, [2]flow.Element{split, second},
				[2]flow.Element{split, xor}, [2]flow.Element{first, x}, [2]flow.Element{x, second},
				[2]flow.Element{second, endEvent(t, "e")})
			require.NoError(t, p.Add(away))
			linkIf(t, xor, away, always(true))

			_, err := flow.Link(xor.(flow.SequenceSource), first.(flow.SequenceTarget),
				foundation.WithID("f-x"), flow.WithCondition(always(false)))
			require.NoError(t, err)

			inst, cp := startJoins(t, p)
			requireStill(t, inst, &cp.facts, "/joins",
				strings.Replace(without(t, inst, "j2", "x"), "{", `{"join":["f-x"],`, 1), 1)
		})
	}
}

// FIX-092 T-4 and T-13: an instance at a standstill ends with no token when it is canceled
// from outside.
func TestTheEndOfAStandstill(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p := newProcess(t)
	addLeft(t, p, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(), always(true))

	inst, _, store, stop := recorded(t, p)
	waitsAtJoin(t, inst)
	time.Sleep(20 * time.Millisecond)
	require.Equal(t, Active, inst.State())
	stop()

	require.Equal(t, Terminated, ended(t, inst))
	require.Empty(t, inst.GetTokens())

	docs := store.saved()
	require.Empty(t, docs[len(docs)-1].Tracks)
}

// FIX-092 T-5: the events of the Sub-Process still end the wait after the report.
func TestAStandstillEndsByAnEvent(t *testing.T) {
	t.Run("a boundary event", func(t *testing.T) {
		aside := holdCalls()
		sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
		be, tAside := signalBoundary(t, sub), aside.task(t, "aside")

		inst, cp := startJoins(t, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), sub},
			[2]flow.Element{sub, endEvent(t, "pe")},
			[2]flow.Element{be, tAside}, [2]flow.Element{tAside, endEvent(t, "ae")}))
		requireStill(t, inst, &cp.facts, "/joins/"+scopeSegment(sub), `{"join":["f-b"]}`, 1)

		f := cp.facts.stalled()[0]
		require.Equal(t, "body", f.NodeID)
		require.NotContains(t, f.Details, observability.AttrLoopCounter)

		overtake(t, cp)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 1, aside.calls.Load())
	})

	t.Run("an interrupting Event Sub-Process", func(t *testing.T) {
		handled := holdCalls()
		sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
		require.NoError(t, sub.Add(handlerOf(t, handled)))

		inst, cp := startJoins(t, inProcess(t, sub))
		requireStill(t, inst, &cp.facts, "/joins/"+scopeSegment(sub), `{"join":["f-b"]}`, 1)
		fire(t, cp, 1)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 1, handled.calls.Load())
	})

	t.Run("a completion condition", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		b, behind := holdCalls(1), holdCalls()
		sub, err := activities.NewSubProcess("body", foundation.WithID("body"),
			parallelMI(t, 2, activities.WithCompletionCondition(always(true))))
		require.NoError(t, err)
		// the first to come leaves, and the held one goes to the join
		var turn atomic.Int32

		held := b.task(t, "b")
		addLeft(t, sub, held, endEvent(t, "away"), holdCalls(),
			joinCond(func(context.Context, data.Source) bool { return turn.Add(1) == 1 }))

		tBehind := behind.task(t, "behind")
		inst, cp := startJoins(t, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), sub}, [2]flow.Element{sub, tBehind},
			[2]flow.Element{tBehind, endEvent(t, "pe")}))
		eventually(t, "one iteration stands still",
			func() bool { return len(cp.facts.stalled()) == 1 })
		require.Contains(t, cp.facts.stalled()[0].Details, observability.AttrLoopCounter)

		b.release(1)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 1, behind.calls.Load())
		require.Len(t, cp.facts.stalled(), 1)
	})
}

// handlerOf is an Event Sub-Process with one step.
func handlerOf(t *testing.T, h *heldCalls, opts ...bool) *activities.SubProcess {
	t.Helper()

	build := func(es *activities.SubProcess, start flow.Element) {
		th := h.task(t, "handle")
		wire(t, es, [2]flow.Element{start, th}, [2]flow.Element{th, endEvent(t, "h-end")})
	}

	if len(opts) > 0 {
		return joinHandler(t, build, events.WithNonInterrupting())
	}

	return joinHandler(t, build)
}

// FIX-092 T-7: a non-interrupting handler runs beside the waiting token. The scope moves
// again, and it stands still once more behind it.
func TestAHandlerBesideAStandstill(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	handled, p := holdCalls(1), newProcess(t)
	addLeft(t, p, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(), always(true))
	require.NoError(t, p.Add(handlerOf(t, handled, true)))

	inst, cp := startJoins(t, p)
	requireStill(t, inst, &cp.facts, "/joins", `{"join":["f-b"]}`, 1)
	fire(t, cp, 1)
	eventually(t, "the handler runs", func() bool { return handled.calls.Load() == 1 })
	requireStill(t, inst, &cp.facts, "/joins", `{"join":["f-b"]}`, 1)
	handled.release(1)
	requireStill(t, inst, &cp.facts, "/joins", `{"join":["f-b"]}`, 2)
	require.Empty(t, cp.facts.deadlocked(), "the signal may come again")
}

// FIX-092 T-8 and T-11: work beside the waiting token holds the report back.
func TestNoStandstillBesideWork(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	t.Run("a step", func(t *testing.T) {
		b, p := holdCalls(1), newProcess(t)
		addLeft(t, p, b.task(t, "b"), endEvent(t, "away"), holdCalls(), always(true))
		inst, cp := startJoins(t, p)
		waitsAtJoin(t, inst)
		time.Sleep(20 * time.Millisecond)
		require.Empty(t, cp.facts.stalled())
		b.release(1)
		requireStill(t, inst, &cp.facts, "/joins", `{"join":["f-b"]}`, 1)
	})

	t.Run("a child scope", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		inner, err := activities.NewSubProcess("inner")
		require.NoError(t, err)

		held := holdCalls(1)
		step := held.task(t, "step")
		wire(t, inner, [2]flow.Element{startEvent(t, "is"), step},
			[2]flow.Element{step, endEvent(t, "ie")})

		p := newProcess(t)
		addLeft(t, p, inner, endEvent(t, "away"), holdCalls(), always(true))
		inst, cp := startJoins(t, p)
		waitsAtJoin(t, inst)
		eventually(t, "the child scope runs", func() bool { return held.calls.Load() == 1 })
		require.Empty(t, cp.facts.stalled())
		held.release(1)
		requireStill(t, inst, &cp.facts, "/joins", `{"join":["f-b"]}`, 1)
	})

	t.Run("an incident", func(t *testing.T) {
		var ok atomic.Bool

		p := newProcess(t)
		addLeft(t, p, failsUntil(t, "b", &ok, errors.New("boom")),
			endEvent(t, "away"), holdCalls(), always(true))
		inst, cp := startJoins(t, p)
		id := openIncident(t, inst)
		waitsAtJoin(t, inst)
		operate(t, inst, IncidentDrop, id)
		time.Sleep(20 * time.Millisecond)
		require.Empty(t, cp.facts.stalled())
	})

	t.Run("a standstill in a Sub-Process beside a step", func(t *testing.T) {
		held := holdCalls(1)
		sub, split := leaving(t, holdCalls(), holdCalls(), always(true), "body"), fork(t)
		step := held.task(t, "step")

		inst, cp := startJoins(t, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), split},
			[2]flow.Element{split, sub}, [2]flow.Element{split, step},
			[2]flow.Element{sub, endEvent(t, "pe")}, [2]flow.Element{step, endEvent(t, "se")}))
		requireStill(t, inst, &cp.facts, "/joins/"+scopeSegment(sub), `{"join":["f-b"]}`, 1)
		held.release(1)
		requireStill(t, inst, &cp.facts, "/joins/"+scopeSegment(sub), `{"join":["f-b"]}`, 1)
	})
}

// FIX-092 T-6: a Transaction is canceled while a Sub-Process in it has a token at a join.
func TestACanceledTransactionWithATokenAtAJoin(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var canceled atomic.Int32

	ced, err := events.NewCancelEventDefinition()
	require.NoError(t, err)

	x, b := holdCalls(1), holdCalls(1)
	inner := leaving(t, b, holdCalls(), always(true), "inner")
	txn, err := activities.NewSubProcess("txn", activities.WithTransaction())
	require.NoError(t, err)

	split, tx := fork(t), x.task(t, "x")
	wire(t, txn,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, inner}, [2]flow.Element{split, tx},
		[2]flow.Element{inner, endEvent(t, "e")},
		[2]flow.Element{tx, endEvent(t, "cancel", events.WithCancelTrigger(ced))})

	cb, exit := addCancelBoundary(t, txn, &canceled)
	p := joinProcess(t,
		[2]flow.Element{startEvent(t, "ps"), txn}, [2]flow.Element{txn, endEvent(t, "pe")},
		[2]flow.Element{exit, endEvent(t, "ce")})
	require.NoError(t, p.Add(cb))
	linkAll(t, [2]flow.Element{cb, exit})

	inst, cp := startJoins(t, p)
	waitsAtJoin(t, inst)
	x.release(1)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, canceled.Load())
	require.Empty(t, cp.facts.stalled())
}

// FIX-092 T-10: after a crash the instance stands still again and reports it again.
func TestAStandstillAfterARestart(t *testing.T) {
	for _, nested := range []bool{false, true} {
		require.NoError(t, data.CreateDefaultStates())

		a, p, path := holdCalls(), newProcess(t), "/joins"
		b := holdCalls()

		if nested {
			sub := leaving(t, b, a, always(true), "body")
			wire(t, p, [2]flow.Element{startEvent(t, "ps"), sub},
				[2]flow.Element{sub, endEvent(t, "pe")})

			path += "/" + scopeSegment(sub)
		} else {
			addLeft(t, p, b.task(t, "b"), endEvent(t, "away"), a, always(true))
		}

		inst, s, store, _ := recorded(t, p)
		waitsAtJoin(t, inst)

		tokens := 1
		if nested {
			tokens = 2 // with the host
		}

		var last int

		eventually(t, "the last record is written", func() bool {
			docs := store.saved()
			if len(docs) == 0 {
				return false
			}

			last = len(docs) - 1

			return recordedAt(docs[last], "join") == 1 &&
				len(docs[last].Tracks) == tokens
		})

		restored, facts := observedRestart(t, store.saved()[last], s)
		requireStill(t, restored, facts, path, `{"join":["f-b"]}`, 1)
		require.EqualValues(t, 1, b.calls.Load())
		require.Zero(t, a.calls.Load())
	}
}

// FIX-092 T-1: a compensation handler and an Ad-Hoc Sub-Process stand still too.
func TestAStandstillOfASpecialScope(t *testing.T) {
	t.Run("a compensation handler", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		undo, err := activities.NewSubProcess("undo", activities.WithCompensation())
		require.NoError(t, err)
		addLeft(t, undo, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(),
			always(true))

		work, behind := holdCalls().task(t, "work"), holdCalls()
		throw, tBehind := compThrow(t, "throw", work, true), behind.task(t, "behind")
		p := joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), work}, [2]flow.Element{work, throw},
			[2]flow.Element{throw, tBehind}, [2]flow.Element{tBehind, endEvent(t, "pe")})

		for _, e := range guardWith(t, work, undo) {
			require.NoError(t, p.Add(e))
		}

		inst, cp := startJoins(t, p)
		eventually(t, "the handler stands still",
			func() bool { return len(cp.facts.stalled()) == 1 })
		requireStill(t, inst, &cp.facts, cp.facts.stalled()[0].Details[observability.AttrScopePath],
			`{"join":["f-b"]}`, 1)
		require.Zero(t, behind.calls.Load(), "the thrower waits")
	})

	t.Run("an Ad-Hoc Sub-Process", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		after, behind := holdCalls(), holdCalls()
		sub := leaving(t, holdCalls(), after, always(true), "inner")
		box, err := activities.NewSubProcess("box",
			activities.WithAdHoc(&scriptedRouter{turns: [][]string{{"inner"}}}))
		require.NoError(t, err)
		require.NoError(t, box.Add(sub))

		tBehind := behind.task(t, "behind")
		inst, cp := startJoins(t, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), box}, [2]flow.Element{box, tBehind},
			[2]flow.Element{tBehind, endEvent(t, "pe")}))
		requireStill(t, inst, &cp.facts,
			"/joins/"+scopeSegment(box)+"/"+scopeSegment(sub), `{"join":["f-b"]}`, 1)
		require.Zero(t, after.calls.Load())
		require.Zero(t, behind.calls.Load())
	})
}

// FIX-092 T-9: with a store the instance leaves memory while the incident is open, and
// also with the token at the join. The retry after a restart shows whether it stands still.
func TestAnIncidentBesideAWaitingTokenAfterARestart(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var ok atomic.Bool

	after, p := holdCalls(), newProcess(t)
	addLeft(t, p, failsUntil(t, "b", &ok, errors.New("boom")),
		endEvent(t, "away"), after, always(true))

	inst, s, store, _ := recorded(t, p)
	id := openIncident(t, inst)

	left := func(inst *Instance) {
		select {
		case <-inst.loopDone:
		case <-time.After(joinWait):
			t.Fatal("the instance stays in memory")
		}
	}

	left(inst)

	docs := store.saved()
	doc := docs[len(docs)-1]
	require.Equal(t, 1, recordedAt(doc, "join"))

	again, facts := observedRestart(t, doc, s,
		WithCheckpointing("engine-A", "engine-A", time.Minute))
	left(again)
	require.Empty(t, facts.stalled())

	ok.Store(true)

	resp := make(chan error, 1)
	restored, facts := observedRestart(t, doc, s, WithPendingIncidentOp(IncidentRetry, id, resp))
	require.NoError(t, received(t, resp))
	requireStill(t, restored, facts, "/joins", `{"join":["f-b"]}`, 1)
	require.Zero(t, after.calls.Load())
}
