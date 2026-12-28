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
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// A step that failed and is retried is one step for the scope around it, and what
// interrupts the retry closes its incident (ADR-036, §2.4).

// retried is a human task in a Sub-Process, with a boundary that leads to a lane. The
// own step of the task ends as fate says.
type retried struct {
	p           *process.Process
	lane, after atomic.Int32
	open        chan struct{} // lets the lane go on
}

func refusedDef(t *testing.T) flow.EventDefinition {
	t.Helper()

	bpErr, err := bpmncommon.NewError("refused", "refused", nil)
	require.NoError(t, err)

	def, err := events.NewErrorEventDefinition(bpErr)
	require.NoError(t, err)

	return def
}

func retriedProcess(
	t *testing.T, def flow.EventDefinition, overBody bool, fate func() error,
) *retried {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	r := &retried{open: make(chan struct{})}

	p, err := process.New("retried", foundation.WithID("retried"))
	require.NoError(t, err)

	r.p = p

	sp, err := activities.NewSubProcess("body", foundation.WithID("body"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("start"))
	require.NoError(t, err)

	inStart, err := events.NewStartEvent("in-start", foundation.WithID("in-start"))
	require.NoError(t, err)

	end := func(id string) flow.Element {
		e, err := events.NewEndEvent(id, foundation.WithID(id))
		require.NoError(t, err)

		return e
	}

	step := humanNode(t, "step").(*activities.UserTask)
	lane := countingTask(t, "lane", &r.lane, func() error {
		<-r.open

		return nil
	})
	after := countingTask(t, "after", &r.after, nil)

	var (
		host flow.ActivityNode = step
		home                   = sp.Add
	)

	if overBody {
		host, home = sp, p.Add
	}

	bnd, err := events.NewBoundaryEvent("bnd", host, def, true,
		foundation.WithID("bnd"))
	require.NoError(t, err)

	inEnd, never := end("in-end"), end("never")
	laneEnd, pEnd := end("lane-end"), end("end")

	for _, e := range []flow.Element{start, sp, after, pEnd} {
		require.NoError(t, p.Add(e))
	}

	for _, e := range []flow.Element{inStart, step, inEnd, never} {
		require.NoError(t, sp.Add(e))
	}

	for _, e := range []flow.Element{bnd, lane, laneEnd} {
		require.NoError(t, home(e))
	}

	link(t, start, sp)
	link(t, sp, after)
	link(t, after, pEnd)
	link(t, inStart, step)
	link(t, bnd, lane)
	link(t, lane, laneEnd)

	_, err = flow.Link(step, inEnd.(flow.SequenceTarget), flow.WithCondition(
		yes(func(context.Context) error { return fate() })))
	require.NoError(t, err)

	// the conditions of a step with one outgoing flow aren't evaluated.
	_, err = flow.Link(step, never.(flow.SequenceTarget), flow.WithCondition(
		goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
			func(context.Context, data.Source) (data.Value, error) {
				return values.NewVariable(false), nil
			})))
	require.NoError(t, err)

	return r
}

// failsThen fails the first time, and then as next says.
func failsThen(next error) func() error {
	var n atomic.Int32

	return func() error {
		if n.Add(1) == 1 {
			return errors.New("the step fails")
		}

		return next
	}
}

// retriedOnce runs r up to the second attempt of its step, which waits for an answer.
func retriedOnce(
	t *testing.T, r *retried, repo repository.Repository, clk *clocktest.Clock,
) (*thresher.Thresher, *thresher.InstanceHandle, *annCollector, context.CancelFunc) {
	t.Helper()

	dist := &annCollector{}
	th, stop := waitEngine(t, "retried", repo, clk, membroker.New(), dist, r.p)

	h, err := th.StartLatest(r.p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return dist.count() == 1 },
		5*time.Second, time.Millisecond)

	first := dist.taskIDs()[0]
	answerTask(t, th, first, "A")
	require.Eventually(t, func() bool { return h.OpenIncidents() == 1 },
		5*time.Second, time.Millisecond)
	require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))
	require.Eventually(t, func() bool { return lastTask(dist) != first },
		5*time.Second, time.Millisecond)

	return th, h, dist, stop
}

func lastTask(dist *annCollector) string {
	ids := dist.taskIDs()

	return ids[len(ids)-1]
}

// FIX-052 T-1.
func TestWhatInterruptsARetryClosesItsIncident(t *testing.T) {
	for name, tc := range map[string]struct {
		def      func(t *testing.T) flow.EventDefinition
		overBody bool
		byError  bool
	}{
		"an error, at the step":        {def: refusedDef, byError: true},
		"an error, at the Sub-Process": {def: refusedDef, byError: true, overBody: true},
		"a signal, at the step": {def: func(t *testing.T) flow.EventDefinition {
			return sigDef(t, "stop")
		}},
		"a signal, at the Sub-Process": {def: func(t *testing.T) flow.EventDefinition {
			return sigDef(t, "stop")
		}, overBody: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := retriedProcess(t, tc.def(t), tc.overBody,
				failsThen(&events.BpmnError{Code: "refused"}))
			th, h, dist, _ := retriedOnce(t, r, memrepo.New(), clocktest.New(dehydrationEpoch))

			if tc.byError {
				answerTask(t, th, lastTask(dist), "B")
			} else {
				require.NoError(t, th.PropagateEvent(context.Background(),
					sigDef(t, "stop")))
			}

			laneRuns(t, &r.lane, 1)
			require.Zero(t, r.after.Load(),
				"the Sub-Process isn't over while the lane runs")
			require.Zero(t, h.OpenIncidents())
			require.Equal(t, "overtaken", h.Incidents()[0].State)

			close(r.open)
			completes(t, h)

			want := int32(1)
			if tc.overBody {
				want = 0 // the lane leaves the Sub-Process for good.
			}

			require.Equal(t, want, r.after.Load())
		})
	}
}

// FIX-052 T-2: an engine restarts while the retry waits for its answer.
func TestARetryThatWaitsSurvivesARestart(t *testing.T) {
	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	link := &storeLink{Repository: repo}
	r := retriedProcess(t, sigDef(t, "stop"), false, failsThen(nil))
	_, h, dist, stop := retriedOnce(t, r, link, clk)

	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok &&
			strings.Contains(string(rec.Payload), lastTask(dist))
	}, 5*time.Second, time.Millisecond, "the wait of the retry is recorded")
	crash(link, stop)
	clk.Advance(2 * time.Minute)

	again := &annCollector{}
	r2 := retriedProcess(t, sigDef(t, "stop"), false, func() error { return nil })
	th2, _ := waitEngine(t, "retried-2", repo, clk, membroker.New(), again, r2.p)

	require.Eventually(t, func() bool { return again.count() == 1 },
		5*time.Second, time.Millisecond)
	require.Equal(t, lastTask(dist), lastTask(again))
	answerTask(t, th2, lastTask(again), "B")

	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok && rec.Status == repository.StatusCompleted
	}, 5*time.Second, 5*time.Millisecond)
	require.EqualValues(t, 1, r2.after.Load())
}

// FIX-052 T-3: a step without an outgoing flow ends its token. Its retry succeeds without a move.
func TestARetryOfALastStepClosesItsIncident(t *testing.T) {
	var (
		runs   atomic.Int32
		broken atomic.Bool
	)

	broken.Store(true)

	last := countingTask(t, "last", &runs, func() error {
		if broken.Load() {
			return errors.New("the step fails")
		}

		return nil
	})

	p, err := process.New("last-step", foundation.WithID("last-step"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("start"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, last} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, last)

	th, _ := waitEngine(t, "last-step", memrepo.New(), clocktest.New(dehydrationEpoch),
		membroker.New(), &annCollector{}, p)
	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return h.OpenIncidents() == 1 },
		5*time.Second, time.Millisecond)

	broken.Store(false)
	require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))
	completes(t, h)
	require.Equal(t, "resolved", h.Incidents()[0].State)
}

// FIX-052 T-5: the retry fails too, and the next one succeeds.
func TestASecondRetryCompletesTheSubProcess(t *testing.T) {
	var tries atomic.Int32

	r := retriedProcess(t, sigDef(t, "stop"), false, func() error {
		if tries.Add(1) < 3 {
			return errors.New("the step fails")
		}

		return nil
	})
	th, h, dist, _ := retriedOnce(t, r, memrepo.New(), clocktest.New(dehydrationEpoch))

	second := lastTask(dist)
	answerTask(t, th, second, "B")
	require.Eventually(t, func() bool {
		ii := h.Incidents()

		return len(ii) == 1 && ii[0].Attempts == 2
	}, 5*time.Second, time.Millisecond)

	require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))
	require.Eventually(t, func() bool { return lastTask(dist) != second },
		5*time.Second, time.Millisecond)
	answerTask(t, th, lastTask(dist), "C")

	completes(t, h)
	require.EqualValues(t, 1, r.after.Load())
	require.Equal(t, "resolved", h.Incidents()[0].State)
}

// FIX-052 T-6: a retry that is canceled with its instance hasn't succeeded.
func TestACanceledRetryDoesNotResolveItsIncident(t *testing.T) {
	r := retriedProcess(t, sigDef(t, "stop"), false, failsThen(nil))
	_, h, _, _ := retriedOnce(t, r, memrepo.New(), clocktest.New(dehydrationEpoch))

	st, err := h.Cancel(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateTerminated, st)
	require.NotEqual(t, "resolved", h.Incidents()[0].State)
}

// FIX-052 T-7: an operator retries twice before the first retry has ended, and both
// fail. One incident keeps the Sub-Process open once.
func TestTwoRetriesAtOnceKeepOnePin(t *testing.T) {
	var tries atomic.Int32

	r := retriedProcess(t, sigDef(t, "stop"), false, func() error {
		if tries.Add(1) < 4 {
			return errors.New("the step fails")
		}

		return nil
	})
	th, h, dist, _ := retriedOnce(t, r, memrepo.New(), clocktest.New(dehydrationEpoch))

	retry := func() string {
		before := lastTask(dist)

		require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))
		require.Eventually(t, func() bool { return lastTask(dist) != before },
			5*time.Second, time.Millisecond)

		return lastTask(dist)
	}

	for i, task := range []string{lastTask(dist), retry()} {
		answerTask(t, th, task, "B")
		require.Eventually(t, func() bool {
			return h.Incidents()[0].Attempts == i+2
		}, 5*time.Second, time.Millisecond)
	}

	answerTask(t, th, retry(), "C")
	completes(t, h)
	require.EqualValues(t, 1, r.after.Load())
}

func completes(t *testing.T, h *thresher.InstanceHandle) {
	t.Helper()

	st, err := h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
}

// yes is a condition that calls do first.
func yes(do func(ctx context.Context) error) data.FormalExpression {
	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
		func(ctx context.Context, _ data.Source) (data.Value, error) {
			if err := do(ctx); err != nil {
				return nil, err
			}

			return values.NewVariable(true), nil
		})
}
