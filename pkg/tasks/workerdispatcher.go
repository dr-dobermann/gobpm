// Package tasks defines the engine's external-worker execution contract: an
// asynchronous fetch-and-lock job queue (ADR-021, §2.4). The engine Enqueues a
// job and parks the ServiceTask; a worker FetchAndLocks it, executes, and
// reports (Complete / ReportBpmnError / ReportStatus / Fail). A final outcome
// re-enters the instance loop as a WorkerOutcome and resumes the parked track; a
// fault that is retried leaves it parked.
// The in-process default lives in the localdispatcher sibling subpackage; a
// remote adapter (HTTP/gRPC) is a future extension (ADR-004).
package tasks

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/expression"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// Named identifiers keep the extendable interface mixing-proof at compile time:
// a Topic can't be passed where a JobID is expected, and vice versa.
type (
	// JobID identifies one execution of a worker-dispatched ServiceTask; a
	// worker treats it as an idempotency key (ADR-021, §2.5). It embeds the
	// owning instance's id (see MakeJobID) so a completion routes back to that
	// instance without a separate registry.
	JobID string
	// Topic is a job's type/fetch key — a worker fetches by topic, and it
	// equals a ServiceTask's WithWorker topic.
	Topic string
	// WorkerID identifies the worker holding a job's lock.
	WorkerID string
)

// ErrDuplicateJob says that the queue has a job with this ID already. After a
// restart the engine enqueues the jobs in flight again, and a queue that has
// outlived it answers so (ADR-033, §2.5). The job is then where it belongs.
var ErrDuplicateJob = errors.New("a job with this ID is already queued")

// errorClass tags errors raised by the tasks package (ErrorMapper, options).
const errorClass = "TASKS"

// jobIDSep separates the owning instance id from the unique suffix inside a
// JobID. A worker treats the whole JobID as opaque; the engine splits on the
// first separator to route a completion (InstanceID). It is a character the
// default id generator (UUID) never emits, so the split is unambiguous.
const jobIDSep = "|"

// MakeJobID composes a JobID for a worker-dispatched ServiceTask on instanceID,
// embedding that id so ReportJobCompletion routes the outcome back to the owning
// instance without a registry. The suffix is a fresh unique id, so two jobs on
// the same instance never collide.
func MakeJobID(instanceID string) JobID {
	return JobID(instanceID + jobIDSep + foundation.GenerateID())
}

// InstanceID returns the owning instance id embedded in the JobID (the segment
// before the first separator), or the whole string if it carries none.
func (j JobID) InstanceID() string {
	instanceID, _, _ := strings.Cut(string(j), jobIDSep)

	return instanceID
}

// Policy is a worker-dispatched ServiceTask's resolved outcome policy (ADR-021,
// §2.6). Under EngineAuthoritative the dispatcher uses it to classify a raw
// fault (ErrorMapper) and drive technical retries (RetryPolicy); under
// WorkerTrusted the worker runs it. A job carries it in both modes, and the
// local dispatcher hands a worker the same Policy that it reads itself (#431).
// The instance resolves it (two-level: per-service over engine-wide) at enqueue.
// A job with a nil Policy gets no output mapping, classification or retry.
type Policy struct {
	// ErrorMapper classifies a raw fault; nil = raw faults fall through to the
	// default Technical outcome.
	ErrorMapper ErrorMapper
	// RetryPolicy drives technical-fault retries. On a job of the engine it is
	// never nil: if none is set, it is DefaultRetryPolicy.
	RetryPolicy RetryPolicy
	// OutputMapping shapes a completion's raw body into the final committed output;
	// applied by the policy owner (dispatcher/worker), not the track. Empty = the
	// raw output is committed directly.
	OutputMapping []OutputRule
	// Trust selects the policy locus — the worker (WorkerTrusted) or the engine's
	// dispatcher (EngineAuthoritative). Resolved at enqueue; never trustUnset on a
	// shipped job.
	Trust TrustMode
}

// Job is the unit the engine Enqueues. Input is the single bound input-message
// item (nil if the operation has no inMessage), per the operation contract.
type Job struct {
	Input  *data.ItemDefinition
	Policy *Policy
	ID     JobID
	Topic  Topic
}

// LockedJob is a Job a worker received from FetchAndLock, together with its
// lock: WorkerID holds it until Deadline, extendable via ExtendLock.
type LockedJob struct {
	Deadline time.Time
	Job
	WorkerID WorkerID
}

// WorkerDispatcher is an asynchronous fetch-and-lock job queue (ADR-021, §2.4).
// Enqueue is engine-facing; FetchAndLock / ExtendLock and the four terminal
// reports (Complete / ReportBpmnError / ReportStatus / Fail) are worker-facing.
// The reports mirror the four outcome kinds (ADR-021, §2.6): a worker either
// self-classifies (ReportBpmnError / ReportStatus) or reports a raw Fault the
// engine ErrorMapper classifies. The local dispatcher delivers what these two
// self-classifying reports send under either trust mode (#431).
type WorkerDispatcher interface {
	// Enqueue adds a job to the queue (non-blocking); the engine then parks the
	// ServiceTask. A queue that has a job with this ID keeps the one it has, and
	// returns nil or an error that wraps ErrDuplicateJob.
	Enqueue(ctx context.Context, job Job) error

	// FetchAndLock returns and locks (for lockDuration, to workerID) the next
	// available jobs for the given topics, blocking until at least one is
	// available or ctx is done.
	FetchAndLock(
		ctx context.Context,
		workerID WorkerID,
		topics []Topic,
		lockDuration time.Duration,
	) ([]LockedJob, error)

	// ExtendLock extends the lock on jobID (held by workerID) by newDuration
	// from now. Holder-only; bounded by the configured maxLockDuration.
	ExtendLock(
		ctx context.Context,
		jobID JobID,
		workerID WorkerID,
		newDuration time.Duration,
	) error

	// Complete reports a successful outcome: output is the operation's result
	// item (nil if the operation has no outMessage).
	Complete(
		ctx context.Context,
		jobID JobID,
		workerID WorkerID,
		output *data.ItemDefinition,
	) error

	// ReportBpmnError reports a worker-declared Business Error (Camunda
	// handleBpmnError): the engine raises code (message is an optional
	// diagnostic), caught by a matching Error boundary event (interrupting).
	ReportBpmnError(
		ctx context.Context,
		jobID JobID,
		workerID WorkerID,
		code, message string,
	) error

	// ReportStatus reports a worker-declared Business Status: the engine writes
	// value to the ServiceTask's WithStatus variable and the task completes.
	ReportStatus(
		ctx context.Context,
		jobID JobID,
		workerID WorkerID,
		value data.Value,
	) error

	// Fail reports a raw fault the engine ErrorMapper classifies. A
	// fault that no rule matches is technical; one with only Fault.Cause (empty
	// code, nil body) matches a rule that asks for neither. The local dispatcher
	// applies the RetryPolicy to a technical fault under either trust mode (#431).
	Fail(ctx context.Context, jobID JobID, workerID WorkerID, fault Fault) error
}

// JobCompletionSink routes a worker's terminal report to the owning instance.
// The engine implements it; a dispatcher calls it with a job's terminal
// report. Keeping this separate from WorkerDispatcher keeps the queue
// decoupled from instance internals.
type JobCompletionSink interface {
	ReportJobCompletion(ctx context.Context, outcome *WorkerOutcome) error
}

// SinkBinder is an optional dispatcher capability: the engine binds its
// completion sink when it is created, so the dispatcher can deliver outcomes
// back. A dispatcher that reaches the engine another way (e.g. a remote adapter)
// need not implement it.
type SinkBinder interface {
	BindSink(sink JobCompletionSink)
}

// LoggerBinder is an optional dispatcher capability: the engine binds its
// configured logger (from the runtime config) when it is created, so a
// dispatcher's own lifecycle logging uses the embedder's logger rather than a
// private default. A dispatcher that manages its own logging need not implement
// it.
type LoggerBinder interface {
	BindLogger(logger observability.Logger)
}

// ExpressionEngineBinder is an optional dispatcher capability: the engine binds
// its expression engine when it is created, so the dispatcher can run a Job's
// ErrorMapper (which evaluates FormalExpressions) when it classifies a raw fault
// (ADR-021, §2.6). A dispatcher that never classifies
// engine-side (e.g. a WorkerTrusted-only remote adapter) need not implement it.
type ExpressionEngineBinder interface {
	BindExpressionEngine(ee expression.Engine)
}

// ReporterBinder is an optional dispatcher capability: the engine binds
// its observable-event sink (ADR-013, §2.7) when it is created, so the
// dispatcher can emit JobState events
// (enqueue/lock/report/retry/exhaust/reclaim) onto the one engine-wide seam. A
// third-party dispatcher that does not implement it simply does not emit — the
// optional-capability pattern.
type ReporterBinder interface {
	BindReporter(sink observability.Reporter)
}

// WorkerConfig is implemented by a node whose worker outcome the engine
// classifies, maps, and retries. WorkerConfig returns the node's per-service
// policy (a partial Policy — a nil/empty field means "fall back to the engine-wide
// default" resolved at enqueue); ok == false for an in-process (non-worker) node.
type WorkerConfig interface {
	WorkerConfig() (perService Policy, ok bool)
}

// ExternalWorker is implemented by a node whose work is dispatched to an
// external worker rather than run in-process. The instance loop diverts a node
// whose WorkerTopic reports ok == true to the wait-node park path (it enqueues a
// job and resumes on the worker's report); ok == false runs the node in-process
// as usual.
type ExternalWorker interface {
	// WorkerTopic reports the external-worker topic and whether the node is
	// worker-dispatched.
	WorkerTopic() (topic Topic, ok bool)

	// BindJobInput binds the node's operation input message from r (without
	// executing it) — the payload the engine puts in the enqueued Job.Input.
	BindJobInput(
		ctx context.Context, r service.DataReader,
	) (*data.ItemDefinition, error)
}
