package instance

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// callees starts a child for every call, and knows it by the inputs of the call. It
// outlives a restart, as called instances do.
type callees struct {
	children map[string]*fakeChild
	started  []string
	refuses  int // the number of the call that can't be made
	m        sync.Mutex
}

func newCallees() *callees { return &callees{children: map[string]*fakeChild{}} }

func (c *callees) InvokeProcess(
	ctx context.Context, call exec.ProcessCall,
) (exec.ChildProcess, error) {
	id := call.Key
	for _, in := range call.Inputs {
		id += fmt.Sprint(":", in.Value().Get(ctx))
	}

	c.m.Lock()
	defer c.m.Unlock()

	if c.refuses == len(c.started)+1 {
		c.refuses = 0

		return nil, errLost
	}

	for c.children[id] != nil {
		id += "'" // another call with the same inputs
	}

	child := newFakeChild(id, 1)
	child.outputs = map[string]data.Data{}

	for _, name := range call.Outputs {
		child.outputs[name] = data.MustParameter(name,
			data.MustItemAwareElement(data.MustItemDefinition(
				values.NewVariable("of "+id), foundation.WithID(name)),
				data.ReadyDataState))
	}

	c.children[id] = child
	c.started = append(c.started, id)

	return child, nil
}

func (c *callees) reattach(id string) (exec.ChildProcess, error) { return c.child(id), nil }

func (c *callees) child(id string) *fakeChild {
	c.m.Lock()
	defer c.m.Unlock()

	return c.children[id]
}

func (c *callees) calls() []string {
	c.m.Lock()
	defer c.m.Unlock()

	return slices.Clone(c.started)
}

// survive waits until the stopped instance is over and brings back the children that it has
// ended: here the stop stands for the crash of an engine, which ends nobody.
func (c *callees) survive(t *testing.T, stopped *Instance) {
	t.Helper()
	ended(t, stopped)

	c.m.Lock()
	defer c.m.Unlock()

	for id, child := range c.children {
		if child.wasKilled() {
			c.children[id] = newFakeChild(id, child.version)
			c.children[id].outputs = child.outputs
		}
	}
}

// waits returns when n calls have been made.
func (c *callees) waits(t *testing.T, n int) {
	t.Helper()
	eventually(t, fmt.Sprintf("%d calls are made", n),
		func() bool { return len(c.calls()) == n })
}

func (c *callees) opts() []Option {
	return []Option{WithInvoker(c), WithCallReattacher(c.reattach)}
}

// calling is a Call Activity that repeats over items and gives its results in the
// collection id+"-all". Each pass of a Standard Loop takes the result of the one before, any
// other iteration takes its item.
func calling(
	t *testing.T, id, kind string, n int, mi ...activities.MultiInstanceOption,
) *activities.CallActivity {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	input, output, all := "item", "res", id+"-all"
	loop := iterates(t, iterKindMIParallel, n,
		append(mi, activities.WithOutputCollection(all, "res"))...)

	switch kind {
	case iterKindStdLoop:
		input, output = id, id

		sl, err := activities.NewStandardLoop(
			loopCondLt(t, n), activities.WithLoopResultArray(all, output))
		require.NoError(t, err)

		loop = activities.WithLoop(sl)

	case iterKindMISequential:
		loop = iterates(t, kind, n,
			append(mi, activities.WithOutputCollection(all, "res"))...)
	}

	ca, err := activities.NewCallActivity(id, id, foundation.WithID(id), loop,
		activities.WithParameters(data.Input, namedParam(input)),
		activities.WithParameters(data.Output, namedParam(output)))
	require.NoError(t, err)

	return ca
}

// childrenOf are the ids of the children that calling starts, by iteration.
func childrenOf(id, kind string) []string {
	if kind == iterKindStdLoop {
		return []string{id + ":0", id + ":of " + id + ":0", id + ":of " + id + ":of " + id + ":0"}
	}

	return []string{id + ":a", id + ":b", id + ":c"}
}

func requireResults(t *testing.T, inst *Instance, id string, want ...any) {
	t.Helper()

	d, err := inst.sc.plane.GetData(inst.sc.root, id+"-all")
	require.NoError(t, err)

	col, ok := d.Value().(data.Collection)
	require.True(t, ok)
	require.Equal(t, want, col.GetAll(t.Context()))
}

func resultsOf(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = "of " + id
	}

	return out
}

// withCallData is a process with what the calls of a test take.
func withCallData(t *testing.T, flows ...[2]flow.Element) *process.Process {
	t.Helper()

	return withData(t, map[string]data.Value{
		"items": values.NewArray("a", "b", "c"),
		"work":  values.NewVariable("0"),
		"one":   values.NewVariable("0"),
		"two":   values.NewVariable("0"),
	}, flows...)
}

// FIX-096 T-8: each iteration calls once, with a value of its own as the input, and its
// output gets into its slot.
func TestEachIterationMakesItsOwnCall(t *testing.T) {
	for _, kind := range iterationKinds {
		t.Run(kind, func(t *testing.T) {
			c := newCallees()
			work, ids := calling(t, "work", kind, 3), childrenOf("work", kind)

			inst, _, _, _ := recorded(t, withCallData(t,
				[2]flow.Element{startEvent(t, "s"), work},
				[2]flow.Element{work, endEvent(t, "e")}), c.opts()...)

			if kind == iterKindMIParallel {
				c.waits(t, 3)

				// the last to begin ends first
				for _, id := range slices.Backward(ids) {
					require.Equal(t, Active, inst.State())
					c.child(id).finish()
				}
			} else {
				for i, id := range ids {
					c.waits(t, i+1)
					c.child(id).finish()
				}
			}

			require.Equal(t, Completed, ended(t, inst))
			require.Equal(t, ids, c.calls())
			requireResults(t, inst, "work", resultsOf(ids)...)
			require.Empty(t, inst.iterationOwners.snapshot(), "nobody has done this work")

			_, err := inst.sc.plane.GetData(inst.sc.root, "item")
			require.Error(t, err)
		})
	}
}

// FIX-096 T-12: two iterated calls at the same time don't mix their children.
func TestTwoIteratedCallsAtOnce(t *testing.T) {
	for _, kind := range iterationKinds {
		t.Run(kind, func(t *testing.T) {
			c, split := newCallees(), fork(t)
			one, two := calling(t, "one", kind, 3), calling(t, "two", kind, 3)

			inst, _, _, _ := recorded(t, withCallData(t,
				[2]flow.Element{startEvent(t, "s"), split},
				[2]flow.Element{split, one}, [2]flow.Element{split, two},
				[2]flow.Element{one, endEvent(t, "e1")},
				[2]flow.Element{two, endEvent(t, "e2")}), c.opts()...)

			for i := range 3 {
				if kind != iterKindMIParallel {
					c.waits(t, 2*(i+1))
				} else {
					c.waits(t, 6)
				}

				c.child(childrenOf("two", kind)[i]).finish()
				c.child(childrenOf("one", kind)[i]).finish()
			}

			require.Equal(t, Completed, ended(t, inst))
			requireResults(t, inst, "one", resultsOf(childrenOf("one", kind))...)
			requireResults(t, inst, "two", resultsOf(childrenOf("two", kind))...)
		})
	}
}

// FIX-096 T-9: a restart finds the child of each iteration again, also one that has ended
// meanwhile, and calls only for the iterations that have not begun.
func TestARestartFindsTheCallOfEachIteration(t *testing.T) {
	for _, kind := range iterationKinds {
		for _, meanwhile := range []bool{false, true} {
			t.Run(fmt.Sprint(kind, meanwhile), func(t *testing.T) {
				c, split, tick := newCallees(), fork(t), newTicker()
				work, ids := calling(t, "work", kind, 3), childrenOf("work", kind)

				inst, snap, store, stop := recorded(t, withCallData(t,
					append([][2]flow.Element{
						{startEvent(t, "s"), split},
						{split, work}, {work, endEvent(t, "e")},
					}, tick.flows(t, split)...)...), c.opts()...)

				// iteration 1 is running when the engine stops
				running := 2
				if kind == iterKindMIParallel {
					running = 3
				}

				eventually(t, "the call has begun",
					func() bool { return c.child(ids[0]) != nil })
				c.child(ids[0]).finish()
				c.waits(t, running)
				eventually(t, "the first iteration is counted",
					func() bool { return completedIterations(inst) == 1 })

				doc := tick.record(t, store, stop)
				c.survive(t, inst)

				require.Len(t, doc.Calls, running-1)

				for _, call := range doc.Calls {
					require.Equal(t, ids[call.Ordinal], call.ChildID)
				}

				if meanwhile {
					c.child(ids[1]).finish()
				}

				again := afterRestart(t, doc, snap, c.opts()...)

				c.child(ids[1]).finish()
				c.waits(t, 3)
				c.child(ids[2]).finish()

				require.Equal(t, Completed, ended(t, again))
				require.ElementsMatch(t, ids, c.calls())
				requireResults(t, again, "work", resultsOf(ids)...)
			})
		}
	}
}

// FIX-096 T-9: the record names a child whose result the caller has, until it shows that
// the result is in.
func TestAnAnsweredCallStaysInTheRecord(t *testing.T) {
	step, next := &stepInfo{}, &stepInfo{}
	tr := &track{BaseElement: *foundation.MustBaseElement()}

	node, err := events.NewEndEvent("n")
	require.NoError(t, err)

	pass := func(ord int) *checkpoint.IterationEntry {
		return &checkpoint.IterationEntry{Ordinal: ord}
	}

	for name, tc := range map[string]struct {
		shown    shownStep
		answered bool
		want     int
	}{
		"running":              {answered: false, want: 1},
		"not counted":          {shownStep{step: step}, true, 1},
		"in its pass":          {shownStep{step: step, pass: pass(1)}, true, 1},
		"in the next pass":     {shownStep{step: step, pass: pass(2)}, true, 0},
		"at another step":      {shownStep{step: next}, true, 0},
		"the track isn't live": {shownStep{}, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			ls := newLoopState(&Instance{})
			ls.calls["c"] = &callEntry{
				track: tr, node: node, step: step, ord: 1,
				answered: tc.answered,
			}

			got := ls.callRecords(map[*track]shownStep{tr: tc.shown})
			require.Len(t, got, tc.want)

			if tc.want == 1 {
				require.Equal(t, 1, got[0].Ordinal)
			}
		})
	}
}

// Only the calls of the iterations that are counted leave the record.
func TestACountedCallLeavesTheRecord(t *testing.T) {
	tr, other := &track{}, &track{}
	ls := newLoopState(&Instance{})
	ls.calls["counted"] = &callEntry{track: tr, ord: 0, answered: true}
	ls.calls["running"] = &callEntry{track: tr, ord: 0}
	ls.calls["later"] = &callEntry{track: tr, ord: 1, answered: true}
	ls.calls["other"] = &callEntry{track: other, ord: 0, answered: true}

	set := scopeRequest{completed: 2, insts: []checkpoint.IterationEntry{
		{Ordinal: 0, State: iterationCompleted}, {Ordinal: 1, State: iterationRunning}}}
	inTurn := scopeRequest{completed: 1}

	for _, r := range []scopeRequest{set, inTurn} {
		require.True(t, r.counts(0))
		require.False(t, r.counts(1))
		require.False(t, r.counts(2))
	}

	ls.settleCalls(tr, set.counts)
	require.Len(t, ls.calls, 3)
	require.NotContains(t, ls.calls, "counted")
}

// FIX-096 T-10: when the completion condition holds, the children that still run are
// terminated and give no output, also if the engine stops before that.
func TestAFulfilledConditionEndsTheCalls(t *testing.T) {
	for name, how := range map[string]struct{ restart, met bool }{
		"in one run":                       {},
		"it holds after a restart":         {restart: true},
		"the record says that it has held": {restart: true, met: true},
	} {
		t.Run(name, func(t *testing.T) {
			restart := how.restart

			var holds atomic.Bool

			holds.Store(!restart)

			c, split, tick := newCallees(), fork(t), newTicker()
			after := holdCalls(1)
			then := after.task(t, "after")
			ids := childrenOf("work", iterKindMIParallel)
			work := calling(t, "work", iterKindMIParallel, 3,
				activities.WithCompletionCondition(joinCond(
					func(context.Context, data.Source) bool { return holds.Load() })))

			inst, snap, store, stop := recorded(t, withCallData(t,
				append([][2]flow.Element{
					{startEvent(t, "s"), split},
					{split, work}, {work, then}, {then, endEvent(t, "e")},
				}, tick.flows(t, split)...)...), c.opts()...)

			c.waits(t, 3)
			c.child(ids[1]).finish()
			eventually(t, "the iteration is counted",
				func() bool { return completedIterations(inst) == 1 })

			if restart {
				doc := tick.record(t, store, stop)
				c.survive(t, inst)
				require.Len(t, doc.Calls, 2)

				for i := range doc.Tracks {
					if r := doc.Tracks[i].Iteration; r != nil {
						r.ConditionMet = how.met
					}
				}

				holds.Store(!how.met)

				inst = afterRestart(t, doc, snap, c.opts()...)
			} else {
				tick.release(1)
			}

			// they end with the activity, not with the instance
			for _, i := range []int{0, 2} {
				eventually(t, "the child is terminated", c.child(ids[i]).wasKilled)
			}

			require.Equal(t, Active, inst.State())
			after.release(1)
			require.Equal(t, Completed, ended(t, inst))
			require.False(t, c.child(ids[1]).wasKilled())
			require.Len(t, c.calls(), 3)
			requireResults(t, inst, "work", nil, "of "+ids[1], nil)
		})
	}
}

// FIX-096 T-11: a failed child is a failed iteration of the activity. An Error boundary
// event catches a BPMN error, any other failure is an incident; the other children are
// terminated.
func TestAFailedCallEndsTheOthers(t *testing.T) {
	for _, kind := range []string{iterKindMISequential, iterKindMIParallel} {
		for _, caught := range []bool{true, false} {
			t.Run(fmt.Sprint(kind, " caught ", caught), func(t *testing.T) {
				c := newCallees()
				work, ids := calling(t, "work", kind, 3), childrenOf("work", kind)

				bpErr, err := bpmncommon.NewError("oops", "E", nil)
				require.NoError(t, err)
				def, err := events.NewErrorEventDefinition(bpErr)
				require.NoError(t, err)
				be, err := events.NewBoundaryEvent("caught", work, def, true)
				require.NoError(t, err)

				inst, _, _, _ := recorded(t, withCallData(t,
					[2]flow.Element{startEvent(t, "s"), work},
					[2]flow.Element{work, endEvent(t, "e")},
					[2]flow.Element{be, endEvent(t, "ce")}), c.opts()...)

				facts := &obsRecorder{}
				inst.AddObserver(facts.record)

				began := 1
				if kind == iterKindMIParallel {
					began = 3
				}

				c.waits(t, began)

				failed := c.child(ids[0])
				failed.err = fmt.Errorf("the child fails")

				if caught {
					failed.err = &events.BpmnError{Code: "E"}
				}

				failed.finish()

				if caught {
					require.Equal(t, Completed, ended(t, inst))
				} else {
					waitIncident(t, inst)
				}

				require.Len(t, c.calls(), began)
				require.False(t, failed.wasKilled())
				eventually(t, "the failure of the child is reported", func() bool {
					return facts.phasesOf(observability.KindCall)[observability.PhaseFailed]
				})
				require.Equal(t, []string{ids[0]}, childrenThat(facts, observability.PhaseFailed))

				for _, id := range ids[1:began] {
					eventually(t, "the other child is terminated", c.child(id).wasKilled)
				}
			})
		}
	}
}

// childrenThat are the called instances with a fact of this phase.
func childrenThat(facts *obsRecorder, phase observability.Phase) []string {
	facts.mu.Lock()
	defer facts.mu.Unlock()

	var ids []string

	for _, f := range facts.events {
		if f.Kind == observability.KindCall && f.Phase == phase {
			ids = append(ids, f.Details[observability.AttrChildInstanceID])
		}
	}

	return ids
}

// If one of the calls can't be made, the activity fails, and the children that the others
// have started are terminated.
func TestACallThatCannotBeMadeEndsTheOthers(t *testing.T) {
	c := newCallees()
	c.refuses = 3
	work := calling(t, "work", iterKindMIParallel, 3)

	inst, _, _, _ := recorded(t, withCallData(t,
		[2]flow.Element{startEvent(t, "s"), work},
		[2]flow.Element{work, endEvent(t, "e")}), c.opts()...)

	waitIncident(t, inst)
	require.Contains(t, inst.IncidentViews()[0].Cause, errLost.Error())
	require.Len(t, c.calls(), 2)

	for _, id := range c.calls() {
		eventually(t, "the child is terminated", c.child(id).wasKilled)
	}
}

// Two tokens at one Call Activity call for themselves, and a restart gives each its own
// children back.
func TestTwoTokensAtOneIteratedCall(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint("restart ", restart), func(t *testing.T) {
			c, split, tick := newCallees(), fork(t), newTicker()
			work := calling(t, "work", iterKindMIParallel, 3)
			one, two := holdCalls().task(t, "first"), holdCalls().task(t, "second")

			inst, snap, store, stop := recorded(t, withCallData(t,
				append([][2]flow.Element{
					{startEvent(t, "s"), split}, {split, one}, {split, two},
					{one, work}, {two, work}, {work, endEvent(t, "e")},
				}, tick.flows(t, split)...)...), c.opts()...)

			c.waits(t, 6)

			if restart {
				doc := tick.record(t, store, stop)
				c.survive(t, inst)
				require.Len(t, doc.Calls, 6)

				byTrack := map[string]int{}
				for _, r := range doc.Calls {
					byTrack[r.TrackID] += 1 << r.Ordinal
				}

				require.Len(t, byTrack, 2)

				for _, ords := range byTrack {
					require.Equal(t, 0b111, ords)
				}

				inst = afterRestart(t, doc, snap, c.opts()...)
			} else {
				tick.release(1)
			}

			for _, id := range c.calls() {
				require.Equal(t, Active, inst.State())
				c.child(id).finish()
			}

			require.Equal(t, Completed, ended(t, inst))
			require.Len(t, c.calls(), 6)
		})
	}
}

// A call that can't be made fails its iteration, whichever it is.
func TestAnIterationThatCannotCallFails(t *testing.T) {
	for _, kind := range iterationKinds {
		t.Run(kind, func(t *testing.T) {
			work := calling(t, "work", kind, 3)
			inst, _, _, _ := recorded(t, withCallData(t,
				[2]flow.Element{startEvent(t, "s"), work},
				[2]flow.Element{work, endEvent(t, "e")}))

			waitIncident(t, inst)
			require.Contains(t, inst.IncidentViews()[0].Cause, "no ProcessInvoker")
		})
	}
}

// FIX-096 T-13: a record that can't tell which iteration has made a call is refused.
func TestACallWithoutAnOrdinalIsRefused(t *testing.T) {
	record := func(
		t *testing.T, opts ...options.Option,
	) (*checkpoint.Document, func(...Option) (*Instance, error)) {
		c, split, tick := newCallees(), fork(t), newTicker()
		work, err := activities.NewCallActivity("work", "work",
			append(opts, activities.WithoutParams())...)
		require.NoError(t, err)

		_, snap, store, stop := recorded(t, withCallData(t,
			append([][2]flow.Element{
				{startEvent(t, "s"), split},
				{split, work}, {work, endEvent(t, "e")},
			}, tick.flows(t, split)...)...), c.opts()...)

		eventually(t, "a call is made", func() bool { return len(c.calls()) > 0 })

		doc := tick.record(t, store, stop)
		require.NotEmpty(t, doc.Calls)

		return doc, func(opts ...Option) (*Instance, error) {
			return Restore(doc, snap, scope.EmptyDataPath, cpRuntime(t), laxEP(t),
				nil, nil, append(opts, c.opts()...)...)
		}
	}

	for _, kind := range iterationKinds {
		t.Run(kind, func(t *testing.T) {
			doc, restore := record(t, iterates(t, kind, 3))

			_, err := restore()
			require.NoError(t, err)

			doc.Schema = 8
			_, err = restore()
			require.ErrorContains(t, err, `iterated activity "work"`)
		})
	}

	t.Run("a single call", func(t *testing.T) {
		doc, restore := record(t)
		doc.Schema = 8
		_, err := restore()
		require.NoError(t, err)
	})
}

// callingTrack is a track at an iterated Call Activity, and the loop of its instance.
func callingTrack(t *testing.T, c *callees) (*loopState, *track) {
	t.Helper()

	work := calling(t, "work", iterKindMIParallel, 3)
	inst := newBareLoopInstance()
	inst.now, inst.invoker, inst.callReattach = time.Now, c, c.reattach
	inst.tracks = map[string]*track{}

	tr := &track{
		BaseElement: *foundation.MustBaseElement(), instance: inst,
		steps: []*stepInfo{{node: work}}, evtCh: make(chan flow.EventDefinition, 1),
	}
	inst.tracks[tr.ID()] = tr
	tr.exec.Store(&execHandle{node: work, e: &iterDecorator{
		t: tr, step: tr.steps[0], mi: multiInstanceOf(work),
		eventSubs: newEventSubs("inst", work.ID()),
	}})

	return newLoopState(inst), tr
}

// A track counts as waiting as long as one of its iterations waits for its call.
func TestATrackWaitsForAllItsCalls(t *testing.T) {
	ls, tr := callingTrack(t, newCallees())
	work := tr.steps[0].node
	ls.waiting[tr.ID()] = struct{}{}

	for ord := range 2 {
		require.NoError(t, tr.parkCallActivity(&nodeExec{ord: ord}, work, true))

		ls.calls[fmt.Sprint(ord)] = &callEntry{
			track: tr, node: work, ord: ord, child: newFakeChild(fmt.Sprint(ord), 1),
		}
	}

	require.Same(t, ls.calls["1"], ls.callOf(tr, 1))
	require.Nil(t, ls.callOf(&track{}, 1), "the call of another track")

	for ord := range 2 {
		require.Contains(t, ls.waiting, tr.ID())
		ls.answerCall(ls.calls[fmt.Sprint(ord)])
	}

	require.NotContains(t, ls.waiting, tr.ID())
}

// A call belongs to the visit of the node that has made it, after a restart too, and leaves
// the loop when its pass is counted.
func TestACallBelongsToItsVisit(t *testing.T) {
	c := newCallees()
	ls, tr := callingTrack(t, c)
	work := tr.steps[0].node

	node, err := activities.NewCallActivity("plain", "plain")
	require.NoError(t, err)

	ls.onCallWaiting(t.Context(), trackEvent{track: tr, node: node, ord: 1})
	require.Same(t, tr.steps[0], ls.calls["plain"].step)

	delete(ls.calls, "plain")

	ls.inst.restoredCalls = []checkpoint.CallRecord{
		{TrackID: tr.ID(), NodeID: work.ID(), ChildID: "plain", Ordinal: 1}}
	require.NoError(t, ls.adoptRestoredCalls(t.Context()))
	require.Same(t, tr.steps[0], ls.calls["plain"].step)

	ls.calls["plain"].answered = true
	reply := make(chan scopeReply, 2)

	tr.loopCounter = 1
	ls.handleScopeRequest(t.Context(), scopeRequest{op: scopeSave, host: tr, reply: reply})
	require.Contains(t, ls.calls, "plain", "its pass isn't over")

	tr.loopCounter = 2
	ls.handleScopeRequest(t.Context(), scopeRequest{op: scopeSave, host: tr, reply: reply})
	require.Empty(t, ls.calls)
}

// A recorded call that no engine writes is refused before anybody waits for its child.
func TestAnImpossibleCallIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		node   func(t *testing.T) flow.Node
		ords   []int
		shared bool
	}{
		"a negative iteration":       {ords: []int{-1}},
		"two calls of one iteration": {ords: []int{1, 1}},
		"two calls of one child":     {ords: []int{0, 1}, shared: true},
		"the activity makes no calls": {ords: []int{0},
			node: func(t *testing.T) flow.Node { return holdCalls().task(t, "work") }},
		"the activity has no iterations": {ords: []int{1}, node: func(t *testing.T) flow.Node {
			work, err := activities.NewCallActivity("work", "work", activities.WithoutParams())
			require.NoError(t, err)

			return work
		}},
	} {
		t.Run(name, func(t *testing.T) {
			facts := &obsRecorder{}
			ls, tr := callingTrack(t, newCallees())
			ls.inst.AddObserver(facts.record)

			if tc.node != nil {
				tr.steps[0].node = tc.node(t)
			}

			childOf := func(i int) string {
				if tc.shared {
					return "child"
				}

				return fmt.Sprint("child", i)
			}

			for i, ord := range tc.ords {
				ls.inst.restoredCalls = append(ls.inst.restoredCalls, checkpoint.CallRecord{
					TrackID: tr.ID(), NodeID: tr.steps[0].node.ID(),
					ChildID: childOf(i), Ordinal: ord})
			}

			c, ok := ls.inst.invoker.(*callees)
			require.True(t, ok)

			for i := range tc.ords {
				c.children[childOf(i)] = newFakeChild(childOf(i), 1)
			}

			require.ErrorContains(t, ls.adoptRestoredCalls(t.Context()), "makes no such call")
			require.Empty(t, facts.phasesOf(observability.KindCall), "nothing is adopted")
		})
	}
}

// A child that has ended isn't terminated when its caller goes before it asks for the
// result: the fact says how the child has ended. The loop may not know of the end yet.
func TestAnEndedCallIsNotTerminated(t *testing.T) {
	for _, tc := range []struct {
		fault    error
		want     observability.Phase
		reported bool
	}{
		{want: observability.PhaseCompleted, reported: true},
		{want: observability.PhaseFailed, fault: errLost, reported: true},
		{want: observability.PhaseCompleted},
		{want: observability.PhaseFailed, fault: errLost},
	} {
		facts := &obsRecorder{}
		ls, tr := callingTrack(t, newCallees())
		ls.inst.AddObserver(facts.record)
		child := newFakeChild("early", 1)
		child.err = tc.fault
		child.finish()
		ls.calls["early"] = &callEntry{
			track: tr, node: tr.steps[0].node, child: child}

		if tc.reported {
			ls.handleCallCompletion(callRequest{childID: "early"})
		}

		require.Contains(t, ls.calls, "early", "nobody has the result yet")

		ls.cleanupCall(tr)
		require.False(t, child.wasKilled())
		require.Empty(t, ls.calls)
		require.Equal(t, map[observability.Phase]bool{tc.want: true},
			facts.phasesOf(observability.KindCall))
	}
}

// After the iterations are canceled, the end of a child reaches nobody: the token may have
// gone on to a node that waits for something else.
func TestACanceledIterationTakesNoResult(t *testing.T) {
	ls, tr := callingTrack(t, newCallees())
	child := newFakeChild("late", 1)
	ls.calls["late"] = &callEntry{
		track: tr, node: tr.steps[0].node, child: child, parked: true}

	ls.handleCancelIterations(t.Context(),
		scopeRequest{host: tr, leaf: true, reply: make(chan scopeReply, 1)})
	tr.exec.Store(nil)
	child.finish()
	ls.handleCallCompletion(callRequest{childID: "late"})

	require.Empty(t, tr.evtCh)
	require.False(t, ls.calls["late"].answered)
}

// shortChild gives one output less than it was asked for.
type shortChild struct{ *fakeChild }

func (c shortChild) Outputs(names []string) ([]data.Data, error) {
	out, err := c.fakeChild.Outputs(names)

	return out[1:], err
}

// The outputs belong to their names by position, so another number of them is an error.
func TestAChildWithTooFewOutputsFailsTheCall(t *testing.T) {
	_, tr := callingTrack(t, newCallees())
	child := newFakeChild("short", 1)
	child.nilSlots = true

	_, err := callOutputs(&callEntry{node: tr.steps[0].node, child: shortChild{child}})
	require.ErrorContains(t, err, "gave 0 outputs for 1 names")
}
