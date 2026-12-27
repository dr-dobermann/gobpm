package instance

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// TestInterruptedTrackIsNotCaptured (FIX-043 T-35): from the moment the loop
// interrupts a track, no checkpoint carries it or refers to it, and nothing can
// reach it, although its goroutine hasn't noticed the cancel yet and its state
// still reads as live.
func TestInterruptedTrackIsNotCaptured(t *testing.T) {
	_, tr, ls := userTaskArmed(t)

	canceled := false
	tr.cancel = func() { canceled = true }

	child := holdEverything(t, ls, tr)
	ls.sweeps["handler"] = &sweepRun{
		entry: &ledgerEntry{},
		sweep: &compSweep{path: tr.scopePath, wait: true, thrower: tr, txHost: tr},
	}

	capture := func() *checkpoint.Document {
		doc, reason := ls.captureDocument(t.Context())
		require.Empty(t, reason)
		require.Len(t, doc.Sweeps, 1)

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
	requireHoldsNothing(t, ls)
	require.True(t, child.wasKilled(), "the called instance ends with its caller")

	doc = capture()
	require.Empty(t, doc.Tracks)
	require.Empty(t, doc.Boundaries)
	require.Empty(t, doc.Calls)
	require.Empty(t, doc.Sweeps[0].ThrowerTrack)
	require.Empty(t, doc.Sweeps[0].TxHostTrack)
}

// holdEverything gives tr one entry in every registry of the loop.
func holdEverything(t *testing.T, ls *loopState, tr *track) *fakeChild {
	t.Helper()

	ca, err := activities.NewCallActivity("call", "child")
	require.NoError(t, err)

	child := newFakeChild("child", 1)
	node := tr.currentStep().node
	bev := aBoundary(t)

	ls.waiting[tr.ID()] = struct{}{}
	ls.tasks["task"] = taskEntry{track: tr, node: node}
	ls.jobs["job"] = tr
	ls.calls["child"] = &callEntry{track: tr, node: ca, child: child}
	ls.watchers[tr.ID()] = []*boundaryWatch{
		// loop-owned: the hub of this instance is a strict mock
		{host: tr, boundary: bev, def: bev.Definitions()[0], loopOwned: true},
	}

	return child
}

func requireHoldsNothing(t *testing.T, ls *loopState) {
	t.Helper()

	require.Empty(t, ls.waiting)
	require.Empty(t, ls.tasks)
	require.Empty(t, ls.jobs)
	require.Empty(t, ls.calls)
	require.Empty(t, ls.watchers)
}

// TestScopeCanceledBeforeItsTracksStart (FIX-043 T-35): a restored instance
// knows all its tracks before the first one runs, and what they wait for. That one
// may interrupt a scope whose own tracks wait for their turn: nothing panics, none
// of them starts, and what they were restored with is withdrawn.
func TestScopeCanceledBeforeItsTracksStart(t *testing.T) {
	inst, tr, ls := userTaskArmed(t)
	ls.active = 0

	holders := newFakeHolders()
	inst.waitHolders = holders
	tr.holding.Store(true)

	child := holdEverything(t, ls, tr)

	ls.scopes[tr.scopePath] = &scopeEntry{host: tr, node: tr.currentStep().node}

	ls.cancelScope(context.Background(), tr.scopePath, observability.PhaseCanceled)
	ls.spawn(t.Context(), tr)

	require.True(t, tr.inState(TrackCanceled))
	require.Nil(t, tr.cancel, "no goroutine was started")
	require.Zero(t, ls.active)
	requireHoldsNothing(t, ls)
	require.True(t, child.wasKilled())
	require.NotEmpty(t, holders.released, "the engine wakes nobody for it")
}

// TestInterruptedTrackGoesNowhere (FIX-043 T-36): events that a track sent before
// it noticed the interrupt start no work, and its failure is no incident.
func TestInterruptedTrackGoesNowhere(t *testing.T) {
	inst, tr, ls := userTaskArmed(t)
	node := tr.currentStep().node

	ls.interrupt(tr)

	before := len(inst.tracks)

	for _, kind := range continuations.All() {
		ls.apply(t.Context(), trackEvent{
			kind: kind, track: tr, node: node, taskID: "late",
			succs: []successor{{node: node}},
		})
	}

	requireHoldsNothing(t, ls)
	require.Len(t, inst.tracks, before)
	require.Empty(t, ls.parked)

	ls.armBoundaries(t.Context(), tr, &twoBoundaries{first: aBoundary(t)})
	require.Empty(t, ls.watchers)

	tr.lastErr = errRegRejected
	ls.apply(t.Context(), trackEvent{kind: evFailed, track: tr})

	require.Zero(t, ls.active)
	require.Empty(t, inst.incidents)
	require.NoError(t, inst.LastErr())
}

// TestHostExitEndsAllIterations (FIX-043 T-36): an event caught on a fanned-out
// host ends every iteration, and not only the one it came from.
func TestHostExitEndsAllIterations(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	mi := mustParallelMI(t, activities.WithCardinality(cardExpr(t, 3)))
	inst := miSubProcessInstance(t, new(atomic.Int32), mi)
	inst.tracks = map[string]*track{}
	ls := newLoopState(inst)
	node := findNode(t, inst.s, "body")

	host, err := newTrack(node, inst, nil)
	require.NoError(t, err)

	var paths []scope.DataPath

	for i := range 3 {
		child, err := host.scopePath.Append(
			scopeSegment(node) + "-" + strconv.Itoa(i))
		require.NoError(t, err)
		require.NoError(t, inst.sc.plane.OpenScope(child))

		ls.scopes[child] = &scopeEntry{
			host: host, node: node, ordinal: i, instance: true,
		}
		paths = append(paths, child)
	}

	ls.exitThrough(t.Context(), paths[1], host, nil)

	require.Empty(t, ls.scopes)
	require.True(t, host.interrupted)
}

// TestCanceledScopeStopsItsCompensation (FIX-043 T-36): the end of a handler that
// was canceled with its scope starts no further handler, and a restored sweep whose
// scope is canceled already isn't resumed.
func TestCanceledScopeStopsItsCompensation(t *testing.T) {
	inst, tr, ls := userTaskArmed(t)

	path, err := inst.sc.root.Append("sub")
	require.NoError(t, err)

	tr.scopePath = path
	ls.scopes[path] = &scopeEntry{host: tr, node: tr.currentStep().node}
	ls.sweeps[tr.ID()] = &sweepRun{
		entry: &ledgerEntry{},
		sweep: &compSweep{path: path, queue: []*ledgerEntry{{handlerID: "next"}}},
	}

	ls.cancelScope(context.Background(), path, observability.PhaseCanceled)
	ls.apply(t.Context(), trackEvent{kind: evEnded, track: tr})

	require.Empty(t, ls.sweeps)
	require.NoError(t, inst.LastErr(), "the next handler isn't looked for")

	inst.restoredSweeps = []checkpoint.SweepRecord{{
		ScopePath: string(path),
		Running:   &checkpoint.LedgerRecord{HandlerID: "next"},
	}}

	require.NoError(t, ls.adoptRestoredSweeps(t.Context()))
	require.NoError(t, inst.LastErr())
}

// TestLateMoveLeavesNoLedger (FIX-043 T-36): a completion that the loop learns of
// after the scope was canceled doesn't bring back its discarded ledger.
func TestLateMoveLeavesNoLedger(t *testing.T) {
	_, tr, ls := userTaskArmed(t)

	done := compHandler(t, "done", new(atomic.Int32))
	guard(t, done, "undo", new(atomic.Int32))

	path, err := ls.inst.sc.root.Append("sub")
	require.NoError(t, err)

	tr.scopePath = path
	ls.position[tr.ID()] = done
	ls.scopes[path] = &scopeEntry{host: tr, node: tr.currentStep().node}
	ls.cancelScope(context.Background(), path, observability.PhaseCanceled)

	ls.apply(t.Context(), trackEvent{
		kind: evMoved, track: tr, node: tr.currentStep().node,
	})

	require.Empty(t, ls.ledgers)
}

// TestFailedArmKeepsNoHold (FIX-043 T-36): a boundary that the hub refuses gives
// up the hold it has just taken in the engine.
func TestFailedArmKeepsNoHold(t *testing.T) {
	inst, host, _, _, _ := guardedHostInstance(t,
		&recordingProducer{regErr: errRegRejected}, nil)

	holders := newFakeHolders()
	inst.waitHolders = holders

	// what a holder takes needs no hub, so there is nothing to reject
	tr := bareTrack(t, inst, host)
	newLoopState(inst).armBoundaries(t.Context(), tr, host)
	require.Equal(t, 1, holders.subCount())
	require.NoError(t, inst.LastErr())

	holders.decline = true

	ls := newLoopState(inst)
	ls.armBoundaries(t.Context(), bareTrack(t, inst, host), host)
	require.Equal(t, 1, holders.subCount())
	require.Error(t, inst.LastErr())
	require.Empty(t, ls.watchers)
}

// armingProducer remembers whether an event has been registered.
type armingProducer struct {
	recordingProducer
	armed atomic.Bool
}

func (p *armingProducer) RegisterEvent(
	ep eventproc.EventProcessor, d flow.EventDefinition,
) error {
	p.armed.Store(true)

	return p.recordingProducer.RegisterEvent(ep, d)
}

// TestAForkFollowsTheArm (FIX-047 T-9): the other branches start after this one has
// armed its wait, so it misses no signal that they throw. The move announces them,
// and they are owed even if the wait can't be armed.
func TestAForkFollowsTheArm(t *testing.T) {
	for _, regErr := range []error{nil, errRegRejected} {
		ep := &armingProducer{recordingProducer: recordingProducer{regErr: regErr}}
		inst, host, bnd, exc, _ := guardedHostInstance(t, ep, nil)
		inst.state.Store(uint32(Active))

		tr := bareTrack(t, inst, bnd)
		failed := make(chan error, 1)

		go func() {
			failed <- tr.advance([]successor{{node: host}, {node: exc}})
		}()

		ev := <-inst.events
		require.Equal(t, evMoved, ev.kind)
		require.True(t, ev.forks)
		require.False(t, ep.armed.Load())

		for ev.kind != evFork {
			ev = <-inst.events
		}

		require.True(t, ep.armed.Load())
		require.Len(t, ev.succs, 1)
		require.Equal(t, exc, ev.succs[0].node)

		if err := <-failed; regErr != nil {
			require.ErrorIs(t, err, regErr)
		} else {
			require.NoError(t, err)
		}
	}
}

// TestAForkInProgressIsNotRecorded (FIX-047 T-6): between the move and the fork the
// loop knows one branch only, so it neither writes a record nor leaves memory. An
// interrupted track owes no branches.
func TestAForkInProgressIsNotRecorded(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		inst, tr, ls := userTaskArmed(t)
		inst.waitHeld = held
		node := tr.currentStep().node

		ls.apply(t.Context(),
			trackEvent{kind: evMoved, track: tr, node: node, forks: true})

		ls.maybeCheckpoint(t.Context(), evWaiting)
		ls.maybeDehydrate(t.Context())
		require.Zero(t, inst.cpRecVersion)
		require.False(t, ls.dehydrating)

		tr.interrupted = interrupted

		ls.apply(t.Context(), trackEvent{kind: evFork, track: tr})
		ls.maybeCheckpoint(t.Context(), evFork)
		require.EqualValues(t, 1, inst.cpRecVersion, "the save that waited")
	}
}

// TestAMoveIsRecordedWithWhatItOwes (FIX-047 T-6): a track shows its new node before the
// loop hears of the move. A record made in between would lose the other branch, or the
// completion that a later compensation looks for.
func TestAMoveIsRecordedWithWhatItOwes(t *testing.T) {
	for name, tc := range map[string]struct{ forks, compensable, waits bool }{
		"plain":       {},
		"fork":        {forks: true, waits: true},
		"compensable": {compensable: true, waits: true},
	} {
		t.Run(name, func(t *testing.T) {
			inst, tr, ls := userTaskArmed(t)
			end := findNode(t, inst.s, "end")
			succs := []successor{{node: end}}

			if tc.forks {
				succs = append(succs, successor{node: end})
			}

			if tc.compensable {
				guard(t, tr.currentStep().node.(flow.ActivityNode), "undo",
					new(atomic.Int32))
			}

			go func() { _ = tr.advance(succs) }()

			ev := <-inst.events
			require.Equal(t, evMoved, ev.kind)

			ls.checkpointNow(t.Context())
			require.Equal(t, tc.waits, inst.cpRecVersion == 0)
			require.Equal(t, tc.waits, ls.saveDue)

			ls.apply(t.Context(), ev)

			if tc.forks {
				ev = <-inst.events
				require.Equal(t, evFork, ev.kind)
				delete(ls.forking, tr.ID())
			}

			ls.checkpointNow(t.Context())
			require.Positive(t, inst.cpRecVersion, "the save follows the move")
			require.False(t, ls.saveDue)

			if tc.compensable {
				require.NotEmpty(t, ls.ledgers)
			}
		})
	}
}

// incidentReader reads the list of incidents from inside the report of a fact.
type incidentReader struct {
	inst *Instance
	seen map[string]string
	open map[string]int
}

func (r *incidentReader) Report(f observability.Fact) {
	action := f.Details[observability.AttrAction]
	if f.Phase != observability.PhaseIncident || action == "" {
		return
	}

	r.open[action] = r.inst.OpenIncidents()

	if vs := r.inst.IncidentViews(); len(vs) > 0 {
		r.seen[action] = vs[0].State
	}
}

// TestIncidentIsPublishedBeforeItsFact (FIX-043 T-36): a host that reacts to a
// fact about an incident reads the state the fact is about.
func TestIncidentIsPublishedBeforeItsFact(t *testing.T) {
	r := &incidentReader{seen: map[string]string{}, open: map[string]int{}}

	inst, _ := lineInstance(t, enginert.Default().WithReporter(r), flakyOp(t, 1),
		activities.WithIncidentRetryPolicy(
			capPolicy{backoff: 10 * time.Millisecond, max: 5}))
	r.inst = inst

	require.NoError(t, inst.Run(t.Context()))
	<-inst.loopDone

	require.Equal(t, map[string]string{
		"retry-scheduled": "retry-scheduled",
		"raised":          "retry-scheduled",
		"retried":         "open",
		"resolved":        "resolved",
	}, r.seen)
	require.Equal(t, map[string]int{
		"retry-scheduled": 1, "raised": 1, "retried": 1, "resolved": 0,
	}, r.open)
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
