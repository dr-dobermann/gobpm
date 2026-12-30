package thresher_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/tasks/localdispatcher"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// What a host sees of an instance in which only tokens at joins are left (ADR-005,
// §2.4.1; FIX-092).

// stalledFacts passes the reports of a standstill on.
type stalledFacts struct {
	ch    chan observability.Fact
	phase observability.Phase
}

func watchStalled(t *testing.T, th *thresher.Thresher) *stalledFacts {
	t.Helper()

	return watchScope(t, th, observability.PhaseStalled)
}

// watchScope passes on the facts of one phase of a scope.
func watchScope(
	t *testing.T, th *thresher.Thresher, phase observability.Phase,
) *stalledFacts {
	t.Helper()

	s := &stalledFacts{ch: make(chan observability.Fact, 8), phase: phase}
	t.Cleanup(th.Observe(s).Cancel)

	return s
}

func (s *stalledFacts) OnFact(f observability.Fact) {
	if f.Kind == observability.KindScope && f.Phase == s.phase {
		s.ch <- f
	}
}

func (s *stalledFacts) next(t *testing.T) observability.Fact {
	t.Helper()

	select {
	case f := <-s.ch:
		return f
	case <-time.After(3 * time.Second):
		t.Fatal("no standstill is reported")
	}

	return observability.Fact{}
}

// lockedBuffer is a log that is read while the engine writes it.
type lockedBuffer struct {
	b bytes.Buffer
	m sync.Mutex
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.m.Lock()
	defer l.m.Unlock()

	return l.b.Write(p)
}

func (l *lockedBuffer) linesWith(s string) []string {
	l.m.Lock()
	defer l.m.Unlock()

	var found []string

	for line := range strings.Lines(l.b.String()) {
		if strings.Contains(line, s) {
			found = append(found, line)
		}
	}

	return found
}

// stuck is a process in which one branch waits at a Parallel join, and the other one goes to
// an End Event. The nodes beside get a branch each.
func stuck(t *testing.T, key string, beside ...flow.Element) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p := amountProcess(t, key, 500)
	stuckIn(t, p, key+"-join", beside...)

	return p
}

// stuckIn fills a Process or a Sub-Process in the way of stuck.
func stuckIn(
	t *testing.T, p interface{ Add(flow.Element) error }, joinID string,
	beside ...flow.Element,
) {
	t.Helper()

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)
	split, err := gateways.NewParallelGateway()
	require.NoError(t, err)
	join, err := gateways.NewParallelGateway(foundation.WithID(joinID))
	require.NoError(t, err)
	xor, err := gateways.NewExclusiveGateway()
	require.NoError(t, err)
	end, err := events.NewEndEvent("end")
	require.NoError(t, err)
	away, err := events.NewEndEvent("away")
	require.NoError(t, err)

	for _, e := range append([]flow.Element{start, split, join, xor, end, away}, beside...) {
		require.NoError(t, p.Add(e))
	}

	link(t, start, split)
	link(t, split, join)
	link(t, split, xor)
	link(t, join, end)

	_, err = flow.Link(xor, join,
		flow.WithCondition(amountCond(t, func(a int) bool { return a > 1000 })))
	require.NoError(t, err)

	other, err := flow.Link(xor, away)
	require.NoError(t, err)
	require.NoError(t, xor.UpdateDefaultFlow(other))

	for _, n := range beside {
		link(t, split, n)
		link(t, n, away)
	}
}

// FIX-092 T-11: a User Task beside the waiting token doesn't take the instance out of
// memory, because no trigger would wake it for the join.
func TestAnInstanceWithATokenAtAJoinStaysInMemory(t *testing.T) {
	p := stuck(t, "still-task", humanNode(t, "still-human"))
	dist := &annCollector{}
	th := forkEngine(t, "engine-still", memrepo.New(), clocktest.New(dehydrationEpoch),
		dist, localdispatcher.New(nil, 0), p)
	stalled := watchStalled(t, th)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return dist.count() == 1 && len(h.Tokens()) == 2 },
		3*time.Second, time.Millisecond)
	require.Never(t, func() bool {
		return thresher.LoopEnded(h) || h.State() != thresher.StateActive
	}, 50*time.Millisecond, 5*time.Millisecond)
	require.Empty(t, stalled.ch)

	completeTask(t, th, dist.taskIDs()[0])
	stalled.next(t)
	require.Equal(t, thresher.StateActive, h.State())
	require.False(t, thresher.LoopEnded(h))
}

// FIX-092 T-12: a called instance stands still, and its caller waits. The cancel of the
// caller ends both.
func TestACallerOfAnInstanceThatStandsStill(t *testing.T) {
	callee := stuck(t, "still-callee")

	caller, err := process.New("still-caller", foundation.WithID("still-caller"))
	require.NoError(t, err)
	call, err := activities.NewCallActivity("invoke", callee.ID())
	require.NoError(t, err)
	fillChain(t, caller, call)

	th, cancel := runEngine(t, callee)
	t.Cleanup(cancel)
	_, err = th.RegisterProcess(caller)
	require.NoError(t, err)

	stalled := watchStalled(t, th)
	h, err := th.StartLatest(caller.ID())
	require.NoError(t, err)

	child, found := th.Instance(stalled.next(t).Details[observability.AttrInstanceID])
	require.True(t, found)
	require.Equal(t, h.ID(), child.ParentID())
	require.Equal(t, thresher.StateActive, child.State())
	require.Equal(t, thresher.StateActive, h.State())

	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()

	st, err := h.Cancel(ctx)
	require.NoError(t, err)
	require.Equal(t, thresher.StateTerminated, st)

	st, err = child.WaitCompletion(ctx)
	require.NoError(t, err)
	require.Equal(t, thresher.StateTerminated, st)
	require.Empty(t, child.Tokens())
	require.Empty(t, stalled.ch)
}

// deadlockEngine is an engine that ends an instance in a deadlock.
func deadlockEngine(
	t *testing.T, log *lockedBuffer, pp ...*process.Process,
) *thresher.Thresher {
	t.Helper()

	th, err := thresher.New("deadlocks", thresher.WithoutBanner(),
		thresher.WithoutStartupConfig(),
		thresher.WithLogger(slog.New(slog.NewTextHandler(log, nil))),
		thresher.WithDeadlockPolicy(thresher.DeadlockTerminate))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, th.Run(ctx))

	for _, p := range pp {
		_, err = th.RegisterProcess(p)
		require.NoError(t, err)
	}

	return th
}

// FIX-092 T-16: the host learns of the deadlock by the end of the instance.
func TestADeadlockEndsTheInstance(t *testing.T) {
	var log lockedBuffer

	p := stuck(t, "dead")
	th := deadlockEngine(t, &log, p)
	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()

	st, err := h.WaitCompletion(ctx)
	require.Equal(t, thresher.StateTerminated, st)
	require.ErrorContains(t, err, `instance is in a deadlock: join "dead-join" in scope "`)
	require.ErrorContains(t, err, "has no token of the flow")
	require.Empty(t, h.Tokens())

	lines := log.linesWith("Deadlocked")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "level=WARN")
}

// FIX-092 T-19: a called instance in a deadlock is a failed call for its caller.
func TestACallerOfAnInstanceInADeadlock(t *testing.T) {
	for name, guarded := range map[string]bool{"alone": false, "with an Error boundary": true} {
		t.Run(name, func(t *testing.T) {
			var (
				log lockedBuffer
				saw atomic.Int64
			)

			callee := stuck(t, "dead-callee")
			caller, err := process.New("dead-caller", foundation.WithID("dead-caller"))
			require.NoError(t, err)

			if guarded {
				caller = callerWithBoundary(t, callee.ID(), "E1", &saw)
			} else {
				call, err := activities.NewCallActivity("invoke", callee.ID())
				require.NoError(t, err)
				fillChain(t, caller, call)
			}

			h, err := deadlockEngine(t, &log, callee, caller).StartLatest(caller.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool { return len(h.Incidents()) == 1 },
				3*time.Second, time.Millisecond)
			require.Contains(t, h.Incidents()[0].Cause, "instance is in a deadlock")
			require.Equal(t, thresher.StateActive, h.State())
			require.Zero(t, saw.Load(), "a deadlock is no BPMN error")
			require.Len(t, log.linesWith("Deadlocked"), 1, "the caller isn't in one")
		})
	}
}

// FIX-092 T-21: an unknown policy is refused.
func TestAnUnknownDeadlockPolicy(t *testing.T) {
	_, err := thresher.New("unknown", thresher.WithDeadlockPolicy(7))
	require.ErrorContains(t, err, "WithDeadlockPolicy: unknown policy p: 7")

	_, err = thresher.New("known", thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
		thresher.WithDeadlockPolicy(thresher.DeadlockWait))
	require.NoError(t, err)
}

// FIX-092 T-18: a timer at the boundary holds the deadlock back until it has fired its last
// time. It doesn't interrupt, so the Sub-Process still stands still behind it.
func TestADeadlockAfterTheLastTimer(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	sub, err := activities.NewSubProcess("body", foundation.WithID("body"))
	require.NoError(t, err)
	stuckIn(t, sub, "timer-join")

	p := amountProcess(t, "dead-timer", 500)
	fillChain(t, p, sub)

	def, err := events.NewTimerEventDefinition(
		timeExpr(t, dehydrationEpoch.Add(time.Hour)), nil, nil)
	require.NoError(t, err)
	be, err := events.NewBoundaryEvent("late", sub, def, false)
	require.NoError(t, err)
	late, err := events.NewEndEvent("late-end")
	require.NoError(t, err)
	require.NoError(t, p.Add(be))
	require.NoError(t, p.Add(late))
	link(t, be, late)

	clk := clocktest.New(dehydrationEpoch)
	th := forkEngine(t, "engine-dead-timer", nil, clk, &annCollector{},
		localdispatcher.New(nil, 0), p)
	stalled, dead := watchStalled(t, th), watchScope(t, th, observability.PhaseDeadlocked)
	_, err = th.StartLatest(p.ID())
	require.NoError(t, err)

	stalled.next(t)
	require.Never(t, func() bool { return len(dead.ch) > 0 },
		50*time.Millisecond, 5*time.Millisecond)

	clk.Advance(2 * time.Hour)
	dead.next(t)
}

// FIX-092 T-18: the same for the timer of an Event Sub-Process, once and repeated: the
// deadlock is there when the timer has fired its last time.
func TestADeadlockAfterTheLastTimerOfAHandler(t *testing.T) {
	for name, fires := range map[string]int{"once": 1, "twice": 2} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			key := "dead-handler-" + name
			def := durationDef(t, "in-an-hour", time.Hour)

			if fires > 1 {
				var err error
				def, err = events.NewTimerEventDefinition(
					nil, intExpr(t, fires), durExpr(t, "every-hour", time.Hour))
				require.NoError(t, err)
			}

			var handled atomic.Int32

			esp, err := activities.NewSubProcess("handler", activities.WithTriggeredByEvent())
			require.NoError(t, err)
			on, err := events.NewStartEvent("on", events.WithNonInterrupting(),
				events.WithTimerTrigger(def.(*events.TimerEventDefinition)))
			require.NoError(t, err)
			act := countingTask(t, "act", &handled, nil)
			done, err := events.NewEndEvent("done")
			require.NoError(t, err)

			for _, e := range []flow.Element{on, act, done} {
				require.NoError(t, esp.Add(e))
			}

			link(t, on, act)
			link(t, act, done)

			p := stuck(t, key)
			require.NoError(t, p.Add(esp))

			clk := clocktest.New(dehydrationEpoch)
			th := forkEngine(t, "engine-"+key, nil, clk, &annCollector{},
				localdispatcher.New(nil, 0), p)
			stalled := watchStalled(t, th)
			dead := watchScope(t, th, observability.PhaseDeadlocked)
			_, err = th.StartLatest(p.ID())
			require.NoError(t, err)

			for range fires {
				stalled.next(t)
				require.Never(t, func() bool { return len(dead.ch) > 0 },
					50*time.Millisecond, 5*time.Millisecond)
				clk.Advance(time.Hour + time.Minute)
			}

			dead.next(t)
			require.EqualValues(t, fires, handled.Load())
		})
	}
}
