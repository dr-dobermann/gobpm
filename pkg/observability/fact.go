package observability

import "time"

// Kind classifies an observable engine event by object class (ADR-013,
// §2.6). It is an OPEN vocabulary — a consumer must tolerate unknown values,
// since kinds and their phases grow additively. A named type (not bare string)
// so a wrong literal cannot compile into an event and the vocabulary is
// discoverable.
type Kind string

// The canonical observable-event kinds — one per major object class. These
// string values are the single source of truth for the observability
// vocabulary — engine, event hub, dispatcher, and instance loop all emit Facts
// carrying one of these kinds; there is no separate public alias to keep in sync.
const (
	KindEngineState      Kind = "EngineState"      // Thresher lifecycle
	KindHubState         Kind = "HubState"         // EventHub lifecycle
	KindProcessLifecycle Kind = "ProcessLifecycle" // process registration
	KindInstanceState    Kind = "InstanceState"    // instance lifecycle
	KindNodeProgress     Kind = "NodeProgress"     // a track's node execution phase
	KindGatewayDecision  Kind = "GatewayDecision"  // the chosen branch(es)
	KindEventFlow        Kind = "EventFlow"        // event registration/fire/delivery
	KindCorrelation      Kind = "Correlation"      // conversation-key decisions
	KindJobState         Kind = "JobState"         // external-worker job lifecycle
	KindTaskState        Kind = "TaskState"        // user-task lifecycle
	KindBoundary         Kind = "Boundary"         // boundary-event arm/fire/disarm
	KindFault            Kind = "Fault"            // BPMN error / fault
	KindEscalation       Kind = "Escalation"       // escalation throw/catch (non-fault, ADR-013, §2.6)
	KindCompensation     Kind = "Compensation"     // completion-ledger lifecycle + compensation runs (ADR-026, §2.7)
	KindRules            Kind = "Rules"            // decision evaluation on the Business Rule Engine (ADR-013, §2.6)
	KindScript           Kind = "Script"           // script execution on the Script Engine (ADR-031, §2.3)
	KindDataChange       Kind = "DataChange"       // data-element change (observer-only)
	KindScope            Kind = "Scope"            // nested-scope lifecycle (ADR-013, §2.6)
	KindCall             Kind = "Call"             // call-activity lifecycle (ADR-013, §2.6)
	KindDataObject       Kind = "DataObject"       // per-instance Data Object read/write (observer-only, ADR-013, §2.6)
	KindDataStore        Kind = "DataStore"        // engine-global Data Store read/write (ADR-013, §2.6)
	KindAdHoc            Kind = "AdHoc"            // ad-hoc routing decisions (ADR-035)
)

// Phase names the transition within a Kind (ADR-013, §2.6). Open and
// additive, per-kind; a named type for the same reasons as Kind. The ⏳
// reserved slots (Paused/Resumed) are declared where the ADR reserves
// them, so listeners see stable names when the subsystems land.
type Phase string

// The phase values, grouped by owning kind via trailing labels. Some phases are
// reused across kinds (Completed for instance/node/job/task; Fired for event and
// boundary; Registered/Unregistered for process and event), so they are declared
// once. The ⏳ trailing marks a slot reserved for a not-yet-landed subsystem.
const (
	PhaseStarting Phase = "Starting" // EngineState / HubState
	PhaseStarted  Phase = "Started"
	PhasePaused   Phase = "Paused"  // engine live; hub ⏳
	PhaseResumed  Phase = "Resumed" // ⏳ (resuming re-emits Started meanwhile)
	PhaseStopping Phase = "Stopping"
	PhaseStopped  Phase = "Stopped"

	PhaseRegistered        Phase = "Registered" // ProcessLifecycle / EventFlow
	PhaseUnregistered      Phase = "Unregistered"
	PhaseVersionSuperseded Phase = "VersionSuperseded"

	PhaseCreated     Phase = "Created" // InstanceState (Failed is phase-only)
	PhaseActive      Phase = "Active"
	PhaseTerminating Phase = "Terminating"
	PhaseCompleted   Phase = "Completed" // reused: instance / node / job / task
	PhaseTerminated  Phase = "Terminated"
	PhaseFailed      Phase = "Failed" // reused: instance / node

	PhaseEntered   Phase = "Entered" // NodeProgress (un-collapsed)
	PhaseExecuting Phase = "Executing"
	PhaseCanceled  Phase = "Canceled"
	PhaseMerged    Phase = "Merged"
	PhaseParked    Phase = "Parked"

	PhaseBranchesChosen Phase = "BranchesChosen" // GatewayDecision

	PhaseFired     Phase = "Fired" // EventFlow / Boundary
	PhaseDelivered Phase = "Delivered"
	PhaseDropped   Phase = "Dropped"

	// PhaseStalled: nothing is left in a scope but tokens that wait at joins (ADR-005,
	// §2.4.1). The scope goes on waiting; this is a report and not a failure.
	PhaseStalled Phase = "Stalled" // Scope
	// PhaseDeadlocked: every scope of the instance stands still, and no event can end
	// that (ADR-005, §2.4.1). It names the root scope.
	PhaseDeadlocked Phase = "Deadlocked" // Scope

	PhaseOpened Phase = "Opened" // Scope (its other phases reuse
	// Completed/Terminated/Canceled)

	PhaseKeyAssociated Phase = "KeyAssociated" // Correlation
	PhaseMatched       Phase = "Matched"
	PhaseMismatched    Phase = "Mismatched"

	PhaseEnqueued         Phase = "Enqueued" // JobState
	PhaseLocked           Phase = "Locked"
	PhaseTechnicalFault   Phase = "TechnicalFault"
	PhaseBusinessError    Phase = "BusinessError"
	PhaseRetryScheduled   Phase = "RetryScheduled"
	PhaseRetriesExhausted Phase = "RetriesExhausted"
	PhaseLockReclaimed    Phase = "LockReclaimed"
	PhaseIncident         Phase = "Incident" // Fault (ADR-036, §2.7) / NodeProgress

	PhaseAnnounced Phase = "Announced" // TaskState
	PhaseTaken     Phase = "Taken"
	PhaseWithdrawn Phase = "Withdrawn"
	// The ownership lifecycle (ADR-020, §2.5.2): a task acquires, releases and
	// transfers an actualOwner without leaving the Active activity state —
	// ownership is an attribute of a parked task, not a node phase, so these ride
	// the TaskState stream alongside NodeProgress, never in place of it. Reassigned
	// carries both parties; it cannot name the caller, since a reassignment is
	// unguarded at the task level and the embedder authorizes it.
	PhaseClaimed    Phase = "Claimed"
	PhaseUnclaimed  Phase = "Unclaimed"
	PhaseReassigned Phase = "Reassigned"

	PhaseArmed    Phase = "Armed" // Boundary
	PhaseDisarmed Phase = "Disarmed"

	PhaseThrown   Phase = "Thrown" // Fault / Escalation
	PhaseCaught   Phase = "Caught"
	PhaseUncaught Phase = "Uncaught"
	// PhaseUnresolved: an escalation reached the scope-chain root with no
	// matching catcher (ADR-006, §2.2). Non-fault — the escalation analog of the
	// fault's Uncaught, but execution continues; logged, never silently dropped.
	PhaseUnresolved Phase = "Unresolved" // Escalation / Compensation

	// The completion-ledger lifecycle (ADR-026, §2.7): an entry is recorded
	// Eligible at its activity's Completed, Folded when a completed child scope's
	// ledger reparents into the enclosing scope's, and Discarded when the
	// enclosing scope finishes with the entry never compensated — the normal end
	// of the eligibility window. The observer stream is the ledger's audit log:
	// recorded → folded* → consumed | discarded.
	PhaseEligible  Phase = "Eligible" // Compensation
	PhaseFolded    Phase = "Folded"
	PhaseDiscarded Phase = "Discarded"
	// Compensating/Compensated fill the ADR-013 reserved slots (ADR-026, §2.7):
	// a handler invocation opens Compensating and closes Compensated — or the
	// activity-side `Compensating → Failed` when the handler itself fails (a
	// real Error-chain fault).
	PhaseCompensating Phase = "Compensating"
	PhaseCompensated  Phase = "Compensated"

	// PhaseDeployed: a decision definition landed on a LIVE rule engine through
	// its deploy surface (ADR-013, §2.6) — a runtime governance milestone (the
	// ProcessLifecycle analog), echoed at Info.
	PhaseDeployed Phase = "Deployed" // Rules

	// PhaseInvoked: a Business Rule / Script Task's engine call opens (ADR-013,
	// §2.6) — the start mark that pairs with Evaluated/Executed (or Failed),
	// making engine-call latency derivable and a hung engine attributable. One
	// fact per task execution, never per evaluation.
	PhaseInvoked Phase = "Invoked" // Rules / Script

	// PhaseEvaluated: a Business Rule Task's decision call returned and its
	// result committed (ADR-013, §2.6). Failure reuses PhaseFailed with the
	// decision-level details; the task failure itself still rides KindFault.
	PhaseEvaluated Phase = "Evaluated" // Rules

	// PhaseExecuted: a Script Task's script returned and its outputs committed
	// (ADR-031, §2.3). Failure reuses PhaseFailed with the script-level details;
	// the task failure itself still rides KindFault.
	PhaseExecuted Phase = "Executed" // Script

	// PhaseRecovered: an instance was rebuilt from its checkpoint and resumed
	// (ADR-033, §2.9) — the recovery milestone, echoed at Info.
	PhaseRecovered Phase = "Recovered" // InstanceState

	// PhaseCheckpointDeferred: a checkpoint could not be captured or saved (a
	// value that can't be read or encoded, a failed save or lease renewal) — the
	// instance keeps running on volatile state until the next transition retries
	// (ADR-013, §2.6). Echoed at Warn: durability is off and the operator must
	// see it.
	PhaseCheckpointDeferred Phase = "CheckpointDeferred" // InstanceState

	// PhaseDehydrated: a fully-idle instance released ALL its goroutines while
	// every track parked on a held, dehydratable wait (ADR-033, §2.9) — the loop
	// exited, its checkpoint is the wake source. PhaseHydrated: a trigger woke
	// it — rebuilt from the checkpoint, the woken wait continued. Both
	// InstanceState, echoed at Info (the kind default) — normal-operation
	// milestones, not degradation.
	PhaseDehydrated Phase = "Dehydrated" // InstanceState
	PhaseHydrated   Phase = "Hydrated"

	// PhaseDetached: this engine doesn't run the instance any more, because the
	// record belongs to another engine or is gone (ADR-033, §2.8). It has not
	// ended: AttrOwnerEngineID names the engine that has it now, AttrEngineID the
	// one that reports. Echoed at Warn.
	PhaseDetached Phase = "Detached" // InstanceState

	// An Ad-Hoc Sub-Process routing decision (ADR-035, §2.2 and §2.6):
	// PhaseOffered names the candidate set one Router answer produced,
	// PhaseActivated the candidate that started and who selected it. The
	// container's own outcome reuses Completed/Canceled — a settled container is
	// settled however its routing ended.
	PhaseOffered   Phase = "Offered" // AdHoc
	PhaseActivated Phase = "Activated"

	PhaseValueAdded   Phase = "Value_Added" // DataChange (= data.ChangeType)
	PhaseValueUpdated Phase = "Value_Updated"
	PhaseValueDeleted Phase = "Value_Deleted"

	// A Data Object / Data Store data movement through a task's data
	// associations (ADR-013, §2.6): PhaseRead is the value flowing INTO the node
	// (DataObject/DataStore → Node), PhaseWritten is the produced value flowing
	// OUT (Node → DataObject/DataStore).
	PhaseRead    Phase = "Read"    // DataObject / DataStore
	PhaseWritten Phase = "Written" // DataObject / DataStore
)

// The canonical detail-attribute keys (ADR-022, §2.5 vocabulary, ADR-013,
// §2.9). Untyped named string constants: one set of keys serves both an
// Fact's Details map and a slog echo's key/value args — so the observer
// stream and the operator log correlate on the same names.
const (
	AttrInstanceID  = "instance_id"
	AttrTrackID     = "track_id"
	AttrNodeID      = "node_id"
	AttrNodeName    = "node_name"
	AttrProcessID   = "process_id"
	AttrStartNodeID = "start_node_id"
	AttrTaskID      = "task_id"
	// AttrPrevTrackID names the track a fact moves AWAY from, when the fact
	// is about a hand-over between two tracks — an incident retry runs on a
	// new track (AttrTrackID) and leaves the failed one behind.
	AttrPrevTrackID = "prev_track_id"
	// AttrUserID names the actor a human-task fact is about — the claimer, the
	// releaser, or the completer. AttrFromUserID/AttrToUserID name the two parties
	// of a reassignment, which has no single subject (ADR-020, §2.5.2).
	AttrUserID            = "user_id"
	AttrFromUserID        = "from_user_id"
	AttrToUserID          = "to_user_id"
	AttrJobID             = "job_id"
	AttrWorkerID          = "worker_id"
	AttrTopic             = "topic"
	AttrEventDefinitionID = "event_definition_id"
	// AttrEventDefinitionType and AttrEventProcessorID are canonical keys of
	// ADR-022, §2.5; the constants keep call sites from retyping them as string
	// literals.
	AttrEventDefinitionType = "event_definition_type"
	AttrEventProcessorID    = "event_processor_id"
	AttrWaiterID            = "waiter_id"
	AttrSignal              = "signal"
	AttrMessageName         = "message_name"
	AttrCorrelationKey      = "correlation_key"
	AttrCorrelationValue    = "correlation_value"
	AttrError               = "error"
	AttrEscalation          = "escalation"
	// Decision evaluation on the Business Rule Engine. Names and counts only —
	// never decision payload values (the masking rule, ADR-013, §2.9).
	AttrDecisionRef    = "decision_ref"
	AttrImplementation = "implementation"
	AttrRowCount       = "row_count"
	AttrResultVariable = "result_variable"
	// Script execution on the Script Engine. The format and count only — never
	// script source or output values (the masking rule, ADR-031, §2.3).
	AttrScriptFormat = "script_format"
	AttrOutputCount  = "output_count"
	// AttrStage (ADR-013, §2.6) qualifies a Rules/Script Failed fact: the engine
	// call itself failed ("engine") or the call succeeded and the result commit
	// failed ("commit") — every Invoked closes either way.
	AttrStage = "stage"
	// AttrRuleCount: a registered/deployed decision table's rule count — a
	// count, never rule bodies (the masking rule, ADR-013, §2.9).
	AttrRuleCount = "rule_count"
	// AttrOrdinal (ADR-026, §2.7): a completion-ledger entry's 0-based
	// completion order within its scope — the reverse-compensation order's
	// authority.
	AttrOrdinal     = "ordinal"
	AttrChosenFlows = "chosen_flows"
	AttrVersion     = "version"
	AttrAttempts    = "attempts"
	AttrBackoff     = "backoff"
	AttrDataPath    = "data_path"
	AttrScopePath   = "scope_path"
	// AttrWaitingJoins maps the id of every join at which a token of a stalled scope waits
	// to the ids of its incoming flows without a token, as JSON: {"join":["f1"]}.
	AttrWaitingJoins = "waiting_joins"
	// AttrTransactionMethod: the abort coordinator a Transaction scope is bound
	// to (ADR-028, §2.1), on the abort's Thrown fact — and on the Failed fact a
	// scope bound to no coordinator reports instead.
	AttrTransactionMethod = "transaction_method"

	// A Data Object / Data Store movement. AttrDataName is the association's item
	// name (the Data Object's scope name, or the Data Store key); AttrDataStore
	// is the resolved dataStoreRef (engine store only). Names only — never the
	// moved value (the masking rule, ADR-013, §2.9).
	AttrDataName  = "data_name"
	AttrDataStore = "data_store"

	// AttrLoopCounter (ADR-025, §2.13b.1f): the 0-based iteration ordinal a
	// looped composite activity's scope carries, so each Standard-Loop pass is
	// individually observable on its scope facts.
	AttrLoopCounter = "loop_counter"

	// Call-activity linkage (ADR-023, §2.7): stamped on every fact a CHILD
	// instance emits, stitching its trace back to the caller across the reuse
	// boundary.
	AttrParentInstanceID   = "parent_instance_id"
	AttrCallActivityNodeID = "call_activity_node_id"

	// Ad-Hoc routing (ADR-035, §2.6). AttrCandidates is the comma-joined inner
	// activity ids one Router answer offered — an EMPTY value is meaningful: the
	// Router was consulted and chose to stop, which is not the same as never
	// having been asked. AttrSelectedBy names who picked the activated activity
	// ("router" when the answer runs at once, "host" when a host selected it from
	// the offer), AttrStopReason why routing ended. Ids and reasons only — never
	// the data the Router read (the masking rule).
	AttrCandidates = "candidates"
	AttrSelectedBy = "selected_by"
	AttrStopReason = "stop_reason"

	// Call-activity facts (ADR-013, §2.6): emitted by the caller — the called
	// process key, the RESOLVED version bound (the latest-at-launch audit
	// point), and the launched child instance id.
	AttrCalledKey = "called_key"
	// AttrCalledNamespace is the namespace qualifying the called key, present
	// only when the reference named another definitions document — so its
	// absence on a call fact means the reference was unqualified, not that
	// the attribute was dropped.
	AttrCalledNamespace = "called_namespace"
	AttrCalledVersion   = "called_version"
	AttrChildInstanceID = "child_instance_id"

	// AttrObserverType names the concrete Go type of a host observer whose
	// OnFact panicked. The type is the only handle the engine has on it: an
	// observer is a host-supplied value the engine assigns no id, so there is
	// nothing more specific to report it by.
	AttrObserverType = "observer_type"

	// AttrEngineID is the engine that a fact comes from, AttrOwnerEngineID the one
	// that owns the instance, empty if none does (ADR-033, §2.8).
	AttrEngineID      = "engine_id"
	AttrOwnerEngineID = "owner_engine_id"

	// AttrPrevOwnerEngineID is the engine whose expired lease this one has taken with
	// an instance that it brings back (ADR-033, §2.8).
	AttrPrevOwnerEngineID = "prev_owner_engine_id"

	// AttrIncidentID names the incident a fact or log record is about
	// (ADR-036). AttrAction says what happened to it — raised, retried,
	// resolved — and AttrReason why an instance or task reached the state the
	// fact reports.
	AttrIncidentID = "incident_id"
	AttrAction     = "action"
	AttrReason     = "reason"

	// Keys of model elements that name a real BPMN or engine object, so that no
	// call site spells them by hand. AttrAssociationSourceID is spelled in full:
	// the bare "source_id" it replaces is meaningless away from the association
	// it belongs to.
	AttrFlowID              = "flow_id"
	AttrArmID               = "arm_id"
	AttrAssociationID       = "association_id"
	AttrAssociationSourceID = "association_source_id"
	AttrExpressionID        = "expression_id"
	AttrOperationID         = "operation_id"
	AttrOperationName       = "operation_name"
	AttrItemID              = "item_id"
	AttrLinkName            = "link_name"
	AttrRendererID          = "renderer_id"
	AttrRequesterID         = "requester_id"
	AttrActivityRef         = "activity_ref"

	// The name halves of two entities whose id half was already canonical —
	// process_name pairs with process_id, decision_name with decision_ref,
	// exactly as node_name pairs with node_id.
	AttrProcessName  = "process_name"
	AttrDecisionName = "decision_name"
)

// Fact is the canonical observable engine event (ADR-013, §2.6 and §2.9): a
// failure or a major-object lifecycle transition. It is the ONE event type
// every emitter produces — engine, event hub, dispatcher, instance loop, and
// pkg/model nodes — so there is no cross-package mapping between an internal and
// a public shape.
//
// It carries identity, phase and timing only — never process payload values
// (the masking rule, ADR-010 and ADR-011). Kind-specific identifiers live in Details,
// keyed by the Attr* vocabulary above.
type Fact struct {
	At       time.Time
	Details  map[string]string
	Kind     Kind
	Phase    Phase
	NodeID   string
	NodeName string
}

// Reporter is the single producer behind every observable event (ADR-013,
// §2.7): its Report writes the operator-log echo AND fans the event out to the
// registered observers. Report MUST be non-blocking for the caller — it runs on
// the execution hot path — so a slow observer drops events rather than stalling
// the engine, and the log echo is a plain synchronous logger call.
//
// The engine's default sink is echo-only (NewEchoReporter) — never a silent no-op,
// so the visible-by-default posture (ADR-022, §2.6) holds even before any
// observer registers.
type Reporter interface {
	Report(ev Fact)
}
