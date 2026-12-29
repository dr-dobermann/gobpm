package thresher_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// An incident takes no operation while its retry runs (ADR-036, §2.3).

// heldRetry is a step that fails once. Every later run waits for an outcome.
type heldRetry struct {
	h       *thresher.InstanceHandle
	clk     *clocktest.Clock
	outcome chan error
	runs    atomic.Int32
}

func startHeldRetry(
	t *testing.T, key string, opts ...options.Option,
) *heldRetry {
	t.Helper()

	r := &heldRetry{
		clk:     clocktest.New(dehydrationEpoch),
		outcome: make(chan error, 1),
	}

	p := stepCtxProc(t, key, func(ctx context.Context) error {
		if r.runs.Add(1) == 1 {
			return errors.New("the step fails")
		}

		select {
		case err := <-r.outcome:
			return err

		case <-ctx.Done():
			return ctx.Err()
		}
	}, opts...)

	th, _ := waitEngine(t, key, memrepo.New(), r.clk, membroker.New(),
		&annCollector{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	r.h = h
	require.Eventually(t, func() bool { return h.OpenIncidents() == 1 },
		5*time.Second, time.Millisecond)

	return r
}

func (r *heldRetry) retry(t *testing.T, runs int32) {
	t.Helper()

	require.NoError(t, r.h.RetryIncident(shortCtx(t), r.h.Incidents()[0].ID))
	r.awaitRuns(t, runs)
}

func (r *heldRetry) awaitRuns(t *testing.T, n int32) {
	t.Helper()

	require.Eventually(t, func() bool { return r.runs.Load() == n },
		5*time.Second, time.Millisecond)
}

// refusesAll checks that the incident of h takes no operation.
func refusesAll(t *testing.T, h *thresher.InstanceHandle) {
	t.Helper()

	id := h.Incidents()[0].ID

	for name, op := range map[string]func(context.Context, string) error{
		"retry":   h.RetryIncident,
		"resolve": h.ResolveIncident,
		"give up": h.DropIncident,
	} {
		err := op(shortCtx(t), id)
		require.Error(t, err, name)
		requireInvalidState(t, err)
		require.ErrorContains(t, err, "while its retry runs", name)
	}

	require.Equal(t, 1, h.OpenIncidents())
}

// FIX-058 T-1 and T-2.
func TestAnIncidentIsHeldByItsRetry(t *testing.T) {
	r := startHeldRetry(t, "held-ok")

	r.retry(t, 2)
	refusesAll(t, r.h)
	require.EqualValues(t, 2, r.runs.Load())

	r.outcome <- nil
	completes(t, r.h)
	require.EqualValues(t, 2, r.runs.Load())
	require.Equal(t, "resolved", r.h.Incidents()[0].State)
}

// FIX-058 T-1 and T-3 in a Sub-Process, which one incident keeps open once.
func TestAFailedRetryGivesItsIncidentBack(t *testing.T) {
	var tries atomic.Int32

	r := retriedProcess(t, sigDef(t, "stop"), false, func() error {
		if tries.Add(1) < 3 {
			return errors.New("the step fails")
		}

		return nil
	})
	th, h, dist, _ := retriedOnce(t, r, memrepo.New(), clocktest.New(dehydrationEpoch))

	refusesAll(t, h)

	second := lastTask(dist)
	answerTask(t, th, second, "B")
	require.Eventually(t, func() bool { return h.Incidents()[0].Attempts == 2 },
		5*time.Second, time.Millisecond)

	require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))
	require.Eventually(t, func() bool { return lastTask(dist) != second },
		5*time.Second, time.Millisecond)
	answerTask(t, th, lastTask(dist), "C")

	completes(t, h)
	require.EqualValues(t, 1, r.after.Load())
}

// FIX-058 T-4.
func TestARetryByItsDeadlineHoldsTheIncident(t *testing.T) {
	r := startHeldRetry(t, "held-due",
		activities.WithIncidentRetryPolicy(hourRetry{}))

	// the loop may arm the deadline after the incident is seen
	require.Eventually(t, func() bool {
		r.clk.Advance(2 * time.Hour)

		return r.runs.Load() == 2
	}, 5*time.Second, 5*time.Millisecond)
	refusesAll(t, r.h)

	r.outcome <- nil
	completes(t, r.h)
	require.EqualValues(t, 2, r.runs.Load())
}

// FIX-058 T-5.
func TestARetryHoldsItsIncidentOnAnotherEngine(t *testing.T) {
	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	store := &storeLink{Repository: repo}
	r := retriedProcess(t, sigDef(t, "stop"), false, failsThen(nil))
	_, h, dist, stop := retriedOnce(t, r, store, clk)

	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok &&
			strings.Contains(string(rec.Payload), lastTask(dist))
	}, 5*time.Second, time.Millisecond, "the wait of the retry is recorded")

	crash(store, stop)
	clk.Advance(2 * time.Minute)

	again := &annCollector{}
	r2 := retriedProcess(t, sigDef(t, "stop"), false, func() error { return nil })
	th2, _ := waitEngine(t, "retried-2", repo, clk, membroker.New(), again, r2.p)

	require.Eventually(t, func() bool { return again.count() == 1 },
		5*time.Second, time.Millisecond)

	var h2 *thresher.InstanceHandle

	require.Eventually(t, func() bool {
		var ok bool

		h2, ok = th2.Instance(h.ID())

		return ok
	}, 5*time.Second, time.Millisecond)

	refusesAll(t, h2)
	answerTask(t, th2, lastTask(again), "B")
	completes(t, h2)
	require.EqualValues(t, 1, r2.after.Load())
}

// FIX-058 T-6: cancel is the way out of a retry that hangs.
func TestCancelEndsARunningRetry(t *testing.T) {
	r := startHeldRetry(t, "held-cancel")

	r.retry(t, 2)
	refusesAll(t, r.h)

	st, err := r.h.Cancel(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateTerminated, st)
	require.Equal(t, 1, r.h.Incidents()[0].Attempts, "the retry didn't fail first")
}

// FIX-058 T-7: the retry of the operator takes the place of the scheduled one.
func TestAnOperatorRetriesBeforeTheDeadline(t *testing.T) {
	r := startHeldRetry(t, "held-early",
		activities.WithIncidentRetryPolicy(hourRetry{}))

	r.retry(t, 2)
	r.clk.Advance(2 * time.Hour)
	require.Never(t, func() bool { return r.runs.Load() > 2 },
		50*time.Millisecond, time.Millisecond)

	r.outcome <- nil
	completes(t, r.h)
	require.EqualValues(t, 2, r.runs.Load())
}
