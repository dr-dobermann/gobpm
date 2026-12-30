package instance

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// An instance that no event can move any more (ADR-005, §2.4.1; FIX-092).

func (r *obsRecorder) deadlocked() []observability.Fact {
	return r.scopes(observability.PhaseDeadlocked)
}

// endsDeadlocks is an engine whose policy ends an instance in a deadlock.
type endsDeadlocks struct{ renv.EngineRuntime }

func (endsDeadlocks) TerminatesOnDeadlock() bool { return true }

// lacksB is the text about the join of addLeft in the scope.
func lacksB(scope string) string {
	return `join "join" in scope "` + scope + `" has no token of the flow "f-b"`
}

// errorDef is the definition of an error with a code.
func errorDef(t *testing.T, code string) flow.EventDefinition {
	t.Helper()

	e, err := bpmncommon.NewError(code, code, nil)
	require.NoError(t, err)
	def, err := events.NewErrorEventDefinition(e)
	require.NoError(t, err)

	return def
}

// before is a process: start → node → a step → end.
func before(t *testing.T, node flow.Element, behind *heldCalls) *process.Process {
	t.Helper()

	step := behind.task(t, "behind")

	return joinProcess(t,
		[2]flow.Element{startEvent(t, "ps"), node}, [2]flow.Element{node, step},
		[2]flow.Element{step, endEvent(t, "pe")})
}

// deadlocks are the processes that come to a deadlock, with the text of the error.
func deadlocks(t *testing.T) map[string]func(t *testing.T) (*process.Process, string) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	return map[string]func(t *testing.T) (*process.Process, string){
		"in the root": func(t *testing.T) (*process.Process, string) {
			p := newProcess(t)
			addLeft(t, p, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(),
				always(true))

			return p, lacksB("/joins")
		},
		"in a Sub-Process": func(t *testing.T) (*process.Process, string) {
			sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")

			return before(t, sub, holdCalls()), lacksB("/joins/" + scopeSegment(sub))
		},
		"behind a boundary that waits only for an error": func(
			t *testing.T,
		) (*process.Process, string) {
			sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
			p := before(t, sub, holdCalls())
			be, err := events.NewBoundaryEvent("caught", sub, errorDef(t, "E1"), true)
			require.NoError(t, err)
			require.NoError(t, p.Add(be))
			end := endEvent(t, "caught-end")
			require.NoError(t, p.Add(end))
			linkAll(t, [2]flow.Element{be, end})

			return p, lacksB("/joins/" + scopeSegment(sub))
		},
		"in an Ad-Hoc Sub-Process": func(t *testing.T) (*process.Process, string) {
			sub := leaving(t, holdCalls(), holdCalls(), always(true), "inner")
			box, err := activities.NewSubProcess("box",
				activities.WithAdHoc(&scriptedRouter{turns: [][]string{{"inner"}}}))
			require.NoError(t, err)
			require.NoError(t, box.Add(sub))

			return before(t, box, holdCalls()),
				lacksB("/joins/" + scopeSegment(box) + "/" + scopeSegment(sub))
		},
		"in a compensation handler": func(t *testing.T) (*process.Process, string) {
			undo, err := activities.NewSubProcess("undo", activities.WithCompensation())
			require.NoError(t, err)
			addLeft(t, undo, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(),
				always(true))

			work := holdCalls().task(t, "work")
			throw := compThrow(t, "throw", work, true)
			p := joinProcess(t,
				[2]flow.Element{startEvent(t, "ps"), work}, [2]flow.Element{work, throw},
				[2]flow.Element{throw, endEvent(t, "pe")})

			for _, e := range guardWith(t, work, undo) {
				require.NoError(t, p.Add(e))
			}

			return p, `has no token of the flow "f-b"`
		},
		"in every iteration": func(t *testing.T) (*process.Process, string) {
			sub, err := activities.NewSubProcess("body", foundation.WithID("body"),
				parallelMI(t, 3))
			require.NoError(t, err)
			addLeft(t, sub, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(),
				always(true))

			return before(t, sub, holdCalls()), `has no token of the flow "f-b"; join "join"`
		},
		"with a second token before the Sub-Process": func(
			t *testing.T,
		) (*process.Process, string) {
			sub, split := leaving(t, holdCalls(), holdCalls(), always(true), "body"), fork(t)
			x, y := holdCalls().task(t, "x"), holdCalls().task(t, "y")

			return joinProcess(t,
				[2]flow.Element{startEvent(t, "ps"), split},
				[2]flow.Element{split, x}, [2]flow.Element{split, y},
				[2]flow.Element{x, sub}, [2]flow.Element{y, sub},
				[2]flow.Element{sub, endEvent(t, "pe")}), lacksB("/joins/" + scopeSegment(sub))
		},
		"with a second token before parallel iterations": func(
			t *testing.T,
		) (*process.Process, string) {
			sub, err := activities.NewSubProcess("body", foundation.WithID("body"),
				parallelMI(t, 2))
			require.NoError(t, err)
			addLeft(t, sub, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(),
				always(true))

			split, x, y := fork(t), holdCalls().task(t, "x"), holdCalls().task(t, "y")

			return joinProcess(t,
				[2]flow.Element{startEvent(t, "ps"), split},
				[2]flow.Element{split, x}, [2]flow.Element{split, y},
				[2]flow.Element{x, sub}, [2]flow.Element{y, sub},
				[2]flow.Element{sub, endEvent(t, "pe")}), `has no token of the flow "f-b"; join "join"`
		},
		"with a join that waits for the Sub-Process": func(
			t *testing.T,
		) (*process.Process, string) {
			sub, split := leaving(t, holdCalls(), holdCalls(), always(true), "body"), fork(t)
			x := holdCalls().task(t, "x")

			outer, err := gateways.NewParallelGateway(
				gateways.WithDirection(gateways.Converging), foundation.WithID("outer"))
			require.NoError(t, err)

			return joinProcess(t,
				[2]flow.Element{startEvent(t, "ps"), split},
				[2]flow.Element{split, x}, [2]flow.Element{split, sub},
				[2]flow.Element{x, outer}, [2]flow.Element{sub, outer},
				[2]flow.Element{outer, endEvent(t, "pe")}), `join "outer" in scope "/joins"`
		},
		"with all tokens and a false guard": func(t *testing.T) (*process.Process, string) {
			tr, err := gateways.NewTriple(2, gateways.WithGuard(always(false)))
			require.NoError(t, err)
			join, err := gateways.NewComplexGateway(gateways.WithActivation(tr),
				gateways.WithDirection(gateways.Converging), foundation.WithID("join"))
			require.NoError(t, err)

			p := newProcess(t)
			addLeftAt(t, p, join, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(),
				always(false))

			return p, `join "join" in scope "/joins" can't fire with the tokens it has`
		},
	}
}

// FIX-092 T-16 and T-18: the deadlock is reported once under each policy, and only one of
// them ends the instance.
func TestADeadlock(t *testing.T) {
	for name, build := range deadlocks(t) {
		t.Run(name, func(t *testing.T) {
			p, _ := build(t)
			inst, cp := startJoins(t, p)
			eventually(t, "the deadlock is reported",
				func() bool { return len(cp.facts.deadlocked()) == 1 })

			// a further turn of the loop says nothing new
			_, err := inst.SubmitIncidentOp(t.Context(), IncidentRetry, "none")
			require.Error(t, err)
			time.Sleep(20 * time.Millisecond)

			ff := cp.facts.deadlocked()
			require.Len(t, ff, 1)
			require.Equal(t, "/joins", ff[0].Details[observability.AttrScopePath])
			require.Contains(t, ff[0].Details[observability.AttrWaitingJoins], `"join":[`)
			require.Empty(t, ff[0].NodeID)
			require.Equal(t, Active, inst.State())
			require.NoError(t, inst.LastErr())
		})

		t.Run(name+", terminated", func(t *testing.T) {
			p, text := build(t)
			inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, p)
			require.Equal(t, Terminated, ended(t, inst))
			require.ErrorContains(t, inst.LastErr(), "instance is in a deadlock: ")
			require.ErrorContains(t, inst.LastErr(), text)
			require.Empty(t, inst.GetTokens())
			require.Len(t, cp.facts.deadlocked(), 1)
			require.NotEmpty(t, cp.facts.stalled())
		})
	}
}

// FIX-092 T-17: something may still happen beside the standstill.
func TestNoDeadlock(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	stands := func(t *testing.T, inst *Instance, cp *capturingProducer) {
		t.Helper()
		eventually(t, "a scope stands still",
			func() bool { return len(cp.facts.stalled()) > 0 })
		time.Sleep(20 * time.Millisecond)
		require.Empty(t, cp.facts.deadlocked())
		require.Equal(t, Active, inst.State())
	}

	t.Run("a boundary event", func(t *testing.T) {
		sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
		be := signalBoundary(t, sub)
		inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), sub},
			[2]flow.Element{sub, endEvent(t, "pe")},
			[2]flow.Element{be, endEvent(t, "ae")}))
		stands(t, inst, cp)
		overtake(t, cp)
		requireJoinsCompleted(t, inst)
	})

	msg, err := bpmncommon.NewMessage("late", data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)
	cond, err := events.NewConditionalEventDefinition(always(false))
	require.NoError(t, err)

	for name, def := range map[string]flow.EventDefinition{
		"a message at the boundary":   events.MustMessageEventDefinition(msg, nil),
		"a condition at the boundary": cond,
	} {
		t.Run(name, func(t *testing.T) {
			sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
			be, err := events.NewBoundaryEvent("boundary", sub, def, true)
			require.NoError(t, err)

			inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, joinProcess(t,
				[2]flow.Element{startEvent(t, "ps"), sub},
				[2]flow.Element{sub, endEvent(t, "pe")},
				[2]flow.Element{be, endEvent(t, "ae")}))
			stands(t, inst, cp)
		})
	}

	t.Run("an Event Sub-Process", func(t *testing.T) {
		sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
		require.NoError(t, sub.Add(handlerOf(t, holdCalls())))
		inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, inProcess(t, sub))
		stands(t, inst, cp)
		fire(t, cp, 1)
		requireJoinsCompleted(t, inst)
	})

	t.Run("a step, then none", func(t *testing.T) {
		held, split := holdCalls(1), fork(t)
		sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
		step := held.task(t, "step")
		inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), split},
			[2]flow.Element{split, sub}, [2]flow.Element{split, step},
			[2]flow.Element{sub, endEvent(t, "pe")}, [2]flow.Element{step, endEvent(t, "se")}))
		stands(t, inst, cp)
		held.release(1)
		require.Equal(t, Terminated, ended(t, inst))
	})

	t.Run("an offered activity", func(t *testing.T) {
		split := fork(t)
		sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
		box, err := activities.NewSubProcess("box",
			activities.WithAdHoc(&scriptedRouter{turns: [][]string{{"offered"}}}),
			activities.WithAdHocManualSelection())
		require.NoError(t, err)
		offered, err := activities.NewSubProcess("offered", foundation.WithID("offered"))
		require.NoError(t, err)
		wire(t, offered, [2]flow.Element{startEvent(t, "os"), endEvent(t, "oe")})
		require.NoError(t, box.Add(offered))

		inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), split},
			[2]flow.Element{split, sub}, [2]flow.Element{split, box},
			[2]flow.Element{sub, endEvent(t, "pe")}, [2]flow.Element{box, endEvent(t, "be")}))
		stands(t, inst, cp)
	})

	t.Run("an incident", func(t *testing.T) {
		var ok atomic.Bool

		split, fails := fork(t), failsUntil(t, "fails", &ok, errors.New("boom"))
		sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
		inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), split},
			[2]flow.Element{split, sub}, [2]flow.Element{split, fails},
			[2]flow.Element{sub, endEvent(t, "pe")}, [2]flow.Element{fails, endEvent(t, "fe")}))
		id := openIncident(t, inst)
		stands(t, inst, cp)
		operate(t, inst, IncidentDrop, id)
		time.Sleep(20 * time.Millisecond)
		require.Empty(t, cp.facts.deadlocked())
	})
}

// FIX-092 T-18: the handler of an interrupted Sub-Process stands still. Its boundary event is
// armed, but the scope can't be interrupted a second time. One that doesn't interrupt may
// still come.
func TestADeadlockBehindASpentBoundary(t *testing.T) {
	inst, cp := interruptedBody(t, true)
	fire(t, cp, 1)
	require.Equal(t, Terminated, ended(t, inst))
	require.ErrorContains(t, inst.LastErr(), `has no token of the flow "f-b"`)

	inst, cp = interruptedBody(t, false)
	fire(t, cp, 1)
	eventually(t, "the handler stands still",
		func() bool { return len(cp.facts.stalled()) == 1 })
	time.Sleep(20 * time.Millisecond)
	require.Equal(t, Active, inst.State())
	require.Empty(t, cp.facts.deadlocked())
}

// interruptedBody runs a Sub-Process whose Event Sub-Process will stand still, with a
// boundary event.
func interruptedBody(
	t *testing.T, interrupting bool,
) (*Instance, *capturingProducer) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	sub, err := activities.NewSubProcess("body", foundation.WithID("body"))
	require.NoError(t, err)

	step := holdCalls(1).task(t, "step")
	wire(t, sub, [2]flow.Element{startEvent(t, "s"), step},
		[2]flow.Element{step, endEvent(t, "e")})
	require.NoError(t, sub.Add(stillHandler(t)))

	sig, err := events.NewSignal("late",
		data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)
	be, err := events.NewBoundaryEvent(
		"boundary", sub, events.MustSignalEventDefinition(sig), interrupting)
	require.NoError(t, err)

	inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, joinProcess(t,
		[2]flow.Element{startEvent(t, "ps"), sub}, [2]flow.Element{sub, endEvent(t, "pe")},
		[2]flow.Element{be, endEvent(t, "ae")}))

	return inst, cp
}

// stillHandler is an interrupting Event Sub-Process that comes to stand still at a join.
func stillHandler(t *testing.T) *activities.SubProcess {
	t.Helper()

	return joinHandler(t, func(es *activities.SubProcess, start flow.Element) {
		split, join, away := fork(t), newJoin(t, "parallel"), endEvent(t, "away")
		xor := xorGate(t)
		wire(t, es, [2]flow.Element{start, split},
			[2]flow.Element{split, join}, [2]flow.Element{split, xor},
			[2]flow.Element{join, endEvent(t, "je")})
		require.NoError(t, es.Add(away))
		linkIf(t, xor, away, always(true))

		_, err := flow.Link(xor.(flow.SequenceSource), join.(flow.SequenceTarget),
			foundation.WithID("f-b"), flow.WithCondition(always(false)))
		require.NoError(t, err)
	})
}

// FIX-092 T-17: the token that threw a compensation waits for a handler that stands still,
// and a step runs beside it.
func TestNoDeadlockBesideACompensation(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	undo, err := activities.NewSubProcess("undo", activities.WithCompensation())
	require.NoError(t, err)
	addLeft(t, undo, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(), always(true))

	held := holdCalls(1)
	split, work, step := fork(t), holdCalls().task(t, "work"), held.task(t, "step")
	throw := compThrow(t, "throw", work, true)
	p := joinProcess(t,
		[2]flow.Element{startEvent(t, "ps"), split},
		[2]flow.Element{split, work}, [2]flow.Element{split, step},
		[2]flow.Element{work, throw}, [2]flow.Element{throw, endEvent(t, "pe")},
		[2]flow.Element{step, endEvent(t, "se")})

	for _, e := range guardWith(t, work, undo) {
		require.NoError(t, p.Add(e))
	}

	inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, p)
	eventually(t, "the handler stands still",
		func() bool { return len(cp.facts.stalled()) == 1 })
	time.Sleep(20 * time.Millisecond)
	require.Empty(t, cp.facts.deadlocked())
	require.Equal(t, Active, inst.State())

	held.release(1)
	require.Equal(t, Terminated, ended(t, inst))
}

// FIX-092 T-17: a dead letter whose scope is over still waits for its operator.
func TestNoDeadlockBesideADeadLetter(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var ok atomic.Bool

	split, failing := fork(t), failsUntil(t, "fails", &ok, errors.New("boom"))
	body, err := activities.NewSubProcess("failing")
	require.NoError(t, err)
	wire(t, body, [2]flow.Element{startEvent(t, "fs"), failing},
		[2]flow.Element{failing, endEvent(t, "fe")})

	be, sub := signalBoundary(t, body),
		leaving(t, holdCalls(), holdCalls(), always(true), "body")
	inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, joinProcess(t,
		[2]flow.Element{startEvent(t, "ps"), split},
		[2]flow.Element{split, sub}, [2]flow.Element{split, body},
		[2]flow.Element{sub, endEvent(t, "pe")}, [2]flow.Element{body, endEvent(t, "be")},
		[2]flow.Element{be, endEvent(t, "ae")}))
	operate(t, inst, IncidentDrop, openIncident(t, inst))
	overtake(t, cp)
	eventually(t, "only the other Sub-Process is left",
		func() bool { return len(inst.GetTokens()) == 2 })
	time.Sleep(20 * time.Millisecond)
	require.Empty(t, cp.facts.deadlocked())
	require.Equal(t, Active, inst.State())
}

// FIX-092 T-17: an iteration that waits for its place says nothing about the others of its
// activity, and an activity that runs once does.
func TestAHostThatWaitsForThePlaceOfItsScope(t *testing.T) {
	host := &track{}
	for segment, waits := range map[string]bool{"": true, "sp-body-1": false} {
		ls := &loopState{scopes: map[scope.DataPath]*scopeEntry{
			"/p/sp-body": {queue: []scopeRequest{{host: host, segment: segment}}},
		}}
		require.Equal(t, waits, ls.waitsForScope(host))
		require.False(t, ls.waitsForScope(&track{}))
	}
}

// FIX-092 T-17: parallel iterations wait if each of them does, in its scope or for the
// place of it.
func TestIterationsThatWaitForTheirScopes(t *testing.T) {
	exec := func(ord int, parked bool) activityExec {
		e := newScopeExec(&track{}, nil, ord)
		e.parked.Store(parked)

		return e
	}

	queued := map[int]struct{}{1: {}}

	for name, tc := range map[string]struct {
		fanned []activityExec
		waits  bool
	}{
		"one in its scope, one in the queue": {[]activityExec{exec(0, true), exec(1, false)}, true},
		"one at work, one in the queue":      {[]activityExec{exec(0, false), exec(1, false)}, false},
		"none any more":                      {nil, false},
		"a task":                             {[]activityExec{&nodeExec{t: &track{}}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := &iterDecorator{composite: true, fanned: tc.fanned}
			require.Equal(t, tc.waits, d.waitsForScopes(queued))
		})
	}
}

// FIX-092 T-16: a join that stands still in several runs of its scope is named once, with
// every flow that is missing in any of them.
func TestTheFlowsOfAJoinInSeveralScopes(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	join := newJoin(t, "parallel")
	require.JSONEq(t, `{"join":["f-a","f-b"]}`, missingFlows([]stuckJoin{
		{node: join.(flow.Node), missing: []string{"f-b"}},
		{node: join.(flow.Node), missing: []string{"f-a", "f-b"}},
		{node: join.(flow.Node), missing: []string{}},
	}))
}

// FIX-092 T-16: a canceled Transaction waits for a handler that stands still.
func TestADeadlockOfACanceledTransaction(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	ced, err := events.NewCancelEventDefinition()
	require.NoError(t, err)
	undo, err := activities.NewSubProcess("undo", activities.WithCompensation())
	require.NoError(t, err)
	addLeft(t, undo, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(), always(true))

	txn, err := activities.NewSubProcess("txn", activities.WithTransaction())
	require.NoError(t, err)

	work := holdCalls().task(t, "work")
	wire(t, txn, [2]flow.Element{startEvent(t, "s"), work},
		[2]flow.Element{work, endEvent(t, "cancel", events.WithCancelTrigger(ced))})

	for _, e := range guardWith(t, work, undo) {
		require.NoError(t, txn.Add(e))
	}

	inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, inProcess(t, txn))
	require.Equal(t, Terminated, ended(t, inst))
	require.ErrorContains(t, inst.LastErr(), "instance is in a deadlock")
	require.Len(t, cp.facts.deadlocked(), 1)
}

// FIX-092 T-17: of two parallel iterations one stands still, and the other one ends the
// activity by its completion condition. The instance is never taken for one in a deadlock
// while the activity opens an iteration or takes its result.
func TestNoDeadlockWhileAnIterationEnds(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for range 100 {
		var turn atomic.Int32

		sub, err := activities.NewSubProcess("body", foundation.WithID("body"),
			parallelMI(t, 2, activities.WithCompletionCondition(always(true))))
		require.NoError(t, err)
		addLeft(t, sub, holdCalls().task(t, "b"), endEvent(t, "away"), holdCalls(),
			joinCond(func(context.Context, data.Source) bool { return turn.Add(1) == 1 }))

		inst, cp := startJoinsOn(t, endsDeadlocks{cpRuntime(t)}, before(t, sub, holdCalls()))
		requireJoinsCompleted(t, inst)
		require.Empty(t, cp.facts.deadlocked())
	}
}

// FIX-092 T-20: the policy of the engine that continues the instance holds.
func TestADeadlockAfterARestart(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
	inst, s, store, _ := recorded(t, inProcess(t, sub))
	waitsAtJoin(t, inst)

	eventually(t, "the last record is written", func() bool {
		docs := store.saved()

		return len(docs) > 0 && recordedAt(docs[len(docs)-1], "join") == 1 &&
			len(docs[len(docs)-1].Tracks) == 2
	})
	require.Equal(t, Active, inst.State())

	docs := store.saved()
	restored, facts := observedRestartOn(t, endsDeadlocks{cpRuntime(t)}, docs[len(docs)-1], s)
	require.Equal(t, Terminated, ended(t, restored))
	require.ErrorContains(t, restored.LastErr(), lacksB("/joins/"+scopeSegment(sub)))
	require.Len(t, facts.deadlocked(), 1)
}
