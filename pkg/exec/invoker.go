package exec

import (
	"context"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// callOutcomeTrigger is the internal trigger of the call-completion delivery —
// not a BPMN trigger; it never leaves the engine.
const callOutcomeTrigger flow.EventTrigger = "gobpm:call-outcome"

// CallOutcome is the synthetic completion the instance loop delivers to a parked
// Call Activity track when its child instance ends (the job/scope completion
// idiom). It carries the declared outputs, which CallActivity.Exec stores in the
// frame of the call, or the terminal fault, which Exec returns so the caller
// track faults and the error chain of ADR-023, §2.6 catches it at the node.
// Implements flow.EventDefinition so it rides the parked track's event channel
// exactly like a WorkerOutcome.
type CallOutcome struct {
	err error
	foundation.BaseElement
	outputs []data.Data
}

// NewCallOutcome mints a call-completion carrying the outputs of the child, or
// its fault err (nil = a normal completion). A faulted call gives no outputs.
func NewCallOutcome(outputs []data.Data, err error) *CallOutcome {
	if err != nil {
		outputs = nil
	}

	return &CallOutcome{
		BaseElement: foundation.EmptyBaseElement(), outputs: outputs, err: err}
}

// Outputs returns the declared outputs that the child has given.
func (o *CallOutcome) Outputs() []data.Data { return o.outputs }

// Err returns the child's terminal fault, or nil on a normal completion.
func (o *CallOutcome) Err() error { return o.err }

// Type returns the internal call-completion trigger.
func (o *CallOutcome) Type() flow.EventTrigger { return callOutcomeTrigger }

// GetItemsList returns no payload: a call maps its outputs by name (ADR-023,
// §2.7), and Outputs gives them.
func (o *CallOutcome) GetItemsList() []*data.ItemDefinition { return nil }

// ProcessInvoker launches a registered process as a CHILD instance on behalf of
// a Call Activity (ADR-023, §2.7): the reuse boundary. It is implemented by the
// engine (the thresher) and consumed by the instance loop — never by node code,
// so a node cannot launch a process outside the loop's call protocol. An
// Instance carries a nil invoker for a library embedder without a thresher; a
// call then fails fast with a classified no-invoker error.
type ProcessInvoker interface {
	// InvokeProcess resolves the callable (Version 0 = latest-at-launch, else
	// the pinned 1-based version), binds the call's Inputs into the child's
	// root scope, launches the child, and returns its watch handle. A missing
	// key/version is a classified error that fails the CALL, not the engine.
	InvokeProcess(ctx context.Context, call ProcessCall) (ChildProcess, error)
}

// ProcessCall is the resolved request the loop hands the invoker for one Call
// Activity execution: which process to launch (Key + Version), the inputs to
// seed into its root scope (already resolved and cloned at the caller's scope —
// the isolation contract), and the linkage that stitches the child's trace back
// to the caller (ParentInstanceID + CallNodeID).
type ProcessCall struct {
	Key string
	// Namespace qualifies Key with the document that declared the callable,
	// empty for a reference inside the calling document. The invoker hands
	// the pair to the host's CallableResolver, which answers the registry key
	// to serve (ADR-023, §2.7) — so what reaches the registry is the
	// RESOLVED key, never this one.
	Namespace        string
	ParentInstanceID string
	CallNodeID       string
	Inputs           []data.Data
	// Outputs are the caller's declared output names — what it will read back
	// from the child. A callee declaring a contract validates them at launch
	// (ADR-040, §2.4); a contract-less callee ignores them here and serves
	// whatever its root scope holds at completion.
	Outputs []string
	Version int
}

// ChildProcess is the caller loop's watch handle onto a launched child instance.
// The loop starts one watcher goroutine that blocks on Done, then reads Outputs
// (on normal completion) or Failed (on an abnormal terminal) and resumes the
// parked caller track. Terminate ends the child when the call's episode dies
// (the cancel cascade, ADR-023, §2.7).
type ChildProcess interface {
	// ID returns the child instance id.
	ID() string

	// Key returns the RESOLVED registry key the call bound — what the host's
	// CallableResolver answered, which is not the reference the document
	// wrote when a namespace qualified it. The caller records it on the call
	// fact beside the version, so an audit shows which registration actually
	// ran rather than which one was asked for (ADR-023, §2.7, §6).
	Key() string

	// Version returns the RESOLVED 1-based version the call bound — the pinned
	// version, or the concrete latest-at-launch version for a version-0 call.
	// The caller records it on the call fact (the audit point, ADR-023, §6).
	Version() int

	// Done is closed when the child reaches a terminal state (Completed or
	// Terminated) — a guaranteed, never-dropped signal.
	Done() <-chan struct{}

	// Failed reports the child's terminal fault: the terminal error if the
	// child ended abnormally, else nil (a normal completion, or a plain
	// cancellation that carried no fault). Read after Done is closed.
	Failed() error

	// Outputs reads the named data after completion — the declared Output
	// parameters of the Call Activity, the call contract's return values —
	// in the order of names. A child with a declared contract serves its
	// collected result, and a name it declared optional but never produced
	// comes back as a nil slot (nothing flows); a contract-less child reads
	// its root scope, where a missing name is a classified error.
	Outputs(names []string) ([]data.Data, error)

	// Terminate ends the child (the cancel cascade). Idempotent.
	Terminate()
}
