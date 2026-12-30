package thresher

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
)

// TestAwaitOpVerdictHonoursTheCallerContext: a request that rode a rebuild is
// answered by the fresh loop, but the caller's context bounds the wait — an
// operator must not block forever on a loop that died before it could answer.
func TestAwaitOpVerdictHonoursTheCallerContext(t *testing.T) {
	t.Run("the loop's verdict wins", func(t *testing.T) {
		resp := make(chan error, 1)
		resp <- errors.New("no such incident")

		require.ErrorContains(t,
			awaitOpVerdict(context.Background(), resp), "no such incident")
	})

	t.Run("a cancelled caller is released", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		require.ErrorIs(t, awaitOpVerdict(ctx, make(chan error)),
			context.Canceled, "the wait is bounded by the caller's context")
	})
}

// TestRebuildForOpReportsAFailedClaim: the latch is held and the engine goes
// away, so the request can never take it. It must report that rather than
// rebuilding beside the in-flight wake — two live loops over one instance is
// the defect FIX-037 §1.3 closed.
func TestRebuildForOpReportsAFailedClaim(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-op-claim-fail")

	proc := noneStartProcess(t, "p-op-claim-fail")
	_, err := th.RegisterProcess(proc)
	require.NoError(t, err)

	h, err := th.StartLatest(proc.ID())
	require.NoError(t, err)

	_, claimed := th.claimWake(h.ID())
	require.True(t, claimed, "a wake is in flight for this instance")

	stop() // the engine goes away while the latch is held

	resp := make(chan error, 1)

	err = th.rebuildForOp(context.Background(), h, "cancel", claimToCancel, resp,
		instance.WithPendingCancel(resp))
	require.Error(t, err, "an unclaimable latch is reported, not ignored")
}

// TestRebuildForOpReportsAFailedRebuild: the checkpoint that the instance is to be
// rebuilt from is broken. The failure must name the operation and the instance — an
// operator whose request never reached a loop has to be told.
//
// The absent record is pinned: the instance waits for its operator without a loop, and
// only then is its record taken away.
func TestRebuildForOpReportsAFailedRebuild(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-op-rebuild-fail")
	defer stop()

	h := parkedOnIncident(t, th, "p-op-rebuild-fail")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	rec, _, err := th.cfg.Repository().Load(ctx, h.ID())
	require.NoError(t, err)

	rec.Payload = []byte("{not json")
	require.NoError(t, th.cfg.Repository().Save(ctx, rec))

	resp := make(chan error, 1)

	err = th.rebuildForOp(ctx, h, "cancel", claimToCancel, resp,
		instance.WithPendingCancel(resp))
	require.Error(t, err)
	require.ErrorContains(t, err, "cancel: the parked instance")
	require.ErrorContains(t, err, h.ID())

	// the latch is released even on the failing path, so the instance is not
	// left permanently unwakeable.
	_, claimed := th.claimWake(h.ID())
	require.True(t, claimed, "a failed request releases the wake latch")

	th.releaseWake(h.ID())
}

// parkedOnIncident starts an instance whose only step fails, and waits until its
// loop has ended.
func parkedOnIncident(
	t *testing.T, th *Thresher, key string,
) *InstanceHandle {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key)
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	op, err := gooper.New(key+"-op",
		func(context.Context, service.DataReader, *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			return nil, errors.New("the step fails")
		})
	require.NoError(t, err)

	step, err := activities.NewServiceTask("step", op,
		activities.WithoutParams())
	require.NoError(t, err)

	require.NoError(t, p.Add(start))
	require.NoError(t, p.Add(step))
	_, err = flow.Link(start, step)
	require.NoError(t, err)

	_, err = th.RegisterProcess(p)
	require.NoError(t, err)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return h.OpenIncidents() == 1 && loopEnded(h.current())
	}, 5*time.Second, 5*time.Millisecond)

	return h
}

// An instance parked on an incident says Active, but there is no loop to fire a
// boundary whose deadline has passed.
func TestADeadlineIsNotTakenWithoutALoop(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-no-loop")
	defer stop()

	h := parkedOnIncident(t, th, "p-no-loop")
	require.Equal(t, StateActive, h.State())

	taken, err := th.deliverResident(h.current(), &instance.PendingTrigger{
		TrackID: "t", EDef: wakeSignalDef(t, "s"), Boundary: true,
	})
	require.NoError(t, err)
	require.False(t, taken)

	require.True(t, th.awaitParked(h.ID()), "it may be rebuilt")
}

func TestAFinishedInstanceIsNotWoken(t *testing.T) {
	th, stop := armedWakeEngine(t, "engine-finished")
	defer stop()

	proc := noneStartProcess(t, "p-finished")
	_, err := th.RegisterProcess(proc)
	require.NoError(t, err)

	h, err := th.StartLatest(proc.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return loopEnded(h.current()) },
		5*time.Second, 5*time.Millisecond)

	require.False(t, th.awaitParked(h.ID()))

	// a message is offered to the loop whatever track it is for
	late := events.MustMessageEventDefinition(bpmncommon.MustMessage("late",
		data.MustItemDefinition(values.NewVariable(""))), nil)
	require.Equal(t, finishedAlready, refusedFor(th.wakeInstance(h.ID(),
		&instance.PendingTrigger{TrackID: "t", EDef: late})),
		"there is nothing left to wake, and whoever has the trigger is told")
	require.Equal(t, StateCompleted, h.State())
}

func TestRouteErr(t *testing.T) {
	var ae *errs.ApplicationError

	err := routeErr("Cancel", "i-1", errResident)
	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.OperationFailed))
	require.ErrorContains(t, err, "i-1")

	other := errors.New("other")
	require.Equal(t, other, routeErr("Cancel", "i-1", other))
}
