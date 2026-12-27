package thresher

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
	require.Eventually(t, func() bool {
		inst, err := th.instanceByID("i-cb")

		return err == nil && loopEnded(inst)
	}, 5*time.Second, time.Millisecond)
	changeRecord(t, th, "i-cb", func(r *repository.InstanceRecord) {
		r.Lease = repository.Lease{Incarnation: r.Lease.Incarnation}
	})

	th.releaseWake("i-cb")
	require.NoError(t, <-done)
	require.EqualValues(t, 1, leaseOf(t, th, "i-cb").Incarnation)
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

// The caller comes back to an engine that has lost the called instance to another one,
// which has finished it: the record says how, and the old object never would.
func TestACallLostHereIsReadFromItsRecord(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-lr")
	defer stop()

	callWithParkedChild(t, th)
	changeRecord(t, th, "C", func(r *repository.InstanceRecord) {
		r.Status = repository.StatusCompleted
	})
	th.loseInstance("C", "engine-9")

	child, err := th.reattachChild("C")
	require.NoError(t, err)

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
