package instance

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// A restart while a join waits or has fired (ADR-005, §2.4.1; ADR-033, §2.10).

// savesRuntime keeps the document of every save.
type savesRuntime struct {
	renv.EngineRuntime
	repo *savesStore
}

func (r savesRuntime) Repository() repository.Repository { return r.repo }

type savesStore struct {
	repository.Repository
	inst *Instance
	docs []*checkpoint.Document
	m    sync.Mutex
}

func (s *savesStore) Save(ctx context.Context, rec repository.InstanceRecord) error {
	if err := s.Repository.Save(ctx, rec); err != nil {
		return err
	}

	d, err := checkpoint.Unmarshal(rec.Payload)
	if err != nil {
		return err
	}

	s.m.Lock()
	defer s.m.Unlock()

	s.docs = append(s.docs, d)

	return nil
}

func (s *savesStore) saved() []*checkpoint.Document {
	s.m.Lock()
	defer s.m.Unlock()

	return append([]*checkpoint.Document{}, s.docs...)
}

// recorded runs an instance that saves its records.
func recorded(
	t *testing.T, p *process.Process,
) (*Instance, *snapshot.Snapshot, *savesStore, context.CancelFunc) {
	t.Helper()

	s, err := snapshot.New(p)
	require.NoError(t, err)

	rt := cpRuntime(t)
	store := &savesStore{Repository: rt.Repository()}
	inst, err := New(s, scope.EmptyDataPath, savesRuntime{rt, store}, laxEP(t), nil,
		WithCheckpointing("engine-A", "engine-A", time.Minute))
	require.NoError(t, err)

	store.inst = inst

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst, s, store, cancel
}

// ticker is a branch beside the others. Its end writes a record at the moment that the
// test chooses.
type ticker struct{ *heldCalls }

const tickEnd = "tick-end"

func newTicker() ticker { return ticker{holdCalls(1)} }

func (k ticker) flows(t *testing.T, split flow.Element) [][2]flow.Element {
	t.Helper()

	task := k.task(t, "tick")

	end, err := events.NewEndEvent("tick-end", foundation.WithID(tickEnd))
	require.NoError(t, err)

	return [][2]flow.Element{{split, task}, {task, end}}
}

// record writes a record of the instance as it stands, and stops it.
func (k ticker) record(
	t *testing.T, store *savesStore, stop context.CancelFunc,
) *checkpoint.Document {
	t.Helper()
	eventually(t, "the branch runs", func() bool { return k.calls.Load() == 1 })
	// a step that is recorded while it runs is run again after the restart
	eventually(t, "the steps behind the join are over", func() bool {
		for _, tr := range *store.inst.tracksSnap.Load() {
			if liveTrackStates[tr.currentState()] &&
				tr.currentStep().node.ID() == "after" {
				return false
			}
		}

		return true
	})

	before := len(store.saved())
	k.release(1)

	var doc *checkpoint.Document

	eventually(t, "the record is written", func() bool {
		docs := store.saved()
		if len(docs) == before {
			return false
		}

		doc = docs[len(docs)-1]

		return recordedAt(doc, "tick") == 0 && recordedAt(doc, tickEnd) == 0
	})
	stop()

	return doc
}

func recordedAt(d *checkpoint.Document, node string) int {
	n := 0

	for i := range d.Tracks {
		if d.Tracks[i].NodeID == node {
			n++
		}
	}

	return n
}

// afterRestart restores the document and runs the instance.
func afterRestart(
	t *testing.T, doc *checkpoint.Document, s *snapshot.Snapshot, opts ...Option,
) *Instance {
	t.Helper()

	inst, _ := observedRestart(t, doc, s, opts...)

	return inst
}

// observedRestart is afterRestart with the facts of the restored instance.
func observedRestart(
	t *testing.T, doc *checkpoint.Document, s *snapshot.Snapshot, opts ...Option,
) (*Instance, *obsRecorder) {
	t.Helper()

	return observedRestartOn(t, cpRuntime(t), doc, s, opts...)
}

// observedRestartOn is observedRestart with an engine of its own.
func observedRestartOn(
	t *testing.T, rt renv.EngineRuntime, doc *checkpoint.Document, s *snapshot.Snapshot,
	opts ...Option,
) (*Instance, *obsRecorder) {
	t.Helper()

	facts := &obsRecorder{}
	inst, err := Restore(
		doc, s, scope.EmptyDataPath, rt, laxEP(t), nil, nil, opts...)
	require.NoError(t, err)
	inst.AddObserver(facts.record)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst, facts
}

// restoreError is the error by which the restore refuses the document.
func restoreError(
	t *testing.T, doc *checkpoint.Document, s *snapshot.Snapshot,
) error {
	t.Helper()

	_, err := Restore(doc, s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil, nil)
	require.Error(t, err)

	return err
}

// asSchema7 makes the document one of an earlier engine.
func asSchema7(doc *checkpoint.Document) *checkpoint.Document {
	old := *doc
	old.Schema = 7
	old.Tracks = append([]checkpoint.TrackRecord{}, doc.Tracks...)

	for i := range old.Tracks {
		old.Tracks[i].InFlow, old.Tracks[i].Survivor = "", false
		old.Tracks[i].Trailing = nil
	}

	old.Incidents = append([]checkpoint.IncidentRecord{}, doc.Incidents...)

	for i := range old.Incidents {
		old.Incidents[i].Trailing, old.Incidents[i].ScopeGone = nil, false
	}

	return &old
}

// lateBranch is a process in which some branches lead to the join and c is held at its
// first call. Then c leads to the join as well, or elsewhere.
type lateBranch struct {
	c, after *heldCalls
	tick     ticker
	toJoin   bool
}

func newLateBranch(toJoin bool) *lateBranch {
	return &lateBranch{
		c: holdCalls(1), after: holdCalls(), tick: newTicker(), toJoin: toJoin,
	}
}

func (m *lateBranch) process(
	t *testing.T, join flow.Element, branches ...string,
) *process.Process {
	t.Helper()

	split, xor, away := fork(t), xorGate(t), endEvent(t, "away")
	c, after := m.c.task(t, "c"), m.after.task(t, "after")

	flows := append([][2]flow.Element{
		{startEvent(t, "s"), split}, {split, c}, {c, xor},
		{join, after}, {after, endEvent(t, "e")},
	}, m.tick.flows(t, split)...)

	for _, b := range branches {
		task := holdCalls().task(t, b)
		flows = append(flows,
			[2]flow.Element{split, task}, [2]flow.Element{task, join})
	}

	p := joinProcess(t, flows...)
	require.NoError(t, p.Add(away))
	linkIf(t, xor, join, always(m.toJoin))
	linkIf(t, xor, away, always(!m.toJoin))

	return p
}

func complexJoin(t *testing.T, threshold int) flow.Element {
	t.Helper()

	j, err := gateways.NewComplexGateway(foundation.WithID("join"),
		gateways.WithDirection(gateways.Converging),
		gateways.WithActivationThreshold(threshold))
	require.NoError(t, err)

	return j
}

// joinOf builds a join; "complex N" has the threshold N.
func joinOf(t *testing.T, kind string) flow.Element {
	t.Helper()

	if kind == "complex 3" {
		return complexJoin(t, 3)
	}

	return newJoin(t, kind)
}

func ended(t *testing.T, inst *Instance) State {
	t.Helper()

	select {
	case <-inst.Done():
	case <-time.After(joinWait):
		t.Fatal("the instance hangs")
	}

	return inst.State()
}

// trailingAt lists the nodes of the tokens that are trailing for the join "join".
func trailingAt(doc *checkpoint.Document) []string {
	var at []string

	for i := range doc.Tracks {
		if slices.Contains(doc.Tracks[i].Trailing, "join") {
			at = append(at, doc.Tracks[i].NodeID)
		}
	}

	return at
}

// FIX-060 T-1: a join keeps its arrivals and its firing over a restart.
func TestAJoinGoesOnAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		branches []string
		toJoin   bool
		steps    int32
		ends     bool // else it waits at the join
		fired    bool // the join fires before the restart
	}{
		{"parallel", []string{"a", "b"}, true, 1, true, false},
		{"parallel", []string{"a", "b"}, false, 0, false, false},
		{"parallel", []string{"a"}, true, 1, true, false},
		{"inclusive", []string{"a", "b"}, true, 1, true, false},
		{"inclusive", []string{"a", "b"}, false, 1, true, false},
		{"inclusive", []string{"a"}, false, 1, true, false},
		{"complex 3", []string{"a", "b"}, true, 1, true, false},
		{"complex 3", []string{"a", "b"}, false, 0, false, false},
		{"complex 2", []string{"a"}, true, 1, true, false},
		{"complex 1", []string{"a"}, true, 1, true, true},
		{"complex 1", []string{"a"}, false, 1, true, true},
	} {
		name := tc.kind + ", c comes"
		if !tc.toJoin {
			name = tc.kind + ", c goes elsewhere"
		}

		t.Run(name, func(t *testing.T) {
			m := newLateBranch(tc.toJoin)
			inst, s, store, stop := recorded(t,
				m.process(t, joinOf(t, tc.kind), tc.branches...))

			eventually(t, "the other branches have come", func() bool {
				if m.c.calls.Load() != 1 {
					return false
				}

				if tc.fired {
					return m.after.calls.Load() == 1
				}

				return atJoin(inst) == len(tc.branches)
			})
			doc := m.tick.record(t, store, stop)

			var late []string
			if tc.fired {
				late = []string{"c"}
			}

			require.Equal(t, late, trailingAt(doc))

			restored, facts := observedRestart(t, doc, s)
			if tc.ends {
				require.Equal(t, Completed, ended(t, restored))
			} else {
				requireStill(t, restored, facts, "/joins", without(t, restored, "join", ""), 1)
			}

			require.Equal(t, tc.steps, m.after.calls.Load())
		})
	}
}

// completedIterations is what the instance has written about its Multi-Instance, -1
// if it can't be read.
func completedIterations(t *testing.T, inst *Instance) int {
	t.Helper()

	dd, err := inst.sc.plane.OwnData(inst.sc.root)
	if err != nil {
		return -1
	}

	for _, d := range dd {
		if d.Name() == "numberOfCompletedInstances" {
			n, _ := d.Value().Get(t.Context()).(int)

			return n
		}
	}

	return 0
}

// FIX-060 T-2: the join of the second of three iterations.
func TestAJoinOfAnIterationGoesOnAfterARestart(t *testing.T) {
	loops := map[string]func(t *testing.T) options.Option{
		"loop": func(t *testing.T) options.Option { return loopTimes(t, 3) },
		"sequential": func(t *testing.T) options.Option {
			return parallelMI(t, 3, activities.WithSequential())
		},
		"parallel MI": func(t *testing.T) options.Option { return parallelMI(t, 3) },
	}

	for _, kind := range bothBranches {
		for name, loop := range loops {
			t.Run(kind+", "+name, func(t *testing.T) {
				require.NoError(t, data.CreateDefaultStates())

				a, b, after, tick := holdCalls(), holdCalls(2), holdCalls(), newTicker()
				sub := forkAndJoin(t, kind, loop(t), a, b, after)
				split := fork(t)

				inst, s, store, stop := recorded(t, joinProcess(t,
					append([][2]flow.Element{
						{startEvent(t, "p-start"), split},
						{split, sub}, {sub, endEvent(t, "p-end")},
					}, tick.flows(t, split)...)...))

				done := int32(1)
				if name == "parallel MI" {
					done = 2
				}

				eventually(t, "one iteration waits at its join", func() bool {
					return atJoin(inst) == 1 && after.calls.Load() == done &&
						b.calls.Load() == done+1
				})

				if name == "parallel MI" {
					// until then the record runs the whole iteration again
					eventually(t, "the other iterations are counted", func() bool {
						return completedIterations(t, inst) == int(done)
					})
				}

				doc := tick.record(t, store, stop)

				require.Equal(t, Completed, ended(t, afterRestart(t, doc, s)))
				require.Equal(t, oncePerIteration(3), after.perIteration())
			})
		}
	}
}

// FIX-060 T-3 and T-15: every record that is written while the branches come, and while
// the survivor forks, leads to one run of each step behind the join.
func TestEveryRecordOfAJoinIsWhole(t *testing.T) {
	for _, tc := range []struct {
		kind string
		away bool
	}{
		{"parallel", false}, {"inclusive", false}, {"complex 3", false},
		// the loop fires the join
		{"inclusive", true},
	} {
		name := tc.kind
		if tc.away {
			name += ", fired by the loop"
		}

		t.Run(name, func(t *testing.T) {
			for range 5 {
				first, second := holdCalls(1), holdCalls(1)
				split, join, xor := fork(t), joinOf(t, tc.kind), xorGate(t)
				a, b := holdCalls().task(t, "a"), holdCalls().task(t, "b")
				c, away := holdCalls().task(t, "c"), endEvent(t, "away")
				out := fork(t)
				tFirst, tSecond := first.task(t, "first"), second.task(t, "second")

				flows := [][2]flow.Element{
					{startEvent(t, "s"), split},
					{split, a}, {split, b}, {split, c}, {c, xor},
					{a, join}, {b, join},
					{join, out},
					{out, tFirst}, {out, tSecond},
					{tFirst, endEvent(t, "e1")}, {tSecond, endEvent(t, "e2")},
				}
				// their ends write records while the branches come
				for _, n := range []string{"n1", "n2", "n3", "n4", "n5", "n6"} {
					noise := holdCalls().task(t, n)
					flows = append(flows, [2]flow.Element{split, noise},
						[2]flow.Element{noise, endEvent(t, n+"-end")})
				}

				p := joinProcess(t, flows...)
				require.NoError(t, p.Add(away))
				linkIf(t, xor, join, always(!tc.away))
				linkIf(t, xor, away, always(tc.away))

				_, s, store, stop := recorded(t, p)
				eventually(t, "the steps behind the join run", func() bool {
					return first.calls.Load() == 1 && second.calls.Load() == 1
				})

				docs := store.saved()
				stop()
				require.NotEmpty(t, docs)

				for i, doc := range docs {
					n := int32(i + 2)
					require.Equal(t, Completed, ended(t, afterRestart(t, doc, s)))
					require.Equal(t, n, first.calls.Load(), "record %d", i)
					require.Equal(t, n, second.calls.Load(), "record %d", i)
				}
			}
		})
	}
}

// survivorAtJoin is a process whose join asks the condition of its outgoing flow.
func survivorAtJoin(
	t *testing.T, kind string, k ticker, after *heldCalls, cond func() bool,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	join, err := joinKinds[kind](foundation.WithID("join"))
	require.NoError(t, err)

	split, a, b := fork(t), holdCalls().task(t, "a"), holdCalls().task(t, "b")
	tAfter, other := after.task(t, "after"), endEvent(t, "other")

	p := joinProcess(t, append([][2]flow.Element{
		{startEvent(t, "s"), split}, {split, a}, {split, b},
		{a, join}, {b, join}, {tAfter, endEvent(t, "e")},
	}, k.flows(t, split)...)...)
	require.NoError(t, p.Add(other))
	linkIf(t, join, tAfter, joinCond(
		func(context.Context, data.Source) bool { return cond() }))
	linkIf(t, join, other, always(false))

	return p
}

// FIX-060 T-4: the survivor is recorded in the join node, and goes on.
func TestASurvivorGoesOnAfterARestart(t *testing.T) {
	for _, kind := range []string{"inclusive", "complex 2"} {
		t.Run(kind, func(t *testing.T) {
			var asked atomic.Int32

			hold := make(chan struct{})
			t.Cleanup(func() { close(hold) })

			after, tick := holdCalls(), newTicker()
			_, s, store, stop := recorded(t,
				survivorAtJoin(t, kind, tick, after, func() bool {
					if asked.Add(1) == 1 {
						<-hold
					}

					return true
				}))
			eventually(t, "the survivor is in the join",
				func() bool { return asked.Load() == 1 })
			doc := tick.record(t, store, stop)

			require.Equal(t, 1, recordedAt(doc, "join"))
			require.True(t, doc.Tracks[0].Survivor)

			require.Equal(t, Completed, ended(t, afterRestart(t, doc, s)))
			require.EqualValues(t, 1, after.calls.Load())
		})
	}
}

// FIX-060 T-5 and T-18: the survivor has failed at the join, and is retried after the
// restart; and a record of an earlier engine in which its retry waits at the join.
func TestASurvivorIsRetriedAfterARestart(t *testing.T) {
	for _, kind := range []string{"inclusive", "complex 2"} {
		t.Run(kind, func(t *testing.T) {
			f := failedSurvivor(t, kind)
			f.ok.Store(true)

			// nothing else runs, so the retry comes with the restore
			resp := make(chan error, 1)
			restored := afterRestart(t, f.doc, f.s,
				WithPendingIncidentOp(IncidentRetry, f.id, resp))
			require.NoError(t, received(t, resp))
			require.Equal(t, Completed, ended(t, restored))
			require.EqualValues(t, 1, f.after.calls.Load())
		})

		t.Run(kind+", schema 7, the retry waits", func(t *testing.T) {
			f := failedSurvivor(t, kind)
			f.ok.Store(true)

			old := asSchema7(f.doc)
			old.Tracks = append(old.Tracks, checkpoint.TrackRecord{
				ID: old.Incidents[0].TrackID, NodeID: "join",
				State:     TrackAwaitSync.String(),
				ScopePath: old.Incidents[0].ScopePath,
			})

			restored := afterRestart(t, old, f.s)
			require.Equal(t, Completed, ended(t, restored))
			require.Zero(t, restored.OpenIncidents())
			require.EqualValues(t, 1, f.after.calls.Load())
		})
	}
}

// survivorRecord is the record of an instance whose survivor has failed at the join.
type survivorRecord struct {
	doc   *checkpoint.Document
	s     *snapshot.Snapshot
	after *heldCalls
	ok    *atomic.Bool
	id    string // of the incident
}

func failedSurvivor(t *testing.T, kind string) survivorRecord {
	t.Helper()

	ok, after, tick := &atomic.Bool{}, holdCalls(), newTicker()
	inst, s, store, stop := recorded(t,
		survivorAtJoin(t, kind, tick, after, ok.Load))
	id := openIncident(t, inst)

	return survivorRecord{
		doc: tick.record(t, store, stop), s: s, after: after, ok: ok, id: id,
	}
}

// FIX-060 T-6: a branch has an open incident at the restart, and the join waits for it.
func TestAJoinWaitsForAnIncidentAfterARestart(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var ok atomic.Bool

	after, tick := holdCalls(), newTicker()
	split, join := fork(t), newJoin(t, "inclusive")
	a, b := holdCalls().task(t, "a"), failsUntil(t, "b", &ok, errors.New("boom"))
	tAfter := after.task(t, "after")

	inst, s, store, stop := recorded(t, joinProcess(t, append([][2]flow.Element{
		{startEvent(t, "s"), split}, {split, a}, {split, b},
		{a, join}, {b, join}, {join, tAfter}, {tAfter, endEvent(t, "e")},
	}, tick.flows(t, split)...)...))
	waitsAtJoin(t, inst)

	id := openIncident(t, inst)
	restored := afterRestart(t, tick.record(t, store, stop), s)
	waitsAtJoin(t, restored)
	stays(t, "the join waits for the incident", 0, after)

	ok.Store(true)
	operate(t, restored, IncidentRetry, id)
	require.Equal(t, Completed, ended(t, restored))
	require.EqualValues(t, 1, after.calls.Load())
}

// oneFlow are the flows of a scope in which a and the late c come to the join by one
// flow, and b by the other one.
func oneFlow(
	t *testing.T, kind string, c, b, after *heldCalls,
) (split flow.Element, flows [][2]flow.Element) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	split = fork(t)
	merge, join := xorGate(t), joinOf(t, kind)
	ta, tb, tc := holdCalls().task(t, "a"), b.task(t, "b"), c.task(t, "c")
	tAfter := after.task(t, "after")

	return split, [][2]flow.Element{
		{startEvent(t, "s"), split}, {split, ta}, {split, tb}, {split, tc},
		{ta, merge}, {tc, merge}, {merge, join}, {tb, join},
		{join, tAfter}, {tAfter, endEvent(t, "e")},
	}
}

// sameFlow is a process of these flows.
func sameFlow(
	t *testing.T, kind string, c, b, after *heldCalls, k ticker,
) *process.Process {
	t.Helper()

	split, flows := oneFlow(t, kind, c, b, after)

	return joinProcess(t, append(flows, k.flows(t, split)...)...)
}

// A late token comes after a restart by a flow that has already brought one: it begins a
// new round, and a Complex join that needs the other flow too can't fire any more.
func TestALateTokenOfAServedFlowAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		steps int32
		ends  bool
	}{
		{"inclusive", 2, true},
		{"complex 2", 1, false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			c, after, tick := holdCalls(1), holdCalls(), newTicker()
			_, s, store, stop := recorded(t,
				sameFlow(t, tc.kind, c, holdCalls(), after, tick))
			eventually(t, "the join has fired", func() bool {
				return after.calls.Load() == 1 && c.calls.Load() == 1
			})

			doc := tick.record(t, store, stop)
			require.Empty(t, trailingAt(doc))

			restored, facts := observedRestart(t, doc, s)
			if tc.ends {
				require.Equal(t, Completed, ended(t, restored))
			} else {
				requireStill(t, restored, facts, "/joins", without(t, restored, "join", "b"), 1)
			}

			require.Equal(t, tc.steps, after.calls.Load())
		})
	}
}

// FIX-060 T-21: what a record says of the joins is in the records after the restart too.
func TestASecondRestartKeepsTheJoins(t *testing.T) {
	m := &lateBranch{
		c: holdCalls(1, 2), after: holdCalls(), tick: newTicker(), toJoin: true,
	}
	other := holdCalls(1, 2) // its end in the restored instance writes a record
	p := m.process(t, joinOf(t, "complex 1"), "a")
	besides(t, p, other)

	_, s, store, stop := recorded(t, p)
	eventually(t, "the join has fired", func() bool {
		return m.after.calls.Load() == 1 && m.c.calls.Load() == 1 &&
			other.calls.Load() == 1
	})

	first := m.tick.record(t, store, stop)
	rt := cpRuntime(t)
	again := &savesStore{Repository: rt.Repository()}
	inst, err := Restore(first, s, scope.EmptyDataPath, savesRuntime{rt, again},
		laxEP(t), nil, nil, WithCheckpointing("engine-B", "engine-A", time.Minute))
	require.NoError(t, err)
	require.NoError(t, inst.Run(t.Context()))
	eventually(t, "c runs again", func() bool {
		return m.c.calls.Load() == 2 && other.calls.Load() == 2
	})
	other.release(2)
	eventually(t, "a record is written while c runs", func() bool {
		return slices.ContainsFunc(again.saved(), func(d *checkpoint.Document) bool {
			return recordedAt(d, "c") == 1 && recordedAt(d, "other") == 0
		})
	})
	m.c.release(2)
	require.Equal(t, Completed, ended(t, inst))

	seen := map[string]bool{}
	for _, tr := range *inst.tracksSnap.Load() {
		require.False(t, seen[tr.ID()], "a track is listed twice")
		seen[tr.ID()] = true
	}

	n := 0

	for _, doc := range again.saved() {
		if recordedAt(doc, "c") == 0 {
			continue // the token has left c
		}

		n++

		require.Equal(t, []string{"c"}, trailingAt(doc))

		require.Equal(t, Completed, ended(t, afterRestart(t, doc, s)))
		require.EqualValues(t, 1, m.after.calls.Load())
	}

	require.Positive(t, n)
}

// besides adds a branch of its own to the process of a lateBranch.
func besides(t *testing.T, p *process.Process, other *heldCalls) {
	t.Helper()

	task, end := other.task(t, "other"), endEvent(t, "other-end")
	require.NoError(t, p.Add(task))
	require.NoError(t, p.Add(end))
	link(t, task, end)

	for _, n := range p.Nodes() {
		if g, ok := n.(*gateways.ParallelGateway); ok && len(g.Incoming()) == 1 {
			link(t, g, task)
		}
	}
}

// A token that still waits after a restart keeps its flow in the next record too.
func TestASecondRestartKeepsAWaitingToken(t *testing.T) {
	m := &lateBranch{
		c: holdCalls(1, 2), after: holdCalls(), tick: newTicker(), toJoin: true,
	}
	other := holdCalls(1, 2) // its end in the restored instance writes a record
	p := m.process(t, newJoin(t, "parallel"), "a")
	besides(t, p, other)

	inst, s, store, stop := recorded(t, p)
	eventually(t, "a waits at the join", func() bool {
		return atJoin(inst) == 1 && m.c.calls.Load() == 1 && other.calls.Load() == 1
	})
	first := m.tick.record(t, store, stop)

	rt := cpRuntime(t)
	again := &savesStore{Repository: rt.Repository()}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	restored, err := Restore(first, s, scope.EmptyDataPath, savesRuntime{rt, again},
		laxEP(t), nil, nil, WithCheckpointing("engine-B", "engine-A", time.Minute))
	require.NoError(t, err)
	require.NoError(t, restored.Run(ctx))
	eventually(t, "a waits again", func() bool {
		return atJoin(restored) == 1 && m.c.calls.Load() == 2 &&
			other.calls.Load() == 2
	})

	before := len(again.saved())
	other.release(2)

	var second *checkpoint.Document

	eventually(t, "the next record is written", func() bool {
		docs := again.saved()
		if len(docs) == before {
			return false
		}

		second = docs[len(docs)-1]

		return recordedAt(second, "other") == 0
	})
	cancel()

	require.Equal(t, 1, recordedAt(second, "join"))
	require.NotEmpty(t, waiting(t, first).InFlow)
	require.Equal(t, waiting(t, first).InFlow, waiting(t, second).InFlow)

	require.Equal(t, Completed, ended(t, afterRestart(t, second, s)))
	require.EqualValues(t, 1, m.after.calls.Load())
}

// waitingRecord is the record of an instance in which some branches wait at the join and
// c is still on its way.
func waitingRecord(
	t *testing.T, join flow.Element, branches ...string,
) (*lateBranch, *checkpoint.Document, *snapshot.Snapshot) {
	t.Helper()

	m := newLateBranch(true)
	inst, s, store, stop := recorded(t, m.process(t, join, branches...))
	eventually(t, "the branches wait at the join", func() bool {
		return atJoin(inst) == len(branches) && m.c.calls.Load() == 1
	})

	return m, m.tick.record(t, store, stop), s
}

// waiting returns the record of a token at the join.
func waiting(t *testing.T, doc *checkpoint.Document) *checkpoint.TrackRecord {
	t.Helper()

	for i := range doc.Tracks {
		if doc.Tracks[i].NodeID == "join" {
			return &doc.Tracks[i]
		}
	}

	t.Fatal("no token waits at the join")

	return nil
}

// FIX-060 T-8 and FIX-061 T-13: a record of schema 8 that contradicts itself is refused.
func TestARecordOfAJoinIsChecked(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for name, tc := range map[string]struct {
		edit func(t *testing.T, doc *checkpoint.Document)
		msg  string
	}{
		"no flow": {
			func(t *testing.T, doc *checkpoint.Document) {
				waiting(t, doc).InFlow = ""
			}, "isn't an incoming flow",
		},
		"a foreign flow": {
			func(t *testing.T, doc *checkpoint.Document) {
				waiting(t, doc).InFlow = "nowhere"
			}, `by "nowhere"`,
		},
		"trailing for a task": {
			func(_ *testing.T, doc *checkpoint.Document) {
				doc.Tracks[0].Trailing = []string{"a"}
			}, `is trailing for "a", which isn't a Complex join`,
		},
		"trailing for a node that isn't there": {
			func(_ *testing.T, doc *checkpoint.Document) {
				doc.Tracks[0].Trailing = []string{"nobody"}
			}, `is trailing for "nobody", which isn't a Complex join`,
		},
		"trailing for an Inclusive join": {
			func(_ *testing.T, doc *checkpoint.Document) {
				doc.Tracks[0].Trailing = []string{"join"}
			}, `is trailing for "join", which isn't a Complex join`,
		},
		"an incident that is trailing for a task": {
			func(_ *testing.T, doc *checkpoint.Document) {
				doc.Incidents = append(doc.Incidents, checkpoint.IncidentRecord{
					ID: "i1", State: incidentDeadLettered.String(), ScopeGone: true,
					Trailing: []string{"a"}})
			}, `the incident i1 is trailing for "a"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, doc, s := waitingRecord(t, newJoin(t, "inclusive"), "a")
			tc.edit(t, doc)
			require.ErrorContains(t, restoreError(t, doc, s), tc.msg)
		})
	}
}

// A gateway of a joining kind that has one incoming flow isn't a join.
func TestNoTokenIsTrailingForASplit(t *testing.T) {
	split, err := gateways.NewComplexGateway(foundation.WithID("split"),
		gateways.WithActivationThreshold(1))
	require.NoError(t, err)

	s, err := snapshot.New(joinProcess(t,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, endEvent(t, "e")}))
	require.NoError(t, err)

	inst, err := New(s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil)
	require.NoError(t, err)
	require.ErrorContains(t, inst.checkTrailing(&checkpoint.Document{
		Tracks: []checkpoint.TrackRecord{{ID: "t1", Trailing: []string{"split"}}},
	}), `the track t1 is trailing for "split"`)
}

// FIX-060 T-9: a record of an earlier engine doesn't say how the tokens came. It is
// restored where that makes no difference.
func TestAnOldRecordOfAJoin(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	required := func(t *testing.T) flow.Element {
		// the flows are linked later, so the rule names one by its id below
		tr, err := gateways.NewTriple(3, gateways.WithRequired("f-a"))
		require.NoError(t, err)
		j, err := gateways.NewComplexGateway(foundation.WithID("join"),
			gateways.WithDirection(gateways.Converging), gateways.WithActivation(tr))
		require.NoError(t, err)

		return j
	}

	for kind, restored := range map[string]struct{ equal, more bool }{
		"parallel":  {equal: true},
		"complex 3": {equal: true},
		"inclusive": {equal: true, more: true},
		"required":  {},
	} {
		t.Run(kind, func(t *testing.T) {
			var (
				m   *lateBranch
				doc *checkpoint.Document
				s   *snapshot.Snapshot
			)

			if kind == "required" {
				m, doc, s = requiredRecord(t, required(t))
			} else {
				m, doc, s = waitingRecord(t, joinOf(t, kind), "a", "b")
			}

			const msg = "doesn't say by which flows the tokens at join"

			// two tokens; the third flow belongs to c
			old := asSchema7(doc)
			if restored.equal {
				require.Equal(t, Completed, ended(t, afterRestart(t, old, s)))
				require.EqualValues(t, 1, m.after.calls.Load())
			} else {
				require.ErrorContains(t, restoreError(t, old, s), msg)
			}

			// c has gone elsewhere: two tokens for three flows
			more := asSchema7(doc)
			for i := range more.Tracks {
				if more.Tracks[i].NodeID == "c" {
					more.Tracks = append(more.Tracks[:i], more.Tracks[i+1:]...)

					break
				}
			}

			before := m.after.calls.Load()
			if restored.more {
				require.Equal(t, Completed, ended(t, afterRestart(t, more, s)))
				require.Equal(t, before+1, m.after.calls.Load())
			} else {
				require.ErrorContains(t, restoreError(t, more, s), msg)
			}

			// three tokens for the two flows that c leaves free
			fewer := asSchema7(doc)
			extra := *waiting(t, fewer)
			extra.ID = "extra"
			fewer.Tracks = append(fewer.Tracks, extra)
			require.ErrorContains(t, restoreError(t, fewer, s), msg)
		})
	}
}

// requiredRecord is waitingRecord of a Complex join whose rule names the flow of a.
func requiredRecord(
	t *testing.T, join flow.Element,
) (*lateBranch, *checkpoint.Document, *snapshot.Snapshot) {
	t.Helper()

	m := newLateBranch(true)
	p := m.process(t, join, "b")
	a := holdCalls().task(t, "a")
	require.NoError(t, p.Add(a))

	for _, e := range p.Nodes() {
		if g, ok := e.(*gateways.ParallelGateway); ok {
			_, err := flow.Link(g, a)
			require.NoError(t, err)
		}
	}

	_, err := flow.Link(a, join.(flow.SequenceTarget), foundation.WithID("f-a"))
	require.NoError(t, err)

	inst, s, store, stop := recorded(t, p)
	eventually(t, "the branches wait at the join", func() bool {
		return atJoin(inst) == 2 && m.c.calls.Load() == 1
	})

	return m, m.tick.record(t, store, stop), s
}

// FIX-060 T-10: a flow by which a token can still come through a boundary event, a Link
// or a dead-lettered incident isn't free.
func TestAnOldRecordAndWhoCanStillCome(t *testing.T) {
	for name, build := range map[string]func(t *testing.T, m *lateBranch,
		split, join flow.Element) [][2]flow.Element{
		"a boundary event": func(t *testing.T, m *lateBranch,
			split, join flow.Element) [][2]flow.Element {
			c := m.c.task(t, "c")

			return [][2]flow.Element{
				{split, c}, {c, endEvent(t, "away")}, {signalBoundary(t, c), join},
			}
		},
		"a Link": func(t *testing.T, m *lateBranch,
			split, join flow.Element) [][2]flow.Element {
			l1, err := events.NewLinkEventDefinition("L")
			require.NoError(t, err)
			l2, err := events.NewLinkEventDefinition("L")
			require.NoError(t, err)
			throw, err := events.NewIntermediateThrowEvent("throw", l1)
			require.NoError(t, err)
			catch, err := events.NewIntermediateCatchEvent("catch", l2)
			require.NoError(t, err)

			c := m.c.task(t, "c")

			return [][2]flow.Element{{split, c}, {c, throw}, {catch, join}}
		},
		"a dead letter": func(t *testing.T, m *lateBranch,
			split, join flow.Element) [][2]flow.Element {
			c := m.c.task(t, "c")

			return [][2]flow.Element{{split, c}, {c, join}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			m := newLateBranch(true)
			split, join := fork(t), newJoin(t, "parallel")
			a, after := holdCalls().task(t, "a"), m.after.task(t, "after")

			inst, s, store, stop := recorded(t, joinProcess(t, append(append(
				[][2]flow.Element{
					{startEvent(t, "s"), split}, {split, a}, {a, join},
					{join, after}, {after, endEvent(t, "e")},
				}, m.tick.flows(t, split)...), build(t, m, split, join)...)...))
			eventually(t, "a waits at the join", func() bool {
				return atJoin(inst) == 1 && m.c.calls.Load() == 1
			})

			old := asSchema7(m.tick.record(t, store, stop))

			if name == "a dead letter" {
				for i := range old.Tracks {
					if old.Tracks[i].NodeID == "c" {
						old.Incidents = append(old.Incidents, checkpoint.IncidentRecord{
							ID: "i", NodeID: "c", TrackID: old.Tracks[i].ID,
							ScopePath: old.Tracks[i].ScopePath,
							State:     incidentDeadLettered.String(),
						})
						old.Tracks = append(old.Tracks[:i], old.Tracks[i+1:]...)

						break
					}
				}
			}

			restored, err := Restore(
				old, s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil, nil)
			require.NoError(t, err)

			tr := restored.tracks[waiting(t, old).ID]
			require.Equal(t, a.ID(), tr.currentStep().inFlow.Source().ID())
		})
	}
}

// The free flows of an old record are those of the scope of the join: a neighbour
// iteration stands where it likes.
func TestFreeFlowsAreThoseOfTheScope(t *testing.T) {
	ls, join, _ := joinLoop(t, "inclusive")
	at := joinInScope{node: join, path: "/p/one"}

	for path, free := range map[string]int{"/p/one": 1, "/p/two": 2} {
		source := join.Incoming()[0].Source().ID()

		for _, doc := range []*checkpoint.Document{
			{Tracks: []checkpoint.TrackRecord{{NodeID: source, ScopePath: path}}},
			{Incidents: []checkpoint.IncidentRecord{{
				NodeID: source, ScopePath: path, State: incidentOpen.String()}}},
		} {
			flows, err := ls.inst.freeFlows(doc, at, 1)
			require.NoError(t, err)
			require.Len(t, flows, free, path)
		}
	}
}

// forwardEvent passes on the next event of the loop until the test is over.
func forwardEvent(t *testing.T, ls *loopState, to chan<- trackEvent) {
	select {
	case ev := <-ls.inst.events:
		to <- ev
	case <-t.Context().Done():
	}
}

// received is a receive that fails the test instead of hanging it.
func received[T any](t *testing.T, ch <-chan T) (v T) {
	t.Helper()

	select {
	case got, open := <-ch:
		require.True(t, open, "closed without a value")

		v = got
	case <-time.After(joinWait):
		t.Fatal("nothing is received")
	}

	return v
}

// FIX-060 T-14: a join is complete, and the loop hasn't heard of it. A record would show
// the survivor behind the join and the other token still before it.
func TestARecordWaitsForAMerge(t *testing.T) {
	for _, kind := range []string{"parallel", "inclusive"} {
		t.Run(kind, func(t *testing.T) {
			ls, join, ff := joinLoop(t, kind)
			root := ls.inst.sc.root
			first, last := runningAt(t, ls, join, root), runningAt(t, ls, join, root)

			require.False(t, arriveAt(t, ls, join, ff[0], first))
			first.updateState(TrackAwaitingMerge)
			first.running = false
			require.False(t, ls.eventOwed())

			last.steps[0].inFlow = ff[1]

			merged := make(chan trackEvent, 1)
			go forwardEvent(t, ls, merged)

			goesOn, err := last.synchronize(last.currentStep())
			require.NoError(t, err)
			require.True(t, goesOn)
			require.True(t, ls.eventOwed())

			ls.apply(t.Context(), received(t, merged))
			require.False(t, ls.eventOwed())
			require.True(t, first.inState(TrackMerged))
		})
	}
}

// quickParallel and quickInclusive are joins at which another token absorbs the arriving
// one before that has noted that it waits.
type (
	quickParallel struct {
		*gateways.ParallelGateway
		absorb func()
	}

	quickInclusive struct {
		*gateways.InclusiveGateway
		absorb func()
	}
)

func (q quickParallel) Arrive(
	scopeID, flowID, trackID string,
) (complete bool, merged []string, err error) {
	defer q.absorb()

	return q.ParallelGateway.Arrive(scopeID, flowID, trackID)
}

func (q quickInclusive) Arrive(
	scopeID, flowID, trackID string,
) (complete bool, merged []string, err error) {
	defer q.absorb()

	return q.InclusiveGateway.Arrive(scopeID, flowID, trackID)
}

// FIX-059 T-23: a token that is absorbed as soon as it has arrived doesn't go on.
func TestAnAbsorbedTokenStaysAbsorbed(t *testing.T) {
	for _, kind := range []string{"parallel", "inclusive"} {
		t.Run(kind, func(t *testing.T) {
			ls, join, ff := joinLoop(t, kind)
			root := ls.inst.sc.root
			first, last := runningAt(t, ls, join, root), runningAt(t, ls, join, root)

			absorb := func() {
				complete, merged, err := join.(exec.SynchronizingJoin).Arrive(
					last.scopeID, ff[1].ID(), last.ID())
				require.NoError(t, err)
				require.True(t, complete)
				require.Equal(t, []string{first.ID()}, merged)
				ls.applyMerged(trackEvent{track: last, mergedIDs: merged})
			}

			events := make(chan trackEvent, 1)

			step := first.currentStep()
			step.inFlow = ff[0]
			first.ctx = t.Context()

			switch g := join.(type) {
			case *gateways.ParallelGateway:
				step.node = quickParallel{g, absorb}
			case *gateways.InclusiveGateway:
				step.node = quickInclusive{g, absorb}

				go forwardEvent(t, ls, events)
			}

			goesOn, err := first.synchronize(step)
			require.NoError(t, err)
			require.False(t, goesOn)
			require.True(t, first.inState(TrackMerged))
			require.Equal(t, evEnded, trackEndKind(first))

			if kind == "inclusive" {
				ev := received(t, events)
				require.Equal(t, evParked, ev.kind)
				require.Same(t, first, ev.track)
			}

			hist := *first.hist.Load()
			require.Equal(t, TrackMerged, hist[len(hist)-1].state)
		})
	}
}

// FIX-060 T-16 and FIX-062 T-7: two tokens have come by one flow. After the restart too
// the join counts both, and each needs one of the other flow.
func TestTwoTokensOfOneFlowAfterARestart(t *testing.T) {
	b, c, after, tick := holdCalls(1), holdCalls(), holdCalls(), newTicker()
	inst, s, store, stop := recorded(t, sameFlow(t, "parallel", c, b, after, tick))
	eventually(t, "two tokens wait", func() bool {
		return atJoin(inst) == 2 && b.calls.Load() == 1
	})

	doc := tick.record(t, store, stop)
	require.Equal(t, 2, recordedAt(doc, "join"))

	restored, facts := observedRestart(t, doc, s)
	requireStill(t, restored, facts, "/joins", without(t, restored, "join", "b"), 1)
	require.EqualValues(t, 1, after.calls.Load())

	// a second token of the other flow
	i := slices.IndexFunc(doc.Tracks,
		func(r checkpoint.TrackRecord) bool { return r.NodeID == "b" })
	require.GreaterOrEqual(t, i, 0)

	second := doc.Tracks[i]
	second.ID = "second-b"
	doc.Tracks = append(doc.Tracks, second)

	require.Equal(t, Completed, ended(t, afterRestart(t, doc, s)))
	require.EqualValues(t, 3, after.calls.Load())
}

// FIX-060 T-17: a record of an earlier engine has a token of a scope that has ended.
func TestAnOldRecordWithALeftover(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	m, doc, s := waitingRecord(t, newJoin(t, "parallel"), "a")
	left := checkpoint.TrackRecord{
		ID: "left", NodeID: "join", State: TrackAwaitingMerge.String(),
		ScopePath: "/joins/gone",
	}

	old := asSchema7(doc)
	old.Tracks = append(old.Tracks, left)
	require.Equal(t, Completed, ended(t, afterRestart(t, old, s)))
	require.EqualValues(t, 1, m.after.calls.Load())

	elsewhere := left
	elsewhere.NodeID = "a"
	old = asSchema7(doc)
	old.Tracks = append(old.Tracks, elsewhere)
	require.ErrorContains(t, restoreError(t, old, s),
		`the track "left" is recorded in the scope "/joins/gone", which isn't open`)
}

// Two tokens wait that have come by one flow. The other branch completes the join, which
// takes the first of them. The second one is a round of its own.
func TestTwoTokensOfOneFlowAreTwoRounds(t *testing.T) {
	for _, kind := range []string{"inclusive", "complex 2"} {
		t.Run(kind, func(t *testing.T) {
			b, c, after := holdCalls(1), holdCalls(), holdCalls()
			inst, cp := startJoins(t, sameFlow(t, kind, c, b, after, ticker{holdCalls()}))
			eventually(t, "two tokens wait", func() bool { return atJoin(inst) == 2 })
			b.release(1)

			if kind == "inclusive" {
				requireJoinsCompleted(t, inst)
				require.EqualValues(t, 2, after.calls.Load())

				return
			}

			requireStill(t, inst, &cp.facts, "/joins", without(t, inst, "join", "b"), 1)
			require.EqualValues(t, 1, after.calls.Load())
		})
	}
}
