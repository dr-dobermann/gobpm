package instance

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// TestInterruptedTrackIsNotCaptured (FIX-043 T-35): from the moment the loop
// interrupts a track, no checkpoint carries it or refers to it, although its
// goroutine hasn't noticed the cancel yet and its state still reads as live.
func TestInterruptedTrackIsNotCaptured(t *testing.T) {
	_, tr, ls := userTaskArmed(t)

	canceled := false
	tr.cancel = func() { canceled = true }

	bev := aBoundary(t)
	ls.watchers[tr.ID()] = []*boundaryWatch{
		{host: tr, boundary: bev, def: bev.Definitions()[0]},
	}
	ls.calls["child"] = &callEntry{track: tr, node: tr.currentStep().node}
	ls.sweeps["handler"] = &sweepRun{
		entry: &ledgerEntry{},
		sweep: &compSweep{path: tr.scopePath, wait: true, thrower: tr, txHost: tr},
	}

	capture := func() *checkpoint.Document {
		doc, reason := ls.captureDocument(t.Context())
		require.Empty(t, reason)

		return doc
	}

	doc := capture()
	require.Len(t, doc.Tracks, 1)
	require.Len(t, doc.Boundaries, 1)
	require.Len(t, doc.Calls, 1)
	require.Equal(t, tr.ID(), doc.Sweeps[0].ThrowerTrack)
	require.Equal(t, tr.ID(), doc.Sweeps[0].TxHostTrack)

	ls.interrupt(tr)

	require.True(t, canceled)
	require.True(t, tr.inState(TrackWaitForEvent), "the track hasn't noticed yet")

	doc = capture()
	require.Empty(t, doc.Tracks)
	require.Empty(t, doc.Boundaries)
	require.Empty(t, doc.Calls)
	require.Empty(t, doc.Sweeps[0].ThrowerTrack)
	require.Empty(t, doc.Sweeps[0].TxHostTrack)
}

// TestScopeCanceledBeforeItsTracksStart (FIX-043 T-35): a restored instance
// knows all its tracks before the first one runs. That one may interrupt a scope
// whose own tracks wait for their turn: nothing panics, and none of them starts.
func TestScopeCanceledBeforeItsTracksStart(t *testing.T) {
	inst, tr, ls := userTaskArmed(t)
	ls.active = 0
	clear(ls.waiting)

	ls.scopes[tr.scopePath] = &scopeEntry{host: tr, node: tr.currentStep().node}

	ls.cancelScope(tr.scopePath, observability.PhaseCanceled)
	ls.spawn(t.Context(), tr)

	require.True(t, tr.inState(TrackCanceled))
	require.Zero(t, ls.active)
	require.NotContains(t, ls.waiting, tr.ID())
	require.Contains(t, inst.tracks, tr.ID())
}

// TestPartlyArmedBoundariesAreWithdrawn (FIX-043 T-35): when the second boundary
// of an activity can't be armed, the first one is kept for the end of the track,
// which withdraws it.
func TestPartlyArmedBoundariesAreWithdrawn(t *testing.T) {
	ep := &recordingProducer{}
	inst, host, bev, _, def := guardedHostInstance(t, ep, nil)

	tr := bareTrack(t, inst, host)
	ls := newLoopState(inst)

	second := &twoBoundaries{ActivityNode: host, first: bev, ep: ep}

	ls.armBoundaries(t.Context(), tr, second)

	require.True(t, ls.stopping)
	require.Len(t, ls.watchers[tr.ID()], 1)

	ls.disarmBoundaries(tr.ID())
	require.Equal(t, []string{def.ID()}, ep.unregisteredDefs())
}

// twoBoundaries lists the same boundary twice and makes the second registration
// fail.
type twoBoundaries struct {
	flow.ActivityNode
	first flow.BoundaryEvent
	ep    *recordingProducer
}

func (h *twoBoundaries) BoundaryEvents() []flow.BoundaryEvent {
	return []flow.BoundaryEvent{h.first, &failingBoundary{BoundaryEvent: h.first, ep: h.ep}}
}

type failingBoundary struct {
	flow.BoundaryEvent
	ep *recordingProducer
}

func (b *failingBoundary) Definitions() []flow.EventDefinition {
	b.ep.regErr = errRegRejected

	return b.BoundaryEvent.Definitions()
}
