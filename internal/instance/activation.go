package instance

import (
	"context"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// guardEval returns an exec.GuardEval that evaluates a Complex gateway's data guard
// (ADR-005, §2.11) against the data visible at the scope of the join. The activation
// decision happens at a point with no per-node execution frame (a track's Activate
// before it executes, or the loop's death-recheck), so the guard reads a fresh frame
// opened there: it sees what the condition of an outgoing flow of the gateway sees.
// The count and gate identities never reach this expression; only process data does,
// so there is no name collision.
func (inst *Instance) guardEval(
	ctx context.Context, at scope.DataPath,
) exec.GuardEval {
	return func(cond data.FormalExpression) (bool, error) {
		f, err := inst.sc.openFrameAt("complex-guard", "complex-guard", at)
		if err != nil {
			return false,
				errs.New(
					errs.M("couldn't build the complex gateway guard frame"),
					errs.C(errorClass, errs.OperationFailed),
					errs.E(err))
		}

		res, err := inst.ExpressionEngine().Evaluate(ctx, cond, newExecEnv(inst, f, nil))
		if err != nil {
			return false,
				errs.New(
					errs.M("complex gateway guard evaluation failed"),
					errs.C(errorClass, errs.OperationFailed),
					errs.E(err))
		}

		v, ok := res.Get(ctx).(bool)
		if !ok {
			return false,
				errs.New(
					errs.M("complex gateway guard is not boolean"),
					errs.C(errorClass, errs.TypeCastingError))
		}

		return v, nil
	}
}

// announceCreated emits the instance's Created transition (ADR-013, §2.6). New
// sets the state directly rather than through setState, so this is the one place
// Created is observable. No local handle observer can exist yet (the handle
// reaches the host only after StartProcess), so it reaches the engine sink +
// echo.
func (inst *Instance) announceCreated() {
	inst.report(observability.Fact{
		Kind:  observability.KindInstanceState,
		Phase: observability.PhaseCreated,
	})
}

// fail records err as the instance's fatal error and cancels it, driving the loop's
// termination (the parked tracks unblock via ctx.Done). Called only from the loop
// goroutine (recheckJoin), so it stays the single writer of lastErr.
func (inst *Instance) fail(err error) {
	// The whole instance is faulting — an actionable failure that affected
	// engine state (ADR-022, §2.4 canonical Error). This is the single fault
	// boundary; every fault path routes here (ADR-022, §2.3). The operator-log
	// record is now the producer's echo of this InstanceState/Failed event (it
	// echoes at Error and carries the same instance_id + error), not a separate
	// Logger().Error call — one producer, two channels (ADR-013, §2.7). Failed
	// is phase-only: the State enum is untouched, so State()/WaitCompletion
	// still report Terminated.
	inst.report(observability.Fact{
		Kind:    observability.KindInstanceState,
		Phase:   observability.PhaseFailed,
		Details: map[string]string{observability.AttrError: err.Error()},
	})

	inst.lastErr.Store(&err)

	if inst.cancel != nil {
		inst.cancel()
	}
}
