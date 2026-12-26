package gateways

import (
	"context"
	"errors"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"reflect"
	"strconv"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// GDirection represents gateway direction.
type GDirection string

// Sequence Flow Considerations
//
// This sub clause applies to all Gateways. Additional Sequence Flow Connection
// rules are specified for each type of Gateway in the sub clauses below.
//
//	A Gateway MAY be a target for a Sequence Flow. It can have zero (0),
//	one (1), or more incoming Sequence Flows.
//	If the Gateway does not have an incoming Sequence Flow, and there is no
//	Start Event for the Process, then the Gateway’s divergence behavior,
//	depending on the type of Gateway (see below), SHALL be performed when
//	the Process is instantiated.
//	NOTE: This rule isn't supported by goBpm and it's prohibited to have an
//	gateways without incoming sequence flow.
//
//	A Gateway MAY be a source of a Sequence Flow; it can have zero, one, or
//	more outgoing Sequence Flows.
//	A Gateway MUST have either multiple incoming Sequence Flows or multiple
//	outgoing Sequence Flows (i.e., it MUST merge or split the flow).
//	  - A Gateway with a gatewayDirection of unspecified MAY have both multiple
//	    incoming and outgoing Sequence Flows.
//	  - A Gateway with a gatewayDirection of mixed MUST have both multiple
//	    incoming and outgoing Sequence Flows.
//	  - A Gateway with a gatewayDirection of converging MUST have multiple
//	    incoming Sequence Flows, but MUST NOT have multiple outgoing Sequence
//	    Flows.
//	  - A Gateway with a gatewayDirection of diverging MUST have multiple
//	    outgoing Sequence Flows, but MUST NOT have multiple incoming Sequence
//	    Flows.
const (
	Unspecified GDirection = "Unspecified"
	Converging  GDirection = "Converging"
	Diverging   GDirection = "Diverging"
	Mixed       GDirection = "Mixed"
)

// Validate checks if the gateway direction is valid.
func (d GDirection) Validate() error {
	if d == Unspecified || d == Converging ||
		d == Diverging || d == Mixed {
		return nil
	}

	return errs.New(
		errs.M("invalid gateway direction"),
		errs.C(errorClass, errs.InvalidObject),
		errs.D("direction", string(d)))
}

// Gateway is used to control how Sequence Flows interact as they converge
// and diverge within a Process. If the flow does not need to be controlled,
// then a Gateway is not needed. The term “Gateway” implies that there is a
// gating mechanism that either allows or disallows passage through the Gateway.
// As tokens arrive at a Gateway they can be merged together on input and/or
// split apart on output as the Gateway mechanisms are invoked.
//
// Gateways, like Activities, are capable of consuming or generating additional
// tokens, effectively controlling the execution semantics of a given Process.
// The main difference is that Gateways do not represent ‘work’ being done and
// they are considered to have zero effect on the operational measures of the
// Process being executed (cost, time, etc.).
// Gateways can define all the types of Business Process Sequence Flow behavior:
// Decisions/branching (exclusive, inclusive, and complex), merging, forking,
// and joining. Thus, while the diamond has been used traditionally for
// exclusive decisions, BPMN extends the behavior of the diamonds to reflect any
// type of Sequence Flow control. Each type of Gateway will have an internal
// indicator or marker to show the type of Gateway that is being used.
//
// The Gateway controls the flow of both diverging and converging Sequence
// Flows. That is, a single Gateway could have multiple input and multiple
// output flows. Modelers and modeling tools might want to enforce a best
// practice of a Gateway only performing one of these functions. Thus, it would
// take two sequential Gateways to first converge and then to diverge the
// Sequence Flows.
type Gateway struct {
	defaultFlow *flow.SequenceFlow
	direction   GDirection
	flow.BaseNode
}

// New creates a new Gateway with options opts.
//
// Available options are:
//   - foundation.WithID
//   - foundation.WithDoc
//   - options.WithName
//   - gateways.WithDirection
func New(opts ...options.Option) (*Gateway, error) {
	if err := options.CheckNil("gateways.New", opts...); err != nil {
		return nil, err
	}

	gc := gatewayConfig{
		direction: Unspecified,
		baseOpts:  []options.Option{},
	}

	ee := []error{}

	for _, opt := range opts {
		switch o := opt.(type) {
		case foundation.BaseOption:
			gc.baseOpts = append(gc.baseOpts, o)

		case GatewayOption:
			if err := o(&gc); err != nil {
				ee = append(ee,
					errs.New(
						errs.M("gateway option failed"),
						errs.C(errorClass, errs.BulidingFailed),
						errs.E(err)))
			}

		case options.NameOption: // *gatewayConfig implements options.NameConfigurator
			if err := o(&gc); err != nil {
				ee = append(ee,
					errs.New(
						errs.M("gateway option failed"),
						errs.C(errorClass, errs.BulidingFailed),
						errs.E(err)))
			}

		default:
			ee = append(ee,
				errs.New(
					errs.M("invalid gateway option"),
					errs.C(errorClass, errs.TypeCastingError),
					errs.D("option_type", reflect.TypeOf(o).String())))
		}
	}

	if len(ee) != 0 {
		return nil, errors.Join(ee...)
	}

	return gc.newGateway()
}

// clone returns a per-instance copy of the Gateway: the direction and the
// default flow are shared by reference as immutable configuration, and the
// BaseNode shell is fresh (empty flows, no container).
func (g *Gateway) clone() Gateway {
	return Gateway{
		defaultFlow: g.defaultFlow,
		direction:   g.direction,
		BaseNode:    g.CloneShell(),
	}
}

// DefaultFlow return default flow of the gateway.
func (g *Gateway) DefaultFlow() *flow.SequenceFlow {
	return g.defaultFlow
}

// UpdateDefaultFlow updates the Gateway's default flow.
// if f is nil, then defaultFlow also sets to nil.
// According to standard, default flow SHOULD NOT have
// condiiion.
func (g *Gateway) UpdateDefaultFlow(f *flow.SequenceFlow) error {
	if f == nil {
		g.defaultFlow = nil

		return nil
	}

	for _, sf := range g.Outgoing() {
		if f.ID() == sf.ID() {
			if sf.Condition() != nil {
				return errs.New(
					errs.M("default flow shouldn't have a condition expression"),
					errs.C(errorClass, errs.InvalidObject))
			}

			// Store the verified member sf, not the caller's pointer f: routing
			// selects the default by pointer identity (`of == g.defaultFlow`), so
			// it must hold the gateway's own outgoing-flow object even when the
			// caller passed a different same-ID pointer (FIX-014 1.5).
			g.defaultFlow = sf

			return nil
		}
	}

	return errs.New(
		errs.M("there is no outgoing flow #%s", f.ID()),
		errs.C(errorClass, errs.ObjectNotFound))
}

// MustUpdateDefaultFlow is the panicking form of UpdateDefaultFlow for callers
// that pass a flow already known to be a valid outgoing flow (e.g. per-instance
// snapshot cloning). It panics if UpdateDefaultFlow returns an error.
func (g *Gateway) MustUpdateDefaultFlow(f *flow.SequenceFlow) {
	if err := g.UpdateDefaultFlow(f); err != nil {
		errs.Panic(err)
	}
}

// Direction returns the gateway's direction.
func (g *Gateway) Direction() GDirection {
	return g.direction
}

// checkCondition evaluates a sequence flow's boolean condition through the
// engine's ExpressionEngine (reached via the RuntimeEnvironment), so the
// strategy is swappable. Shared by the Exclusive and Inclusive splits
// (ADR-005 v.2 §2.8/§2.9). A non-bool condition result is an error.
func (g *Gateway) checkCondition(
	ctx context.Context,
	re renv.RuntimeEnvironment,
	cond data.FormalExpression,
	of *flow.SequenceFlow,
) (bool, error) {
	if cond.ResultType() != "bool" {
		return false,
			errs.New(
				errs.M("invalid condition expression type"),
				errs.C(errorClass, errs.TypeCastingError),
				errs.D(observability.AttrFlowID, of.ID()),
				errs.D(observability.AttrNodeID, g.ID()))
	}

	res, err := re.ExpressionEngine().Evaluate(ctx, cond, re)
	if err != nil {
		return false,
			errs.New(
				errs.M("flow condition evaluation failed"),
				errs.C(errorClass, errs.OperationFailed),
				errs.D(observability.AttrFlowID, of.ID()),
				errs.D(observability.AttrNodeID, g.ID()),
				errs.E(err))
	}

	// A non-boolean condition is a modeling error, and data.As names both the
	// held and the wanted type instead of panicking (ADR-034 v.1 §5).
	val, err := data.As[bool](ctx, res)
	if err != nil {
		return false, errs.New(
			errs.M("flow condition is not boolean"),
			errs.C(errorClass, errs.TypeCastingError),
			errs.D(observability.AttrFlowID, of.ID()),
			errs.D(observability.AttrNodeID, g.ID()),
			errs.E(err))
	}

	return val, nil
}

// forkTrueSubset routes a diverging token through the Inclusive split rule (ADR-005
// §2.9, BPMN §13.4.3): a converging merge or a single outgoing flow is a
// non-synchronizing pass-through (returned as-is); otherwise it returns every
// non-default outgoing flow whose condition is true (the true subset, >=1), the
// default flow when none match, or an error when none match and there is no default
// (an unroutable token is a modeling error). A conditionless non-default flow is
// never selected. Shared by the Inclusive (§2.9) and Complex (§2.11) splits.
func (g *Gateway) forkTrueSubset(
	ctx context.Context,
	re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	out := g.Outgoing()
	if len(out) <= 1 {
		return out, nil
	}

	flows := []*flow.SequenceFlow{}

	for _, of := range out {
		if of == g.defaultFlow {
			continue
		}

		cond := of.Condition()
		if cond == nil {
			continue
		}

		res, err := g.checkCondition(ctx, re, cond, of)
		if err != nil {
			return nil, err
		}

		if res {
			flows = append(flows, of)
		}
	}

	if len(flows) == 0 {
		if g.defaultFlow == nil {
			return nil,
				errs.New(
					errs.M("no available outgoing flow: no condition matched and "+
						"no default"),
					errs.C(errorClass, errs.InvalidState),
					errs.D(observability.AttrNodeID, g.ID()))
		}

		flows = append(flows, g.defaultFlow)
	}

	return flows, nil
}

// testDirectionFlows checks whether the incoming and outgoing flow counts
// comply with the given gateway direction rules. It returns an error message
// describing the violation, or an empty string if the counts are valid.
func testDirectionFlows(dir GDirection, inCount, outCount int) string {
	switch dir {
	case Unspecified:
		if inCount < 1 || outCount < 1 {
			return "unspecified gateway should have at least one incoming and one outgoing flows"
		}

	case Mixed:
		if outCount < 2 || inCount < 2 {
			return "mixed gateway MUST have multiple incoming and outgouing flows"
		}

	case Converging:
		if (outCount > 1 || outCount == 0) || inCount < 2 {
			return "converging gateway MUST have multiple incoming and not have " +
				"multiple outgouing flows"
		}

	case Diverging:
		if outCount < 2 || (inCount > 1 || inCount == 0) {
			return "diverging gateway MUST have multiple outgoing and not have " +
				"multiple incoming flows"
		}
	}

	return ""
}

// TestFlows check if flows is comply gateway's direction rules.
// If everything is ok it returns error.
func (g *Gateway) TestFlows() error {
	inCount := len(g.Incoming())
	outCount := len(g.Outgoing())

	if errM := testDirectionFlows(g.direction, inCount, outCount); errM != "" {
		return errs.New(
			errs.M(errM),
			errs.C(errorClass, errs.InvalidObject),
			errs.D("incoming_count", strconv.Itoa(inCount)),
			errs.D("outgoing_count", strconv.Itoa(outCount)))
	}

	return nil
}

// ------------------ flow.Node interface --------------------------------------

// Node returns the gateway as a flow node.
func (g *Gateway) Node() flow.Node {
	return g
}

// NodeType returns Activity's node type.
func (g *Gateway) NodeType() flow.NodeType {
	return flow.GatewayNodeType
}

// --------------------- flow.SequenceTarget interface ------------------------

// AcceptIncomingFlow checks if it possible to use sf as IncomingFlow for the
// Activity.
func (g *Gateway) AcceptIncomingFlow(_ *flow.SequenceFlow) error {
	if g.direction == Diverging && len(g.Incoming()) > 0 {
		return errs.New(
			errs.M("diverging gateway MUST NOT have multiple incoming flows"),
			errs.C(errorClass, errs.BulidingFailed))
	}

	return nil
}

// ------------------ flow.SequenceSource interface ----------------------------

// SupportOutgoingFlow checks if it possible to source sf SequenceFlow from
// the Gateway.
func (g *Gateway) SupportOutgoingFlow(_ *flow.SequenceFlow) error {
	if g.direction == Converging && len(g.Outgoing()) > 0 {
		return errs.New(
			errs.M("converging gateway MUST NOT have multiple outgoing flows"),
			errs.C(errorClass, errs.BulidingFailed))
	}

	return nil
}

// -----------------------------------------------------------------------------

// interfaces check
var (
	_ flow.Node = (*Gateway)(nil)

	_ flow.SequenceSource = (*Gateway)(nil)
	_ flow.SequenceTarget = (*Gateway)(nil)
)
