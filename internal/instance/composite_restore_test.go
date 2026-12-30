package instance

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/generated/mockeventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// SRD-082 M1 (T-2/T-3/T-4): schema-3 compatibility, the composite
// double-execution fix and sequential iteration restore-at-position.
//
// The parks are GATED CONDITIONALS: the body's catch fires at arming
// while the gate allows the pass, and parks otherwise — so a capture
// lands at a deterministic position, and a restored catch re-evaluates
// at re-arming (the recovery contract) against the reopened gate.

// laxEP is an event producer stub tolerating the full register /
// unregister / propagate traffic of a running instance.
func laxEP(t *testing.T) *mockeventproc.MockEventProducer {
	t.Helper()

	ep := mockeventproc.NewMockEventProducer(t)
	ep.EXPECT().RegisterEvent(mock.Anything, mock.Anything).
		Return(nil).Maybe()
	ep.EXPECT().UnregisterEvent(mock.Anything, mock.Anything).
		Return(nil).Maybe()
	ep.EXPECT().PropagateEvent(mock.Anything, mock.Anything).
		Return(nil).Maybe()

	return ep
}

// gatedCond is a conditional definition true iff gate > floor(lc),
// where lc is the bound loopCounter (0 when none is in scope).
func gatedCond(
	t *testing.T, gate *atomic.Int32,
) *events.ConditionalEventDefinition {
	t.Helper()

	expr := goexpr.Must(nil,
		data.MustItemDefinition(values.NewVariable(false)),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			lc := 0
			if d, err := ds.Find(ctx, "loopCounter"); err == nil {
				if v, ok := d.Value().Get(ctx).(int); ok {
					lc = v
				}
			}

			return values.NewVariable(int(gate.Load()) > lc), nil
		})

	def, err := events.NewConditionalEventDefinition(expr)
	require.NoError(t, err)

	return def
}

// gatedBodyProcess builds start → body(SubProcess[, loop lch]) → end
// with the body b-start → work(op) → catch(gated) → b-end, every
// node id PINNED so one snapshot serves capture and restore.
func gatedBodyProcess(
	t *testing.T, key string, op service.Operation, gate *atomic.Int32,
	lch activities.LoopCharacteristics, props ...*data.Property,
) *snapshot.Snapshot {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key),
		data.WithProperties(props...))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start",
		foundation.WithID(key+"-start"))
	require.NoError(t, err)

	spOpts := []options.Option{foundation.WithID(key + "-body")}
	if lch != nil {
		spOpts = append(spOpts, activities.WithLoop(lch))
	}

	body, err := activities.NewSubProcess("body", spOpts...)
	require.NoError(t, err)

	bStart, err := events.NewStartEvent("b-start",
		foundation.WithID(key+"-b-start"))
	require.NoError(t, err)

	work, err := activities.NewServiceTask("work", op,
		activities.WithoutParams(), foundation.WithID(key+"-work"))
	require.NoError(t, err)

	catch, err := events.NewIntermediateCatchEvent("b-catch",
		gatedCond(t, gate), foundation.WithID(key+"-b-catch"))
	require.NoError(t, err)

	bEnd, err := events.NewEndEvent("b-end",
		foundation.WithID(key+"-b-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{bStart, work, catch, bEnd} {
		require.NoError(t, body.Add(e))
	}

	link(t, bStart, work)
	link(t, work, catch)
	link(t, catch, bEnd)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, body, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, body)
	link(t, body, end)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	return s
}

// captureAt runs an armed instance until the repository holds a
// checkpoint matching want, returns a deep copy of that document, and
// abandons the run (cancel without waiting — the crash shape).
func captureAt(
	t *testing.T, s *snapshot.Snapshot,
	want func(*checkpoint.Document) bool,
) *checkpoint.Document {
	t.Helper()

	rt := cpRuntime(t)
	ep := laxEP(t)

	inst, err := New(s, scope.EmptyDataPath, rt, ep, nil,
		WithCheckpointing("engine-A", "engine-A", time.Minute))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, inst.Run(ctx))

	var doc, last *checkpoint.Document

	if !assert.Eventually(t, func() bool {
		rec, ok, err := rt.Repository().Load(context.Background(), inst.ID())
		if err != nil || !ok {
			return false
		}

		d, err := checkpoint.Unmarshal(rec.Payload)
		if err != nil {
			return false
		}

		last = d
		if !want(d) {
			return false
		}

		doc = d

		return true
	}, 3*time.Second, 2*time.Millisecond) {
		if last != nil {
			for _, tr := range last.Tracks {
				t.Logf("last doc track: node=%s state=%s mi=%+v",
					tr.NodeID, tr.State, tr.MI)
			}

			for _, sc := range last.Scopes {
				t.Logf("last doc scope: %s", sc.Path)
			}

			for _, g := range last.MIGroups {
				t.Logf("last doc group: host=%s n=%d open=%v",
					g.HostTrack, g.N, g.Open)
			}
		}

		t.Fatal("the wanted checkpoint never appeared")
	}

	cancel() // abandon; the captured copy is the restore source

	return doc
}

// restoreToDone restores doc over the SAME snapshot and runs the
// instance to completion.
func restoreToDone(
	t *testing.T, doc *checkpoint.Document, s *snapshot.Snapshot,
) *Instance {
	t.Helper()

	ep := laxEP(t)

	restored, err := Restore(doc, s, scope.EmptyDataPath,
		cpRuntime(t), ep, nil, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, restored.Run(ctx))

	select {
	case <-restored.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the restored instance did not finish")
	}

	require.Equal(t, Completed, restored.State())

	return restored
}

// openScope reports whether the document holds an open non-root scope
// (the composite body is in flight) — the root is the single-segment
// process path, so depth means a second separator.
func openScope(d *checkpoint.Document) bool {
	for _, sc := range d.Scopes {
		if strings.Count(sc.Path, "/") > 1 {
			return true
		}
	}

	return false
}

// hostMI returns the recorded iteration position of the body host, or
// nil.
//
// A composite's position is the executor set (SRD-090.A FR-6, M3a): it was
// the `MI` mirror until its instances became executors, and nothing writes
// that mirror any more. The fields these tests read — N, Completed,
// ConditionMet, Staging — carry the same meanings under the new name, which
// is why they assert unchanged.
func hostMI(d *checkpoint.Document, key string) *checkpoint.IterationRecord {
	for i := range d.Tracks {
		if d.Tracks[i].NodeID == key+"-body" {
			return d.Tracks[i].Iteration
		}
	}

	return nil
}

// parked reports whether a track is held at a wait — the recorded evidence
// that the body pass before it is done. A capture predicate must require the
// state its test then asserts, or it can match an earlier checkpoint.
func parked(d *checkpoint.Document) bool {
	for _, tr := range d.Tracks {
		if tr.State == TrackWaitForEvent.String() {
			return true
		}
	}

	return false
}

// TestCompositeRestoreRunsBodyOnce is the T-3 double-execution
// regression: a plain composite captured mid-body restores with the
// drained scope resuming its host exactly once — the body's work is
// never re-executed.
func TestCompositeRestoreRunsBodyOnce(t *testing.T) {
	var count, gate atomic.Int32 // gate 0: the catch parks after work ran

	s := gatedBodyProcess(t, "cr-plain", countOp(t, &count), &gate, nil)

	// The capture must require the PARKED catch, not merely two tracks: the
	// host-opens-scope checkpoint also carries an open scope and two tracks
	// (host + the body track, mid-flight), and restoring from THAT one
	// re-runs the body correctly — it records no body pass. Polling caught
	// it under gate load, and the test read the re-execution as the FR-5
	// regression it exists to catch (#356).
	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return openScope(d) && len(d.Tracks) == 2 && parked(d)
	})

	require.Equal(t, int32(1), count.Load(), "one body pass before the crash")

	gate.Store(1) // reopen the gate; the restored catch fires at re-arming
	restoreToDone(t, doc, s)

	require.Equal(t, int32(1), count.Load(),
		"the restored body must NOT re-execute (FR-5)")
}

// TestSequentialMIRestoresAtPass is T-4's MI half: captured with pass 1
// parked, the restored decorator resumes AT pass 1 — pass 0 never
// re-runs, its staged output survives, and the assembled output is
// complete.
func TestSequentialMIRestoresAtPass(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var count, gate atomic.Int32

	gate.Store(1) // pass 0 flows through; pass 1 parks at its catch

	mi, err := activities.NewMultiInstance(
		activities.WithSequential(),
		activities.WithInputCollection("items", "item"),
		activities.WithOutputCollection("outs", "res"))
	require.NoError(t, err)

	items := data.MustProperty("items",
		data.MustItemDefinition(values.NewArray("a", "b", "c"),
			foundation.WithID("items")),
		data.ReadyDataState)

	// the body reads its input item and writes the output item the
	// sequential capture stages at each drain.
	op, err := gooper.New("cr-mi-op",
		func(ctx context.Context, r service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			count.Add(1)

			d, err := r.GetData("item")
			if err != nil {
				return nil, err
			}

			v, _ := d.Value().Get(ctx).(string)

			return data.MustItemDefinition(
				values.NewVariable("R:"+v), foundation.WithID("res")), nil
		})
	require.NoError(t, err)

	s := gatedBodyProcess(t, "cr-mi", op, &gate, mi, items)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		rec := hostMI(d, "cr-mi")

		return rec != nil && rec.Completed == 1 && openScope(d) &&
			atCatch(d, "cr-mi") == 1
	})

	require.Equal(t, int32(2), count.Load(),
		"passes 0 and 1 each ran their work before the crash")

	rec := hostMI(doc, "cr-mi")
	require.Equal(t, 3, rec.N, "the frozen activation count rides the record")
	require.NotEmpty(t, rec.Staging, "pass 0's staged output rides the record")

	gate.Store(3) // open every remaining pass
	restored := restoreToDone(t, doc, s)

	require.Equal(t, int32(3), count.Load(),
		"only pass 2's work runs after the restore — nothing re-executes")

	d, err := restored.sc.plane.GetData(restored.sc.root, "outs")
	require.NoError(t, err)

	col, ok := d.Value().(data.Collection)
	require.True(t, ok)
	require.Equal(t, []any{"R:a", "R:b", "R:c"},
		col.GetAll(context.Background()),
		"the assembled output holds every pass — the restored pass-0 "+
			"element uniform with the live ones")
}

// TestStandardLoopRestoresAtPass is T-4's Standard-Loop half: the
// restored composite loop resumes at the recorded pass.
func TestStandardLoopRestoresAtPass(t *testing.T) {
	var count, gate atomic.Int32

	gate.Store(1) // pass 0 through; pass 1 parks

	sl, err := activities.NewStandardLoop(loopCondLt(t, 3))
	require.NoError(t, err)

	s := gatedBodyProcess(t, "cr-sl", countOp(t, &count), &gate, sl)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		rec := hostMI(d, "cr-sl")

		return rec != nil && rec.Completed == 1 && openScope(d) &&
			atCatch(d, "cr-sl") == 1
	})

	require.Equal(t, int32(2), count.Load())

	gate.Store(10)
	restoreToDone(t, doc, s)

	require.Equal(t, int32(3), count.Load(),
		"3 passes total across the crash — none re-executed")
}

// TestSchemaThreeDocumentRestores is T-2: a pre-fidelity (schema 3)
// document — no position records — restores exactly as today.
func TestSchemaThreeDocumentRestores(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	_, inst, doc, cancel := parkAndInspect(t)
	cancel()

	raw, err := doc.Marshal()
	require.NoError(t, err)

	// rewrite the wire form to schema 3 — the shape every pre-SRD-082
	// engine wrote (its guards ensured no construct was in flight).
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	m["schema"] = 3
	delete(m, "calls")
	delete(m, "mi_groups")
	delete(m, "sweeps")

	old, err := json.Marshal(m)
	require.NoError(t, err)

	back, err := checkpoint.Unmarshal(old)
	require.NoError(t, err)
	require.Equal(t, 3, back.Schema)

	s2 := condSnapshotFor(t, back)

	ep := laxEP(t)

	restored, err := Restore(back, s2, scope.EmptyDataPath,
		cpRuntime(t), ep, nil, nil)
	require.NoError(t, err)
	require.Equal(t, inst.ID(), restored.ID())
	require.Len(t, restored.tracks, 1,
		"the parked track rebuilds; absent records rebuild nothing")
}

// miCapturedDoc runs the T-4 scenario to its pass-1 park and returns
// the captured document plus the snapshot and counters for restores.
func miCapturedDoc(
	t *testing.T, key string, cond data.FormalExpression,
) (*checkpoint.Document, *snapshot.Snapshot, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	var count, gate atomic.Int32

	gate.Store(1)

	opts := []activities.MultiInstanceOption{
		activities.WithSequential(),
		activities.WithInputCollection("items", "item"),
		activities.WithOutputCollection("outs", "res"),
	}
	if cond != nil {
		opts = append(opts, activities.WithCompletionCondition(cond))
	}

	mi, err := activities.NewMultiInstance(opts...)
	require.NoError(t, err)

	items := data.MustProperty("items",
		data.MustItemDefinition(values.NewArray("a", "b", "c"),
			foundation.WithID("items")),
		data.ReadyDataState)

	op, err := gooper.New(key+"-op",
		func(ctx context.Context, r service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			count.Add(1)

			d, err := r.GetData("item")
			if err != nil {
				return nil, err
			}

			v, _ := d.Value().Get(ctx).(string)

			return data.MustItemDefinition(
				values.NewVariable("R:"+v), foundation.WithID("res")), nil
		})
	require.NoError(t, err)

	s := gatedBodyProcess(t, key, op, &gate, mi, items)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		rec := hostMI(d, key)

		return rec != nil && rec.Completed == 1 && openScope(d) &&
			atCatch(d, key) == 1
	})

	return doc, s, &count, &gate
}

// TestSequentialMIRestoreHonorsRecordedStop: a recorded ConditionMet
// ends the iteration at restore — completed passes stand, nothing else
// launches (SRD-082 FR-3).
func TestSequentialMIRestoreHonorsRecordedStop(t *testing.T) {
	doc, s, count, gate := miCapturedDoc(t, "cr-mistop", nil)

	// what the runner's scopeNote would have recorded had the condition
	// fired at pass 0's drain.
	rec := hostMI(doc, "cr-mistop")
	rec.ConditionMet = true

	// drop the in-flight pass-1 state: the stop stands ahead of it —
	// the capture the note precedes carries only the completed passes.
	trimToCompletedPasses(doc, "cr-mistop")

	gate.Store(3)
	restored := restoreToDone(t, doc, s)

	require.Equal(t, int32(2), count.Load(),
		"no further pass launches after the recorded stop")

	d, err := restored.sc.plane.GetData(restored.sc.root, "outs")
	require.NoError(t, err)

	col, _ := d.Value().(data.Collection)
	require.Equal(t, []any{"R:a", nil, nil}, col.GetAll(context.Background()),
		"the published output is the completed passes' staging, with a gap for each "+
			"iteration that never ran")
	require.Equal(t, iterationFact{
		Kind: iterKindMISequential, Total: 3, Completed: 1, Terminated: 2,
	}, restored.iterations.byActivity["cr-mistop-body"])
}

// TestSequentialMIRestoreReevaluatesCondition: when the capture
// predates the runner's note, the seeded runner re-evaluates the SAME
// predicate over the restored data — a true verdict stops the
// iteration without launching further passes (SRD-082 FR-3).
func TestSequentialMIRestoreReevaluatesCondition(t *testing.T) {
	var stopNow atomic.Bool

	cond := goexpr.Must(nil,
		data.MustItemDefinition(values.NewVariable(false)),
		func(_ context.Context, _ data.Source) (data.Value, error) {
			return values.NewVariable(stopNow.Load()), nil
		})

	doc, s, count, gate := miCapturedDoc(t, "cr-mireval", cond)

	trimToCompletedPasses(doc, "cr-mireval")

	stopNow.Store(true) // the restored predicate now holds
	gate.Store(3)
	restored := restoreToDone(t, doc, s)

	require.Equal(t, int32(2), count.Load(),
		"the re-evaluated condition stops the iteration at the seed")

	d, err := restored.sc.plane.GetData(restored.sc.root, "outs")
	require.NoError(t, err)

	col, _ := d.Value().(data.Collection)
	require.Equal(t, []any{"R:a", nil, nil}, col.GetAll(context.Background()))
}

// trimToCompletedPasses drops the in-flight pass from a captured MI
// document: the open body scope and its inner tracks — the shape a
// capture between passes writes.
func trimToCompletedPasses(doc *checkpoint.Document, key string) {
	scopes := doc.Scopes[:0]

	for _, sc := range doc.Scopes {
		if strings.Count(sc.Path, "/") <= 1 {
			scopes = append(scopes, sc)
		}
	}

	doc.Scopes = scopes

	tracks := doc.Tracks[:0]

	for _, tr := range doc.Tracks {
		if tr.NodeID == key+"-body" {
			tracks = append(tracks, tr)
		}
	}

	doc.Tracks = tracks
}

// TestRestoredScopeWithoutHostFailsLoud: a document whose scope and
// track tables disagree — an open composite scope with no host track —
// fails the restore loudly (SRD-082 FR-5, NFR-2).
func TestRestoredScopeWithoutHostFailsLoud(t *testing.T) {
	var count, gate atomic.Int32

	s := gatedBodyProcess(t, "cr-nohost", countOp(t, &count), &gate, nil)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return openScope(d) && len(d.Tracks) == 2
	})

	// corrupt: drop the HOST track, keep its open scope.
	tracks := doc.Tracks[:0]

	for _, tr := range doc.Tracks {
		if tr.NodeID != "cr-nohost-body" {
			tracks = append(tracks, tr)
		}
	}

	doc.Tracks = tracks

	ep := laxEP(t)

	restored, err := Restore(doc, s, scope.EmptyDataPath,
		cpRuntime(t), ep, nil, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, restored.Run(ctx))

	// the instance itself is alive in the store, and another engine may be able
	// to take it over (ADR-033, §2.8); the loud half is the Failed fact.
	require.Eventually(t, func() bool {
		return restored.State() == Detached
	}, 3*time.Second, 5*time.Millisecond,
		"the adoption must fail the instance loud, never run it wrong")
	require.ErrorContains(t, restored.LastErr(), "has no host track",
		"the refusal must fail for the EXPECTED reason (review note T1)")
}

// TestIncidentPinHoldsRestoredScope: a restored open incident inside a
// composite scope keeps holding it (SRD-079 §3.2 over SRD-082 FR-5) —
// the scope never drains past the pin, so the host stays parked.
func TestIncidentPinHoldsRestoredScope(t *testing.T) {
	var count, gate atomic.Int32

	s := gatedBodyProcess(t, "cr-pin", countOp(t, &count), &gate, nil)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return openScope(d) && len(d.Tracks) == 2
	})

	var bodyPath string

	for _, sc := range doc.Scopes {
		if strings.Count(sc.Path, "/") > 1 {
			bodyPath = sc.Path
		}
	}

	doc.Incidents = append(doc.Incidents, checkpoint.IncidentRecord{
		FirstAt:   time.Now(),
		LastAt:    time.Now(),
		ID:        "inc-1",
		NodeID:    "cr-pin-work",
		TrackID:   "gone-track",
		ScopePath: bodyPath,
		Cause:     "synthetic",
		State:     "open",
		Attempts:  1,
	})

	ep := laxEP(t)

	restored, err := Restore(doc, s, scope.EmptyDataPath,
		cpRuntime(t), ep, nil, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	gate.Store(1) // the catch fires; only the incident pin remains

	require.NoError(t, restored.Run(ctx))

	// the body's live track drains, the pin holds: never Completed.
	require.Never(t, func() bool {
		return restored.State() == Completed
	}, 400*time.Millisecond, 20*time.Millisecond,
		"an open incident's pin must survive the restore")

	// timing-independent anchors (review note T2): after the window the
	// instance still runs Active and the incident is still open — a
	// broken pin fails these regardless of scheduler load.
	require.Equal(t, Active, restored.State())

	open := false

	for _, inc := range restored.IncidentViews() {
		if inc.State == "open" {
			open = true
		}
	}

	require.True(t, open, "the restored incident must still be open")
}

// TestSeedStagingRefusals: the staging seed refuses garbage and a
// non-collection encoding loud (SRD-082 FR-3, NFR-2).
func TestSeedStagingRefusals(t *testing.T) {
	ctx := t.Context()

	_, err := seedStaging(ctx, json.RawMessage(`{broken`))
	require.Error(t, err, "undecodable staging must refuse")

	scalar, err := checkpoint.EncodeValue(ctx, "test",
		values.NewVariable("not-a-collection"))
	require.NoError(t, err)

	_, err = seedStaging(ctx, scalar)
	require.Error(t, err)
	require.Contains(t, err.Error(), "isn't a collection")
}

// TestRestoredScopeHostSegOverride: a host carrying a per-fire scope
// segment (the Event Sub-Process convention) resolves through its
// override, not the node-derived segment.
func TestRestoredScopeHostSegOverride(t *testing.T) {
	var count, gate atomic.Int32

	s := gatedBodyProcess(t, "cr-seg", countOp(t, &count), &gate, nil)

	body, ok := s.NodeByID("cr-seg-body")
	require.True(t, ok)

	host := &track{
		steps:     []*stepInfo{{node: body}},
		scopePath: scope.DataPath("/cr-seg"),
		scopeSeg:  "fire-7",
	}

	child, err := host.scopePath.Append("fire-7")
	require.NoError(t, err)

	got, node, ord := restoredScopeHost([]*track{host}, host.scopePath, child)
	require.Same(t, host, got)
	require.Equal(t, "cr-seg-body", node.ID())
	require.Equal(t, -1, ord, "the host's OWN scope, not an instance of it")

	// the node-derived segment no longer matches under the override.
	plain, err := host.scopePath.Append("sp-cr-seg-body")
	require.NoError(t, err)

	miss, _, _ := restoredScopeHost([]*track{host}, host.scopePath, plain)
	require.Nil(t, miss)
}

// restoreExpectFault restores doc and runs it, requiring the instance
// to finish NOT Completed AND to carry the expected cause — an
// unrelated fault must not satisfy a refusal test
// (independent-review note T1).
func restoreExpectFault(
	t *testing.T, doc *checkpoint.Document, s *snapshot.Snapshot,
	cause string,
) {
	t.Helper()

	ep := laxEP(t)

	restored, err := Restore(doc, s, scope.EmptyDataPath,
		cpRuntime(t), ep, nil, nil)
	require.NoError(t, err)
	savesItsRecord(t, restored)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, restored.Run(ctx))

	select {
	case <-restored.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the faulted instance did not finish")
	}

	require.NotEqual(t, Completed, restored.State())

	if cause == "" {
		return
	}

	// the refusal surfaces in one of two loud shapes: an ADOPTION
	// failure lands terminal with the error on the instance, a
	// DECORATOR seed refusal faults its track and raises a durable
	// incident (the SRD-079 fault model). Either way the EXPECTED
	// cause must be there — an unrelated fault must not pass.
	if err := restored.LastErr(); err != nil {
		require.ErrorContains(t, err, cause,
			"the refusal must fail for the EXPECTED reason")

		return
	}

	for _, iv := range restored.IncidentViews() {
		if iv.State == "open" && strings.Contains(iv.Cause, cause) {
			return
		}
	}

	t.Fatalf("no terminal error and no open incident carries %q", cause)
}

// TestSequentialMIRestoreRefusals: a restored position the live data
// cannot honor refuses loud — a frozen N beyond the collection,
// garbage staging, an erroring re-evaluated condition (SRD-082 FR-3).
func TestSequentialMIRestoreRefusals(t *testing.T) {
	t.Run("a frozen N beyond the input collection", func(t *testing.T) {
		doc, s, _, gate := miCapturedDoc(t, "cr-mibadn", nil)

		hostMI(doc, "cr-mibadn").N = 5 // the collection holds 3

		gate.Store(5)
		restoreExpectFault(t, doc, s, "the recorded activation froze")
	})

	t.Run("garbage staging", func(t *testing.T) {
		doc, s, _, gate := miCapturedDoc(t, "cr-mibadstage", nil)

		hostMI(doc, "cr-mibadstage").Staging = json.RawMessage(`{broken`)

		gate.Store(3)
		restoreExpectFault(t, doc, s, "staging decoding failed")
	})

	t.Run("an erroring re-evaluated condition", func(t *testing.T) {
		var boomNow atomic.Bool

		boom := goexpr.Must(nil,
			data.MustItemDefinition(values.NewVariable(false)),
			func(_ context.Context, _ data.Source) (data.Value, error) {
				if boomNow.Load() {
					return nil, errs.New(errs.M("cond boom"),
						errs.C(errorClass, errs.OperationFailed))
				}

				return values.NewVariable(false), nil
			})

		doc, s, _, gate := miCapturedDoc(t, "cr-miboom", boom)

		boomNow.Store(true) // healthy during the run, erroring at restore

		trimToCompletedPasses(doc, "cr-miboom")

		gate.Store(3)
		restoreExpectFault(t, doc, s, "cond boom")
	})
}

// TestSequentialMIRestoreAtPassZero: a capture parked in pass 0 seeds
// completed=0 — the whole iteration runs post-restore, nothing twice.
func TestSequentialMIRestoreAtPassZero(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var count, gate atomic.Int32 // gate 0: pass 0 parks at its catch

	mi, err := activities.NewMultiInstance(
		activities.WithSequential(),
		activities.WithInputCollection("items", "item"))
	require.NoError(t, err)

	items := data.MustProperty("items",
		data.MustItemDefinition(values.NewArray("a", "b", "c"),
			foundation.WithID("items")),
		data.ReadyDataState)

	s := gatedBodyProcess(t, "cr-mi0", countOp(t, &count), &gate, mi, items)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		rec := hostMI(d, "cr-mi0")

		return rec != nil && rec.Completed == 0 && openScope(d) &&
			atCatch(d, "cr-mi0") == 1
	})

	require.Equal(t, int32(1), count.Load(), "pass 0's work ran pre-crash")

	gate.Store(3)
	restoreToDone(t, doc, s)

	require.Equal(t, int32(3), count.Load(),
		"passes 1 and 2 run once each; pass 0 never re-executes")
}

// TestCaptureDefersOnUncodableStaging: an unserializable staged output
// defers the checkpoint loudly at capture (ADR-033, §2.1, item 3) instead of
// writing a torn record.
func TestCaptureDefersOnUncodableStaging(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var gate atomic.Int32

	gate.Store(1) // pass 0 through (staging one chan), pass 1 parks

	mi, err := activities.NewMultiInstance(
		activities.WithSequential(),
		activities.WithInputCollection("items", "item"),
		activities.WithOutputCollection("outs", "res"))
	require.NoError(t, err)

	items := data.MustProperty("items",
		data.MustItemDefinition(values.NewArray("a", "b"),
			foundation.WithID("items")),
		data.ReadyDataState)

	op, err := gooper.New("cr-hot-op",
		func(_ context.Context, _ service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			return data.MustItemDefinition(
				values.NewVariable(make(chan int)),
				foundation.WithID("res")), nil
		})
	require.NoError(t, err)

	s := gatedBodyProcess(t, "cr-hot", op, &gate, mi, items)

	rt := cpRuntime(t)
	sink := &cpSink{}
	ep := laxEP(t)

	inst, err := New(s, scope.EmptyDataPath, rt.WithReporter(sink), ep, nil,
		WithCheckpointing("engine-A", "engine-A", time.Minute))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, inst.Run(ctx))

	require.Eventually(t, func() bool {
		return sink.hasDeferralReason("encode:")
	}, 3*time.Second, 5*time.Millisecond,
		"the deferral must carry the ENCODE reason (review note T3)")
}

// atCatch counts the body tracks of gatedBodyProcess recorded at the catch. One
// that is recorded earlier, at the work, rightly repeats the work after a restore,
// so a test that counts the runs of the work has to wait for it.
func atCatch(d *checkpoint.Document, key string) int {
	n := 0

	for i := range d.Tracks {
		if d.Tracks[i].NodeID == key+"-b-catch" {
			n++
		}
	}

	return n
}

// parallelCapturedDoc runs a 3-instance parallel MI to "one completed,
// two parked" and captures that document.
func parallelCapturedDoc(
	t *testing.T, key string, withOutput bool,
) (*checkpoint.Document, *snapshot.Snapshot, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	var count, gate atomic.Int32

	gate.Store(1) // instance 0's catch fires at arming; 1 and 2 park

	opts := []activities.MultiInstanceOption{
		activities.WithInputCollection("items", "item"),
	}
	if withOutput {
		opts = append(opts, activities.WithOutputCollection("outs", "res"))
	}

	mi, err := activities.NewMultiInstance(opts...)
	require.NoError(t, err)

	items := data.MustProperty("items",
		data.MustItemDefinition(values.NewArray("a", "b", "c"),
			foundation.WithID("items")),
		data.ReadyDataState)

	op, err := gooper.New(key+"-op",
		func(ctx context.Context, r service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			count.Add(1)

			if !withOutput {
				return nil, nil
			}

			d, err := r.GetData("item")
			if err != nil {
				return nil, err
			}

			v, _ := d.Value().Get(ctx).(string)

			return data.MustItemDefinition(
				values.NewVariable("R:"+v), foundation.WithID("res")), nil
		})
	require.NoError(t, err)

	s := gatedBodyProcess(t, key, op, &gate, mi, items)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		rec := fanOutRecord(d, key+"-body")

		return rec != nil && runningOrdinals(rec) != nil &&
			len(runningOrdinals(rec)) == 2 && atCatch(d, key) == 2
	})

	return doc, s, &count, &gate
}

// fanOutRecord finds the executor set a fanned-out host recorded — the
// document's whole account of a parallel Multi-Instance's position now that
// the group record is gone (SRD-090.A FR-6). Its still-open instance scopes
// are in the Scopes table, named by their ordinals.
func fanOutRecord(
	d *checkpoint.Document, nodeID string,
) *checkpoint.IterationRecord {
	for i := range d.Tracks {
		rec := &d.Tracks[i]
		if rec.NodeID == nodeID && rec.Iteration != nil &&
			rec.Iteration.Kind == iterKindMIParallel {
			return rec.Iteration
		}
	}

	return nil
}

// runningOrdinals lists the instances the record says are still live, in
// ordinal order.
func runningOrdinals(rec *checkpoint.IterationRecord) []int {
	var out []int

	for _, inst := range rec.Instances {
		if inst.State == iterationRunning {
			out = append(out, inst.Ordinal)
		}
	}

	sort.Ints(out)

	return out
}

// TestParallelMIRestoresOpenSet is T-5: the restored group re-opens
// exactly the still-open ordinals over their restored data, the
// completed instance's staged output survives, nothing re-executes,
// and the assembled output is complete and uniform.
func TestParallelMIRestoresOpenSet(t *testing.T) {
	doc, s, count, gate := parallelCapturedDoc(t, "cr-par", true)

	require.Equal(t, int32(3), count.Load(),
		"every instance ran its work before the crash (parallel)")

	rec := fanOutRecord(doc, "cr-par-body")
	require.Equal(t, 3, rec.N)
	require.NotEmpty(t, rec.Staging)
	require.Equal(t, []int{1, 2}, runningOrdinals(rec),
		"instances 1 and 2 are still live; 0 completed before the crash")
	require.Equal(t, 1, rec.Completed)

	// their scopes are the open set — the record does not carry one, and
	// does not need to: the ordinal is in the path (SRD-090.A M3b).
	paths := make([]string, 0, len(doc.Scopes))
	for _, sr := range doc.Scopes {
		paths = append(paths, sr.Path)
	}

	require.ElementsMatch(t,
		[]string{
			"/cr-par",
			"/cr-par/sp-cr-par-body-1",
			"/cr-par/sp-cr-par-body-2",
		}, paths, "exactly the live instances' scopes are still open")

	gate.Store(3)
	restored := restoreToDone(t, doc, s)

	require.Equal(t, int32(3), count.Load(),
		"no instance body re-executes after the restore")

	d, err := restored.sc.plane.GetData(restored.sc.root, "outs")
	require.NoError(t, err)

	col, _ := d.Value().(data.Collection)
	require.Equal(t, []any{"R:a", "R:b", "R:c"},
		col.GetAll(context.Background()),
		"the assembled output: the restored slot uniform with live ones")
}

// TestParallelMIRestoresWithoutOutput: a fan-out assembling no output (nil
// staging) restores and completes the same way.
func TestParallelMIRestoresWithoutOutput(t *testing.T) {
	doc, s, count, gate := parallelCapturedDoc(t, "cr-parnoout", false)

	require.Empty(t, fanOutRecord(doc, "cr-parnoout-body").Staging)

	gate.Store(3)
	restoreToDone(t, doc, s)

	require.Equal(t, int32(3), count.Load())
}

// asSchemaFive rewrites a captured fan-out into the SCHEMA-5 shape: the
// position moves off the host's executor set and onto an MIGroupRecord, which
// is how a document written before SRD-090.A carried it.
//
// Nothing writes that record any more, so this is the only way left to
// exercise the translation that restores such a document (FR-7) — and the
// only way to keep testing its refusals, which are what stop a half-restore
// of a document whose tables disagree.
func asSchemaFive(
	t *testing.T, d *checkpoint.Document, nodeID string,
) *checkpoint.Document {
	t.Helper()

	rec := fanOutRecord(d, nodeID)
	require.NotNil(t, rec)

	grp := checkpoint.MIGroupRecord{N: rec.N, Staging: rec.Staging}

	var hostScope string

	for i := range d.Tracks {
		if d.Tracks[i].NodeID == nodeID && d.Tracks[i].Iteration != nil {
			grp.HostTrack = d.Tracks[i].ID
			hostScope = d.Tracks[i].ScopePath
			d.Tracks[i].Iteration = nil // schema 5 recorded neither half here
		}
	}

	for _, ord := range runningOrdinals(rec) {
		grp.Open = append(grp.Open, checkpoint.OpenScope{
			Path:    hostScope + "/sp-" + nodeID + "-" + itoa(ord),
			Ordinal: ord,
		})
	}

	d.MIGroups = []checkpoint.MIGroupRecord{grp}

	return d
}

// TestParallelMIRestoresFromASchemaFiveGroup: a document that carries the
// retired group record still restores — its open set is translated into the
// instance entries and executor set the decorator now expects (FR-7).
func TestParallelMIRestoresFromASchemaFiveGroup(t *testing.T) {
	doc, s, count, gate := parallelCapturedDoc(t, "cr-parold", true)
	doc = asSchemaFive(t, doc, "cr-parold-body")

	gate.Store(3)
	restored := restoreToDone(t, doc, s)

	require.Equal(t, int32(3), count.Load(),
		"no instance body re-executes after the restore")

	d, err := restored.sc.plane.GetData(restored.sc.root, "outs")
	require.NoError(t, err)

	col, _ := d.Value().(data.Collection)
	require.Equal(t, []any{"R:a", "R:b", "R:c"},
		col.GetAll(context.Background()))
}

// TestParallelMIRestoreRefusals: a schema-5 group record the document cannot
// honor refuses loud (SRD-082 FR-4, NFR-2).
func TestParallelMIRestoreRefusals(t *testing.T) {
	t.Run("garbage group staging", func(t *testing.T) {
		doc, s, _, gate := parallelCapturedDoc(t, "cr-parbadstage", true)
		doc = asSchemaFive(t, doc, "cr-parbadstage-body")

		doc.MIGroups[0].Staging = json.RawMessage(`{broken`)

		gate.Store(3)
		restoreExpectFault(t, doc, s, "staging decoding failed")
	})

	t.Run("a host track the table does not carry", func(t *testing.T) {
		doc, s, _, gate := parallelCapturedDoc(t, "cr-parnohost", true)
		doc = asSchemaFive(t, doc, "cr-parnohost-body")

		doc.MIGroups[0].HostTrack = "gone"

		gate.Store(3)
		restoreExpectFault(t, doc, s,
			"the track table does not carry")
	})

	t.Run("an open scope missing from the scope table", func(t *testing.T) {
		doc, s, _, gate := parallelCapturedDoc(t, "cr-parnoscope", true)
		doc = asSchemaFive(t, doc, "cr-parnoscope-body")

		doc.MIGroups[0].Open[0].Path += "-phantom"

		gate.Store(3)
		restoreExpectFault(t, doc, s,
			"is not in the document's scope table")
	})
}

// restoredLoopState restores doc WITHOUT running it and hands back the
// loop state with the adoption applied — the deterministic way to
// exercise the drain-before-attach orders the scheduler rarely shows.
func restoredLoopState(
	t *testing.T, doc *checkpoint.Document, s *snapshot.Snapshot,
) (*Instance, *loopState, []*track) {
	t.Helper()

	ep := laxEP(t)

	restored, err := Restore(doc, s, scope.EmptyDataPath,
		cpRuntime(t), ep, nil, nil)
	require.NoError(t, err)

	initial := make([]*track, 0, len(restored.tracks))
	for _, tr := range restored.tracks {
		initial = append(initial, tr)
	}

	ls := newLoopState(restored)
	require.NoError(t, ls.adoptRestoredScopes(initial))

	return restored, ls, initial
}

// TestDrainBeforeReAttachSerial: a restored serial scope that drains
// before its runner re-attaches HOLDS the completion; the re-attach
// roundtrip releases it (SRD-082 FR-3 — the miState fence).
func TestDrainBeforeReAttachSerial(t *testing.T) {
	var count, gate atomic.Int32

	s := gatedBodyProcess(t, "cr-hold", countOp(t, &count), &gate, nil)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return openScope(d) && len(d.Tracks) == 2
	})

	restored, ls, initial := restoredLoopState(t, doc, s)

	var child scope.DataPath

	for p := range ls.scopes {
		child = p
	}

	entry := ls.scopes[child]
	entry.awaitAttach = true // the own-iteration posture, forced
	entry.active = 1

	// the inner track drains BEFORE the runner re-attached: held.
	inner := initial[0]
	if inner == entry.host {
		inner = initial[1]
	}

	ls.decScope(context.Background(), inner)
	require.True(t, entry.drainPending, "the drain must hold for the fence")

	if _, open := ls.scopes[child]; !open {
		t.Fatal("the scope must not complete before the re-attach")
	}

	// the runner re-attaches: the reply fences, the held drain completes.
	req := scopeRequest{
		op: scopeOpen, host: entry.host, node: entry.node,
		reply: make(chan scopeReply, 1),
	}
	ls.handleScopeOpen(context.Background(), req)

	r := <-req.reply
	require.NoError(t, r.err)

	_, open := ls.scopes[child]
	require.False(t, open, "the held drain completes on re-attach")

	_ = restored
}

// TestDrainBeforeReAttachParallel: the fanned-out counterpart — a restored
// instance scope that drains BEFORE its executor re-attaches holds the
// completion, and the re-attaching open releases it.
//
// Each instance holds its own: the hold is per-entry, so one instance
// draining early says nothing about its siblings, where the group's
// re-attach released the whole set at once.
func TestDrainBeforeReAttachParallel(t *testing.T) {
	doc, s, _, _ := parallelCapturedDoc(t, "cr-parhold", true)

	restored, ls, initial := restoredLoopState(t, doc, s)

	host := trackByID(initial, hostTrackOf(t, doc, "cr-parhold-body"))
	require.NotNil(t, host)

	open := ls.iterationScopesOf(host)
	require.Len(t, open, 2, "two instances were live at the capture")

	path, other := open[0], open[1]
	entry := ls.scopes[path]
	entry.active = 1

	// the inner track of ONE instance drains before its executor re-attaches.
	var inner *track

	for _, tr := range initial {
		if tr.scopePath == path {
			inner = tr

			break
		}
	}

	require.NotNil(t, inner)

	ls.decScope(context.Background(), inner)
	require.True(t, entry.drainPending, "the drain must hold for the fence")
	require.Contains(t, ls.scopes, path,
		"the scope must not complete before the re-attach")

	// its executor re-attaches — naming its OWN segment, since that is what
	// distinguishes it from its siblings.
	req := scopeRequest{
		op: scopeOpen, host: host, node: entry.node,
		segment: scopeSegment(entry.node) + "-" + itoa(entry.ordinal),
		ordinal: entry.ordinal, drain: make(chan struct{}),
		reply: make(chan scopeReply, 1),
	}
	ls.handleScopeOpen(context.Background(), req)

	require.NoError(t, (<-req.reply).err)
	require.NotContains(t, ls.scopes, path,
		"the held drain completes on re-attach")
	require.Contains(t, ls.scopes, other,
		"and its sibling still waits for its own executor")

	_ = restored
}

// hostTrackOf names the track a document records the fan-out on.
func hostTrackOf(t *testing.T, d *checkpoint.Document, nodeID string) string {
	t.Helper()

	for i := range d.Tracks {
		if d.Tracks[i].NodeID == nodeID && d.Tracks[i].Iteration != nil {
			return d.Tracks[i].ID
		}
	}

	t.Fatalf("no fan-out host track for %q", nodeID)

	return ""
}

// TestGroupRecordOnNonMIHost: a group record naming a host whose node
// is not a Multi-Instance refuses the restore loud.
func TestGroupRecordOnNonMIHost(t *testing.T) {
	var count, gate atomic.Int32

	s := gatedBodyProcess(t, "cr-notmi", countOp(t, &count), &gate, nil)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return openScope(d) && len(d.Tracks) == 2
	})

	var hostID string

	for _, tr := range doc.Tracks {
		if tr.NodeID == "cr-notmi-body" {
			hostID = tr.ID
		}
	}

	doc.MIGroups = append(doc.MIGroups, checkpoint.MIGroupRecord{
		HostTrack: hostID, N: 2,
	})

	gate.Store(1)
	restoreExpectFault(t, doc, s, "is not a Multi-Instance node")
}

// TestParallelCaptureDefersOnUncodableStaging: an unserializable
// element in a GROUP's staging defers the capture loudly, exactly as
// the sequential one does.
func TestParallelCaptureDefersOnUncodableStaging(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var gate atomic.Int32

	gate.Store(1) // instance 0 completes, staging one chan; 1 and 2 park

	mi, err := activities.NewMultiInstance(
		activities.WithInputCollection("items", "item"),
		activities.WithOutputCollection("outs", "res"))
	require.NoError(t, err)

	items := data.MustProperty("items",
		data.MustItemDefinition(values.NewArray("a", "b", "c"),
			foundation.WithID("items")),
		data.ReadyDataState)

	op, err := gooper.New("cr-parhot-op",
		func(_ context.Context, _ service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			return data.MustItemDefinition(
				values.NewVariable(make(chan int)),
				foundation.WithID("res")), nil
		})
	require.NoError(t, err)

	s := gatedBodyProcess(t, "cr-parhot", op, &gate, mi, items)

	rt := cpRuntime(t)
	sink := &cpSink{}
	ep := laxEP(t)

	inst, err := New(s, scope.EmptyDataPath, rt.WithReporter(sink), ep, nil,
		WithCheckpointing("engine-A", "engine-A", time.Minute))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, inst.Run(ctx))

	require.Eventually(t, func() bool {
		return sink.hasDeferralReason("encode:")
	}, 3*time.Second, 5*time.Millisecond,
		"the deferral must carry the ENCODE reason (review note T3)")
}

// blockingCompHandler is an isForCompensation ServiceTask whose op
// counts its runs and blocks until gate closes (or ctx dies) — the
// mid-sweep park the T-6 captures rely on.
func blockingCompHandler(
	t *testing.T, name string, runs *atomic.Int32, gate chan struct{},
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(name+"-op",
		func(ctx context.Context, _ service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			runs.Add(1)

			select {
			case <-gate:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(name, op,
		activities.WithoutParams(), activities.WithCompensation())
	require.NoError(t, err)

	return st
}

// countCompHandler is an isForCompensation ServiceTask that only
// counts its runs.
func countCompHandler(
	t *testing.T, name string, runs *atomic.Int32,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(name+"-op",
		func(_ context.Context, _ service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			runs.Add(1)

			return nil, nil
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(name, op,
		activities.WithoutParams(), activities.WithCompensation())
	require.NoError(t, err)

	return st
}

// sweepProcess builds start → A → B → C → throw(scope-wide, wait) →
// end with per-task compensation handlers, and snapshots it once.
func sweepProcess(
	t *testing.T, key string,
	undoA, undoB, undoC *activities.ServiceTask,
) *snapshot.Snapshot {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key)
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	var hit atomic.Int32

	a := hitTask(t, key+"-A", &hit, "", 0)
	b := hitTask(t, key+"-B", &hit, "", 0)
	c := hitTask(t, key+"-C", &hit, "", 0)

	throw := compThrow(t, "throw", nil, true)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	nodes := []flow.Element{start, a, b, c, throw, end}
	nodes = append(nodes, guardWith(t, a, undoA)...)
	nodes = append(nodes, guardWith(t, b, undoB)...)
	nodes = append(nodes, guardWith(t, c, undoC)...)

	for _, e := range nodes {
		require.NoError(t, p.Add(e))
	}

	linkAll(t,
		[2]flow.Element{start, a},
		[2]flow.Element{a, b},
		[2]flow.Element{b, c},
		[2]flow.Element{c, throw},
		[2]flow.Element{throw, end})

	s, err := snapshot.New(p)
	require.NoError(t, err)

	return s
}

// TestSweepRestoresMidRun is T-6's core: captured with undoC done,
// undoB RUNNING and undoA queued, the restored sweep re-runs undoB
// (at-least-once), runs undoA in order, resumes the thrower and
// completes — no handler lost, none run twice except the running one.
func TestSweepRestoresMidRun(t *testing.T) {
	var aRuns, bRuns, cRuns atomic.Int32

	gate := make(chan struct{})

	undoA := countCompHandler(t, "undoA", &aRuns)
	undoB := blockingCompHandler(t, "undoB", &bRuns, gate)
	undoC := countCompHandler(t, "undoC", &cRuns)

	s := sweepProcess(t, "cr-sweep", undoA, undoB, undoC)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return len(d.Sweeps) == 1 && d.Sweeps[0].Running != nil &&
			d.Sweeps[0].Running.ActivityName == "cr-sweep-B" &&
			len(d.Sweeps[0].Queue) == 1
	})

	rec := d0(doc)
	require.True(t, rec.Wait)
	require.NotEmpty(t, rec.ThrowerTrack)
	require.Equal(t, "cr-sweep-A", rec.Queue[0].ActivityName,
		"the remaining queue keeps reverse completion order")
	require.EqualValues(t, 1, cRuns.Load())
	require.EqualValues(t, 0, aRuns.Load())

	// the record says that undoB runs; whether it has got to its work is up to the
	// scheduler
	before := bRuns.Load()
	require.LessOrEqual(t, before, int32(1))

	close(gate) // the re-run will flow through

	sink := &cpSink{}
	ep := laxEP(t)

	restored, err := Restore(doc, s, scope.EmptyDataPath,
		cpRuntime(t).WithReporter(sink), ep, nil, nil)
	require.NoError(t, err)

	rctx, rcancel := context.WithCancel(context.Background())
	t.Cleanup(rcancel)

	require.NoError(t, restored.Run(rctx))

	select {
	case <-restored.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the restored instance did not finish")
	}

	require.Equal(t, Completed, restored.State())
	require.False(t, sink.has(observability.PhaseUnresolved),
		"the restored thrower must NOT re-throw into the consumed ledger")

	require.Equal(t, before+1, bRuns.Load(),
		"the RUNNING handler re-runs — an effect, at-least-once")
	require.EqualValues(t, 1, aRuns.Load(),
		"the queued handler runs exactly once, after the re-run")
	require.EqualValues(t, 1, cRuns.Load(),
		"the already-compensated handler never re-runs")
}

// d0 returns the document's single sweep record.
func d0(doc *checkpoint.Document) *checkpoint.SweepRecord {
	return &doc.Sweeps[0]
}

// TestSweepRestoreRefusesMissingThrower: a sweep naming a thrower the
// track table does not carry refuses the restore loud.
func TestSweepRestoreRefusesMissingThrower(t *testing.T) {
	var aRuns, bRuns, cRuns atomic.Int32

	gate := make(chan struct{})

	undoA := countCompHandler(t, "undoA2", &aRuns)
	undoB := blockingCompHandler(t, "undoB2", &bRuns, gate)
	undoC := countCompHandler(t, "undoC2", &cRuns)

	s := sweepProcess(t, "cr-sweepgone", undoA, undoB, undoC)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return len(d.Sweeps) == 1 && d.Sweeps[0].Running != nil
	})

	doc.Sweeps[0].ThrowerTrack = "gone"

	close(gate)
	restoreExpectFault(t, doc, s, "the track table does not carry")
}

// TestTransactionAbortSweepRestores: a Transaction abort captured
// mid-compensation resumes after the restore — the re-run drains the
// sweep, finalizeTransaction tears the residuals down and control
// leaves through the Cancel boundary (SRD-082 FR-6, SRD-061 FR-5).
func TestTransactionAbortSweepRestores(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var reserved, cancelled, undoRuns atomic.Int32

	gate := make(chan struct{})

	tx, err := activities.NewSubProcess("book",
		activities.WithTransaction())
	require.NoError(t, err)

	sStart, err := events.NewStartEvent("s-start")
	require.NoError(t, err)

	reserve := hitTask(t, "reserve", &reserved, "", 0)

	cancEd, err := events.NewCancelEventDefinition()
	require.NoError(t, err)

	cancelEnd, err := events.NewEndEvent("cancel",
		events.WithCancelTrigger(cancEd))
	require.NoError(t, err)

	undo := blockingCompHandler(t, "undoReserve", &undoRuns, gate)

	nodes := []flow.Element{sStart, reserve, cancelEnd}
	nodes = append(nodes, guardWith(t, reserve, undo)...)

	for _, e := range nodes {
		require.NoError(t, tx.Add(e))
	}

	linkAll(t,
		[2]flow.Element{sStart, reserve},
		[2]flow.Element{reserve, cancelEnd})

	cb, cancelledTask := addCancelBoundary(t, tx, &cancelled)

	p, err := process.New("cr-txsweep")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)
	end, err := events.NewEndEvent("end")
	require.NoError(t, err)
	cxEnd, err := events.NewEndEvent("cx-end")
	require.NoError(t, err)

	for _, e := range []flow.Element{
		start, tx, cb, cancelledTask, end, cxEnd,
	} {
		require.NoError(t, p.Add(e))
	}

	linkAll(t,
		[2]flow.Element{start, tx},
		[2]flow.Element{tx, end},
		[2]flow.Element{cb, cancelledTask},
		[2]flow.Element{cancelledTask, cxEnd})

	s, err := snapshot.New(p)
	require.NoError(t, err)

	doc := captureAt(t, s, func(d *checkpoint.Document) bool {
		return len(d.Sweeps) == 1 && d.Sweeps[0].TxHostTrack != ""
	})

	// the undo runs, but may not have got to its work
	before := undoRuns.Load()
	require.LessOrEqual(t, before, int32(1))

	close(gate)
	restored := restoreToDone(t, doc, s)

	require.Equal(t, before+1, undoRuns.Load(), "the running undo re-runs")
	require.EqualValues(t, 1, cancelled.Load(),
		"control leaves through the Cancel boundary after the restore")

	_ = restored
}

// simpleCallerSnap builds start → the-call("callee-key") → end and
// snapshots it once (the same snapshot serves capture and restore).
func simpleCallerSnap(t *testing.T, key string) *snapshot.Snapshot {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	ca, err := activities.NewCallActivity("the-call", key+"-callee")
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, ca, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, ca)
	link(t, ca, end)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	return s
}

// capturedCallDoc runs an armed caller against a never-finishing fake
// child and captures the document carrying the in-flight call.
func capturedCallDoc(
	t *testing.T, key string,
) (*checkpoint.Document, *snapshot.Snapshot) {
	t.Helper()

	s := simpleCallerSnap(t, key)
	inv := &fakeInvoker{child: newFakeChild(key+"-child", 1)}

	rt := cpRuntime(t)
	ep := laxEP(t)

	inst, err := New(s, scope.EmptyDataPath, rt, ep, nil,
		WithCheckpointing("engine-A", "engine-A", time.Minute),
		WithInvoker(inv))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, inst.Run(ctx))

	var doc *checkpoint.Document

	require.Eventually(t, func() bool {
		rec, ok, _ := rt.Repository().Load(context.Background(), inst.ID())
		if !ok {
			return false
		}

		d, err := checkpoint.Unmarshal(rec.Payload)
		if err != nil || len(d.Calls) != 1 {
			return false
		}

		doc = d

		return true
	}, 3*time.Second, 5*time.Millisecond,
		"the in-flight call must reach the document")

	cancel()

	return doc, s
}

// TestCallRestoreReLinks (SRD-082 FR-7, the instance half): the
// restored caller re-parks and re-links through the reattach seam —
// never re-invoking — and resumes when the re-attached child settles.
func TestCallRestoreReLinks(t *testing.T) {
	doc, s := capturedCallDoc(t, "cr-relink")

	require.Equal(t, "cr-relink-child", doc.Calls[0].ChildID)

	child2 := newFakeChild("cr-relink-child", 1)
	inv2 := &fakeInvoker{child: newFakeChild("never", 1)}

	var reattached atomic.Int32

	restored, err := Restore(doc, s, scope.EmptyDataPath,
		cpRuntime(t), laxEP(t), nil, nil,
		WithInvoker(inv2),
		WithCallReattacher(func(id string) (exec.ChildProcess, error) {
			reattached.Add(1)
			require.Equal(t, "cr-relink-child", id)

			return child2, nil
		}))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, restored.Run(ctx))

	child2.finish() // the re-attached child completes

	select {
	case <-restored.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the restored caller did not resume")
	}

	require.Equal(t, Completed, restored.State())
	require.EqualValues(t, 1, reattached.Load(), "one re-link, no more")

	inv2.mu.Lock()
	calls := inv2.calls
	inv2.mu.Unlock()
	require.Zero(t, calls, "the restored caller must never re-invoke")
}

// TestCallRestoreRefusals: a recorded call the restore cannot re-link
// fails loud and terminal (SRD-082 FR-7, NFR-2).
func TestCallRestoreRefusals(t *testing.T) {
	run := func(t *testing.T, doc *checkpoint.Document,
		s *snapshot.Snapshot, cause string, opts ...Option) {
		t.Helper()

		restored, err := Restore(doc, s, scope.EmptyDataPath,
			cpRuntime(t), laxEP(t), nil, nil, opts...)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		require.NoError(t, restored.Run(ctx))

		require.Eventually(t, func() bool {
			return restored.State() == Detached
		}, 3*time.Second, 5*time.Millisecond,
			"the failed re-link must land loud, and end the instance here")
		require.ErrorContains(t, restored.LastErr(), cause,
			"the refusal must fail for the EXPECTED reason")
	}

	reattacher := func(_ string) (exec.ChildProcess, error) {
		return newFakeChild("any", 1), nil
	}

	t.Run("no reattach seam wired", func(t *testing.T) {
		doc, s := capturedCallDoc(t, "cr-noseam")
		run(t, doc, s, "no call re-attach seam") // no WithCallReattacher
	})

	t.Run("the reattach errors", func(t *testing.T) {
		doc, s := capturedCallDoc(t, "cr-reerr")
		run(t, doc, s, "didn't re-attach", WithCallReattacher(
			func(string) (exec.ChildProcess, error) {
				return nil, errs.New(errs.M("gone"),
					errs.C(errorClass, errs.ObjectNotFound))
			}))
	})

	t.Run("the caller track is missing", func(t *testing.T) {
		doc, s := capturedCallDoc(t, "cr-notrack")
		doc.Calls[0].TrackID = "gone"
		run(t, doc, s, "the track table does not carry",
			WithCallReattacher(reattacher))
	})

	t.Run("the caller track is at another node", func(t *testing.T) {
		doc, s := capturedCallDoc(t, "cr-badnode")
		doc.Calls[0].NodeID = "other"
		run(t, doc, s, "the caller track is at node",
			WithCallReattacher(reattacher))
	})
}

// TestChildLinkageAccessors: the instance exposes its call linkage —
// the discovery separation's substrate (SRD-082 FR-7).
func TestChildLinkageAccessors(t *testing.T) {
	s := simpleCallerSnap(t, "cr-access")

	root, err := New(s, scope.EmptyDataPath, cpRuntime(t), laxEP(t), nil)
	require.NoError(t, err)
	require.Empty(t, root.ParentID())
	require.Empty(t, root.CallNodeID())
	require.Equal(t, s.Version, root.Version())

	child, err := NewChild(s, cpRuntime(t), laxEP(t), nil,
		&fakeInvoker{child: newFakeChild("x", 1)}, nil,
		"parent-1", "call-node-1")
	require.NoError(t, err)
	require.Equal(t, "parent-1", child.ParentID())
	require.Equal(t, "call-node-1", child.CallNodeID())
}

// TestRestoredPlainCompositeHoldsItsDrain (SRD-090.A M3c): a restored PLAIN
// composite whose body drains before its host re-attaches must hold the
// drain, not complete on it.
//
// The window is real and the failure is silent. adoptRestoredScopes rebuilds
// the entry before the spawns, and a restored entry carries NO drain channel
// — the channel belongs to the executor, which does not exist until the host
// track reaches its step and asks to re-attach. If the body's tracks finish
// first, completing the scope there closes nothing at all, and the re-attach
// that follows finds the path free and opens a SECOND scope: the body runs
// twice, which is the one outcome a restore exists to prevent.
//
// Only own-iteration scopes held their drain before M3c, and that was right
// while a plain composite's host waited on its evtCh — a drain could be
// delivered to it, parked or not. It stopped being right the moment every
// scope became executor-driven.
func TestRestoredPlainCompositeHoldsItsDrain(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	inst, ls := openInstance(t)

	sp, err := activities.NewSubProcess("held")
	require.NoError(t, err)

	host := &track{
		BaseElement: *foundation.MustBaseElement(),
		instance:    inst,
		scopePath:   inst.sc.root,
		steps:       []*stepInfo{{node: sp}},
	}

	child, err := host.scopePath.Append(scopeSegment(sp))
	require.NoError(t, err)
	require.NoError(t, inst.sc.plane.OpenScope(child))

	// the entry adoptRestoredScopes builds: no drain channel yet, because
	// the executor that owns one has not asked to re-attach.
	entry := &scopeEntry{
		host: host, node: sp, parent: host.scopePath, awaitAttach: true,
	}
	ls.scopes[child] = entry
	ls.waiting[host.ID()] = struct{}{}

	// the body's last track leaves the scope: the drain arrives FIRST.
	body := &track{
		BaseElement: *foundation.MustBaseElement(),
		instance:    inst,
		scopePath:   child,
	}
	entry.active = 1

	ls.decScope(t.Context(), body)

	require.True(t, entry.drainPending,
		"the drain is held for the re-attach, not spent on nothing")
	require.Contains(t, ls.scopes, child,
		"and the scope stays open, so the re-attach finds it")

	// now the host's executor arrives: it re-attaches to the SAME scope and
	// the held drain is delivered to the channel it brought.
	reply, answered := openScopeFor(t.Context(), t, ls, host, sp)

	require.True(t, answered)
	require.NoError(t, reply.err)
	require.Equal(t, child, reply.scopePath,
		"the restored scope, not a second one opened beside it")
	require.NotContains(t, ls.scopes, child, "the held drain completed it")
}

// TestAdoptedPlainCompositeAwaitsItsReattach pins the line the test above
// depends on: the ADOPTION is what marks a restored scope as awaiting its
// re-attach, and before SRD-090.A M3c it marked only own-iteration ones.
//
// Split from that test deliberately. The one above builds its entry by hand
// to force the drain-before-re-attach ordering, so it would keep passing
// with the adoption unfixed — it proves decScope honours the flag, not that
// anything sets it.
func TestAdoptedPlainCompositeAwaitsItsReattach(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	inst, ls := openInstance(t)

	sp, err := activities.NewSubProcess("adopted")
	require.NoError(t, err)

	host := &track{
		BaseElement: *foundation.MustBaseElement(),
		instance:    inst,
		scopePath:   inst.sc.root,
		steps:       []*stepInfo{{node: sp}},
	}

	child, err := host.scopePath.Append(scopeSegment(sp))
	require.NoError(t, err)
	require.NoError(t, inst.sc.plane.OpenScope(child))

	require.NoError(t, ls.adoptRestoredScopes([]*track{host}))

	entry, ok := ls.scopes[child]
	require.True(t, ok, "the restored scope is adopted")
	require.True(t, entry.awaitAttach,
		"a PLAIN composite's restored scope holds its drain too — it has no "+
			"channel until its executor re-attaches, so completing early "+
			"would close nothing and let the re-attach open a second scope")
}

// TestCanceledHostOpensNoScope (FIX-043): the body of a restored Transaction aborts
// it before the host has re-attached. The scope is gone and the host canceled, so
// its late request must not open the scope anew and run the body a second time.
func TestCanceledHostOpensNoScope(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	inst, ls := openInstance(t)

	sp, err := activities.NewSubProcess("aborted")
	require.NoError(t, err)

	host := &track{
		BaseElement: *foundation.MustBaseElement(),
		instance:    inst,
		scopePath:   inst.sc.root,
		steps:       []*stepInfo{{node: sp}},
	}

	gone := make(chan struct{})
	close(gone)

	reply := make(chan scopeReply, 1)
	ls.handleScopeOpen(t.Context(), scopeRequest{
		host: host, node: sp, reply: reply, canceled: gone,
	})

	require.ErrorContains(t, (<-reply).err, "canceled")
	require.Empty(t, ls.scopes)
	require.NotContains(t, ls.waiting, host.ID())
}
