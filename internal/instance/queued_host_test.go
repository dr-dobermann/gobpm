package instance

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// boundaryProducer keeps the boundary watches in the order of their arming. Two tokens at
// one activity arm the same definition, which capturingProducer would hold once.
type boundaryProducer struct {
	*capturingProducer
	mu      sync.Mutex
	watches []*boundaryWatch
}

func (p *boundaryProducer) RegisterEvent(
	ep eventproc.EventProcessor, d flow.EventDefinition,
) error {
	if w, ok := ep.(*boundaryWatch); ok {
		p.mu.Lock()
		p.watches = append(p.watches, w)
		p.mu.Unlock()
	}

	return p.capturingProducer.RegisterEvent(ep, d)
}

func (p *boundaryProducer) armed() []*boundaryWatch {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.watches)
}

// atOneBody is an instance in which n tokens come to one Sub-Process, one after another.
// The first is in its scope, the others wait for the place in the order of their coming.
type atOneBody struct {
	*Instance
	p     *boundaryProducer
	store *savesStore
	// behind counts the tokens behind the Sub-Process, escaped those that have left it by a
	// boundary event.
	behind, escaped *heldCalls
}

// tokensAt runs it. The Sub-Process has an interrupting signal boundary event, and one for
// every definition of caught.
func tokensAt(
	t *testing.T, sub *activities.SubProcess, inBody *heldCalls, n int, ends bool,
	caught ...flow.EventDefinition,
) atOneBody {
	t.Helper()

	b := atOneBody{behind: holdCalls(), escaped: holdCalls()}
	split := fork(t)
	tBehind, tEscaped := b.behind.task(t, "behind"), b.escaped.task(t, "escaped")
	elems := [][2]flow.Element{
		{startEvent(t, "ps"), split},
		{sub, tBehind}, {tBehind, endEvent(t, "pe")}, {tEscaped, endEvent(t, "ae")},
	}

	sig, err := events.NewSignal("late", data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)

	for i, d := range append(caught, events.MustSignalEventDefinition(sig)) {
		be, err := events.NewBoundaryEvent("boundary-"+strconv.Itoa(i), sub, d, true)
		require.NoError(t, err)

		elems = append(elems, [2]flow.Element{be, tEscaped})
	}

	come := make([]*heldCalls, n)
	for i := range come {
		come[i] = holdCalls(1)
		task := come[i].task(t, "come-"+strconv.Itoa(i))
		elems = append(elems, [2]flow.Element{split, task}, [2]flow.Element{task, sub})
	}

	s, err := snapshot.New(joinProcess(t, elems...))
	require.NoError(t, err)

	b.p = &boundaryProducer{capturingProducer: &capturingProducer{
		procs: map[string]eventproc.EventProcessor{}}}

	var rt renv.EngineRuntime = cpRuntime(t)
	if ends {
		rt = endsDeadlocks{rt}
	}

	b.store = &savesStore{Repository: rt.Repository()}
	b.Instance, err = New(s, scope.EmptyDataPath, savesRuntime{rt, b.store}, b.p, nil,
		WithCheckpointing("engine-A", "engine-A", time.Minute))
	require.NoError(t, err)
	b.store.inst = b.Instance
	b.AddObserver(b.p.facts.record)
	require.NoError(t, b.Run(t.Context()))

	for i := range come {
		come[i].release(1)
		eventually(t, "the token has come", func() bool { return len(b.p.armed()) == i+1 })

		if i == 0 {
			eventually(t, "the first token is in the body",
				func() bool { return inBody.calls.Load() > 0 })
		}

		time.Sleep(20 * time.Millisecond) // for its request to come into the queue
	}

	return b
}

// fireBoundaryOf lets the signal come for the i-th token.
func (b atOneBody) fireBoundaryOf(t *testing.T, i int) {
	t.Helper()

	w := b.p.armed()[i]
	require.NoError(t, w.ProcessEvent(t.Context(), w.def))
}

// bodyOf is a Sub-Process with one step before its end.
func bodyOf(
	t *testing.T, step *heldCalls, end []options.Option, opts ...options.Option,
) *activities.SubProcess {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	sub, err := activities.NewSubProcess("body", append(opts, foundation.WithID("body"))...)
	require.NoError(t, err)

	st := step.task(t, "step")
	wire(t, sub, [2]flow.Element{startEvent(t, "s"), st},
		[2]flow.Element{st, endEvent(t, "e", end...)})

	return sub
}

// FIX-094 T-1: the boundary event of a token that waits for the place of a scope takes only
// this token. The scope belongs to another one, which goes on.
func TestABoundaryOfAQueuedToken(t *testing.T) {
	step := holdCalls(1)
	b := tokensAt(t, bodyOf(t, step, nil), step, 2, false)

	b.fireBoundaryOf(t, 1)
	eventually(t, "the second token leaves",
		func() bool { return b.escaped.calls.Load() == 1 })
	require.Empty(t, b.p.facts.scopes(observability.PhaseCanceled))
	require.Zero(t, b.behind.calls.Load())

	step.release(1)
	requireJoinsCompleted(t, b.Instance)
	require.EqualValues(t, 1, step.calls.Load())
	require.EqualValues(t, 1, b.behind.calls.Load())
	require.EqualValues(t, 1, b.escaped.calls.Load())
}

// FIX-094 T-2: the boundary event of the token in the scope closes it, and the waiting token
// gets the place.
func TestABoundaryOfTheTokenInTheScope(t *testing.T) {
	step := holdCalls(1)
	b := tokensAt(t, bodyOf(t, step, nil), step, 2, false)

	b.fireBoundaryOf(t, 0)
	eventually(t, "the second token runs the body",
		func() bool { return step.calls.Load() == 2 })
	step.release(1)
	requireJoinsCompleted(t, b.Instance)
	require.EqualValues(t, 1, b.behind.calls.Load())
	require.EqualValues(t, 1, b.escaped.calls.Load())
	require.Len(t, b.p.facts.scopes(observability.PhaseCanceled), 1)
}

// FIX-094 T-3: an Event Sub-Process has interrupted the scope. That says nothing of the
// token that waits for the place: its boundary event still fires.
func TestABoundaryOfAQueuedTokenBesideAHandler(t *testing.T) {
	step, handled := holdCalls(1), holdCalls(1)
	sub := bodyOf(t, step, nil)
	require.NoError(t, sub.Add(handlerOf(t, handled)))
	b := tokensAt(t, sub, step, 2, false)

	fire(t, b.p.capturingProducer, 1)
	eventually(t, "the handler runs", func() bool { return handled.calls.Load() == 1 })

	b.fireBoundaryOf(t, 1)
	eventually(t, "the second token leaves",
		func() bool { return b.escaped.calls.Load() == 1 })

	handled.release(1)
	step.release(1)
	requireJoinsCompleted(t, b.Instance)
	require.EqualValues(t, 1, b.behind.calls.Load())
}

// FIX-094 T-4: a handler stands still in the scope of the first token. That is no deadlock,
// because the boundary event of the waiting token may still come.
func TestAQueuedTokenIsNoDeadlock(t *testing.T) {
	step := holdCalls(1)
	sub := bodyOf(t, step, nil)
	require.NoError(t, sub.Add(stillHandler(t)))
	b := tokensAt(t, sub, step, 2, true)

	fire(t, b.p.capturingProducer, 1)
	eventually(t, "the handler stands still",
		func() bool { return len(b.p.facts.stalled()) == 1 })
	time.Sleep(20 * time.Millisecond)
	require.Empty(t, b.p.facts.deadlocked())
	require.Equal(t, Active, b.State())

	b.fireBoundaryOf(t, 1)
	eventually(t, "nothing can come any more",
		func() bool { return len(b.p.facts.deadlocked()) == 1 })
	require.EqualValues(t, 1, b.escaped.calls.Load())
}

// FIX-094 T-5: however the first token leaves its scope, the waiting one gets the place.
func TestTheWayOutGivesThePlaceAway(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	esc, err := events.NewEscalation("esc", "E1", data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)
	escDef, err := events.NewEscalationEventDefinition(esc)
	require.NoError(t, err)
	cancelDef, err := events.NewCancelEventDefinition()
	require.NoError(t, err)

	errDef, ok := errorDef(t, "E1").(*events.ErrorEventDefinition)
	require.True(t, ok)

	for name, tc := range map[string]struct {
		def  flow.EventDefinition
		end  options.Option
		opts []options.Option
	}{
		"an error":      {def: errDef, end: events.WithErrorTrigger(errDef)},
		"an escalation": {def: escDef, end: events.WithEscalationTrigger(escDef)},
		"a canceled Transaction": {def: cancelDef, end: events.WithCancelTrigger(cancelDef),
			opts: []options.Option{activities.WithTransaction()}},
	} {
		t.Run(name, func(t *testing.T) {
			step := holdCalls(1)
			sub := bodyOf(t, step, []options.Option{tc.end}, tc.opts...)
			b := tokensAt(t, sub, step, 2, false, tc.def)

			step.release(1)
			requireJoinsCompleted(t, b.Instance)
			require.EqualValues(t, 2, step.calls.Load())
			require.EqualValues(t, 2, b.escaped.calls.Load())
		})
	}
}

// FIX-094 T-5: a completion condition ends an iteration of the first token, and the one of
// the waiting token gets its place.
func TestACompletionConditionGivesThePlaceAway(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var asked atomic.Int32

	step := holdCalls(1, 2, 3, 4)
	b := tokensAt(t, bodyOf(t, step, nil, parallelMI(t, 2, activities.WithCompletionCondition(
		joinCond(func(context.Context, data.Source) bool { return asked.Add(1) == 1 })))),
		step, 2, false)

	eventually(t, "both iterations run", func() bool { return step.calls.Load() == 2 })
	step.release(1)
	eventually(t, "the first token goes on, and the second has both places", func() bool {
		return b.behind.calls.Load() == 1 && step.calls.Load() == 4
	})
	step.release(3)
	step.release(4)
	requireJoinsCompleted(t, b.Instance)
	require.EqualValues(t, 4, step.calls.Load())
	require.EqualValues(t, 2, b.behind.calls.Load())
}

// FIX-094 T-6: the second token has gone while it waited, so the third one gets the place.
func TestThePlaceOfATokenThatHasGone(t *testing.T) {
	step := holdCalls(1)
	b := tokensAt(t, bodyOf(t, step, nil), step, 3, false)

	b.fireBoundaryOf(t, 1)
	eventually(t, "the second token leaves",
		func() bool { return b.escaped.calls.Load() == 1 })
	b.fireBoundaryOf(t, 0)
	requireJoinsCompleted(t, b.Instance)
	require.EqualValues(t, 2, step.calls.Load())
	require.EqualValues(t, 2, b.escaped.calls.Load())
	require.EqualValues(t, 1, b.behind.calls.Load())
}

// FIX-094 T-5: the boundary event of the first token ends all its iterations, and those of
// the waiting token get their places.
func TestABoundaryEndsEveryIteration(t *testing.T) {
	step := holdCalls(1, 2)
	b := tokensAt(t, bodyOf(t, step, nil, parallelMI(t, 2)), step, 2, false)
	eventually(t, "both iterations run", func() bool { return step.calls.Load() == 2 })

	b.fireBoundaryOf(t, 0)
	requireJoinsCompleted(t, b.Instance)
	require.EqualValues(t, 4, step.calls.Load())
	require.EqualValues(t, 1, b.behind.calls.Load())
	require.EqualValues(t, 1, b.escaped.calls.Load())
}

// FIX-094 T-5: an error of one iteration ends the others of its token too, and the waiting
// token gets the places of all.
func TestAnErrorEndsEveryIteration(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	def, ok := errorDef(t, "E1").(*events.ErrorEventDefinition)
	require.True(t, ok)

	step := holdCalls(1, 2)
	st, bad := step.task(t, "step"), endEvent(t, "bad", events.WithErrorTrigger(def))
	xor, good := xorGate(t), endEvent(t, "good")

	sub, err := activities.NewSubProcess("body", foundation.WithID("body"), parallelMI(t, 2))
	require.NoError(t, err)
	wire(t, sub, [2]flow.Element{startEvent(t, "s"), st}, [2]flow.Element{st, xor})
	require.NoError(t, sub.Add(bad))
	require.NoError(t, sub.Add(good))

	// only the steps of the first token have run then
	linkIf(t, xor, bad, joinCond(func(context.Context, data.Source) bool {
		return step.calls.Load() == 2
	}))
	linkIf(t, xor, good, joinCond(func(context.Context, data.Source) bool {
		return step.calls.Load() != 2
	}))

	b := tokensAt(t, sub, step, 2, false, def)
	eventually(t, "both iterations run", func() bool { return step.calls.Load() == 2 })
	step.release(1)
	requireJoinsCompleted(t, b.Instance)
	require.EqualValues(t, 4, step.calls.Load())
	require.EqualValues(t, 1, b.behind.calls.Load())
	require.EqualValues(t, 1, b.escaped.calls.Load())
}

// FIX-094 T-5: a restored token fails before it has come back to its scope, and the waiting
// one gets the place.
func TestAnUnattachedScopeGivesItsPlaceAway(t *testing.T) {
	inst, ls, node, host := fanOutFixture(t)
	path := instancePath(t, host, scopeSegment(node))
	require.NoError(t, inst.sc.plane.OpenScope(path))

	next := &track{BaseElement: *foundation.MustBaseElement(), instance: inst,
		scopePath: host.scopePath, steps: []*stepInfo{{node: node}}}
	reply := make(chan scopeReply, 1)
	ls.scopes[path] = &scopeEntry{host: host, node: node, parent: host.scopePath,
		awaitAttach: true, queue: []scopeRequest{
			{host: next, node: node, reply: reply, persist: true}}}

	ls.dropUnattached(t.Context(), host)
	require.Len(t, reply, 1)
	require.NoError(t, (<-reply).err)
	require.Same(t, next, ls.scopes[path].host)
	require.True(t, ls.saveDue, "the save of the new scope follows the turn")
}

// FIX-094 T-7: a record shows a token at a Sub-Process, or behind it, and never at a
// Sub-Process that it has left. The next token gets the place in between.
func TestNoRecordBetweenTwoTokens(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	errDef, ok := errorDef(t, "E1").(*events.ErrorEventDefinition)
	require.True(t, ok)

	for name, tc := range map[string]struct {
		end    []options.Option
		caught []flow.EventDefinition
		leave  func(t *testing.T, b atOneBody, step *heldCalls)
	}{
		"the scope is over": {leave: func(_ *testing.T, _ atOneBody, step *heldCalls) { step.release(1) }},
		"a boundary event": {leave: func(t *testing.T, b atOneBody, _ *heldCalls) {
			t.Helper()
			b.fireBoundaryOf(t, 0)
		}},
		"an error": {
			end:    []options.Option{events.WithErrorTrigger(errDef)},
			caught: []flow.EventDefinition{errDef},
			leave:  func(_ *testing.T, _ atOneBody, step *heldCalls) { step.release(1) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			step := holdCalls(1, 2)
			b := tokensAt(t, bodyOf(t, step, tc.end), step, 2, false, tc.caught...)

			tc.leave(t, b, step)
			eventually(t, "the second token runs the body",
				func() bool { return step.calls.Load() == 2 })
			step.release(2)
			requireJoinsCompleted(t, b.Instance)

			owned, records := map[string]bool{}, 0

			for _, doc := range b.store.saved() {
				owner := ""

				for _, r := range doc.Scopes {
					if strings.HasSuffix(r.Path, "/sp-body") {
						owner = r.HostTrack
						owned[owner] = true
						records++
					}
				}

				for _, tr := range doc.Tracks {
					require.False(t, tr.NodeID == "body" && owned[tr.ID] && tr.ID != owner,
						"the first token has left the Sub-Process")
				}
			}

			require.Len(t, owned, 2)
			require.Positive(t, records)
		})
	}
}
