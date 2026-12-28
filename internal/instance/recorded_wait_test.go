package instance

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// Which wait is still in the record (ADR-033, §2.8).
func TestWaitRecorded(t *testing.T) {
	inst, host, bnd, end, signal := guardedHostInstance(t, &recordingProducer{}, nil)
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	later := at.Add(time.Hour)

	def := func(owner string, node flow.Node) flow.EventDefinition {
		own, err := inst.s.Clone()
		require.NoError(t, err)
		require.NoError(t, own.PinDefinitions(owner))

		n, ok := own.NodeByID(node.ID())
		require.True(t, ok)

		return n.(flow.EventNode).Definitions()[0]
	}
	message, foreign := def("i", host), def("another", host)
	require.Equal(t, events.PinnedDefinitionID("i", host.ID(), 0), message.ID())

	timer := func(d time.Time) *checkpoint.TimerDescriptor {
		return &checkpoint.TimerDescriptor{Deadline: d}
	}
	track := func(node flow.Node, d *checkpoint.TimerDescriptor,
	) checkpoint.TrackRecord {
		return checkpoint.TrackRecord{ID: "t", NodeID: node.ID(), Timer: d}
	}
	onHost := &PendingTrigger{TrackID: "t", EDef: message, Deadline: at}
	onBnd := &PendingTrigger{TrackID: "t", EDef: signal, Boundary: true, Deadline: at}
	boundary := func(edit func(*checkpoint.BoundaryRecord)) checkpoint.Document {
		r := checkpoint.BoundaryRecord{
			HostTrack: "t", BoundaryID: bnd.ID(), Timer: timer(at)}
		edit(&r)

		return checkpoint.Document{Boundaries: []checkpoint.BoundaryRecord{r}}
	}
	tracks := func(r checkpoint.TrackRecord) checkpoint.Document {
		return checkpoint.Document{Tracks: []checkpoint.TrackRecord{r}}
	}
	several := func(d time.Time) checkpoint.Document {
		r := track(host, timer(later))
		r.Timers = map[string]checkpoint.TimerDescriptor{message.ID(): *timer(d)}

		return tracks(r)
	}
	nothing := func(*checkpoint.BoundaryRecord) {}

	for name, c := range map[string]struct {
		doc  checkpoint.Document
		wait *PendingTrigger
		want bool
	}{
		"no track":           {checkpoint.Document{}, onHost, false},
		"the track waits":    {tracks(track(host, timer(at))), onHost, true},
		"no deadline":        {tracks(track(host, nil)), onHost, true},
		"another deadline":   {tracks(track(host, timer(later))), onHost, false},
		"the track moved on": {tracks(track(end, nil)), onHost, false},
		"an unknown node": {checkpoint.Document{Tracks: []checkpoint.TrackRecord{
			{ID: "t", NodeID: "none"}}}, onHost, false},
		"its deadline among several":      {several(at), onHost, true},
		"another deadline among several":  {several(later), onHost, false},
		"the definition of an instance":   {tracks(track(host, nil)), &PendingTrigger{TrackID: "t", EDef: foreign}, false},
		"the definition that was armed":   {tracks(track(host, nil)), &PendingTrigger{TrackID: "t", EDef: foreign, Armed: message}, true},
		"a trigger without a definition":  {tracks(track(host, nil)), &PendingTrigger{TrackID: "t"}, false},
		"the boundary is armed":           {boundary(nothing), onBnd, true},
		"the boundary of another track":   {boundary(func(r *checkpoint.BoundaryRecord) { r.HostTrack = "u" }), onBnd, false},
		"the boundary has fired":          {boundary(func(r *checkpoint.BoundaryRecord) { r.Fired = true }), onBnd, false},
		"another boundary":                {boundary(func(r *checkpoint.BoundaryRecord) { r.BoundaryID = host.ID() }), onBnd, false},
		"no such definition":              {boundary(func(r *checkpoint.BoundaryRecord) { r.DefIndex = 7 }), onBnd, false},
		"a broken definition index":       {boundary(func(r *checkpoint.BoundaryRecord) { r.DefIndex = -1 }), onBnd, false},
		"another deadline of a boundary":  {boundary(func(r *checkpoint.BoundaryRecord) { r.Timer = timer(later) }), onBnd, false},
		"a boundary is no wait of a node": {tracks(track(host, nil)), onBnd, false},
	} {
		t.Run(name, func(t *testing.T) {
			c.doc.InstanceID = "i"

			got, err := WaitRecorded(&c.doc, inst.s, c.wait)
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}

	for name, call := range map[string]func() (bool, error){
		"doc": func() (bool, error) { return WaitRecorded(nil, inst.s, onHost) },
		"snapshot": func() (bool, error) {
			return WaitRecorded(&checkpoint.Document{}, (*snapshot.Snapshot)(nil), onHost)
		},
		"wait": func() (bool, error) {
			return WaitRecorded(&checkpoint.Document{}, inst.s, nil)
		},
	} {
		t.Run("no "+name, func(t *testing.T) {
			_, err := call()

			var ae *errs.ApplicationError

			require.ErrorAs(t, err, &ae)
			require.True(t, ae.HasClass(errs.EmptyNotAllowed))
		})
	}
}

// A rebuilt instance that never starts takes back its own subscriptions, and leaves those
// that the engine holds for it.
func TestADiscardedInstanceKeepsItsHolds(t *testing.T) {
	ep, holders := &recordingProducer{}, newFakeHolders()
	inst, host, _, end, signal := guardedHostInstance(t, ep, nil)
	inst.waitHolders = holders

	for i, n := range []flow.Node{host, end} {
		inst.tracks[[]string{"waits", "ends"}[i]] = bareTrack(t, inst, n)
	}

	require.NoError(t, holders.HoldSubscription(
		inst.ID(), "waits", signal, nil, exec.WaitKind(0), nil))

	inst.Discard()
	// the instance itself is subscribed to a message, and not its track
	require.Equal(t, []string{inst.tracks["waits"].ID(), inst.ID()}, ep.unregBy)
	require.Equal(t, 1, holders.subCount())

	ep.unregErr = errors.New("not subscribed")
	require.NotPanics(t, inst.Discard)
	require.Len(t, ep.unreg, 4)
}

// The process began when its first run did.
func TestARebuiltInstanceKeepsItsStartTime(t *testing.T) {
	doc, s := capturedCallDoc(t, "began")
	began := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	doc.StartedAt = began.Format(time.RFC3339Nano)
	doc.Tracks, doc.Calls = nil, nil

	rt := cpRuntime(t)
	require.NoError(t, rt.Repository().Save(t.Context(), repository.InstanceRecord{
		ID: doc.InstanceID, Group: engineA,
		Lease: repository.Lease{Owner: engineA, Incarnation: 1},
	}))

	inst, err := Restore(doc, s, scope.EmptyDataPath, rt, laxEP(t), nil, nil,
		WithCheckpointing(engineA, engineA, time.Hour), WithCheckpointCursor(1, 1, time.Now().Add(time.Hour)))
	require.NoError(t, err)
	require.NoError(t, inst.Run(t.Context()))
	<-inst.Done()

	require.True(t, inst.startTime.Equal(began))

	got, _, err := rt.Repository().Load(t.Context(), doc.InstanceID)
	require.NoError(t, err)

	saved, err := checkpoint.Unmarshal(got.Payload)
	require.NoError(t, err)
	require.Equal(t, doc.StartedAt, saved.StartedAt)

	fresh, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	require.Error(t, fresh.Bind(nil)) //nolint:staticcheck // the nil is the case
	require.NoError(t, fresh.Bind(t.Context()))
	require.False(t, fresh.startTime.IsZero())
}

// An instance that is given up tells the engine to give up what it has called.
func TestAnInstanceGivenUpTakesItsCallsAlong(t *testing.T) {
	inst, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	inst.restoredCalls = []checkpoint.CallRecord{{ChildID: "c1"}, {ChildID: "c2"}}

	reason := errors.New("no such call")

	var given []string

	inst.childRelease = func(id string, err error) {
		require.ErrorIs(t, err, reason)

		given = append(given, id)
	}

	ls := newLoopState(inst)
	// one call is taken over already, and one has been made since the rebuild
	ls.calls["c2"] = &callEntry{}
	ls.calls["c3"] = &callEntry{}
	ls.apply(t.Context(), trackEvent{kind: evGiveUp, err: reason})

	require.ElementsMatch(t, []string{"c1", "c2", "c3"}, given)
	require.Equal(t, Detached, inst.State())
	require.ErrorIs(t, inst.LossErr(), reason)
	require.True(t, ls.abandoned)
	require.Equal(t, "giveUp", evGiveUp.String())
}

// The record of an instance that has left memory says that it is over.
func TestALostInstanceNamesTheOwner(t *testing.T) {
	inst, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	inst.cpIncarnation = 7
	inst.Lose("engine-9")

	require.Equal(t, Detached, inst.State())
	require.ErrorContains(t, inst.LossErr(), "engine-9")
	require.EqualValues(t, 7, inst.Incarnation())
}
