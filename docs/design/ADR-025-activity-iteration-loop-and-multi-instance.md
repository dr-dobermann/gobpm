# ADR-025: Activity Iteration: Standard Loop & Multi-Instance

| Field | Value |
|---|---|
| Status | Draft |
| Version | v.5.1 |
| Date | 2026-08-17 |
| Owner | Ruslan Gabitov |
| Refines | [SAD-001](SAD-001-vision-and-architecture.md), §5 and §15.3, [ADR-023](ADR-023-sub-process-and-call-activity.md) (the execution-scope model this reuses), [ADR-018](ADR-018-boundary-events-and-activity-interruption.md) (boundary catch for thrown behavior events), [ADR-017](ADR-017-channel-based-event-processing.md) (the single-writer execution model §2.12–§2.13 extend), [ADR-006](ADR-006-events-and-subscriptions.md) (event throwing/catching; §2.9 in-instance delivery, whose processor-identity seam §2.13 moves) |
| Related | [ADR-007](ADR-007-in-memory-long-waits.md), §2.4 (holdable waits and the per-arm releasability rule §2.13 extends to iteration granularity), [ADR-013](ADR-013-instance-observability.md) (the token view §2.9.1 enriches), [ADR-010](ADR-010-process-data-model.md) (the execution frame that isolates an iteration), [ADR-036](ADR-036-incidents-and-fault-tolerance.md), §2.1, §2.2 and §2.3 (the incident and retry contract §2.14 applies at iteration granularity) |

This ADR decides how an activity marked with *loop characteristics* runs **more
than once**: BPMN's **Standard Loop** (a condition-driven sequential loop,
§13.3.6) and **Multi-Instance** (a cardinality-driven fan-out, sequential or
parallel, over a data collection, §13.3.7). It fixes what an iteration means —
how iterations are counted, isolated, fed and re-assembled, when the activity is
done, and what an observer sees — and it fixes the runtime shape that carries
them: a **node executor** runs one iteration of an activity and owns whatever
that iteration awaits, and a **decorator** holds N of those and implements the
same interface, so a track drives one executor and cannot tell how many
iterations are behind it. A track therefore means *a token walking a path*, and
nothing outside the decorator learns that the node iterates.

It is prescriptive and grounded in the BPMN 2.0 object model; code
appears only where a user of the library writes it.

---

## 1. Context & problem

A token reaching an activity runs it **once** — that is the base case every
other decision in the engine is built on. BPMN 2.0 lets an activity carry *loop
characteristics* that make it run repeatedly without duplicating the node in the
diagram, and an engine that supports them has to answer what the extra
executions are, what they share, and what an observer of them sees. Two forms
exist
(§13.3), both attached to any `Activity` — `Task`, `SubProcess`, or
`CallActivity`:

- **Standard Loop** (§13.3.6) — a structured `while`/`until` loop: run the
  activity, re-evaluate a boolean `loopCondition`, repeat. Purely sequential.
  Workflow pattern WCP-21 (Structured Loop).
- **Multi-Instance** (§13.3.7) — run the activity a *fixed* number of times
  (decided once at activation), either **sequentially** (one after another) or
  **in parallel** (all at once), typically **once per element of a collection**.
  Workflow patterns WCP-13, WCP-14, WCP-34 and WCP-36 (Multiple Instance). This is the
  engine's answer to "do X for each line item in the order".

Both are core to the BPMN *Process Execution Conformance* target
([conformance.md](../bpmn-spec/conformance.md), the project's scope). Mass
per-element processing is impossible to express without them.

The problem this ADR solves is **conceptual**, not mechanical: *what does it
mean for one activity to be many executions* — how iterations are counted, how
each iteration is isolated from its siblings, how per-iteration data is split from
and re-assembled into a collection, when the whole thing is considered done, and
how progress can be observed from the boundary.

### Object model (BPMN 2.0, verbatim from the vendored extract)

From [activities.md §StandardLoopCharacteristics / §MultiInstanceLoopCharacteristics /
§ComplexBehaviorDefinition](../bpmn-spec/elements/activities.md) and
[multi-instance.md](../bpmn-spec/semantics/multi-instance.md):

- `StandardLoopCharacteristics → LoopCharacteristics → BaseElement`:
  `testBefore` (Boolean, default `False`), `loopCondition` (Expression),
  `loopMaximum` (Integer).
- `MultiInstanceLoopCharacteristics → LoopCharacteristics → BaseElement`:
  `isSequential` (Boolean, default `False`), `behavior`
  (`MultiInstanceBehavior`, default `All`), `loopCardinality` (Expression),
  `loopDataInputRef` / `loopDataOutputRef` (ItemAwareElement refs), `inputDataItem`
  (DataInput), `outputDataItem` (DataOutput), `complexBehaviorDefinition`
  (0..*), `completionCondition` (Expression), `oneBehaviorEventRef` /
  `noneBehaviorEventRef` (EventDefinition refs).
- `ComplexBehaviorDefinition → BaseElement`: `condition` (FormalExpression),
  `event` (ImplicitThrowEvent).

`LoopCharacteristics` is the shared abstract base — the two concrete forms are
mutually exclusive on a given activity.

---

## 2. Decision

### 2.1 One family: loop characteristics as an activity marker

An activity's iteration is a **marker** it carries, not a new node type. The
abstract `LoopCharacteristics` gains two concrete forms —
`StandardLoopCharacteristics` and `MultiInstanceLoopCharacteristics` — and an
activity carries **at most one**. An activity with no loop characteristics runs
once — iteration is strictly additive, and a model that declares none is
unaffected by everything below.

The marker is orthogonal to *what* the activity is: the same iteration model
wraps a Task, a Sub-Process, or a Call Activity. A looped Sub-Process runs its
whole body per iteration; a looped Task runs the task per iteration; a looped
Call Activity launches a child instance per iteration.

An **Event Sub-Process** carries no such marker and is refused with one. Its trigger
decides how often it runs, so a count of its own would compete with the trigger. The
standard is silent on the combination; this is an engine choice.

### 2.2 Each iteration is isolated; the mechanism fits the activity kind

The central decision: **each iteration of a looped activity runs in its own
isolated execution context**, so per-iteration state — the current element, a
per-iteration `loopCounter` — never bleeds across iterations. Isolation is the
invariant; the *mechanism* is the cheapest one that satisfies it for the
activity kind:

- **A Task and a Call Activity** iterate **in place**: the engine executes the
  activity once per iteration, each time in a **fresh execution frame**. A frame is
  already the per-execution data boundary (ADR-010), so a new frame per
  iteration *is* the isolation. A Call Activity opens no scope in its caller:
  its body is another process instance, with data of its own (ADR-023, §2.7).
- **A Sub-Process** iterates by **opening its child scope per iteration**, by the
  open/drain/close lifecycle that it has anyway (ADR-023). In a sequential
  iteration the scope of iteration *i+1* opens only after the scope of iteration *i*
  has drained and closed.

In what follows a **leaf** is an activity of the first kind and a **composite** one of
the second. Either chooses its outgoing flows once, after the last iteration (ADR-005,
§2.13).

Both mechanisms share one lifecycle shape — run, test the continuation, repeat —
and both let a boundary event on the looped activity arm **once** and guard every
iteration (the desirable BPMN semantics: a boundary timer spans the whole loop).

**One rule decides the mechanism: a frame per iteration always; a scope only
where the activity is itself a scope host.** Every iteration runs in its
own execution frame, the per-execution data boundary (ADR-010): its inputs,
properties and locals are its own, and no iteration can read another's
in-flight state. A composite additionally opens its child scope per iteration —
not for isolation, but because a Sub-Process body *is* a scope and needs one to
exist at all. The values of the iteration are bound in that scope, where the body
reads them, and end with it.

A frame bounds an **execution**, not its **results**: what an iteration commits
goes to the enclosing scope. What that means across iterations is §2.6.1, and it is a separate decision from this one. Reading the
frame as though it also isolated results is the mistake §2.6.1 exists to
prevent.

**Parallel Multi-Instance is not an exception to that rule.** It is tempting to
give every parallel iteration its own scope even for a leaf Task, reasoning that
concurrent iterations must not share state. The premise is true; the conclusion
only follows if an iteration is executed by a *track*, because one track has one
frame — so concurrency would force a heavier construct. An iteration is executed
by a **node executor** (§2.13) that owns its own frame, so concurrent iterations
have concurrent frames and no exception is needed. A leaf activity therefore
never gets a child scope, sequential or parallel; a composite always does,
sequential or parallel; and *why* is the same sentence in both cases.

A leaf gets no child scope for a second reason too: it is not a
scope container, so a scope would mean seeding an empty inner graph and routing
a synthetic completion, all for isolation the fresh frame already provides.

Per-iteration **addressability** does not depend on a scope either: it is the
executor's ordinal (§2.9) — stable, derived from the activity and the 0-based
iteration number, and available whether or not a scope exists.

This subsection fixes the *mechanism*; **who drives it** for a composite activity
— the activity's own off-loop execution, not the per-instance loop goroutine — is
§2.12.

### 2.2a Rejected: an iteration scope

The alternative to §2.2's rule is that an iterated activity gets its own data
scope, owned by the decorator, between the activity's container and its iterations. It
would hold the outer attributes of Table 10.30 and the results collected so far.

**It is rejected, because every value already has a place that isolates it better**
(§2.9.2): what belongs to an iteration is bound to that iteration, and what outlives
the activity is served by the reserved read-only **RUNTIME** source, which a model can't
write at all. The results collected so far aren't a variable that a model reads. They are
the working state of the decorator, and §2.6 assembles the output from there.

The scope would cost a level in every scope path of an iteration. Paths reach the
observability facts, key the compensation ledger, and are what a restored scope is
matched by.

### 2.3 Standard Loop — a sequential condition-driven loop

A Standard-Loop activity runs its inner activity repeatedly **in sequence**,
one iteration at a time (by the §2.2 mechanism for its activity kind), governed
by:

- `loopCondition` — a boolean expression re-evaluated each pass. The loop
  continues while it is `true`.
- `testBefore` — `False` (default) → **post-tested** (`do…while`): run once,
  then test. `True` → **pre-tested** (`while`): test before each run, so zero
  iterations are possible.
- `loopMaximum` — an optional cap: when set, no more than that many iterations
  run regardless of the condition (a guard against runaway loops; unset =
  unbounded).

The loop exposes a per-iteration **`loopCounter`** (0-based) to expressions
inside the activity and to `loopCondition`. The condition sees the ordinal of the iteration that it
decides about: 0 at the first pre-test, 1 at the first post-test. A Standard Loop has none of the four
counts of §2.9, because Table 10.27 gives it `loopCounter` only. Standard Loop has **no** input collection, no parallelism, no completion condition, and no `behavior` — those
are Multi-Instance concepts. When the loop finishes (condition `false` or the
maximum reached), control leaves the activity once, by the flows that it chooses
(ADR-005, §2.13).

### 2.4 Multi-Instance — cardinality decided once at activation

A Multi-Instance activity computes its instance count **exactly once, at
activation** (§13.3.7), from one of two sources — the engine supports both:

- `loopCardinality` — an integer-valued expression, evaluated once.
- **Collection** — `loopDataInputRef` points at a collection-valued data item;
  the cardinality is that collection's element count.

The count is fixed for the activity's lifetime: adding elements to the source
collection mid-flight does not spawn more iterations. A count of zero runs no
iteration (§2.6). A **negative** count is an error of the activity, because nothing can
be meant by it (engine choice; the standard is silent). If both a cardinality and a
collection are supplied, that is a modelling error surfaced at validation (they
are alternative cardinality sources, not composable).

### 2.5 Sequential vs. parallel

`isSequential` selects the execution shape:

- `True` — **sequential**: iteration *i+1* begins only after iteration *i* has
  completed (by the §2.2 mechanism for the activity kind). At most one iteration
  runs at a time; ordering is the collection/cardinality order.
- `False` (default) — **parallel**: all iterations start at activation and run
  concurrently, each in its own frame (§2.2); the activity completes
when the last one does. Iterations that wait are outstanding together, and what they
wait for is applied one after another (§2.15a).

Both shapes expose per-iteration **`loopCounter`** (0-based ordinal) and the
aggregate runtime attributes of §2.9, from the first iteration on.

These two shapes are the decorator's two driving strategies — await-each and
fan-out-then-await-all — run on the activity's own execution (§2.12).

### 2.6 Data flow — split in, assemble out

Multi-Instance is fundamentally a **collection transform**
([multi-instance.md §Data semantics](../bpmn-spec/semantics/multi-instance.md)).
The spec calls the split/assemble *mediator* "under-specified"; this ADR fixes a
concrete engine convention:

- **Split.** Before each iteration runs, the engine binds that iteration's
  `inputDataItem` to element *`loopCounter`* of the `loopDataInputRef`
  collection. The iteration reads it by name in its input data associations,
  exactly like any other datum of the iteration. In the standard `inputDataItem` is a
  `DataInput` with an `itemSubjectRef` of its own ([data.md](../bpmn-spec/elements/data.md),
  BPMN §10.3.8), so the model may give the item an `ItemDefinition`.
  Then the datum has the id of this definition in every iteration, and what looks for its
  datum by an `ItemDefinition`, such as the input message of an operation, finds it. An input
  or a property of the activity with the same definition comes first, as it does by name
  (ADR-010, §2.1). If the model gives none, the id is the name of the item (§2.9.2). The
  output item takes no definition from the model.
- **Assemble.** When an iteration completes, the engine writes that iteration's
  `outputDataItem` into slot *`loopCounter`* of the `loopDataOutputRef`
  collection, preserving positional correspondence with the input.
- **Visibility barrier.** The spec **recommends** the `loopDataOutputRef`
  collection not be accessible until *all* iterations have completed
  ([multi-instance.md §Data semantics](../bpmn-spec/semantics/multi-instance.md):
  "should not be accessible" — token-passing alone cannot guarantee the
  collection is fully written). The engine **strengthens this recommendation
  into a guarantee**: the collection must not be readable by concurrent
  activities before completion — the assembled output is published to the
  enclosing scope only at activity completion, never incrementally.

Positional assembly (output slot = input ordinal) is the engine's realization of
the spec's under-specified mediator, chosen for determinism: the output
collection mirrors the input order regardless of iteration completion order
(critical for parallel MI, where completion order is nondeterministic).

The output collection of a Multi-Instance has one slot for **each** iteration that the
activation has counted, sequential or parallel. An iteration that was cancelled, or that
gave no value, leaves its slot empty, so `output[i]` always belongs to `input[i]`.

An activity that runs no iteration publishes its output collection, or its declared array or map
(§2.6.1), empty. If it declares none, it publishes nothing. That holds for a count of zero and for a loop whose condition is false at
the first test (engine choice; the standard is silent).

#### 2.6.1 Iteration results — one default, three declared strategies

§2.6 above governs the **declared** MI collection. It says nothing about what
happens to everything *else* an iteration writes, and that gap is load-bearing:
an iteration runs in its own frame, but a frame's commit target is the
**enclosing scope** — isolation of an execution is not invisibility of its
writes. This subsection decides what an iteration's results mean.

**The default is last write wins.** Each iteration executes in its own frame;
whatever it commits lands in the enclosing scope, and a later write replaces an
earlier one. The consequences, all of them intended:

- **For a composite** the enclosing scope of its inner activities is the child scope
  of the iteration, which closes with it. What they write there is the iteration's
  own. The iteration gives a value outwards only by a data association to an outer
  object, or as a declared result.
- **Sequential iteration of a leaf (Standard Loop, sequential MI) is therefore a reduce.**
  Iteration *k* reads what iteration *k-1* committed, accumulating in the
  enclosing scope. It is the default *because* it is the useful one:
  "keep a running total", "narrow a candidate set", "append to a report".
- **A parallel leaf is therefore order-dependent for undeclared writes.** Which iteration's value survives depends on completion order, which
  the engine does not fix. This is stated plainly rather than hidden, and it is
  exactly why the declared strategies below exist: a model that needs every
  iteration's result must **say so**, and then gets a deterministic one.

**Three declared strategies, each opt-in:**

| Strategy | Result | Standard footing |
|---|---|---|
| **array** | results indexed by **ordinal** — slot *i* holds iteration *i*'s output, regardless of completion order | For MI this IS the spec's `loopDataOutputRef` assembly (§13.3.7, §2.6 above). For a Standard Loop it is an **engine extension**: the spec gives a loop no output aggregation at all |
| **map** | results keyed by a per-iteration **key**, evaluated in that iteration's frame at its completion | **Engine extension** for both kinds — BPMN's MI output is an ordered collection, never a keyed one |
| **reduce** | the accumulating value in the enclosing scope — the default, nameable so a model can declare the intent it is relying on. Deterministic for a sequential iteration only | **Engine convention**; the spec is silent |

**The map's key is an expression, evaluated in the completing iteration's
frame.** That timing is the point: it lets the key use something the iteration
*produced* — the assignee of a User Task being the motivating case, since it is
unknown until the task is claimed. No bespoke key mechanism is introduced; the
expression reads the same data any other expression can, including the
iteration runtime values of §2.9.2.

Two rules, and they differ deliberately:

- **An empty or missing key refuses.** There is no sensible slot for a result
  with no key, and silently dropping one iteration's output is the failure this
  whole subsection exists to make impossible.
- **A duplicate key overwrites by default, and `ErrorOnKeyRewrite` makes it a fault.** In a parallel activity the iteration that completes last wins, so a model that needs one certain value sets the option. Overwriting is consistent with the last-wins default above rather
  than an exception to it, and a map with fewer entries than iterations shows that some gave none or were overwritten. A model
  that treats a collision as a modelling error — a fan-out over participants
  who must each answer once — sets the option and gets a fault naming both
  ordinals and the key.

**An iteration that produced no result leaves a gap** in the output collection, in an array
and in a map: its slot is there and empty, and the map gets no entry for
it, whether the activity is a leaf or a composite. No key is evaluated then. The result
is what the iteration itself has produced: an output that a leaf has filled or a value in
its frame, a value in the child scope of a composite. The enclosing scope isn't asked, because
a value there may come from another iteration. An input of the same name
counts as its result if the iteration leaves it as it is; what the iteration writes under that name comes first. A result without a value (`null`) counts
as no result.

**An iteration of a Sub-Process that is ended from inside is completed**: by a Terminate
End Event, or by the completion condition of an Ad-Hoc Sub-Process, whether or not another
activity still runs then. It gives what it has produced until then, to the output
collection and to a declared result; what it didn't reach is a gap.

**The visibility barrier (§2.6) covers a declared result.** An array or a map
publishes to the enclosing scope once, at activity completion — never
incrementally, so no concurrent activity can read a half-assembled result. The
default (last-wins) has no barrier by construction: it is the enclosing scope,
written as iterations go.

**Engine notes.** BPMN §13.3.7 defines the ordered output collection and is
otherwise **silent** on what an iteration's other writes mean; §13.3.6 gives a
Standard Loop no data aggregation whatsoever. The default, the reduce naming,
the loop's array and the map in both kinds are therefore engine choices, and
the parallel default's order-dependence is a documented property rather than a
guarantee. A modeller who needs determinism declares a strategy; one who needs
a running total gets it without declaring anything.

### 2.7 Completion condition — early, orderly cancellation

`completionCondition` is a boolean expression **evaluated each time an iteration
completes** and others remain (§13.3.7):

- `true` → the Multi-Instance activity is **done now**: the remaining
  not-yet-completed iterations are **cancelled**, and control flows out of the
  activity. A scope is cancelled as a unit (ADR-023, §2.5), a wait is withdrawn
  (§2.15a), and a called instance is terminated (ADR-023, §2.7).
- `false` → that iteration is counted; the remaining iterations continue.

When an iteration completes, the engine takes these steps in this order: it takes the
result, counts the iteration and records it, throws the events of `behavior` (§2.8), and
evaluates the condition. Both the events and the condition therefore see the iteration that has
just completed.

Without a `completionCondition`, the activity completes when **all** iterations
have completed. The condition isn't asked after the last iteration, because nothing is left
to cancel. Cancelled iterations contribute no `outputDataItem`, and the output
collection is still published at once per §2.6. A restart doesn't open the activity
again: once the condition has held, the restored activity starts no iteration, and what was
still waiting is cancelled. If the engine stopped before the condition was evaluated, the restored activity
evaluates it before it starts anything; it doesn't throw the events of `behavior` again (engine choice;
the standard knows no restart).

### 2.8 Behavior — events thrown as iterations complete

`behavior` (`MultiInstanceBehavior`, default `All`) governs whether the activity
**throws an event** as iterations complete
([multi-instance.md §Event throwing](../bpmn-spec/semantics/multi-instance.md)).
The thrown events are **catchable on the boundary** of the Multi-Instance
activity (ADR-018 boundary mechanism), letting a model react to progress:

- `All` (default) — **no** event is ever thrown. The common case; zero cost.
- `None` — an event (`noneBehaviorEventRef`) is thrown for **every** iteration
  completion.
- `One` — an event (`oneBehaviorEventRef`) is thrown once, on the **first**
  iteration completion.
- `Complex` — the `complexBehaviorDefinition` entries drive it: on every
  iteration completion, each definition's `condition` (a FormalExpression) is
  evaluated, and each one that is `true` throws its associated
  `ImplicitThrowEvent`
  ([events.md §ImplicitThrowEvent](../bpmn-spec/elements/events.md)). A single
  completion can therefore throw several distinct events, each catchable by a
  different boundary event — enabling progress-dependent flows (e.g. "throw
  *quorum-reached* once 3 of 5 approvals arrive").

For `none` and `one` the standard speaks of a `SignalEventDefinition`, which implicitly
carries the runtime attributes of the activity (§13.3.7). In the engine the event
carries no data. The flow behind the boundary event reads how far the activity has come
from `RUNTIME/ITERATIONS` (§2.9.2), which is updated before the event is thrown (engine
choice). A signal is a broadcast here as everywhere (ADR-006, §2.9.2): whoever waits for the
same signal gets it too.

This subsection fixes *what* is thrown and *when*; the throw **executes** as an
ordinary off-loop emit issued by the iteration decorator before it completes the
activity (§2.12), which is what makes the boundary catch deterministic.

### 2.9 Iteration runtime attributes — the set is the standard's

**This set is the standard's, not an engine convention.** BPMN 2.0 §10.3.8
carries **two** instance-attribute tables
([instance-attributes.md](../bpmn-spec/semantics/instance-attributes.md)):

- **Table 10.27 — Loop Activity instance attributes** (p. 189): `loopCounter`,
  *"used at runtime to count the number of loops and is automatically updated by
  the process engine"*.
- **Table 10.30 — Multi-instance Activity instance attributes** (p. 193): the
  five below, with an inner/outer split the standard states explicitly.

gobpm's variables are therefore **the standard's own**, spelled the standard's
way — not an engine invention:

| Variable | Provided for | Meaning |
|---|---|---|
| `loopCounter` | each **inner** instance | ordinal of the current iteration (§2.9a — 0-based here, a stated deviation). |
| `numberOfInstances` | the **outer** instance | total iteration count fixed at activation (§2.4). |
| `numberOfActiveInstances` | the **outer** instance | iterations currently running — the standard caps this at 1 for a sequential MI. |
| `numberOfCompletedInstances` | the **outer** instance | iterations that have completed so far. |
| `numberOfTerminatedInstances` | the **outer** instance | iterations cancelled by a completion condition (§2.7). |

The standard also fixes an **invariant** over them: `numberOfTerminatedInstances
+ numberOfCompletedInstances + numberOfActiveInstances` always equals
`numberOfInstances`.

**For a parallel Multi-Instance it holds throughout**, and by construction:
the active count is *derived* as `N − completed − terminated` rather than
tracked separately, so the three cannot drift apart. That is the shape every
publisher should take where it can.

**For a sequential Multi-Instance the two clauses cannot both hold mid-run,
and the standard is the reason.** Table 10.30 caps `numberOfActiveInstances`
at **1** for a sequential activity *and* requires the three to sum to
`numberOfInstances`. A sequential MI of five at its third pass has two
completed and one running; satisfying the sum would need `active = 3`, which
the cap forbids. The iterations not yet started belong to no category the
table offers.

**The engine honours the cap.** `numberOfActiveInstances` is what is
*currently running* — the attribute's own definition — so a sequential
activity publishes 1 while a pass runs and the sum is short by the
not-yet-started remainder. The alternative reading, "active = outstanding",
satisfies the sum and breaks the cap, and would also make `active` mean two
different things depending on `isSequential`. One definition across both
kinds is worth more than an invariant the standard cannot keep for one of
them.

**Where the invariant CAN hold for a sequential activity, it must.** At a
terminal state every iteration is either completed or terminated and nothing is
running, so the sum is exactly `numberOfInstances`. Cancellation by a
`completionCondition` counts as termination —
[multi-instance.md §Completion](../bpmn-spec/semantics/multi-instance.md) and
§2.7 both treat it that way — so a sequential MI of five stopping after two
completions reports `2 + 3 + 0`, never `2 + 0 + 0`. The iterations that never
started are terminated by the condition just as surely as a running one would
have been; reporting zero for them would say the activity produced five results
when it produced two.

What remains an engine choice is **not the set** but three things about it: the
0-based counter (§2.9a), the publication address and write-protection (§2.9.2),
and the lifetime after the activity completes (§2.9.2).

#### 2.9a `loopCounter` is 0-based — a stated deviation

Table 10.30 words the MI counter 1-based: *"if this value of some instance is
n, the instance is the n-th instance that was generated."* Table 10.27 states no
base for the Standard Loop. **gobpm is 0-based in both.**

The reason is that this engine's counter is not only a counter: it is the index
into the input collection it splits and the output collection it assembles
positionally (§2.6). A 1-based counter would make every ordinal in the engine —
the record's, the incident's, the compensation ledger's, the token
projection's — either disagree with the variable a model reads, or carry an
off-by-one at each boundary. One base, everywhere, is worth more than matching
the wording of a table whose own Loop half is silent.

It **is** a deviation, and the cost is named: a model ported from a 1-based
engine reads one lower than its author expects. It is not detectable by the
engine — an off-by-one ordinal is a perfectly valid ordinal — so it is stated
here and in §2.11.

The attributes of §2.9 are read-only in expressions; the engine maintains them as iterations
progress. **Where they live and why they cannot be overwritten is §2.9.2.**

#### 2.9.1 Iteration state is projected onto the token

**An iterated activity holds ONE token, and what its iterations are doing is a
property of that token, not a multiplicity of tokens.**

BPMN describes Multi-Instance as a wrapper that executes an Activity several
times (§13.3.7) and says nothing about tokens multiplying. That an observer sees one
token is an engine choice. N tokens would say how many iterations wait, but not
which; and a loop would look the same in its first and its seventh pass.

The token view (ADR-013) therefore carries, for a token resting on an
iterated activity, an optional **iteration view**: the kind (Standard Loop,
sequential MI, parallel MI), the total from §2.4 (absent for a Standard Loop,
whose count is not known ahead), the completed count from §2.9, and one entry
per live iteration with its ordinal and what it is doing: executing, waiting, or
stopped by an incident.

It is derived from the decorator's executors, so there is one source, the same that a
delivery is routed by and that a restore rebuilds. The field is absent for every
non-iterated node.

ADR-013 owns the token view; this subsection decides only that iteration state belongs
*on* it.

#### 2.9.2 Iteration values are engine-published, each where its owner is

An iteration value is **engine-published**: a process reads it, can't overwrite it, and
can't collide with it by naming a variable the same way. There are two classes.

- **A value of the ITERATION** answers a question about one execution. Three parallel
  iterations that read `loopCounter` at the same moment must get 0, 1 and 2; two
  iterated activities on two branches must not see each other's.
- **A value of the PROCESS INSTANCE** has one answer, whoever asks, during the
  activity and after it.

| Name | Shape | Published |
|---|---|---|
| `loopCounter` | the iteration's 0-based ordinal (§2.9a) | to the iteration |
| `ITERATION_NUMBER` | the same ordinal, under the engine's own name | to the iteration |
| `ITERATION_ID` | the iteration's **stable identity** (§2.9.3) | to the iteration |
| `ITERATION_MODE` | the kind of §2.13b.1f | to the iteration |
| `numberOfInstances` and its three siblings (§2.9) | the counts of the activity | to the iteration, and to the expressions of the activity |
| `ITERATIONS` | map: activity id → `{kind, total, completed, terminated}` | `RUNTIME/`, from the activation on, also after the activity |
| `ITERATION_OWNERS` | map: activity id → (ordinal → actual owner) | `RUNTIME/`, during and after |

**To the iteration** means: into the frame of a leaf, into the child scope of a composite
(§2.2). No value of an iteration is ever written into the scope around the activity. That
scope is shared with everything that runs beside the activity, and what is written there
stays behind when the activity is over. The input item of §2.6 is bound in the same way.
Each of these values has an item definition whose id is its name, unless the model gives the
input item one of its own (§2.6). An operation, a Send Task or a throw event finds the content
of its message by the id of the item definition. So inside an iteration a message whose
own item has the definition `item` carries the input item `item`, and if the model gives the input
item a definition, a message with that definition carries it.

**The counts have two readers.** The expressions of the activity itself — `loopCondition`,
`completionCondition`, the conditions of `behavior`, and the conditions of the outgoing
flows — see the counts of a Multi-Instance as they are at that moment. The iteration that has just completed
is no longer active then, so in a sequential activity the active count is 0. The
`completionCondition` and the conditions of `behavior` also see the ordinal, the input item and
the output item of that iteration, because the standard lists them for these conditions
(BPMN §13.3.7). An output that the iteration hasn't given is there without a value; the
conditions never get the one that the scope around holds under the same name. An iteration sees them as they were when
it started: its own work doesn't change under it because a sibling has finished. The standard
provides the counts to the outer instance only (Table 10.30), so showing them to an
iteration is an engine choice.

**Maps rather than one name per activity**, because the RUNTIME name set is closed. The key
tells apart two activities that iterate at once, and the entry outlives the activity. If the
same activity runs again, or two tokens run it at once, the entry tells of the one that was
updated last. That holds for whoever reads it, the flow behind a boundary event too. The entry is
written at the activation, at every completion, and when the remaining iterations are cancelled,
before the outgoing flows are chosen. The total of a Standard Loop is 0, because its count isn't known ahead.

**Protection.** The names of the first five rows can't be declared by a model: a property,
a data object, an output parameter, a data-association target, the input or the output item of a
collection, or an item definition of the input item with such a name or id is refused when the process is built, and the error names the element. `RUNTIME` is unwritable by
construction. A model with such a name would otherwise get a wrong count far from the line
that wrote it.

**Rejected: publishing everything in RUNTIME** and telling the source who asks. The source
is given a name and nothing else (ADR-010), and an embedding application implements the same
contract. It would be widened for one provider of the engine.

**Naming rule: a value the standard names keeps the standard's spelling; a
value the engine invented uses the engine's convention.**

**The performer register** maps an activity to the user who completed it — one activity, one
performer. For an iterated User Task it keeps the **last** completer;
`ITERATION_OWNERS` answers who did which iteration.

**Engine note.** BPMN enumerates the runtime attributes (Tables 10.27 and 10.30, §2.9) and
makes them available to expressions (§13.3.7). It says nothing about their lifetime after the
activity, their write protection, or a read-only source of the engine. Those, and the
`ITERATION_*` names, are engine choices.

#### 2.9.3 An iteration has an identity, and it is derived

§2.10 asserts that one identifier names one iteration across all four
surfaces — the record, the token projection, an incident, a compensation ledger
entry — and that identifier is the **ordinal**. An ordinal alone is only unique
*within one activation of one activity*, which is enough for those four because
each is already scoped to the activity that owns it. It is not enough for a
model, which sees ordinals from different activities side by side, nor for a
delivery that must reach iteration *k* of an activity named only by a
subscription.

**An iteration's identity is therefore the ordinal qualified by where it runs:
the enclosing scope path, the activity id, and the ordinal.** Three properties
follow, and each is the reason to derive rather than mint:

- **Stable across restore, with nothing stored.** All three components already
  survive a checkpoint — the scope path is in the scope table, the activity id
  is in the graph, the ordinal is in the executor set. A minted id would have to
  be persisted to be stable, adding a field whose only job is to say what the
  other three already say.
- **Derivable in both directions.** Given an iteration you can name it; given the
  name you can find the iteration. That is what a delivery needs (§2.13), and what a restored scope
  needs in order to know whose it is (**§2.9.3a**).
- **Unique within one activation.** Two tokens at one activity, or one that comes back to it, meet
  the same identities again. A model that needs more adds a value of its own (engine choice).

`ITERATION_ID` and `ITERATION_MODE` publish what already exists — the ordinal and the
record's `kind` — at an address a model can read. Neither introduces state.

#### 2.9.3a A restored scope is not recognised by its path

The child scope of a **parallel** composite iteration is addressed by a segment built from the
activity id and the ordinal; a sequential iteration uses the segment of the activity itself.
That grammar is ambiguous: `sp-a-1` is both "iteration 1 of activity `a`" and "the
own scope of activity `a-1`".

**The record therefore names the owner of every scope**, and a restore doesn't guess it from
the path. The paths themselves, and the facts that carry them, stay readable.

Two tokens that reach the same iterated Sub-Process would open scopes under one path.
One path holds one scope, so the second token waits until the first has left the activity. The
same holds for two activities whose ids give one path.
Rejected: spelling the full identity into the segment. The second token wouldn't have to
wait, but every path that an observer sees would change, and an element id could no longer
contain the separator.

**Engine note.** The standard defines no identity of an iteration and no mode
attribute. It exposes sequentiality only indirectly, through Table 10.30's rule
that `numberOfActiveInstances ≤ 1` for a sequential MI. `ITERATION_ID` and
`ITERATION_MODE` are engine extensions (§2.9.2).

### 2.10 Compensation of Multi-Instance — supplied here, decided in ADR-026

BPMN §13.3.7 specifies that a Multi-Instance activity compensates only if **all**
its instances completed, sequential/loop instances compensating in **reverse**
order and parallel ones in parallel
([multi-instance.md §Compensation](../bpmn-spec/semantics/multi-instance.md)).
**Compensation is not this ADR's to decide.** It belongs to
[ADR-026](ADR-026-compensation-events.md), which states the per-iteration rule
for an iterated activity — each completed iteration snapshots separately
(§13.5.5). This ADR's obligation is to keep supplying what that one consumes.

What it supplies is per-iteration **addressability**, and a scope is not how.
A leaf activity has no per-iteration scope (§2.2), so the addressability is
the iteration **ordinal** — stable, recorded, and available whether or not a
scope exists. A compensation ledger entry per completed iteration therefore
keys on the ordinal, which is also what the incident record (§2.14) and the
token view (§2.9.1) key on. One identifier for one iteration, across all four
surfaces.

### 2.11 Engine notes (deviations & choices)

The index of what gobpm chose where BPMN did not choose for it. Each row's
reasoning lives in the section that decides it; this table exists so a reader
asking "what here is the standard and what is this engine?" gets one answer
list instead of a hunt.

| What | § | Standard's position | The choice |
|---|---|---|---|
| Iteration isolation — a fresh frame always, a child scope only for a Sub-Process | §2.2 | mandates neither construct, only that iterations execute | engine choice |
| Cardinality-vs-collection exclusivity | §2.4 | lists both attributes without forbidding both | engine validation |
| Positional output assembly | §2.6 | calls the split/assemble mediator **under-specified** | engine concretization |
| A slot for every counted iteration, also a cancelled one | §2.6 | silent | engine choice |
| The id of the input item's definition | §2.6 | `itemSubjectRef` is optional; silent on an item without it | the definition that the model gives, else the name of the item |
| A negative count is an error | §2.4 | silent | engine choice |
| The behavior event carries no data | §2.8 | the event implicitly carries the runtime attributes (§13.3.7) | stated **deviation**; `RUNTIME/ITERATIONS` answers |
| Iteration result semantics — last-wins default, the `reduce` naming, a Standard Loop's array, the map in both kinds | §2.6.1 | defines only MI's ordered output collection (§13.3.7); gives a loop no aggregation (§13.3.6) | engine choice; the parallel default's order-dependence is a documented property, never a guarantee |
| The runtime-attribute **set** | §2.9 | **the standard's** — Tables 10.27/10.30 (§10.3.8) | not a choice at all |
| A 0-based `loopCounter` | §2.9a | Table 10.30 words it 1-based | stated **deviation**, so one ordinal base serves the variable, the record, the incident, the ledger and the token projection alike |
| One token per iterated activity, iteration state projected onto it | §2.9.1 | silent on token multiplicity | engine choice |
| Publishing the iteration values, their lifetime after the activity, and their write-protection | §2.9.2 | requires them *available to expressions* (§13.3.7); silent on address and lifetime | engine choice, plus the `ITERATION_*` names it does not define |
| Iteration identity and mode | §2.9.3 | defines neither; exposes sequentiality only via `numberOfActiveInstances ≤ 1` | engine extension |
| The node executor and the decorator | §2.13 | frames loop characteristics as a wrapper (§13.3.7), silent on how one is realized | engine mechanism, invisible to a modeler |
| Decorator transparency | §2.13a | has no decorator to be transparent about | engine invariant over an engine mechanism |
| The node execution unit | §2.13b | says what an activity does, never what object performs it | engine mechanism entirely |
| The performer expression evaluated per iteration | §2.15 | **silent** — never discusses multi-instance and resource assignment together | engine choice (§3) |

### 2.12 Iteration runs off the loop — the iteration decorator

**An iterated activity iterates on its own execution — an off-loop *iteration decorator* —
not under control code run on the per-instance loop goroutine.** That holds for a leaf
and a composite, sequential and parallel.

**Why this is decided here.** The engine's execution model
([ADR-017](ADR-017-channel-based-event-processing.md)) has a **single-writer
loop goroutine** that owns the execution-lifecycle state (open scopes, token
positions), while a node's *work* runs **off** it, on a runner goroutine per token
that reports state transitions back as events. Control of an iteration belongs to the work:
it resolves the count, splits data, evaluates conditions and throws the events of §2.8.
Throwing means handing an event to the loop's inbound channel. Issued *from* the loop, that
hand-off deadlocks, because the loop is the only reader of the channel; made fire-and-forget,
it races the completion of the activity, and the boundary event may miss it. The standard
too frames loop characteristics as a wrapper *around the activity*
(§13.3.6 and §13.3.7).

**The decision.**

- **The activity's runner drives the iteration.** It resolves the count or the condition,
  starts each iteration, awaits each completion, evaluates the completion
  condition, assembles output (§2.6), throws behavior events (§2.8), completes the
  activity and follows its outgoing flows.
- **The barrier of a parallel activity is the decorator's.** It awaits its own iterations; the
  loop counts none.
- **The loop stays the single writer; the decorator *requests*.** It asks the loop to
  open the scope of an iteration, to note the position for the record, and to cancel the
  iterations that remain, and it waits for the answer. The loop closes a scope by itself, as soon
  as the scope has drained.
- **What an iteration leaves in its child scope is read by the loop**, in the same step in
  which it closes the scope: the item for the output collection, and for a declared result
  (§2.6.1) the item and the key of a map. The decorator gets the outcome with the drain, an
  error of the key included, and publishes.
- **Behavior events are ordinary throws of a runner** (§2.8). The decorator goes on only after
  the throw is accepted, so the boundary event is still armed and catches it before the
  activity completes.

**Engine note.** The goroutine model and the requests are engine mechanisms. BPMN is silent on
them, and a modeler doesn't see them.

### 2.13 Node execution — one model for every node kind, decorated or not

A **track** means a token walking a path. A Multi-Instance activity is one token
resting on one activity that executes N times: BPMN §13.3.7 wraps *an Activity* and
says nothing about tokens multiplying. So nothing forks a track to iterate. What runs an
iteration, and waits for it, is an executor.

**The decision.**

- **A node executor runs one node once and owns that node's wait.** It binds
  the iteration's data where §2.9.2 says, executes the node, and — if the
  node parks — is the thing that is waiting.
- **A track executes nodes through executors; a decorator holds N of them.**
  On an ordinary node a track drives one executor and moves on. On an iterated
  activity it drives the **decorator**, which holds one executor per
  iteration and sequences them per §2.5.
- **A composite executor opens the child scope; a leaf executor does not**
  (§2.2). The tokens inside the scope are ordinary tracks.
- **The decorator is the node's single subscriber** for the iterations that await an
  *event* (ADR-006, §2.9.5). It has one subscription for each event definition, with the
  correlation keys of the iterations that wait. A delivery goes to one of them. When the wait
  of an iteration ends and others go on, its key leaves the subscription: a later message with
  that key belongs to whoever waits for it then.

**What executes one iteration, and what it awaits.** A track drives one executor, whatever
the activity:

| Activity | What executes one iteration of it | What it awaits |
|---|---|---|
| a Task | a **node executor** | an event, a person's completion or a worker's report, if the node parks |
| a Call Activity | a **node executor** that owns the called instance | that instance's terminal state |
| a Sub-Process | a **scope executor**: it opens the child scope and waits | the scope's drain |
| any of the three under loop characteristics | the **decorator**, holding N of the above | whatever its executors await |

The decorator implements the same interface as the executors it holds. The interface
expresses four things:

- **Run or resume one iteration**, also at a recorded position: a restore
  and an incident retry (§2.14) both re-create one.
- **What it awaits, and of which kind.** The answer decides which waits are registered with
  the hub and whether the instance may leave memory.
- **Its state, in the one iteration vocabulary** — the token view (§2.9.1), the record and
  the incident (§2.14) use it.
- **Cancel it** — for a fired completion condition (§2.7), an interrupting
  boundary (ADR-023, §2.5) and the terminate cascade (ADR-023, §2.7).

**Boundary arming** stays with the activity: a boundary arms once and guards every
iteration (§2.2). **Output assembly** stays with the decorator: an executor gives its own
result and knows its ordinal, and it never writes into the collection.

**An iterated Call Activity has one called instance per iteration.** Each iteration makes
an ordinary call (ADR-023, §2.7):

- The declared inputs are read when the iteration starts, from its own frame first, so a
  call can pass the item of its iteration. The called instance sees no other value of the
  iteration. `loopCounter` can't be an input, because no model may declare a name that the
  engine publishes. A pass of a Standard Loop gets the outputs of the pass before from the
  enclosing scope.
- The declared outputs come back into the frame of the iteration. The output item (§2.6)
  and a declared result (§2.6.1) are taken from there; then the outputs are committed
  to the enclosing scope like those of a Task.
- A parallel activity launches all its calls at the activation; a sequential one launches a call
  when the one before has ended.
- A failed called instance is a failed iteration. If the activity is cancelled, or its completion
  condition holds, the called instances that still run are terminated.
- **The record names the called instance of each ordinal, until the iteration is counted.**
  Otherwise a restore would give an output to the wrong place, or would call again although the
  instance has already ended.

**Two shapes are refused at registration**: a parallel Multi-Instance over an
external-worker task, and one that waits for a message without a correlation key, because
nothing tells which iteration the message is for (ADR-006, §2.9.3).

**An instance leaves memory and comes back** by the rules that every track obeys:

- **Releasability is per-wait, so a decorator's is the conjunction of its
  executors'** (ADR-007, §2.4). An iteration that awaits the drain of its scope does no work
  itself; the tracks of the body answer for it. A Multi-Instance Sub-Process whose
  iterations each contain a parked User Task therefore leaves memory. An instance with a running call stays
  in memory, iterated or not (engine choice).
- **A restore rebuilds the executors at their ordinals; a completed iteration never runs
  again.** The decorator subscribes only when every waiting iteration has declared its key,
  so no message can meet a half-armed activity and go to the wrong iteration.
- **What is recorded is the executor set, not its frames**: the ordinal, whether the iteration
  is completed, and the identity of what it has outside: its task with the eligibility
  decided at the announcement, or its called instance. The frame and the correlation key
  are computed again: the split item is the element at that ordinal, and §2.4 has fixed the
  count. The elements themselves are read again, so a process that changes the input
  collection while the activity runs changes what a restored iteration gets. If it has made the collection shorter than the count,
  the restored activity fails with an error. A restored iteration of a
  leaf begins again, so it sees the counts of that moment. That of a composite goes on in its
  recorded scope, with the values that it has there (ADR-033, §2.10). Results
  collected so far are recorded too.

**Engine note.** The executor and the decorator are engine mechanisms. BPMN frames loop
characteristics as a wrapper around an activity and says nothing about how the wrapper is
realized.

### 2.13a The decorator is a transparent intermediary

> **No participant's behaviour branches on the presence of a decorator.**

- **Downward, to the decorated node.** A node under a decorator is
  driven as it is driven directly: the same frame, the same data
  resolution, the same registration, the same delivery. It **can** read which
  iteration it is, because that is published data (§2.13a.1).
- **Upward, to the track, the instance and the event hub.** A decorated activity
  presents as **one node executing once**: one step, one record, one subscriber.

What the iteration needs — the ordinal, the split item, the results so far, which
iteration awaits what — is the **decorator's own state**.

**A driver asks the executor, never the node, whether it iterates.** Three rules are about the
activity and not about who drives it, and they alone may ask the node: the arrival of a token
parks a plain activity and not an iterated one, whose iterations park; an activity
chooses its outgoing flows once, not per iteration (ADR-005, §2.13); and the compensation
ledger keeps an entry per iteration (§2.10). The loop knows the ordinal of a scope, because it
opens the scope and records it (§2.9.3a).

#### 2.13a.1 The one sanctioned channel: data, not questions

Transparency is about **mechanism**, not about **data**. A node may not *ask*
whether it is decorated — not its track, not the loop, not its driver. It may
*read* iteration state as ordinary data, because that is where the standard
itself puts it: §2.9's attributes are required to be available to expressions
(§13.3.7), and §10.4.3 exposes instance attributes to expressions generally.

So the rule is one rule, not a compromise between two: **the decorator
publishes; it never answers questions.** A node reading `loopCounter` reads a
variable that happens to be bound, exactly as it reads any other — which is
precisely why it stays transparent. A node *asking its driver* what it is would
not be.

#### 2.13a.2 Substitution, not special-casing

The seams that the invariant needs are **chains**, so a decorator inserts itself:

- **Events.** A node registers with its instance, which delegates to the hub. The decorator is
  one more link: it registers itself once per activity and passes a delivery down to the
  iteration that it is for (ADR-006, §2.9.5).
- **Scope.** A request to the loop carries **what to do**; the loop performs it without
  knowing why.
- **Execution.** One dispatch point builds the executor for a node — a decorator
  when it carries loop characteristics, a bare executor otherwise.

### 2.13b A node execution is ONE entity, and that is what a decorator wraps

> **Executing a node is one object's whole job, and a decorator is another
> object with the same job. To whatever drives it, the two are the same
> kind of thing.**

The whole sequence belongs to one **node execution unit**: open the frame, bind the data,
load the declared inputs, run the node's own step, upload the outputs, commit the frame. The
driver finds the unit for this node, runs it and follows the flows.

A decorator implements the same interface and decides what happens once for the activity and
what happens per iteration. If the driver owned a part of the sequence, the decorator would
have to ask it to leave that part out for each iteration.

A node keeps implementing only its own step. The unit is a RUNTIME object that holds
a node; no model element learns about frames or commits.

#### 2.13b.1 The unit answers for the node it holds

A driver does not only run a node; it INTERROGATES it — does it catch events,
is it a human task, does it own a child instance, does it host a scope, is it
an external-worker task. Each answer decides how the driver treats it.

**A node execution unit therefore exposes the
capabilities of the node it holds**, and a decorator answers them ON BEHALF
of its iterations. That is what makes the decorator the registered event subscriber
([ADR-006](ADR-006-events-and-subscriptions.md), §2.9.5).

**Arm, announce, route.** Waiting for an event is three jobs:

| Job | Runs on | Owner |
|---|---|---|
| **Arm** — offer the wait to a durable holder, else register it with the hub | the executing goroutine | **the unit** |
| **Announce** — tell the single-writer loop a waiter exists, and with which definitions | the executing goroutine, **before** the arm | **the unit** |
| **Route** — decide which runner a fired event reaches, and that exactly one does | the **loop** goroutine | **the loop** |

**Route belongs to the loop**, because it also decides an ambiguity: the loop clears a waiter's
entry before it sends, so a second delivery for the same park — the losing arm of an
Event-Based Gateway, a duplicate fire — is dropped rather than delivered twice. A processor's
`ProcessEvent` is only a doorbell: it runs on the HUB's goroutine and hands the event to the
loop.

**The announce precedes the arm.** A wait that is registered before the loop knows of it can
fire into a loop that has nothing to route it to, and the trigger is lost without a word.

**Three things stay outside the unit**, and a unit that absorbed them would
be wrong rather than merely over-scoped:

- **Conditional waits are loop-owned.** Their trigger is the process instance's own data commits, so they are never hub-registered; the unit DECLARES them on
  the announce and the loop arms and sweeps them.
- **Boundary events are not the node's waits.** They guard the ACTIVITY, and
  §2.13 keeps their arming at activity level. A unit that armed them would
  arm them per iteration — a boundary re-armed on every pass is a different
  construct from one that guards the activity.
- **The durable holder registry** decides whether a wait can be externalized
  at all. The unit OFFERS its wait to it; it does not own the decision.

A decorator holds one subscription for N waits of one definition, so the pair *(subscriber,
definition)* doesn't tell its waits apart. The loop's own index names the ordinal too.

#### 2.13b.1a The composition, drawn

```mermaid
flowchart TD
    drv["driver (the token's runner)"] -->|"run(ctx) → flows"| U["«node execution unit»"]
    U -.->|"one of"| P["plain unit<br/>(holds the node)"]
    U -.->|"one of"| D["decorator<br/>(holds N units)"]
    D -->|"iteration 0"| P0["unit"]
    D -->|"iteration 1"| P1["unit"]
    D -->|"iteration N-1"| PN["unit"]
    P --> N1["the node's own step"]
    P0 --> N2["the node's own step"]
    P1 --> N3["the node's own step"]
    PN --> N4["the node's own step"]
```

The questions of §2.13b.1 enter at the first arrow. A plain unit answers for its node, a decorator
for its iterations.

#### 2.13b.1b The unit's lifecycle

One unit is one execution of one node.

```mermaid
stateDiagram-v2
    [*] --> Pending: built for this node<br/>(ordinal known, nothing done)
    Pending --> Preparing: frame opened, iteration data bound,<br/>declared inputs loaded
    Preparing --> Executing: the node's own step
    Executing --> Waiting: the node parks<br/>(event, task, child scope drain, called instance)
    Waiting --> Executing: the wait fires and is applied
    Executing --> Finalizing: the step returned
    Finalizing --> Completed: outputs uploaded, frame committed,<br/>data-change facts emitted
    Executing --> Canceled: context canceled (boundary fire, terminate)
    Waiting --> Canceled: context canceled
    Preparing --> Failed: inputs unresolvable
    Executing --> Failed: the node returned an error
    Finalizing --> Failed: outputs unresolvable or commit refused
    Completed --> [*]
    Canceled --> [*]
    Failed --> [*]
```

**`Canceled` skips `Finalizing` deliberately** — the frame is discarded, so no
output is committed and no flow is followed. An interrupted activity must
leave no partial result behind (§2.7's orderly cancellation, and the same rule
a boundary fire relies on).

**`Waiting` is the state a decorator reads** to answer *what does this activity
await* — the conjunction over its iterations. Whether the instance may leave memory depends on it (§2.13b.1e).

The record needs only two states: an iteration is `completed`, or it is `running` and begins
again after a restore, taking back its task or its called instance. A cancelled ordinal is
terminated, a failed one has an incident (§2.14).

#### 2.13b.1c The decorator's lifecycle, and how it composes

```mermaid
stateDiagram-v2
    [*] --> Activating: the token arrives
    Activating --> Iterating: cardinality resolved (§2.4)
    Activating --> Failed: no count can be had (§2.14)
    Iterating --> Iterating: an iteration completes →<br/>result taken, counts updated
    Iterating --> Iterating: an iteration has an incident →<br/>the others go on (§2.14)
    Iterating --> Stopping: completionCondition fired (§2.7)
    Stopping --> Assembling: remaining iterations canceled
    Iterating --> Assembling: every iteration completed
    Assembling --> Completed: output published,<br/>outgoing flows chosen once
    Iterating --> Failed: the decorator's own work failed (§2.14)
    Activating --> Canceled: context canceled
    Iterating --> Canceled: context canceled
    Assembling --> Failed: the decorator's own work failed (§2.14)
    Completed --> [*]
    Failed --> [*]
    Canceled --> [*]
```

A decorator in `Iterating` may hold iterations in `Waiting`, `Executing` and
`Completed` at once. The driver above sees only the decorator's state. A sequential decorator
holds at most one iteration that isn't over, a parallel one holds N; the machine is the
same.

#### 2.13b.1d Arm, announce, route — the sequence

```mermaid
sequenceDiagram
    participant U as unit / decorator
    participant L as loop (single writer)
    participant H as hub
    participant Hold as durable holder

    Note over U: the node parks
    U->>L: ANNOUNCE — a waiter exists, with its definitions
    Note over L: recorded parked-and-undelivered<br/>(conditional waits armed here — loop-owned)
    U->>Hold: ARM — can you hold this wait?
    alt held
        Hold-->>U: yes (survives dehydration)
    else not held
        U->>H: register(self, definition)
        H-->>U: subscribed
    end
    Note over U: parks on its own channel

    H->>U: fire → ProcessEvent(definition)
    Note over U: doorbell only — runs on the HUB's goroutine
    U->>L: deliver(definition)
    Note over L: ROUTE — resolve the target,<br/>clear the waiting entry so exactly one delivery wins
    L->>U: payload, on the unit's own goroutine
```

Reverse the first two arrows and the ordering rule of §2.13b.1 is what breaks:
a fire reaches a loop that has nothing to route it to. The diagram is the
constraint drawn.

#### 2.13b.1e A token's state is what its executor awaits

> **A track's state is what its executor awaits.**

An activity is one step of its token however many times it executes. So the executions of the
iterations lie BELOW the granularity of the token's state machine, and none of them reports a
step.

| The token is… | Its state |
|---|---|
| running a leaf | executing |
| parked on an event, a task or a called instance | waiting for an event |
| hosting a child scope while its body runs | hosting a scope |
| iterating, and an iteration executes or hosts a scope | iterating |
| iterating, and its iterations only wait for an event, a task or a called instance | waiting for an event |

A composite host doesn't execute: its token forked into a child scope. Whether the instance
may leave memory is decided from these states and from what the executors await.

#### 2.13b.1f Nature travels as attributes, not as states

A state says what the token is DOING. It must not say what KIND of iteration
is doing it: `iterating` is one state, and there is no
`iterating-parallel-multi-instance`. States are switched on all over an engine, and the kind
in them would multiply every switch.

| Question | Answered by |
|---|---|
| what is this token doing? | its **state** (closed, small) |
| what kind of iteration? | an **attribute**: `std_loop` / `mi_sequential` / `mi_parallel` |
| which iteration, and how many? | **attributes**: the ordinal, and §2.9's counts |
| what is each iteration doing? | the token's **iteration view** (§2.9.1) |

The same attributes ride the observability facts. A hosting or iterating token shows an observer
the phase *executing*, so the finer states add no value to anyone's switch.

#### 2.13b.2 Only an Activity is decorable

Loop characteristics attach to an **Activity** (§10.3.8; Tables 10.27 and
10.30 are *Loop Activity* and *Multi-instance Activity* instance attributes).
Events, gateways and data objects are never decorated.

#### 2.13b.3 A scope is not an execution unit

A scope is a **data container with a lifetime**, not a thing that executes: it is opened, it
holds the data its contents resolve against, and it is disposed. The execution unit of a
composite activity opens it and waits for its body. It is not the scope.

### 2.14 A failed iteration is an ordinary incident, at iteration granularity

**One iteration of a Multi-Instance activity failing must not cost the other
N−1 their work, and retrying it must re-run *it* — not the activity.**

The incident contract is ADR-036's. Its unit is the thing that failed and is run again from the
record; for an iterated activity that thing is the iteration.

**The decision.**

- **An executor's failure raises an incident at the activity node, carrying an
  iteration section of the same shape §2.9.1 puts on the token.** Everything
  ADR-036, §2.1 records is recorded — cause chain, attempt count,
  failure-time data snapshot, scope path — plus the iteration context: the
  kind, the total, the completed count, and which ordinal failed.

  The section has the same shape as the iteration view of the token (§2.9.1), so an
  operator reads both without translating.

- **Retry re-creates that executor, and only it.** The decorator rebuilds the
  executor at its ordinal and re-binds its frame; §2.13's rule that frames are
  recomputed from the ordinal rather than persisted makes a retry after
  a restart bind the element at the same ordinal. Every other executor is untouched, running or parked as it was. If the iteration
  was a call, the retry calls again: the failed instance is over.
- **The activity cannot complete while one of its iterations has an open incident.** ADR-036, §2.2 says that an instance cannot complete with an open incident; the same holds for the activity, and for a sharper reason here:
  output assembly is **positional** (§2.6), so completing with an unresolved
  ordinal would publish a collection with a hole in it and call that success.
  The decorator waits; resolution un-sticks it.
- **An iteration with an open incident is still active** in the counts of §2.9: it is neither
  completed nor terminated.
- **The completion condition still cancels remaining iterations — including a
  failed one — and closes its incident as cancelled, with the cause retained.**
  §2.7 lets the model decide the activity is done before every iteration is;
  when it does, the outcome of the remaining iterations is not needed, and a
  failed iteration is a remaining iteration. Leaving the activity stuck on an
  incident whose result the model has just declared irrelevant would let a
  transient fault in one branch defeat an early-completion rule that exists
  precisely to tolerate stragglers. The record is **closed, not deleted** — the
  operator can still see that the iteration failed and why, which keeps the
  standing rule that a failure is never silent.
- **The failed ordinal is visible in both places an operator looks**: the
  iteration view (§2.9.1) shows that iteration as in-incident, and the incident
  query (ADR-036, §2.6) returns a record naming the ordinal. "Which
  iteration failed, and retry that one" is answerable without reading the
  other.
- **Dehydration is unchanged.** A failed executor holds no goroutine — the
  incident record is the continuation — so an iteration whose only remaining
  continuations are operator-waiting iteration incidents is quiescent, exactly
  as ADR-036, §2.2 describes.

**Two failures belong to the activity, not to an iteration.**

- **Before any executor starts** — the cardinality expression, or resolving the
  input collection (§2.4) — nothing has run, there is no ordinal, and the
  incident is an ordinary activity-level one. Retry re-evaluates and begins the
  iteration set from scratch.
- **After iterations have begun**, a failure in the decorator's own work — the
  completion condition (§2.7), output assembly (§2.6) — is also activity-level,
  because no single iteration caused it. But retry here **resumes the decorator
  against its recorded executor set** rather than restarting the activity:
  completed iterations never re-run, which is the same invariant §2.13's
  hydration obeys. Without that distinction, a failing completion-condition
  expression would silently re-execute every completed iteration on retry — the
  duplicate-side-effect failure the recorded executor set exists to prevent.

**Engine note.** BPMN does not define incidents at all; the standard leaves the
reaction to an unhandled failure open (ADR-036, §3). Everything here is an
engine choice about *granularity* — that the unit of failure and retry matches
the unit of execution — and is invisible to a modeler, who sees only that one
iteration of a Multi-Instance activity can fail, be retried and succeed while
its siblings proceed.

---

### 2.15 A fan-out over human work assigns its performer per iteration

An iterated User Task exists to put work in front of **several people at
once** — a review board, a per-line-item confirmation, an independent
multi-party review. Its defining property is that the participants are
*distinct* and their waiting is *concurrent*. Where one person does every
pass, a SEQUENTIAL iteration is the correct construct and already the
simpler one.

**What the standard fixes, and what it leaves to us.** The fan-out is over a
DATA COLLECTION: cardinality is `loopCardinality` evaluated once, or the size
of the collection at `loopDataInputRef` (§13.3.7), and each iteration receives
its own value through `inputDataItem` → `DataInputAssociation` → inner
`DataInput` — an extraction the spec itself calls **under-specified**.
Assignment is a separate mechanism: `PotentialOwner → HumanPerformer →
Performer → ResourceRole` carries a `resourceAssignmentExpression`
(`human-interaction.md`). **The standard never connects the two** — it does
not discuss multi-instance and resource assignment together at all.

So the rule below is an **engine choice**, made because the construct is
meaningless without it, not because §13.3.7 requires it:

> **The performer expression is evaluated in the ITERATION's data context**,
> where that iteration's `inputDataItem` is bound.

That one placement covers both idioms people actually write. A collection of
**users** — the common "review board" shape, and how this is modelled in
practice — has the expression return the item itself. A collection of **work
items** has it return `item.approver`. Neither needs a second mechanism, and
neither is privileged by the object model.

Evaluated outside the iteration, the expression would give every iteration the same
candidates: one task announced N times.

**Who has completed which iteration is kept by ordinal** and published as `ITERATION_OWNERS`
(§2.9.2). A `completionCondition` reads the counts of §2.9 and this map: *2 of 5
approved, by alice and bob*.

**A completion is routed by the engine-minted task id, not by the assignee.** An
iteration may be offered to a GROUP, where the completer is unknown until
someone acts; work may be delegated, so the actor completing need not be the
assignee; and nothing in the object model forbids naming one person twice.
The id is minted by the engine and unique by construction, so correctness
never rests on a modelling choice, while everything a human reads or writes
is in terms of people.

#### 2.15a The decorator is the node's single execution context

A parallel fan-out over human work does **not** need N execution contexts
inside the engine, and must not have them.

The concurrency it exists for is **external**: N people acting at the same
time, in the distributor's inbox. Inside, applying one completion is small
and bounded — bind the payload into that iteration's frame, run its node,
record its output. So the decorator holds N *waits* and applies their
completions **serially, on its own goroutine**, presenting one execution
context to everything outside the node (§2.13a's transparency, seen from the
other side).

This is what makes the construct safe rather than what makes it fast. A delivery is applied to what belongs to the token: its step list, its node and the waits that the
engine holds. N goroutines that traverse it would be a data race with no natural
owner. Serial application removes the race instead of synchronising it.

**Scope of the claim.** It is about a decorated LEAF whose iterations **wait** — for a person, a
message or a called instance. A parallel leaf that waits for nothing runs its iterations at the same time,
each in its own frame. The iterations of a parallel **Sub-Process** are child scopes whose
tracks run concurrently.

**Withdrawal is how "canceled" is realized.** §13.3.7 states that when a
`completionCondition` becomes true the **remaining iterations are canceled**
and the activity completes. For human work, cancelling an iteration means
**withdrawing its task from the distributor** — a task nobody will accept
must stop being offered, or a person acts on work the engine has already
discarded. A late completion against a withdrawn iteration is refused, not
counted. The same holds for an iteration that waits for an event: its wait ends with the
activity, and a message that comes later is free for another receiver. A completion that the
engine accepted just before the condition held belongs to a cancelled iteration and isn't counted either: its message is consumed, and a person has been told that the completion was
accepted. `ITERATION_OWNERS` doesn't name that person, because the iteration isn't completed. The *what* is the standard's; the *how* is this engine's.

#### 2.15b Ownership operations are unchanged; three consequences are not

Claiming is already decided and is **not this ADR's to redecide**:
[ADR-020](ADR-020-human-interaction-execution-model.md), §2.5.2 defines `Claim` (eligible, and not held by another — idempotent for
the holder), `Unclaim` (the holder only) and `Reassign` (unguarded at task
level, nominee still checked). A fan-out changes none of them. Each iteration
is an ordinary parked task with its own id and its own resolved eligibility,
so the operations apply per iteration exactly as they do to a lone task.

Three things follow that ARE this ADR's, because they only arise when N
iterations of one activity exist at once.

**One actor may hold and complete several iterations.** No guard forbids it,
and none is added. "Each participant answers once" is a business rule, not an
engine invariant — a supervisor covering two absences is a legitimate model —
and §2.6.1 already gives the model the means to enforce it where it matters:
a `map` result keyed by the assignee with **ErrorOnKeyRewrite** makes a second answer under the same assignee a fault. Putting the rule in the engine would be
policy in the wrong layer, the same reason ADR-020 leaves `Reassign`'s
authority with the embedder.

**A withdrawn iteration takes its ownership with it.** When a
`completionCondition` fires (§13.3.7) the remaining iterations are canceled,
and someone may be holding one of them. The withdrawal reaches the
distributor, the iteration's `actualOwner` ceases to exist with the task, and a
later `Complete` or `Unclaim` naming it must be **refused** — not silently
accepted, and not counted toward the result. A person acting on withdrawn
work must be told it is gone.

**`actualOwner` is per iteration.** It cannot be otherwise once N exist, and
§2.9.2's `ITERATION_OWNERS` (activity id → ordinal → actual owner) already
records it that way. The consequence to hold onto is for the **performer
register**, whose rule is "keep the last completer": for an iterated activity
that answer is arbitrary among N, so it stays only for compatibility and
`ITERATION_OWNERS` is the honest source — as §2.9.2 already states.

## 3. Standard grounding

| Claim | Source |
|---|---|
| Standard Loop attributes & semantics | [multi-instance.md §Standard Loop](../bpmn-spec/semantics/multi-instance.md); [activities.md §StandardLoopCharacteristics](../bpmn-spec/elements/activities.md) (§13.3.6) |
| MI cardinality (expression \| collection), fixed at activation | [multi-instance.md §Cardinality](../bpmn-spec/semantics/multi-instance.md) (§13.3.7) |
| `isSequential` sequencing | [multi-instance.md §Sequencing](../bpmn-spec/semantics/multi-instance.md); [activities.md §MultiInstanceLoopCharacteristics](../bpmn-spec/elements/activities.md) |
| `completionCondition` cancels remaining | [multi-instance.md §Completion](../bpmn-spec/semantics/multi-instance.md) |
| `behavior` = All/None/One/Complex event throwing | [multi-instance.md §Event throwing / §ComplexBehaviorDefinition](../bpmn-spec/semantics/multi-instance.md); [activities.md §MultiInstanceLoopCharacteristics / §ComplexBehaviorDefinition](../bpmn-spec/elements/activities.md) |
| `ImplicitThrowEvent` as the complex-behavior event | [events.md §ImplicitThrowEvent](../bpmn-spec/elements/events.md) |
| Data split/assemble, output visibility barrier | [multi-instance.md §Data semantics](../bpmn-spec/semantics/multi-instance.md) |
| Compensation ordering | [multi-instance.md §Compensation](../bpmn-spec/semantics/multi-instance.md) |
| Loop Activity runtime attribute (`loopCounter`) | [instance-attributes.md §Loop Activity](../bpmn-spec/semantics/instance-attributes.md) — Table 10.27, §10.3.8 |
| MI runtime attributes, inner/outer split, and the sum invariant | [instance-attributes.md §Multi-instance Activity](../bpmn-spec/semantics/instance-attributes.md) — Table 10.30, §10.3.8 |
| Instance attributes are expression-accessible | [data.md §XPath bindings](../bpmn-spec/semantics/data.md) (§10.4.3) |
| Per-iteration data arrives via `inputDataItem` → `DataInputAssociation` → inner `DataInput`; the extraction is **under-specified** | [multi-instance.md §Constraints](../bpmn-spec/semantics/multi-instance.md) (§13.3.7) |
| A human task's performer comes from `ResourceRole.resourceAssignmentExpression` (`PotentialOwner → HumanPerformer → Performer → ResourceRole`) | [human-interaction.md §ResourceAssignmentExpression](../bpmn-spec/elements/human-interaction.md) |
| **The standard is SILENT on combining multi-instance with resource assignment** — it never discusses the two together, so §2.15's per-iteration evaluation of the performer expression is an **engine choice**, not a mandate | [human-interaction.md](../bpmn-spec/elements/human-interaction.md), [multi-instance.md](../bpmn-spec/semantics/multi-instance.md) — absence of any cross-reference |

What is an engine choice is listed in §2.11.

---

## 4. Alternatives considered

- **A child scope for every parallel iteration, also of a leaf.** Rejected: the frame
  isolates an execution already, and a leaf has nothing to run in a scope (§2.2).
- **An iteration scope around all iterations.** Rejected in §2.2a.
- **Incremental output publication.** Write each iteration's output into the
  shared collection as it completes, rather than at activity completion.
  Rejected: a concurrent activity could read a half-assembled collection, which the standard
  recommends against (§13.3.7) and the engine rules out (§2.6), and the
  completion order of a parallel activity would become visible.
- **The values of an iteration in the scope around the activity**, where every expression would
  find them by the usual walk up. Rejected: two activities that iterate side by side would
  overwrite each other's (§2.9.2).
- **A called instance as a composite iteration with a scope in the caller.** Rejected: the
  scope would be empty, because the body and its data are in the called instance (§2.13).
- **`behavior` without `Complex`.** Rejected: §13.3.7 defines it, and it is what lets a model
  react to progress.
- **Standard Loop via a self-looping sequence flow.** Ask modellers to draw an
  explicit gateway-and-back-edge instead of supporting `StandardLoopCharacteristics`.
  Rejected: it is a first-class BPMN marker in the conformance scope and changes
  the diagram's meaning (a marked activity vs. an explicit cycle).

For the execution model of §2.12:

- **Keep control on the loop; move only the behavior throw off-loop.** Rejected: control stays on
  the wrong goroutine, and the throw needs machinery of its own to come before the
  completion.
- **Relax the single-writer invariant.** Let the decorator open scopes and update positions
  directly under a lock. Rejected: two goroutines would write the lifecycle state, which
  [ADR-017](ADR-017-channel-based-event-processing.md) rules out.
- **Fire-and-forget async throw.** Rejected: the catch races the activity's completion.

## 5. Consequences

- One iteration concept serves Task, Sub-Process and Call Activity.
- Two activities that iterate at the same time don't see each other's values. A node after an
  iterated activity can't read the counts by their plain names; it reads `RUNTIME/ITERATIONS`.
- Parallel Multi-Instance multiplies work: N called instances, N tasks, N scopes. An error
  in the accounting would show as an activity that completes too early or never, so there is one barrier and
  one owner of it (§2.12).
- A completion condition that fires after two of five iterations of a parallel Call Activity
  terminates three durable instances, each with its own record. The model doesn't show that cost.
- The conditions of §2.7 and §2.8 run again and again, so they should be cheap and free of
  side effects.
- The width of a parallel activity is not limited by the engine. A collection that comes from
  outside can be large, and the model has to bound it. `loopMaximum` bounds a Standard Loop.

## 6. References

- [SAD-001](SAD-001-vision-and-architecture.md), §5, §15.3
- [ADR-023 — Sub-Process & Call Activity Execution Model](ADR-023-sub-process-and-call-activity.md) — the execution-scope model reused here
- [ADR-018 — Boundary Events & Activity Interruption](ADR-018-boundary-events-and-activity-interruption.md) — boundary catch for behavior events; per-iteration cancellation
- [ADR-006 — Events & Subscriptions](ADR-006-events-and-subscriptions.md) — event throwing/catching
- BPMN 2.0 §13.3.6 (Standard Loop), §13.3.7 (Multi-Instance); vendored extract
  [multi-instance.md](../bpmn-spec/semantics/multi-instance.md),
  [activities.md](../bpmn-spec/elements/activities.md),
  [events.md](../bpmn-spec/elements/events.md)

---

## Open questions

None.

---

## Document History

| Version | Date | Author | Change |
|---|---|---|---|
| v.1 | 2026-07-19 | Ruslan Gabitov | Initial version. The iteration model: one loop-characteristics family carried as an activity marker (§2.1); per-iteration isolation by the mechanism that fits the activity kind (§2.2); Standard Loop's condition surface (§2.3); Multi-Instance cardinality fixed once at activation (§2.4); sequential vs parallel (§2.5); split-in/assemble-out with the visibility barrier strengthened from the spec's recommendation to a guarantee (§2.6); the completion condition (§2.7); `behavior` event throwing, boundary-catchable (§2.8); and the per-instance and aggregate runtime attributes (§2.9). |
| v.2 | 2026-07-21 | Ruslan Gabitov | **The iteration decorator** (§2.12). A composite looped activity iterates on the activity's own off-loop execution rather than under control code on the per-instance loop goroutine, requesting scope operations through a request/response protocol that keeps the loop the single writer. This is what makes the §2.8 behavior throw an ordinary off-loop emit with a deterministic boundary catch, instead of a self-deadlock or a nondeterministically dropped catch. |
| v.3 | 2026-08-10 | Ruslan Gabitov | **The node execution model** (§2.13) — one model for every node kind and its conjunction with loop characteristics: a node executor runs one instance and owns its wait, a decorator holds N and implements the same interface, and the decorator is the node's single registered event processor, which is what makes an iterated *waiting* activity buildable. With it: §2.2's single isolation rule (a frame per iteration always, a scope only where the activity is a scope host), §2.9.1's one token carrying its iteration state, §2.6.1's result strategies (last-wins default, array/map/reduce declared), §2.9.2's engine-published RUNTIME values, and §2.14's iteration-granular incidents. |
| v.4 | 2026-08-15 | Ruslan Gabitov | **Decorator transparency as an invariant** (§2.13a): no participant's behaviour branches on the decorator's presence — the decorated node is driven exactly as it would be directly, and no driver learns the node iterates; §2.13a.1 fixes the one sanctioned channel — a node may read iteration state as ordinary published data, but may never ask whether it is decorated. **§2.9 re-grounded on the standard's own attribute set** (Tables 10.27/10.30, §10.3.8) rather than an engine convention, with §2.9a stating the 0-based `loopCounter` as an explicit deviation. **§2.9.3**: an instance's identity is derived (scope path + activity id + ordinal), not minted, so it is stable across restore with nothing stored. |
| v.5 | 2026-08-16 | Ruslan Gabitov | **The node execution unit** (§2.13b): executing a node is one object's whole job — arm, announce, run, await, route, complete — so decorating an activity wraps one thing rather than wrapping part of it and asking a driver to suppress the rest. §2.13b.1e makes a token's state what its executor awaits, which is what lets residency fall out of the model instead of being implemented beside it. |
| v.5.1 | 2026-08-17 | Ruslan Gabitov | **§2.2a records the iteration scope as a rejected alternative** — §2.9.2's reserved read-only RUNTIME source already isolates engine-published values, and by *who answers the read* rather than by position in a tree, so a scope would add a level to every per-instance path for isolation a supplier already provides. **§2.15** decides the human-interaction fan-out: the performer expression is evaluated in the iteration's data context, the completion account is kept by assignee while routing stays on the engine-minted task id, §2.15a makes the decorator the node's single execution context (N waits, completions applied serially), and §2.15b names the three consequences ownership acquires when N instances exist at once. The values of an iteration are bound to the iteration and never to the scope around the activity (§2.9.2). An iterated Call Activity runs like a Task that waits, one called instance per iteration (§2.13). Every counted iteration has a slot in the output collection (§2.6), and a negative count is an error (§2.4). §2.6: the model may give the split item an `ItemDefinition`, and a datum of the activity with the same one comes first. §2.13: what a restored iteration of a composite sees. §2.9.2: the items of a collection can't take a name of the engine. |
