// Package exec holds the public node-execution contracts (ADR-012): the
// node executor a model element implements, the synchronizing-join variant, and
// the data-binding consumer/producer + Frame surface. The implementations (the
// instance's runtime environment, the data-plane Frame) live in internal/*;
// pkg/model depends only on these interfaces.
package exec

import (
	"context"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// NodeExecutor runs a single node and returns its valid outgoing sequence
// flows on success or an error on failure.
type NodeExecutor interface {
	Exec(
		ctx context.Context,
		re renv.RuntimeEnvironment,
	) ([]*flow.SequenceFlow, error)
}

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

	// EndScope forgets everything about a scope that is over: the arrivals and the
	// firing. The loop calls it for every join of the instance, so an unknown scope is
	// ignored.
	EndScope(scopeID string)
}

// SynchronizingJoin is a NodeExecutor that also synchronizes multiple incoming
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
// that scope + the expression engine) so the gateway can test a triple's condition at a point —
// Activate / Recheck — that has no per-node execution frame. A nil cond is true
// (ADR-005, §2.11). Like a FlowChecker it doesn't call the join that asks it.
type GuardEval func(cond data.FormalExpression) (bool, error)

// Decision is the outcome of an ActivationJoin step: the gateway either fired (with a
// promoted survivor and the absorbed merged track ids), aborted (its activation rule
// can no longer be satisfied — the instance must fail), or neither (the arrival
// parks).
type Decision struct {
	Survivor string
	Merged   []string
	// Flows are the incoming flows that have brought a token to this firing. The instance
	// finds the trailing tokens by them (ADR-005, §2.10.1).
	Flows   []string
	Fired   bool
	Aborted bool
}

// ActivationJoin is a converging gateway whose completion is an activation rule over
// per-triple data guards, arrival counts, and required gates (ADR-005, §2.11). It
// reuses the reachability machinery (FlowChecker). It fires when a triple is satisfied,
// aborts when no triple can be satisfied any more, and waits otherwise. A token that leaves
// its node can lead to either: it can take away a flow that a triple needs, and a guard is
// evaluated again and may be true by now.
//
// The arriving track only Records (reachability and guards are not read off the track
// goroutine — the live-token set the loop owns must not be raced); the loop owns the
// whole fire/abort decision via Recheck.
type ActivationJoin interface {
	NodeExecutor
	JoinScopes

	// Record notes that arrivingTrackID has come by incomingFlowID in the scope scopeID.
	// It decides nothing. The instance loop calls it, and never for a trailing token
	// (ADR-005, §2.10.1). The errors are those of SynchronizingJoin.Arrive.
	Record(scopeID, incomingFlowID, arrivingTrackID string) error

	// Recheck decides the join's fate in the scope scopeID using eval for data guards and fc for
	// reachability. Called only from the instance loop, so fc's live-token view is
	// consistent. Fires (Survivor + Merged), aborts (the rule is unsatisfiable), or
	// neither (wait).
	Recheck(scopeID string, eval GuardEval, fc FlowChecker) (Decision, error)

	// RequiresFlows reports whether the activation rule names incoming flows that must
	// be among the arrived ones.
	RequiresFlows() bool
}
