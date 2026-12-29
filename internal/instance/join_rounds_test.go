package instance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
)

// The rounds of a join and its trailing tokens (ADR-005, §2.10.1).

// addCycle wires start → fork → a, b → join → after, which goes back to the fork while
// again holds, else to an End Event.
func addCycle(
	t *testing.T, c elementAdder, start flow.Element, kind string,
	a, b flow.Element, after *heldCalls, again data.FormalExpression,
) {
	t.Helper()

	entry, split, join, back := xorGate(t), fork(t), newJoin(t, kind), xorGate(t)
	tAfter, end := after.task(t, "after"), endEvent(t, "e")

	wire(t, c,
		[2]flow.Element{start, entry}, [2]flow.Element{entry, split},
		[2]flow.Element{split, a}, [2]flow.Element{split, b},
		[2]flow.Element{a, join}, [2]flow.Element{b, join},
		[2]flow.Element{join, tAfter}, [2]flow.Element{tAfter, back})
	require.NoError(t, c.Add(end))
	linkIf(t, back, entry, again)
	linkElse(t, back, end)
}

// linkElse links the default flow of an exclusive split.
func linkElse(t *testing.T, src, trg flow.Element) {
	t.Helper()

	f, err := flow.Link(src.(flow.SequenceSource), trg.(flow.SequenceTarget))
	require.NoError(t, err)
	require.NoError(t, src.(interface {
		UpdateDefaultFlow(f *flow.SequenceFlow) error
	}).UpdateDefaultFlow(f))
}

// fewerThan holds while the step has run fewer than n times.
func fewerThan(h *heldCalls, n int32) data.FormalExpression {
	return joinCond(func(context.Context, data.Source) bool {
		return h.calls.Load() < n
	})
}

func newProcess(t *testing.T) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("joins")
	require.NoError(t, err)

	return p
}

// wireTo wires flows to a node that the process has.
func wireTo(
	t *testing.T, p *process.Process, known flow.Element, flows ...[2]flow.Element,
) {
	t.Helper()

	added := map[string]bool{known.ID(): true}

	for _, f := range flows {
		for _, e := range f {
			if !added[e.ID()] {
				added[e.ID()] = true
				require.NoError(t, p.Add(e))
			}
		}
	}

	linkAll(t, flows...)
}

func runs(t *testing.T, what string, h *heldCalls, n int32) {
	t.Helper()
	eventually(t, what, func() bool { return h.calls.Load() == n })
}

// FIX-061 T-1: a join in a cycle works in every round, whichever branch is slow.
func TestAJoinInACycle(t *testing.T) {
	for kind := range joinKinds {
		for _, slow := range []string{"a", "b"} {
			t.Run(kind+", slow "+slow, func(t *testing.T) {
				held := holdCalls(1, 2, 3)
				a, b, after := holdCalls(), holdCalls(), holdCalls()

				if slow == "a" {
					a = held
				} else {
					b = held
				}

				p := newProcess(t)
				addCycle(t, p, startEvent(t, "s"), kind,
					a.task(t, "a"), b.task(t, "b"), after, fewerThan(after, 3))
				inst, _ := startJoins(t, p)

				if kind == "complex 1" { // the slow ones come after all rounds
					runs(t, "the join has fired in every round", after, 3)
					runs(t, "the slow branches", held, 3)
				}

				for n := int32(1); n <= 3; n++ {
					if kind != "complex 1" {
						runs(t, "the slow branch of the round", held, n)
						waitsAtJoin(t, inst)
					}

					held.release(n)
				}

				requireJoinsCompleted(t, inst)
				require.EqualValues(t, 3, after.calls.Load())
			})
		}
	}
}

// FIX-061 T-2: a join at the head of a cycle. The token that has gone on comes back by the
// other flow.
func TestAJoinAtTheHeadOfACycle(t *testing.T) {
	for _, kind := range []string{"inclusive", "complex 1"} {
		t.Run(kind, func(t *testing.T) {
			after := holdCalls()
			p := newProcess(t)
			join, back, end := newJoin(t, kind), xorGate(t), endEvent(t, "e")
			tAfter := after.task(t, "after")

			wire(t, p, [2]flow.Element{startEvent(t, "s"), join},
				[2]flow.Element{join, tAfter}, [2]flow.Element{tAfter, back})
			require.NoError(t, p.Add(end))
			linkIf(t, back, join, fewerThan(after, 3))
			linkElse(t, back, end)

			inst, _ := startJoins(t, p)
			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 3, after.calls.Load())
		})
	}
}

// FIX-061 T-3: the second round overtakes the slow branch of the first one, which is
// consumed all the same.
func TestALateTokenOfAnEarlierRound(t *testing.T) {
	a, b, after := holdCalls(1, 2), holdCalls(1), holdCalls()
	p := newProcess(t)
	addCycle(t, p, startEvent(t, "s"), "complex 1",
		a.task(t, "a"), b.task(t, "b"), after, fewerThan(after, 2))
	inst, _ := startJoins(t, p)

	runs(t, "b of round 1", b, 1) // else the first call could be of round 2
	a.release(1)
	runs(t, "b of round 2 has fired the join", after, 2)
	b.release(1)
	stays(t, "b of round 1 is consumed", 2, after)
	a.release(2)

	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 2, after.calls.Load())
}

// lateFork is start → fork → (direct, by "late") → merge → fork → a, b → join → after.
func lateFork(
	t *testing.T, late flow.Element, a, b, after *heldCalls,
) *process.Process {
	t.Helper()

	p := newProcess(t)
	first, merge, split, join := fork(t), xorGate(t), fork(t), newJoin(t, "complex 1")
	ta, tb, tAfter := a.task(t, "a"), b.task(t, "b"), after.task(t, "after")

	wire(t, p, [2]flow.Element{startEvent(t, "s"), first},
		[2]flow.Element{first, merge}, [2]flow.Element{first, late},
		[2]flow.Element{late, merge}, [2]flow.Element{merge, split},
		[2]flow.Element{split, ta}, [2]flow.Element{split, tb},
		[2]flow.Element{ta, join}, [2]flow.Element{tb, join},
		[2]flow.Element{join, tAfter}, [2]flow.Element{tAfter, endEvent(t, "e")})

	return p
}

// FIX-061 T-4: a token that hasn't passed the fork yet isn't trailing, and one that waits
// at the fork with an incident isn't either.
func TestATokenBeforeTheForkStartsARound(t *testing.T) {
	t.Run("it is slow", func(t *testing.T) {
		late, b, after := holdCalls(1), holdCalls(1), holdCalls()
		inst, _ := startJoins(t,
			lateFork(t, late.task(t, "late"), holdCalls(), b, after))

		runs(t, "round 1", after, 1)
		late.release(1)
		runs(t, "round 2", after, 2)
		b.release(1)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 2, after.calls.Load())
	})

	t.Run("it has an incident", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		b, after := holdCalls(1), holdCalls()
		inst, _ := startJoins(t, lateFork(t,
			failsUntil(t, "late", &ok, errors.New("boom")), holdCalls(), b, after))

		id := openIncident(t, inst)
		runs(t, "round 1", after, 1)
		ok.Store(true)
		operate(t, inst, IncidentRetry, id)
		runs(t, "round 2", after, 2)
		b.release(1)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 2, after.calls.Load())
	})

	t.Run("both have passed it", func(t *testing.T) {
		a, b, after := holdCalls(1, 2), holdCalls(1, 2), holdCalls()
		inst, _ := startJoins(t,
			lateFork(t, holdCalls().task(t, "late"), a, b, after))

		runs(t, "both a", a, 2)
		runs(t, "both b", b, 2)
		a.release(1)
		runs(t, "round 1", after, 1)
		b.release(1)
		b.release(2)
		stays(t, "both b are consumed", 1, after)
		a.release(2)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 2, after.calls.Load())
	})
}

// discriminator is start → fork → a, b → join → after, where the branch b goes by the
// flows of more.
func discriminator(
	t *testing.T, a, b, join flow.Element, after *heldCalls, more ...[2]flow.Element,
) *process.Process {
	t.Helper()

	p := newProcess(t)
	split, tAfter := fork(t), after.task(t, "after")

	wire(t, p, append([][2]flow.Element{
		{startEvent(t, "s"), split}, {split, a}, {split, b},
		{a, join}, {join, tAfter}, {tAfter, endEvent(t, "e")},
	}, more...)...)

	return p
}

// FIX-061 T-5: a trailing token forks, and the join consumes both.
func TestATrailingTokenForks(t *testing.T) {
	b, after := holdCalls(1), holdCalls()
	tb, join, split, merge := b.task(t, "b"), newJoin(t, "complex 1"), fork(t), xorGate(t)
	x, y := holdCalls().task(t, "x"), holdCalls().task(t, "y")

	inst, _ := startJoins(t, discriminator(t,
		holdCalls().task(t, "a"), tb, join, after,
		[2]flow.Element{tb, split},
		[2]flow.Element{split, x}, [2]flow.Element{split, y},
		[2]flow.Element{x, merge}, [2]flow.Element{y, merge},
		[2]flow.Element{merge, join}))

	runs(t, "the join has fired", after, 1)
	b.release(1)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, after.calls.Load())
}

// The tokens of a fork each have marks of their own.
func TestAForkCopiesTheTrailingMarks(t *testing.T) {
	ls, join, _ := joinLoop(t, "complex 1")
	tr := runningAt(t, ls, join, ls.inst.sc.root)
	tr.trailing = newTrailingJoins([]string{"j"})

	ls.stopping = true // the new track doesn't run
	ls.spawnForks(t.Context(), trackEvent{track: tr, succs: succsOf(join.Outgoing())})

	n := 0

	for _, nt := range ls.inst.tracks {
		if nt != tr {
			n++

			require.Equal(t, []string{"j"}, nt.trailing.ids())
			nt.trailing.with("k")
		}
	}

	require.Equal(t, 1, n)
	require.Equal(t, []string{"j"}, tr.trailing.ids())
}

// FIX-061 T-6: an interrupting boundary event takes the place of a trailing token.
func TestTheInterruptingBoundaryEventOfATrailingToken(t *testing.T) {
	b, late, after := holdCalls(1), holdCalls(), holdCalls()
	tb, tLate := b.task(t, "b"), late.task(t, "late")
	join, merge := newJoin(t, "complex 1"), xorGate(t)

	sig, err := events.NewSignal("late",
		data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)

	be, err := events.NewBoundaryEvent(
		"boundary", tb, events.MustSignalEventDefinition(sig), true)
	require.NoError(t, err)

	inst, cp := startJoins(t, discriminator(t,
		holdCalls().task(t, "a"), tb, join, after,
		[2]flow.Element{tb, merge}, [2]flow.Element{be, tLate},
		[2]flow.Element{tLate, merge}, [2]flow.Element{merge, join}))

	runs(t, "the join has fired", after, 1)
	runs(t, "b", b, 1)
	overtake(t, cp)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, late.calls.Load())
	require.EqualValues(t, 1, after.calls.Load())
}

// FIX-061 T-6: a trailing token sits in an activity, and its boundary event comes twice.
func TestTheBoundaryEventOfATrailingToken(t *testing.T) {
	b, late, after := holdCalls(1), holdCalls(), holdCalls()
	tb, tLate := b.task(t, "b"), late.task(t, "late")
	join, merge := newJoin(t, "complex 1"), xorGate(t)

	sig, err := events.NewSignal("late",
		data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)

	be, err := events.NewBoundaryEvent(
		"boundary", tb, events.MustSignalEventDefinition(sig), false)
	require.NoError(t, err)

	inst, cp := startJoins(t, discriminator(t,
		holdCalls().task(t, "a"), tb, join, after,
		[2]flow.Element{tb, merge}, [2]flow.Element{be, tLate},
		[2]flow.Element{tLate, merge}, [2]flow.Element{merge, join}))

	runs(t, "the join has fired", after, 1)
	overtake(t, cp)
	overtake(t, cp)
	runs(t, "both tokens of the event have come", late, 2)
	b.release(1)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, after.calls.Load())
}

// FIX-061 T-7 and T-8: a trailing token has an incident. Its retry and its resolution are
// consumed, and a dead letter doesn't keep the join from the next round.
func TestATrailingTokenWithAnIncident(t *testing.T) {
	for _, op := range []IncidentOp{IncidentRetry, IncidentResolve} {
		t.Run(fmt.Sprint(op), func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var ok atomic.Bool

			a, after := holdCalls(1), holdCalls()
			b, join := failsUntil(t, "b", &ok, errors.New("boom")), newJoin(t, "complex 1")
			inst, _ := startJoins(t, discriminator(t, a.task(t, "a"), b, join, after,
				[2]flow.Element{b, join}))

			id := openIncident(t, inst)
			a.release(1)
			runs(t, "the join has fired", after, 1)
			ok.Store(true)
			operate(t, inst, op, id)
			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 1, after.calls.Load())
		})
	}

	t.Run("a dead letter", func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		var ok atomic.Bool

		a, after := holdCalls(1), holdCalls()
		p := newProcess(t)
		addCycle(t, p, startEvent(t, "s"), "complex 1", a.task(t, "a"),
			failsUntil(t, "b", &ok, errors.New("boom")), after, fewerThan(after, 2))
		inst, _ := startJoins(t, p)

		operate(t, inst, IncidentDrop, openIncident(t, inst))
		ok.Store(true)
		a.release(1)
		runs(t, "round 2", after, 2)
		stays(t, "the dead letter starts nothing", 2, after)
		require.Equal(t, Active, inst.State(), "the dead letter holds the scope")
	})
}

// FIX-061 T-9: the token that goes on from another join is trailing only for the joins for
// which all merged tokens were.
func TestAMergeKeepsTheCommonTrailing(t *testing.T) {
	for name, tc := range map[string]struct {
		survivor []string
		merged   [][]string
		want     []string
	}{
		"both":           {[]string{"j", "k"}, [][]string{{"j", "l"}}, []string{"j"}},
		"survivor alone": {[]string{"j"}, [][]string{nil}, nil},
		"merged alone":   {nil, [][]string{{"j"}}, nil},
		"of three": {
			[]string{"j", "k", "l"}, [][]string{{"j", "k"}, {"j", "l"}}, []string{"j"}},
	} {
		t.Run(name, func(t *testing.T) {
			ls, join, _ := joinLoop(t, "parallel")
			goesOn := runningAt(t, ls, join, ls.inst.sc.root)
			goesOn.trailing = newTrailingJoins(tc.survivor)

			var merged []string

			for _, ids := range tc.merged {
				ends := runningAt(t, ls, join, ls.inst.sc.root)
				ends.trailing = newTrailingJoins(ids)
				merged = append(merged, ends.ID())
			}

			ls.applyMerged(trackEvent{track: goesOn, mergedIDs: merged})
			require.Equal(t, tc.want, goesOn.trailing.ids())
		})
	}
}

// FIX-061 T-10: two tokens come to an Inclusive join by one flow. Each is a round of its
// own when the other flow can't bring any.
func TestTwoTokensAtAnInclusiveJoin(t *testing.T) {
	build := func(t *testing.T, a, c, b, after *heldCalls) *process.Process {
		split, merge, join, xor := fork(t), xorGate(t), newJoin(t, "inclusive"), xorGate(t)
		ta, tb, tc := a.task(t, "a"), b.task(t, "b"), c.task(t, "c")
		tAfter, away := after.task(t, "after"), endEvent(t, "away")

		p := joinProcess(t,
			[2]flow.Element{startEvent(t, "s"), split},
			[2]flow.Element{split, ta}, [2]flow.Element{split, tb},
			[2]flow.Element{split, tc}, [2]flow.Element{ta, merge},
			[2]flow.Element{tc, merge}, [2]flow.Element{merge, join},
			[2]flow.Element{tb, xor}, [2]flow.Element{join, tAfter},
			[2]flow.Element{tAfter, endEvent(t, "e")})
		require.NoError(t, p.Add(away))
		linkIf(t, xor, join, always(false))
		linkElse(t, xor, away)

		return p
	}

	t.Run("both before the firing", func(t *testing.T) {
		b, after := holdCalls(1), holdCalls()
		inst, _ := startJoins(t, build(t, holdCalls(), holdCalls(), b, after))
		eventually(t, "both wait", func() bool { return atJoin(inst) == 2 })
		b.release(1)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 2, after.calls.Load())
	})

	t.Run("one after the firing", func(t *testing.T) {
		c, after := holdCalls(1), holdCalls()
		inst, _ := startJoins(t, build(t, holdCalls(), c, holdCalls(), after))
		runs(t, "the first round", after, 1)
		c.release(1)
		requireJoinsCompleted(t, inst)
		require.EqualValues(t, 2, after.calls.Load())
	})
}

// FIX-061 T-11: the cycle runs in every parallel iteration.
func TestAJoinInACycleOfAnIteration(t *testing.T) {
	for kind := range joinKinds {
		t.Run(kind, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			after := holdCalls()
			sub, err := activities.NewSubProcess("body", parallelMI(t, 3))
			require.NoError(t, err)
			addCycle(t, sub, startEvent(t, "s"), kind,
				holdCalls().task(t, "a"), holdCalls().task(t, "b"), after,
				joinCond(func(ctx context.Context, ds data.Source) bool {
					return after.perIteration()[iterationOf(ctx, ds)] < 3
				}))

			inst, _ := startJoins(t, inProcess(t, sub))
			requireJoinsCompleted(t, inst)
			require.Equal(t, map[int]int{0: 3, 1: 3, 2: 3}, after.perIteration())
		})
	}
}

// FIX-061 T-12: a restart in a later round, with trailing tokens on their way.
func TestARestartInALaterRound(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	a, b, after, tick := holdCalls(3), holdCalls(1, 2, 3), holdCalls(), newTicker()
	p := newProcess(t)
	first := fork(t)

	addCycle(t, p, first, "complex 1",
		a.task(t, "a"), b.task(t, "b"), after, fewerThan(after, 3))
	wireTo(t, p, first,
		append(tick.flows(t, first), [2]flow.Element{startEvent(t, "s"), first})...)

	_, s, store, stop := recorded(t, p)
	runs(t, "two rounds are over", after, 2)
	runs(t, "a of round 3", a, 3)
	runs(t, "b of round 3", b, 3)

	doc := tick.record(t, store, stop)
	require.Equal(t, []string{"b", "b"}, trailingAt(doc))
	require.Equal(t, 3, recordedAt(doc, "b"))

	require.Equal(t, Completed, ended(t, afterRestart(t, doc, s)))
	require.EqualValues(t, 3, after.calls.Load())
}

// FIX-061 T-12: the trailing token of the record has an incident.
func TestATrailingIncidentAfterARestart(t *testing.T) {
	for _, op := range []IncidentOp{IncidentRetry, IncidentResolve} {
		t.Run(fmt.Sprint(op), func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var ok atomic.Bool

			a, after, tick := holdCalls(1), holdCalls(), newTicker()
			b, join := failsUntil(t, "b", &ok, errors.New("boom")), newJoin(t, "complex 1")
			p := discriminator(t, a.task(t, "a"), b, join, after,
				[2]flow.Element{b, join})

			nodes := p.Nodes()
			i := slices.IndexFunc(nodes, func(n flow.Node) bool {
				_, ok := n.(*gateways.ParallelGateway)

				return ok
			})
			require.GreaterOrEqual(t, i, 0)

			split, isElement := nodes[i].(flow.Element)
			require.True(t, isElement)
			wireTo(t, p, split, tick.flows(t, split)...)

			inst, s, store, stop := recorded(t, p)
			id := openIncident(t, inst)
			a.release(1)
			runs(t, "the join has fired", after, 1)

			doc := tick.record(t, store, stop)
			require.Len(t, doc.Incidents, 1)
			require.Equal(t, []string{"join"}, doc.Incidents[0].Trailing)

			ok.Store(true)

			resp := make(chan error, 1)
			restored := afterRestart(t, doc, s, WithPendingIncidentOp(op, id, resp))
			require.NoError(t, received(t, resp))
			require.Equal(t, Completed, ended(t, restored))
			require.EqualValues(t, 1, after.calls.Load())
		})
	}
}

// A dead letter that is trailing can't bring the flow that the join still needs.
func TestATrailingDeadLetterIsNotWaitedFor(t *testing.T) {
	for _, trailing := range []bool{false, true} {
		ls, join, ff := joinLoop(t, "complex 2")
		root := ls.inst.sc.root
		first := runningAt(t, ls, join, root)
		require.False(t, arriveAt(t, ls, join, ff[0], first))
		ls.parked[first.ID()] = join

		dead := runningAt(t, ls, ff[1].Source().Node(), root)
		dead.running = false

		if trailing {
			dead.trailing = newTrailingJoins([]string{join.ID()})
		}

		ls.recheckJoin(join, first)
		require.Equal(t, trailing, ls.stopping)
		require.False(t, first.currentStep().joined, "the join hasn't fired")

		if trailing {
			require.ErrorContains(t, ls.inst.LastErr(), "activation rule is unsatisfiable")
		}
	}
}

// FIX-061 T-14: a token on a Complex join that hasn't parked yet is waited for, unless it
// is trailing.
func TestATokenOnItsWayToAComplexJoin(t *testing.T) {
	for _, trailing := range []bool{false, true} {
		ls, join, ff := joinLoop(t, "complex 2")
		root := ls.inst.sc.root
		first := runningAt(t, ls, join, root)
		require.False(t, arriveAt(t, ls, join, ff[0], first))

		ls.parked[first.ID()] = join
		coming := runningAt(t, ls, join, root)

		if trailing {
			coming.trailing = newTrailingJoins([]string{join.ID()})
		}

		ls.recheckJoin(join, first)
		require.Equal(t, trailing, ls.stopping,
			"with nobody else to come the join can't fire")
	}
}

// A token that the loop has canceled before it hears of the arrival isn't noted.
func TestAnInterruptedTokenIsNotNoted(t *testing.T) {
	ls, join, ff := joinLoop(t, "complex 1")
	tr := runningAt(t, ls, join, ls.inst.sc.root)
	tr.currentStep().inFlow = ff[0]
	tr.interrupted = true

	require.False(t, ls.takeArrival(tr, join))
	require.NoError(t, ls.inst.LastErr())

	dec, err := join.(*gateways.ComplexGateway).Recheck(tr.scopeID, nil,
		fixedFlowChecker{})
	require.NoError(t, err)
	require.False(t, dec.Fired || dec.Aborted, "nothing is noted")
}

// FIX-061 T-16: two tokens have come by one flow. The one that waits isn't given up while
// nobody knows where the one that goes on turns. That one brings the other flow, and then
// both take part in the second round.
func TestATokenWaitsForTheOneThatGoesOn(t *testing.T) {
	for _, kind := range []string{"inclusive", "complex 2"} {
		t.Run(kind, func(t *testing.T) {
			ls, join, ff := joinLoop(t, kind)
			at := func(f *flow.SequenceFlow) *track {
				tr := runningAt(t, ls, join, ls.inst.sc.root)
				tr.currentStep().inFlow = f

				return tr
			}
			come := func(tr *track) {
				if j, ok := join.(*gateways.InclusiveGateway); ok {
					complete, merged, err := j.Arrive(
						tr.scopeID, tr.currentStep().inFlow.ID(), tr.ID())
					require.NoError(t, err)

					if complete {
						ls.applyMerged(trackEvent{track: tr, mergedIDs: merged})

						return
					}
				}

				ls.applyParked(trackEvent{track: tr, node: join})
				ls.askJoins()
			}

			goesOn, waits := at(ff[0]), at(ff[0])

			// an Inclusive join fires with one token if no other can come
			var last *track
			if kind != "inclusive" {
				last = at(ff[1])
			}

			come(goesOn)
			come(waits)

			if last != nil {
				come(last)
				require.True(t, goesOn.inState(TrackMerged))
				goesOn = last
			}

			// some other token of the scope moves
			ls.joinsDue(waits.ID())
			ls.askJoins()

			require.False(t, ls.stopping, "%v", ls.inst.LastErr())
			require.True(t, goesOn.currentStep().joined, "the first round")
			require.False(t, waits.currentStep().joined,
				"the second round waits for the token of the first one")

			// the token of the first round comes back by the other flow
			ls.dropPosition(goesOn.ID())
			come(at(ff[1]))
			ls.askJoins()

			require.False(t, ls.stopping, "%v", ls.inst.LastErr())
			require.True(t, waits.inState(TrackMerged),
				"the token that has waited takes part in the second round")
		})
	}
}
