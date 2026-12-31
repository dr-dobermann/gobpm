package instance

import (
	"context"
	"errors"
	"slices"
	"strings"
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
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// startedBy is an Event Sub-Process with one step and the given trigger.
func startedBy(
	t *testing.T, name string, h *heldCalls, trigger options.Option, opts ...options.Option,
) *activities.SubProcess {
	t.Helper()

	es, err := activities.NewSubProcess(name, foundation.WithID(name),
		activities.WithTriggeredByEvent())
	require.NoError(t, err)

	start, err := events.NewStartEvent(name+"-start", append(opts, trigger)...)
	require.NoError(t, err)

	task := h.task(t, name+"-step")
	wire(t, es, [2]flow.Element{start, task}, [2]flow.Element{task, endEvent(t, name+"-end")})

	return es
}

// everyHour is a timer that fires n times.
func everyHour(t *testing.T, n int) options.Option {
	t.Helper()

	return timerOf(t, nil, literal(n), literal(time.Hour))
}

func timerOf(t *testing.T, date, cycle, duration data.FormalExpression) options.Option {
	t.Helper()

	def, err := events.NewTimerEventDefinition(date, cycle, duration)
	require.NoError(t, err)

	return events.WithTimerTrigger(def)
}

func literal[T any](v T) data.FormalExpression {
	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(v)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(v), nil
		})
}

// timerOfRecord tells whether the record has a handler with a timer.
func timerOfRecord(d *checkpoint.Document) *checkpoint.HandlerRecord {
	for i := range d.Handlers {
		if d.Handlers[i].Timer != nil {
			return &d.Handlers[i]
		}
	}

	return nil
}

// FIX-093 T-5: the timer of an Event Sub-Process keeps its deadline, the cycles that are
// left and its last firing over a restart.
func TestATimerOfAHandlerAfterARestart(t *testing.T) {
	for name, tc := range map[string]struct {
		cycles, fired int
		away          time.Duration // how long the engine was down
	}{
		"before it fires":                    {cycles: 1, away: 30 * time.Minute},
		"after its date":                     {cycles: 1, away: 2 * time.Hour},
		"between two cycles":                 {cycles: 3, fired: 1, away: 30 * time.Minute},
		"after the date of the second cycle": {cycles: 3, fired: 1, away: 3 * time.Hour},
		"after its last firing":              {cycles: 2, fired: 2, away: 30 * time.Minute},
	} {
		for where, inSub := range map[string]bool{"root": false, "Sub-Process": true} {
			t.Run(name+", "+where, func(t *testing.T) {
				require.NoError(t, data.CreateDefaultStates())

				step, handled := holdCalls(1), holdCalls()
				h := startedBy(t, "late", handled, everyHour(t, tc.cycles),
					events.WithNonInterrupting())

				_, s, store, cp := recordedWith(t, guarded(t, step, h, inSub))
				eventually(t, "the step runs", func() bool { return step.calls.Load() == 1 })

				var first time.Time

				eventually(t, "the handler is armed", func() bool {
					w := cp.scopeWatch()
					if w != nil {
						first, _, _ = w.TimerDeadlineHint("")
					}

					return w != nil
				})

				for n := range int32(tc.fired) {
					fire(t, cp, 1)
					eventually(t, "the handler runs",
						func() bool { return handled.calls.Load() == n+1 })
				}

				left := tc.cycles - tc.fired
				doc := recordWith(t, store, func(d *checkpoint.Document) bool {
					rec := timerOfRecord(d)

					return rec != nil && rec.Timer.CyclesLeft == left &&
						rec.Fired == (left == 0) && recordedAt(d, "step") == 1
				})

				rec := timerOfRecord(doc)
				require.Equal(t, tc.fired > 0, rec.Timer.Deadline.After(first),
					"every cycle has a deadline of its own")
				rec.Timer.Deadline = rec.Timer.Deadline.Add(-tc.away)

				again, cp2 := restartWith(t, cpRuntime(t), doc, s)
				served(t, again)

				w := cp2.scopeWatch()
				require.Equal(t, left > 0, w != nil)
				require.Equal(t, left > 0, cp2.facts.handlerPhases()[observability.PhaseArmed],
					"a timer that has fired its last time isn't armed")

				if w != nil {
					deadline, cycles, ok := w.TimerDeadlineHint("")
					require.True(t, ok)
					require.Equal(t, left, cycles)
					require.True(t, rec.Timer.Deadline.Equal(deadline))
				}
			})
		}
	}
}

// FIX-093 T-5: the recorded deadline is that of one run of the scope, and the next pass has
// its own.
func TestATimerOfTheNextPassAfterARestart(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	step := holdCalls(1, 2, 3)
	sub, err := activities.NewSubProcess("body", foundation.WithID("body"), loopTimes(t, 2))
	require.NoError(t, err)

	task := step.task(t, "step")
	wire(t, sub, [2]flow.Element{startEvent(t, "s"), task},
		[2]flow.Element{task, endEvent(t, "e")})
	require.NoError(t, sub.Add(startedBy(t, "late", holdCalls(), everyHour(t, 1))))

	_, s, store, _ := recordedWith(t, inProcess(t, sub))
	// the first call must be that of the old instance, which stays held
	eventually(t, "the step runs", func() bool { return step.calls.Load() == 1 })
	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return timerOfRecord(d) != nil && recordedAt(d, "step") == 1
	})

	old := time.Now().Add(time.Minute)
	timerOfRecord(doc).Timer.Deadline = old

	again, cp := restartWith(t, cpRuntime(t), doc, s)
	served(t, again)

	deadline, _, _ := cp.scopeWatch().TimerDeadlineHint("")
	require.True(t, old.Equal(deadline))
	eventually(t, "the step runs again", func() bool { return step.calls.Load() == 2 })
	step.release(2)
	eventually(t, "the next pass runs", func() bool { return step.calls.Load() == 3 })
	served(t, again)

	deadline, _, _ = cp.scopeWatch().TimerDeadlineHint("")
	require.True(t, deadline.After(old.Add(time.Minute)))
}

// FIX-093 T-11: a record of an earlier engine has no handlers, and the timer begins anew.
func TestARecordWithoutHandlers(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	step := holdCalls(1)
	_, s, store, _ := recordedWith(t,
		guarded(t, step, startedBy(t, "late", holdCalls(), everyHour(t, 1)), true))
	eventually(t, "the step runs", func() bool { return step.calls.Load() == 1 })
	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return timerOfRecord(d) != nil && recordedAt(d, "step") == 1
	})

	before := timerOfRecord(doc).Timer.Deadline
	doc.Handlers = nil

	again, cp := restartWith(t, cpRuntime(t), doc, s)
	served(t, again)

	deadline, _, ok := cp.scopeWatch().TimerDeadlineHint("")
	require.True(t, ok)
	require.True(t, deadline.After(before))
}

// FIX-093 T-6: a condition that has fired and stays true doesn't fire again after a
// restart, at an Event Sub-Process and at a boundary event. It does after it was false.
func TestAConditionThatStaysTrue(t *testing.T) {
	for _, boundary := range []bool{false, true} {
		for _, inSub := range []bool{false, true} {
			t.Run(map[bool]string{true: "boundary", false: "handler"}[boundary]+
				map[bool]string{true: " in a Sub-Process", false: " in the root"}[inSub],
				func(t *testing.T) { staysTrue(t, boundary, inSub) })
		}
	}
}

func staysTrue(t *testing.T, boundary, inSub bool) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	var met atomic.Bool

	met.Store(true)

	def := mustCondDef(t, joinCond(func(context.Context, data.Source) bool {
		return met.Load()
	}))
	step, handled := holdCalls(1, 2), holdCalls()

	h := startedBy(t, "watch", handled, events.WithConditionalTrigger(def),
		events.WithNonInterrupting())
	p := guarded(t, step, h, inSub)

	if boundary {
		task := step.task(t, "step")
		elems := [][2]flow.Element{{startEvent(t, "s"), task}, {task, endEvent(t, "e")}}

		be, err := events.NewBoundaryEvent("watch", task, def, false,
			foundation.WithID("watch"))
		require.NoError(t, err)

		elems = append(elems, [2]flow.Element{be, handled.task(t, "watch-step")})

		if inSub {
			sub, err := activities.NewSubProcess("body", foundation.WithID("body"))
			require.NoError(t, err)
			wire(t, sub, elems...)
			p = inProcess(t, sub)
		} else {
			p = joinProcess(t, elems...)
		}
	}

	_, s, store, _ := recordedWith(t, p)
	eventually(t, "the event has fired", func() bool { return handled.calls.Load() == 1 })

	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return recordedAt(d, "step") == 1 && recordedAt(d, "watch") == 0 &&
			recordedAt(d, "watch-step") == 0 &&
			(len(d.Handlers) == 1 && d.Handlers[0].Met ||
				len(d.Boundaries) == 1 && d.Boundaries[0].Met)
	})

	again, _ := restartWith(t, cpRuntime(t), doc, s)
	served(t, again)
	stays(t, "the condition stays true", 1, handled)

	change := func(to bool) {
		met.Store(to)
		again.emit(trackEvent{kind: evDataCommit,
			changes: []data.Change{{Path: "x", Type: data.ValueUpdated}}})
		served(t, again)
	}

	change(false)
	change(true)
	eventually(t, "the event fires again", func() bool { return handled.calls.Load() == 2 })
}

// FIX-093 T-8: the last record before the end has no token. After a restart from it the
// instance completes, and a condition that has become true starts nothing.
func TestARestartAfterTheLastStep(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var met atomic.Bool

	def := mustCondDef(t, joinCond(func(context.Context, data.Source) bool {
		return met.Load()
	}))
	handled := holdCalls()

	inst, s, store, _ := recordedWith(t, guarded(t, holdCalls(),
		startedBy(t, "watch", handled, events.WithConditionalTrigger(def)), false))
	requireJoinsCompleted(t, inst)

	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return d.Status == Active.String() && len(d.Tracks) == 0
	})

	met.Store(true)

	again, cp := restartWith(t, cpRuntime(t), doc, s)
	requireJoinsCompleted(t, again)
	require.Zero(t, handled.calls.Load())
	require.Nil(t, cp.scopeWatch())
}

// FIX-093 T-7: a condition that has become true while the engine was down closes the inner
// scope before its handler would be armed.
func TestAnOuterHandlerAfterARestart(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var met atomic.Bool

	step, handled := holdCalls(1), holdCalls()

	inner, err := activities.NewSubProcess("inner", foundation.WithID("inner"))
	require.NoError(t, err)

	task := step.task(t, "step")
	wire(t, inner, [2]flow.Element{startEvent(t, "i-s"), task},
		[2]flow.Element{task, endEvent(t, "i-e")})
	require.NoError(t, inner.Add(handlerOf(t, holdCalls())))

	outer, err := activities.NewSubProcess("outer", foundation.WithID("outer"))
	require.NoError(t, err)
	wire(t, outer, [2]flow.Element{startEvent(t, "o-s"), inner},
		[2]flow.Element{inner, endEvent(t, "o-e")})
	require.NoError(t, outer.Add(startedBy(t, "watch", handled,
		events.WithConditionalTrigger(mustCondDef(t,
			joinCond(func(context.Context, data.Source) bool { return met.Load() }))))))

	_, s, store, _ := recordedWith(t, inProcess(t, outer))
	eventually(t, "the step runs", func() bool { return step.calls.Load() == 1 })
	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return recordedAt(d, "step") == 1
	})

	met.Store(true)

	again, cp := restartWith(t, cpRuntime(t), doc, s)
	requireJoinsCompleted(t, again)
	require.EqualValues(t, 1, handled.calls.Load())
	require.Nil(t, cp.scopeWatch())
}

// FIX-093 T-8: the interrupting handler has ended and the step that it has interrupted
// still runs. The record has neither, and after a restart nothing starts there anew.
func TestARestartBehindAHandler(t *testing.T) {
	for name, inSub := range map[string]bool{"root": false, "Sub-Process": true} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var met atomic.Bool

			step, handled := holdCalls(1), holdCalls()
			step.deaf = true

			defer step.release(1)

			h := startedBy(t, "watch", handled, events.WithConditionalTrigger(
				mustCondDef(t, joinCond(
					func(context.Context, data.Source) bool { return met.Load() }))))

			first, s, store, _ := recordedWith(t, guarded(t, step, h, inSub))
			eventually(t, "the step runs", func() bool { return step.calls.Load() == 1 })
			met.Store(true)
			first.emit(trackEvent{kind: evDataCommit,
				changes: []data.Change{{Path: "x", Type: data.ValueUpdated}}})
			eventually(t, "the handler runs", func() bool { return handled.calls.Load() == 1 })

			doc := recordWith(t, store, func(d *checkpoint.Document) bool {
				if !inSub {
					return len(d.Tracks) == 0
				}

				return len(d.Tracks) == 1 && recordedAt(d, "body") == 1 &&
					slices.ContainsFunc(d.Scopes, func(r checkpoint.ScopeRecord) bool {
						return strings.HasSuffix(r.Path, "body")
					})
			})

			again, _ := restartWith(t, cpRuntime(t), doc, s)
			requireJoinsCompleted(t, again)
			require.EqualValues(t, 1, handled.calls.Load())
			require.EqualValues(t, 1, step.calls.Load())
		})
	}
}

// FIX-093 T-9: the interrupting boundary event of a Sub-Process wakes the instance while an
// interrupting handler runs there. It is ignored, as without the restart.
func TestAFiredBoundaryBesideAHandler(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	step, handled, escaped := holdCalls(1), holdCalls(1), holdCalls()

	sub, err := activities.NewSubProcess("body", foundation.WithID("body"))
	require.NoError(t, err)

	task := step.task(t, "step")
	wire(t, sub, [2]flow.Element{startEvent(t, "s"), task},
		[2]flow.Element{task, endEvent(t, "e")})
	require.NoError(t, sub.Add(handlerOf(t, handled)))

	p := joinProcess(t, [2]flow.Element{startEvent(t, "p-start"), sub},
		[2]flow.Element{sub, endEvent(t, "p-end")},
		[2]flow.Element{signalBoundary(t, sub), escaped.task(t, "escaped")})

	_, s, store, cp := recordedWith(t, p)
	eventually(t, "the step runs", func() bool { return step.calls.Load() == 1 })
	fire(t, cp, 1)

	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return recordedAt(d, "handle") == 1 && recordedAt(d, "step") == 0
	})

	// the first call is the one that is held, and it has to be this instance's
	eventually(t, "the handler runs", func() bool { return handled.calls.Load() == 1 })

	w, ok := cp.watch().(*boundaryWatch)
	require.True(t, ok)

	again, err := Restore(doc, s, scope.EmptyDataPath, cpRuntime(t),
		&capturingProducer{procs: map[string]eventproc.EventProcessor{}}, nil,
		&PendingTrigger{TrackID: w.host.ID(), EDef: w.def, Boundary: true})
	require.NoError(t, err)
	require.NoError(t, again.Run(t.Context()))

	eventually(t, "the handler runs again", func() bool { return handled.calls.Load() == 2 })
	requireJoinsCompleted(t, again)
	require.Zero(t, escaped.calls.Load())
	step.release(1)
	handled.release(1)
}

// refusing is a producer that takes no handler.
type refusing struct{ capturingProducer }

func (*refusing) RegisterEvent(eventproc.EventProcessor, flow.EventDefinition) error {
	return errors.New("no more events")
}

// FIX-093 T-10: a restored instance whose handler can't be armed gives its record back, and
// a new one ends.
func TestAHandlerThatCannotBeArmed(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	step := holdCalls(1)
	defer step.release(1)

	_, s, store, _ := recordedWith(t, guarded(t, step, handlerOf(t, holdCalls()), false))
	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return recordedAt(d, "step") == 1
	})

	run := func(inst *Instance, err error) *Instance {
		require.NoError(t, err)
		require.NoError(t, inst.Run(t.Context()))
		eventually(t, "the instance has the error", func() bool { return inst.LastErr() != nil })
		require.ErrorContains(t, inst.LastErr(), "no more events")

		return inst
	}

	restored := run(Restore(doc, s, scope.EmptyDataPath, cpRuntime(t), &refusing{}, nil, nil))
	eventually(t, "the record is given back", func() bool {
		select {
		case <-restored.lost:
			return true
		default:
			return false
		}
	})

	fresh := run(New(s, scope.EmptyDataPath, cpRuntime(t), &refusing{}, nil))
	<-fresh.Done()
	require.Equal(t, Terminated, fresh.State())
}

// A timer whose expression fails says so, whether its deadline or its period is asked.
func TestATimerOfAHandlerThatFails(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	fails := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(time.Hour)),
		func(context.Context, data.Source) (data.Value, error) {
			return nil, errors.New("no period")
		})

	h := startedBy(t, "late", holdCalls(), timerOf(t, nil, literal(2), fails))
	s, err := snapshot.New(guarded(t, holdCalls(), h, false))
	require.NoError(t, err)
	inst, err := New(s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil)
	require.NoError(t, err)

	ls := newLoopState(inst)
	_, def, ok := triggeredStartOf(h)
	require.True(t, ok)

	w := &scopeHandlerWatch{inst: inst, handler: h, def: def}
	require.ErrorContains(t, ls.planHandler(w, checkpoint.HandlerRecord{}), "no period")
	require.ErrorContains(t, ls.planHandler(w, checkpoint.HandlerRecord{
		Timer: &checkpoint.TimerDescriptor{Deadline: time.Now(), CyclesLeft: 2},
	}), "no period")
}

// FIX-093 T-1: an incident is work that is left. The Event Sub-Processes of its scope are
// armed after a restart, although no token runs.
func TestAHandlerBesideAnIncidentAfterARestart(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var ok atomic.Bool

	handled := holdCalls()
	fails := failsUntil(t, "fails", &ok, errors.New("boom"))
	p := joinProcess(t, [2]flow.Element{startEvent(t, "s"), fails},
		[2]flow.Element{fails, endEvent(t, "e")})
	require.NoError(t, p.Add(handlerOf(t, handled)))

	_, s, store, _ := recordedWith(t, p)
	doc := recordWith(t, store, func(d *checkpoint.Document) bool {
		return len(d.Incidents) == 1 && len(d.Tracks) == 0
	})

	again, cp := restartWith(t, cpRuntime(t), doc, s)
	fire(t, cp, 1)
	eventually(t, "the handler runs", func() bool { return handled.calls.Load() == 1 })
	require.NoError(t, again.LastErr())
}
