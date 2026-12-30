package instance

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

// A token that is left at a Parallel join (ADR-005, §2.4.1).

// addLeft wires start → fork → a, b, where a waits at a Parallel join, and b goes to away
// while leaves holds, else to the join by the flow "f-b".
func addLeft(
	t *testing.T, c elementAdder, b, away flow.Element, after *heldCalls,
	leaves data.FormalExpression,
) {
	t.Helper()
	addLeftAt(t, c, newJoin(t, "parallel"), b, away, after, leaves)
}

// addLeftAt is addLeft with a join of any kind.
func addLeftAt(
	t *testing.T, c elementAdder, join, b, away flow.Element, after *heldCalls,
	leaves data.FormalExpression,
) {
	t.Helper()

	split, xor := fork(t), xorGate(t)
	a, tAfter := holdCalls().task(t, "a"), after.task(t, "after")

	wire(t, c,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, a}, [2]flow.Element{split, b},
		[2]flow.Element{a, join}, [2]flow.Element{b, xor},
		[2]flow.Element{join, tAfter}, [2]flow.Element{tAfter, endEvent(t, "e")})
	require.NoError(t, c.Add(away))
	linkIf(t, xor, away, leaves)

	f, err := flow.Link(xor.(flow.SequenceSource), join.(flow.SequenceTarget),
		foundation.WithID("f-b"))
	require.NoError(t, err)
	require.NoError(t, xor.(*gateways.ExclusiveGateway).UpdateDefaultFlow(f))
}

// requireLeft checks that the token at the join waits, and that the scope is reported.
func requireLeft(t *testing.T, inst *Instance, cp *capturingProducer, scope string) {
	t.Helper()
	requireStill(t, inst, &cp.facts, scope, `{"join":["f-b"]}`, 1)
}

// FIX-092 T-1: a branch leaves before the join. The instance waits, and nothing behind the
// scope of the join runs.
func TestATokenLeftAtAParallelJoin(t *testing.T) {
	t.Run("in the root", func(t *testing.T) {
		after, p := holdCalls(), newProcess(t)
		addLeft(t, p, holdCalls().task(t, "b"), endEvent(t, "away"), after, always(true))

		inst, cp := startJoins(t, p)
		requireLeft(t, inst, cp, "/joins")
		require.Zero(t, after.calls.Load())
	})

	for name, tc := range map[string]struct {
		opts   func(t *testing.T) []options.Option
		leaves int   // the iteration in which b leaves, -1 is the only run
		steps  int32 // behind the join
	}{
		"in a Sub-Process": {
			func(*testing.T) []options.Option { return nil }, -1, 0},
		"in the first pass": {
			func(t *testing.T) []options.Option {
				return []options.Option{loopTimes(t, 2)}
			}, 0, 0},
		"in the second pass": {
			func(t *testing.T) []options.Option {
				return []options.Option{loopTimes(t, 2)}
			}, 1, 1},
		"in one of three iterations": {
			func(t *testing.T) []options.Option {
				return []options.Option{parallelMI(t, 3)}
			}, 1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			after, behind := holdCalls(), holdCalls()
			sub, err := activities.NewSubProcess("body", tc.opts(t)...)
			require.NoError(t, err)
			addLeft(t, sub, holdCalls().task(t, "b"), endEvent(t, "away"), after,
				joinCond(func(ctx context.Context, ds data.Source) bool {
					return iterationOf(ctx, ds) == tc.leaves
				}))

			tBehind := behind.task(t, "behind")
			inst, cp := startJoins(t, joinProcess(t,
				[2]flow.Element{startEvent(t, "ps"), sub},
				[2]flow.Element{sub, tBehind},
				[2]flow.Element{tBehind, endEvent(t, "pe")}))

			path := "/joins/" + scopeSegment(sub)
			if name == "in one of three iterations" {
				path += "-1"
			}

			requireLeft(t, inst, cp, path)
			require.Zero(t, behind.calls.Load(), "the process doesn't go on")

			require.Equal(t, tc.steps, after.calls.Load())
		})
	}
}

// FIX-062 T-1: no token has come to the join, so none is left there.
func TestAParallelJoinThatNobodyEnters(t *testing.T) {
	after, p := holdCalls(), newProcess(t)
	split, xor, join, away := fork(t), xorGate(t), newJoin(t, "parallel"), endEvent(t, "away")
	tAfter := after.task(t, "after")

	wire(t, p, [2]flow.Element{startEvent(t, "s"), xor},
		[2]flow.Element{split, join}, [2]flow.Element{split, join},
		[2]flow.Element{join, tAfter}, [2]flow.Element{tAfter, endEvent(t, "e")})
	require.NoError(t, p.Add(away))
	linkIf(t, xor, split, always(false))
	linkElse(t, xor, away)

	inst, _ := startJoins(t, p)
	requireJoinsCompleted(t, inst)
	require.Zero(t, after.calls.Load())
}

// FIX-092 T-3: two Parallel joins wait for each other. The report names both.
func TestTwoParallelJoinsThatWaitForEachOther(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	joins := map[string]flow.Element{}

	for _, id := range []string{"j2", "j1"} {
		j, err := gateways.NewParallelGateway(foundation.WithID(id))
		require.NoError(t, err)

		joins[id] = j
	}

	split := fork(t)
	x, y := holdCalls().task(t, "x"), holdCalls().task(t, "y")
	p := joinProcess(t,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, joins["j1"]}, [2]flow.Element{split, joins["j2"]},
		[2]flow.Element{joins["j1"], x}, [2]flow.Element{joins["j2"], y},
		[2]flow.Element{x, joins["j2"]}, [2]flow.Element{y, joins["j1"]})

	inst, cp := startJoins(t, p)
	requireStill(t, inst, &cp.facts, "/joins",
		without(t, inst, "j1", "y", "j2", "x"), 1)
}

// FIX-062 T-3 and T-4: two tokens of one flow need two of the other one.
func TestTwoTokensOfOneFlowAtAParallelJoin(t *testing.T) {
	for _, second := range []bool{false, true} {
		b, after := holdCalls(1), holdCalls()
		split, m1, m2, join := fork(t), xorGate(t), xorGate(t), newJoin(t, "parallel")
		ta, tb, tc := holdCalls().task(t, "a"), b.task(t, "b"), holdCalls().task(t, "c")
		tAfter := after.task(t, "after")

		flows := [][2]flow.Element{
			{startEvent(t, "s"), split},
			{split, ta}, {split, tc}, {split, tb},
			{ta, m1}, {tc, m1}, {m1, join}, {tb, m2},
			{join, tAfter}, {tAfter, endEvent(t, "e")},
		}
		if second {
			flows = append(flows, [2]flow.Element{tb, m2}) // b forks
		}

		p := joinProcess(t, flows...)
		_, err := flow.Link(m2.(flow.SequenceSource), join.(flow.SequenceTarget),
			foundation.WithID("f-m2"))
		require.NoError(t, err)

		inst, cp := startJoins(t, p)
		eventually(t, "two tokens wait", func() bool { return atJoin(inst) == 2 })
		b.release(1)

		if second {
			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 2, after.calls.Load())

			continue
		}

		requireStill(t, inst, &cp.facts, "/joins", `{"join":["f-m2"]}`, 1)
		require.EqualValues(t, 1, after.calls.Load())
	}
}

// FIX-062 T-5: a Sub-Process ends early while a token waits at its join. That is no error,
// and the process goes on by the way of that end.
func TestAnEarlyEndDropsTheTokenAtAJoin(t *testing.T) {
	type model struct {
		opts   func(t *testing.T) []options.Option // of the Sub-Process
		end    func(t *testing.T) flow.Element     // where b leads
		exit   func(t *testing.T, sub *activities.SubProcess) flow.Element
		behind int32 // the runs of the step behind the Sub-Process
	}

	be, err := bpmncommon.NewError("e1", "E1", nil)
	require.NoError(t, err)
	require.NoError(t, data.CreateDefaultStates())

	errorDef := func(t *testing.T) *events.ErrorEventDefinition {
		eed, err := events.NewErrorEventDefinition(be)
		require.NoError(t, err)

		return eed
	}
	none := func(*testing.T) []options.Option { return nil }

	for name, m := range map[string]model{
		"Terminate": {
			opts: none,
			end: func(t *testing.T) flow.Element {
				ted, err := events.NewTerminateEventDefinition()
				require.NoError(t, err)

				return endEvent(t, "stop", events.WithTerminateTrigger(ted))
			},
			behind: 1,
		},
		"Error": {
			opts: none,
			end: func(t *testing.T) flow.Element {
				return endEvent(t, "stop", events.WithErrorTrigger(errorDef(t)))
			},
			exit: func(t *testing.T, sub *activities.SubProcess) flow.Element {
				b, err := events.NewBoundaryEvent("err", sub, errorDef(t), true)
				require.NoError(t, err)

				return b
			},
		},
		"Cancel": {
			opts: func(*testing.T) []options.Option {
				return []options.Option{activities.WithTransaction()}
			},
			end: func(t *testing.T) flow.Element {
				ced, err := events.NewCancelEventDefinition()
				require.NoError(t, err)

				return endEvent(t, "stop", events.WithCancelTrigger(ced))
			},
			exit: func(t *testing.T, sub *activities.SubProcess) flow.Element {
				ced, err := events.NewCancelEventDefinition()
				require.NoError(t, err)
				b, err := events.NewBoundaryEvent("cancel", sub, ced, true)
				require.NoError(t, err)

				return b
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, after, behind, aside := holdCalls(1), holdCalls(), holdCalls(), holdCalls()
			sub, err := activities.NewSubProcess("body", m.opts(t)...)
			require.NoError(t, err)
			addLeft(t, sub, b.task(t, "b"), m.end(t), after, always(true))

			tBehind, tAside := behind.task(t, "behind"), aside.task(t, "aside")
			flows := [][2]flow.Element{
				{startEvent(t, "ps"), sub}, {sub, tBehind}, {tBehind, endEvent(t, "pe")}}

			if m.exit != nil {
				flows = append(flows, [2]flow.Element{m.exit(t, sub), tAside},
					[2]flow.Element{tAside, endEvent(t, "ae")})
			}

			inst, _ := startJoins(t, joinProcess(t, flows...))
			waitsAtJoin(t, inst)
			b.release(1)
			requireJoinsCompleted(t, inst)
			require.Zero(t, after.calls.Load())
			require.Equal(t, m.behind, behind.calls.Load())
			require.Equal(t, 1-m.behind, aside.calls.Load())
		})
	}
}

// FIX-062 T-5: the iterations that a completion condition ends, and the Sub-Process that an
// interrupting boundary event ends.
func TestAnInterruptedSubProcessDropsTheTokenAtAJoin(t *testing.T) {
	t.Run("a completion condition", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		b, after, behind := holdCalls(1, 2), holdCalls(), holdCalls()
		sub, err := activities.NewSubProcess("body",
			parallelMI(t, 2, activities.WithCompletionCondition(always(true))))
		require.NoError(t, err)
		addLeft(t, sub, b.task(t, "b"), endEvent(t, "away"), after, always(false))

		tBehind := behind.task(t, "behind")
		inst, _ := startJoins(t, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), sub}, [2]flow.Element{sub, tBehind},
			[2]flow.Element{tBehind, endEvent(t, "pe")}))
		eventually(t, "both iterations wait", func() bool { return atJoin(inst) == 2 })
		b.release(1)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 1, after.calls.Load())
		require.EqualValues(t, 1, behind.calls.Load())
	})

	t.Run("a boundary event", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		b, after, aside := holdCalls(1), holdCalls(), holdCalls()
		sub, err := activities.NewSubProcess("body")
		require.NoError(t, err)
		addLeft(t, sub, b.task(t, "b"), endEvent(t, "away"), after, always(true))

		sig, err := events.NewSignal("late",
			data.MustItemDefinition(values.NewVariable(1)))
		require.NoError(t, err)
		be, err := events.NewBoundaryEvent(
			"boundary", sub, events.MustSignalEventDefinition(sig), true)
		require.NoError(t, err)

		tAside := aside.task(t, "aside")
		inst, cp := startJoins(t, joinProcess(t,
			[2]flow.Element{startEvent(t, "ps"), sub},
			[2]flow.Element{sub, endEvent(t, "pe")},
			[2]flow.Element{be, tAside}, [2]flow.Element{tAside, endEvent(t, "ae")}))
		waitsAtJoin(t, inst)
		overtake(t, cp)
		requireJoinsCompleted(t, inst)
		require.Zero(t, after.calls.Load())
		require.EqualValues(t, 1, aside.calls.Load())
	})
}

// FIX-062 T-8: an incident of the other branch holds the scope. The join decides nothing
// before it is over.
func TestATokenAtAJoinWaitsForAnIncident(t *testing.T) {
	for _, leaves := range []bool{false, true} {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		after, p := holdCalls(), newProcess(t)
		addLeft(t, p, failsUntil(t, "b", &ok, errors.New("boom")),
			endEvent(t, "away"), after, always(leaves))

		inst, cp := startJoins(t, p)
		id := openIncident(t, inst)
		waitsAtJoin(t, inst)
		stays(t, "the incident holds the scope", 0, after)
		require.Equal(t, Active, inst.State())

		ok.Store(true)
		operate(t, inst, IncidentRetry, id)

		if leaves {
			requireLeft(t, inst, cp, "/joins")

			continue
		}

		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 1, after.calls.Load())
	}

	t.Run("a dead letter", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		after, p := holdCalls(), newProcess(t)
		addLeft(t, p, failsUntil(t, "b", &ok, errors.New("boom")),
			endEvent(t, "away"), after, always(true))

		inst, _ := startJoins(t, p)
		operate(t, inst, IncidentDrop, openIncident(t, inst))
		stays(t, "the dead letter holds the scope", 0, after)
		require.Equal(t, Active, inst.State())
		require.Equal(t, 1, atJoin(inst))
	})
}

// FIX-062 T-9: an interrupted token has told the join of itself, and the loop hears of it
// when nothing else is left in the scope.
func TestAnInterruptedTokenIsNotLeftAtAJoin(t *testing.T) {
	ls, join, ff := joinLoop(t, "parallel")
	host := runningAt(t, ls, join, ls.inst.sc.root)

	path, err := ls.inst.sc.root.Append("sub")
	require.NoError(t, err)
	require.NoError(t, ls.inst.sc.plane.OpenScope(path))

	ls.scopes[path] = &scopeEntry{
		host: host, node: join, parent: ls.inst.sc.root, runID: "run", active: 1,
	}

	tr := runningAt(t, ls, join, path)
	require.Equal(t, "run", tr.scopeID)
	require.False(t, arriveAt(t, ls, join, ff[0], tr))
	tr.updateState(TrackAwaitingMerge)

	ls.interrupt(tr)
	ls.applyAwaiting(t.Context(), tr)

	require.NoError(t, ls.inst.LastErr())
	require.NotContains(t, ls.scopes, path, "the scope is over")
	require.True(t, tr.inState(TrackCanceled))
}

// A Terminate End Event ends the token that waits at a Parallel join too (ADR-033, §2.2).
func TestATerminatedInstanceHasNoTokenAtAJoin(t *testing.T) {
	b, slow, p := holdCalls(1), holdCalls(1), newProcess(t)
	split, join := fork(t), newJoin(t, "parallel")
	tB, tSlow := b.task(t, "b"), slow.task(t, "slow")

	wire(t, p,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, join}, [2]flow.Element{split, tSlow}, [2]flow.Element{split, tB},
		[2]flow.Element{tSlow, join}, [2]flow.Element{tB, terminateEnd(t, "stop")},
		[2]flow.Element{join, endEvent(t, "e")})

	inst, _ := startJoins(t, p)
	eventually(t, "a token waits", func() bool { return atJoin(inst) == 1 })
	b.release(1)

	require.Equal(t, Terminated, ended(t, inst))
	require.NoError(t, inst.LastErr())
	require.Empty(t, inst.GetTokens(), "an instance that is over has no token")
}
