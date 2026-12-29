package instance

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// The joins that wait for tokens elsewhere: whom they wait for, and when they are asked
// (ADR-005, §2.10).

// joinProcess is a process of the flows.
func joinProcess(t *testing.T, flows ...[2]flow.Element) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("joins")
	require.NoError(t, err)
	wire(t, p, flows...)

	return p
}

// failsUntil is a task that fails with err until ok is set.
func failsUntil(
	t *testing.T, name string, ok *atomic.Bool, err error,
) *activities.ServiceTask {
	t.Helper()

	op, opErr := gooper.New(name,
		func(context.Context, service.DataReader,
			*data.ItemDefinition) (*data.ItemDefinition, error) {
			if !ok.Load() {
				return nil, err
			}

			return nil, nil
		})
	require.NoError(t, opErr)

	st, stErr := activities.NewServiceTask(name, op,
		activities.WithoutParams(), foundation.WithID(name))
	require.NoError(t, stErr)

	return st
}

func xorGate(t *testing.T) flow.Element {
	t.Helper()

	g, err := gateways.NewExclusiveGateway()
	require.NoError(t, err)

	return g
}

func always(b bool) data.FormalExpression {
	return joinCond(func(context.Context, data.Source) bool { return b })
}

// signalBoundary is an interrupting boundary event that the test fires (overtake).
func signalBoundary(t *testing.T, host flow.ActivityNode) flow.Element {
	t.Helper()

	sig, err := events.NewSignal("late",
		data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)

	be, err := events.NewBoundaryEvent(
		"boundary", host, events.MustSignalEventDefinition(sig), true)
	require.NoError(t, err)

	return be
}

// overtake fires the armed boundary event.
func overtake(t *testing.T, cp *capturingProducer) {
	t.Helper()

	var w *boundaryWatch

	eventually(t, "the boundary is armed", func() bool {
		w, _ = cp.watch().(*boundaryWatch)

		return w != nil
	})
	require.NoError(t, w.ProcessEvent(t.Context(), w.def))
}

func openIncident(t *testing.T, inst *Instance) string {
	t.Helper()
	eventually(t, "an incident is open",
		func() bool { return inst.OpenIncidents() == 1 })

	return inst.IncidentViews()[0].ID
}

func operate(t *testing.T, inst *Instance, op IncidentOp, id string) {
	t.Helper()

	_, err := inst.SubmitIncidentOp(t.Context(), op, id)
	require.NoError(t, err)
}

func waitsAtJoin(t *testing.T, inst *Instance) {
	t.Helper()
	eventually(t, "a token waits at the join",
		func() bool { return atJoin(inst) == 1 })
}

// FIX-059 T-8: the survivor of a join fails in it, and its retry goes on. Nothing of the
// failed attempt holds up an Inclusive join behind.
func TestARetryGoesOnFromTheJoin(t *testing.T) {
	for _, kind := range []string{"inclusive", "complex 1", "complex 2"} {
		t.Run(kind, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var ok atomic.Bool

			held := map[string]*heldCalls{}
			task := func(n string) flow.Element {
				held[n] = holdCalls()

				return held[n].task(t, n)
			}

			join, err := joinKinds[kind](foundation.WithID("join"))
			require.NoError(t, err)
			next, err := gateways.NewInclusiveGateway(foundation.WithID("next"))
			require.NoError(t, err)

			split := fork(t)
			a, b, c := task("a"), task("b"), task("c")
			after, never, last := task("after"), task("never"), task("last")

			p := joinProcess(t,
				[2]flow.Element{startEvent(t, "s"), split},
				[2]flow.Element{split, a}, [2]flow.Element{split, b},
				[2]flow.Element{split, c},
				[2]flow.Element{a, join}, [2]flow.Element{b, join},
				[2]flow.Element{after, next}, [2]flow.Element{never, next},
				[2]flow.Element{c, next},
				[2]flow.Element{next, last},
				[2]flow.Element{last, endEvent(t, "e")})
			// no outgoing flow holds at first, so the step at the join fails
			linkIf(t, join, after, joinCond(
				func(context.Context, data.Source) bool { return ok.Load() }))
			linkIf(t, join, never, always(false))

			inst, _ := startJoins(t, p)
			id := openIncident(t, inst)
			stays(t, "the join behind waits for the incident", 0, held["last"])

			ok.Store(true)
			operate(t, inst, IncidentRetry, id)

			requireJoinsCompleted(t, inst)
			require.Zero(t, inst.OpenIncidents())
			require.EqualValues(t, 1, held["after"].calls.Load())
			require.EqualValues(t, 1, held["last"].calls.Load())
		})
	}
}

// FIX-059 T-9: whether a join waits for a branch that has failed.
func TestAJoinAndAFailedBranch(t *testing.T) {
	boom := errors.New("boom")

	// b leads to the join or, by default, to an End Event
	model := func(t *testing.T, b flow.Element, after *heldCalls,
		toJoin bool, more ...[2]flow.Element,
	) *process.Process {
		split, join, xor := fork(t), newJoin(t, "inclusive"), xorGate(t)
		a, tAfter := holdCalls().task(t, "a"), after.task(t, "after")

		away := endEvent(t, "away")

		p := joinProcess(t, append([][2]flow.Element{
			{startEvent(t, "s"), split},
			{split, a}, {split, b},
			{a, join}, {b, xor},
			{join, tAfter}, {tAfter, endEvent(t, "e")},
		}, more...)...)
		require.NoError(t, p.Add(away))
		linkIf(t, xor, join, always(toJoin))
		linkIf(t, xor, away, always(!toJoin))

		return p
	}

	t.Run("open and given up", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		after := holdCalls()
		inst, _ := startJoins(t,
			model(t, failsUntil(t, "b", &ok, boom), after, true))
		id := openIncident(t, inst)
		waitsAtJoin(t, inst)
		stays(t, "the join waits for the incident", 0, after)

		operate(t, inst, IncidentDrop, id)
		stays(t, "the join waits for the dead letter", 0, after)
		require.Equal(t, 1, atJoin(inst))
	})

	t.Run("a boundary event leads elsewhere", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		after := holdCalls()
		b := failsUntil(t, "b", &ok, boom)
		inst, cp := startJoins(t, model(t, b, after, true,
			[2]flow.Element{signalBoundary(t, b), endEvent(t, "late")}))
		openIncident(t, inst)
		waitsAtJoin(t, inst)
		stays(t, "the join waits for the incident", 0, after)

		overtake(t, cp)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 1, after.calls.Load())
	})

	t.Run("a retry leads elsewhere", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		after := holdCalls()
		inst, _ := startJoins(t,
			model(t, failsUntil(t, "b", &ok, boom), after, false))
		id := openIncident(t, inst)
		waitsAtJoin(t, inst)

		ok.Store(true)
		operate(t, inst, IncidentRetry, id)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 1, after.calls.Load())
	})

	t.Run("an Error boundary leads elsewhere", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		be, err := bpmncommon.NewError("e1", "E1", nil)
		require.NoError(t, err)
		eed, err := events.NewErrorEventDefinition(be)
		require.NoError(t, err)

		b := failsUntil(t, "b", &ok, &events.BpmnError{Code: "E1"})
		bnd, err := events.NewBoundaryEvent("err", b, eed, true)
		require.NoError(t, err)

		after, path := holdCalls(), holdCalls(1)
		tPath := path.task(t, "path")
		inst, _ := startJoins(t, model(t, b, after, true,
			[2]flow.Element{bnd, tPath},
			[2]flow.Element{tPath, endEvent(t, "late")}))

		eventually(t, "the join fires while the exception path waits",
			func() bool { return after.calls.Load() == 1 })
		path.release(1)
		requireJoinsCompleted(t, inst)
	})

	t.Run("resolved without an outgoing flow", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		after := holdCalls()
		split, join := fork(t), newJoin(t, "inclusive")
		a, tAfter := holdCalls().task(t, "a"), after.task(t, "after")
		b := failsUntil(t, "b", &ok, boom)

		inst, _ := startJoins(t, joinProcess(t,
			[2]flow.Element{startEvent(t, "s"), split},
			[2]flow.Element{split, a}, [2]flow.Element{split, b},
			[2]flow.Element{a, join},
			[2]flow.Element{signalBoundary(t, b), join},
			[2]flow.Element{join, tAfter},
			[2]flow.Element{tAfter, endEvent(t, "e")}))
		id := openIncident(t, inst)
		waitsAtJoin(t, inst)
		stays(t, "the boundary event may still come", 0, after)

		operate(t, inst, IncidentResolve, id)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 1, after.calls.Load())
	})
}

// FIX-059 T-10: a join waits for a token that can come by a boundary event.
func TestAJoinWaitsForABoundaryEvent(t *testing.T) {
	type model struct {
		inst        *Instance
		cp          *capturingProducer
		host, after *heldCalls
	}

	// the host leads to an End Event or to a Parallel join behind the first one
	start := func(t *testing.T, kind string, toParallel bool) model {
		require.NoError(t, data.CreateDefaultStates())

		m := model{host: holdCalls(1), after: holdCalls()}
		split, join := fork(t), newJoin(t, kind)
		y, host := holdCalls().task(t, "y"), m.host.task(t, "host")
		after, end := m.after.task(t, "after"), endEvent(t, "e")
		flows := [][2]flow.Element{
			{startEvent(t, "s"), split},
			{split, y}, {split, host},
			{y, join}, {signalBoundary(t, host), join},
			{join, after},
		}

		if toParallel {
			pj, err := gateways.NewParallelGateway()
			require.NoError(t, err)

			flows = append(flows, [][2]flow.Element{
				{after, pj}, {host, pj}, {pj, end},
			}...)
		} else {
			flows = append(flows, [][2]flow.Element{
				{after, end}, {host, endEvent(t, "e2")},
			}...)
		}

		m.inst, m.cp = startJoins(t, joinProcess(t, flows...))
		waitsAtJoin(t, m.inst)
		stays(t, "the boundary event may still come", 0, m.after)

		return m
	}

	for _, kind := range []string{"inclusive", "complex 2"} {
		t.Run(kind+", it comes", func(t *testing.T) {
			m := start(t, kind, false)
			overtake(t, m.cp)
			requireJoinsCompleted(t, m.inst)
			require.EqualValues(t, 1, m.after.calls.Load())
		})
	}

	for name, toParallel := range map[string]bool{
		"the activity ends":                   false,
		"the activity goes to a further join": true,
	} {
		t.Run(name, func(t *testing.T) {
			m := start(t, "inclusive", toParallel)
			m.host.release(1)
			requireJoinsCompleted(t, m.inst)
			require.EqualValues(t, 1, m.after.calls.Load())
		})
	}

	t.Run("complex 2, the activity ends", func(t *testing.T) {
		m := start(t, "complex 2", false)
		m.host.release(1)
		eventually(t, "the instance has ended",
			func() bool { return m.inst.State() == Terminated })
		require.ErrorContains(t, m.inst.LastErr(), "unsatisfiable")
		require.Zero(t, m.after.calls.Load())
	})
}

// FIX-059 T-10: a join waits for a token that can come by a Link.
func TestAJoinWaitsForALink(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		byLink bool
	}{{"inclusive", true}, {"complex 2", true}, {"inclusive", false}} {
		name := tc.kind + ", it comes"
		if !tc.byLink {
			name = tc.kind + ", it goes elsewhere"
		}

		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			linkDef := func() flow.EventDefinition {
				d, err := events.NewLinkEventDefinition("L")
				require.NoError(t, err)

				return d
			}

			throw, err := events.NewIntermediateThrowEvent("throw", linkDef())
			require.NoError(t, err)
			catch, err := events.NewIntermediateCatchEvent("catch", linkDef())
			require.NoError(t, err)

			held, after := holdCalls(1), holdCalls()
			split, xor, join := fork(t), xorGate(t), newJoin(t, tc.kind)
			y, tHeld := holdCalls().task(t, "y"), held.task(t, "held")
			tAfter, away := after.task(t, "after"), endEvent(t, "away")

			p := joinProcess(t,
				[2]flow.Element{startEvent(t, "s"), split},
				[2]flow.Element{split, y}, [2]flow.Element{split, tHeld},
				[2]flow.Element{y, join}, [2]flow.Element{tHeld, xor},
				[2]flow.Element{catch, join},
				[2]flow.Element{join, tAfter},
				[2]flow.Element{tAfter, endEvent(t, "e")})
			require.NoError(t, p.Add(throw))
			require.NoError(t, p.Add(away))
			linkIf(t, xor, throw, always(tc.byLink))
			linkIf(t, xor, away, always(!tc.byLink))

			inst, _ := startJoins(t, p)
			waitsAtJoin(t, inst)
			stays(t, "the Link may still bring a token", 0, after)

			held.release(1)
			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 1, after.calls.Load())
		})
	}
}

// FIX-059 T-16: a track that has forked is on its first branch before the others are
// there. The join doesn't take them for lost.
func TestAJoinWaitsForAnOwedFork(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	x, d, after := holdCalls(1), holdCalls(1), holdCalls()
	split, join := fork(t), newJoin(t, "inclusive")
	y, tx := holdCalls().task(t, "y"), x.task(t, "x")
	elsewhere, td := holdCalls().task(t, "elsewhere"), d.task(t, "d")
	tAfter := after.task(t, "after")

	inst, _ := startJoins(t, joinProcess(t,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, y}, [2]flow.Element{split, tx},
		[2]flow.Element{y, join},
		// the track of x goes on to elsewhere, and d is forked
		[2]flow.Element{tx, elsewhere}, [2]flow.Element{tx, td},
		[2]flow.Element{elsewhere, endEvent(t, "e1")},
		[2]flow.Element{td, join},
		[2]flow.Element{join, tAfter}, [2]flow.Element{tAfter, endEvent(t, "e")}))
	waitsAtJoin(t, inst)
	x.release(1)

	eventually(t, "d runs", func() bool { return d.calls.Load() == 1 })
	stays(t, "the join waits for d", 0, after)

	d.release(1)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, after.calls.Load())
}

// FIX-059 T-17: of two joins in a row, the second one waits for a token at the first.
func TestTwoJoinsInARow(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	b, after := holdCalls(1), holdCalls()
	split, join := fork(t), newJoin(t, "inclusive")
	second, err := gateways.NewInclusiveGateway(
		foundation.WithID("second"), gateways.WithDirection(gateways.Converging))
	require.NoError(t, err)

	ta, tb, tc := holdCalls().task(t, "a"), b.task(t, "b"), holdCalls().task(t, "c")
	tAfter := after.task(t, "after")

	inst, _ := startJoins(t, joinProcess(t,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, ta}, [2]flow.Element{split, tb},
		[2]flow.Element{split, tc},
		[2]flow.Element{ta, join}, [2]flow.Element{tb, join},
		[2]flow.Element{join, second}, [2]flow.Element{tc, second},
		[2]flow.Element{second, tAfter},
		[2]flow.Element{tAfter, endEvent(t, "e")}))
	waitsAtJoin(t, inst)
	stays(t, "both joins wait for b", 0, after)

	b.release(1)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, after.calls.Load())
}

// FIX-059 T-21: while a token is on an End Event, the joins aren't asked: a Terminate ends
// the scope with its joins. An End Event that has failed doesn't hold them up.
func TestAJoinAndAnEndEvent(t *testing.T) {
	model := func(t *testing.T, c elementAdder, kind string, x, after *heldCalls,
		end flow.Element,
	) {
		split, join, xor := fork(t), newJoin(t, kind), xorGate(t)
		y, tx, tAfter := holdCalls().task(t, "y"), x.task(t, "x"), after.task(t, "after")

		wire(t, c,
			[2]flow.Element{startEvent(t, "s"), split},
			[2]flow.Element{split, y}, [2]flow.Element{split, tx},
			[2]flow.Element{y, join}, [2]flow.Element{tx, xor},
			[2]flow.Element{join, tAfter},
			[2]flow.Element{tAfter, endEvent(t, "e")})
		require.NoError(t, c.Add(end))
		linkIf(t, xor, join, always(false))
		linkIf(t, xor, end, always(true))
	}

	t.Run("Terminate", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		ted, err := events.NewTerminateEventDefinition()
		require.NoError(t, err)
		sub, err := activities.NewSubProcess("body")
		require.NoError(t, err)

		x, after := holdCalls(1), holdCalls()
		model(t, sub, "complex 2", x, after,
			endEvent(t, "term", events.WithTerminateTrigger(ted)))

		inst, _ := startJoins(t, inProcess(t, sub))
		waitsAtJoin(t, inst)
		x.release(1)
		requireJoinsCompleted(t, inst)
		require.Zero(t, after.calls.Load())
	})

	for _, kind := range []string{"inclusive", "complex 2"} {
		t.Run("Cancel, "+kind, func(t *testing.T) {
			canceledTransaction(t, kind)
		})
	}

	t.Run("Compensation", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		p, err := process.New("joins")
		require.NoError(t, err)

		ced, err := events.NewCompensationEventDefinition(nil, true)
		require.NoError(t, err)

		var undone atomic.Int32

		gate := make(chan struct{})
		x, after := holdCalls(1), holdCalls()
		model(t, p, "inclusive", x, after,
			endEvent(t, "comp", events.WithCompensationTrigger(ced)))

		for _, n := range p.Nodes() {
			if n.Name() != "x" {
				continue
			}

			undo := blockingCompHandler(t, "undo", &undone, gate)
			for _, e := range guardWith(t, n.(flow.ActivityNode), undo) {
				require.NoError(t, p.Add(e))
			}
		}

		inst, _ := startJoins(t, p)
		waitsAtJoin(t, inst)
		x.release(1)
		eventually(t, "the join fires while the handler runs", func() bool {
			return undone.Load() == 1 && after.calls.Load() == 1
		})
		close(gate)
		requireJoinsCompleted(t, inst)
	})

	t.Run("a failed one", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		p, err := process.New("joins")
		require.NoError(t, err)

		x, after := holdCalls(1), holdCalls()
		model(t, p, "inclusive", x, after, endEvent(t, "bad",
			failingEndOptions(t)...))

		inst, _ := startJoins(t, p)
		waitsAtJoin(t, inst)
		x.release(1)
		openIncident(t, inst)
		eventually(t, "the join has fired",
			func() bool { return after.calls.Load() == 1 })
	})
}

// canceledTransaction ends a Transaction by a Cancel End Event while one branch waits at
// the join. The compensation handler has a join of its own, which has to go on.
func canceledTransaction(t *testing.T, kind string) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	var canceled atomic.Int32

	x, undone, after := holdCalls(1), holdCalls(1), holdCalls()
	split, join, xor := fork(t), newJoin(t, kind), xorGate(t)
	ty, tx, tAfter := holdCalls().task(t, "y"), x.task(t, "x"), after.task(t, "after")

	var reserved atomic.Int32

	reserve := hitTask(t, "reserve", &reserved, "", 0)

	// in the handler one branch waits at an Inclusive join, and the other one ends
	undo, err := activities.NewSubProcess("undo", activities.WithCompensation())
	require.NoError(t, err)

	uSplit, uXor := fork(t), xorGate(t)
	uJoin, err := gateways.NewInclusiveGateway(
		foundation.WithID("undo-join"), gateways.WithDirection(gateways.Converging))
	require.NoError(t, err)

	ua, ub, uAway := holdCalls().task(t, "ua"), undone.task(t, "ub"), endEvent(t, "ue2")
	wire(t, undo,
		[2]flow.Element{startEvent(t, "us"), uSplit},
		[2]flow.Element{uSplit, ua}, [2]flow.Element{uSplit, ub},
		[2]flow.Element{ua, uJoin}, [2]flow.Element{ub, uXor},
		[2]flow.Element{uJoin, endEvent(t, "ue")})
	require.NoError(t, undo.Add(uAway))
	linkIf(t, uXor, uJoin, always(false))
	linkIf(t, uXor, uAway, always(true))

	ced, err := events.NewCancelEventDefinition()
	require.NoError(t, err)

	end := endEvent(t, "cancel", events.WithCancelTrigger(ced))
	txn, err := activities.NewSubProcess("txn", activities.WithTransaction())
	require.NoError(t, err)

	wire(t, txn,
		[2]flow.Element{startEvent(t, "s"), reserve},
		[2]flow.Element{reserve, split},
		[2]flow.Element{split, ty}, [2]flow.Element{split, tx},
		[2]flow.Element{ty, join}, [2]flow.Element{tx, xor},
		[2]flow.Element{join, tAfter}, [2]flow.Element{tAfter, endEvent(t, "e")})
	require.NoError(t, txn.Add(end))
	linkIf(t, xor, join, always(false))
	linkIf(t, xor, end, always(true))

	for _, e := range guardWith(t, reserve, undo) {
		require.NoError(t, txn.Add(e))
	}

	cb, exit := addCancelBoundary(t, txn, &canceled)
	p := joinProcess(t,
		[2]flow.Element{startEvent(t, "ps"), txn}, [2]flow.Element{txn, endEvent(t, "pe")},
		[2]flow.Element{exit, endEvent(t, "ce")})
	require.NoError(t, p.Add(cb))
	linkAll(t, [2]flow.Element{cb, exit})

	inst, _ := startJoins(t, p)
	waitsAtJoin(t, inst)
	x.release(1)
	eventually(t, "the handler runs", func() bool { return undone.calls.Load() == 1 })
	stays(t, "the join of a canceled Transaction has nothing to decide", 0, after)

	undone.release(1)
	requireJoinsCompleted(t, inst)
	require.Zero(t, after.calls.Load())
	require.EqualValues(t, 1, canceled.Load())
}

// FIX-059 T-9: a dead letter holds its position after a restart too, and gives it up when
// its scope is canceled.
func TestADeadLetterKeepsItsPosition(t *testing.T) {
	ls, join, _ := joinLoop(t, "inclusive")
	host := runningAt(t, ls, join, ls.inst.sc.root)

	path, err := ls.inst.sc.root.Append("sp-body")
	require.NoError(t, err)
	require.NoError(t, ls.inst.sc.plane.OpenScope(path))
	ls.openScope(path, &scopeEntry{host: host, node: join})

	ls.inst.incidents = map[string]*incident{"i": {
		id: "i", nodeID: "a", trackID: "failed",
		state: incidentDeadLettered, scopePath: path,
	}}
	require.NoError(t, ls.adoptRestoredIncidents(t.Context()))
	require.Contains(t, ls.position, "failed")

	ls.cancelScope(t.Context(), path, observability.PhaseCanceled)
	require.NotContains(t, ls.position, "failed")
	require.Equal(t, incidentDeadLettered, ls.inst.incidents["i"].state)

	// the next run of the scope has the same path, and after a restart the dead letter
	// doesn't belong to it
	doc := &checkpoint.Document{Incidents: ls.inst.incidentRecords()}
	again, _, _ := joinLoop(t, "inclusive")
	require.NoError(t, again.inst.restoreIncidents(doc))
	require.NoError(t, again.inst.sc.plane.OpenScope(path))
	again.openScope(path, &scopeEntry{host: host, node: join})
	require.NoError(t, again.adoptRestoredIncidents(t.Context()))
	require.NotContains(t, again.position, "failed")

	// a record that doesn't say it is of a scope that isn't open
	delete(ls.inst.tracks, "failed")
	ls.inst.incidents["i"].scopeGone = false
	require.NoError(t, ls.adoptRestoredIncidents(t.Context()))
	require.NotContains(t, ls.position, "failed")
	require.True(t, ls.inst.incidents["i"].scopeGone)
}

// The boundary events of a dead letter stay disarmed after a restart.
func TestADeadLetterHasNoBoundaries(t *testing.T) {
	for state, watches := range map[incidentState]int{
		incidentOpen: 1, incidentDeadLettered: 0,
	} {
		inst, host, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
		inst.incidents = map[string]*incident{"i": {
			id: "i", nodeID: host.ID(), trackID: "failed",
			state: state, scopePath: inst.sc.root,
		}}

		ls := newLoopState(inst)
		require.NoError(t, ls.adoptRestoredIncidents(t.Context()))
		require.Len(t, ls.watchers["failed"], watches, state)
		require.Contains(t, ls.position, "failed", state)
	}
}

// A token that comes after the firing is consumed, and the join doesn't fire again.
func TestATokenAfterTheFiringIsConsumed(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	b, after := holdCalls(1), holdCalls()
	split, merge, join := fork(t), xorGate(t), newJoin(t, "inclusive")
	ta, tb, tc := holdCalls().task(t, "a"), b.task(t, "b"), holdCalls().task(t, "c")
	tAfter := after.task(t, "after")

	inst, _ := startJoins(t, joinProcess(t,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, ta}, [2]flow.Element{split, tb},
		[2]flow.Element{split, tc},
		// a and b come by the same flow
		[2]flow.Element{ta, merge}, [2]flow.Element{tb, merge},
		[2]flow.Element{merge, join}, [2]flow.Element{tc, join},
		[2]flow.Element{join, tAfter},
		[2]flow.Element{tAfter, endEvent(t, "e")}))
	eventually(t, "the join has fired",
		func() bool { return after.calls.Load() == 1 })

	b.release(1)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, after.calls.Load())
}

// FIX-059 T-16: between a move and its fork the joins of the scope aren't asked.
func TestAnOwedForkHoldsTheJoinsBack(t *testing.T) {
	ls, join, ff := joinLoop(t, "inclusive")
	waiting := runningAt(t, ls, join, ls.inst.sc.root)
	mover := runningAt(t, ls, ff[1].Source(), ls.inst.sc.root)

	require.False(t, arriveAt(t, ls, join, ff[0], waiting))
	waiting.updateState(TrackAwaitSync)
	ls.parked[waiting.ID()] = join

	after, ok := ls.inst.nodeByID("after")
	require.True(t, ok)
	ls.apply(t.Context(), trackEvent{
		kind: evMoved, track: mover, node: after, forks: true,
	})
	require.Empty(t, waiting.parkCh, "a branch may still come")

	ls.apply(t.Context(), trackEvent{kind: evFork, track: mover})
	require.Len(t, waiting.parkCh, 1)
}

// The joins are asked within the event, before the record that follows it is written.
func TestTheJoinsAreAskedWithinTheEvent(t *testing.T) {
	ls, join, ff := joinLoop(t, "inclusive")
	waiting := runningAt(t, ls, join, ls.inst.sc.root)
	last := runningAt(t, ls, ff[1].Source(), ls.inst.sc.root)

	require.False(t, arriveAt(t, ls, join, ff[0], waiting))
	waiting.updateState(TrackAwaitSync)
	waiting.parkCh = make(chan struct{}, 1)
	ls.parked[waiting.ID()] = join

	ls.apply(t.Context(), trackEvent{kind: evEnded, track: last})
	require.Len(t, waiting.parkCh, 1, "the join has woken its survivor")
}

// failingEndOptions make an End Event fail: its required input is unavailable.
func failingEndOptions(t *testing.T) []options.Option {
	t.Helper()

	sig, err := events.NewSignal("done",
		data.MustItemDefinition(values.NewVariable(""), foundation.WithID("done")))
	require.NoError(t, err)

	return []options.Option{
		events.WithSignalTrigger(events.MustSignalEventDefinition(sig)),
		events.WithDataInputs(strParam("quote", "done", data.UnavailableDataState)),
	}
}
