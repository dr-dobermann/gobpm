package gateways

import (
	"context"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// InclusiveGateway represents a BPMN inclusive (OR) gateway.
//
// Diverging, it implements the inclusive **split** (ADR-005, §2.9): it forks
// every outgoing flow whose condition is true. Converging, it is the inclusive
// **OR-join** (ADR-005, §2.10) — a reachability-based exec.ReachabilityJoin: it
// owns its arrival state, separate for each execution scope, under its own mutex
// (ADR-005, §2.4 and §2.4.1, ADR-009), and the instance loop supplies reachability via an
// exec.FlowChecker, re-checking the join when a token parks at it and whenever a
// token of its scope leaves a node. Completion is count-only on Arrive (every incoming flow marked)
// or reachability-based on Recheck (no live token can still reach an un-marked
// incoming flow).
type InclusiveGateway struct {
	firingScopes
	Gateway
}

// NewInclusiveGateway creates a new InclusiveGateway.
//
// Available options are:
//   - foundation.WithID
//   - foundation.WithDoc
//   - options.WithName
//   - gateways.WithDirection
func NewInclusiveGateway(opts ...options.Option) (*InclusiveGateway, error) {
	g, err := New(opts...)
	if err != nil {
		return nil,
			errs.New(
				errs.M("gate building failed"),
				errs.C(errorClass, errs.BulidingFailed),
				errs.E(err))
	}

	return &InclusiveGateway{
			Gateway: *g,
		},
		nil
}

// Clone returns a per-instance copy of the InclusiveGateway: the embedded
// Gateway is cloned (direction and default flow shared by reference, fresh
// shell) and the synchronizing-join state (mutex, states of the scopes) starts
// fresh (ADR-009). Condition evaluation reads variables
// through the per-execution environment (ADR-010, §2.4).
func (ig *InclusiveGateway) Clone() (flow.Node, error) {
	return &InclusiveGateway{
		Gateway: ig.clone(),
	}, nil
}

// Node returns the gateway as its concrete flow node, so a track reaching it via
// a sequence flow dispatches it as the InclusiveGateway — not the embedded base
// Gateway, which is not a NodeExecutor.
func (ig *InclusiveGateway) Node() flow.Node {
	return ig
}

// Exec routes the arriving token through the inclusive split (ADR-005, §2.9):
//
//   - A single outgoing flow is returned unconditionally: a converging gateway
//     has synchronized in Arrive or Recheck before Exec (ADR-005, §2.10).
//   - A diverging gateway returns EVERY outgoing flow whose condition is true
//     (the true subset, ≥1) — the default flow is excluded as the fallback, a
//     conditionless non-default flow is never selected.
//   - When no condition matches, the default flow is taken; when none matches
//     and there is no default, the instance fails (an unroutable token is a
//     modeling error).
func (ig *InclusiveGateway) Exec(
	ctx context.Context,
	re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	// The inclusive split is the shared true-subset fork; the OR-join
	// synchronizing merge is handled by Arrive/Recheck, not Exec.
	return ig.forkTrueSubset(ctx, re)
}

// Arrive records that arrivingTrackID reached the join on incomingFlowID and
// reports completion in the scope scopeID via the **count fast path** only: the join completes when
// every incoming flow has delivered a token (the live arriving track is then the
// survivor — last-in — and merged holds the other arrived tracks). A subset
// arrival is recorded and parks (returns false, nil); the reachability decision
// for a subset is the loop's, via Recheck. Atomic under the gateway's own mutex.
// An empty scopeID or arrivingTrackID is an error.
func (ig *InclusiveGateway) Arrive(
	scopeID, incomingFlowID, arrivingTrackID string,
) (complete bool, merged []string, err error) {
	if err := checkArrival(
		"InclusiveGateway.Arrive", ig.Incoming(),
		scopeID, incomingFlowID, arrivingTrackID); err != nil {
		return false, nil, err
	}

	ig.mu.Lock()
	defer ig.mu.Unlock()

	st := ig.of(scopeID)
	if st.fired {
		return false, nil, nil
	}

	st.mark(incomingFlowID, arrivingTrackID)

	if len(st.arrived) < len(ig.Incoming()) {
		return false, nil, nil
	}

	st.fired = true

	return true, absorb(st.order, arrivingTrackID), nil
}

// Recheck re-evaluates a parked OR-join of the scope scopeID without a new arrival (the
// loop calls it when a token parks at the join and whenever a token of its scope leaves
// a node). It asks fc whether any un-marked incoming flow is still reachable; when none is — and at least one
// token has arrived — the join fires with the earliest arrival as survivor
// (first-in) and the rest merged. A reachability error is treated conservatively
// (not complete — wait). Atomic under the gateway's own mutex.
func (ig *InclusiveGateway) Recheck(
	scopeID string, fc exec.FlowChecker,
) (complete bool, survivor string, merged []string) {
	ig.mu.Lock()
	defer ig.mu.Unlock()

	st := ig.states[scopeID]
	if st == nil || st.fired || len(st.order) == 0 {
		return false, "", nil
	}

	if unmarked := st.unmarked(ig.Incoming()); len(unmarked) > 0 {
		reachable, err := fc.CheckFlows(ig, unmarked)
		if err != nil || len(reachable) > 0 {
			return false, "", nil
		}
	}

	st.fired = true
	survivor = st.order[0]

	return true, survivor, absorb(st.order, survivor)
}

// IsTrailing reports whether arrivingTrackID reached the join after it had already
// fired in the scope scopeID without being recorded — a late arrival to be consumed, not parked. A
// reachability fire can precede a branch that was deemed unreachable; that branch's
// token then arrives but is not in the fired order. Atomic under the gateway's mutex.
func (ig *InclusiveGateway) IsTrailing(scopeID, arrivingTrackID string) bool {
	ig.mu.Lock()
	defer ig.mu.Unlock()

	st := ig.states[scopeID]

	return st != nil && st.fired && !slices.Contains(st.order, arrivingTrackID)
}

// absorb returns every track id in order except the survivor.
func absorb(order []string, survivor string) []string {
	var merged []string

	for _, id := range order {
		if id != survivor {
			merged = append(merged, id)
		}
	}

	return merged
}

// ----------------------------------------------------------------------------

// interface check
var (
	_ exec.ReachabilityJoin = (*InclusiveGateway)(nil)
)
