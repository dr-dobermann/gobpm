package instance

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
)

// A restart while a compensation handler runs (ADR-033, §2.10).

// compensated is a process whose Sub-Process is compensated by an Event Sub-Process with
// the task undo, beside a ticker.
func compensated(t *testing.T, undo flow.Element, k ticker) *process.Process {
	t.Helper()

	ced, err := events.NewCompensationEventDefinition(nil, true)
	require.NoError(t, err)

	es, err := activities.NewSubProcess("undoing", activities.WithTriggeredByEvent())
	require.NoError(t, err)

	us, err := events.NewStartEvent("us", events.WithCompensationTrigger(ced))
	require.NoError(t, err)
	wire(t, es, [2]flow.Element{us, undo},
		[2]flow.Element{undo, endEvent(t, "ue")})

	sub, err := activities.NewSubProcess("body")
	require.NoError(t, err)

	work := holdCalls().task(t, "work")
	wire(t, sub, [2]flow.Element{startEvent(t, "bs"), work},
		[2]flow.Element{work, endEvent(t, "be")})
	require.NoError(t, sub.Add(es))

	split, throw := fork(t), compThrow(t, "throw", sub, true)

	return joinProcess(t, append([][2]flow.Element{
		{startEvent(t, "s"), split}, {split, sub}, {sub, throw},
		{throw, endEvent(t, "e")},
	}, k.flows(t, split)...)...)
}

// withHandlerScopes makes the document one of an earlier engine, which recorded what the
// handler had opened.
func withHandlerScopes(doc *checkpoint.Document) *checkpoint.Document {
	const inside = "/joins/sp-handler"

	old := asSchema7(doc)
	old.Scopes = append(append([]checkpoint.ScopeRecord{}, doc.Scopes...),
		checkpoint.ScopeRecord{Path: inside, HostTrack: "gone", Ordinal: -1},
		checkpoint.ScopeRecord{Path: inside + "/sp-nested", HostTrack: "in", Ordinal: -1})
	old.Tracks = append(old.Tracks, checkpoint.TrackRecord{
		ID: "in", NodeID: "undo", State: TrackExecutingStep.String(), ScopePath: inside})

	return old
}

// FIX-060 T-11 and T-13: a restart while the handler runs.
func TestAHandlerRunsAgainAfterARestart(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	undo, tick := holdCalls(1), newTicker()
	_, s, store, stop := recorded(t, compensated(t, undo.task(t, "undo"), tick))
	eventually(t, "the handler runs", func() bool { return undo.calls.Load() == 1 })

	doc := tick.record(t, store, stop)
	require.Len(t, doc.Sweeps, 1)
	require.Len(t, doc.Scopes, 1, "the scope of the handler isn't recorded")
	require.Zero(t, recordedAt(doc, "undo"))

	old := withHandlerScopes(doc)
	runs := int32(1)

	for name, d := range map[string]*checkpoint.Document{"new": doc, "schema 7": old} {
		runs++
		require.Equal(t, Completed, ended(t, afterRestart(t, d, s)), name)
		require.Equal(t, runs, undo.calls.Load(), name)
	}

	// without a sweep nobody runs the handler, and the scope belongs to nobody
	lost := *old
	lost.Sweeps = nil

	inst := afterRestart(t, &lost, s)
	ended(t, inst)
	require.ErrorContains(t, inst.LastErr(), "has no host track")
}

// FIX-060 T-12: an incident inside the handler.
func TestAnIncidentInAHandler(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for _, restart := range []bool{false, true} {
		name := "retry"
		if restart {
			name = "restart"
		}

		t.Run(name, func(t *testing.T) {
			var (
				ok    atomic.Bool
				calls atomic.Int32
			)

			tick := newTicker()
			inst, s, store, stop := recorded(t,
				compensated(t, countedFails(t, "undo", &ok, &calls), tick))
			id := openIncident(t, inst)

			if !restart {
				ok.Store(true)
				operate(t, inst, IncidentRetry, id)
				tick.release(1)
				require.Equal(t, Completed, ended(t, inst))

				return
			}

			doc := tick.record(t, store, stop)
			require.Empty(t, doc.Incidents, "the handler runs again")
			ok.Store(true)
			before := calls.Load()
			restored := afterRestart(t, doc, s)
			require.Equal(t, Completed, ended(t, restored))
			require.Empty(t, restored.IncidentViews())
			require.Equal(t, before+1, calls.Load(), "the handler has run once more")
		})
	}
}

// countedFails is failsUntil that counts its executions.
func countedFails(
	t *testing.T, name string, ok *atomic.Bool, calls *atomic.Int32,
) flow.Element {
	t.Helper()

	op, err := gooper.New(name,
		func(context.Context, service.DataReader,
			*data.ItemDefinition) (*data.ItemDefinition, error) {
			calls.Add(1)

			if !ok.Load() {
				return nil, errors.New("boom")
			}

			return nil, nil
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(name, op,
		activities.WithoutParams(), foundation.WithID(name))
	require.NoError(t, err)

	return st
}

// What a handler has opened is left out, and everything else stays.
func TestWithoutHandlers(t *testing.T) {
	const (
		root   = "/p"
		opened = "/p/sp-undo"
		nested = "/p/sp-undo/sp-x"
		other  = "/p/sp-undoing"
	)

	source := func() *checkpoint.Document {
		doc := &checkpoint.Document{Sweeps: []checkpoint.SweepRecord{
			{ScopePath: root,
				Running: &checkpoint.LedgerRecord{HandlerID: "handler"}},
			{ScopePath: opened,
				Running: &checkpoint.LedgerRecord{HandlerID: "inner"}},
		}}
		hosts := map[string]string{opened: "gone", nested: opened, other: root}

		for _, p := range []string{root, opened, nested, other} {
			addScopeRecords(doc, p, hosts[p])
		}

		doc.Scopes = append(doc.Scopes, strayScopes(other, "i"+root)...)
		doc.Calls = append(doc.Calls,
			checkpoint.CallRecord{ChildID: "own", TrackID: "gone", NodeID: "handler"},
			checkpoint.CallRecord{
				ChildID: "inner", TrackID: "gone too", NodeID: "inner"},
			checkpoint.CallRecord{
				ChildID: "stray", TrackID: "gone", NodeID: "elsewhere"})

		return doc
	}

	want := &checkpoint.Document{Sweeps: []checkpoint.SweepRecord{
		{ScopePath: root, Running: &checkpoint.LedgerRecord{HandlerID: "handler"},
			Calls: []string{"c" + opened, "c" + nested, "own", "inner"}},
	}}
	addScopeRecords(want, root, "")
	addScopeRecords(want, other, root)
	want.Scopes = append(want.Scopes, strayScopes(other, "i"+root)...)
	want.Calls = append(want.Calls,
		checkpoint.CallRecord{ChildID: "stray", TrackID: "gone", NodeID: "elsewhere"})

	doc := source()
	got := withoutHandlers(doc)

	require.Equal(t, want, got)
	require.Equal(t, []string{
		"c" + root, "c" + other, "stray", "c" + opened, "c" + nested, "own", "inner",
	}, got.Children())
	require.Equal(t, want, withoutHandlers(got))
	require.Equal(t, want, got, "the second pass changes nothing")
	require.Equal(t, source(), doc, "the source isn't changed")

	plain := &checkpoint.Document{Scopes: doc.Scopes}
	require.Same(t, plain, withoutHandlers(plain))
}

// addScopeRecords adds a record of every kind for the scope at p.
func addScopeRecords(doc *checkpoint.Document, p, host string) {
	doc.Scopes = append(doc.Scopes,
		checkpoint.ScopeRecord{Path: p, HostTrack: host})
	doc.Tracks = append(doc.Tracks, checkpoint.TrackRecord{ID: p, ScopePath: p})
	doc.Ledgers = append(doc.Ledgers, checkpoint.LedgerRecord{ScopePath: p})
	doc.AdHoc = append(doc.AdHoc, checkpoint.AdHocRecord{ScopePath: p})
	doc.Handlers = append(doc.Handlers, checkpoint.HandlerRecord{ScopePath: p})
	doc.Interrupted = append(doc.Interrupted, p)
	doc.Incidents = append(doc.Incidents,
		checkpoint.IncidentRecord{TrackID: "i" + p, ScopePath: p})
	doc.Boundaries = append(doc.Boundaries,
		checkpoint.BoundaryRecord{HostTrack: p},
		checkpoint.BoundaryRecord{HostTrack: "i" + p})
	doc.Calls = append(doc.Calls,
		checkpoint.CallRecord{ChildID: "c" + p, TrackID: p})
}

// strayScopes are scopes that no handler has opened.
func strayScopes(other, failed string) []checkpoint.ScopeRecord {
	return []checkpoint.ScopeRecord{
		{Path: "/p/sp-old"},
		{Path: other + "/sp-x", HostTrack: "gone"},
		{Path: "/p/sp-failed", HostTrack: failed},
	}
}

type endedChild struct {
	exec.ChildProcess
	ended map[string]int
	id    string
}

func (c endedChild) Terminate() { c.ended[c.id]++ }

// FIX-060 T-20: the called instances of a handler are ended before it runs again, also if
// its scope is canceled by then.
func TestTheCallsOfAHandlerAreEnded(t *testing.T) {
	ls, _, _ := joinLoop(t, "inclusive")
	ls.inst.restoredSweeps = []checkpoint.SweepRecord{
		{ScopePath: "/p/sp-gone", Calls: []string{"one", "two"}},
		{ScopePath: "/p/sp-gone", Calls: []string{"three"}},
	}

	require.ErrorContains(t, ls.adoptRestoredSweeps(t.Context()), "no call re-attach seam")

	var seen []string

	ends := map[string]int{}

	ls.inst.callReattach = func(id string) (exec.ChildProcess, error) {
		seen = append(seen, id)

		return endedChild{ended: ends, id: id}, nil
	}

	require.NoError(t, ls.adoptRestoredSweeps(t.Context()))
	require.Equal(t, []string{"one", "two", "three"}, seen)
	require.Equal(t, map[string]int{"one": 1, "two": 1, "three": 1}, ends)

	ls.inst.callReattach = func(string) (exec.ChildProcess, error) {
		return nil, errors.New("no such child")
	}
	require.ErrorContains(t, ls.adoptRestoredSweeps(t.Context()),
		`child "one" didn't re-attach`)
}
