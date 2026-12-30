package instance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// A compensation handler that fails or is canceled (ADR-026, §2.11).

var errUndo = errors.New("the undo is broken")

// undoing remembers the calls of the handlers in their order. A handler with an error in
// fail returns it, one in hold waits until it is let go or canceled.
type undoing struct {
	fail  map[string]error
	hold  map[string]bool
	calls []string
	mu    sync.Mutex
}

func (u *undoing) call(ctx context.Context, name string, r service.DataReader) error {
	seen := ""
	if d, err := r.GetData("x"); err == nil {
		seen = fmt.Sprintf(" x=%v", d.Value().Get(ctx))
	}

	u.mu.Lock()
	u.calls = append(u.calls, name+seen)
	err := u.fail[name]
	u.mu.Unlock()

	for u.held(name) {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-time.After(time.Millisecond):
		}
	}

	return err
}

func (u *undoing) held(name string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()

	return u.hold[name]
}

func (u *undoing) repair() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fail, u.hold = nil, nil
}

// letGo ends the calls that are held.
func (u *undoing) letGo() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.hold = nil
}

func (u *undoing) order() string {
	u.mu.Lock()
	defer u.mu.Unlock()

	return strings.Join(u.calls, ", ")
}

func (u *undoing) task(
	t *testing.T, name string, opts ...options.Option,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(name, func(
		ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		return nil, u.call(ctx, name, r)
	})
	require.NoError(t, err)
	st, err := activities.NewServiceTask(name, op,
		append(opts, activities.WithoutParams())...)
	require.NoError(t, err)

	return st
}

// undoable adds the steps a, b and c to the container, one after another between start and
// last. Each has a handler: "undo a" and so on. The handlers are returned.
func (u *undoing) undoable(
	t *testing.T, c elementAdder, start flow.Element, last ...flow.Element,
) map[string]*activities.ServiceTask {
	t.Helper()

	handlers := map[string]*activities.ServiceTask{}
	steps := []flow.Element{start}
	guards := []flow.Element{}

	for _, name := range []string{"a", "b", "c"} {
		step := hitTask(t, name, &atomic.Int32{}, "", 0)
		h := u.task(t, "undo "+name, activities.WithCompensation())
		handlers[name] = h
		steps = append(steps, step)
		guards = append(guards, guardWith(t, step, h)...)
	}

	steps = append(steps, last...)

	var ff [][2]flow.Element
	for i, s := range steps[1:] {
		ff = append(ff, [2]flow.Element{steps[i], s})
	}

	wire(t, c, ff...)

	for _, g := range guards {
		require.NoError(t, c.Add(g))
	}

	return handlers
}

// launched starts an instance and doesn't wait for its end.
func launched(t *testing.T, p *process.Process) (*Instance, *obsRecorder) {
	t.Helper()

	s, err := snapshot.New(p)
	require.NoError(t, err)
	inst, err := New(s, scope.EmptyDataPath, enginert.Default(),
		&capturingProducer{procs: map[string]eventproc.EventProcessor{}}, nil)
	require.NoError(t, err)

	rec := &obsRecorder{}
	inst.AddObserver(rec.record)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst, rec
}

// compStory is what the facts tell of the activities, one after another: "c Compensating".
func compStory(rec *obsRecorder) string {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	var out []string

	for _, f := range rec.events {
		if f.Kind == observability.KindCompensation && f.NodeName != "" &&
			f.Phase != observability.PhaseEligible &&
			f.Phase != observability.PhaseFolded {
			out = append(out, f.NodeName+" "+string(f.Phase))
		}
	}

	return strings.Join(out, ", ")
}

const (
	allUndone = "c Compensating, c Compensated, b Compensating, b Compensated, " +
		"a Compensating, a Compensated"
	allCalled = "undo c x=1, undo c x=1, undo b x=1, undo a x=1"
)

// withThrow is a process that completes a, b and c, changes x and compensates them.
func withThrow(t *testing.T, u *undoing, wait bool) *process.Process {
	t.Helper()

	p := processWith(t, map[string]int{"x": 1})
	u.undoable(t, p, startEvent(t, "s"), put(t, "x", 2),
		compThrow(t, "throw", nil, wait), endEvent(t, "e"))

	return p
}

// FIX-072 T-1, T-2 and T-8: a handler fails. The others wait for the operator, and the
// thrower with them if it waits at all.
func TestAFailedHandlerHoldsItsSweep(t *testing.T) {
	for _, wait := range []bool{true, false} {
		for _, op := range []IncidentOp{IncidentRetry, IncidentResolve} {
			t.Run(fmt.Sprintf("wait %v, operation %v", wait, op), func(t *testing.T) {
				u := &undoing{fail: map[string]error{"undo c": errUndo}}
				inst, rec := launched(t, withThrow(t, u, wait))
				id := openIncident(t, inst)
				require.Equal(t, "undo c x=1", u.order())
				require.Equal(t, "c Compensating", compStory(rec))

				// the second attempt fails too
				operate(t, inst, IncidentRetry, id)
				eventually(t, "the incident takes operations again", func() bool {
					return inst.IncidentViews()[0].Attempts == 2
				})

				want := "undo c x=1, " + allCalled
				if op == IncidentResolve {
					want = allCalled
				}

				u.repair()
				operate(t, inst, op, id)
				require.Equal(t, Completed, ended(t, inst))
				require.Equal(t, want, u.order())
				require.Equal(t, allUndone, compStory(rec))
			})
		}
	}
}

// FIX-072 T-2: the operator gives the handler up. The sweep stays where it is until the
// instance is canceled.
func TestAGivenUpHandlerKeepsItsSweep(t *testing.T) {
	u := &undoing{fail: map[string]error{"undo c": errUndo}}
	inst, rec := launched(t, withThrow(t, u, true))
	operate(t, inst, IncidentDrop, openIncident(t, inst))
	require.Equal(t, Active, inst.State())

	inst.Cancel()
	require.Equal(t, Terminated, ended(t, inst))
	require.Equal(t, "undo c x=1", u.order())
	require.Equal(t, "c Compensating, c Terminated, a Discarded, b Discarded", compStory(rec))
}

// transaction is a process with a Transaction that completes a, b and c and is canceled.
// The boundary events of code lead to "caught"; the Cancel boundary leads to "canceled".
func transaction(
	t *testing.T, u *undoing, code string, inside ...flow.Element,
) (p *process.Process, out *undoing) {
	t.Helper()

	out = &undoing{}
	tx, err := activities.NewSubProcess("tx", activities.WithTransaction())
	require.NoError(t, err)

	cancelDef, err := events.NewCancelEventDefinition()
	require.NoError(t, err)
	stop, err := events.NewEndEvent("stop", events.WithCancelTrigger(cancelDef))
	require.NoError(t, err)
	u.undoable(t, tx, startEvent(t, "ts"), stop)

	for _, e := range inside {
		require.NoError(t, tx.Add(e))
	}

	onCancel, err := events.NewBoundaryEvent("on-cancel", tx, cancelDef, true)
	require.NoError(t, err)
	flows := [][2]flow.Element{
		{startEvent(t, "s"), tx}, {tx, out.task(t, "completed")},
		{onCancel, out.task(t, "canceled")},
	}

	if code != "" {
		onErr, err := events.NewBoundaryEvent("on-error", tx, catching(t, code), true)
		require.NoError(t, err)
		flows = append(flows, [2]flow.Element{onErr, out.task(t, "caught")})
	}

	return processWith(t, map[string]int{"x": 1}, flows...), out
}

// FIX-072 T-3: a Transaction isn't canceled until all its handlers are done.
func TestATransactionWaitsForItsHandlers(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	u := &undoing{fail: map[string]error{"undo c": errUndo}}
	p, out := transaction(t, u, "")
	inst, rec := launched(t, p)
	id := openIncident(t, inst)
	require.Empty(t, out.order())

	u.repair()
	operate(t, inst, IncidentRetry, id)
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "canceled x=1", out.order())
	require.Equal(t, allUndone, compStory(rec))
}

// FIX-072 T-12: the abort of a Transaction meets another sweep, which waits for an incident.
// It waits too, also after a restart, and a second Cancel changes nothing.
func TestAnAbortWaitsForAnotherSweep(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for _, twice := range []bool{false, true} {
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("two cancels %v, restarted %v", twice, restarted),
				func(t *testing.T) {
					abortBesideASweep(t, twice, restarted)
				})
		}
	}
}

func abortBesideASweep(t *testing.T, twice, restarted bool) {
	t.Helper()

	cancelDef, err := events.NewCancelEventDefinition()
	require.NoError(t, err)

	cancelEnd := func(name string) flow.Element {
		t.Helper()

		end, err := events.NewEndEvent(name, events.WithCancelTrigger(cancelDef))
		require.NoError(t, err)

		return end
	}

	u, out := &undoing{fail: map[string]error{"undo c": errUndo}}, &undoing{}
	gate, split := holdCalls(1), fork(t)
	tx, err := activities.NewSubProcess("tx", activities.WithTransaction())
	require.NoError(t, err)

	// the first sweep is that of a throw which doesn't wait, or that of a Cancel
	first := []flow.Element{split, compThrow(t, "throw", nil, false), endEvent(t, "te")}
	if twice {
		first = []flow.Element{split, cancelEnd("stop")}
	}

	u.undoable(t, tx, startEvent(t, "ts"), first...)
	wire(t, tx, [2]flow.Element{gate.task(t, "gate"), cancelEnd("stop 2")})
	linkAll(t, [2]flow.Element{split, find(t, tx, "gate")})

	onCancel, err := events.NewBoundaryEvent("on-cancel", tx, cancelDef, true)
	require.NoError(t, err)
	inst, s, store, stop := recorded(t, processWith(t, map[string]int{"x": 1},
		[2]flow.Element{startEvent(t, "s"), tx}, [2]flow.Element{tx, out.task(t, "completed")},
		[2]flow.Element{onCancel, out.task(t, "canceled")}))

	id := openIncident(t, inst)
	eventually(t, "the gate is reached", func() bool { return gate.calls.Load() == 1 })

	before := len(store.saved())

	gate.release(1)
	eventually(t, "the Cancel is recorded", func() bool { return len(store.saved()) > before })
	require.Never(t, func() bool { return out.order() != "" || inst.State() != Active },
		50*time.Millisecond, 5*time.Millisecond)
	require.Equal(t, "undo c x=1", u.order())

	u.repair()

	if restarted {
		docs := store.saved()
		stop()
		require.Equal(t, Completed, ended(t, afterRestart(t, docs[len(docs)-1], s)))
	} else {
		operate(t, inst, IncidentRetry, id)
		require.Equal(t, Completed, ended(t, inst))
	}

	require.Equal(t, allCalled, u.order())
	require.Equal(t, "canceled x=1", out.order())
}

// FIX-072 T-12: the operator resolves the incident for which an abort waits. No event of a
// track follows, and the abort goes on all the same.
func TestAnAbortGoesOnAfterAResolution(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	cancelDef, err := events.NewCancelEventDefinition()
	require.NoError(t, err)
	stop, err := events.NewEndEvent("stop", events.WithCancelTrigger(cancelDef))
	require.NoError(t, err)

	u, out := &undoing{fail: map[string]error{"undo a": errUndo}}, &undoing{}
	tx, err := activities.NewSubProcess("tx", activities.WithTransaction())
	require.NoError(t, err)
	u.undoable(t, tx, startEvent(t, "ts"), compThrow(t, "throw", nil, false), stop)

	onCancel, err := events.NewBoundaryEvent("on-cancel", tx, cancelDef, true)
	require.NoError(t, err)
	inst, rec := launched(t, processWith(t, map[string]int{"x": 1},
		[2]flow.Element{startEvent(t, "s"), tx}, [2]flow.Element{tx, out.task(t, "completed")},
		[2]flow.Element{onCancel, out.task(t, "canceled")}))

	id := openIncident(t, inst)
	eventually(t, "the Transaction is being canceled", func() bool {
		return len(compFacts(rec, observability.PhaseThrown)) == 2
	})
	operate(t, inst, IncidentResolve, id)
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "canceled x=1", out.order())
}

// FIX-072 T-21: an Event Sub-Process catches the error for which an abort waits. The abort
// is over, and the Transaction completes.
func TestAWaitingAbortIsBrokenOff(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	cancelDef, err := events.NewCancelEventDefinition()
	require.NoError(t, err)
	stop, err := events.NewEndEvent("stop", events.WithCancelTrigger(cancelDef))
	require.NoError(t, err)

	u := &undoing{fail: map[string]error{"undo c": &events.BpmnError{Code: "E"}},
		hold: map[string]bool{"undo c": true}}
	tx, err := activities.NewSubProcess("tx", activities.WithTransaction())
	require.NoError(t, err)
	u.undoable(t, tx, startEvent(t, "ts"), compThrow(t, "throw", nil, false), stop)
	require.NoError(t, tx.Add(eventSub(t, "rescue", onError(t, "E"),
		compThrow(t, "again", nil, true))))

	out := &undoing{}
	onCancel, err := events.NewBoundaryEvent("on-cancel", tx, cancelDef, true)
	require.NoError(t, err)

	inst, rec := launched(t, processWith(t, map[string]int{"x": 1},
		[2]flow.Element{startEvent(t, "s"), tx}, [2]flow.Element{tx, out.task(t, "completed")},
		[2]flow.Element{onCancel, out.task(t, "canceled")}))

	eventually(t, "the Transaction is being canceled", func() bool {
		return len(compFacts(rec, observability.PhaseThrown)) == 2
	})
	u.letGo()
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "completed x=1", out.order())
	require.Equal(t, "c Compensating, c Failed, b Compensating, b Compensated, "+
		"a Compensating, a Compensated", compStory(rec))
}

// FIX-072 T-13: the last handler succeeds at the second attempt. That ends the Transaction,
// and its incident is resolved, not overtaken.
func TestTheLastHandlerResolvesItsIncident(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	u := &undoing{fail: map[string]error{"undo a": errUndo}}
	p, out := transaction(t, u, "")
	inst, _ := launched(t, p)
	id := openIncident(t, inst)
	u.repair()
	operate(t, inst, IncidentRetry, id)
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "canceled x=1", out.order())
	require.Equal(t, incidentResolved.String(), inst.IncidentViews()[0].State)
}

// FIX-072 T-14: a throw in the handler of a Sub-Process compensates what was completed in
// that Sub-Process, also after a restart, and a scope-wide throw around it doesn't.
func TestAHandlerCompensatesItsSubProcess(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for _, failed := range []string{"", "first", "undo b"} {
		for _, throws := range []bool{false, true} {
			restarted := failed == "first" || failed != "" && throws

			t.Run(fmt.Sprintf("restarted at %q, throws %v", failed, throws),
				func(t *testing.T) {
					u := &undoing{fail: map[string]error{failed: errUndo}}

					steps := []flow.Element{u.task(t, "first")}
					if throws {
						steps = append(steps, compThrow(t, "inner throw", nil, true))
					}

					sub, err := activities.NewSubProcess("sub")
					require.NoError(t, err)
					u.undoable(t, sub, startEvent(t, "ss"), endEvent(t, "se"))
					require.NoError(t, sub.Add(eventSub(t, "h", onCompensation(t), steps...)))

					p := processWith(t, map[string]int{"x": 1})
					chain(t, p, startEvent(t, "s"), sub, compThrow(t, "throw", nil, true),
						// the handler has decided about a, nobody undoes it later
						compThrow(t, "late", find(t, sub, "a").(flow.ActivityNode), true))

					inst, s, store, stop := recorded(t, p)

					want := "first x=1"
					if restarted {
						openIncident(t, inst)
						eventually(t, "the sweep is recorded", func() bool {
							docs := store.saved()

							return len(docs) > 0 && len(docs[len(docs)-1].Sweeps) == 1
						})

						docs := store.saved()
						stop()
						u.repair()
						inst = afterRestart(t, docs[len(docs)-1], s)

						if failed == "undo b" {
							want += ", undo c x=1, undo b x=1"
						}

						want += ", first x=1"
					}

					if throws {
						want += ", undo c x=1, undo b x=1, undo a x=1"
					}

					require.Equal(t, Completed, ended(t, inst))
					require.Equal(t, want, u.order())
				})
		}
	}
}

// FIX-072 T-14: the handler has completed a step that has a handler too. Only a targeted
// throw compensates it, and else it is discarded.
func TestAHandlerHasAStepOfItsOwn(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	const undone = "c Compensating, c Compensated, b Compensating, b Compensated, " +
		"a Compensating, a Compensated"

	for name, want := range map[string]string{
		"no throw":   "sub Compensating, own Discarded, sub Compensated",
		"scope-wide": "sub Compensating, " + undone + ", own Discarded, sub Compensated",
		"targeted": "sub Compensating, own Compensating, own Compensated, " +
			"sub Compensated",
	} {
		t.Run(name, func(t *testing.T) {
			u := &undoing{}
			sub, err := activities.NewSubProcess("sub")
			require.NoError(t, err)
			u.undoable(t, sub, startEvent(t, "ss"), endEvent(t, "se"))

			own := u.task(t, "own")
			steps := []flow.Element{own}

			switch name {
			case "scope-wide":
				steps = append(steps, compThrow(t, "inner throw", nil, true))
			case "targeted":
				steps = append(steps, compThrow(t, "inner throw", own, true))
			}

			h := eventSub(t, "h", onCompensation(t), steps...)
			for _, g := range guardWith(t, own,
				u.task(t, "undo own", activities.WithCompensation())) {
				require.NoError(t, h.Add(g))
			}

			require.NoError(t, sub.Add(h))

			p := processWith(t, map[string]int{"x": 1})
			chain(t, p, startEvent(t, "s"), sub, compThrow(t, "throw", nil, true))

			inst, rec := launched(t, p)
			require.Equal(t, Completed, ended(t, inst))
			require.Equal(t, want, compStory(rec))
		})
	}
}

// FIX-072 T-15: a boundary event of a handler fires while its incident is open. The handler
// is over, and the sweep goes on.
func TestABoundaryOvertakesTheIncidentOfAHandler(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	sig, err := events.NewSignal("skip", nil)
	require.NoError(t, err)
	skip := events.MustSignalEventDefinition(sig)

	u := &undoing{fail: map[string]error{"undo c": errUndo}}
	p := processWith(t, map[string]int{"x": 1})
	hh := u.undoable(t, p, startEvent(t, "s"),
		compThrow(t, "throw", nil, true), endEvent(t, "e"))
	bev, err := events.NewBoundaryEvent("on-skip", hh["c"], skip, true)
	require.NoError(t, err)
	wire(t, p, [2]flow.Element{bev, u.task(t, "instead")})

	inst, rec := launched(t, p)
	openIncident(t, inst)
	w := inst.parentEventProducer.(*capturingProducer).watch()
	require.NotNil(t, w)
	require.NoError(t, w.ProcessEvent(t.Context(), skip))
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "c Compensating, c Terminated, b Compensating, b Compensated, "+
		"a Compensating, a Compensated", compStory(rec))
}

// FIX-072 T-17: a throw in an Event Sub-Process that names an activity in it finds it there.
func TestAThrowNamesAnActivityOfItsHandler(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	u := &undoing{}
	inner := hitTask(t, "inner", &atomic.Int32{}, "", 0)
	rescue := eventSub(t, "rescue", onError(t, "E"), inner, compThrow(t, "one", inner, true))

	for _, e := range guardWith(t, inner,
		u.task(t, "undo inner", activities.WithCompensation())) {
		require.NoError(t, rescue.Add(e))
	}

	p := processWith(t, nil, [2]flow.Element{startEvent(t, "s"), failing(t, "E")})
	require.NoError(t, p.Add(rescue))

	inst, _ := launched(t, p)
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "undo inner", u.order())
}

// FIX-072 T-18: an Error End Event in a handler ends the instance, and the handler has
// failed.
func TestAnErrorEndInAHandler(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	h, err := activities.NewSubProcess("h", activities.WithTriggeredByEvent())
	require.NoError(t, err)
	start, err := events.NewStartEvent("h-start", onCompensation(t)...)
	require.NoError(t, err)
	end, err := events.NewEndEvent("h-end", events.WithErrorTrigger(catching(t, "E")))
	require.NoError(t, err)
	wire(t, h, [2]flow.Element{start, end})

	sub := compensatedSub(t, h)
	p := processWith(t, nil)
	chain(t, p, startEvent(t, "s"), sub, compThrow(t, "throw", sub, true))

	inst, rec := launched(t, p)
	require.Equal(t, Terminated, ended(t, inst))
	require.Error(t, inst.LastErr())
	require.Equal(t, "body Compensating, body Failed", compStory(rec))
}

// FIX-072 T-19: an interrupting Event Sub-Process closes a Sub-Process, and what was
// completed in it can't be compensated any more, before the handler goes on.
func TestAnInterruptedSubProcessLosesItsLedger(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	u, gate := &undoing{}, holdCalls(1)
	sub, err := activities.NewSubProcess("sub")
	require.NoError(t, err)
	u.undoable(t, sub, startEvent(t, "ss"), gate.task(t, "gate"), endEvent(t, "se"))

	split, held := fork(t), holdCalls(1)
	wait := held.task(t, "wait")
	p := processWith(t, nil, [2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, sub}, [2]flow.Element{split, wait},
		[2]flow.Element{wait, escalateEnd(t, "S")})

	after := holdCalls(1)
	require.NoError(t, p.Add(eventSub(t, "rescue", onEscalation(t, true), after.task(t, "after"))))

	inst, rec := launched(t, p)
	eventually(t, "the Sub-Process runs", func() bool { return gate.calls.Load() == 1 })
	held.release(1)
	eventually(t, "the handler runs", func() bool { return after.calls.Load() == 1 })
	require.Equal(t, "a Discarded, b Discarded, c Discarded", compStory(rec))
	after.release(1)
	require.Equal(t, Completed, ended(t, inst))
}

// FIX-072 T-20: two handlers of one activity at once have an incident each.
func TestTwoHandlersOfOneActivity(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	host := inst.tracks[firstTrackID(inst)]
	inc := &incident{nodeID: host.currentStep().node.ID(), scopePath: host.scopePath,
		trackID: "another", state: incidentOpen}
	inst.incidents = map[string]*incident{"i": inc}
	require.Same(t, inc, ls.incidentToRearm(host))

	ls.watchers[host.ID()] = []*boundaryWatch{{boundary: &events.BoundaryEvent{}}}
	require.Len(t, ls.boundaryRecords(), 1)

	ls.sweeps[host.ID()] = &sweepRun{sweep: &compSweep{path: inst.sc.root}}
	require.True(t, ls.awaitsArm(), "the record leaves the incident out")
	require.Nil(t, ls.incidentToRearm(host))
	require.Empty(t, ls.boundaryRecords(), "the handler runs anew and arms its own")

	inc.trackID = host.ID()
	require.Same(t, inc, ls.incidentToRearm(host))
}

// FIX-072 T-4: a boundary event of the scope catches the error of a handler. The scope
// ends, and the facts name what wasn't undone.
func TestAnErrorOfAHandlerEndsItsScope(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	u := &undoing{fail: map[string]error{"undo c": &events.BpmnError{Code: "E"}}}
	p, out := transaction(t, u, "E")
	inst, rec := launched(t, p)
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "caught x=1", out.order())
	require.Equal(t, "c Compensating, c Failed, a Discarded, b Discarded", compStory(rec))
	require.Empty(t, inst.IncidentViews())
}

// FIX-072 T-5: an Event Sub-Process inside the scope catches the error and compensates the
// rest. The Transaction isn't canceled any more, and completes.
func TestAnInlineHandlerCompensatesTheRest(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	u := &undoing{fail: map[string]error{"undo c": &events.BpmnError{Code: "E"}}}
	rescue := eventSub(t, "rescue", onError(t, "E"), compThrow(t, "again", nil, true))
	p, out := transaction(t, u, "", rescue)
	inst, rec := launched(t, p)
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "completed x=1", out.order())
	require.Equal(t, "c Compensating, c Failed, b Compensating, b Compensated, "+
		"a Compensating, a Compensated", compStory(rec))
}

// FIX-072 T-6 and T-7: a boundary event of the handler itself ends it, and the sweep goes
// on.
func TestABoundaryOfAHandler(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	u := &undoing{fail: map[string]error{"undo c": &events.BpmnError{Code: "E"}}}
	p := processWith(t, map[string]int{"x": 1})
	hh := u.undoable(t, p, startEvent(t, "s"),
		compThrow(t, "throw", nil, true), endEvent(t, "e"))

	bev, err := events.NewBoundaryEvent("on-error", hh["c"], catching(t, "E"), true)
	require.NoError(t, err)
	wire(t, p, [2]flow.Element{bev, u.task(t, "instead")})

	inst, rec := launched(t, p)
	require.Equal(t, Completed, ended(t, inst))
	require.Contains(t, u.order(), "instead")
	require.Equal(t, "c Compensating, c Failed, b Compensating, b Compensated, "+
		"a Compensating, a Compensated", compStory(rec))
}

// FIX-072 T-7: a handler that is canceled isn't done.
func TestACanceledHandlerIsNotDone(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	t.Run("the instance is canceled", func(t *testing.T) {
		u := &undoing{hold: map[string]bool{"undo c": true}}
		inst, rec := launched(t, withThrow(t, u, true))
		eventually(t, "the handler runs", func() bool { return u.order() != "" })
		inst.Cancel()
		require.Equal(t, Terminated, ended(t, inst))
		require.Equal(t,
			"c Compensating, c Terminated, a Discarded, b Discarded", compStory(rec))
	})

	for name, tc := range map[string]struct {
		inline bool
		want   string
	}{
		"its scope is ended by a boundary event": {
			want: "c Compensating, c Terminated, a Discarded, b Discarded"},
		"an Event Sub-Process interrupts its scope": {inline: true,
			want: "c Compensating, c Terminated, b Compensating, b Compensated, " +
				"a Compensating, a Compensated"},
	} {
		t.Run(name, func(t *testing.T) {
			u := &undoing{hold: map[string]bool{"undo c": true}}
			gate := holdCalls(1)

			sub, err := activities.NewSubProcess("sub")
			require.NoError(t, err)
			split := fork(t)
			u.undoable(t, sub, startEvent(t, "ss"), split,
				compThrow(t, "throw", nil, true))
			wire(t, sub, [2]flow.Element{gate.task(t, "gate"), escalateEnd(t, "S")})
			linkAll(t, [2]flow.Element{split, find(t, sub, "gate")})

			p := processWith(t, map[string]int{"x": 1},
				[2]flow.Element{startEvent(t, "s"), sub})

			if tc.inline {
				require.NoError(t, sub.Add(eventSub(t, "rescue", onEscalation(t, true),
					compThrow(t, "again", nil, true))))
			} else {
				bev, err := events.NewBoundaryEvent("on-esc", sub, escalationDef(t, "S"), true)
				require.NoError(t, err)
				wire(t, p, [2]flow.Element{bev, endEvent(t, "out")})
			}

			inst, rec := launched(t, p)
			eventually(t, "the handler runs", func() bool { return u.order() != "" })
			gate.release(1)
			require.Equal(t, Completed, ended(t, inst))
			require.Equal(t, tc.want, compStory(rec))
		})
	}
}

// find returns the node of the Sub-Process with this name.
func find(t *testing.T, sub *activities.SubProcess, name string) flow.Element {
	t.Helper()

	nn := sub.Nodes()
	i := slices.IndexFunc(nn, func(n flow.Node) bool { return n.Name() == name })
	require.GreaterOrEqual(t, i, 0, name)

	return nn[i]
}

// FIX-072 T-9: a restart with an open incident of a handler. The handler runs again, and
// the sweep goes on.
func TestARestartWithAFailedHandler(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for _, gaveUp := range []bool{false, true} {
		t.Run(fmt.Sprintf("given up %v", gaveUp), func(t *testing.T) {
			u := &undoing{fail: map[string]error{"undo c": errUndo}}
			tick, split := newTicker(), fork(t)
			p := processWith(t, map[string]int{"x": 1})
			first := hitTask(t, "first", &atomic.Int32{}, "", 0)
			u.undoable(t, p, first, compThrow(t, "throw", nil, true), endEvent(t, "e"))
			wire(t, p, append(tick.flows(t, split),
				[2]flow.Element{startEvent(t, "s"), split})...)
			linkAll(t, [2]flow.Element{split, first})

			inst, s, store, stop := recorded(t, p)
			id := openIncident(t, inst)

			if gaveUp {
				operate(t, inst, IncidentDrop, id)
			}

			doc := tick.record(t, store, stop)
			require.Empty(t, doc.Incidents)
			require.Len(t, doc.Sweeps, 1)

			u.repair()
			require.Equal(t, Completed, ended(t, afterRestart(t, doc, s)))
			require.Equal(t, allCalled, u.order())
		})
	}
}

// FIX-072 T-10: a scope-wide throw leaves the entry of a Sub-Process without a handler, and
// a targeted one finds what is folded into it.
func TestAFoldedEntryStays(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	u := &undoing{}
	sub, err := activities.NewSubProcess("sub")
	require.NoError(t, err)

	inner := hitTask(t, "inner", &atomic.Int32{}, "", 0)
	chain(t, sub, startEvent(t, "ss"), inner)

	for _, e := range guardWith(t, inner,
		u.task(t, "undo inner", activities.WithCompensation())) {
		require.NoError(t, sub.Add(e))
	}

	outer := hitTask(t, "outer", &atomic.Int32{}, "", 0)
	p := processWith(t, nil)
	chain(t, p, startEvent(t, "s"), sub, outer, compThrow(t, "all", nil, true),
		compThrow(t, "one", sub, true), compThrow(t, "two", inner, true))

	for _, e := range guardWith(t, outer,
		u.task(t, "undo outer", activities.WithCompensation())) {
		require.NoError(t, p.Add(e))
	}

	inst, _ := launched(t, p)
	require.Equal(t, Completed, ended(t, inst))
	require.Equal(t, "undo outer, undo inner", u.order())
}

// FIX-072 T-11: a step inside a handler that is an Event Sub-Process fails, or throws an
// error that nobody or only the scope around it catches.
func TestAStepOfAHandlerFails(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"an incident": {errUndo, "body Compensating, body Compensated"},
		"an error":    {&events.BpmnError{Code: "E"}, "body Compensating, body Failed"},
	} {
		t.Run(name, func(t *testing.T) {
			u := &undoing{fail: map[string]error{"step": tc.err}}
			sub := compensatedSub(t, eventSub(t, "h", onCompensation(t), u.task(t, "step")))

			around, err := activities.NewSubProcess("around")
			require.NoError(t, err)
			chain(t, around, startEvent(t, "as"), sub, compThrow(t, "throw", sub, true))
			bev, err := events.NewBoundaryEvent("on-error", around, catching(t, "E"), true)
			require.NoError(t, err)

			inst, rec := launched(t, processWith(t, nil,
				[2]flow.Element{startEvent(t, "s"), around},
				[2]flow.Element{bev, endEvent(t, "out")}))

			if errors.Is(tc.err, errUndo) {
				id := openIncident(t, inst)
				require.Equal(t, "step", inst.IncidentViews()[0].NodeName)
				u.repair()
				operate(t, inst, IncidentRetry, id)
			}

			require.Equal(t, Completed, ended(t, inst))
			require.Equal(t, tc.want, compStory(rec))
		})
	}
}

// FIX-072 T-16: what a sweep hasn't begun is older than what has completed since.
func TestABrokenSweepReturnsItsQueue(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	root := inst.sc.root
	ls.ledgers[root] = []*ledgerEntry{{activityID: "new"}}

	sweep := &compSweep{path: root,
		queue: []*ledgerEntry{{activityID: "b"}, {activityID: "a"}}}
	ls.sweeps["h"] = &sweepRun{sweep: sweep, entry: &ledgerEntry{activityID: "c"}}
	ls.breakOffSweeps(root, "")

	var ids []string
	for _, le := range ls.ledgers[root] {
		ids = append(ids, le.activityID)
	}

	require.Equal(t, []string{"a", "b", "new"}, ids)
	require.Empty(t, ls.sweeps)
}
