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
// fail returns it, one in hold waits until it is canceled.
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
	err, hold := u.fail[name], u.hold[name]
	u.mu.Unlock()

	if hold {
		<-ctx.Done()

		return ctx.Err()
	}

	return err
}

func (u *undoing) repair() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fail, u.hold = nil, nil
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
				u.repair()
				operate(t, inst, IncidentRetry, id)
			}

			require.Equal(t, Completed, ended(t, inst))
			require.Equal(t, tc.want, compStory(rec))
		})
	}
}
