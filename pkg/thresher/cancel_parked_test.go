package thresher_test

// FIX-045 T-20, T-21, T-23, T-24 — a cancel reaches an instance whatever keeps
// it: an incident that waits for an operator, a wait outside memory, a scheduled
// retry, or another request that wakes it at the same time.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// failingProc builds start → a step that fails while broken is set → end.
func failingProc(
	t *testing.T, key string, runs *atomic.Int32, broken *atomic.Bool,
	opts ...options.Option,
) *process.Process {
	t.Helper()

	return stepProc(t, key, func() error {
		runs.Add(1)

		if broken.Load() {
			return errors.New("the step fails")
		}

		return nil
	}, opts...)
}

// stepProc builds start → a step that does run → end.
func stepProc(
	t *testing.T, key string, run func() error, opts ...options.Option,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	op, err := gooper.New(key+"-op",
		func(context.Context, service.DataReader, *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			return nil, run()
		})
	require.NoError(t, err)

	opts = append(opts,
		activities.WithoutParams(), foundation.WithID(key+"-step"))

	step, err := activities.NewServiceTask("step", op, opts...)
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, step, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, step)
	link(t, step, end)

	return p
}

// startParkedOnIncident starts p and waits until nothing but its incident is
// left of the instance.
func startParkedOnIncident(
	t *testing.T, th *thresher.Thresher, p *process.Process,
) *thresher.InstanceHandle {
	t.Helper()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return h.OpenIncidents() == 1 && thresher.LoopEnded(h)
	}, 5*time.Second, 5*time.Millisecond)

	return h
}

func shortCtx(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	return ctx
}

// completeByTime moves the clock on until the instance completes. One big step
// isn't enough: a pause that was computed before the step and starts after it
// counts from the new time.
func completeByTime(
	t *testing.T, h *thresher.InstanceHandle, clk *clocktest.Clock,
) {
	t.Helper()

	require.Eventually(t, func() bool {
		clk.Advance(time.Minute)

		return h.State() == thresher.StateCompleted
	}, 5*time.Second, 5*time.Millisecond)
}

func requireStatus(
	t *testing.T, repo repository.Repository, id string, want repository.Status,
) {
	t.Helper()

	// the final record is written after the host is told, so it is awaited
	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), id)

		return err == nil && ok && rec.Status == want
	}, 5*time.Second, 5*time.Millisecond)
}

func TestCancelOfAnInstanceThatWaitsForAnOperator(t *testing.T) {
	for name, dropped := range map[string]bool{
		"an open incident": false, "a dead letter": true,
	} {
		t.Run(name, func(t *testing.T) {
			var (
				runs   atomic.Int32
				broken atomic.Bool
			)

			broken.Store(true)

			repo := memrepo.New()
			p := failingProc(t, "cancel-incident", &runs, &broken)

			th, _, stop := armedEngine(t, "engine-ci", repo,
				clocktest.New(dehydrationEpoch), time.Minute, p)
			defer stop()

			h := startParkedOnIncident(t, th, p)

			if dropped {
				require.NoError(t,
					h.DropIncident(shortCtx(t), h.Incidents()[0].ID))
				require.Eventually(t,
					func() bool { return thresher.LoopEnded(h) },
					5*time.Second, 5*time.Millisecond)
			}

			st, err := h.Cancel(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateTerminated, st)
			requireStatus(t, repo, h.ID(), repository.StatusTerminated)
			require.EqualValues(t, 1, runs.Load(), "the step isn't repeated")
		})
	}
}

func TestCancelWithoutARepositorySaysItCannotReachTheInstance(t *testing.T) {
	var (
		runs   atomic.Int32
		broken atomic.Bool
	)

	broken.Store(true)

	p := failingProc(t, "cancel-volatile", &runs, &broken)

	th, stop := runEngine(t, p)
	defer stop()

	h := startParkedOnIncident(t, th, p)

	ctx := shortCtx(t)
	_, err := h.Cancel(ctx)
	require.NoError(t, ctx.Err(), "the answer comes at once")

	var ae *errs.ApplicationError
	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.OperationFailed))
}

func TestCancelRefusesANilContext(t *testing.T) {
	p := blockingProcess(t, "cancel-nil-ctx")

	th, stop := runEngine(t, p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	var none context.Context

	_, err = h.Cancel(none)
	require.ErrorContains(t, err, "Cancel: ctx is nil")
}

func TestCancelDoesNotWaitForAScheduledRetry(t *testing.T) {
	stopBy := map[string]func(*testing.T, *thresher.Thresher, *thresher.InstanceHandle){
		"cancel": func(t *testing.T, _ *thresher.Thresher, h *thresher.InstanceHandle) {
			st, err := h.Cancel(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateTerminated, st)
		},
		"shutdown": func(t *testing.T, th *thresher.Thresher, h *thresher.InstanceHandle) {
			require.NoError(t, th.Shutdown(shortCtx(t)))
			require.Equal(t, thresher.StateTerminated, h.State())
		},
	}

	for name, stopIt := range stopBy {
		t.Run(name, func(t *testing.T) {
			var (
				runs   atomic.Int32
				broken atomic.Bool
			)

			broken.Store(true)

			repo := memrepo.New()
			clk := clocktest.New(dehydrationEpoch)
			p := failingProc(t, "cancel-retry", &runs, &broken,
				activities.WithIncidentRetryPolicy(hourRetry{}))

			th, _, stop := armedEngine(t, "engine-cr", repo, clk, time.Minute, p)
			defer stop()

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool { return h.OpenIncidents() == 1 },
				5*time.Second, 5*time.Millisecond)

			stopIt(t, th, h)
			requireStatus(t, repo, h.ID(), repository.StatusTerminated)

			clk.Advance(2 * time.Hour)
			require.Never(t, func() bool { return runs.Load() > 1 },
				100*time.Millisecond, 10*time.Millisecond,
				"a canceled instance doesn't retry")
		})
	}
}

// guardedCaller builds start → call(callee) → end, the call guarded by an
// interrupting timer boundary at deadline.
func guardedCaller(
	t *testing.T, key string, callee *process.Process, deadline time.Time,
) *process.Process {
	t.Helper()

	p, err := process.New("caller", foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	call, err := activities.NewCallActivity("invoke", callee.ID(),
		foundation.WithID(key+"-call"))
	require.NoError(t, err)

	def, err := events.NewTimerEventDefinition(timeExpr(t, deadline), nil, nil)
	require.NoError(t, err)

	bnd, err := events.NewBoundaryEvent("late", call, def, true,
		foundation.WithID(key+"-late"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	lateEnd, err := events.NewEndEvent("late-end",
		foundation.WithID(key+"-late-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, call, bnd, end, lateEnd} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, call)
	link(t, call, end)
	link(t, bnd, lateEnd)

	return p
}

// childOf returns the only called instance of the caller, once it has left
// memory.
func childOf(
	t *testing.T, th *thresher.Thresher, callerID string,
) *thresher.InstanceHandle {
	t.Helper()

	var child *thresher.InstanceHandle

	require.Eventually(t, func() bool {
		ids, err := th.Instances(thresher.InstanceQuery{ParentID: callerID})
		if err != nil || len(ids) != 1 {
			return false
		}

		h, ok := th.Instance(ids[0])
		child = h

		return ok && h.State() == thresher.StateDehydrated &&
			thresher.LoopEnded(h)
	}, 5*time.Second, 5*time.Millisecond)

	return child
}

func TestACalledInstanceOutsideMemoryEndsWithItsCaller(t *testing.T) {
	const childWait, boundaryWait = 3 * time.Hour, 2 * time.Hour

	cancelCaller := func(
		t *testing.T, h *thresher.InstanceHandle, _ *clocktest.Clock,
	) {
		st, err := h.Cancel(shortCtx(t))
		require.NoError(t, err)
		require.Equal(t, thresher.StateTerminated, st)
	}

	cases := map[string]struct {
		end     func(*testing.T, *thresher.InstanceHandle, *clocktest.Clock)
		restart bool
	}{
		"the caller is canceled": {end: cancelCaller},
		"the caller is canceled after a restart": {
			end: cancelCaller, restart: true,
		},
		"a boundary interrupts the call": {
			end: func(
				t *testing.T, h *thresher.InstanceHandle, clk *clocktest.Clock,
			) {
				clk.Advance(boundaryWait + time.Minute)
				completeByTime(t, h, clk)
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var hit atomic.Bool

			repo := memrepo.New()
			clk := clocktest.New(dehydrationEpoch)
			callee := longTimerProc(t, "cc-callee",
				dehydrationEpoch.Add(childWait), &hit)
			caller := guardedCaller(t, "cc-caller", callee,
				dehydrationEpoch.Add(boundaryWait))

			th, _, stop := armedEngine(t, "engine-1", repo, clk,
				time.Minute, callee, caller)
			t.Cleanup(stop)

			h, err := th.StartLatest(caller.ID())
			require.NoError(t, err)

			child := childOf(t, th, h.ID())

			if tc.restart {
				// the first engine is abandoned with its clock, not stopped
				clk = clocktest.New(dehydrationEpoch.Add(5 * time.Minute))
				th, _, stop = armedEngine(t, "engine-2", repo, clk,
					time.Minute, callee, caller)
				t.Cleanup(stop)

				var ok bool

				h, ok = th.Instance(h.ID())
				require.True(t, ok, "the caller is recovered")

				child = childOf(t, th, h.ID())
			}

			tc.end(t, h, clk)

			st, err := child.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateTerminated, st)
			requireStatus(t, repo, child.ID(), repository.StatusTerminated)

			clk.Advance(2 * childWait)
			require.Never(t, hit.Load, 100*time.Millisecond,
				10*time.Millisecond, "no step of the child runs")
		})
	}
}

func TestACalledInstanceThatCannotBeCanceledIsReported(t *testing.T) {
	var hit atomic.Bool

	repo := memrepo.New()
	callee := longTimerProc(t, "cf-callee",
		dehydrationEpoch.Add(3*time.Hour), &hit)
	caller := callerOf(t, "cf-caller", callee)

	th, fw, stop := armedEngine(t, "engine-cf", repo,
		clocktest.New(dehydrationEpoch), time.Minute, callee, caller)
	defer stop()

	h, err := th.StartLatest(caller.ID())
	require.NoError(t, err)

	child := childOf(t, th, h.ID())
	rec, _, err := repo.Load(context.Background(), child.ID())
	require.NoError(t, err)

	rec.Payload = []byte("{not json")
	require.NoError(t, repo.Save(context.Background(), rec))

	st, err := h.Cancel(shortCtx(t))
	require.NoError(t, err, "the caller ends whatever happens to the child")
	require.Equal(t, thresher.StateTerminated, st)

	require.Eventually(t, func() bool {
		fw.mu.Lock()
		defer fw.mu.Unlock()

		for _, f := range fw.facts {
			if f.Phase == observability.PhaseFailed &&
				f.Details[observability.AttrInstanceID] == child.ID() &&
				f.Details[observability.AttrParentInstanceID] == h.ID() &&
				f.Details[observability.AttrReason] == "cancel" {
				return true
			}
		}

		return false
	}, 5*time.Second, 5*time.Millisecond)
}

// Each request finds the instance outside memory and waits for its turn to wake
// it. Meanwhile the one before it brings the instance back.
func TestARequestThatComesSecondUsesTheLiveInstance(t *testing.T) {
	incarnation := func(
		t *testing.T, repo repository.Repository, id string,
	) int64 {
		rec, ok, err := repo.Load(context.Background(), id)
		require.NoError(t, err)
		require.True(t, ok)

		return int64(rec.Lease.Incarnation)
	}

	t.Run("cancel", func(t *testing.T) {
		var hit atomic.Bool

		repo := memrepo.New()
		p := longTimerProc(t, "second-cancel",
			dehydrationEpoch.Add(2*time.Hour), &hit)

		th, _, _, stop := bootDehydrationEngine(t, "engine-sc", repo, p)
		defer stop()

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return h.State() == thresher.StateDehydrated && thresher.LoopEnded(h)
		}, 5*time.Second, 5*time.Millisecond)

		before := incarnation(t, repo, h.ID())
		wake, release := thresher.HoldWakeLatch(th, h.ID())
		done := make(chan error, 1)

		go func() {
			_, err := h.Cancel(shortCtx(t))
			done <- err
		}()

		time.Sleep(50 * time.Millisecond) // it waits for the latch
		require.NoError(t, wake())
		release()
		require.NoError(t, <-done)

		require.Equal(t, thresher.StateTerminated, h.State())
		require.Equal(t, before+1, incarnation(t, repo, h.ID()),
			"the instance is rebuilt once")
	})

	t.Run("incident operation", func(t *testing.T) {
		var runs atomic.Int32

		gate := make(chan struct{})
		repo := memrepo.New()

		// the first run fails, the second one waits for the gate
		p := stepProc(t, "second-op", func() error {
			if runs.Add(1) == 1 {
				return errors.New("the step fails")
			}

			<-gate

			return nil
		})

		th, _, stop := armedEngine(t, "engine-so", repo,
			clocktest.New(dehydrationEpoch), time.Minute, p)
		defer stop()

		h := startParkedOnIncident(t, th, p)
		before := incarnation(t, repo, h.ID())
		_, release := thresher.HoldWakeLatch(th, h.ID())
		done := make(chan error, 1)

		go func() {
			done <- h.RetryIncident(shortCtx(t), "unknown")
		}()

		time.Sleep(50 * time.Millisecond) // it waits for the latch
		require.NoError(t,
			thresher.RetryUnderLatch(th, h.ID(), h.Incidents()[0].ID))
		require.Eventually(t, func() bool { return runs.Load() == 2 },
			5*time.Second, 5*time.Millisecond)
		release()

		// any loop would refuse it; it has to be the live one
		require.Error(t, <-done)
		require.Equal(t, before+1, incarnation(t, repo, h.ID()),
			"the instance is rebuilt once")

		close(gate)

		st, err := h.WaitCompletion(shortCtx(t))
		require.NoError(t, err)
		require.Equal(t, thresher.StateCompleted, st)
		require.EqualValues(t, 2, runs.Load())
	})

	t.Run("timer", func(t *testing.T) {
		var hit atomic.Bool

		repo := memrepo.New()
		p := longTimerProc(t, "second-timer",
			dehydrationEpoch.Add(2*time.Hour), &hit)

		th, _, clk, stop := bootDehydrationEngine(t, "engine-st", repo, p)
		defer stop()

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return h.State() == thresher.StateDehydrated && thresher.LoopEnded(h)
		}, 5*time.Second, 5*time.Millisecond)

		before := incarnation(t, repo, h.ID())
		wake, release := thresher.HoldWakeLatch(th, h.ID())

		clk.Advance(3 * time.Hour)
		time.Sleep(50 * time.Millisecond) // the timer waits for the latch
		require.NoError(t, wake())
		release()
		completeByTime(t, h, clk)
		require.True(t, hit.Load())
		require.Equal(t, before+1, incarnation(t, repo, h.ID()))
	})
}

// The request waits for a wake, and that wake runs the instance to its end. The
// end stands: nothing is rebuilt from the final record.
func TestARequestDoesNotUndoTheEnd(t *testing.T) {
	requests := map[string]func(*testing.T, *thresher.InstanceHandle) error{
		"cancel": func(t *testing.T, h *thresher.InstanceHandle) error {
			st, err := h.Cancel(shortCtx(t))
			if err == nil && st != thresher.StateCompleted {
				return errors.New("Cancel answers " + string(st))
			}

			return err
		},
		"incident operation": func(
			t *testing.T, h *thresher.InstanceHandle,
		) error {
			var ae *errs.ApplicationError

			err := h.RetryIncident(shortCtx(t), "any")
			if !errors.As(err, &ae) || !ae.HasClass(errs.InvalidState) {
				return errors.New("the operation isn't refused")
			}

			return nil
		},
	}

	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			var hit atomic.Bool

			repo := memrepo.New()
			p := longTimerProc(t, "undo-end",
				dehydrationEpoch.Add(2*time.Hour), &hit)

			th, _, clk, stop := bootDehydrationEngine(t, "engine-ue", repo, p)
			defer stop()

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
				5*time.Second, 5*time.Millisecond)

			wake, release := thresher.HoldWakeLatch(th, h.ID())
			done := make(chan error, 1)

			go func() { done <- request(t, h) }()

			clk.Advance(3 * time.Hour)
			time.Sleep(50 * time.Millisecond) // both wait for the latch
			require.NoError(t, wake())
			completeByTime(t, h, clk)
			requireStatus(t, repo, h.ID(), repository.StatusCompleted)

			final, _, err := repo.Load(context.Background(), h.ID())
			require.NoError(t, err)

			release()
			require.NoError(t, <-done)
			require.Never(t, func() bool {
				rec, _, err := repo.Load(context.Background(), h.ID())

				return err != nil || rec.RecVersion != final.RecVersion ||
					h.State() != thresher.StateCompleted
			}, 100*time.Millisecond, 10*time.Millisecond)
		})
	}
}

func TestAReattachedChildOutsideMemoryIsTerminated(t *testing.T) {
	var hit atomic.Bool

	repo := memrepo.New()
	p := longTimerProc(t, "lazy-child",
		dehydrationEpoch.Add(2*time.Hour), &hit)

	th, _, _, stop := bootDehydrationEngine(t, "engine-lc", repo, p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
		5*time.Second, 5*time.Millisecond)

	thresher.TerminateReattachedChild(th, h.ID())
	requireStatus(t, repo, h.ID(), repository.StatusTerminated)
}

// The rebuild that carries the cancel finds the deadline near, so the track waits
// for it in memory. The deadline that the engine held before must go all the same:
// it would wake the instance after its end.
func TestACanceledInstanceIsNotWokenByItsOldDeadline(t *testing.T) {
	var hit atomic.Bool

	repo := memrepo.New()
	p := longTimerProc(t, "old-deadline",
		dehydrationEpoch.Add(2*time.Hour), &hit)

	th, _, clk, stop := bootDehydrationEngine(t, "engine-od", repo, p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
		5*time.Second, 5*time.Millisecond)

	clk.Advance(90 * time.Minute)

	st, err := h.Cancel(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateTerminated, st)
	requireStatus(t, repo, h.ID(), repository.StatusTerminated)

	clk.Advance(time.Hour)
	require.Never(t, func() bool {
		return hit.Load() || h.State() != thresher.StateTerminated
	}, 100*time.Millisecond, 10*time.Millisecond)
}

// An engine that starts after the deadline of a released timer fires it once, at
// once (ADR-033, §2.5). It can only do so if the last save of the instance names
// the deadline, and if a duration isn't counted anew.
func TestAReleasedTimerIsOverdueAfterARestart(t *testing.T) {
	defs := map[string]func(*testing.T) flow.EventDefinition{
		"a date": func(t *testing.T) flow.EventDefinition {
			d, err := events.NewTimerEventDefinition(
				timeExpr(t, dehydrationEpoch.Add(2*time.Hour)), nil, nil)
			require.NoError(t, err)

			return d
		},
		"a duration": func(t *testing.T) flow.EventDefinition {
			return durationDef(t, "first", 2*time.Hour)
		},
	}

	for name, def := range defs {
		t.Run(name, func(t *testing.T) {
			var first, second atomic.Bool

			repo := memrepo.New()
			p := twoTimersProc(t, "released-overdue", def(t),
				durationDef(t, "second", 2*time.Hour), &first, &second)

			th, _, stop := armedEngine(t, "engine-1", repo,
				clocktest.New(dehydrationEpoch), time.Minute, p)
			defer stop() // teardown only: the crash is abandonment

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
				5*time.Second, 5*time.Millisecond)

			// the clock of the waiter has to move for a timer to fire
			clk := clocktest.New(dehydrationEpoch.Add(3 * time.Hour))
			_, _, stop2 := armedEngine(t, "engine-2", repo, clk, time.Minute, p)
			defer stop2()

			for i := 0; i < 600 && !first.Load(); i++ {
				clk.Advance(time.Second)
				time.Sleep(5 * time.Millisecond)
			}

			require.True(t, first.Load(), "the overdue timer fires")

			// the next timer doesn't inherit the old deadline
			require.Never(t, func() bool {
				clk.Advance(time.Second)

				return second.Load()
			}, 100*time.Millisecond, 10*time.Millisecond)

			require.Eventually(t, func() bool {
				clk.Advance(time.Minute)

				return second.Load()
			}, 5*time.Second, 5*time.Millisecond)
			requireStatus(t, repo, h.ID(), repository.StatusCompleted)
		})
	}
}

func durationDef(t *testing.T, id string, d time.Duration) flow.EventDefinition {
	t.Helper()

	def, err := events.NewTimerEventDefinition(nil, nil, durExpr(t, id, d))
	require.NoError(t, err)

	return def
}

// twoTimersProc builds start → timer(d1) → lane(first) → timer(d2) → lane(second)
// → end.
func twoTimersProc(
	t *testing.T, key string, d1, d2 flow.EventDefinition,
	first, second *atomic.Bool,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	w1, err := events.NewIntermediateCatchEvent("w1", d1,
		foundation.WithID(key+"-w1"))
	require.NoError(t, err)

	w2, err := events.NewIntermediateCatchEvent("w2", d2,
		foundation.WithID(key+"-w2"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	l1, l2 := pinnedLane(t, key+"-l1", first), pinnedLane(t, key+"-l2", second)

	for _, e := range []flow.Element{start, w1, l1, w2, l2, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, w1)
	link(t, w1, l1)
	link(t, l1, w2)
	link(t, w2, l2)
	link(t, l2, end)

	return p
}

// A gateway whose timer is too near to be held stays in memory, but its message is
// held already. When the timer wins, the hold of the message goes with it.
func TestAPartlyHeldWaitWithdrawsItsHolds(t *testing.T) {
	var timedOut, canceled atomic.Bool

	p := ebgRaceProcess(t, "partly-held",
		dehydrationEpoch.Add(30*time.Minute), &timedOut, &canceled, false)

	th, _, clk, stop := bootDehydrationEngineWithBroker(t, "engine-ph",
		memrepo.New(), membroker.New(), p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return thresher.HeldSubscriptions(th) == 1
	}, 5*time.Second, 5*time.Millisecond)

	require.Eventually(t, func() bool {
		clk.Advance(10 * time.Minute)

		return h.State() == thresher.StateCompleted
	}, 5*time.Second, 5*time.Millisecond)
	require.True(t, timedOut.Load())
	require.Zero(t, thresher.HeldSubscriptions(th))
}

// slowLastSave holds the save that an instance makes as it leaves memory.
type slowLastSave struct {
	repository.Repository
	reached chan struct{}
	goOn    chan struct{}
	once    sync.Once
}

func (r *slowLastSave) Save(
	ctx context.Context, rec repository.InstanceRecord,
) error {
	if strings.Contains(string(rec.Payload), "TrackDehydrated") {
		r.once.Do(func() {
			close(r.reached)
			<-r.goOn
		})
	}

	return r.Repository.Save(ctx, rec)
}

// The state says Dehydrated before the last save is done. A deadline that passes
// between the two waits for the save: the record before it doesn't know that the
// instance has left memory (FIX-045 T-16).
func TestAWakeWaitsForTheLastSave(t *testing.T) {
	var hit atomic.Bool

	repo := &slowLastSave{
		Repository: memrepo.New(),
		reached:    make(chan struct{}), goOn: make(chan struct{}),
	}
	p := longTimerProc(t, "last-save",
		dehydrationEpoch.Add(2*time.Hour), &hit)

	th, fw, clk, stop := bootDehydrationEngine(t, "engine-ls", repo, p)
	defer stop()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	<-repo.reached
	require.Equal(t, thresher.StateDehydrated, h.State())

	clk.Advance(3 * time.Hour)
	require.Never(t, func() bool {
		return fw.saw(observability.KindInstanceState,
			observability.PhaseHydrated)
	}, 100*time.Millisecond, 10*time.Millisecond)

	close(repo.goOn)
	completeByTime(t, h, clk)
	require.True(t, hit.Load())

	// the wake reports itself after the instance runs, so the fact is awaited
	hydrated := func() int {
		return fw.count(observability.KindInstanceState,
			observability.PhaseHydrated)
	}
	require.Eventually(t, func() bool { return hydrated() > 0 },
		5*time.Second, 5*time.Millisecond)
	require.Equal(t, 1, hydrated())
}

// A boundary stays armed over the incident of its activity (ADR-036, §2.4), so
// the engine goes on holding it, also for a track that was restored.
func TestAnIncidentKeepsTheHoldsOfItsBoundaries(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	const key = "held-over-incident"

	gate := make(chan struct{})

	build := func(run func() error) *process.Process {
		p, err := process.New(key, foundation.WithID(key))
		require.NoError(t, err)

		start, err := events.NewStartEvent("start",
			foundation.WithID(key+"-start"))
		require.NoError(t, err)

		op, err := gooper.New(key+"-op",
			func(context.Context, service.DataReader, *data.ItemDefinition,
			) (*data.ItemDefinition, error) {
				return nil, run()
			})
		require.NoError(t, err)

		step, err := activities.NewServiceTask("step", op,
			activities.WithoutParams(), foundation.WithID(key+"-step"))
		require.NoError(t, err)

		bnd, err := events.NewBoundaryEvent("stop", step, sigDef(t, "stop"),
			true, foundation.WithID(key+"-stop"))
		require.NoError(t, err)

		end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
		require.NoError(t, err)

		for _, e := range []flow.Element{start, step, bnd, end} {
			require.NoError(t, p.Add(e))
		}

		link(t, start, step)
		link(t, step, end)
		link(t, bnd, end)

		return p
	}

	repo := memrepo.New()

	first := build(func() error { <-gate; return nil })
	th, _, stop := armedEngine(t, "engine-1", repo,
		clocktest.New(dehydrationEpoch), time.Minute, first)
	t.Cleanup(stop)
	t.Cleanup(func() { close(gate) })

	h, err := th.StartLatest(first.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return thresher.HeldSubscriptions(th) == 1
	}, 5*time.Second, 5*time.Millisecond)

	// the first engine is abandoned in the step
	th2, fw, stop2 := armedEngine(t, "engine-2", repo,
		clocktest.New(dehydrationEpoch.Add(time.Hour)), time.Minute,
		build(func() error { return errors.New("the step fails") }))
	t.Cleanup(stop2)

	h2, ok := th2.Instance(h.ID())
	require.True(t, ok)
	require.Eventually(t, func() bool {
		return h2.OpenIncidents() == 1 && thresher.LoopEnded(h2)
	}, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, 1, thresher.HeldSubscriptions(th2))

	require.NoError(t,
		th2.PropagateEvent(context.Background(), sigDef(t, "stop")))
	require.Eventually(t, func() bool {
		return fw.saw(observability.KindInstanceState,
			observability.PhaseHydrated)
	}, 5*time.Second, 5*time.Millisecond, "the signal wakes the instance")
}
