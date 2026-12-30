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
	low := callingRecords(t, th, "B", "D", "C")
	fw := &failureWatch{}
	t.Cleanup(th.Observe(fw).Cancel)

	root := top["A"]
	root.Status = repository.StatusTerminated

	mid := low["B"]
	editDoc(t, &mid, func(d *checkpoint.Document) {
		d.ParentID = "A"
		// a compensation handler has called C
		d.Calls = d.Calls[:1]
		d.Sweeps = []checkpoint.SweepRecord{{Calls: []string{"C"}}}
	})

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

	require.Eventually(t, func() bool { return fw.failed("D") },
		5*time.Second, time.Millisecond, "the operator learns of the broken one")
}

// failureWatch collects the instances whose failure is reported.
type failureWatch struct {
	m   sync.Mutex
	ids []string
}

func (w *failureWatch) OnFact(f observability.Fact) {
	if f.Phase != observability.PhaseFailed {
		return
	}

	w.m.Lock()
	defer w.m.Unlock()

	w.ids = append(w.ids, f.Details[observability.AttrInstanceID])
}

func (w *failureWatch) failed(id string) bool {
	w.m.Lock()
	defer w.m.Unlock()

	return slices.Contains(w.ids, id)
}

// claimedElsewhere is what remains of an instance that another engine has run in the
// meantime and has left.
func claimedElsewhere(t *testing.T, th *Thresher, id string) int64 {
	t.Helper()

	changeRecord(t, th, id, func(r *repository.InstanceRecord) {
		r.Lease = repository.Lease{Incarnation: r.Lease.Incarnation + 1}
	})

	return leaseOf(t, th, id).Incarnation
}

// Another engine has run the instance since this one had it, and has crashed. The copy
// here may hold no wait that is still in the record, so nothing would ever wake it.
func TestAnOutdatedInstanceIsRecovered(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-od")
	defer cancel()

	rec := waitingRecord(t, th, "i-od")
	longWait(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))
	parkedHere(t, th, "i-od")

	own := leaseOf(t, th, "i-od").Incarnation
	require.NoError(t, th.recoverListed(t.Context(), "i-od"))
	require.Equal(t, own, leaseOf(t, th, "i-od").Incarnation,
		"its own is left alone")

	since := claimedElsewhere(t, th, "i-od")
	th.ReleaseWaits("i-od", "t-1")
	require.Zero(t, HeldWaits(th))

	require.NoError(t, th.recoverListed(t.Context(), "i-od"))
	leavesMemory(t, th, "i-od")
	require.Equal(t, since+1, leaseOf(t, th, "i-od").Incarnation)
	require.Equal(t, 1, HeldWaits(th))
}

// A caller that comes back needs a called instance that somebody can wake.
func TestAnOutdatedCallComesBackWithItsCaller(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-oc")
	defer cancel()

	callWithParkedChild(t, th)
	since := claimedElsewhere(t, th, "C")

	require.NoError(t, th.recoverListed(t.Context(), "C"))
	require.Equal(t, since, leaseOf(t, th, "C").Incarnation,
		"a called instance never comes back alone")

	tree := &callTree{thr: th, seen: map[string]struct{}{}}
	require.NoError(t, tree.claimChild(t.Context(), "C"))
	tree.releaseLatches()
	require.Len(t, tree.claims, 1)
	require.Equal(t, since+1, leaseOf(t, th, "C").Incarnation)
}

// An engine that still runs what another one has taken over can't take it once more.
func TestACallThatRunsHereOutdatedIsRefused(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-or")
	defer cancel()

	id := residentCall(t, th).ID()
	claimedElsewhere(t, th, id)

	tree := &callTree{thr: th, seen: map[string]struct{}{}}
	require.ErrorContains(t, tree.claimChild(t.Context(), id), "still runs it")
	tree.releaseLatches()
}

// deafRepo is a store that can't be read.
type deafRepo struct{ repository.Repository }

func (deafRepo) Load(
	context.Context, string,
) (repository.InstanceRecord, bool, error) {
	return repository.InstanceRecord{}, false, errors.New("the store is down")
}

// A conversation goes on as long as its instance does, wherever that is, and a start with
// its key joins it. It is over when the record says so.
func TestAKeyStaysWithItsConversation(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-ky")
	defer cancel()

	rec := waitingRecord(t, th, "i-ky")
	longWait(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))
	parkedHere(t, th, "i-ky")
	th.bindKeyLocked("k", "i-ky")

	free := func() bool {
		th.freeEndedKey(t.Context(), "k")

		return th.keyOwnerLocked("k") == nil
	}

	require.False(t, free(), "it waits here")
	require.False(t, th.reserveKeyLocked("k"))

	th.freeEndedKey(t.Context(), "nobody's")
	th.freeKeyLocked("k", "another")
	require.False(t, free())

	inst, err := th.instanceByID("i-ky")
	require.NoError(t, err)

	changeRecord(t, th, "i-ky", func(r *repository.InstanceRecord) {
		r.Lease.Owner, r.Lease.Expiry = "engine-9", th.cfg.Clock().Now().Add(time.Hour)
		r.Lease.Incarnation++
	})
	inst.Lose("engine-9")
	require.False(t, free(), "it goes on elsewhere")
	require.False(t, th.reserveKeyLocked("k"))
	require.Equal(t, "engine-9", leaseOf(t, th, "i-ky").Owner)
	require.False(t, th.hasInstance("i-ky"))

	changeRecord(t, th, "i-ky", func(r *repository.InstanceRecord) {
		r.Status = repository.StatusCompleted
	})

	repo := th.cfg.Repository()
	require.NoError(t, WithRepository(deafRepo{repo})(&th.cfg))
	require.False(t, free(), "a store that gives no answer frees nothing")
	require.NoError(t, WithRepository(repo)(&th.cfg))

	require.True(t, free())
	require.True(t, th.reserveKeyLocked("k"))
}

// The engine that took the instance over has crashed. A start with its key joins it, so
// it comes back here.
func TestAStartBringsAnAbandonedConversationBack(t *testing.T) {
	for name, broken := range map[string]bool{"": false, "a broken record": true} {
		t.Run(name, func(t *testing.T) {
			th, cancel := armedWakeEngine(t, "engine-kb")
			defer cancel()

			rec := waitingRecord(t, th, "i-kb")
			longWait(t, &rec)
			require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))
			parkedHere(t, th, "i-kb")
			th.bindKeyLocked("k", "i-kb")

			inst, err := th.instanceByID("i-kb")
			require.NoError(t, err)

			changeRecord(t, th, "i-kb", func(r *repository.InstanceRecord) {
				r.Lease.Owner, r.Lease.Expiry = "engine-9", th.cfg.Clock().Now()
				r.Lease.Incarnation++

				// too short a wait to leave memory
				editDoc(t, r, func(d *checkpoint.Document) { d.Tracks[0].Timer = nil })

				if broken {
					r.Payload = []byte("{")
				}
			})
			inst.Lose("engine-9")

			fw := &failureWatch{}
			t.Cleanup(th.Observe(fw).Cancel)

			delivery, delivered := context.WithCancel(t.Context())
			th.freeEndedKey(delivery, "k")
			delivered()
			require.Equal(t, !broken, th.hasInstance("i-kb"))

			if broken {
				require.Eventually(t, func() bool { return fw.failed("i-kb") },
					5*time.Second, time.Millisecond)
			} else {
				inst, err = th.instanceByID("i-kb")
				require.NoError(t, err)
				require.Never(t, func() bool { return loopEnded(inst) },
					50*time.Millisecond, time.Millisecond, "it outlives the delivery")
			}

			require.False(t, th.reserveKeyLocked("k"), "the conversation keeps its key")
		})
	}
}

// The last step of a lost instance may go on here after the lease has run out.
func TestALostInstanceIsNotClaimedWhileItRuns(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-lr")
	defer cancel()

	entered, release := make(chan struct{}), make(chan struct{})
	p := blockingTaskProcess(t, "p-lr", entered, release)
	_, err := th.RegisterProcess(p)
	require.NoError(t, err)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	<-entered

	id := h.ID()
	th.bindKeyLocked("k", id)

	inst := h.current()
	inst.GiveUp(errors.New("it can't go on"))
	require.Eventually(t, func() bool { return h.State() == StateDetached },
		5*time.Second, time.Millisecond)
	require.False(t, loopEnded(inst))

	claimed := claimedElsewhere(t, th, id)

	fw := &failureWatch{}
	t.Cleanup(th.Observe(fw).Cancel)

	require.NoError(t, th.recoverListed(t.Context(), id))
	th.freeEndedKey(t.Context(), "k")

	_, err = th.claimInstance(t.Context(), id, claimToRecover, nil)
	require.ErrorContains(t, err, "still runs it")
	require.Equal(t, claimed, leaseOf(t, th, id).Incarnation)
	require.Never(t, func() bool { return fw.failed(id) },
		50*time.Millisecond, 5*time.Millisecond, "that is no failure")

	close(release)
	leavesMemory(t, th, id)

	_, err = th.claimInstance(t.Context(), id, claimToRecover, nil)
	require.NoError(t, err, "the step has ended")
}

// A start asks the store before it joins an instance that is out of memory.
func TestAStartDoesNotJoinWhatHasEndedElsewhere(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-ks")
	defer cancel()

	rec := waitingRecord(t, th, "i-ks")
	longWait(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))
	parkedHere(t, th, "i-ks")

	s := th.snapshotForVersionLocked("i-ks-proc", 1)
	require.NotNil(t, s)

	node, ok := s.NodeByID("i-ks-proc-wait")
	require.True(t, ok)
	th.bindKeyLocked(nsKeyFor(s.ProcessID, "K"), "i-ks")

	start := func() error {
		return th.resolveAndLaunch(t.Context(), s, node, wakeTimerDef(t),
			"key", "K")
	}

	require.NoError(t, start())
	require.Equal(t, 1, instanceCount(th), "it joins")

	changeRecord(t, th, "i-ks", func(r *repository.InstanceRecord) {
		r.Status = repository.StatusCompleted
	})
	require.NoError(t, start())
	require.Equal(t, 2, instanceCount(th))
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
