package thresher_test

// ADR-033, §2.8: the lease is renewed while an instance is in memory and released when it
// leaves.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

const leaseWindow = time.Minute // of waitEngine

var errStoreDown = errors.New("the store is down")

func loadRecord(
	t *testing.T, repo repository.Repository, id string,
) repository.InstanceRecord {
	t.Helper()

	rec, found, err := repo.Load(context.Background(), id)
	require.NoError(t, err)
	require.True(t, found)

	return rec
}

// expiresAt waits until the lease has the expiry.
func expiresAt(
	t *testing.T, repo repository.Repository, id string, at time.Time,
) {
	t.Helper()

	require.Eventually(t, func() bool {
		rec, found, err := repo.Load(context.Background(), id)

		return err == nil && found && rec.Lease.Expiry.Equal(at)
	}, 5*time.Second, time.Millisecond)
}

// renewed moves the clock to the next renewal and on until done holds: the engine may
// set its timer only after the clock has moved.
func renewed(t *testing.T, clk *clocktest.Clock, done func() bool) {
	t.Helper()

	clk.Advance(leaseWindow / 3)

	for range 30 {
		for range 50 {
			if done() {
				return
			}

			time.Sleep(time.Millisecond)
		}

		clk.Advance(time.Second)
	}

	require.Fail(t, "nothing has been renewed")
}

// extended waits for one renewal of the instance.
func extended(
	t *testing.T, clk *clocktest.Clock, repo repository.Repository, id string,
) {
	t.Helper()

	was := loadRecord(t, repo, id).Lease.Expiry
	renewed(t, clk, func() bool {
		return loadRecord(t, repo, id).Lease.Expiry.After(was)
	})
}

// longStep starts an instance with a step that ends when the gate is closed.
func longStep(t *testing.T) (
	repo *memrepo.Repo, cord *storeLink, clk *clocktest.Clock,
	h *thresher.InstanceHandle, runs *atomic.Int32, gate chan struct{},
	second func() (*thresher.Thresher, *factWatch),
) {
	t.Helper()

	runs, gate = &atomic.Int32{}, make(chan struct{})
	p := rowProc(t, "ls", heldStep(t, "ls-step", runs, gate, nil))
	repo, clk = memrepo.New(), clocktest.New(dehydrationEpoch)
	cord = &storeLink{Repository: repo}

	th, _ := waitEngine(t, "engine-1", cord, clk, membroker.New(),
		&annCollector{}, p)
	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, runs, 1)
	expiresAt(t, repo, h.ID(), dehydrationEpoch.Add(leaseWindow))

	return repo, cord, clk, h, runs, gate,
		func() (*thresher.Thresher, *factWatch) {
			fw := &factWatch{}
			th, _ := waitEngine(t, "engine-2", repo, clk, membroker.New(),
				&annCollector{}, p)
			t.Cleanup(th.Observe(fw).Cancel)

			return th, fw
		}
}

// FIX-045 T-4: a step of four windows stays with its engine.
func TestALongStepKeepsItsLease(t *testing.T) {
	repo, _, clk, h, runs, gate, second := longStep(t)
	want := loadRecord(t, repo, h.ID())

	var th2 *thresher.Thresher

	for i := range 12 {
		extended(t, clk, repo, h.ID())

		if i == 4 {
			th2, _ = second() // its second listing comes one window later
		}
	}

	_, has := th2.Instance(h.ID())
	require.False(t, has)

	got := loadRecord(t, repo, h.ID())
	require.Equal(t, want.Payload, got.Payload, "only the lease is written")
	require.Equal(t, want.Lease.Incarnation, got.Lease.Incarnation)
	require.Equal(t, "engine-1", got.Lease.Owner)

	close(gate)

	st, err := h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
	require.EqualValues(t, 1, runs.Load())
}

// A step may take long to notice that its instance is canceled.
func TestACanceledInstanceKeepsItsLease(t *testing.T) {
	repo, _, clk, h, _, gate, _ := longStep(t)
	canceled := make(chan error, 1)

	go func() {
		_, err := h.Cancel(shortCtx(t))
		canceled <- err
	}()

	require.Eventually(t, func() bool {
		return h.State() == thresher.StateTerminating
	}, 5*time.Second, time.Millisecond)

	for range 4 { // longer than one window
		extended(t, clk, repo, h.ID())
	}

	close(gate)
	require.NoError(t, <-canceled)
	requireStatus(t, repo, h.ID(), repository.StatusTerminated)
}

// A renewal that fails is repeated within the window.
func TestAFailedRenewalIsRepeated(t *testing.T) {
	repo, cord, clk, h, _, gate, _ := longStep(t)
	fw := &factWatch{}
	t.Cleanup(h.Observe(fw).Cancel)

	cord.cut.Store(true)
	renewed(t, clk, func() bool {
		return fw.saw(observability.KindInstanceState,
			observability.PhaseCheckpointDeferred)
	})
	cord.cut.Store(false)

	require.Eventually(t, func() bool {
		clk.Advance(time.Second)

		return loadRecord(t, repo, h.ID()).Lease.Expiry.After(
			dehydrationEpoch.Add(leaseWindow))
	}, 5*time.Second, 5*time.Millisecond)
	close(gate)
}

// An instance whose first save has failed has no record to renew.
func TestARenewalWritesTheFirstRecord(t *testing.T) {
	var runs atomic.Int32

	gate := make(chan struct{})
	p := rowProc(t, "fr", heldStep(t, "fr-step", &runs, gate, nil))
	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	cord := &storeLink{Repository: repo}
	th, _ := waitEngine(t, "engine-1", cord, clk, membroker.New(),
		&annCollector{}, p)
	fw := &factWatch{}
	t.Cleanup(th.Observe(fw).Cancel)
	cord.saves.Store(true)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, &runs, 1)
	require.Eventually(t, func() bool {
		return fw.saw(observability.KindInstanceState,
			observability.PhaseCheckpointDeferred)
	}, 5*time.Second, time.Millisecond)

	cord.saves.Store(false)
	require.Eventually(t, func() bool {
		clk.Advance(time.Second)

		_, found, err := repo.Load(context.Background(), h.ID())

		return err == nil && found
	}, 5*time.Second, 5*time.Millisecond)
	close(gate)
	requireStatus(t, repo, h.ID(), repository.StatusCompleted)
}

// The renewal finds out that the instance is lost while its step runs.
func TestARenewalFindsTheLoss(t *testing.T) {
	losses := map[string]struct {
		do    func(*testing.T, repository.Repository, string)
		owner string
	}{
		"taken over": {func(t *testing.T, r repository.Repository, id string) {
			steal(t, r, id, "engine-9")
		}, "engine-9"},
		"gone": {func(t *testing.T, r repository.Repository, id string) {
			require.NoError(t, r.Delete(context.Background(), id))
		}, ""},
	}

	for name, loss := range losses {
		t.Run(name, func(t *testing.T) {
			repo, _, clk, h, _, gate, _ := longStep(t)
			t.Cleanup(func() { close(gate) })
			loss.do(t, repo, h.ID())

			renewed(t, clk, func() bool {
				return h.State() == thresher.StateDetached
			})

			st, err := h.WaitCompletion(shortCtx(t))
			require.Equal(t, thresher.StateDetached, st)
			requireNotOwner(t, err, loss.owner)
		})
	}
}

// FIX-045 T-11: the record of an instance that has left memory names no owner, and
// another engine takes it at once.
func TestTheLeaseIsReleasedWithTheMemory(t *testing.T) {
	cases := claimCases()

	for name, c := range map[string]claimCase{
		"dehydrated": cases["timer"], "open incident": cases["incident"],
	} {
		t.Run(name, func(t *testing.T) {
			b := c.bed(t)
			free := func(incarnation int64) {
				require.Eventually(t, func() bool {
					return b.record(t).Lease == repository.Lease{
						Incarnation: incarnation}
				}, 5*time.Second, time.Millisecond)
			}
			first := b.record(t).Lease.Incarnation
			free(first)

			before := b.record(t)
			fw := &factWatch{}
			th, err := thresher.New("engine-2",
				thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
				thresher.WithClock(b.clk), thresher.WithRepository(b.repo),
				thresher.WithEngineGroup("waits"),
				thresher.WithLeaseTTL(leaseWindow))
			require.NoError(t, err)
			t.Cleanup(th.Observe(fw).Cancel)

			_, err = th.RegisterProcess(c.build(t, b.lane))
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			require.NoError(t, th.Run(ctx))

			h, ok := th.Instance(b.h.ID())
			require.True(t, ok)
			require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
				5*time.Second, time.Millisecond)
			free(first + 1)
			require.Equal(t, before.Status, b.record(t).Status)
			require.Eventually(t, func() bool {
				return fw.count(observability.KindInstanceState,
					observability.PhaseRecovered) == 1
			}, 5*time.Second, time.Millisecond)
		})
	}
}

// FIX-045 T-15: an engine that comes back under its id at once finds its own lease
// valid. The second listing recovers the instance, once.
func TestAQuickRestartRecoversWithTheSecondListing(t *testing.T) {
	var runs atomic.Int32

	gate := make(chan struct{})
	p := rowProc(t, "qr", heldStep(t, "qr-step", &runs, gate, nil))
	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	cord := &storeLink{Repository: repo}

	th1, stop := waitEngine(t, "engine-1", cord, clk, membroker.New(),
		&annCollector{}, p)
	h, err := th1.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, &runs, 1)
	expiresAt(t, repo, h.ID(), dehydrationEpoch.Add(leaseWindow))
	crash(cord, stop)

	th2, _ := waitEngine(t, "engine-1", repo, clk, membroker.New(),
		&annCollector{}, p)
	fw := &factWatch{}
	t.Cleanup(th2.Observe(fw).Cancel)

	own, err := th2.StartLatest(p.ID()) // the listing leaves it alone
	require.NoError(t, err)
	running(t, &runs, 2)

	_, has := th2.Instance(h.ID())
	require.False(t, has, "the lease is valid")

	for range 3 {
		extended(t, clk, repo, own.ID())
	}

	require.Eventually(t, func() bool {
		_, has := th2.Instance(h.ID())

		return has
	}, 5*time.Second, time.Millisecond)
	running(t, &runs, 3)
	close(gate)

	for _, id := range []string{h.ID(), own.ID()} {
		requireStatus(t, repo, id, repository.StatusCompleted)
	}

	require.Eventually(t, func() bool {
		return fw.count(observability.KindInstanceState,
			observability.PhaseRecovered) == 1
	}, 5*time.Second, time.Millisecond)
}

// FIX-045 T-17: whoever waits for an instance out of memory is told that another engine
// has it, and that it is over.
func TestWaitCompletionLooksAtTheRecord(t *testing.T) {
	c := claimCases()["timer"]
	b := c.bed(t)

	type outcome struct {
		err error
		st  thresher.InstanceState
	}

	told := make(chan outcome, 1)
	wait := func() {
		go func() {
			st, err := b.h.WaitCompletion(shortCtx(t))
			told <- outcome{err, st}
		}()
	}

	// the clock may go on while a look is under way, and the next window has begun then
	ahead := time.Duration(0)
	look := func() {
		seen, waited := b.repo.reads.Load(), ahead

		require.Eventually(t, func() bool {
			b.clk.Advance(time.Second)
			waited += time.Second

			return b.repo.reads.Load() > seen || len(told) > 0
		}, 5*time.Second, time.Millisecond)
		require.GreaterOrEqual(t, waited, leaseWindow, "one look in a window")
		ahead = waited - leaseWindow
	}

	wait()
	look()
	require.Never(t, func() bool { return len(told) > 0 },
		50*time.Millisecond, 5*time.Millisecond, "nobody else has it")

	b.repo.broken.Store(true)
	look()
	require.Never(t, func() bool { return len(told) > 0 },
		50*time.Millisecond, 5*time.Millisecond, "an unreadable record says nothing")
	b.repo.broken.Store(false)

	b.change(t, owned("engine-1"))
	look()
	require.Never(t, func() bool { return len(told) > 0 },
		50*time.Millisecond, 5*time.Millisecond, "it is this engine's own")

	b.change(t, func(r *repository.InstanceRecord) {
		r.Lease.Owner, r.Lease.Expiry = "engine-9", dehydrationEpoch
	})
	look()
	require.Never(t, func() bool { return len(told) > 0 },
		50*time.Millisecond, 5*time.Millisecond, "its lease has run out")

	b.change(t, owned("engine-9"))
	look()

	got := <-told
	requireNotOwner(t, got.err, "engine-9")
	require.Equal(t, thresher.StateDehydrated, got.st)
	require.Equal(t, 1, thresher.HeldWaits(b.th))

	b.change(t, func(r *repository.InstanceRecord) {
		r.Status = repository.StatusCompleted
	})
	wait()
	look()

	got = <-told
	requireNotOwner(t, got.err, "engine-9")
	require.Equal(t, thresher.StateDetached, got.st)
	require.Zero(t, thresher.HeldWaits(b.th))
}

// An instance in memory learns of its loss from its own save, and until then it is here.
func TestWaitCompletionLeavesAResidentInstanceAlone(t *testing.T) {
	repo, cord, clk, h, _, gate, _ := longStep(t)
	t.Cleanup(func() { close(gate) })
	cord.saves.Store(true)
	steal(t, repo, h.ID(), "engine-9")

	ctx, cancel := context.WithTimeout(context.Background(),
		200*time.Millisecond)
	defer cancel()

	go func() {
		for ctx.Err() == nil {
			clk.Advance(time.Second)
			time.Sleep(time.Millisecond)
		}
	}()

	st, err := h.WaitCompletion(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, thresher.StateActive, st)
}
