package instance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	engrenv "github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// scriptedStore answers the saves in turn, and stores nothing.
type scriptedStore struct {
	repository.Repository
	saves   []error
	loadErr error
	stored  *repository.InstanceRecord
	saved   []repository.InstanceRecord
}

func (s *scriptedStore) Save(_ context.Context, r repository.InstanceRecord) error {
	s.saved = append(s.saved, r)
	err := s.saves[0]
	s.saves = s.saves[1:]

	return err
}

func (s *scriptedStore) Load(
	context.Context, string,
) (repository.InstanceRecord, bool, error) {
	if s.loadErr != nil || s.stored == nil {
		return repository.InstanceRecord{}, false, s.loadErr
	}

	return *s.stored, true, nil
}

type scriptedRuntime struct {
	engrenv.EngineRuntime
	repo repository.Repository
}

func (r scriptedRuntime) Repository() repository.Repository { return r.repo }

// What a save comes to, by the record that stands in the store (ADR-033, §2.8).
func TestSaveRecord(t *testing.T) {
	stale := errs.New(errs.M("stale"), errs.C(errorClass, errs.ConcurrentUpdate))
	down := errors.New("the store is down")
	at := func(incarnation, version int64, st repository.Status,
	) *repository.InstanceRecord {
		return &repository.InstanceRecord{
			RecVersion: version, Status: st,
			Lease: repository.Lease{Owner: "engine-9", Incarnation: incarnation},
		}
	}

	for name, tc := range map[string]struct {
		store    scriptedStore
		want     saveResult
		version  int64
		saves    int
		deferred bool
		owner    string
		// second is the version that the second save was written over
		second int64
	}{
		"accepted": {
			store: scriptedStore{saves: []error{nil}}, version: 6, saves: 1},
		"the store fails": {
			store: scriptedStore{saves: []error{down}},
			want:  saveUndecided, version: 5, saves: 1, deferred: true},
		"the record is gone": {
			store: scriptedStore{saves: []error{stale}},
			want:  saveLost, version: 5, saves: 1},
		"another engine has it": {
			store: scriptedStore{saves: []error{stale},
				stored: at(3, 9, repository.StatusActive)},
			want: saveLost, version: 5, saves: 1, owner: "engine-9"},
		"another engine has finished it": {
			store: scriptedStore{saves: []error{stale},
				stored: at(3, 9, repository.StatusCompleted)},
			want: saveLost, version: 5, saves: 1, owner: "engine-9"},
		"the last save had arrived": {
			store: scriptedStore{saves: []error{stale},
				stored: at(2, 6, repository.StatusCompleted)},
			version: 5, saves: 1},
		"an earlier save had arrived": {
			store: scriptedStore{saves: []error{stale, nil},
				stored: at(2, 6, repository.StatusActive)},
			version: 7, saves: 2, second: 6},
		"refused twice": {
			store: scriptedStore{saves: []error{stale, stale},
				stored: at(2, 6, repository.StatusActive)},
			want: saveUndecided, version: 6, saves: 2, deferred: true, second: 6},
		"the record can't be read": {
			store: scriptedStore{saves: []error{stale}, loadErr: down},
			want:  saveUndecided, version: 5, saves: 1, deferred: true},
	} {
		t.Run(name, func(t *testing.T) {
			inst, _, sink := newArmedInstance(t)
			inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime, &tc.store}
			inst.cpRecVersion, inst.cpIncarnation = 5, 2

			// an instance that nobody has claimed yet has the incarnation of no record
			if name == "the record is gone" {
				inst.cpIncarnation = 0
			}

			require.Equal(t, tc.want, inst.saveRecord(t.Context(),
				repository.InstanceRecord{ID: inst.ID()}))
			require.Equal(t, tc.version, inst.cpRecVersion)
			require.Len(t, tc.store.saved, tc.saves)
			require.EqualValues(t, 5, tc.store.saved[0].RecVersion)

			if tc.saves == 2 {
				require.Equal(t, tc.second, tc.store.saved[1].RecVersion)
			}

			require.Equal(t, tc.deferred,
				sink.has(observability.PhaseCheckpointDeferred))
			require.Equal(t, tc.owner, inst.newOwner)
		})
	}
}

// A lease goes back only if it is still this engine's.
func TestGiveBack(t *testing.T) {
	rec := func(incarnation int64, st repository.Status) *repository.InstanceRecord {
		return &repository.InstanceRecord{
			RecVersion: 7, Status: st, Payload: []byte("p"),
			Lease: repository.Lease{
				Owner: engineA, Incarnation: incarnation, Expiry: time.Now(),
			},
		}
	}

	for name, tc := range map[string]struct {
		store scriptedStore
		saves int
	}{
		"ours": {scriptedStore{
			saves: []error{nil}, stored: rec(2, repository.StatusActive)}, 1},
		"the save fails": {scriptedStore{
			saves:  []error{errors.New("down")},
			stored: rec(2, repository.StatusActive)}, 1},
		"gone": {scriptedStore{}, 0},
		"finished": {scriptedStore{
			stored: rec(2, repository.StatusTerminated)}, 0},
		"another's":        {scriptedStore{stored: rec(3, repository.StatusActive)}, 0},
		"can't be read":    {scriptedStore{loadErr: errors.New("down")}, 0},
		"no checkpointing": {scriptedStore{stored: rec(2, repository.StatusActive)}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			inst, _, _ := newArmedInstance(t)
			inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime, &tc.store}
			inst.cpIncarnation = 2

			if name == "no checkpointing" {
				inst.cpOwner = ""
			}

			inst.giveBack(t.Context())
			require.Len(t, tc.store.saved, tc.saves)

			if tc.saves == 1 {
				want := *tc.store.stored
				want.Lease = repository.Lease{Incarnation: 2}
				require.Equal(t, want, tc.store.saved[0])
			}
		})
	}
}

// An instance that can't take over its record goes back to the store, and the request
// that brought it learns why.
func TestAnAbandonedInstanceIsGivenBack(t *testing.T) {
	doc, s := capturedCallDoc(t, "ab")

	for name, opt := range map[string]func(chan error) Option{
		"cancel": func(c chan error) Option { return WithPendingCancel(c) },
		"incident": func(c chan error) Option {
			return WithPendingIncidentOp(IncidentRetry, "i", c)
		},
	} {
		t.Run(name, func(t *testing.T) {
			rt := cpRuntime(t)
			rec := repository.InstanceRecord{
				ID: doc.InstanceID, Group: engineA, Payload: []byte("as it was"),
				Lease: repository.Lease{
					Owner: engineA, Incarnation: 4,
					Expiry: time.Now().Add(time.Hour),
				},
			}
			require.NoError(t, rt.Repository().Save(t.Context(), rec))

			resp := make(chan error, 1)
			inst, err := Restore(doc, s, scope.EmptyDataPath, rt, laxEP(t), nil, nil,
				WithCheckpointing(engineA, engineA, time.Hour),
				WithCheckpointCursor(1, 4, time.Now().Add(time.Hour)),
				WithCallReattacher(func(string) (exec.ChildProcess, error) {
					return nil, errors.New("no such child")
				}), opt(resp))
			require.NoError(t, err)
			require.NoError(t, inst.Run(t.Context()))
			require.ErrorContains(t, <-resp, "no such child")
			<-inst.Done()

			require.Equal(t, Detached, inst.State())
			require.ErrorContains(t, inst.LossErr(), "no such child")

			got, _, err := rt.Repository().Load(t.Context(), doc.InstanceID)
			require.NoError(t, err)
			require.Equal(t, repository.Lease{Incarnation: 4}, got.Lease)
			require.Equal(t, repository.StatusActive, got.Status)
			require.Equal(t, []byte("as it was"), got.Payload)
			require.EqualValues(t, 2, got.RecVersion, "one save, that of the lease")
		})
	}
}

// An instance that comes back with nothing left to run ends like any other: the
// record first, then the report.
func TestARestoredInstanceWithoutTracksIsFinished(t *testing.T) {
	doc, s := capturedCallDoc(t, "empty")
	doc.Tracks, doc.Calls = nil, nil

	rt := cpRuntime(t)
	require.NoError(t, rt.Repository().Save(t.Context(), repository.InstanceRecord{
		ID: doc.InstanceID, Group: engineA,
		Lease: repository.Lease{Owner: engineA, Incarnation: 4},
	}))

	settled := make(chan struct{})
	inst, err := Restore(doc, s, scope.EmptyDataPath, rt, laxEP(t), nil, nil,
		WithCheckpointing(engineA, engineA, time.Hour), WithCheckpointCursor(1, 4, time.Now().Add(time.Hour)),
		WithSettledSignal(settled))
	require.NoError(t, err)
	require.NoError(t, inst.Run(t.Context()))
	<-inst.Done()

	require.Equal(t, Completed, inst.State())

	select {
	case <-settled:
	default:
		t.Fatal("whoever waits for the end isn't told")
	}

	got, _, err := rt.Repository().Load(t.Context(), doc.InstanceID)
	require.NoError(t, err)
	require.Equal(t, repository.StatusCompleted, got.Status)
}

// Of what the tracks of a detached instance report, only their ends count.
func TestADetachedInstanceOnlyCountsItsTracksOut(t *testing.T) {
	inst, host, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	holders := newFakeHolders()
	inst.waitHolders = holders

	ls := newLoopState(inst)
	tr := bareTrack(t, inst, host)
	ls.active = 4

	ls.detach()
	ls.detach()
	require.True(t, ls.stopping)
	require.Equal(t, Detached, inst.State())
	require.NotEmpty(t, inst.tracks)

	for id := range inst.tracks {
		require.Equal(t, 1, holders.released[inst.ID()+"|"+id])
	}

	resp := make(chan error, 1)
	ls.handleIncidentRequest(t.Context(), incidentRequest{id: "i", resp: resp})

	var ae *errs.ApplicationError

	require.ErrorAs(t, <-resp, &ae)
	require.True(t, ae.HasClass(errs.NotOwner))

	for i, k := range []trackEventKind{evEnded, evFailed, evAwaiting, evDehydrated} {
		ls.apply(t.Context(), trackEvent{kind: k, track: tr})
		require.Equal(t, 3-i, ls.active)
		require.Equal(t, i+1, holders.released[inst.ID()+"|"+tr.ID()],
			"a wait that began after the loss")
	}

	for _, k := range []trackEventKind{evMoved, evFork, evTerminate, evDeliver} {
		ls.apply(t.Context(), trackEvent{kind: k, track: tr})
	}

	require.Zero(t, ls.active)
	require.Equal(t, Detached, inst.State())
}
