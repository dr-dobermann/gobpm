package instance

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// restartWith restores the record on an engine whose producer has the armed handlers.
func restartWith(
	t *testing.T, rt renv.EngineRuntime, doc *checkpoint.Document, s *snapshot.Snapshot,
) (*Instance, *capturingProducer) {
	t.Helper()

	cp := &capturingProducer{procs: map[string]eventproc.EventProcessor{}}
	inst, err := Restore(doc, s, scope.EmptyDataPath, rt, cp, nil, nil)
	require.NoError(t, err)
	inst.AddObserver(cp.facts.record)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst, cp
}

// recordWith waits for a record that fits and returns it.
func recordWith(
	t *testing.T, store *savesStore, fits func(*checkpoint.Document) bool,
) *checkpoint.Document {
	t.Helper()

	var doc *checkpoint.Document

	eventually(t, "the record is written", func() bool {
		for _, d := range slices.Backward(store.saved()) {
			if fits(d) {
				doc = d

				return true
			}
		}

		return false
	})

	return doc
}

// served waits until the loop has begun to serve requests: everything is armed then.
func served(t *testing.T, inst *Instance) {
	t.Helper()

	_, _, err := inst.AdHocView(t.Context(), "none")
	require.Error(t, err)
}

// guarded is a process with one step beside the handler, in the root or in a Sub-Process.
func guarded(
	t *testing.T, step *heldCalls, h *activities.SubProcess, inSub bool,
) *process.Process {
	t.Helper()

	task := step.task(t, "step")
	elems := [][2]flow.Element{{startEvent(t, "s"), task}, {task, endEvent(t, "e")}}

	if !inSub {
		p := joinProcess(t, elems...)
		require.NoError(t, p.Add(h))

		return p
	}

	sub, err := activities.NewSubProcess("body", foundation.WithID("body"))
	require.NoError(t, err)
	wire(t, sub, elems...)
	require.NoError(t, sub.Add(h))

	return inProcess(t, sub)
}

// recordedWith runs an instance that saves its records, with the producer of its handlers.
func recordedWith(
	t *testing.T, p *process.Process,
) (*Instance, *snapshot.Snapshot, *savesStore, *capturingProducer) {
	t.Helper()

	s, err := snapshot.New(p)
	require.NoError(t, err)

	rt := cpRuntime(t)
	store := &savesStore{Repository: rt.Repository()}
	cp := &capturingProducer{procs: map[string]eventproc.EventProcessor{}}
	inst, err := New(s, scope.EmptyDataPath, savesRuntime{rt, store}, cp, nil,
		WithCheckpointing("engine-A", "engine-A", time.Minute))
	require.NoError(t, err)
	store.inst = inst

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst, s, store, cp
}

// FIX-093 T-1: the Event Sub-Process of an open Sub-Process is armed again after a restart.
// It ends a standstill, which is no deadlock as long as it may come.
func TestAHandlerOfARestoredScope(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	handled := holdCalls()
	sub := leaving(t, holdCalls(), holdCalls(), always(true), "body")
	require.NoError(t, sub.Add(handlerOf(t, handled)))

	_, s, store, _ := recorded(t, inProcess(t, sub))
	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return recordedAt(d, "join") == 1 && len(d.Tracks) == 2
	})

	inst, cp := restartWith(t, endsDeadlocks{cpRuntime(t)}, doc, s)
	eventually(t, "the scope stands still",
		func() bool { return len(cp.facts.stalled()) == 1 })
	fire(t, cp, 1)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, handled.calls.Load())
	require.Empty(t, cp.facts.deadlocked())
}

// FIX-093 T-2, T-3: while an interrupting Event Sub-Process runs, no Event Sub-Process of
// its scope is armed, also after a restart; beside one that doesn't interrupt it is.
func TestARestartWhileAHandlerRuns(t *testing.T) {
	for name, tc := range map[string]struct {
		opts  []bool
		inSub bool
	}{
		"interrupting, in a Sub-Process":     {inSub: true},
		"interrupting, in the root":          {},
		"non-interrupting, in a Sub-Process": {opts: []bool{true}, inSub: true},
		"non-interrupting, in the root":      {opts: []bool{true}},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			step, handled := holdCalls(1), holdCalls(1, 2)
			_, s, store, cp := recordedWith(t,
				guarded(t, step, handlerOf(t, handled, tc.opts...), tc.inSub))
			eventually(t, "the step runs", func() bool { return step.calls.Load() == 1 })
			fire(t, cp, 1)
			eventually(t, "the handler runs", func() bool { return handled.calls.Load() == 1 })

			steps := 0
			if len(tc.opts) > 0 {
				steps = 1
			}

			doc := recordWith(t, store, func(d *checkpoint.Document) bool {
				return recordedAt(d, "handle") == 1 && recordedAt(d, "step") == steps
			})

			again, cp2 := restartWith(t, cpRuntime(t), doc, s)
			require.Empty(t, doc.Handlers, "a signal has nothing to record")
			eventually(t, "the handler runs again",
				func() bool { return handled.calls.Load() == 2 })

			served(t, again)
			require.Equal(t, len(tc.opts) > 0, cp2.scopeWatch() != nil)

			handled.release(2)
			step.release(1)
			requireJoinsCompleted(t, again)
			require.EqualValues(t, 2, handled.calls.Load())
		})
	}
}

// FIX-093 T-4: every pass of a Sub-Process may be interrupted once.
func TestAHandlerInterruptsEveryPass(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	step, handled := holdCalls(1, 2), holdCalls()
	sub, err := activities.NewSubProcess("body", foundation.WithID("body"), loopTimes(t, 2))
	require.NoError(t, err)

	st := step.task(t, "step")
	wire(t, sub, [2]flow.Element{startEvent(t, "s"), st}, [2]flow.Element{st, endEvent(t, "e")})
	require.NoError(t, sub.Add(handlerOf(t, handled)))

	inst, cp := startJoins(t, inProcess(t, sub))

	for pass := int32(1); pass <= 2; pass++ {
		eventually(t, "the step runs", func() bool { return step.calls.Load() == pass })
		fire(t, cp, 1)
		eventually(t, "the handler runs", func() bool { return handled.calls.Load() == pass })
	}

	requireJoinsCompleted(t, inst)
}

// FIX-093 T-1: which restored scopes get their Event Sub-Processes back.
func TestTheRestoredScopesWithHandlers(t *testing.T) {
	for name, tc := range map[string]struct {
		entry scopeEntry
		runs  func(t *testing.T) flow.Node
		inc   *incident // of an interrupting handler
		armed bool
	}{
		"an open one":               {armed: true},
		"one that has been ended":   {entry: scopeEntry{endPending: observability.PhaseCanceled}},
		"one whose work is over":    {entry: scopeEntry{drainPending: true}},
		"a canceled Transaction":    {entry: scopeEntry{aborting: true}},
		"beside a handler":          {runs: func(t *testing.T) flow.Node { return handlerOf(t, holdCalls()) }},
		"beside a failed handler":   {inc: &incident{}},
		"beside a dead letter":      {inc: &incident{state: incidentDeadLettered}},
		"beside a resolved one":     {inc: &incident{state: incidentResolved}, armed: true},
		"beside one of an old run":  {inc: &incident{scopeGone: true}, armed: true},
		"beside a compensation":     {runs: compensationHandler, armed: true},
		"beside a parallel handler": {runs: func(t *testing.T) flow.Node { return handlerOf(t, holdCalls(), true) }, armed: true},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			sub, err := activities.NewSubProcess("body", foundation.WithID("body"))
			require.NoError(t, err)

			step := holdCalls().task(t, "step")
			wire(t, sub, [2]flow.Element{startEvent(t, "s"), step},
				[2]flow.Element{step, endEvent(t, "e")})
			require.NoError(t, sub.Add(handlerOf(t, holdCalls())))

			s, err := snapshot.New(inProcess(t, sub))
			require.NoError(t, err)

			cp := &capturingProducer{procs: map[string]eventproc.EventProcessor{}}
			inst, err := New(s, scope.EmptyDataPath, cpRuntime(t), cp, nil)
			require.NoError(t, err)

			ls, path := newLoopState(inst), inst.sc.root+"/sp-body"
			tc.entry.node = sub
			ls.scopes[path] = &tc.entry

			if tc.inc != nil {
				tc.inc.node, tc.inc.scopePath = handlerOf(t, holdCalls()), path
				gone := &incident{node: tc.inc.node, scopePath: path + "/sp-gone"}
				inst.incidents = map[string]*incident{"i": tc.inc, "gone": gone}
			}

			var tt []*track
			if tc.runs != nil {
				tt = []*track{{scopePath: path, steps: []*stepInfo{{node: tc.runs(t)}}}}
			}

			ls.markInterrupted(tt)

			require.NoError(t, ls.armRestoredHandlers(t.Context()))
			require.Equal(t, tc.armed, cp.scopeWatch() != nil)
			require.NotContains(t, ls.scopeInterrupted, path+"/sp-gone")
		})
	}
}

// compensationHandler is an Event Sub-Process that undoes its Sub-Process.
func compensationHandler(t *testing.T) flow.Node {
	t.Helper()

	es, err := activities.NewSubProcess("undo", activities.WithTriggeredByEvent())
	require.NoError(t, err)

	def, err := events.NewCompensationEventDefinition(nil, true)
	require.NoError(t, err)
	start, err := events.NewStartEvent("undo-start", events.WithCompensationTrigger(def))
	require.NoError(t, err)
	require.NoError(t, es.Add(start))

	return es
}
