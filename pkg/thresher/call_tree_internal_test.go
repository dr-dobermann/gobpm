package thresher

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// longWait gives the timer of a waitingRecord a deadline that takes the instance out of
// memory.
func longWait(t *testing.T, rec *repository.InstanceRecord) {
	t.Helper()

	editDoc(t, rec, func(d *checkpoint.Document) {
		d.Tracks[0].Timer = &checkpoint.TimerDescriptor{
			Deadline: wakeEpoch.Add(3 * time.Hour)}
	})
}

// parkedHere brings an instance back that leaves memory again at once.
func parkedHere(t *testing.T, th *Thresher, id string) {
	t.Helper()

	require.NoError(t, th.recoverTree(t.Context(), id))
	leavesMemory(t, th, id)
}

func leavesMemory(t *testing.T, th *Thresher, id string) {
	t.Helper()

	require.Eventually(t, func() bool {
		inst, err := th.instanceByID(id)

		return err == nil && loopEnded(inst)
	}, 5*time.Second, time.Millisecond)
}

// changeRecord edits the stored record as another engine would.
func changeRecord(
	t *testing.T, th *Thresher, id string, edit func(*repository.InstanceRecord),
) {
	t.Helper()

	rec, found, err := th.cfg.Repository().Load(t.Context(), id)
	require.NoError(t, err)
	require.True(t, found)

	edit(&rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))
}

// callWithParkedChild is an unfinished caller P that nobody runs, and its called
// instance C, which this engine has out of memory.
func callWithParkedChild(t *testing.T, th *Thresher) {
	t.Helper()

	recs := callingRecords(t, th, "P", "C")

	caller, child := recs["P"], recs["C"]
	caller.Lease = repository.Lease{Owner: th.id, Incarnation: 1,
		Expiry: wakeEpoch.Add(-time.Minute)}
	longWait(t, &child)
	recs["P"], recs["C"] = caller, child

	saveAll(t, th, recs)
	parkedHere(t, th, "C")
}

// A called instance out of memory has no loop to be told that its caller gives up.
func TestAParkedCallLeavesWithItsCaller(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-pc")
	defer cancel()

	callWithParkedChild(t, th)
	require.Equal(t, 1, HeldWaits(th))

	// the record says that the call stands at another node than the caller
	require.NoError(t, th.recoverListed(t.Context(), "P"))

	for _, id := range []string{"P", "C"} {
		require.Eventually(t, func() bool {
			return !th.hasInstance(id) && leaseOf(t, th, id).Owner == ""
		}, 5*time.Second, time.Millisecond, id)
	}

	require.Zero(t, HeldWaits(th))
}

// The engine has the called instance out of memory and hasn't noticed that another one
// runs it: its caller doesn't come back here.
func TestAStaleCallSplitsNoTree(t *testing.T) {
	cases := map[string]struct {
		edit func(*repository.InstanceRecord)
		want string
	}{
		"runs elsewhere": {func(r *repository.InstanceRecord) {
			r.Lease = repository.Lease{Owner: "engine-9", Incarnation: 7,
				Expiry: wakeEpoch.Add(time.Minute)}
		}, `the called instance "C" is live on engine "engine-9"`},
		"finished": {func(r *repository.InstanceRecord) {
			r.Status = repository.StatusCompleted
		}, ""},
		"unusable record": {func(r *repository.InstanceRecord) {
			r.Group = "strangers"
		}, "strangers"},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			th, cancel := armedWakeEngine(t, "engine-st")
			defer cancel()

			require.NoError(t, th.cfg.Repository().RegisterGroup(
				t.Context(), "strangers"))
			callWithParkedChild(t, th)
			changeRecord(t, th, "C", c.edit)

			err := th.recoverListed(t.Context(), "P")
			if c.want == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, c.want)
			require.False(t, th.hasInstance("P"))
			require.Empty(t, leaseOf(t, th, "P").Owner)
		})
	}
}

// A claim that comes to nothing doesn't make this engine's own record look like one that
// another engine has moved on.
func TestAClaimGivenBackKeepsTheRecordOurs(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-gk")
	defer cancel()

	rec := waitingRecord(t, th, "i-gk")
	longWait(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))
	parkedHere(t, th, "i-gk")

	unsaved := armedTimer(t, "i-gk")
	unsaved.TrackID = "t-unsaved"

	for range 2 {
		c, err := th.claimInstance(t.Context(), "i-gk", claimToWake, unsaved)
		require.NoError(t, err)
		require.True(t, c.behind)
		require.Empty(t, c.prevOwner, "it was nobody else's")
		th.giveBack(t.Context(), c)
	}

	// another engine has had it since
	changeRecord(t, th, "i-gk", func(r *repository.InstanceRecord) {
		r.Lease.Incarnation++
	})

	for range 2 {
		_, err := th.claimInstance(t.Context(), "i-gk", claimToWake, unsaved)
		require.Equal(t, waitGone, refusedFor(err))

		// a claim after that one doesn't make the record this engine's again
		c, err := th.claimInstance(t.Context(), "i-gk", claimToCancel, nil)
		require.NoError(t, err)
		th.giveBack(t.Context(), c)
	}
}

// factLog notes the instances of the facts by phase, in their order.
type factLog struct {
	ids map[observability.Phase][]string
	mu  sync.Mutex
}

func (l *factLog) OnFact(f observability.Fact) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.ids == nil {
		l.ids = map[observability.Phase][]string{}
	}

	l.ids[f.Phase] = append(l.ids[f.Phase],
		f.Details[observability.AttrInstanceID])
}

func (l *factLog) of(p observability.Phase) []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.ids[p])
}

func (l *factLog) count(p observability.Phase) int { return len(l.of(p)) }

// A recovery waits for whoever deals with a called instance, and starts it before its
// caller.
func TestACallTreeComesBackInOrder(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-or")
	defer cancel()

	seen := &factLog{}
	t.Cleanup(th.Observe(seen).Cancel)
	saveAll(t, th, callingRecords(t, th, "P", "C"))

	_, held := th.claimWake("C")
	require.True(t, held)

	done := make(chan error, 1)
	go func() { done <- th.recoverListed(t.Context(), "P") }()

	require.Never(t, func() bool {
		return leaseOf(t, th, "C").Incarnation > 0
	}, 50*time.Millisecond, 5*time.Millisecond, "its latch is taken")

	th.releaseWake("C")
	require.NoError(t, <-done)
	require.Eventually(t, func() bool { return seen.count(observability.PhaseRecovered) == 2 },
		5*time.Second, time.Millisecond)
	require.Equal(t, []string{"C", "P"}, seen.of(observability.PhaseRecovered))
}

// An instance that a request brings back while the recovery waits for it is left alone.
func TestARecoveryLeavesWhatHasComeBack(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-cb")
	defer cancel()

	rec := waitingRecord(t, th, "i-cb")
	longWait(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))

	_, held := th.claimWake("i-cb")
	require.True(t, held)

	done := make(chan error, 1)
	go func() { done <- th.recoverListed(t.Context(), "i-cb") }()

	// the recovery sends no sign that it waits; too short a pause only proves less
	time.Sleep(50 * time.Millisecond)

	require.NoError(t, th.revive(t.Context(),
		revival{id: "i-cb", purpose: claimToRecover}))
	leavesMemory(t, th, "i-cb")
	changeRecord(t, th, "i-cb", func(r *repository.InstanceRecord) {
		r.Lease = repository.Lease{Incarnation: r.Lease.Incarnation}
	})

	th.releaseWake("i-cb")
	require.NoError(t, <-done)
	require.EqualValues(t, 1, leaseOf(t, th, "i-cb").Incarnation)
}

// A called instance that has come back while its caller waited for it is checked like one
// that was here before.
func TestACallThatHasComeBackIsChecked(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-cc")
	defer cancel()

	rec := waitingRecord(t, th, "i-cc")
	longWait(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))

	_, held := th.claimWake("i-cc")
	require.True(t, held)

	done := make(chan error, 1)
	tree := &callTree{thr: th, seen: map[string]struct{}{}}

	go func() { done <- tree.claimChild(t.Context(), "i-cc") }()

	// it sends no sign that it waits; too short a pause only proves less
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, th.revive(t.Context(),
		revival{id: "i-cc", purpose: claimToRecover}))
	leavesMemory(t, th, "i-cc")
	changeRecord(t, th, "i-cc", func(r *repository.InstanceRecord) {
		r.Lease = repository.Lease{Owner: "engine-9", Incarnation: 7,
			Expiry: wakeEpoch.Add(time.Minute)}
	})

	th.releaseWake("i-cc")
	require.ErrorContains(t, <-done, `is live on engine "engine-9"`)
	tree.releaseLatches()
}

// Whoever has the wake latch deals with the instance, so a look at its record doesn't
// take the instance away.
func TestALookLeavesAWakeAlone(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-lw")
	defer cancel()

	rec := waitingRecord(t, th, "i-lw")
	longWait(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))
	parkedHere(t, th, "i-lw")
	changeRecord(t, th, "i-lw", func(r *repository.InstanceRecord) {
		r.Status = repository.StatusCompleted
	})

	h, has := th.Instance("i-lw")
	require.True(t, has)

	_, held := th.claimWake("i-lw")
	require.True(t, held)
	require.NoError(t, h.lookForOwner(t.Context()))
	require.Equal(t, StateDehydrated, h.State())
	require.Equal(t, 1, HeldWaits(th))

	th.releaseWake("i-lw")
	require.NoError(t, h.lookForOwner(t.Context()))
	require.Equal(t, StateDetached, h.State())
	require.Zero(t, HeldWaits(th))
}

// A cancel that a crash has interrupted at the root ends everything below it, whatever
// the order of the listing.
func TestAnInterruptedCascadeEndsTheWholeTree(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-ca")
	defer cancel()

	top := callingRecords(t, th, "A", "B")
	low := callingRecords(t, th, "B", "C", "D")

	root := top["A"]
	root.Status = repository.StatusTerminated

	mid := low["B"]
	editDoc(t, &mid, func(d *checkpoint.Document) { d.ParentID = "A" })

	// one record of the lowest level can't be used, and doesn't stop the rest
	odd := low["D"]
	odd.Payload = []byte("{")

	saveAll(t, th, map[string]repository.InstanceRecord{
		"A": root, "B": mid, "C": low["C"], "D": odd})

	// the lowest one comes first: its caller hasn't finished yet
	require.NoError(t, th.recoverListed(t.Context(), "C"))
	require.NoError(t, th.recoverListed(t.Context(), "B"))

	for _, id := range []string{"B", "C"} {
		rec, _, err := th.cfg.Repository().Load(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, repository.StatusTerminated, rec.Status, id)
	}
}

// A called instance that comes back while its caller gives it up is given up as it is
// then, and a stopping engine takes everything down by itself.
func TestAReleasedCallThatHasComeBack(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-rb")
	defer stop()

	callWithParkedChild(t, th)

	_, held := th.claimWake("C")
	require.True(t, held)

	done := make(chan bool, 1)
	reason := errors.New("no such call")

	go func() { done <- th.childReleased("C", reason) }()

	time.Sleep(50 * time.Millisecond) // it gives no sign that it waits

	require.NoError(t, th.revive(t.Context(),
		revival{id: "C", purpose: claimToWake}))
	th.releaseWake("C")
	require.False(t, <-done)

	_, held = th.claimWake("C")
	require.True(t, held)

	go func() { done <- th.childReleased("C", reason) }()

	stop()
	require.True(t, <-done)
}

// residentCall is a called instance in memory whose caller nobody runs.
func residentCall(t *testing.T, th *Thresher) *instance.Instance {
	t.Helper()

	recs := callingRecords(t, th, "P", "C")
	caller := recs["P"]
	caller.Lease = repository.Lease{Owner: th.id, Incarnation: 1,
		Expiry: wakeEpoch.Add(-time.Minute)}
	recs["P"] = caller
	saveAll(t, th, recs)
	require.NoError(t, th.recoverTree(t.Context(), "C"))

	inst, err := th.instanceByID("C")
	require.NoError(t, err)
	require.False(t, loopEnded(inst), "its timer is too short to leave memory")

	return inst
}

// A called instance in memory ends its loop itself and gives its lease back once.
func TestAResidentCallLeavesWithItsCaller(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-rl")
	defer stop()

	inst := residentCall(t, th)
	version := func() int64 {
		rec, _, err := th.cfg.Repository().Load(t.Context(), "C")
		require.NoError(t, err)

		return rec.RecVersion
	}

	var before int64

	require.Eventually(t, func() bool { // the first checkpoint has been made
		was := before
		before = version()

		return was == before && leaseOf(t, th, "C").Owner == th.id
	}, 5*time.Second, 20*time.Millisecond)

	done := make(chan bool, 1)
	go func() { done <- th.childReleased("C", errors.New("no such call")) }()

	select {
	case released := <-done:
		require.True(t, released)
	case <-time.After(5 * time.Second):
		require.Fail(t, "nobody has told the instance")
	}

	require.True(t, loopEnded(inst))
	require.Equal(t, instance.Detached, inst.State())
	require.Empty(t, leaseOf(t, th, "C").Owner)
	require.Equal(t, before+1, version(), "given back once")
}

// A claim that comes to nothing doesn't touch an instance whose loop still runs: the
// number of the claim belongs to the loop.
func TestAClaimGivenBackLeavesALoopAlone(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-gl")
	defer stop()

	inst := residentCall(t, th)
	was := inst.Incarnation()

	rec, _, err := th.cfg.Repository().Load(t.Context(), "C")
	require.NoError(t, err)

	rec.Lease.Incarnation = was + 1
	th.giveBack(t.Context(), &claim{rec: rec})
	require.Equal(t, was, inst.Incarnation())
}

// The engine stops and starts again while a request waits for the latch. The request
// hasn't got it then, and must not say so.
func TestARequestThatOutlivesTheEngineHasNoLatch(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-rs")
	defer stop()

	_, held := th.claimWake("i-rs")
	require.True(t, held)

	old := th.engine.Load()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	next := *old
	next.ctx = ctx

	dead, kill := context.WithCancel(context.Background())
	gone := *old
	gone.ctx = dead
	th.engine.Store(&gone)

	got := make(chan error, 1)
	go func() { got <- th.awaitClaim(t.Context(), "i-rs", "test") }()

	time.Sleep(50 * time.Millisecond) // it gives no sign that it waits
	th.engine.Store(&next)
	kill()

	require.Error(t, <-got)
	th.engine.Store(old)
	th.releaseWake("i-rs")
}

// The caller comes back to an engine that has lost the called instance to another one,
// which has finished it: the record says how, and the old object never would.
func TestACallLostHereIsReadFromItsRecord(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-lr")
	defer stop()

	callWithParkedChild(t, th)
	changeRecord(t, th, "C", func(r *repository.InstanceRecord) {
		r.Status = repository.StatusTerminated
	})

	_, held := th.claimWake("C")
	require.True(t, held)
	th.loseInstance("C", "engine-9")
	th.releaseWake("C")

	child, err := th.reattachChild("C")
	require.NoError(t, err)
	require.Error(t, child.Failed(), "it was terminated there")

	select {
	case <-child.Done():
	case <-time.After(5 * time.Second):
		require.Fail(t, "the caller would wait for ever")
	}
}

// A caller that ends can't end a call that another engine has. That is no failure of the
// called instance.
func TestACallOfAnotherEngineIsNotEndedHere(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-te")
	defer stop()

	seen := &factLog{}
	t.Cleanup(th.Observe(seen).Cancel)
	callWithParkedChild(t, th)
	changeRecord(t, th, "C", func(r *repository.InstanceRecord) {
		r.Lease = repository.Lease{Owner: "engine-9", Incarnation: 7,
			Expiry: wakeEpoch.Add(time.Minute)}
	})

	th.terminateChild("C")
	require.Never(t, func() bool {
		return seen.count(observability.PhaseFailed) > 0
	}, 100*time.Millisecond, 5*time.Millisecond)
	require.EqualValues(t, 7, leaseOf(t, th, "C").Incarnation)
}

// A request of the host doesn't wait for another one longer than its context allows.
func TestARequestWaitsNoLongerThanItsContext(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-dl")
	defer stop()

	callWithParkedChild(t, th)

	_, held := th.claimWake("C")
	require.True(t, held)

	h, ok := th.Instance("C")
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	_, err := h.Cancel(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, th.hydrateForTask(ctx, "C"), context.DeadlineExceeded)
}
