package thresher_test

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// remindedHosts are the activities that wait out of memory, each with what ends its wait.
func remindedHosts(t *testing.T) map[string]claimCase {
	t.Helper()

	recv := func(t *testing.T) flow.ActivityNode {
		t.Helper()

		r, err := activities.NewReceiveTask("recv", bpmncommon.MustMessage("cl-msg",
			data.MustItemDefinition(values.NewVariable(""), foundation.WithID("rm-in"))),
			activities.WithoutParams(), foundation.WithID("rm-recv"))
		require.NoError(t, err)

		return r
	}

	human := func(t *testing.T) flow.ActivityNode {
		return humanNode(t, "rm-task").(flow.ActivityNode)
	}

	reminded := func(host func(*testing.T) flow.ActivityNode) func(
		*testing.T, *atomic.Int32) *process.Process {
		return func(t *testing.T, lane *atomic.Int32) *process.Process {
			require.NoError(t, data.CreateDefaultStates())

			return guarded(t, "rm", host(t),
				timerAt(t, dehydrationEpoch.Add(time.Hour)), false, lane, nil)
		}
	}

	return map[string]claimCase{
		"receive task": {build: reminded(recv), raise: claimCases()["message"].raise},
		"user task":    {build: reminded(human), raise: claimCases()["task"].raise},
	}
}

// FIX-081 T-1: a reminder has fired, and then the activity gets what it waits for. The
// reminder isn't armed again.
func TestAFiredReminderIsOver(t *testing.T) {
	for name, c := range remindedHosts(t) {
		t.Run(name, func(t *testing.T) {
			b := c.bed(t)

			b.clk.Advance(2 * time.Hour)
			running(t, b.lane, 1)
			settledOut(t, b.h)

			require.NoError(t, b.raised(t, c))
			completes(t, b.h)
			require.EqualValues(t, 1, b.lane.Load())
			require.Zero(t, thresher.HeldWaits(b.th))
		})
	}
}

// FIX-081 T-2: a task that repeats has a deadline for all its passes. The end of one pass
// doesn't begin it anew.
func TestAPassKeepsTheDeadline(t *testing.T) {
	c := claimCase{build: func(t *testing.T, lane *atomic.Int32) *process.Process {
		require.NoError(t, data.CreateDefaultStates())

		mi, err := activities.NewMultiInstance(activities.WithSequential(),
			activities.WithCardinality(intExpr(t, 3)))
		require.NoError(t, err)

		ut, err := activities.NewUserTask("ask", activities.WithLoop(mi),
			activities.WithCandidateUsers("operator"),
			activities.WithOutput("result", "string", true),
			activities.WithoutParams(), foundation.WithID("pd-ask"))
		require.NoError(t, err)

		return guarded(t, "pd", ut, durationDef(t, "pd-day", 24*time.Hour),
			true, lane, nil)
	}}
	b := c.bed(t)

	b.clk.Advance(23 * time.Hour)
	require.NoError(t, claimCases()["task"].raise(t, b))
	require.Eventually(t, func() bool { return len(b.dist.taskIDs()) > 1 },
		5*time.Second, time.Millisecond, "the second pass")
	settledOut(t, b.h)
	require.Zero(t, b.lane.Load())

	b.clk.Advance(2 * time.Hour)
	running(t, b.lane, 1)
	completes(t, b.h)
}
