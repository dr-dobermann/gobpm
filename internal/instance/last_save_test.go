package instance

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/generated/mockeventproc"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/clock"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// FIX-048 T-16: a state that can't be written is tried once.
func TestAnEndThatCannotBeWritten(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	inst, ls, _ := newArmedInstance(t)
	store := &scriptedStore{}
	inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime, store}

	bad, err := data.ReadyValueParameter("hot", values.NewVariable(make(chan int)))
	require.NoError(t, err)

	_, err = inst.sc.plane.Commit(inst.sc.root, bad)
	require.NoError(t, err)

	require.Equal(t, saveImpossible, ls.saveEnd(t.Context(), Completed))
	require.Empty(t, store.saved)

	ls.finish(t.Context())
	require.Equal(t, Completed, inst.State())

	var ae *errs.ApplicationError

	require.ErrorAs(t, inst.EndErr(), &ae)
	require.True(t, ae.HasClass(errs.NotSaved))
}

// The state is captured, but the document can't be written.
func TestADocumentThatCannotBeWritten(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	store := &scriptedStore{}
	inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime, store}

	// JSON has no form for such a year
	inst.incidents["i"] = &incident{
		firstAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}

	_, reason := ls.captureDocument(t.Context())
	require.Empty(t, reason)
	require.Equal(t, saveImpossible, ls.saveEnd(t.Context(), Completed))
	require.Empty(t, store.saved)
}

// A rebuilt instance has the lease of its claim, although it has saved nothing yet.
func TestTheClaimBoundsTheLastSave(t *testing.T) {
	expiry := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	val, evals := false, 0
	def, err := events.NewConditionalEventDefinition(condExpr(t, &val, &evals))
	require.NoError(t, err)

	inst, err := New(condSnapshot(t, def), scope.EmptyDataPath, cpRuntime(t),
		mockeventproc.NewMockEventProducer(t), nil,
		WithCheckpointing(engineA, engineA, time.Minute),
		WithCheckpointCursor(1, 4, expiry))
	require.NoError(t, err)

	store := &scriptedStore{saves: []error{errors.New("the store is down")}}
	inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime, store}

	// the lease has expired, so there is one attempt
	require.Equal(t, saveUndecided, newLoopState(inst).saveEnd(t.Context(), Completed))
	require.Empty(t, store.saves)
}

// FIX-048 T-12: the error that stopped the instance is not hidden.
func TestEndErr(t *testing.T) {
	inst, _, _ := newArmedInstance(t)
	require.NoError(t, inst.EndErr())

	cause := errors.New("a required output is missing")
	inst.fail(cause)
	require.Equal(t, inst.LastErr(), inst.EndErr())

	inst.unsavedEnd.Store(true)

	var ae *errs.ApplicationError

	require.ErrorAs(t, inst.EndErr(), &ae)
	require.True(t, ae.HasClass(errs.NotSaved))
	require.ErrorIs(t, inst.EndErr(), cause)
}

// FIX-048 T-18: whoever sends an event to the instance doesn't wait for its last save.
func TestAnEventBeforeTheLastSaveIsDropped(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	stop := make(chan struct{})
	inst.engineStop = stop

	waited := make(chan bool, 1)

	go func() { waited <- ls.waitToSave(time.Hour) }()

	sent := make(chan bool, 1)

	def := sigDefN(t, "s")

	go func() {
		inst.emit(trackEvent{kind: evDeliver})

		taken, err := inst.FireBoundary("t", "d", def)
		sent <- taken && err == nil
	}()

	select {
	case ok := <-sent:
		require.True(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("the sender waits")
	}

	require.Empty(t, waited, "the pause goes on")
	close(stop)
	require.False(t, <-waited)
}

// A move that no event will follow doesn't keep the end from being saved.
func TestAnEndIsSavedOverAnOwedMove(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime,
		&scriptedStore{saves: []error{nil, nil}}}

	for _, tr := range inst.tracks {
		tr.movesOwed.Add(1)
	}

	require.True(t, ls.eventOwed())
	require.Equal(t, saveUndecided, ls.writeCheckpoint(t.Context(), Active))
	require.Equal(t, saveDone, ls.writeCheckpoint(t.Context(), Completed))
}

// FIX-057 T-13: a track that has ended is missing in a record. Until the loop has heard
// of the end, its scope would stay open there with nothing in it.
func TestARecordWaitsForTheEndOfATrack(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime,
		&scriptedStore{saves: []error{nil, nil}}}

	ended := inst.tracks[firstTrackID(inst)]
	ended.running = true
	require.Equal(t, saveDone, ls.writeCheckpoint(t.Context(), Active))

	ended.updateState(TrackEnded)
	require.Equal(t, saveUndecided, ls.writeCheckpoint(t.Context(), Active))
	require.True(t, ls.saveDue, "the next event brings the save")

	ls.active = 1
	ls.apply(t.Context(), trackEvent{kind: evEnded, track: ended})
	require.Equal(t, saveDone, ls.writeCheckpoint(t.Context(), Active))
}

// FIX-057 T-16: a request learns that another engine has the instance also if the save
// that would have told it waits for another event.
func TestARequestLearnsOfTheLossWithoutASave(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	inst.cpOwner, inst.cpGroup, inst.cpTTL = "engine-A", "engine-A", time.Minute
	inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime, &scriptedStore{
		saves: []error{errs.New(errs.M("stale"), errs.C(errorClass, errs.ConcurrentUpdate))},
		stored: &repository.InstanceRecord{
			RecVersion: 9, Status: repository.StatusActive,
			Lease: repository.Lease{Owner: "engine-B", Incarnation: 7},
		},
	}}

	ls.confirmOwner(t.Context())
	require.NoError(t, inst.LossErr(), "no save is due, so the last one has told it")

	ls.forking["t"] = struct{}{}
	ls.checkpointNow(t.Context())
	require.NoError(t, inst.LossErr())

	ls.confirmOwner(t.Context())
	require.True(t, HasClass(inst.LossErr(), errs.NotOwner))
}

// pauseClock passes every pause at once and records it.
type pauseClock struct {
	now    time.Time
	pauses []time.Duration
}

func (c *pauseClock) Now() time.Time { return c.now }

func (c *pauseClock) After(d time.Duration) <-chan time.Time {
	c.pauses = append(c.pauses, d)
	c.now = c.now.Add(d)

	ch := make(chan time.Time, 1)
	ch <- c.now

	return ch
}

type pauseRuntime struct {
	scriptedRuntime
	clk *pauseClock
}

func (r pauseRuntime) Clock() clock.Clock { return r.clk }

// FIX-048 T-11, T-12: the pauses between the attempts, and when the attempts end.
func TestThePausesOfTheLastSave(t *testing.T) {
	const s = time.Second

	down := errors.New("the store is down")
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		// left is what is left of the lease in the record; 0 if no save has arrived.
		left   time.Duration
		saves  []error
		pauses []time.Duration
		want   saveResult
	}{
		"saved at once": {left: 60 * s, saves: []error{nil}},
		"saved at the third attempt": {
			left: 60 * s, saves: []error{down, down, nil},
			pauses: []time.Duration{2 * s, 4 * s}},
		"until the lease has expired": {
			left:   60 * s,
			saves:  []error{down, down, down, down, down, down, down},
			pauses: []time.Duration{2 * s, 4 * s, 8 * s, 16 * s, 20 * s, 10 * s},
			want:   saveUndecided},
		"little is left of the lease": {
			left: 3 * s, saves: []error{down, down, down},
			pauses: []time.Duration{2 * s, s}, want: saveUndecided},
		"the lease has expired": {
			left: -s, saves: []error{down}, want: saveUndecided},
		"no save has arrived before": {
			saves:  []error{down, down, down, down, down, down, nil},
			pauses: []time.Duration{2 * s, 4 * s, 8 * s, 16 * s, 20 * s, 10 * s}},
	} {
		t.Run(name, func(t *testing.T) {
			inst, ls, _ := newArmedInstance(t)
			store := &scriptedStore{saves: tc.saves}
			clk := &pauseClock{now: start}
			inst.EngineRuntime = pauseRuntime{
				scriptedRuntime{inst.EngineRuntime, store}, clk}
			inst.now = clk.Now

			if tc.left != 0 {
				inst.cpExpiry = start.Add(tc.left)
			}

			require.Equal(t, tc.want, ls.saveEnd(t.Context(), Completed))
			require.Equal(t, tc.pauses, clk.pauses)
			require.Empty(t, store.saves, "every attempt is made")

			for _, rec := range store.saved {
				require.Equal(t, repository.StatusCompleted, rec.Status)
			}
		})
	}
}

// A save that arrives says until when the lease lasts.
func TestASaveSetsTheExpiry(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	store := &scriptedStore{saves: []error{nil}}
	inst.EngineRuntime = scriptedRuntime{inst.EngineRuntime, store}

	ls.checkpointNow(t.Context())
	require.False(t, inst.cpExpiry.IsZero())
	require.Equal(t, store.saved[0].Lease.Expiry, inst.cpExpiry)
}
