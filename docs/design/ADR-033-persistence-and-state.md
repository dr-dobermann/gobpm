# ADR-033: Persistence & State: checkpoints, hydration and recovery

| Field | Value |
|---|---|
| Status | Draft |
| Version | v.9 |
| Date | 2026-12-29 |
| Owner | Ruslan Gabitov |
| Refines | [SAD-001](SAD-001-vision-and-architecture.md), §10 (save/restore as P0: "goroutines are the execution medium, persistence is the state of record"), [ADR-001](ADR-001-execution-model.md) (the runtime whose state this makes durable), [ADR-007](ADR-007-in-memory-long-waits.md) (the in-memory long-wait model — dehydration & wake-on-trigger — whose durable half this owns) |
| Related | [ADR-005](ADR-005-gateways-and-joins.md) (what a join knows), [ADR-006](ADR-006-events-and-subscriptions.md) (subscriptions), [ADR-009](ADR-009-per-instance-node-graph.md) (state on the nodes), [ADR-013](ADR-013-instance-observability.md) (facts vs state), [ADR-014](ADR-014-message-handling.md) / [ADR-016](ADR-016-message-correlation.md) (correlation state), [ADR-017](ADR-017-channel-based-event-processing.md) (the loop as sole state owner), [ADR-021](ADR-021-service-task-execution-model.md) (the job queue's own durability), [ADR-023](ADR-023-sub-process-and-call-activity.md) (scopes, child instances), [ADR-025](ADR-025-activity-iteration-loop-and-multi-instance.md) (iteration state), [ADR-026](ADR-026-compensation-events.md) (the completion ledger), [ADR-035](ADR-035-adhoc-sub-process.md) (the routing of an Ad-Hoc Sub-Process), [ADR-036](ADR-036-incidents-and-fault-tolerance.md) (incidents) |

This ADR is the **Persistence & State ADR** that ADR-001 and ADR-007 defer to. It decides what a Process
Instance's **durable state** is, **when** it is written, how an instance
**dehydrates** (long waits release their goroutines), how it
**hydrates** (restart recovery, wake-on-trigger), and what
**suspend/resume** means on top — and what keeps **several engines
sharing one store** safe.

## 1. Context & problem

- **The standard prescribes the state machines, not the storage.** BPMN
  2.0 defines the observable lifecycles — the activity lifecycle
  (§13.3.2, the vendored extract
  `docs/bpmn-spec/state-machines/activity-lifecycle.md`: "State
  transitions are observable points where engine MUST persist state,
  emit events, and apply data assignments") and the process lifecycle
  (`process-lifecycle.md`). It is silent on persistence mechanics —
  the storage model is an engine concern, but the **transition points
  are normative**: they are where persisted state must be consistent.
- **The engine's own commitments.** SAD-001, §10: save/restore is P0;
  checkpoints align with lifecycle transitions; on restart the runtime
  queries the Repository for in-flight instances and rehydrates —
  "recovery should be straightforward and bounded, not a fragile
  dance". ADR-001's invariant (ADR-007, §3): a track's
  continuation state is **fully described by position, track/step
  state, Scope data and lineage** — no hidden state on a token object;
  per-node resumable state is reached through a **per-node state
  contract**, never stored on the shared, immutable node definitions.
- **What an engine without this decision lacks.** A long wait parks
  a goroutine on a channel (ADR-017's model): that is cheap, but nothing
  survives a restart, and a UserTask that waits for three days holds
  its goroutine for three days. Nobody can suspend an instance either.
- **The state to capture is spread over the runtime.** An instance's in-flight state spans: the
  scope tree's data ([ADR-010](ADR-010-process-data-model.md) /
  [ADR-011](ADR-011-process-data-flow.md)), the track table, event subscriptions and armed
  handlers (ADR-006, ADR-023), conversation keys (ADR-016), iteration state (ADR-025), the
  arrivals at the joins of every scope (ADR-005, §2.4.1), the trailing tokens of the Complex
  joins (ADR-005, §2.10.1), the completion ledger with its data snapshots (ADR-026), parked human
  tasks and enqueued jobs (ADR-020/021), and open incidents (ADR-036). Deciding **which of these
  is state-of-record and which is derivable** is the heart of this ADR.

## 2. Decision

### 2.1 The checkpoint document — minimal state, derived arming

An instance's durable state is one **checkpoint document**, written
atomically per instance, containing only what cannot be re-derived:

1. **Identity & pin**: instance id, the process reference **version-
   pinned** (latest-at-launch resolution happened at start — recovery
   re-clones the SAME registered version; a missing version fails
   recovery loud).
2. **Status**: the persisted lifecycle status — `Active`, active with
   incidents (ADR-036, §2.5), `Suspended`, or a terminal
   `Completed`/`Terminated`.
3. **The scope tree's data**: every open scope's committed data (path, datum name, the id of its
   item definition, value, state), parent links, which track opened the scope for which
   iteration, and how a scope that is ended from inside ends — the ADR-011 data plane at its last consistent commit. Values serialize
   through the engine's canonical value model (single values, arrays, records, maps — ADR-011);
   an unserializable payload is a **loud checkpoint error**, not a silent skip.
4. **The track table**: per live track — position (node id), the
   track/step state, lineage (fork parentage), and its scope path.
   Tokens are projections (ADR-001) — persisting the track table IS
   persisting the tokens.
5. **Wait descriptors** — the per-node state contract of ADR-007, §3,
   realized as serializable descriptors: a timer's absolute deadline
   and cycle position; a parked human task's id and, for an iteration,
   who may act on it; a message/signal wait's subscription key
   and correlation keys (ADR-016's conversation key-set); an event
   gateway's armed alternatives; partially-complete iteration state
   (ADR-025's counters and collected outputs — for **both** driving
   strategies: a sequential pass's position and collected outputs no
   less than a parallel group's open set, §2.10).
6. **The completion ledger** (ADR-026): entries with their ordinals
   and data snapshots — compensability must survive a restart. When a
   compensation throw is **resolving**, the ledger alone is not the
   state: the document also records the **sweep position** — the
   remaining queue and the entry being undone (§2.10) — because the
   sweep consumes entries out of the ledger as it runs. The handler that
   runs for this entry starts again from its beginning, so what it has
   opened is in none of the items of this list, apart from the child
   instances that it has called (§2.10).
7. **In-flight call linkage**: a parked Call Activity's descriptor —
   the awaited **child instance id**, the call node and, for an iterated one,
   the ordinal of the iteration. The descriptor of an iteration stays until the
   iteration is recorded as completed (ADR-025, §2.13). The child is
   its own checkpoint record carrying the reverse link (parent
   instance id + call node id); §2.10 makes the pair restorable.
8. **What a synchronizing join knows** (ADR-005, §2.4.1), for every open
   scope: of each token at the join, the incoming flow that brought it,
   and whether it is the survivor, which has passed the join and goes on;
   and of each token in the scope, for which Complex joins it is
   trailing (ADR-005, §2.10.1). An open or a dead-lettered incident keeps the
   trailing joins of the token that has failed.
9. **The routing state of an open Ad-Hoc Sub-Process**
   ([ADR-035](ADR-035-adhoc-sub-process.md)): what has completed, what is
   offered, and whether the routing has stopped.
10. **The armed boundary events** (ADR-007, §2.4) with the activity that each
    one guards, **and the timers and conditions of the armed Event
    Sub-Processes** (ADR-023, §2.10) with the open scope that each one guards.
    Of a timer the record holds the deadline, the cycle position and whether it
    has fired for the last time; of a condition its last value. A timer whose
    deadline passed while the instance was away fires at once, and a repeating
    one then waits for its next cycle. A condition that was true in the record
    fires only after it has been false (ADR-006, §2.7). The record also names
    the scopes that an interrupting Event Sub-Process has taken.
11. **The incidents** (ADR-036, §2.5), the dead-lettered ones too, and
    whether the scope in which the step failed is over.
12. **What the instance tells of itself**: when it started, who completed
    each human task and each iteration, and how each iterated activity
    ended.

Everything else is **derived at hydration by re-walking the re-cloned
graph**: how a boundary event or an Event Sub-Process is armed, and in which open
scopes the Event Sub-Processes are armed (in none that an interrupting one has taken,
and in none that is ending), routing tables,
subscriptions re-registered from the wait descriptors, condition
re-evaluation wiring. Node definitions are shared and immutable — they
are never serialized; the registered process (at the pinned version)
is the schema, the checkpoint is the data. The document carries a
**schema version** for forward migration.

### 2.2 Checkpoint policy — the loop writes, transitions gate

- **The loop writes the record, and a record is a consistent cut.** The
  lifecycle state of the instance and its track registry change only on
  the event loop (ADR-001/ADR-017). A token works outside it: it commits the data of its
  step, arrives at a Parallel or an Inclusive join (ADR-009, §2.4) and moves on, and the loop hears
  of it afterwards. So two rules keep a record whole:
  - A record has the data of a step and the position behind the step, or
    neither. Without the data a restore would go on from a step whose result
    is lost; with the data alone it would run the step on the step's own
    result, or a loop would miss its last pass. So no record is taken while a
    step is between its commit and its move, and no step begins to commit
    while a record is read. The end of one iteration counts as such a move.
    A save that finds a step in between follows its end, so steps that are
    over quickly may share one.
  - A record from which a part would be missing isn't written: one branch of
    a fork, a completed activity that can be compensated, a join whose survivor
    has gone on while the absorbed tokens still wait (§2.10), a token that has ended. The
    save waits until the loop has heard the rest. Only the last record of an
    instance doesn't wait, because it shows no tokens.
- **Checkpoints align with observable lifecycle transitions** (the
  normative persist points of §13.3.2):
  - the instance is created or comes to its end;
  - a node is completed, its data outputs are committed, and the token
    moves on or ends;
  - a token begins to wait for a task, a job, a called instance or an event;
  - the scope of a Sub-Process that doesn't iterate is open;
  - a pass of a Standard Loop or an iteration of a Multi-Instance is over, or
    it is decided which iterations run;
  - an incident is raised, or its state changes.

  A data commit outside those (a standalone `DataChange`) rides the
  next transition. Mid-step state (a half-executed service call) is
  **never** checkpointed — a step is atomic between transitions, and
  recovery re-enters the node, not the half-step. Re-enter applies to
  **steps**, not to composite constructs: a construct whose position
  is recorded (§2.1 items 5–9) re-enters only what the recorded
  position says remains — never the whole construct from the top
  (§2.10).
- **Every save is synchronous for the loop.** The
  loop applies the next event after the store has answered. A token that
  reports a step doesn't wait for the save and may begin the next one; a token
  that opens a Sub-Process waits for it. So a crash repeats at most the steps
  since the last save that has arrived (§2.3). An engine without a configured
  Repository writes no checkpoints: a record in its own memory would
  not outlive it. Its instances stay in memory while they wait for an
  event (ADR-007, §2.4).

### 2.3 Effects are at-least-once; state is the record

A checkpoint and the effects around it (outbound messages, worker
jobs, observer facts) cannot be atomic across seams, so the model is
explicit:

- **State (checkpoints) is exactly-once by construction** — one
  writer, one record, replace-on-write with a version check (a stale
  overwrite is a loud error, the split-brain guard).
- **Effects are at-least-once.** Recovery may re-emit an outbound
  message or re-announce a task whose pre-crash send raced the
  checkpoint. The receiving seams already tolerate this: a message
  finds no wait that has already fired (a non-interrupting boundary event or
  Event Sub-Process is the exception, ADR-007, §2.5), the job queue reconciles by
  lock state (ADR-021 owns its own durability and reclaim), the task
  distributor re-announces parked tasks idempotently (the
  announce/take model of [ADR-020](ADR-020-human-interaction-execution-model.md)).
- **Facts are observability, not state** (ADR-013): the observer
  stream is never replayed from storage and never read back to rebuild
  state; recovery emits fresh facts about what recovery did.

### 2.4 Dehydration — the durable half of the long-wait model

ADR-007's in-memory seed (subscription registered → goroutine ends →
fresh track on trigger) becomes the **memory projection of the same
model** this ADR makes durable:

- A track reaching a long wait writes its wait descriptor into the
  checkpoint (§2.2's wait transition), registers the in-memory
  subscription, and stays in its goroutine as long as another part of the
  instance works. When every track is in a long wait and
  every other wait has a holder (ADR-007, §2.4), the whole instance leaves memory: the goroutines and the loop end until a trigger arrives.
- A token that waits at a join is no long wait: what it waits for is
  another token of its instance. So an instance doesn't dehydrate as long
  as one of its tokens waits at a join, also if all others are in long
  waits, and also if nothing is left but such tokens (ADR-005, §2.4.1): no trigger would
  wake it. If nothing but incidents, and tokens at Parallel joins beside them, is left of it, it leaves memory all the same (§2.8).
- The trigger path is unchanged for a resident instance (ADR-006
  delivery); for a released instance the trigger **hydrates first**
  (§2.5), then delivers.
- ADR-007 is the in-memory statement of this section — one model, two
  residency levels.

### 2.5 Hydration & recovery

- **Wake-on-trigger**: an arriving trigger for a non-resident instance
  loads the checkpoint, re-clones the pinned process version, replays
  the derivation walk (arming, routing), respawns tracks at their
  recorded positions, then delivers the trigger through the normal
  path. Hydration is the same code path recovery uses for one
  instance.
- **Restart recovery**: a starting engine lists the claimable instances
  (§2.8) and hydrates each of them. One that waits for an event leaves
  memory again (§2.4).
- **Recovery semantics per wait kind**: an **overdue timer** fires
  once, immediately (missed cycle repetitions collapse into one firing
  — recovering yesterday's every-5-minutes timer must not fire 288
  times); a **parked human task** is re-announced through the
  distributor, and its completion follows the normal path; a **message/signal wait**
  re-registers its subscription — a message that arrived while the
  engine was down waits at the broker, if the broker outlives the engine
  (§2.8), and a signal thrown then is missed; a **condition** goes on from
  its last value (§2.1, item 10); an
  **in-flight job** is enqueued again under its recorded id, because
  a queue in memory ends with the engine; where the queue has survived
  by its own contract (ADR-021), the id tells the worker and the
  dispatcher that the job is the same, and a report on either copy
  resumes the recovered node.
- Recovery failures are loud and per-instance: one corrupt checkpoint
  or missing process version marks THAT instance failed-to-recover
  (observable, operator-visible) and never blocks the rest.

### 2.6 Suspend & resume — the operator surface on top

- **Suspend (per instance)**: stop dispatching new steps; in-flight
  steps run to their next transition (quiesce, bounded by the step
  granularity of §2.2); checkpoint; mark `Suspended`; release the
  runtime state (a suspended instance is a dehydrated instance with a
  status that refuses triggers). Triggers arriving while suspended go
  back to the broker (messages, §2.8) or are held by their seams
  (timers re-arm on resume relative to their absolute deadlines; human
  tasks stay taken/announced but completion is refused until resume).
- **Resume**: hydrate (§2.5) + status back to `Active` + deliver
  whatever is due (overdue timers fire once, §2.5).
- **Engine-level pause** (the whole runtime) is the same quiesce
  applied to all resident instances; it fills the reserved
  `Paused`/`Resumed` observability slots (ADR-013). Suspension is
  state (it survives a restart); pause is runtime posture (it does
  not).

### 2.7 The Repository is one port among peers — the storage composition rule

The Repository is **the engine's instance-checkpoint port, nothing
more** — one narrow port among peers, not the system's persistence
facade. The rule generalizes across every storage-backed module:

- **One port per consumer.** Each subsystem defines its own
  domain-shaped storage port: the engine's checkpoint store (this
  Repository), a durable job store of the dispatcher
  (ADR-021 owns its queue), the DataStore port, an AuthN/Z plugin's
  own store. No port serves two masters, so no
  port ever needs generic query/DDL surface — a "universal Repository"
  would degenerate into either an unqueryable blob store or a
  homemade data-definition language (§4).
- **The shared thing is the backend handle, and it is the user's.**
  Storage-backed modules accept their backend handle at construction
  (a `database/sql` handle, a driver pool, a document-store client) —
  the stdlib and driver ecosystems ARE the "db connector", the engine
  never wraps or owns one. One handle, created by the embedder, feeds
  the engine's checkpoint store and any plugin's store alike — the
  existing composition rule promoted from adapters to all storage
  users ([ADR-003](ADR-003-module-layout.md), §4.4: no cross-module
  imports; the user composes shared resources at construction time).
- **Namespaced schemas, per-module migrations.** Every storage-backed
  module owns a namespaced slice of the shared database (a schema or
  table prefix) with its own embedded migrations — DDL and dialect
  live inside the module's storage implementation, where they are
  legitimate; the engine core stays storage-blind (the SAD-001, §3
  G2 dependency posture — the zero-config engine keeps its in-memory
  defaults with no database anywhere).
- **The `Migrator` capability** (optional, one method: prepare your own
  objects) lets the Repository create its schema: `Run` calls it after
  the extensions have started and before the engine registers its group
  and looks for instances to recover. An error aborts the start. The
  engine calls it for the Repository only; a data store prepares its
  objects when it is started (ADR-002, §4.8).
  There is never a core DDL framework.

- **Every record names its tenant — the tenant-linkage principle.**
  Tenants partition **data ownership**, orthogonally to §2.8's engine
  groups (which partition work): every instance — and, through its
  checkpoint, all its data — belongs to exactly **one tenant**, while
  one engine MAY serve many tenants. An instance with no tenant
  configured belongs to the **default tenant**, so single-tenant
  embedders stay configuration-free. The default is **designated, not
  named**: the tenant registry marks exactly one tenant per engine
  group as the default (a flag under a uniqueness guarantee), never a
  reserved id — a magic id could collide with an operator-chosen one.
  Storage-backed modules keep a
  **tenant registry** (a tenants table in their namespaced schema) that
  instance records reference. This layer guarantees only that the linkage is durable, because
  adding a tenant column to an adapter that is in use is a breaking migration. It gives
  tenants no API, no isolation and no lifecycle (§5).

The Repository itself has only what this model needs: the `Suspended` status; a **record version
for compare-and-set** saves (the §2.3 split-brain guard) plus the §2.8 ownership lease, the
engine's **group** (§2.8 — listing is group-scoped) and the instance's **tenant** on the record
(an empty one means the default tenant, and the store resolves it); the checkpoint document as an
opaque, schema-versioned byte payload (the serialization model is the engine's, the storage's job
is bytes); listing filtered by status and ownership. History stores, inboxes and pagination are
no part of it.

### 2.8 Many engines, one store — cluster-safe locking

Several engine processes MAY share one database. This layer owns the
**correctness** of that sharing; the *distribution* of work is no part of it (§5). The model:

- **Engines are partitioned into named groups.** The group is part of the
  engine's configured identity (engine id + group name), not of the storage
  wiring: every record an engine creates carries its group, and the recovery
  listing and wake-on-trigger claims are **group-scoped** — an engine never
  sees, let alone claims, another group's instances. A cluster is therefore the
  set of engines sharing one store under one group name; several clusters MAY
  share one database without interference. An engine with no configured group
  forms a **single-engine group under its own engine id** — clustering is
  **explicit, never accidental**: only engines deliberately sharing a group name
  form a cluster, and accidental co-tenancy of one database is inert (no
  cross-claims). The engine id is therefore a stable, operator-chosen identity —
  which it already is: it names the lease owner. The zero-config posture stays
  configuration-free: a restarted engine, keeping its id, recovers its own
  instances without naming a group. The store keeps a **group registry**
  alongside the records: the first engine of a group establishes it
  (idempotently), records reference established groups only, and an engine MAY
  be configured to join an **existing** group only — a join asserted against an
  absent group fails loud at startup, turning the typo that would otherwise
  silently mint a fresh partition into a refusal. Deployment parity (below)
  becomes a per-group contract — parity is owed within a group, never across
  groups.
- **Instance ownership is a lease.** An engine claims an instance
  before running it (at start, hydration, or wake-on-trigger): a
  per-instance lease record — owner engine id + incarnation, expiry —
  written with the same CAS discipline as the checkpoint. The lease is a
  part of the instance's record, so a save of either is one write.
  Every claim raises the incarnation in the record by one, whoever
  claims, and every save of the claimer carries it: two runs under one
  engine id are told apart too. An engine **holds** an instance while the
  lease names it.
- **A lease is renewed while the instance is in memory** and has not come to its
  end; from then on only the last save is written (below). Every
  checkpoint write renews it. If nothing is written for a third of the
  lease window, the engine renews the lease alone, without a new
  checkpoint, so a step longer than the window doesn't lose the
  instance. If the store has failed to take the last checkpoint, the renewal
  writes a checkpoint. A renewal that fails is repeated after another third; one
  that is refused is a refused save (below). A write is *refused* if the
  store answers that the version of the record has changed; it *fails*
  if anything else goes wrong.
- **A lease is released when the instance leaves memory** and is not finished.
  It leaves memory when it dehydrates, when it is suspended, and when nothing
  but incidents, and tokens at Parallel joins beside them, is left of it. The record then names no owner
  and keeps the incarnation. A finished instance keeps its last owner in the
  record: nobody can claim it, and the record tells who finished it.
- **CAS is the fencing token.** Every checkpoint save carries the
  record version AND the owner's lease incarnation, so a zombie engine
  (paused VM, network partition survivor) can never overwrite the new
  owner's state. An expired lease that nobody has claimed is still the
  engine's: the next save renews it.
- **A refused save makes the engine read the record.** The first line
  that fits decides:

  | Case | What the engine does |
  |---|---|
  | the record is gone or has another incarnation | the instance is **lost** |
  | the record has the same incarnation and is finished: the last save arrived, and only its answer did not | reports the end |
  | the record has the same incarnation and is not finished: an earlier save arrived, and only its answer did not | takes the version of the record and saves again, once; after that the next save decides |
  | the record cannot be read | goes on, and the next save decides |

  The end of an instance is reported after its last save. If the save is
  refused and the instance is lost, nobody is told that it finished here.
- **A last save that fails is repeated while the lease is valid.** Until the
  save arrives, the instance counts as running: no other engine can claim it,
  and whoever waits for it goes on waiting. The engine stops repeating at the
  first of these:

  | Case | What is reported |
  |---|---|
  | the save has arrived | the end |
  | the save is refused | what the table above says |
  | the lease in the record has expired, or, if no save has ever arrived, one lease window has passed since the first attempt | the end, with an error of its own class that says it is not saved |
  | the engine is being stopped | the same, after the attempt under way |
  | the state cannot be written at all, because a value in it is not serializable | the same, after one attempt |

  An end that is not saved is an end for this engine only. The record still
  says that the instance is running, so an engine of the group may claim it,
  repeat its last steps and report its end again (§2.3). The error tells the
  host that this may happen. The repetitions end with the lease although the
  engine could still renew an expired one, because whoever waits must not wait for
  as long as the store is down. A caller of such an instance goes on as after any
  other end.

- **A lost instance is dropped, not terminated.** It is alive in the
  store, so the engine that lost it cancels its running steps, writes
  nothing more, gives up the waits it held, and starts no compensation
  and no error handling. It doesn't withdraw the human tasks and
  doesn't terminate the called instances: both belong to the new owner
  now. A step that ignores the cancellation runs to its end, and its
  result is dropped.
- **Whoever waits for a lost instance is told.** Waiting for its completion,
  canceling it, and acting on its tasks or incidents through the engine that
  lost it return an error of its own class that names the present owner, if
  there is one. The host reads the outcome from the store, or asks that owner by
  its own means. The state of such an instance is `Detached`: it is over for
  this engine only. An instance that has left memory here is not lost when
  another engine takes it: its state and its waits stay, and they may still
  bring it back. It is lost when the record is finished or gone. Waiting for the
  completion of such an instance looks at the record once in a lease window and
  returns the same error in both cases, since this engine cannot tell when the
  other one will finish.
- **Claim-first wake semantics.** Recovery listing returns unowned or
  lease-expired instances only, and of these only such as have not ended
  and are not `Suspended`. A trigger claims before it hydrates, and
  the first line that fits the record decides:

  | The record | Outcome |
  |---|---|
  | the instance is finished or gone | no claim; the instance is lost here |
  | another engine holds the instance by a valid lease, or it is a called instance and this engine is not the owner of its unfinished caller | no claim. A timer stays and is tried again later. A message goes back to the broker, and the engine gives this wait up (below). A signal is dropped with a warning. A task action and an operator's request are refused with an error that names the owner |
  | the wait that fired is no longer in it | no claim; the engine gives this wait up |
  | it is a called instance and its caller is finished | the engine finishes the interrupted cascade (§2.10); the instance is lost here |
  | no owner, an expired lease, or a lease of this engine | the engine claims and hydrates |
  | it changes between the reading and the claim | the engine reads it again and decides anew |

  A wait is still in the record if the same track stands at the node that
  waits for this event and, for a timer, with the same deadline. If the
  wait isn't there and nobody has claimed the instance since this engine
  ran it, the engine's own last save has failed. The wait isn't gone
  then: the engine claims the instance, which goes on from the record
  and repeats its steps since (§2.3). Several
  engines may hold the same wait, since each one that has had the
  instance armed it: the first claim wins, and the others find out by
  this table. None of the refusals is a failure of the instance.
  The second half of the second row keeps a call tree on one engine
  (§2.10): the engine that owns the caller has had the called instance as
  well, so it has the same wait. An engine that
  wakes an instance it has just dehydrated waits for the end of its own
  last save first.
- **A message belongs to the engine that has the instance.** A message has
  one receiver (ADR-006, §2.1), and its sender is told of no refusal: the
  broker has accepted the message already. An engine that has had the instance
  before may still be subscribed for it, and the broker may choose that engine.
  So an engine that is given a message for an instance it may not claim, or for
  a wait that is over, first ends its subscription and then publishes the
  message again. The broker gives it to the engine that has the instance, or
  keeps it until that engine subscribes. There is one copy of the message at
  any time, so nothing fires twice because of it. A message whose wake is
  interrupted by the stop of the engine is returned as well. If a wake fails for
  another reason, for example because the store does not answer, the failure is
  reported and the message is lost. Three consequences are accepted:
  - the message may be received after one that was sent later;
  - it is lost if the engine crashes between taking and returning it, as any
    message is that an engine has taken and not yet recorded;
  - the engine that gave the wait up no longer stands in for the owner. If the
    owner crashes, the instance is found by the listing of a starting engine, or
    by another wait that is still held for it.

  The engines of a group therefore share one message broker. This is the
  operator's contract, as deployment parity is.
- **A signal is not returned.** It is given to everyone who waits for it when it
  is thrown, and nobody keeps it (ADR-006, §2.4). The engine that has the
  instance receives the signals of its own reach.
- **A claim that comes to nothing is given back.** If the instance
  cannot be rebuilt after the claim, the engine releases the lease, so
  that another one may try. A call tree is claimed whole before any
  instance of it is rebuilt. If a claim or a rebuild in it fails, the
  engine drops the instances of the tree that this attempt has rebuilt
  and releases all that it has claimed.
  An engine that is being stopped brings no instance back: the stop would
  end the instance, and another engine can go on with it.
- **Orphan recovery is lease expiry.** A crashed engine's instances
  become claimable when their leases lapse — no coordinator, no
  membership protocol; the store's CAS is the only synchronization
  primitive this layer needs. An engine lists the claimable instances
  when it starts and once more one lease window later, because the
  leases of an engine that has just crashed, itself included, are still
  valid at the first listing. It skips those it already has, unless
  another engine has claimed one since: the waits that this engine still holds
  for it may be over. Lease reclaim
  is observable (an operator-visible fact naming both engines).
- **A step may still run twice.** Without a connection to the store an
  engine goes on working and learns of the loss from its first refused
  save; until then the new owner may repeat its last steps. This is the
  at-least-once rule of §2.3. Stopping at the end of the lease instead
  would stop a single engine at every long outage of its database.
- **The clocks of a group agree** much closer than the lease window: the
  expiry is written by one engine and judged by another. They also use the
  same lease window. Both are the operator's contract, as the next rule
  is.
- **Deployment parity is the operator's contract.** A checkpoint pins its
  process version (§2.1); an engine can only claim instances whose pinned
  version it has registered — a claim against an unregistered version is refused
  loud before it is made, for that instance only. The engines don't
  hand definitions to one another (§5).

### 2.9 Observability

Recovery and residency are operator-relevant, low-volume milestones:
hydration/dehydration and suspend/resume/recovery emit instance-scoped
facts at lifecycle volume (never per-checkpoint — a checkpoint
accompanies an already-observable transition; a per-checkpoint fact
would double the stream for zero information). The exact
kinds, phases and details follow ADR-013's open taxonomy
and masking rules (names and counts, never payload values).

### 2.10 Composite constructs capture faithfully — child instances are durable

The §2.1 document is only as good as its coverage: a construct whose
runtime position lives outside the re-cloned graph and outside the
document restores **wrongly by omission** — the instance returns
looking healthy and re-executes or abandons work, which is worse than
a refusal because nothing signals it. Hence the rule set:

- **Faithful capture is the norm.** Every composite construct the
  engine runs — a composite scope with the joins in it, sequential and parallel
  multi-instance iteration, a Standard Loop, an Ad-Hoc Sub-Process, a resolving
  compensation sweep, an in-flight Call Activity — records its position in the
  checkpoint document (§2.1 items 5–9), and hydration rebuilds the
  construct **at that position**: a half-complete iteration resumes at
  its next pass with its collected outputs, a mid-sweep compensation
  continues with the remaining queue, a composite body whose child
  scope had drained resumes its host exactly once. Restore doesn't
  repeat work that the record shows as completed; a step completed after
  the last save runs again (§2.3). A running compensation handler is
  the one exception: it starts again as a whole (below). No construct keeps
  a record from being written: only data that can't be read or serialized
  (§2.1 item 3) does, and loudly.
- **A join goes on from where it stood.** What a restored token at a
  join does follows from the record:

  | The record says | After the restore |
  |---|---|
  | the token is the survivor | it goes on into the join node and doesn't wait again; so does the retry of an incident of a survivor |
  | the token is trailing for this join | it is consumed (ADR-005, §2.10.1) |
  | any other token | it arrives again by its recorded flow, and the join decides by its usual rule |

  Everything in this table belongs to one scope. A token of one iteration
  goes back to the join of this iteration and counts in no other.

  An incident at a join node is always that of a survivor, because an
  arrival can't fail. No join that looks for tokens still on their way
  decides before all tokens and incidents of the record are back.

  **A record shows a firing whole or not at all:** either all tokens of
  the join wait, or there is the survivor and none of the absorbed ones.
  Anything between would leave a token waiting for a branch that has
  already come.

  A compensation handler that runs when the record is written starts
  again from its beginning (§2.1, item 6), so its joins are empty then.
  The record therefore leaves out the scopes that the handler has opened,
  with their data, tokens and incidents and with the boundary events and
  Event Sub-Processes that are armed in them. It names the child instances that
  the handler has called, its own call included, and the restore cancels
  them before the handler starts again: the handler calls anew, and no
  child is left without a caller.

  **A record of an earlier engine** has none of this. A token at a join
  then takes a *free* incoming flow: one by which nothing else can still
  come, no live token, no open or dead-lettered incident, and no boundary
  event of an activity that still runs. There must be exactly as many
  free flows as tokens at the join; at an Inclusive join there may be
  more, because a branch that nobody takes doesn't change its decision.
  Otherwise the restore fails with an error that names the join. It fails
  too whenever a token waits at a Complex gateway with `requiredFlows`:
  there the number may match and the flow still be the wrong one. Only the
  attempt of a retry can be told as a survivor: an open incident names it,
  and it takes no flow. Such a
  record can't tell either which tokens are trailing: a branch that comes
  later counts there as a first one. It
  may also hold a token that a scope left behind at a Parallel join when it
  ended; such a token is dropped if no scope is open under its path.
  Nor does such a record hold the timers and conditions of the Event
  Sub-Processes and the last value of a boundary event's condition. They
  begin anew: the timer counts from the restore, and a condition that is
  true fires. It doesn't name the interrupted scopes either, so the Event
  Sub-Processes are armed there again. It may also lack the ids of the item
  definitions: a datum then gets a new id, and what looks for it by the id
  doesn't find it. The restore fails if the record has a call of an iterated
  activity and doesn't tell which iteration has made it.
- **Child instances are durable, symmetrically linked.** Every
  instance the engine runs — root or called child — checkpoints under
  the same repository, the same engine group and the same discipline;
  a child is never a volatile appendage of its parent. The parent's
  record carries the call descriptor (§2.1 item 7), the child's record
  carries the reverse linkage, and recovery restores **both ends**:
  the parent re-establishes its completion watch on the recovered
  child, for the iteration that the descriptor names, and the child's terminal outcome reaches the restored parent
  exactly as it would a resident one. The cancel cascade (a caller's
  termination terminates the child) survives the restart with the
  re-link.
- **A missing counterpart fails loud — a child instance is state, not
  an effect.** The at-least-once posture (§2.3) covers *effects*; a
  child instance is recorded state, and duplicating one is designed
  out. A restored parent whose awaited child record does not exist —
  or a child whose parent vanished — fails its restore loudly (the
  per-instance recovery failure of §2.5), never silently re-launches
  the call. Only a call of a running compensation handler is made again,
  after the first child has been ended (above).
- **A call tree recovers as a unit — recovery affinity.** A
  parent and the children it awaits are one recoverable unit: an
  engine that claims a parent claims that parent's recorded call tree
  in the SAME sweep, transitively, and **recovery never revives a
  child on its own** — recovery reaches a child only through its caller's
  claim. Two engines of one group can
  therefore never split a call pair between them — the split that
  would leave a correctly-recovered parent unable to re-link a
  correctly-recovered child, failing a restore that nothing is
  actually wrong with. Affinity is a **claiming rule, not a
  distribution policy**: which engine gets the tree is still whoever
  reaches it first (§2.8's claim-first semantics, the group scoping
  unchanged); only the *granularity* of a claim grows from an instance
  to a call tree. A child whose lease is genuinely held elsewhere
  (a live engine still running it) is not claimable and the parent's
  recovery fails loud as above — affinity removes the self-inflicted
  split, not the legitimate conflict. A claimable child whose caller
  another engine holds is left to that engine. This is the usual state of
  a child that waits outside memory, not a failure.

  A child whose caller is **terminal** is therefore not revived
  either: a parent completes only after its call returns, and a
  terminating parent terminates its children, so a terminal caller
  with a live child is an **interrupted cancel cascade** (ADR-023,
  §2.7). Recovery, or a
  trigger that fires for such a child, **finishes the cascade** if the
  child is claimable — it claims the child, writes its terminal record
  and reports it — rather than reviving an instance whose outcome has no
  consumer, or leaving a permanent resident of every listing.
  Never silent, either way.

  **Not decided here:** re-linking a parent and child that live on
  DIFFERENT engines — a remote child handle, cross-engine completion
  delivery and cancel cascade. That is a distribution concern (§5); affinity's contract is
  that a healthy group never *needs* it.

## 3. Grounding

| Claim | Source |
|---|---|
| Transitions are the normative persist points ("engine MUST persist state" at transitions) | the vendored extract, `state-machines/activity-lifecycle.md` (BPMN §13.3.2, Fig. 13.2) |
| The process-level lifecycle recovery re-enters | `state-machines/process-lifecycle.md` |
| Save/restore is P0; checkpoint-at-transition; bounded recovery | SAD-001, §10 |
| Track state = position + state + scope data + lineage; per-node state contract; immutable shared definitions | ADR-007, §3 |
| The loop as sole owner of instance state (the consistent-cut premise) | ADR-001, ADR-017 |
| Correlation keys, the routing of a message | ADR-014, ADR-016 |
| The job queue's own durability, lock reclaim | ADR-021, §2.4 and §2.7 |
| A join keeps its arrivals on the node, apart for every scope | ADR-005, §2.4.1; ADR-009, §2.4 |
| An incident is durable | ADR-036, §2.5 |
| The completion ledger must survive (compensability of completed work) | ADR-026, §2.7 |
| The BPMN standard is silent on storage mechanics | no clause governs persistence in §13–§14; the extract covers only the state machines |
| Instance-level distribution rides sticky ownership + persistence rehydration | SAD-001, §13 |
| Composition at construction; no cross-module imports | ADR-003, §4.4 (the depguard-enforced rule §2.7 promotes) |

## 4. Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. **Event sourcing** — append-only fact/command log, state rebuilt by replay | perfect audit; natural history | replay demands deterministic re-execution, which service tasks, scripts and external calls break; unbounded recovery time; the observer stream would become load-bearing state, inverting ADR-013 | ❌ rejected — checkpoints are bounded and "not a fragile dance" (SAD §10); the fact stream stays observability |
| B. **Persist everything** incl. derived arming/routing | hydration = pure load, no derivation walk | duplicates what the immutable graph already encodes; every arming change becomes a schema migration; bigger documents, more drift surface | ❌ rejected — minimal state + derivation keeps the checkpoint stable across engine evolution |
| C. **Goroutine release first, durability later** (pure ADR-007 now) | quick memory win for huge waiting populations | rewires the same wait bookkeeping twice; invents an ephemeral wait-state shape the durable model would redefine; resume path never exercises recovery | ❌ rejected — the wait descriptor is designed once, durably |
| D. **A universal Repository** serving every module's persistence (engine state, authz, jobs, history through one interface) | one seam to learn | irreconcilable data shapes force generic query/DDL surface — a homemade data-definition language and de-facto ORM; every consumer's schema churn becomes interface churn | ❌ rejected — one narrow port per consumer (§2.7) |
| E. **A shared db-driver seam in core** (modules speak SQL through an engine-owned connector) | full query power per module; one connection story | picks a storage paradigm for everyone (non-SQL backends become second-class); the zero-config in-memory engine becomes the special case; core inherits a dialect against the SAD G2 posture; and the ecosystem already ships the connector (`database/sql` + drivers) | ❌ rejected — the handle is the user's, shared at construction (§2.7) |
| F. **Checkpoint snapshot + derived arming + per-node wait descriptors** (chosen) | one writer; bounded recovery; ADR-007 becomes a projection | requires the serialization discipline of §2.1 (canonical values, loud on unserializable) | ✅ chosen |
| G. **One lease per engine** instead of one per instance: a single renewal keeps everything the engine has | one small write per window, whatever the number of instances | every claim and every fenced save has to join two records; changes the port that every store implements | ❌ rejected — the port stays as it is |
| H. **Keep the lease of a dehydrated instance** and renew it from outside memory | a wake never meets another owner; a crash of the holder is seen by its expiry | a thousand waiting instances cost a thousand writes per window, which is what dehydration avoids | ❌ rejected — the lease is released, and the claim decides who wakes |
| I. **Follow a lost instance** and report its outcome to those who wait for it here | the host needs no second place to ask | a link between engines, which this ADR doesn't decide (§5) | ❌ rejected (owner) — an error that names the present owner |
| J. **Let a lost instance run on**, with its saves refused | nothing to stop | the rest of the process runs twice and not only the last step; the host is told `Completed` by an engine whose work was thrown away | ❌ rejected (owner) |
| K. **Keep a message for an instance of another engine and try again**, as with a timer | the wait stays held here too | an instance with an armed Event Sub-Process never leaves memory, so the message would wait here for as long as the instance runs there; it is lost if this engine crashes meanwhile | ❌ rejected |
| L. **An acknowledgement in the `MessageBroker` port** | the broker itself repeats what was not processed, also after a crash | every broker of the users has to change; simple ones have no such notion | ❌ rejected |
| M. **Report an end that is not saved at once, with the error** | no delay | a failure of the store that lasts a second makes another engine repeat the last steps | ❌ rejected |
| N. **Save the progress between two waits behind the work**, in batches | less load on the store | a crash repeats every step since the last batch, and the host can't tell which; a service that has been paid for is called again | ❌ rejected — every node asks for its save at once, and only steps that end together share one |
| O. **Hydrate a waiting instance only when its trigger comes**, also after a restart | a start with many waiting instances is quicker | the waits of a crashed engine are in its records only, so nobody would hear the trigger | ❌ rejected — a starting engine hydrates all and lets them go again |

## 5. What this ADR doesn't decide

- **Distribution of work**: sticky routing, rebalancing, signals for a whole cluster, the
  sharing of definitions (SAD-001, §13). This ADR makes engines that share a store **safe**; it doesn't
  make them **cooperate**.
- **Orphans while an engine runs.** A running engine doesn't
  take over the instances of a crashed one; the next engine that starts
  does. A search at intervals would also find every dehydrated instance,
  which has no owner either, and would need a way to tell the two apart.
- **History and audit.** The record holds what an instance needs to go on. The record of an
  instance that is over holds its final state, not its history. The observer stream is the audit (ADR-013).
- **Migration of an instance to another version of its process** (#95). The record pins the
  version.
- **Tenants beyond their linkage** (§2.7): their API, isolation and lifecycle.
- **Incidents across instances** (#80). An incident is durable in the record of its instance,
  except one inside a running compensation handler (§2.10). An incident can't be found without
  reading the record of its instance.
- **The order of arrival at a join.** The record doesn't keep it. If several tokens have come
  by one flow, a firing after a restore may take another one of them than it would have taken.
- **The nesting of the compensation ledger.** The ledger of a completed child scope is folded
  into the entry of its parent (ADR-026, §2.1). The record flattens it into siblings by their
  ordinals. This keeps the reverse order in which a sweep runs, and the display names. After a
  restore a former child is compensated on its own, not with its parent.

## Document History

| Version | Date | Author | Change |
|---|---|---|---|
| v.9 | 2026-12-29 | Ruslan Gabitov | **Draft.** **§2.1, item 8, and §2.10: the record keeps what a synchronizing join knows**: the incoming flow of a waiting token, the survivor, and which tokens are trailing. Without it a restart left steps out in silence, ran them twice, or left the instance waiting forever. §2.10 also says how a record of an earlier engine is read. **§2.1, item 3: the record keeps the id of the item definition of a datum**, because operations find their data by it. §2.10: what a record of an earlier engine lacks of it. **§2.1, items 9 to 11: the record also holds the state of an Ad-Hoc Sub-Process, the armed boundary events and Event Sub-Processes, and the incidents**; the text counted them as derived or left them out. **§2.10: a record leaves out what a running compensation handler has opened; the handler starts again, and the instances that it has called are canceled.** **§2.2: which records are not written because a part would be missing**; the text said that all state changes on the loop. A record lies between two steps: it has the data of a step and the position behind it, or neither. §2.4: a token that waits at a join keeps its instance from dehydrating. §1: the state before this ADR is told as the past. **§2.2: a save follows the end of every node, and every save is synchronous**; the engine saved only when a token began to wait or ended, so a crash repeated all steps since. The write-behind mode and the lazy recovery (§2.5) are rejected alternatives now: N and O in §4. §5 says what the document doesn't decide and holds no plans. |
| v.8 | 2026-12-29 | Ruslan Gabitov | Accepted. **§2.2: an engine without a configured Repository writes no checkpoints.** **§2.7: when `Migrator` is called, and for which extension.** **§2.8: the recovery listing leaves out suspended instances.** |
| v.7 | 2026-12-27 | Ruslan Gabitov | Accepted. §2.8: a message for an instance of another engine goes back to the broker; v.6 dropped it and relied on a repetition by the sender, who isn't told. A last save that fails is repeated while the lease is valid, and an end that could not be saved is reported with an error; v.6 made one attempt and reported the end as any other. A signal is dropped, not repeated. The engines of a group share one message broker. §2.3: correlation routes a message and doesn't recognize a repeated one. §2.5 and §2.6 no longer count on a sender that repeats a message either. |
| v.6 | 2026-12-27 | Ruslan Gabitov | Accepted. §2.8 decides what v.5 left open about the ownership of an instance: when a lease is renewed and released, what a refused save means, what happens to a lost instance and to those who wait for it (the state `Detached`), when a trigger may claim, and the second listing after a start. §2.10: a claimable child whose caller another engine holds is no failure; a trigger finishes an interrupted cancel cascade as recovery does. §4: alternatives G to J. §5: the search for orphans while an engine runs. §2.5: a recovered job is enqueued again under its id. References to other documents lose their versions. Motivated by #405: two engines on one store could run one instance at the same time. |
| v.5 | 2026-08-09 | Ruslan Gabitov | **Accepted** (landed via SRD-087: the unconditional child rule, the transitive claim, the finished cascade; make ci green, diff-coverage 96.3%). §2.10 gains **recovery affinity**: a parent and the children it awaits are ONE recoverable unit, so an engine claiming a parent claims its recorded call tree transitively in the same sweep, and an engine meeting a child first defers it to the parent's claim. This closes the multi-engine split that left a correctly-recovered parent unable to re-link a correctly-recovered child (#308): the failure was self-inflicted by claim granularity, not by anything wrong with either instance. Affinity is a claiming rule, not a distribution policy — §2.8's claim-first semantics and group scoping are unchanged, only the granularity of one claim grows. A child whose lease is genuinely held by a live engine stays unclaimable and the loud refusal stands. Cross-engine re-link proper (remote child handles, cross-engine completion and cancel) is explicitly NOT decided here and stays a §5 distribution concern. Implementation by the accompanying SRD. |
| v.4 | 2026-08-06 | Ruslan Gabitov | **Composite-construct fidelity** (new §2.10, motivated by the capture-deferral stopgap and its silent siblings): faithful capture is the norm — a composite scope, sequential/parallel multi-instance, a Standard Loop, a resolving compensation sweep and an in-flight Call Activity all record their position in the document, and hydration rebuilds each at that position (never re-executing completed work); the deferral posture is retired (refusal remains only for unserializable data, loud). **Child instances are durable and symmetrically linked**: every instance — root or called child — checkpoints under the same repository/group; the parent records the call descriptor, the child the reverse linkage; recovery restores both ends (completion watch re-established, cancel cascade survives); a missing counterpart fails the restore loud — a child instance is state, not an effect, so duplicating one is designed out. §2.1 grows: item 5 covers both iteration strategies, item 6 adds the sweep position, new item 7 the call linkage; §2.2 clarifies re-enter applies to steps, not recorded composites. New §5 deferral: ledger nesting fidelity (flattening preserves sweep order; nesting/names cosmetic); the incident-store deferral refreshed to current truth — incidents are durable per instance since the incidents landing, what stays deferred is the cross-instance queryable surface. |
| v.3 | 2026-08-04 | Ruslan Gabitov | Two partitioning principles, motivated by the first durable Repository adapter (postgres) — partitioning must be in the port's contract before a second implementation freezes it. **Engine groups** (§2.8): the group is part of the engine's configured identity (not storage wiring); records carry their creator's group and the recovery listing / wake claims are group-scoped, so several clusters may share one database without interference; an unnamed engine forms a single-engine group under its own id — clustering is explicit opt-in, never accidental (zero-config restart recovery unchanged); deployment parity becomes a per-group contract. **Tenant linkage** (§2.7): tenants partition data ownership orthogonally to groups — one instance belongs to exactly one tenant, one engine may serve many; unspecified → the default tenant (flag-designated in the registry, exactly one per engine group — never a reserved id); storage keeps a tenant registry (tenants table) that records reference; only the durable linkage lands here — tenant-scoped APIs, enforcement and lifecycle are a future Multi-tenancy ADR (new §5 deferral). §2.7's skeleton-growth list adds the group and the tenant to the record. |
| v.2 | 2026-07-27 | Ruslan Gabitov | References updated: ADR-007 authored in full and Accepted (the in-memory dehydration & wake-on-trigger mechanism this ADR's §2.4/§2.5 delegated to), so the references in *Refines* and in §3 now lead to it. No content change to the durable model. |
| v.1 (Accepted) | 2026-07-27 | Ruslan Gabitov | Accepted with the first landing slice (the accompanying checkpoint/recovery SRD): the checkpoint document, the grown Repository (CAS + lease), consistent-cut capture, restart recovery with re-enter semantics and the recorded-deadline timers — all proven live, incl. the §2.8 fencing (a zombie engine's saves rejected) and the ADR-005-style incremental plan: dehydration/wake-on-trigger and suspend/resume ride the remaining slices. One §2.8 sharpening surfaced by the landing: deployment parity covers ELEMENT IDENTITY too — recovery requires stable node ids across engines (pinned ids or a serialized model). |
| v.1 | 2026-07-26 | Ruslan Gabitov | Initial draft — the deferred Persistence & State conception: one checkpoint document per instance (identity + pinned version, status incl. `Suspended`, scope-tree data, the track table, per-node wait descriptors, the completion ledger; armed/routing state derived at hydration, never stored; schema-versioned, loud on unserializable values); the loop's consistent-cut checkpoint at the normative lifecycle transitions with a pluggable write mode; exactly-once state / at-least-once effects (correlation dedup, job-queue reclaim, idempotent re-announce); dehydration as the durable half of ADR-007's model (one model, two residency levels); wake-on-trigger hydration = single-instance recovery, per-wait-kind semantics (overdue timers fire once, tasks re-announce, subscriptions re-register); suspend/resume as status over the same machinery, engine pause filling the reserved observability slots; the Repository grows CAS + `Suspended` + opaque schema-versioned payloads. Event sourcing, persist-everything and hydration-before-durability rejected. The storage composition rule: the Repository is the checkpoint port only — one narrow port per storage consumer, the backend handle user-owned and shared at construction (no universal Repository, no db-driver seam in core — both named rejected alternatives), namespaced schemas with per-module migrations and the optional `Migrator` capability. Cluster-safe sharing (§2.8): per-instance ownership leases with CAS fencing, claim-first wake, lease-expiry orphan recovery, loud deployment-parity refusals — safety here, work distribution deferred to the Distribution & Scale ADR. Implementation rides the accompanying SRDs. |
