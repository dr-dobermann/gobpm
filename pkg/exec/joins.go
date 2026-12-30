package exec

import (
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// The types of this file are what a joining gateway and the loop of an instance say to each
// other (ADR-005, §2.4). They are internal to the engine and may change at any time: BPMN has
// a closed set of gateways, and the engine implements all of them. They are exported only
// because the gateways of the model must not import the engine (ADR-003, §4.4).

// JoinScopes is what every joining node offers besides its arrivals. Its state is separate
// for each run of an execution scope (ADR-005, §2.4.1). scopeID names one such run: each
// iteration of a Sub-Process has its own. It is opaque for the node.
//
// The tokens arrive on their own goroutines while the instance loop calls the other
// methods, so a node serializes all of them itself.
type JoinScopes interface {
	// Withdraw takes back the arrival of a token that is canceled. The loop calls it for
	// every join of the instance, so an unknown scope or track is ignored.
	Withdraw(scopeID, trackID string)

	// EndScope forgets the arrivals of a scope that is over. The loop calls it for every
	// join of the instance, so an unknown scope is ignored.
	EndScope(scopeID string)
}

// SynchronizingJoin is a node executor that also synchronizes multiple incoming
// flows before it executes (a converging parallel/inclusive gateway).
type SynchronizingJoin interface {
	NodeExecutor
	JoinScopes

	// Arrive records the arrival of a token on incomingFlowID from
	// arrivingTrackID in the scope scopeID, reporting whether the join is now
	// complete there and which tracks merged into this completion. The arriving
	// track is the one that goes on, so merged doesn't name it. An empty scopeID or
	// arrivingTrackID and a flow that doesn't come into the node are errors, and
	// nothing is recorded then.
	Arrive(
		scopeID, incomingFlowID, arrivingTrackID string,
	) (complete bool, merged []string, err error)
}

// FlowChecker answers reachability for a synchronizing join. It is implemented
// by the instance package over a snapshot of the live track positions and is
// consulted only from the instance loop, so the live-token set it reads is
// consistent (ADR-005, §2.10).
type FlowChecker interface {
	// CheckFlows returns the subset of flows still reachable for node — those
	// with a live token somewhere on a backward path from the flow's source to
	// the start. Reachability is structural (condition-ignoring) and
	// cycle-guarded.
	//
	// A join calls it while it decides, with its own lock held, so an
	// implementation doesn't call the join.
	CheckFlows(node flow.Node, flows []*flow.SequenceFlow) ([]*flow.SequenceFlow, error)
}

// ReachabilityJoin is a SynchronizingJoin whose completion is non-local: it
// fires only when no live token can still reach an un-marked incoming flow. The
// owning loop supplies reachability through a FlowChecker and re-checks the join
// when a token parks at it and whenever a token of its scope leaves a node
// (ADR-005, §2.10).
type ReachabilityJoin interface {
	SynchronizingJoin

	// Recheck re-prunes the join's now-unreachable incoming flows in the scope
	// scopeID via fc and reports completion without a new arrival. On completion
	// it returns the promoted survivor track id and the absorbed (merged) track
	// ids. A scope in which nothing has arrived isn't complete.
	Recheck(
		scopeID string, fc FlowChecker,
	) (complete bool, survivor string, merged []string)
}

// GuardEval evaluates a Complex gateway's data guard against the data visible in the
// execution scope of the join. It is supplied by the caller (the instance, built over
// that scope + the expression engine) so the gateway can test a triple's condition at a point,
// Recheck, that has no per-node execution frame. A nil cond is true
// (ADR-005, §2.11). Like a FlowChecker it doesn't call the join that asks it.
type GuardEval func(cond data.FormalExpression) (bool, error)

// Decision is the outcome of an ActivationJoin step: either the gateway has fired, with a
// promoted survivor and the absorbed track ids, or its tokens go on waiting.
type Decision struct {
	Survivor string
	Merged   []string
	// Flows are the incoming flows that have brought a token to this firing. The instance
	// finds the trailing tokens by them (ADR-005, §2.10.1).
	Flows []string
	Fired bool
}

// ActivationJoin is a converging gateway whose completion is an activation rule over
// per-triple data guards, arrival counts, and required gates (ADR-005, §2.11). It fires
// when a triple is satisfied and waits otherwise.
//
// The arriving track only parks. The loop notes the arrival, because it alone knows whether
// the token is trailing, and it asks for the decision.
type ActivationJoin interface {
	NodeExecutor
	JoinScopes

	// Record notes that arrivingTrackID has come by incomingFlowID in the scope scopeID.
	// It decides nothing. The instance loop calls it, and never for a trailing token
	// (ADR-005, §2.10.1). The errors are those of SynchronizingJoin.Arrive.
	Record(scopeID, incomingFlowID, arrivingTrackID string) error

	// Recheck decides whether the join fires in the scope scopeID, using eval for the data
	// guards. The instance loop calls it after an arrival and when a token has left a node
	// of the scope, because a guard may be true by then.
	Recheck(scopeID string, eval GuardEval) (Decision, error)

	// RequiresFlows reports whether the activation rule names incoming flows that must
	// be among the arrived ones.
	RequiresFlows() bool
}
