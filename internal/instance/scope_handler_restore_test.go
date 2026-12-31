package instance

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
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

			runs := int32(2)
			if len(tc.opts) > 0 {
				runs++

				fire(t, cp2, 1)
				eventually(t, "the next run doesn't wait for the restored one",
					func() bool { return handled.calls.Load() == runs })
			}

			handled.release(2)
			step.release(1)
			requireJoinsCompleted(t, again)
			require.Equal(t, runs, handled.calls.Load())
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
		entry       scopeEntry
		interrupted bool
		armed       bool
	}{
		"an open one":             {armed: true},
		"an interrupted one":      {interrupted: true},
		"one that has been ended": {entry: scopeEntry{endPending: observability.PhaseCanceled}},
		"one whose work is over":  {entry: scopeEntry{drainPending: true}},
		"a canceled Transaction":  {entry: scopeEntry{aborting: true}},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			s, err := snapshot.New(guarded(t, holdCalls(), handlerOf(t, holdCalls()), true))
			require.NoError(t, err)

			cp := &capturingProducer{procs: map[string]eventproc.EventProcessor{}}
			inst, err := New(s, scope.EmptyDataPath, cpRuntime(t), cp, nil)
			require.NoError(t, err)

			ls, path := newLoopState(inst), inst.sc.root+"/sp-body"
			tc.entry.node = s.Nodes["body"]
			ls.scopes[path] = &tc.entry
			ls.scopeInterrupted[path] = tc.interrupted

			require.NoError(t, ls.armRestoredHandlers(t.Context()))
			require.Equal(t, tc.armed, cp.scopeWatch() != nil)
		})
	}
}

// FIX-093 T-12: a dead letter keeps the scope open behind the interrupting handler. After a
// restart the handler doesn't run a second time.
func TestADeadLetterBehindAHandler(t *testing.T) {
	for name, inSub := range map[string]bool{"root": false, "Sub-Process": true} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var ok atomic.Bool

			handled := holdCalls()
			fails := failsUntil(t, "fails", &ok, errors.New("boom"))
			elems := [][2]flow.Element{
				{startEvent(t, "s"), fails}, {fails, endEvent(t, "e")}}
			p := joinProcess(t, elems...)
			require.NoError(t, p.Add(handlerOf(t, handled)))

			if inSub {
				sub, err := activities.NewSubProcess("body", foundation.WithID("body"))
				require.NoError(t, err)

				fails = failsUntil(t, "fails", &ok, errors.New("boom"))
				wire(t, sub, [2]flow.Element{startEvent(t, "s"), fails},
					[2]flow.Element{fails, endEvent(t, "e")})
				require.NoError(t, sub.Add(handlerOf(t, handled)))
				p = inProcess(t, sub)
			}

			inst, s, store, cp := recordedWith(t, p)
			operate(t, inst, IncidentDrop, openIncident(t, inst))
			fire(t, cp, 1)
			eventually(t, "the handler runs", func() bool { return handled.calls.Load() == 1 })

			doc := recordWith(t, store, func(d *checkpoint.Document) bool {
				return len(d.Interrupted) == 1 && recordedAt(d, "handle") == 0
			})

			again, cp2 := restartWith(t, cpRuntime(t), doc, s)
			served(t, again)
			require.Nil(t, cp2.scopeWatch())
		})
	}
}

// FIX-093 T-13: a step in a nested Sub-Process doesn't obey its cancellation at once. Its
// late end doesn't count in the next run of that scope.
func TestALateEndOfAnInterruptedStep(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	step := holdCalls(1, 2)
	step.deaf = true

	inner := bodyOf(t, step, nil)
	outer, err := activities.NewSubProcess("outer", foundation.WithID("outer"))
	require.NoError(t, err)
	wire(t, outer, [2]flow.Element{startEvent(t, "os"), inner},
		[2]flow.Element{inner, endEvent(t, "oe")})
	require.NoError(t, outer.Add(handlerOf(t, holdCalls())))

	b := tokensAt(t, outer, step, 2, false)
	fire(t, b.p.capturingProducer, 1)
	eventually(t, "the second token runs the step", func() bool {
		return b.behind.calls.Load() == 1 && step.calls.Load() == 2
	})

	step.release(1)
	time.Sleep(30 * time.Millisecond)
	require.EqualValues(t, 1, b.behind.calls.Load())

	step.release(2)
	requireJoinsCompleted(t, b.Instance)
	require.EqualValues(t, 2, b.behind.calls.Load())
}

// FIX-093 T-14: the handlers of a scope are armed in one order, whatever the order in which
// the model gives them.
func TestTheOrderOfHandlers(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for range 20 {
		p := joinProcess(t, [2]flow.Element{startEvent(t, "s"), endEvent(t, "e")})
		for _, id := range []string{"c", "a", "b"} {
			require.NoError(t, p.Add(startedBy(t, id, holdCalls(),
				events.WithConditionalTrigger(mustCondDef(t, always(false))))))
		}

		s, err := snapshot.New(p)
		require.NoError(t, err)
		inst, err := New(s, scope.EmptyDataPath, cpRuntime(t),
			&capturingProducer{procs: map[string]eventproc.EventProcessor{}}, nil)
		require.NoError(t, err)

		ls := newLoopState(inst)
		ls.active = 1 // a token is in the root
		require.NoError(t, ls.armRestoredHandlers(t.Context()))

		order := ""
		for _, w := range ls.conds {
			order += w.handler.handler.ID()
		}

		require.Equal(t, "abc", order)
	}
}

// FIX-093 T-13: the interrupting handler cancels a failed step of its scope too. Nobody can
// retry it, and the instance ends.
func TestAHandlerCancelsAFailedStep(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var ok atomic.Bool

	fails := failsUntil(t, "fails", &ok, errors.New("boom"))
	p := joinProcess(t, [2]flow.Element{startEvent(t, "s"), fails},
		[2]flow.Element{fails, endEvent(t, "e")})
	require.NoError(t, p.Add(handlerOf(t, holdCalls())))

	inst, _, _, cp := recordedWith(t, p)
	openIncident(t, inst)
	fire(t, cp, 1)
	requireJoinsCompleted(t, inst)
}

// FIX-093 T-17: the runs of a non-interrupting handler get new numbers after a restart, also
// if a run that has failed has the highest one.
func TestTheNumbersOfRestoredRuns(t *testing.T) {
	inst, ls := openInstance(t)
	inst.incidents = map[string]*incident{"i": {scopeSeg: "sp-h-7"}, "plain": {}}
	ls.adoptHandlerSeq([]*track{{scopeSeg: "sp-h-3"}, {}})
	require.Equal(t, 7, ls.handlerSeq)
}
