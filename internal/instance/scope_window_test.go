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
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	engrenv "github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// savedRecords keeps every record that an instance writes.
type savedRecords struct {
	repository.Repository
	payloads [][]byte
	mu       sync.Mutex
}

func (r *savedRecords) Save(ctx context.Context, rec repository.InstanceRecord) error {
	r.mu.Lock()
	r.payloads = append(r.payloads, slices.Clone(rec.Payload))
	r.mu.Unlock()

	return r.Repository.Save(ctx, rec)
}

// requireRecordsRestore runs instances made by create and restores every record that they
// write before their end: each one has to complete.
func requireRecordsRestore(
	t *testing.T, s *snapshot.Snapshot,
	create func(rt engrenv.EngineRuntime, opt Option) (*Instance, error),
) {
	t.Helper()

	for range 15 {
		rt := cpRuntime(t)
		saved := &savedRecords{Repository: rt.Repository()}

		inst, err := create(scriptedRuntime{rt, saved},
			WithCheckpointing("engine-A", "engine-A", time.Minute))
		require.NoError(t, err)
		runToDone(t, inst)
		require.Equal(t, Completed, inst.State())

		for _, p := range saved.payloads {
			doc, err := checkpoint.Unmarshal(p)
			require.NoError(t, err)

			if doc.Status != Completed.String() {
				restoreToDone(t, doc, s)
			}
		}
	}
}

// FIX-057 T-11: a restored scope is over before its host has attached to it, and the
// records of that moment restore.
func TestARecordOfAScopeThatIsOverRestores(t *testing.T) {
	for kind, lc := range mappedKinds(t, noBlank) {
		t.Run("terminate, "+kind, func(t *testing.T) {
			var (
				runs [3]atomic.Int32
				gate atomic.Int32
			)

			s := endedEarlyBy(t, "window", nil, writesOut(t, &runs), lc, &gate)
			doc := captureAt(t, s, func(d *checkpoint.Document) bool {
				return openScope(d) && atCatch(d, "window") >= 1
			})

			gate.Store(1000)
			requireRecordsRestore(t, s, func(rt engrenv.EngineRuntime, opt Option) (*Instance, error) {
				return Restore(doc, s, scope.EmptyDataPath, rt, laxEP(t), nil, nil, opt)
			})
		})
	}

	for name, opts := range map[string][]options.Option{
		"an ad-hoc body drains":           nil,
		"an ad-hoc condition is met last": {activities.WithAdHocCompletion(boolExpr(t, true))},
	} {
		t.Run(name, func(t *testing.T) {
			const key = "adhoc-window"

			var gate atomic.Int32

			s := adHocSnapshot(t, key, atOnce{key + "-b"}, &gate, instantOp(t, "o"), opts...)
			doc := captureAt(t, s, func(d *checkpoint.Document) bool {
				return atCatch(d, key) == 1
			})

			gate.Store(1000)
			requireRecordsRestore(t, s, func(rt engrenv.EngineRuntime, opt Option) (*Instance, error) {
				return Restore(doc, s, scope.EmptyDataPath, rt, laxEP(t), nil, nil, opt)
			})
		})
	}
}

// FIX-057 T-11: a Transaction that leaves through its parent ends the only work there.
func TestARecordOfAnAbortedTransactionRestores(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var (
		reserved  atomic.Int32
		seq, undo atomic.Int64
	)

	outer, err := activities.NewSubProcess("outer")
	require.NoError(t, err)

	first, err := events.NewStartEvent("outer-start")
	require.NoError(t, err)

	last, err := events.NewEndEvent("outer-end")
	require.NoError(t, err)

	tx := buildCancelTx(t, &reserved, &seq, &undo, false)

	for _, e := range []flow.Element{first, tx, last} {
		require.NoError(t, outer.Add(e))
	}

	link(t, first, tx)
	link(t, tx, last)

	after, err := activities.NewServiceTask("after", instantOp(t, "after-op"),
		activities.WithoutParams())
	require.NoError(t, err)

	s, err := snapshot.New(wrapSP(t, "tx-window", outer, after))
	require.NoError(t, err)

	requireRecordsRestore(t, s, func(rt engrenv.EngineRuntime, opt Option) (*Instance, error) {
		return New(s, scope.EmptyDataPath, rt, laxEP(t), nil, opt)
	})
}

// waitingPass is the record of a pass that waits at the catch of its body.
func waitingPass(
	t *testing.T, key string, lc activities.LoopCharacteristics, silent ...int,
) (*checkpoint.Document, *snapshot.Snapshot, *[3]atomic.Int32, *atomic.Int32) {
	t.Helper()

	var (
		runs [3]atomic.Int32
		gate atomic.Int32
	)

	s := endedEarlyBy(t, key, nil, writesOut(t, &runs, silent...), lc, &gate)
	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return openScope(d) && atCatch(d, key) == 1
	})

	return doc, s, &runs, &gate
}

// FIX-057 T-11: the record keeps that a pass was ended from inside, so an output that it
// didn't reach is a gap. Without that it is an error, as for a body that has drained.
func TestARecordedEndFromInsideLeavesAGap(t *testing.T) {
	for name, ending := range map[string]observability.Phase{
		"ended from inside": observability.PhaseTerminated,
		"drained":           "",
	} {
		t.Run(name, func(t *testing.T) {
			lc := mappedKinds(t, noBlank,
				activities.WithOutputCollection("list", "out"))["sequential"]
			doc, s, runs, gate := waitingPass(t, "ending", lc, 0)

			doc.Tracks = slices.DeleteFunc(doc.Tracks, func(r checkpoint.TrackRecord) bool {
				return r.NodeID == "ending-b-catch"
			})

			for i := range doc.Scopes {
				if doc.Scopes[i].HostTrack != "" {
					doc.Scopes[i].Ending = string(ending)
				}
			}

			gate.Store(1000)

			inst, err := Restore(doc, s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil, nil)
			require.NoError(t, err)
			runToDone(t, inst)
			require.EqualValues(t, 1, runs[0].Load(), "the pass isn't run again")

			if ending == "" {
				require.Equal(t, Terminated, inst.State())

				return
			}

			require.Equal(t, Completed, inst.State())
			requireSlots(t, inst, "list", nil, "v1", "v2")
		})
	}
}

// FIX-057 T-14: what the body of an open pass has written decides about the next pass and
// not about this one.
func TestAnOpenPassIsNotTestedAgain(t *testing.T) {
	var stop atomic.Bool

	cond := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(!stop.Load()), nil
		})

	lc, err := activities.NewStandardLoop(cond, activities.WithTestBefore(),
		activities.WithLoopResultArray("list", "out"))
	require.NoError(t, err)

	doc, s, runs, gate := waitingPass(t, "tested", lc)

	stop.Store(true)
	gate.Store(1000)

	inst := restoreToDone(t, doc, s)
	requireSlots(t, inst, "list", "v0")
	require.EqualValues(t, 1, runs[0].Load())
	require.Zero(t, runs[1].Load())

	for _, tr := range inst.tracks {
		require.False(t, tr.resumesPass, "a later loop of the token tests its first pass")
	}
}

// FIX-057 T-11: which restored scopes are over.
func TestARestoredScopeWithNothingInItIsOver(t *testing.T) {
	_, ls, node, host := decoratorFixture(t)
	path := scope.DataPath("/std-loop-sp/sp-body")

	for name, tc := range map[string]struct {
		entry scopeEntry
		over  bool
	}{
		"empty":                    {scopeEntry{}, true},
		"a track runs":             {scopeEntry{active: 1}, false},
		"an abort is on":           {scopeEntry{aborting: true}, false},
		"an offer waits":           {scopeEntry{adHoc: &adHocProgress{offered: []flow.Node{node}}}, false},
		"an ad-hoc body has ended": {scopeEntry{adHoc: &adHocProgress{}}, true},
	} {
		tc.entry.host, tc.entry.awaitAttach = host, true
		ls.scopes[path] = &tc.entry
		ls.drainRestoredScopes()

		require.Equal(t, tc.over, tc.entry.drainPending, name)
	}
}

// FIX-057 T-15: a restored host fails before it has attached to its scope. The scope is
// canceled, and a retry of the incident opens a new one.
func TestAHostThatFailsBeforeTheAttachLeavesNoScope(t *testing.T) {
	var broken atomic.Bool

	card := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(0)),
		func(context.Context, data.Source) (data.Value, error) {
			if broken.Load() {
				return nil, errors.New("no cardinality")
			}

			return values.NewVariable(3), nil
		})

	lc, err := activities.NewMultiInstance(activities.WithCardinality(card),
		activities.WithSequential())
	require.NoError(t, err)

	doc, s, _, gate := waitingPass(t, "failing", lc)

	broken.Store(true)

	inst, err := Restore(doc, s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	require.NoError(t, inst.Run(ctx))
	require.Eventually(t, func() bool { return inst.OpenIncidents() == 1 },
		5*time.Second, time.Millisecond)

	broken.Store(false)
	gate.Store(1000)

	incs := inst.IncidentViews()
	require.Len(t, incs, 1)

	served, err := inst.SubmitIncidentOp(ctx, IncidentRetry, incs[0].ID)
	require.NoError(t, err)
	require.True(t, served)

	select {
	case <-inst.Done():
		require.Equal(t, Completed, inst.State())

	case <-time.After(5 * time.Second):
		t.Fatal("the retry waits for the scope of the failed attempt")
	}
}

// FIX-057 T-12: nothing starts in a scope that was ended before the re-attach.
func TestNothingGoesOnInAnEndedScope(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	host := inst.tracks[firstTrackID(inst)]
	node := host.currentStep().node

	path, err := inst.sc.root.Append("ended")
	require.NoError(t, err)

	inner, err := path.Append("inner")
	require.NoError(t, err)

	for _, p := range []scope.DataPath{path, inner} {
		require.NoError(t, inst.sc.plane.OpenScope(p))
		ls.scopes[p] = &scopeEntry{host: host, node: node, active: 1, awaitAttach: true}
	}

	handler, err := newTrack(node, inst, nil)
	require.NoError(t, err)

	handler.scopePath = path
	inst.tracks[handler.ID()] = handler
	ls.sweeps[handler.ID()] = &sweepRun{
		entry: &ledgerEntry{},
		sweep: &compSweep{path: path, queue: []*ledgerEntry{{handlerID: node.ID()}}},
	}

	es := escEventSub(t, "eh", "E1", &atomic.Int32{}, false)
	_, def, ok := triggeredStartOf(es)
	require.True(t, ok)

	ls.scopeHandlers[path] = []*scopeHandlerWatch{{
		inst: inst, handler: es, def: def, path: path, loopOwned: true,
	}}

	failed := &incident{id: "i", scopePath: path, state: incidentOpen}
	inst.incidents["i"] = failed

	before := len(inst.tracks)

	ls.endScopeEarly(t.Context(), path, ls.scopes[path], observability.PhaseTerminated)
	ls.compensationTrackEnded(t.Context(), handler, false)

	require.Len(t, inst.tracks, before, "no further handler is started")
	require.Contains(t, ls.scopes, path, "the host attaches to it yet")

	doc, reason := ls.captureDocument(t.Context())
	require.Empty(t, reason)
	require.True(t, slices.ContainsFunc(doc.Scopes, func(r checkpoint.ScopeRecord) bool {
		return r.Path == string(path) && r.Ending == string(observability.PhaseTerminated)
	}), "a restart learns of the end")

	require.NotContains(t, ls.scopes, inner)
	require.Empty(t, ls.scopeHandlers[path], "no event starts a handler there")
	require.Equal(t, incidentOvertaken, failed.state, "nobody can retry it")
}
