package activities

import (
	"context"
	"github.com/dr-dobermann/gobpm/pkg/observability"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// iterationEnv is an environment that tells whether the node runs for one iteration of an
// activity.
type iterationEnv interface{ ForIteration() bool }

// SelectOutgoing chooses the outgoing flows of an activity whose iterations are over
// (ADR-005, §2.13). It reads the data that re shows.
func (a *activity) SelectOutgoing(
	ctx context.Context,
	re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	if ctx == nil || re == nil {
		return nil, errs.New(
			errs.M("SelectOutgoing: neither ctx nor re may be nil"),
			errs.C(errorClass, errs.EmptyNotAllowed),
			errs.D(observability.AttrNodeID, a.ID()))
	}

	return a.selectOutgoing(ctx, re)
}

// selectOutgoing applies the BPMN activity-completion rule to the activity's
// outgoing flows (docs/bpmn-spec/semantics/token-flow.md, "Multiple outgoing
// sequence flows on an activity"): an unconditional flow always fires, a
// conditional flow fires when its condition is true, and the default flow
// fires only when no conditional flow fired. A single (or no) outgoing flow
// short-circuits unfiltered — the common case pays nothing. Selecting nothing
// (all flows conditional, all false, no default) is a classified error, as at
// an inclusive split (ADR-005, §2.13).
//
// One iteration of an activity chooses nothing: the activity does, once, when all of them
// are over and their results are published (SelectOutgoing).
func (a *activity) selectOutgoing(
	ctx context.Context,
	re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	if ie, ok := re.(iterationEnv); ok && ie.ForIteration() {
		return a.Outgoing(), nil
	}

	out := a.Outgoing()
	if len(out) <= 1 {
		return out, nil
	}

	selected := []*flow.SequenceFlow{}
	conditionalFired := false

	for _, of := range out {
		// The default is matched BY ID, not pointer: clone shares defaultFlow by
		// reference while an instance clones its node graph.
		if a.defaultFlow != nil && of.ID() == a.defaultFlow.ID() {
			continue // decided after the loop
		}

		cond := of.Condition()
		if cond == nil {
			selected = append(selected, of) // unconditional → always fires

			continue
		}

		ok, err := a.checkCondition(ctx, re, cond, of)
		if err != nil {
			return nil, err
		}

		if ok {
			selected = append(selected, of)
			conditionalFired = true
		}
	}

	if a.defaultFlow != nil && !conditionalFired {
		selected = append(selected, a.defaultFlow)
	}

	if len(selected) == 0 {
		return nil, errs.New(
			errs.M("no outgoing flow selected: all conditions false and "+
				"no default flow"),
			errs.C(errorClass, errs.InvalidState),
			errs.D(observability.AttrNodeID, a.ID()),
			errs.D(observability.AttrNodeName, a.Name()))
	}

	return selected, nil
}

// checkCondition evaluates a sequence flow's boolean condition through the
// engine's ExpressionEngine (reached via the RuntimeEnvironment) — the
// gateways.checkCondition idiom mirrored at the activity. A non-bool
// condition and a failed evaluation are classified errors naming the activity
// and the flow.
func (a *activity) checkCondition(
	ctx context.Context,
	re renv.RuntimeEnvironment,
	cond data.FormalExpression,
	of *flow.SequenceFlow,
) (bool, error) {
	if cond.ResultType() != resultTypeBool {
		return false, errs.New(
			errs.M("invalid condition expression type"),
			errs.C(errorClass, errs.TypeCastingError),
			errs.D(observability.AttrFlowID, of.ID()),
			errs.D(observability.AttrNodeID, a.ID()))
	}

	res, err := re.ExpressionEngine().Evaluate(ctx, cond, re)
	if err != nil {
		return false, errs.New(
			errs.M("flow condition evaluation failed"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrFlowID, of.ID()),
			errs.D(observability.AttrNodeID, a.ID()),
			errs.E(err))
	}

	// A non-boolean condition is a modeling error, and data.As names both the
	// held and the wanted type instead of panicking (ADR-034, §5).
	val, err := data.As[bool](ctx, res)
	if err != nil {
		return false, errs.New(
			errs.M("flow condition is not boolean"),
			errs.C(errorClass, errs.TypeCastingError),
			errs.D(observability.AttrFlowID, of.ID()),
			errs.D(observability.AttrNodeID, a.ID()),
			errs.E(err))
	}

	return val, nil
}
