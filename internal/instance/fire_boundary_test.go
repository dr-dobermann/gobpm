package instance

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
)

func TestFireBoundary(t *testing.T) {
	inst := &Instance{
		triggers: make(chan trackEvent, 1), loopDone: make(chan struct{}),
	}

	def := sigDefN(t, "s")

	for _, ids := range [][2]string{{"", "d"}, {"t", ""}} {
		_, err := inst.FireBoundary(ids[0], ids[1], def)
		require.ErrorContains(t, err, "FireBoundary")
	}

	_, err := inst.FireBoundary("t", "d", nil)
	require.ErrorContains(t, err, "FireBoundary")

	taken, err := inst.FireBoundary("t", "d", def)
	require.NoError(t, err)
	require.True(t, taken)

	ev := <-inst.triggers
	require.Equal(t, evBoundary, ev.kind)
	require.Equal(t, heldArm{trackID: "t", defID: "d", eDef: def}, *ev.arm)

	// nobody reads the events of an ended loop, and the caller has to know it
	inst.triggers = make(chan trackEvent)
	close(inst.loopDone)

	taken, err = inst.FireBoundary("t", "d", sigDefN(t, "s"))
	require.NoError(t, err)
	require.False(t, taken)
}

// A wait with several timers records and restores each deadline, and a record made
// before that has one for all.
func TestTimerPlansSurviveTheRecord(t *testing.T) {
	early := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)

	src := &track{timers: map[string]timerPlan{
		"late": {deadline: late, cycles: 3}, "early": {deadline: early},
	}}

	var rec checkpoint.TrackRecord

	src.recordTimers(&rec)
	require.True(t, early.Equal(rec.Timer.Deadline), "the nearest one")
	require.Len(t, rec.Timers, 2)

	back := &track{}
	back.restoreTimers(&rec)

	at, cycles, ok := back.TimerDeadlineHint("late")
	require.True(t, ok)
	require.True(t, late.Equal(at))
	require.Equal(t, 3, cycles)

	_, _, ok = back.TimerDeadlineHint("unknown")
	require.False(t, ok)

	var one checkpoint.TrackRecord

	(&track{timers: map[string]timerPlan{"x": {deadline: late}}}).recordTimers(&one)
	require.Empty(t, one.Timers)

	back = &track{}
	back.restoreTimers(&one)

	at, _, ok = back.TimerDeadlineHint("any")
	require.True(t, ok)
	require.True(t, late.Equal(at))

	var none checkpoint.TrackRecord

	(&track{}).recordTimers(&none)
	require.Nil(t, none.Timer)

	back = &track{}
	back.restoreTimers(&none)
	require.False(t, back.timerHinted)
}

// A trigger may name a boundary that isn't armed any more: it fires nothing.
func TestAHeldTriggerFindsItsArm(t *testing.T) {
	inst, host, bnd, _, def := guardedHostInstance(t, &recordingProducer{}, nil)
	inst.waitHolders = newFakeHolders()

	ls := newLoopState(inst)
	tr := bareTrack(t, inst, host)
	ls.armBoundaries(t.Context(), tr, host)

	w := ls.watchers[tr.ID()][0]
	require.Same(t, bnd, w.boundary)

	for a, stands := range map[heldArm]bool{
		{trackID: tr.ID(), defID: def.ID()}:  true,
		{trackID: "former", defID: def.ID()}: true,
		{trackID: "other", defID: def.ID()}:  false,
		{trackID: tr.ID(), defID: "other"}:   false,
	} {
		w.formerHosts = []string{"former"}
		require.Equal(t, stands, w.stands(a), a)
	}

	ls.apply(t.Context(), trackEvent{
		kind: evBoundary, arm: &heldArm{trackID: "other", defID: def.ID()},
	})
	require.Len(t, ls.watchers, 1, "still armed")
	require.NoError(t, inst.LastErr())
}

// A due boundary that has to be armed again and can't be fails the instance: the
// activity can't honor what it declares. One that canceled its activity is done.
func TestADueBoundaryThatCannotBeArmedAgain(t *testing.T) {
	for _, interrupting := range []bool{true, false} {
		var bnd flow.BoundaryEvent

		inst, host, _, _, def := guardedHostInstance(t,
			&recordingProducer{regErr: errRegRejected},
			func(host flow.ActivityNode, p *process.Process) {
				sig, err := events.NewSignal("due", nil)
				require.NoError(t, err)

				d, err := events.NewSignalEventDefinition(sig)
				require.NoError(t, err)

				be, err := events.NewBoundaryEvent("due", host, d, interrupting)
				require.NoError(t, err)

				end, err := events.NewEndEvent("due-end")
				require.NoError(t, err)
				require.NoError(t, p.Add(be))
				require.NoError(t, p.Add(end))

				_, err = flow.Link(be, end)
				require.NoError(t, err)

				bnd = be
			})

		ls := newLoopState(inst)
		tr := bareTrack(t, inst, host)
		w := &boundaryWatch{host: tr, boundary: bnd, def: def, due: true}
		ls.watchers[tr.ID()] = []*boundaryWatch{w}

		require.Equal(t, interrupting, ls.fireDue(t.Context(), tr, w))

		if interrupting {
			require.NoError(t, inst.LastErr())

			continue
		}

		require.ErrorContains(t, inst.LastErr(), "arm boundary")
	}
}

func TestTakeFiredArm(t *testing.T) {
	inst := &Instance{}

	p, err := inst.takeFiredArm(nil)
	require.NoError(t, err)
	require.Nil(t, p)

	node := &PendingTrigger{TrackID: "t"}
	p, err = inst.takeFiredArm(node)
	require.NoError(t, err)
	require.Same(t, node, p)

	_, err = inst.takeFiredArm(&PendingTrigger{TrackID: "t", Boundary: true})
	require.ErrorContains(t, err, "definition")
	require.Nil(t, inst.firedArm)
}

// An incident of a node that the process doesn't have guards nothing, and a closed
// one neither.
func TestAdoptRestoredIncidentsSkipsWhatIsGone(t *testing.T) {
	inst, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	inst.tracks = map[string]*track{}
	inst.incidents = map[string]*incident{
		"gone":   {id: "gone", nodeID: "no-such-node", trackID: "t-1"},
		"closed": {id: "closed", nodeID: "x", trackID: "t-2", state: incidentResolved},
	}

	ls := newLoopState(inst)
	require.NoError(t, ls.adoptRestoredIncidents(t.Context()))
	require.Empty(t, inst.tracks)
}

// A deadline is spent once, whoever reports it: the holder repeats a trigger whose
// wake has failed half-way.
func TestADeadlineIsSpentOnce(t *testing.T) {
	inst, host, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	ls := newLoopState(inst)
	bnd := aBoundary(t)
	w := &boundaryWatch{
		host: bareTrack(t, inst, host), boundary: bnd, def: bnd.Definitions()[0],
		cycles: 2, interval: time.Hour,
	}

	require.True(t, ls.spendDeadline(w))
	require.False(t, w.fired)
	require.True(t, w.deadline.After(inst.now()))

	require.True(t, ls.spendDeadline(w))
	require.True(t, w.fired)
	require.False(t, ls.spendDeadline(w))
}

// An instance that is leaving memory takes no trigger: the one who has it waits for
// the end of the loop, and wakes the instance.
func TestAnInstanceThatLeavesTakesNoTrigger(t *testing.T) {
	inst, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	ls := newLoopState(inst)
	require.NotNil(t, ls.triggers())

	ls.dehydrating = true
	require.Nil(t, ls.triggers())

	close(inst.loopDone)

	taken, err := inst.FireBoundary("t", "d", sigDefN(t, "s"))
	require.NoError(t, err)
	require.False(t, taken)
}

// A trigger that was on its way when the step was retried names the former track.
func TestATriggerFindsTheBoundaryOfARetriedStep(t *testing.T) {
	inst, host, _, _, def := guardedHostInstance(t, &recordingProducer{}, nil)
	holders := newFakeHolders()
	inst.waitHolders = holders

	ls := newLoopState(inst)
	failed, again := bareTrack(t, inst, host), bareTrack(t, inst, host)
	ls.armBoundaries(t.Context(), failed, host)
	ls.transferWatches(failed.ID(), again)

	require.Empty(t, ls.watchers[failed.ID()])
	require.Len(t, ls.watchers[again.ID()], 1)
	require.Equal(t, []string{inst.ID() + "|" + failed.ID() + "|" + again.ID()},
		holders.moved, "the holds of the engine name the new track")

	for _, tr := range []*track{failed, again} {
		require.True(t, ls.watchers[again.ID()][0].stands(
			heldArm{trackID: tr.ID(), defID: def.ID()}))
	}
}

// An incident that is closed because its scope is canceled takes the holds of its
// boundary along.
func TestAnOvertakenIncidentGivesUpItsHolds(t *testing.T) {
	inst, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	holders := newFakeHolders()
	inst.waitHolders = holders
	inst.incidents = map[string]*incident{"i": {id: "i", trackID: "t"}}

	bnd := aBoundary(t)
	ls := newLoopState(inst)
	ls.watchers["t"] = []*boundaryWatch{{
		host: &track{}, boundary: bnd, def: bnd.Definitions()[0], held: true,
	}}

	ls.overtakeIncidents(t.Context(), func(*incident) bool { return true })

	require.Empty(t, ls.watchers)
	require.Len(t, holders.released, 1)
}

// What a wake or a record names wrongly is refused or left out.
func TestARecordOfAGoneBoundaryIsLeftOut(t *testing.T) {
	inst, host, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)

	require.ErrorContains(t, inst.restoreTracks(&checkpoint.Document{},
		&PendingTrigger{TrackID: "t", Boundary: true}), "definition")

	bnd := aBoundary(t)
	ended := bareTrack(t, inst, host)
	ended.updateState(TrackEnded)
	inst.tracks = map[string]*track{ended.ID(): ended}

	ls := newLoopState(inst)
	for _, id := range []string{ended.ID(), "gone"} {
		ls.watchers[id] = []*boundaryWatch{{
			host: ended, boundary: bnd, def: bnd.Definitions()[0],
		}}
	}

	require.Empty(t, ls.boundaryRecords())
}

// The boundary that woke the instance is named for its start only.
func TestTheFiredArmIsForgotten(t *testing.T) {
	inst, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
	inst.firedArm = &heldArm{trackID: "t", defID: "d"}

	require.True(t, inst.spawnInitial(t.Context(), newLoopState(inst), nil))
	require.Nil(t, inst.firedArm)
}

// Only the loop can evaluate a Conditional handler, so an armed one keeps the
// instance in memory, as one with a subscription does.
func TestWhichHandlersNeedTheLoop(t *testing.T) {
	for _, tc := range []struct {
		w    scopeHandlerWatch
		want bool
	}{
		{scopeHandlerWatch{registered: true}, true},
		{scopeHandlerWatch{loopOwned: true}, true},
		{scopeHandlerWatch{}, false},
	} {
		ls := newLoopState(&Instance{})
		ls.scopeHandlers["root"] = []*scopeHandlerWatch{&tc.w}

		require.Equal(t, tc.want, ls.handlersArmed())
	}
}

// A boundary that was due when the instance came back still has the hold of the
// former run.
func TestADueBoundaryGivesUpItsHold(t *testing.T) {
	for _, w := range []boundaryWatch{{held: true}, {due: true}, {}} {
		inst, _, _, _, _ := guardedHostInstance(t, &recordingProducer{}, nil)
		holders := newFakeHolders()
		inst.waitHolders = holders

		ls := newLoopState(inst)
		ls.watchers["t"] = []*boundaryWatch{&w}

		want := w.held || w.due
		ls.releaseBoundaryHolds("t")
		require.Equal(t, want, len(holders.released) == 1)
	}
}
