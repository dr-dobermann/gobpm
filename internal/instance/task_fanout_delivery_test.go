package instance

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// fanOutTrack builds a track already running an iterated activity, with the
// decorator installed as its executor — the state a parallel fan-out is in
// while its instances hold approvals.
func fanOutTrack(t *testing.T) (*loopState, *track, *iterDecorator) {
	t.Helper()

	inst := newBareLoopInstance()
	inst.td = interactor.NopDistributor()
	inst.now = time.Now
	inst.s = &snapshot.Snapshot{ProcessID: "p"}

	mi, err := activities.NewMultiInstance(
		activities.WithInputCollection("items", "item"))
	require.NoError(t, err)

	ut, err := activities.NewUserTask("approve",
		activities.WithCandidateUsers("alice"),
		activities.WithOutput("result", "string", true),
		activities.WithoutParams(), activities.WithLoop(mi),
		foundation.WithID("approve"))
	require.NoError(t, err)

	step := &stepInfo{node: ut}
	tr := &track{
		instance: inst,
		steps:    []*stepInfo{step},
		evtCh:    make(chan flow.EventDefinition, eventBufferDepth),
	}

	d := &iterDecorator{
		t: tr, step: step, mi: mi,
		eventSubs: newEventSubs("inst", ut.ID()),
	}
	tr.exec.Store(&execHandle{e: d, node: ut})

	return newLoopState(inst), tr, d
}

// An activity that runs one pass at a time doesn't wait any more when the completion of
// the pass has come, and it isn't idle until the pass has taken it.
func TestACompletionEndsTheWaitOfItsPass(t *testing.T) {
	for name, build := range map[string]func(*track, *stepInfo) activityExec{
		"sequential": func(tr *track, step *stepInfo) activityExec {
			mi, err := activities.NewMultiInstance(activities.WithSequential(),
				activities.WithInputCollection("items", "item"))
			require.NoError(t, err)

			return newIterDecorator(tr, step, mi, false)
		},
		"loop": func(tr *track, step *stepInfo) activityExec {
			return newLoopDecorator(tr, step, nil, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ls, tr, _ := fanOutTrack(t)
			step := tr.steps[0]
			d := build(tr, step)
			tr.exec.Store(&execHandle{e: d, node: step.node})

			sub := d.subscriber()
			sub.parking(0)
			ls.waiting[tr.ID()] = struct{}{}

			ls.deliverCompletion(taskEntry{track: tr, node: step.node},
				sigDefN(t, "done"), "alice")

			require.NotContains(t, ls.waiting, tr.ID())
			require.True(t, tr.iterationsBusy())
			require.Len(t, tr.evtCh, 1)

			sub.delivered()
			require.False(t, tr.iterationsBusy())
		})
	}
}

// TestACompletionGoesToTheINSTANCEThatOwnsIt (ADR-020, §2.12, SRD-090.B FR-3):
// N instances of one activity park at once, so a completion names WHICH of
// them did the work — it is not the track's.
//
// The track leaves the parked set only when the last of them is done: that one
// entry stands for all N, so flipping it on the first delivery would drop
// every later occurrence at the gate that reads it.
func TestACompletionGoesToTheINSTANCEThatOwnsIt(t *testing.T) {
	ls, tr, d := fanOutTrack(t)
	def := sigDefN(t, "done")

	d.parking(0)
	d.parking(1)
	ls.waiting[tr.ID()] = struct{}{}

	ls.deliverCompletion(taskEntry{track: tr, ord: 1}, def, "alice")

	require.True(t, d.busy(),
		"queued and not yet applied — the activity is not idle, so a "+
			"release cannot take the track away with the completion in it")

	held := d.takeDeliveries()
	require.Len(t, held, 1,
		"one completion, for one instance — NOT its sibling, who is still "+
			"holding an approval nobody has done")
	require.Equal(t, 1, held[0].ord, "the instance that owns it")
	require.Equal(t, def.ID(), held[0].def.ID())

	require.Contains(t, ls.waiting, tr.ID(),
		"the track stays parked while any instance still holds work")

	require.True(t, d.busy(),
		"taken is not applied yet: the batch stays in flight (FIX-043)")

	d.delivered()
	require.False(t, d.busy(), "and idle once the decorator has applied it")

	ls.deliverCompletion(taskEntry{track: tr, ord: 0}, def, "bob")
	require.NotContains(t, ls.waiting, tr.ID(),
		"with the last approval delivered, nobody holds work any more")
}

// TestALoneTaskKeepsTheTrackChannel: an activity with one instance has no
// decorator, so its completion travels the track's own channel and the track
// flips out immediately. The fan-out work must not change that path.
func TestALoneTaskKeepsTheTrackChannel(t *testing.T) {
	inst := newBareLoopInstance()
	inst.td = interactor.NopDistributor()
	inst.now = time.Now
	inst.s = &snapshot.Snapshot{ProcessID: "p"}

	ut, err := activities.NewUserTask("approve",
		activities.WithCandidateUsers("alice"),
		activities.WithOutput("result", "string", true),
		activities.WithoutParams(), foundation.WithID("lone"))
	require.NoError(t, err)

	ls := newLoopState(inst)
	tr := &track{
		instance: inst,
		steps:    []*stepInfo{{node: ut}},
		evtCh:    make(chan flow.EventDefinition, eventBufferDepth),
	}

	ls.waiting[tr.ID()] = struct{}{}
	def := sigDefN(t, "done")

	ls.deliverCompletion(taskEntry{track: tr}, def, "alice")

	select {
	case got := <-tr.evtCh:
		require.Equal(t, def.ID(), got.ID())
	default:
		t.Fatal("a lone task's completion must reach its track")
	}

	require.NotContains(t, ls.waiting, tr.ID(),
		"one instance, one wait, and it is over")
}

// TestACompletionForAFanOutThatIsNotRunningIsHeld: a restored fan-out is
// rebuilt by the very action being applied to it, so the ordinary case is that
// the first completion reaches the loop before the track's goroutine has
// started the decorator.
//
// It cannot be refused — the instance is resident, so there is no hydration to
// replay after — and it must not resolve an executor lazily either: that
// builds one nobody runs and loses the completion inside it, marking the work
// performed and withdrawing the task. Held on the TRACK, which outlives every
// decorator run.
func TestACompletionForAFanOutThatIsNotRunningIsHeld(t *testing.T) {
	ls, tr, _ := fanOutTrack(t)
	def := sigDefN(t, "done")

	// the decorator's run has ended — the state a released activity is in.
	tr.exec.Store(nil)

	require.False(t, tr.iterationsBusy(),
		"with no executor there is no instance working, so the loop is free "+
			"to release the track")

	ls.deliverCompletion(
		taskEntry{track: tr, node: tr.steps[0].node, ord: 1}, def, "alice")

	require.True(t, tr.iterationsBusy(),
		"a completion the track holds is work in progress: released now, the "+
			"track would take it along (FIX-043)")

	held := map[int]flow.EventDefinition{}
	take := func(ord int, d flow.EventDefinition) {
		require.True(t, len(tr.pendingCompletions) > 0,
			"a completion is delivered before the track forgets it")

		held[ord] = d
	}

	tr.drainCompletions(take)
	require.Len(t, held, 1)
	require.Equal(t, def.ID(), held[1].ID(),
		"kept for the instance whose work it is")
	require.False(t, tr.iterationsBusy())

	clear(held)
	tr.drainCompletions(take)
	require.Empty(t, held,
		"and taken ONCE: they belong to the decorator that took them, and a "+
			"second run must not re-deliver work already completed")
}

// TestATakenBatchKeepsTheActivityBusy (FIX-043): two completions taken in one
// batch are applied one after the other, and the activity is not idle between
// them.
func TestATakenBatchKeepsTheActivityBusy(t *testing.T) {
	es := newEventSubs("inst", "node")

	es.deliver(0, sigDefN(t, "a"))
	es.deliver(1, sigDefN(t, "b"))

	require.Len(t, es.takeDeliveries(), 2)
	require.True(t, es.busy())

	es.delivered()
	require.True(t, es.busy(), "the second one is still to be applied")

	es.delivered()
	require.False(t, es.busy())
}

// TestTheHandoverAccountingBalances: the activity reads busy from the moment
// the loop hands a completion over until the decorator has finished applying
// it — and NOT for one moment longer.
//
// An unmatched increment is not a small leak. `iterationsBusy` gates the
// release, so an activity that never returns to idle can never be released
// again: a fan-out over human work would hold its process instance in memory
// for the remaining approvals, which is the whole thing dehydration exists to
// avoid.
func TestTheHandoverAccountingBalances(t *testing.T) {
	ls, tr, d := fanOutTrack(t)
	def := sigDefN(t, "done")

	d.parking(0)
	d.parking(1)

	require.False(t, d.busy(), "parked, nothing in flight")

	ls.deliverCompletion(
		taskEntry{track: tr, node: tr.steps[0].node, ord: 1}, def, "alice")

	require.True(t, d.busy(),
		"handed over and not yet applied — releasing here would take the "+
			"track away with the completion still queued")

	// what the decorator does with it: take the delivery, apply it, account.
	require.Len(t, d.takeDeliveries(), 1)
	d.delivered()

	require.False(t, d.busy(),
		"applied and accounted for: the activity is idle again, and its "+
			"remaining approvals hold no goroutine")
}
