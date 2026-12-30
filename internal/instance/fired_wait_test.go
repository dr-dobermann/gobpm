package instance

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
)

// backForAMessage is an instance that comes back for a message of a Receive Task with
// passes, whose track is "t".
func backForAMessage(t *testing.T) (*Instance, *loopState, *track) {
	t.Helper()

	inst, err := New(receivePasses(t), scope.EmptyDataPath, enginert.Default(),
		&recordingProducer{}, nil)
	require.NoError(t, err)

	host := bareTrack(t, inst, nil)
	require.Nil(t, inst.takeFiredWait(
		&checkpoint.Document{Tracks: []checkpoint.TrackRecord{
			{ID: "other"}, {ID: host.ID(), NodeID: "passes"},
		}},
		&PendingTrigger{TrackID: host.ID(), EDef: firedConfirm(t, "d", "m")}))

	return inst, newLoopState(inst), host
}

func receivePasses(t *testing.T) *snapshot.Snapshot {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	loop, err := activities.NewMultiInstance(activities.WithSequential(),
		activities.WithInputCollection("items", "item"))
	require.NoError(t, err)

	recv, err := activities.NewReceiveTask("passes",
		bpmncommon.MustMessage("confirm", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("confirm_in"))),
		activities.WithoutParams(), activities.WithLoop(loop),
		foundation.WithID("passes"))
	require.NoError(t, err)

	p, err := process.New("passes")
	require.NoError(t, err)
	require.NoError(t, p.Add(recv))

	s, err := snapshot.New(p)
	require.NoError(t, err)

	return s
}

// FIX-078 T-4, T-5: the activity goes on without a wait, or the instance is lost or stops
// before it. The message isn't taken.
func TestAMessageOfAnActivityThatWaitsNoMore(t *testing.T) {
	for name, tc := range map[string]struct {
		set   func(*loopState)
		kind  trackEventKind
		waits bool // the wait is armed, so only the state of the loop is in the way
	}{
		"it waits":         {kind: evWaitArmed, waits: true},
		"it goes on":       {kind: evMoved},
		"it ends":          {kind: evEnded},
		"nobody waits":     {kind: evWaitArmed},
		"the loop stops":   {kind: evWaitArmed, waits: true, set: func(ls *loopState) { ls.stopping = true }},
		"another engine":   {kind: evWaitArmed, waits: true, set: func(ls *loopState) { ls.detached = true }},
		"the loop is over": {},
	} {
		t.Run(name, func(t *testing.T) {
			inst, ls, host := backForAMessage(t)

			ls.settleFiredWait(t.Context(), trackEvent{kind: evWaiting, track: host})
			ls.settleFiredWait(t.Context(), trackEvent{
				kind: evWaitArmed, track: bareTrack(t, inst, nil)})
			require.NotNil(t, ls.firedWait, "another track, or not armed yet")

			if tc.waits {
				host.evtCh = make(chan flow.EventDefinition, 1)
				ls.waiting[host.ID()] = struct{}{}
				ls.addMsgSub("d", msgSub{track: host})
			}

			if tc.set != nil {
				tc.set(ls)
			}

			if name == "the loop is over" {
				close(inst.loopDone)
			} else {
				ls.settleFiredWait(t.Context(), trackEvent{kind: tc.kind, track: host})
				require.Nil(t, ls.firedWait)
			}

			if name == "it waits" {
				require.NoError(t, inst.AwaitTrigger())
				require.Len(t, host.evtCh, 1)

				return
			}

			require.ErrorIs(t, inst.AwaitTrigger(), eventproc.ErrNotTaken)
			require.Empty(t, host.evtCh)
		})
	}
}

// Only a message for an activity that repeats is kept: every other trigger goes into its
// wait.
func TestOtherTriggersGoWithTheRecord(t *testing.T) {
	inst, _, _ := backForAMessage(t)
	inst.firedWait = nil

	doc := &checkpoint.Document{Tracks: []checkpoint.TrackRecord{
		{ID: "t", NodeID: "passes"}, {ID: "gone", NodeID: "no node"},
	}}
	msg := firedConfirm(t, "d", "m")

	for name, p := range map[string]*PendingTrigger{
		"none":       nil,
		"a boundary": {TrackID: "t", EDef: msg, Boundary: true},
		"a signal":   {TrackID: "t", EDef: sigDefN(t, "s")},
		"no track":   {TrackID: "u", EDef: msg},
		"no node":    {TrackID: "gone", EDef: msg},
	} {
		require.Same(t, p, inst.takeFiredWait(doc, p), name)
	}

	require.NoError(t, inst.AwaitTrigger())
	require.False(t, WaitOfIterations(nil, inst.s, &PendingTrigger{}))
}
