package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// endlessStore refuses the end of instances while it is shut.
type endlessStore struct {
	repository.Repository
	shut atomic.Bool
	// spare is an instance whose end is taken all the same.
	spare atomic.Value
	tries atomic.Int32
}

func (s *endlessStore) Save(ctx context.Context, r repository.InstanceRecord) error {
	if r.Status.IsTerminal() && s.shut.Load() && s.spare.Load() != r.ID {
		s.tries.Add(1)

		return errStoreCut
	}

	return s.Repository.Save(ctx, r)
}

// endBed is an engine with an instance whose end the store doesn't take.
type endBed struct {
	repo *endlessStore
	th   *thresher.Thresher
	clk  *clocktest.Clock
	h    *thresher.InstanceHandle
	step *atomic.Int32
}

func newEndBed(t *testing.T) *endBed {
	t.Helper()

	b := &endBed{
		repo: &endlessStore{Repository: memrepo.New()},
		clk:  clocktest.New(dehydrationEpoch), step: &atomic.Int32{},
	}
	b.repo.shut.Store(true)

	p := rowProc(t, "last", countingTask(t, "last-step", b.step, nil))
	b.th, _ = waitEngine(t, "engine-1", b.repo, b.clk, membroker.New(),
		&annCollector{}, p)

	h, err := b.th.StartLatest(p.ID())
	require.NoError(t, err)

	b.h = h
	b.tried(t, 1)

	return b
}

// tried waits for the n-th attempt.
func (b *endBed) tried(t *testing.T, n int32) {
	t.Helper()

	require.Eventually(t, func() bool { return b.repo.tries.Load() == n },
		5*time.Second, time.Millisecond)
}

// until moves the clock on in small steps until what is awaited has come.
func (b *endBed) until(t *testing.T, done func() bool) {
	t.Helper()

	require.Eventually(t, func() bool {
		b.clk.Advance(time.Second)

		return done()
	}, 5*time.Second, 2*time.Millisecond)
}

func (b *endBed) record(t *testing.T) repository.InstanceRecord {
	t.Helper()

	rec, ok, err := b.repo.Load(context.Background(), b.h.ID())
	require.NoError(t, err)
	require.True(t, ok)

	return rec
}

func requireNotSaved(t *testing.T, err error) {
	t.Helper()

	var ae *errs.ApplicationError

	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.NotSaved), err)
}

// FIX-048 T-11, T-13: the instance runs until its end is saved. Nobody is told before,
// and no other engine takes it.
func TestTheLastSaveIsRepeated(t *testing.T) {
	b := newEndBed(t)

	b.until(t, func() bool { return b.repo.tries.Load() == 2 })
	require.Equal(t, thresher.StateActive, b.h.State())

	var other atomic.Int32

	waitEngine(t, "engine-2", b.repo, b.clk, membroker.New(), &annCollector{},
		rowProc(t, "last", countingTask(t, "last-step", &other, nil)))
	require.Equal(t, "engine-1", b.record(t).Lease.Owner)

	b.repo.shut.Store(false)
	b.until(t, func() bool { return b.h.State() != thresher.StateActive })

	st, err := b.h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
	require.Equal(t, repository.StatusCompleted, b.record(t).Status)
	require.EqualValues(t, 1, b.step.Load())
	require.Zero(t, other.Load())
}

// FIX-048 T-12: the attempts end with the lease. The host learns that the end isn't
// saved, and another engine may finish the instance again.
func TestAnEndThatIsNotSaved(t *testing.T) {
	b := newEndBed(t)

	b.until(t, func() bool { return b.h.State() != thresher.StateActive })
	require.True(t, b.clk.Now().After(b.record(t).Lease.Expiry.Add(-time.Second)),
		"not before the lease has run out")

	st, err := b.h.WaitCompletion(shortCtx(t))
	require.Equal(t, thresher.StateCompleted, st)
	requireNotSaved(t, err)
	require.Equal(t, repository.StatusActive, b.record(t).Status)

	b.repo.shut.Store(false)
	b.clk.Advance(time.Second)

	p := rowProc(t, "last", countingTask(t, "last-step", b.step, nil))
	waitEngine(t, "engine-2", b.repo, b.clk, membroker.New(), &annCollector{}, p)
	requireStatus(t, b.repo, b.h.ID(), repository.StatusCompleted)
	require.Equal(t, "engine-2", b.record(t).Lease.Owner)
}

// FIX-048 T-18: the other instances of the engine run on meanwhile.
func TestATimerFiresDuringTheLastSaves(t *testing.T) {
	b := newEndBed(t)

	var hit atomic.Bool

	p := longTimerProc(t, "last-timer", dehydrationEpoch.Add(20*time.Second), &hit)
	_, err := b.th.RegisterProcess(p)
	require.NoError(t, err)

	_, err = b.th.StartLatest(p.ID())
	require.NoError(t, err)

	b.until(t, hit.Load)
	require.Equal(t, thresher.StateActive, b.h.State())
}

// FIX-048 T-14: another engine has taken the instance meanwhile.
func TestAnInstanceLostBeforeItsLastSave(t *testing.T) {
	b := newEndBed(t)

	steal(t, b.repo, b.h.ID(), "engine-9")
	b.repo.shut.Store(false)
	b.until(t, func() bool { return b.h.State() != thresher.StateActive })

	st, err := b.h.WaitCompletion(shortCtx(t))
	require.Equal(t, thresher.StateDetached, st)
	requireNotOwner(t, err, "engine-9")
}

// FIX-048 T-15: a cancel of the instance doesn't end the attempts, because the instance
// has come to its end already. The stop of the engine does.
func TestWhatEndsTheAttemptsToSave(t *testing.T) {
	b := newEndBed(t)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	st, err := b.h.Cancel(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, thresher.StateActive, st)

	b.until(t, func() bool { return b.repo.tries.Load() == 2 })

	require.NoError(t, b.th.Shutdown(shortCtx(t)))

	st, err = b.h.WaitCompletion(shortCtx(t))
	require.Equal(t, thresher.StateCompleted, st)
	requireNotSaved(t, err)
}

// FIX-048 T-17: a caller goes on when its called instance has ended, saved or not.
func TestACallerGoesOnAfterAnUnsavedEnd(t *testing.T) {
	var step atomic.Int32

	repo := &endlessStore{Repository: memrepo.New()}
	repo.shut.Store(true)

	clk := clocktest.New(dehydrationEpoch)
	callee := rowProc(t, "uns-callee", countingTask(t, "uns-step", &step, nil))
	caller := callerOf(t, "uns-caller", callee)
	th, _ := waitEngine(t, "engine-1", repo, clk, membroker.New(), &annCollector{},
		callee, caller)

	h, err := th.StartLatest(caller.ID())
	require.NoError(t, err)
	repo.spare.Store(h.ID())

	completeByTime(t, h, clk)

	_, err = h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.EqualValues(t, 1, step.Load())
	require.Positive(t, repo.tries.Load(), "the end of the child wasn't saved")
}

// FIX-048 T-12: the instance was canceled, and its end isn't saved.
func TestACanceledEndThatIsNotSaved(t *testing.T) {
	repo := &endlessStore{Repository: memrepo.New()}
	repo.shut.Store(true)

	clk := clocktest.New(dehydrationEpoch)
	p := catchThenLane(t, "uns-cancel",
		timerAt(t, dehydrationEpoch.Add(100*time.Hour)), &atomic.Int32{})
	th, _ := waitEngine(t, "engine-1", repo, clk, membroker.New(), &annCollector{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
		5*time.Second, time.Millisecond)

	type answer struct {
		st  thresher.InstanceState
		err error
	}

	got := make(chan answer, 1)

	go func() {
		st, err := h.Cancel(shortCtx(t))
		got <- answer{st, err}
	}()

	require.Eventually(t, func() bool {
		clk.Advance(time.Second)

		return len(got) == 1
	}, 5*time.Second, 2*time.Millisecond)

	a := <-got
	require.Equal(t, thresher.StateTerminated, a.st)
	requireNotSaved(t, a.err)
}
