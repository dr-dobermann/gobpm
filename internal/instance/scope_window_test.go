package instance

import (
	"context"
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
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/observability"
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

// requireNoEmptyScope restores doc many times and looks at every record that the
// instances write: an open scope has a track in it. An instance restored from a record
// without one would wait for the end of the scope forever.
func requireNoEmptyScope(t *testing.T, doc *checkpoint.Document, s *snapshot.Snapshot) {
	t.Helper()

	for range 40 {
		rt := cpRuntime(t)
		saved := &savedRecords{Repository: rt.Repository()}

		inst, err := Restore(doc, s, scope.EmptyDataPath,
			scriptedRuntime{rt, saved}, laxEP(t), nil, nil,
			WithCheckpointing("engine-A", "engine-A", time.Minute))
		require.NoError(t, err)
		runToDone(t, inst)
		require.Equal(t, Completed, inst.State())

		for _, p := range saved.payloads {
			d, err := checkpoint.Unmarshal(p)
			require.NoError(t, err)

			for _, sc := range d.Scopes {
				require.True(t, len(d.Tracks) == 0 || slices.ContainsFunc(d.Tracks,
					func(tr checkpoint.TrackRecord) bool { return tr.ScopePath == sc.Path }),
					"%s is recorded as open and has no track", sc.Path)
			}
		}
	}
}

// FIX-057 T-11: a restored scope is over before its host has attached to it.
func TestAScopeThatIsOverIsNotRecordedAsOpen(t *testing.T) {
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
			requireNoEmptyScope(t, doc, s)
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
			requireNoEmptyScope(t, doc, s)
		})
	}
}

// FIX-057 T-11: the record waits for the re-attach, by either way to the end.
func TestTheRecordWaitsForTheReattach(t *testing.T) {
	_, ls, node, host := decoratorFixture(t)
	path := scope.DataPath("/std-loop-sp/sp-body")

	for name, tc := range map[string]struct {
		entry scopeEntry
		held  bool
	}{
		"running":                    {scopeEntry{awaitAttach: true}, false},
		"drained":                    {scopeEntry{awaitAttach: true, drainPending: true}, true},
		"ended from inside":          {scopeEntry{awaitAttach: true, endPending: observability.PhaseTerminated}, true},
		"ended from inside, reached": {scopeEntry{endPending: observability.PhaseTerminated}, false},
	} {
		tc.entry.host, tc.entry.node = host, node
		ls.scopes[path] = &tc.entry

		require.Equal(t, tc.held, ls.recordHeld(), name)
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
	require.NotContains(t, ls.scopes, inner)
	require.Empty(t, ls.scopeHandlers[path], "no event starts a handler there")
	require.Equal(t, incidentOvertaken, failed.state, "nobody can retry it")
}
