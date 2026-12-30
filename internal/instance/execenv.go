package instance

import (
	"context"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// execEnv is the per-execution runtime environment the track hands a node
// (ADR-010, §2.4): engine services and instance identity are delegated to the
// Instance; the data surface is backed by the execution's own frame.
type execEnv struct {
	*Instance

	frame *scope.Frame
	// track is the executing track (nil for transient evaluation frames): the
	// scoped Terminate routes by ITS scope path (ADR-023, §2.5).
	track *track
	// iteration says that the node runs for one iteration of its activity.
	iteration bool
}

// newExecEnv builds the environment of one node execution. t may be nil
// for transient (non-track) frames — Terminate then falls back to the
// instance-level semantics.
func newExecEnv(inst *Instance, f *scope.Frame, t *track) *execEnv {
	return &execEnv{
		Instance: inst,
		frame:    f,
		track:    t,
	}
}

// ForIteration reports whether the node runs for one iteration of its activity, which
// then chooses no outgoing flow (ADR-005, §2.13).
func (e *execEnv) ForIteration() bool { return e.iteration }

// ReceivedItem returns THIS delivery's captured payload for the executing
// node (ADR-006, §2.9.1) — the capability a message-consuming executor
// (ReceiveTask) probes to bind the payload of ITS OWN delivery, never a
// node-resident slot. nil when this execution carries none.
func (e *execEnv) ReceivedItem() *data.ItemDefinition {
	if e.frame == nil {
		return nil
	}

	return e.frame.Received()
}

// Delivery returns what was delivered to the executing node's own execution
// (ADR-006, §2.9.1), nil if nothing was: the capability exec.DeliveryCarrier.
func (e *execEnv) Delivery() flow.EventDefinition {
	if e.frame == nil {
		return nil
	}

	return e.frame.Delivery()
}

// reporterFunc adapts a function to observability.Reporter.
type reporterFunc func(observability.Fact)

func (f reporterFunc) Report(ev observability.Fact) { f(ev) }

// Reporter overrides the embedded engine-level reporter with the instance's
// single emission point (ADR-013, §2.8): a node-side fact (e.g. the Business
// Rule Task's KindRules audit) gets the instance_id stamp and the handle
// observers' local fan-out IN ADDITION to the engine echo/fan-out — exactly
// what every internal emitter gets. Without this override a node would reach
// the raw engine sink and its facts would silently skip the instance's own
// observers.
func (e *execEnv) Reporter() observability.Reporter {
	return reporterFunc(e.report)
}

// Terminate overrides the instance-level Terminate with the scoped semantics
// (ADR-023, §2.5): a Terminate End Event reached INSIDE a sub-process
// terminates only its enclosing scope — the loop discards that scope's tokens
// and the parent continues; at the root (or from a track-less frame) it keeps
// the whole-instance behavior.
func (e *execEnv) Terminate() {
	if e.track == nil || e.track.scopePath == e.sc.root {
		e.Instance.Terminate()

		return
	}

	e.emit(trackEvent{kind: evScopeTerminate, track: e.track})
}

// Escalate raises a non-critical escalation on the executing track (an
// Escalation Intermediate Throw or End Event, ADR-006, §2.6): it hands the loop
// an evEscalate carrying the escalation code, and the loop walks the track's
// scope chain to the innermost matching catcher (ADR-023, §2.6). Unlike
// Terminate the throwing token is not torn down — the loop only resolves (or
// logs) the escalation; the token continues or ends on its own. A track-less
// frame has no scope to escalate from, so it is a no-op.
func (e *execEnv) Escalate(code string) {
	if e.track == nil {
		return
	}

	e.emit(trackEvent{kind: evEscalate, track: e.track, escCode: code})
}

// Compensate triggers compensation of completed work (a Compensation throw,
// ADR-026, §2.2): it hands the loop an evCompensate carrying the target ref
// ("" = the enclosing scope, reverse completion order) and the wait flag; the
// loop resolves it directly against the completion ledger. Used by the
// fire-and-forget path (wait=false) — a wait-for-completion throw parks
// instead (parkCompensationThrow) and its evCompensate is emitted by the
// park. A track-less frame has no scope to compensate from, so it is a no-op.
func (e *execEnv) Compensate(activityRef string, wait bool) {
	if e.track == nil {
		return
	}

	e.emit(trackEvent{
		kind:     evCompensate,
		track:    e.track,
		compRef:  activityRef,
		compWait: wait,
	})
}

// Cancel aborts the Transaction Sub-Process enclosing this execution (a Cancel
// End Event, ADR-028, §2.3): it hands the loop an evTransactionCancel carrying
// the aborting track, and the loop compensates the Transaction scope, terminates
// its residual tracks, and exits through the Cancel boundary. Unlike Terminate
// there is no root check — a Cancel End Event is legal only inside a Transaction
// (model validation), so it never targets the instance root. A track-less frame
// has no Transaction to abort, so it is a no-op.
func (e *execEnv) Cancel() {
	if e.track == nil {
		return
	}

	e.emit(trackEvent{kind: evTransactionCancel, track: e.track})
}

// GetData resolves name frame-first, then through the container scopes.
func (e *execEnv) GetData(name string) (data.Data, error) {
	return e.frame.GetData(name)
}

// GetDataByID resolves an ItemDefinition id frame-first, then through the
// container scopes.
func (e *execEnv) GetDataByID(id string) (data.Data, error) {
	return e.frame.GetDataByID(id)
}

// GetSources lists the named data sources reachable through the environment.
func (e *execEnv) GetSources() []string {
	return e.frame.GetSources()
}

// List enumerates variable names at the default scope (empty path) or a named
// source.
func (e *execEnv) List(path string) ([]string, error) {
	return e.frame.List(path)
}

// Put stores node-produced values in the execution's frame.
func (e *execEnv) Put(dd ...data.Data) error {
	return e.frame.Put(dd...)
}

// Find implements data.Source: expression evaluation reads variables with
// the execution's resolution (frame-first, container walk-up).
func (e *execEnv) Find(_ context.Context, name string) (data.Data, error) {
	return e.frame.GetData(name)
}

// interface check
var _ renv.RuntimeEnvironment = (*execEnv)(nil)
