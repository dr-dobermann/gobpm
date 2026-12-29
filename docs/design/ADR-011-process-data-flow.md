# ADR-011: Process Data Flow

| Field | Value |
|---|---|
| Status | Draft (v.13 — flips back to Accepted when the changes of the comments land) |
| Version | v.13 |
| Date | 2026-12-29 |
| Owner | Ruslan Gabitov |
| Refines | [ADR-001 Execution Model](ADR-001-execution-model.md) |

> **Scope.** This decides the engine's **model-layer data-flow semantics** — *what*
> is evaluated when data crosses an activity or event: the `ItemDefinition` /
> `IoSpec` / `InputSet` / `OutputSet` / `DataAssociation` model, how an input set
> is selected, how data states gate that selection, how associations copy data,
> what in-process service code may read, and the shape the model layer should
> take. It is the sibling of [ADR-010](ADR-010-process-data-model.md): ADR-010
> decided **where** data lives and the runtime contract it is evaluated against
> (container scopes, the data plane, execution frames); this ADR decides **what**
> the model evaluates against that contract. ADR-010, §2.6 explicitly deferred the
> model-layer data semantics here. Durable persistence (ADR-033),
> the model-layer **layering** of executor contracts (ADR-012), and
> observing instance data **from outside** the process (ADR-013)
> are out of scope — see §2.8.

## 1. Context

### 1.1 What the standard requires

BPMN 2.0 (§8.4.10, §10.4, §13.3.2) defines a precise model for how data flows
into and out of activities and events.

- **Items are typed and item-aware elements carry them.** An `ItemDefinition`
  describes a structure (`structureRef`, `itemKind` Information/Physical,
  `isCollection`). Every data-carrying element — `DataObject`, `Property`,
  `DataInput`, `DataOutput` — is an `ItemAwareElement`: it references an
  `ItemDefinition` and carries an optional `dataState`. The standard makes
  `dataState` semantics **engine-defined** (§9), but treats **availability** —
  whether an item currently holds a usable value — as a first-class condition.
- **An activity's I/O is declared by an `InputOutputSpecification`.** It holds
  ordered `dataInputs`/`dataOutputs` and **at least one** `InputSet` and **at
  least one** `OutputSet`. An `InputSet` is a named set of `dataInputRefs` that
  together form *one valid way* to start the activity; it may mark some of them
  `optionalInputRefs` (may be unavailable at start) or `whileExecutingInputRefs`
  (evaluated during execution). `InputSet` declaration order is **significant**.
  An **empty** `InputSet` means the activity needs no data to start.
- **Input-set selection is ordered and availability-gated** (§10.4.2). When an
  activity is ready, its `InputSet`s are evaluated in declaration order; the
  **first** one all of whose *required* inputs are available is selected, and
  every `DataInputAssociation` targeting that set's inputs executes. The standard
  says that if no set is available the activity **waits** until one becomes so
  (re-evaluation timing left to the engine).
- **Output sets mirror inputs, with an IORule.** At completion the first
  available `OutputSet` is selected and its `DataOutputAssociation`s execute; if
  none is available the engine raises a runtime exception. An `InputSet` may pin,
  via `outputSetRefs`, which `OutputSet`s are legal to produce — the **IORule** —
  and a mismatch at completion is a runtime exception.
- **Data associations copy, with three shapes** (§10.4.2). A `DataAssociation`
  moves data from source(s) to one target: a `transformation` expression whose
  result *replaces* the target; or per-`assignment` `from`→`to` copies; or, with
  neither, a plain copy that allows **exactly one** source. Tokens never flow
  along associations. A source in the **unavailable** state blocks the
  association.
- **Events carry data without input sets** (§10.4.2). A throw event's
  `DataInputAssociation`s fill its inputs from context when it fires; a catch
  event's `DataOutputAssociation`s push the triggering element's data into
  context. Events have no `InputSet`/`OutputSet` and never wait on data.
- **Evaluation is synchronous to the lifecycle, by copy** (§9). There is no
  parallel data plane; an activity does not become Active until its selected
  set's associations complete, and emits no tokens until its output associations
  complete. Every association is a *copy* — later changes to a source do not
  propagate.

### 1.2 What the engine has today

ADR-010 decided the runtime data plane (per-instance container scopes, the
execution frame, copy/commit semantics, per-execution parameter instances), and
this ADR's own v.1–v.5 landings built the **model layer** on top of it. As of v.6
that layer is settled:

- The item-aware **model is in place** — `ItemDefinition` / `ItemAwareElement` with
  the closed three-value state (`Undefined` / `Unavailable` / `Ready`),
  `Parameter`, `DataAssociation`, `Property`, `DataObject`. There is **no** reified
  `Set` type — the `IoSpec` owns its `DataInput` / `DataOutput` parameters directly
  (v.2), with required / optional / while-executing as per-parameter attributes.
- **Single-set evaluation works.** One `InputSet` / one `OutputSet` per activity
  with a real required-availability check and association execution; availability
  gates the start but never waits (§2.3). Ordered multiple-set selection and the
  IORule pairing remain a deliberate non-goal (§2.8).
- **The model layer was cleaned up** (v.1–v.5) — a single-ownership I/O graph,
  set-evaluation separated from storage, value-vs-notification separated,
  compile-time-checked event construction, `Process.Validate()` at registration,
  and the two earlier defects gone.
- **In-process service code reads data.** The polymorphic `Operation` (§2.6, v.5):
  an in-process Go operation composes a narrow public reader over process
  properties + runtime variables (by name, or `SOURCE/addr` per ADR-010, §2.7) with
  optional message I/O; an external message operation stays message-only.

What the layer **could not** do as of v.6 — the gap §2.9 closed — was reach
*into* a value. An `ItemDefinition`'s structure was **opaque**: a value was flat
— a scalar (`Variable`) or a homogeneous list (`Array`), with no record kind and
no engine-visible shape — so mapping, associations, expressions, and conditions
could address a *whole* value but not `order.items[0].price`, and could not
build a nested output (§2.9).

**(v.7)** The structural slices S1–S4 have since landed: values are navigable
(`Record` beside `Collection`), writable through paths, change-detected by
commit-diff, and native Go structs participate through cached adapters. What the
kind set still lacks is a **data-keyed dictionary**: `scalar｜list｜record` has no
kind whose keys are *data* rather than schema, so a process cannot hold a
dictionary it grows key-by-key, and a native `map[string]V` struct field
participates only as an opaque, non-navigable scalar leaf (the S4 builder's
deliberate fallback). §2.9.7 closes that.

### 1.3 Why now

The Parallel gateway and the data plane (ADR-005, ADR-010) made concurrent,
data-carrying execution real. The model layer is now the limiting factor:
element-completion work (more task and event types), data-driven gateways, and a
genuinely useful service API all stand on a settled data-flow conception. ADR-010
deferred this layer explicitly; this ADR settles it. **(v.6)** With that layer now
settled, the limiting factor becomes *structural* reach-in — expressions,
conditional / gateway conditions, and rich input/output mappings all need to see
*into* values, which the opaque structure cannot support; §2.9 settles that.
**(v.7)** The concrete driver §2.8 said the map kind waits for has arrived:
processes genuinely hold data-keyed dictionaries (accumulating results under
run-time keys), and the landed S4 adapter tier makes the `map[string]V` gap
visible in practice — a native map field is the one common Go shape the engine
cannot navigate; §2.9.7 settles that. Per
our standing principle — an earlier document supports the work, it does not cage
it — where the model conflicts with this conception, the code is fixed during
implementation.

## 2. Decision

### 2.1 The item-aware data model is the standard's, kept minimal

gobpm keeps the BPMN item-aware model verbatim in its vocabulary:
`ItemDefinition` (structure, kind, collection flag) typing every
`ItemAwareElement` (`DataObject`, `Property`, `DataInput`/`DataOutput` as a
`Parameter`). Data **state** is the engine's own concern (§9), and gobpm defines
exactly three: **Undefined** (no value ever set), **Unavailable** (declared but
not yet holding a usable value), **Ready** (holds a usable value). These three
are sufficient for selection and association gating; gobpm does **not** introduce
domain `DataState` values (Draft/Approved/…) — those are a modelling concern a
process expresses with its own data, not an engine primitive. The state set is
closed by decision; a future need reopens it here, not ad hoc.

**(v.6)** The `structure` an `ItemDefinition` types is no longer opaque: §2.9
makes it a navigable `scalar｜list｜record` composition the engine can address
by path. The state model here and the set semantics (§2.2/§2.3) are untouched —
v.6 refines *what a value's shape is*, not *when it is selected or committed*.

### 2.2 One input set and one output set per activity

An activity has **exactly one** `InputSet` and **exactly one** `OutputSet` — the
standard's cardinality minimum (≥1 each). Because there is always exactly one of
each, gobpm does **not** reify a `Set` object: an activity's input set **is** its
list of `DataInput` parameters and its output set its list of `DataOutput`
parameters, held directly by the `InputOutputSpecification`. `InputSet` /
`OutputSet` remain as **BPMN vocabulary** for those per-direction lists, exposed
as `IoSpec` views, not as a separate stateful type (§2.7). gobpm does **not**
model multiple sets or the ordered, data-driven selection between them; multiple
I/O sets are an explicit non-goal (§2.8) on the same principle as §2.3 — a set
*chosen by which data happens to be available* is hidden, non-diagram branching,
and every real alternative is modelled with a gateway or boundary event.

The rich within-set distinctions the standard defines are kept, as
**per-parameter attributes** rather than set membership: a `DataInput` is
**required** unless flagged `optional` (the standard's `optionalInputRefs` /
`optional` attribute, default `false`); a `DataOutput` likewise
(`optionalOutputRefs`); `whileExecuting` marks the niche inputs/outputs the
standard evaluates *during* execution. Only the multi-set *selection* is dropped.

```mermaid
flowchart TD
    R["Activity ready to start"]
    R --> A{"all REQUIRED inputs of the input set available?"}
    A -->|yes| S["execute the input DataInputAssociations (copy into the frame)"]
    A -->|a required input is unavailable| X["error/incident — never a wait (see 2.3)"]
    S --> Ex["activity executes"]
    Ex --> C["execute the output DataOutputAssociations (commit from the frame)"]
```

- **Required vs. optional, within the one set.** An input is *required* unless it
  is in `optionalInputRefs`. When the activity is ready, every **required** input
  must be available; an optional input may legitimately be absent. A required
  input that is unavailable is an error (§2.3 — never a wait).
- **While-executing inputs.** `whileExecutingInputRefs` are evaluated *during*
  execution, not at start — a hook the activity lifecycle exposes; they do not
  gate the start.
- **Inputs fill, outputs commit.** The input associations execute when the
  activity starts, copying into the execution frame's input instances (ADR-010
  copy semantics); the output associations execute at completion, committing from
  the frame. If no output is produced where one is required, that is an error —
  gobpm never silently produces nothing.
- **Empty sets are first-class.** An empty `InputSet` means "starts with no data";
  an empty `OutputSet` means "produces no data" — the common case for today's
  tasks, modelled explicitly, not as a degenerate validity result.

- **One item definition once per direction.** Two inputs of an activity, or two of its
  outputs, may not share an `ItemDefinition`, because the engine finds a parameter by the
  id of its item. A document that does so is refused at import.

The model layer is shaped (§2.7) so single-set evaluation is a small,
self-contained component over the `IoSpec`'s parameter lists. The conception
scopes to one set; re-introducing multiple sets would mean reintroducing a `Set`
abstraction and ordered selection over it — a reshape, not a drop-in extension
(§2.8) — an accepted trade-off for the simpler model.

### 2.3 Availability gates selection; it never makes the activity wait

The standard says an activity with no available input set **waits** until one
becomes available. **gobpm rejects this.** A data-availability wait is a *hidden
synchronization*: a token sits and waits on a condition that does not appear
anywhere on the process diagram, so the behaviour is unobservable to the modeller
and effectively undefined. It is the same hazard gobpm avoids in control-flow
synchronization — implicit gates the diagram does not show.

**Decision.** When an activity is ready and **no** `InputSet` qualifies (no set
has all its required inputs available), gobpm raises an **error / incident** — it
does not wait and does not re-evaluate. Likewise an unavailable required source
of a selected association, or no available `OutputSet` at completion, is an error.
If a process must pause until some data is present, the modeller expresses that
**explicitly** with a catch event or a gateway — a construct visible on the
diagram — not by relying on an invisible data gate.

> **Engine note — deviation from BPMN §10.4.2.** The standard's text:
> *"If NO InputSet is available, execution waits until the condition is met
> (timing out of scope)."* gobpm deliberately does not implement this wait. The
> availability **state** and the **optional/required** distinction are kept —
> they decide *which* set is selected and *which* inputs may be absent — but the
> *wait* is replaced by a fail-fast error. Rationale: a non-diagram-visible data
> wait yields unpredictable, unmodellable behaviour; explicit waiting belongs to
> events/gateways. This is a permanent gobpm semantics, not a deferral.

### 2.4 Data associations copy, in the standard's three shapes

A `DataAssociation` evaluation follows §10.4.2 exactly: a `transformation`
expression whose result **replaces** the target; or each `assignment` evaluated
`from`→`to`; or, with neither, a **single-source** plain copy. Every association
is a **copy** — consistent with ADR-010's frame/commit model, a value taken into
an input does not track later source changes. A source in the **Unavailable**
state blocks its association; under §2.3 that surfaces as a selection failure or
an execution error, never a wait. The expression-driven shapes evaluate through
the engine's `ExpressionEngine` (ADR-002), so the transformation/assignment
language is swappable.

**What each expression may be (v.10).** §2.4 named the three shapes; it did
not say what the expressions in them address, and the two halves of an
`assignment` are not the same kind of thing.

- A **`transformation`**, and an assignment's **`from`**, are ordinary
  expressions: evaluated through the `ExpressionEngine` against the
  **activity's data context** — the same resolver every other consumer reads
  through (§2.9.2), so a mapping expression reads the association's sources,
  the node's own data and structural paths into any of them, and
  `order.items[0].price` resolves exactly as it does in a gateway condition.
  The result is a value. The association's **sources** decide whether the
  association may execute at all (the availability gate below); they do not
  narrow what its expression may see — §10.4.2 constrains the gate, not the
  visibility.
- An assignment's **`to` is a data path, not an arbitrary expression.** It
  addresses where the value lands — the association's target itself (a path
  with no steps, which is the whole-value write), or a field or element
  inside it — and it resolves through the same walk, writing by
  §2.9.3's rule: the walk reaches the **parent** and mutates through its
  capability, so the owner enforces its own shape (a typed value rejects an
  unknown field by construction; a dynamic record accepts an assembled one),
  and a violating write is an error rather than a silent coercion.

The narrowing is an **engine choice**, and a deliberate one. §10.4.2 defines
`to` as an Expression evaluating to "any element in context or sub-element of
it", which in the general case demands an evaluator that yields a location
rather than a value — a second, lvalue-shaped contract on top of the one
expression seam this engine has. The narrowing costs nothing a modeller
reaches for: a path already addresses every element and sub-element the
engine holds (§2.9.2/§2.9.3 exist precisely for that), and **practice agrees**
— Camunda 7's input/output mapping, the mainstream substitute for these
shapes, takes a plain variable **name** as its target
([camunda7/input-output-mapping.md](../camunda7/input-output-mapping.md) §1).
A path is strictly more than that name and strictly less than an lvalue
evaluator. A document whose `to` is not a resolvable path is refused where it
is read, never silently copied whole.

**One shape at a time.** An association carries a `transformation` **or**
`assignment`s, never both. §10.4.2 numbers the three cases without forbidding
the combination, and its rules would compose — the transformation replaces the
target, then each assignment writes into the result — but nothing in the
standard fixes that order, no practice exercises it
([camunda7/input-output-mapping.md](../camunda7/input-output-mapping.md) §2),
and a mapping whose two halves fight over one target is a modelling mistake
worth catching. So this is an **engine choice**, refused where the association
is built. It is the reversible direction: admitting the combination later
needs only a decision, while inventing an order now would fix one nobody
asked for.

**Sources follow the shape.** With neither expression shape, **exactly one**
source is legal — the standard's own rule 3
([data.md](../bpmn-spec/semantics/data.md) §10.4.2, p225) — which is why a
multi-source association is legal only in the company of a transformation or of
assignments, whose expressions say what is taken from which source.
Under a transformation the sources gate availability whether or not the
expression names them (rule 1: "sources are used as scope-availability gate
but need not be referenced inside the Expression"), and the spec body puts
their cardinality at "zero (0) to many" — a clause the vendored extract does
not carry, quoted in full at `pkg/model/data/association.go`'s package
documentation. Availability gating itself is unchanged by this section: an
unavailable source fails fast rather than waiting, per §2.3.

### 2.5 Events carry data without sets

Throw and catch events follow the standard's event model (§10.4.2): a throw
event's input associations fill its inputs from the execution environment when it
fires; a catch event's output associations push the triggering element's data
into the environment. Events have **no** `InputSet`/`OutputSet` and, by §2.3 and
by the standard alike, **never wait on data** — a throw event with an unavailable
required input is an error at fire time. The process-level half of this — the
process's own `DataInput`s and `DataOutput`s as a declared contract, bound at
launch and read at normal completion — is decided by
[ADR-040](ADR-040-process-io-contract.md). The Start/End special case
(process `DataInput`s as targets of a Start event's output associations;
process `DataOutput`s as sources of an End event's input associations) is
decided there too (§2.7): an event's data parameters are the association
ends a Data Object, a Data Store, or the process's own contract wires to,
and a launch born from a Start event's trigger fills the contract from the
payload before it is checked.

### 2.6 The Operation is polymorphic by execution locus; in-process code composes message and reader access

A `ServiceTask`'s `Operation` is **polymorphic**. BPMN fixes the *message
contract* of an Operation (`inMessageRef`/`outMessageRef`/`errorRef`) but leaves
*how* it is implemented engine-defined — `implementationRef` is a mechanism hint
(`##WebService`, `##Unspecified`, or vendor-specific). gobpm splits the kinds by
**where the implementation runs**, and lets in-process code **compose** its
data-access methods rather than forcing one:

- **External message operation (canonical).** An out-of-process implementation
  (a web service, a connector — an `Implementor`). Data flows in through the
  operation's `inMessage` (bound from the activity's `DataInput`s by data
  associations) and out through its `outMessage`; the implementation sees **only
  its message**. It is message-only **by locus** — an out-of-process service
  cannot be handed an in-process reader — which is exactly the decoupled,
  conformant path for external services.
- **In-process Go operation (gobpm-native).** An in-process Go functor. It
  receives the **narrow, public, read-only data reader** (the data plane's
  addressable reads — [ADR-010, §2.7](ADR-010-process-data-model.md): default
  scope by plain name, named sources by `SOURCE/var`, discovery
  `GetSources`/`List`) **and** its **optional bound input message**, may declare
  an **optional output message**, and **returns its result** (committed by the
  `ServiceTask`, filling the output message when one is declared). Message-based
  and reader-based access **compose**: the author uses the reader, the message
  I/O, or both — whichever the task needs. This is a deliberate extension to the
  standard's message-only Operation, registered in the conformance scope
  ([SAD-001, §14.2](SAD-001-vision-and-architecture.md)); `implementationRef`
  marks the mechanism.

The split is by **execution locus**, not by data-access method — the correction
over the earlier "the Go kind is message-free, the message kind cannot reach
scope" framing, which restricted in-process code for no reason the conformance
boundary requires. The boundary that *does* matter is preserved: **ambient scope
access is confined to in-process code**. An external service never receives a
reader (it can't), so the canonical message contract stays pure and decoupled;
an in-process functor — code running *as part of* the execution — composes its
message I/O and reader access freely. The reader's properties:

- **Reader, not the environment.** A *narrow read-only* interface, not the internal
  runtime environment. Service code is user-facing and must not depend on internal
  engine types; the reader is the public surface (its placement relative to the
  layering decision is the layering ADR's, but its *existence and shape* are
  decided here). It offers read-by-name / read-by-id and nothing else — no scope
  mutation, no lifecycle, no event access, and **no write** (a Go operation returns
  its result; the `ServiceTask` commits it as the activity's output).
- **Runtime variables are read via the `RUNTIME` data source.** The engine's
  read-only runtime variables (`STARTED_AT`, `STATE`, `TRACKS_CNT`, …) are a named
  data source; the functor reads them by their explicit path `RUNTIME/<var>`
  (ADR-010, §2.7), which never intersects the process's own properties — a
  process may keep its own `STATE`. The addressing is explicit, not hidden.
- **Read, not observe-from-outside.** This is *in-process* access — code running
  *as part of* the process execution. Observing an instance's data from *outside*
  (a caller inspecting a running instance's properties / runtime variables) is a
  separate concern: the public engine API is write-only today (the audit's §2.2),
  and that belongs to the observability ADR, not here.

A Go operation is thus a first-class data consumer: it reads a process property
(plain name) and a runtime variable (`RUNTIME/<var>`), and — when the task warrants
it — also consumes/produces messages, returning its result the way in-process Go
code should be able to, without compromising the canonical (external) message
contract. The author decides whether to combine the two access methods or use one.

The **node-level** message-handling seam (a `SendTask` producing, a `ReceiveTask`
consuming, throw/catch message events) — e.g. `MessageProducer` / `MessageConsumer`
role interfaces — is a separate concern that lands with the `SendTask`/`ReceiveTask`
executors (a future SRD), where there are several implementors to force its shape;
it is not needed to grant the in-process composition above.

### 2.7 The model layer is shaped for the conception

The data-flow model must be a clean foundation for §2.2–§2.6. gobpm prescribes the
target shapes (the implementing SRD does the file-level work):

- **No `Set` type; the `IoSpec` owns parameters directly.** Because an activity
  has exactly one input and one output set (§2.2), a reified `Set` object carries
  no information beyond the `InputOutputSpecification`'s own per-direction
  parameter lists. gobpm therefore **drops the `Set` type**: the `IoSpec` owns its
  `DataInput`/`DataOutput` parameters directly, each carrying its own
  `optional`/`whileExecuting` attributes, and exposes `InputSet()`/`OutputSet()`
  as views over those lists. This **supersedes the earlier two-sided
  `Parameter`↔`Set` graph** (and the single-ownership remediation SRD-008 used to
  harden it) — with no `Set`, there is no cross-type invariant to keep. Mutation
  has one owner, the `IoSpec`.
- **Set evaluation is a distinct concern from storage.** The input/output **set
  evaluation** (§2.2 — required-availability check, association execution) is its
  own component over the `IoSpec`'s parameter lists, not methods smeared across the
  storage types.
- **A value holds data; change-notification is separate.** The collection value
  type holds elements and nothing else. Change-notification (the callback/observer
  mechanism) is a **separate, opt-in decorator** over a value, not embedded in it
  — and it must not impose asynchrony on the synchronous evaluation the standard
  requires. (Where a change-notification mechanism is later needed — e.g. for
  conditional events — it is designed there, on this separated seam, not baked
  into every collection.)
- **Event construction is checked at the type level.** The eight runtime-type-
  assertion adapter interfaces are replaced by a construction mechanism that pairs
  a trigger with its event kind at compile time (a mismatched trigger/event is a
  build error, not a runtime surprise). Activities and events converge on **one**
  options idiom rather than two opposed ones.
- **The process is validated at registration.** `Process` gains an explicit
  `Validate()` (a well-formed graph: flows connect existing nodes; no dangling or
  mistyped elements — the unchecked type assertions become guarded), run when the
  process is registered, **before** its snapshot is built, so a malformed graph
  fails with a clear error instead of producing a broken snapshot. No separate
  *freeze* is introduced: the snapshot already **is** the frozen model —
  `snapshot.New` copies the graph into its own maps and the running instance
  executes a per-instance `Clone()` of it, so the live `Process` is never read
  during execution and post-registration mutation cannot reach a running instance.
- **The two defects are corrected.** Collection key-listing returns the index set,
  not a double-length half-nil slice; parameter removal mutates through a pointer
  receiver, not a copy. (Mechanical; named here so the conception is complete, but
  they carry no design weight.)

### 2.8 Non-goals and out of scope

- **Multiple input/output sets (a non-goal — deliberate BPMN deviation).** gobpm
  models exactly one `InputSet` and one `OutputSet` per activity (§2.2); the
  standard's ordered, data-driven *selection* among several sets, and the IORule
  pairing (`outputSetRefs`/`inputSetRefs`), are not implemented. Rationale: a set
  chosen by which data is available is hidden, non-diagram branching — the same
  hazard as the data wait (§2.3) and OR-join synchronization — and in practice
  alternative input/output modes are modelled clearly with gateways or boundary
  events. The optional/required and while-executing distinctions are kept as
  per-parameter attributes within the single set, so nothing practical is lost.
  Re-introducing multiple sets would require reintroducing a `Set` abstraction and
  ordered selection over it — a reshape, not a drop-in extension — an accepted
  trade-off for the simpler single-set model (§2.7). This deviation and the
  no-wait deviation (§2.3) are registered in the engine's conformance scope
  ([SAD-001, §14.1](SAD-001-vision-and-architecture.md)).
- **Mapping a vendor's own I/O mapping onto these shapes (v.10).** Once an
  association evaluates expressions, a vendor construct that does the same
  thing — Camunda 7's `camunda:inputOutput` — has, for the first time, a home
  in this model. Whether the converter maps it is **not decided here**: it is
  a converter-dialect question, governed by
  [ADR-024](ADR-024-process-interchange-converters.md), §2.14's rule that the
  dialect never motivates a new model type but maps what already exists. This
  ADR only makes the home exist.
- **Where data lives and the runtime contract** — ADR-010 (container scopes, the
  data plane, frames, copy/commit, last-committed-wins). This ADR evaluates
  *against* that contract.
- **Durable persistence / serialization** of data —
  [ADR-033](ADR-033-persistence-and-state.md).
- **Layering of executor / reader contracts** (which package the public reader and
  the node-executor interfaces live in, so `pkg/model` stops importing internal
  packages) — the layering ADR. This ADR decides the reader's *existence and
  shape*; its *placement* is reconciled there.
- **Observing instance data from outside the process** (a caller reading a running
  instance's properties / runtime variables; the write-only public API) — the
  observability ADR.
- **Data-driven gateways and conditional events** (control flow reacting to data)
  — element-completion work; they consume this model but are not decided here.
  **(v.6)** §2.9.4's committed changed-path seam is the substrate a conditional
  event subscribes to (re-evaluate its `condition` when a referenced variable
  changes); the events themselves remain element-completion work.
- **(v.12) A reflection-free engine.** Data that the engine assembles is read
  without `reflect`. A host's own struct is read through it by default, and without
  it once the type has a table (§2.9.5). Small uses, such as the comparison of two
  scalars in a diff or the name of a type in an error, aren't a goal either.
- **(v.6) A full schema / type system.** Shape is investigated by traversing the
  value graph (§2.9.1) for navigation and owner-enforced write-checking; there
  is no stored schema artifact, no XSD validator, no constraint language, no
  coercion engine — and resolving `import` / `structureRef` to an external XSD
  is not decided here.
- **(v.6) The structure of foreign provider data.** A `SOURCE/addr` provider
  (ADR-010, §2.7) keeps its address space opaque; engine-native structural
  navigation is for engine-managed values only (§2.9.2).
- **(v.7) Non-string-keyed native maps.** The map kind (§2.9.7) makes
  `map[string]V` struct fields navigable; a Go map with any **other** key type
  (`map[int]V`, `map[K]V` over a comparable struct, …) stays what it is today —
  an opaque, whole-value scalar leaf in the adapter tier. Key **stringification**
  is rejected: it is a silent coercion (against §2.9.3's fail-loud posture),
  format-ambiguous (`1` vs `01`, negative numbers, composite keys), and
  irreversible on the write path. A type that needs a non-string-keyed map
  navigable lifts itself per-type through the custom-adapter hook (§2.9.5's
  registry), not through an engine-wide coercion rule. *(The map kind itself,
  deferred here through v.6 "until a concrete driver arrives", is decided in
  §2.9.7 — the driver arrived: see §1.3.)*

### 2.9 Structural data: navigable values (v.6)

v.1's §2.1 kept `ItemDefinition.structure` **opaque** — one whole `Value` the
engine reads and writes entire. That was enough while activities exchanged whole
scalars and homogeneous lists. Service-task and mapping work exposed the gap:
mapping and conditions can address a **whole** value but cannot reach *into* it —
no `order.items[0].price`, no assembling a nested output. v.6 closes it by making
structure first-class, and does so **on the standard's own terms**:
`ItemDefinition.structureRef` is defined as "the concrete data structure
(typically an XSD complex type or element)" (§8.4.10, Table 8.47) — BPMN data is
*meant* to be structured; gobpm had simply kept the structure opaque. This
extends §2.1 (the item model) without reopening §2.2/§2.3 (set cardinality and
the no-wait rule are untouched).

#### 2.9.1 The value model — `Record` joins `Collection` on the `Value` family

Structure is expressed **the Go way — as optional capability interfaces on the
existing `Value`**, not as a parallel node-tree type system. The engine already
has this pattern: `Collection` is the optional list capability discovered by type
assertion. v.6 mirrors it with **one new capability**:

- **scalar** — a `Value` implementing neither capability (today's `Variable`);
  a path step into it is a clean resolution error;
- **list** — a `Value` implementing `Collection` (`values.Array`, read and written
  whole, §2.9.8; the standard's `isCollection` / an XSD `maxOccurs > 1`);
- **record** — a `Value` implementing the new **`Record`** capability: ordered
  field names (`Keys`), field read (`Field`), structural field write
  (`SetField`) — an XSD complex type's element set;
- **map (v.7)** — a `Value` implementing the **`Map`** capability: homogeneous
  values under **data** keys — arbitrary non-empty strings, not identifier field-names —
  with deterministic key enumeration, entry read/write, and first-class entry
  **deletion** (§2.9.7). A genuinely distinct kind from a record: a record's
  keys are its *schema*; a map's keys are *data*.

The kind set is these four, and it is closed until a decision here reopens it.

A node's *kind* is **which capability it implements** (one type assertion); a
`Value` must implement **at most one** structural capability — kind probes test
in one documented, fixed order, and the model does not define a value that is
simultaneously a record and a map. **(v.11)** An adapted Go struct without a
readable field, such as `time.Time`, is a scalar: a path has nothing to enter. A
leaf's type is the existing `Value.Type()`. Nesting composes to **any depth**
because a field's value may itself be a `Record` or `Collection`. One new
concrete type ships — an insertion-ordered **`values.Record`** — for
dynamic, engine-assembled data; native Go objects satisfy the same capability
through adapters (§2.9.5), so both navigate identically and nest inside each
other. **(v.7)** The map kind ships its own dynamic concrete — a generic
**`values.Map[T]`** mirroring `Array[T]`: homogeneity is enforced by the type
parameter, and `Map[any]` is the zero-setup dictionary for engine-assembled
data (§2.9.7).

**A value does not contain itself.** A dynamic value refuses a write that would put
it inside itself, at any depth. An adapted Go object may still form a cycle, since
the host owns it; a diff, a walk over the shape and a checkpoint refuse it with an
error that names the path. A host object has no identity that a walk could compare,
so a walk refuses a value nested deeper than 1000 levels.

**A clone shares nothing that a path can reach.** It copies nested values and, in an
adapted Go object, also what its pointers, slices and maps lead to; a cycle stays a
cycle inside the clone. So a write to a clone never shows in the original. A part
that no path can enter is copied as Go assigns it.

**The schema is not a stored artifact — it is the value graph itself.** Shape
is investigated by *traversing* the same capabilities (small free helpers: a
one-level "fields and their kinds at this path" and a full-descent walk), so
there is no separate schema type to declare or keep in sync; a typed value
answers its shape from its Go type even before it holds data. An
**under-specified** item — `itemSubjectRef` omitted, which the standard
explicitly permits (§10.4.1: "MAY be omitted if the modeler doesn't want to
specify structure") — stays a dynamic, opaque scalar, exactly as today.
Navigation is method dispatch over these interfaces; what stands behind them for a
host's own struct is decided in §2.9.5.

#### 2.9.2 Path addressing lives in the data-access seam, not in mapping

Reach-in is `order.items[0].price`: `.field` descends into a **record**, `[i]`
indexes a **list**, and **(v.7)** `["key"]` — a double-quoted,
backslash-escapable string in brackets — selects a **map** entry
(`rates["EUR"].value`). The bracket forms do not collide: a bare number is a
list index, a quoted string is a map key (`[0]` indexes a list; `["0"]`
addresses the map key `"0"`). Inside the quotes a backslash forms exactly two
escapes, `\"` and `\\`; any other is an error. Only a map key can be quoted, so a name of a datum or a field
contains none of `.`, `[` and `]`, and no `/` either (ADR-010, §2.7). Crucially this is a property of **data access** — the
`data.Source` / scope resolver — **not** of the mapping code. So **every**
consumer navigates through the one resolver: input mapping, output mapping,
expressions, and **sequence-flow / gateway conditions**
(`ConditionalEventDefinition.condition` and a flow's `conditionExpression` read
structural paths the same way). `Source.Find(ctx, "order.items[0].price")`
returns the addressed leaf or subtree; a gateway condition `order.total > 100`
resolves through the identical path walk.

**Reconciliation with ADR-010, §2.7 (addressable access).** ADR-010 already
owns address-based access to **foreign** data via pluggable providers: the
leading `SOURCE/` split (on the first `/`) selects a provider and hands it an
**opaque** address. That is unchanged. Structural addressing operates in a
**different layer with different characters**: a plain name resolves to a value
as today, then `.`/`[]` walk *into* the **engine-managed** value the engine can
see. `/` is the **provider seam** (external data, structure opaque to the engine,
the provider parses its own address); `.`/`[]` is **structural navigation**
(engine-managed data, structure engine-visible). They compose without clashing —
`BUSINESS/order.items[0].price` still rides to a provider verbatim, while a
process-local `order` value is walked natively.

#### 2.9.3 Read and write both flow through the path

The path resolves on **both** sides. Read: address a leaf or subtree. Write:
`WithOutputMapping` (and a `DataOutputAssociation`) MAY target a nested field —
set `order.items[0].price`, or **assemble** a record/list output — closing the
write-gap that the pre-v.6 model had, where mapping and associations could
replace **whole** values only. The
write walks to the **parent** and mutates through its capability (`SetField` /
the collection's index write), so the owner enforces its own shape: a **typed**
value rejects an unknown field or a type clash *by construction* (its `SetField`
knows only its real fields); a **dynamic** `values.Record` is permissive and
accepts assembled fields. **(v.7)** A **map** write is permissive on the *key*
by definition — keys are data, so `SetPath` on `rates["EUR"]` upserts the entry
— while the *value* side stays owner-enforced (a typed `values.Map[T]` or an
adapted `map[string]V` rejects a value-type clash). Missing intermediate
records on the path are created
when the target permits it — **(v.7)** a step followed by `["key"]` vivifies an
empty dynamic map, exactly as a following `.field` vivifies a record and a
following `[i]` a list; a violating write is an **error**, never a silent
coercion — the same fail-loud posture as §2.2's "never silently produce
nothing".

#### 2.9.4 Change notification by commit-diff — the Conditional-Event substrate

"Which data changed" is answered at **commit**, not by a value callback. At
`Scope.Commit` the scope **diffs** the committed value graph against its prior
and produces a **committed changed-path set**, exposed as an internal seam. This is
the reopening the §2.7 maintenance rule anticipated ("a change that needs an
in-value callback reopens the relevant decision here") — and it decides
**against** an in-value callback, keeping §2.7's value-vs-notification separation
intact: the value never embeds notification; the **scope** detects change at the
commit boundary.

Rationale, over a per-`Value` subscription:

- **Correct visibility boundary.** §10.4.2 wires data copies into the
  activity-lifecycle transitions (input associations on Ready→Active, output on
  Completing→Completed), so a committed variable change lands at an activity
  boundary — which is exactly commit. A subscription on a `Value` fires on
  transient, mid-activity frame writes — not a committed variable change.
- **Robust to the execution model.** Frame-clone-then-replace (ADR-010) drops a
  value's callbacks on clone and replaces the whole datum on commit, so an
  in-value subscription is fragile by construction; the scope owns commit, so the
  diff is authoritative.
- **One signal, many consumers.** The changed-path set feeds **DataChange
  observability now** — v.6 finally wires the deferred `KindDataChange` facts
  (one `Value_Added` / `Value_Updated` / `Value_Deleted` per changed path, per
  ADR-013) — and drives **Conditional Events**
  ([ADR-006](ADR-006-events-and-subscriptions.md), §2.7): a condition is evaluated
  again when a commit changes the data it reads. The data plane never names its
  consumers.

**What is compared.** Each datum of the commit is compared with the datum it
replaces; other data are not walked. A datum that replaces nothing is reported as
added. While both sides have the same kind, the diff descends into their fields,
entries and elements, and an entry names the deepest path that changed, in the
grammar of §2.9.2. A part that was added or removed gives one entry, without
entries for its inner parts; a part whose kind changed gives one `Value_Updated`.
Two scalars are equal when their payloads are deeply equal. A change that a host
makes to its own wrapped object outside a commit is not reported.

**A diff can fail.** It reads list elements, record fields and map entries through
interfaces that a host may implement. A missing or nil part counts as absent. Any
other failed read, and a value that contains itself (§2.9.1), stop the diff: the
commit applies nothing and returns an error that names the path, and the operation
that asked for the commit fails. Data committed without their changes would leave a
Conditional event waiting for a change that has already happened. A checkpoint could
not store such a value either, so it is refused before it enters the scope.

**The dormant in-value subscription mechanism is removed.** The
`Updater` / `UpdateCallback` machinery (per-value registrations with an async
per-value fan-out) had zero consumers and was deleted with the first slice that
reshaped the value types, per the stale-interface rule.
**`ChangeType` (`Value_Added/Updated/Deleted`) is retained and retargeted** as
the commit-diff's change-kind vocabulary — each diff entry is a
`(path, ChangeType)` pair — keeping the wire names the ADR-013 phases
already mirror.

#### 2.9.5 Go interop: native objects behind a per-type adapter

A host's **own Go struct participates directly**, without conversion: the object
satisfies the `Record` / `Collection` / `Map` capabilities, and the engine navigates
the **live value**. An **adapter** of the type answers these capabilities. The path
walk, the writes, the diff and the conditions see only the capabilities and never
learn which adapter answers.

**Which adapter answers for a type (v.12).** The first of these that exists, wherever
the type appears: as the wrapped object, a field, an element or an entry.

1. **A factory** that the host registered for the type. It builds the view itself and
   serves types that the host can't change, or wants to show in another form.
2. **The value itself**, if it is already a `Value`: it takes part as it is. Only an
   object that the host wraps on purpose is shown by its visible fields even then, if
   it has any: the type may build its own `Value` on that adapter.
3. **A table** that the host registered for the struct type: the list of its fields,
   each with the name of its path step, a function that returns the address of the
   field, and what the field is: a scalar, a list, a map, a pointer to a struct, or a
   type with an adapter of its own.
4. **Reflection**, for any other struct, list or string-keyed map. The struct type is
   walked once, and the names and positions of its fields are kept. Each access then
   reaches the field through `reflect`.

A pointer is asked for as it is declared first: a factory of `*Item`, or a `*Item` that
is a `Value`, answers for a field of that type. Only if there is neither, the pointer is
followed and its target asked for; a nil pointer is an absent value then. An object is
wrapped by its address, so the type asked for is that of the object.

A factory goes before a table whichever of them was registered first, because a host
doesn't control the order in which its packages start. A second table for one type is
refused. Of two factories the one registered last answers.

**What `Get` returns.** `Get` of an adapted struct returns the Go struct itself, copied
as Go assigns it, so what its pointers, slices and maps lead to is shared. `Get` of a
dynamic `values.Record` returns a `map[string]any`.

A view keeps the adapter it was built with, and so does its clone. Every new view, one
of a nested part included, asks for the adapter anew, so a registration also reaches the
parts of an object that was wrapped before it. Registering at the start of the program
avoids such a mixture.

**Reflection stays the default.** It needs no preparation, and its price is small: a
read of a field through it takes tens of nanoseconds, while one step of a process
takes tens of microseconds. What it can't give is a check by the compiler, and that is
what a table is for: a renamed or removed field breaks the build and not a running
process.

**A table changes nothing that a process can see.** With the same names and the same
fields, a type answers the same paths with the same values, accepts and refuses the
same writes, is cloned by the same rules (§2.9.1) and gives the same changes in a
diff, whether it has a table or not. Adapters nest freely in both directions, and an
object that a described and an undescribed part share stays shared once in a clone.

**What a table uses `reflect` for.** The fields of the type are read, written and
cloned without it. It remains in three places:

- when the table is registered, to check it;
- to name a type, to see that a pointer is nil, to tell in a clone whether a pointer, a
  list or a map was met before, and to put the clone of a `data.Value` into its place;
- to store a value whose type differs from the type of the field, though Go lets it
  be assigned, such as a `[]string` in a field of a named slice type.

A part without a table inside a described struct keeps its own adapter.

**A table is checked when it is registered**, and a wrong one is refused as a whole.
Refused are: a type that isn't a struct, an empty, invalid or repeated name, a missing
function, a function that doesn't lead to a field of the struct itself, a second name
for one field, and a scalar that a path could enter. A refusal leaves the adapter that the type had. The function has to return
the address of one and the same field at every call; that can't be checked and is the
duty of the host.

A field that the table doesn't name is invisible to the process, as an excluded one is.
The process sees the fields in the order of their places in the struct, not in that of
the table. Only fields without a size, such as a `struct{}`, can share a place; those
keep the order of the table.

**Tags name the fields for everything that builds an adapter by itself.** `gobpm:"..."`
gives a field its name (`ID` → `id`) or excludes it. Reflection reads the tags at the
first use of a type, and the generator at its run. A table written by hand states the
names itself and reads no tags.

**A generator writes the tables from the tags (v.12).** It is run by `go generate` for
the struct types that the host names. A struct type of the same package that they
reach through their visible fields gets its table too: otherwise the check by the
compiler would silently end at the first nested struct. The generated code registers
the tables at the start of the program, so nothing else in the host changes.

The generated code also breaks the build when the struct **and its table drift
apart**: when a field was added, removed or renamed, or its type, its tag or its place
changed after the last run. Without this a new field would stay invisible to the
process without a word. A type that the generator can't describe is refused, and
nothing is written.

The names of the functions, the form of the generated file and the messages are
settled by the accompanying requirements document.

#### 2.9.6 Phasing — conception now, implemented in slices

This section decides the **whole** structural model; the implementation lands
**incrementally** (the ADR-005 pattern — decide once, build in slices), each a
conformance-preserving increment landed by its own SRD:

- **S1 — the value model + read-path addressing.** The `Record` capability and
  the dynamic `values.Record`; the shape-by-traversal helpers; path resolution in
  the data-access seam; **conditions, expressions, and mapping reads** navigate
  structural paths (the §2.9.2 acceptance criterion). The dormant
  `Updater`/`UpdateCallback` machinery is deleted here (§2.9.4 — the value types
  are being reshaped anyway); `ChangeType` is kept for S3.
- **S2 — write-path.** Nested set / build in output mapping and associations,
  owner-enforced shape checks (§2.9.3).
- **S3 — commit-diff + DataChange wiring.** The changed-path seam (§2.9.4),
  emitting `(path, ChangeType)`, and its first consumer — the `KindDataChange`
  facts deferred by ADR-013.
- **S4 — native-struct interop.** The structural-adapter contract, the registry of
  adapters, the adapter by reflection, and the `gobpm:"..."` tag vocabulary (§2.9.5).
- **(v.7) S5 — the map kind.** The `Map` capability and the dynamic
  `values.Map[T]`; the `["key"]` path step on read, write, and vivify; the
  per-entry commit-diff walk; the adapter tier's `map[string]V` lift (§2.9.7).
  Additive over S1–S4 — no landed surface changes shape; the S4 "map field is
  an opaque leaf" fallback narrows to non-string-keyed maps (§2.8).
- **(v.12) S6 — tables and their generator** (§2.9.5). Additive: neither the engine
  nor a type without a table changes.

This ADR was to be **Accepted** once S1 proved the model, with S2–S4 refining it.
**(v.7)** S1–S4 have landed; S5 rides the same pattern — one conception here,
landed whole by the accompanying maps SRD.

#### 2.9.7 The map kind — homogeneous values under data keys (v.7)

v.6 recognized the map as a distinct, additive future kind and parked it in
§2.8 pending a concrete driver; the driver arrived (§1.3), and this section
decides it. **A map is a dictionary whose keys are *data*** — arbitrary non-empty
strings produced at run time — where a record's keys are its *schema*. That one
difference drives every choice below. An empty key is refused by the constructors of
the map, by a write of one entry and in a path. A map of the host that is adapted
(§2.9.5) is taken as it is.

**The capability.** `data.Map` joins `Record` / `Collection` as the fourth kind
(§2.9.1): key enumeration (`Keys`), entry read, entry upsert, and entry
**delete** — deletion is first-class *because* keys are data (a record never
loses a schema field at run time; a map legitimately loses an entry). Values
are **homogeneous** — one value shape under all keys, the Go-map contract —
and may themselves be records, lists, or maps: nesting composes as everywhere
else.

**Determinism over Go's randomized iteration.** Go map iteration order is
deliberately random; the engine's enumeration surfaces must not be. Every
surface that enumerates map entries — `Keys`, the shape/walk helpers, and above
all the commit-diff — enumerates in **sorted key order**. A map has no
insertion order worth preserving (unlike `values.Record`, whose order is its
schema's); sorting is the one canonical order that is stable across clones,
commits, and process restarts, so diffs, `DataChange` facts, and walk output
are reproducible.

**Whole-value semantics follow the homogeneous kinds.** The dynamic
`values.Map[T]` mirrors `Array[T]` (§2.9.1): `Get` snapshots to a
`map[string]T`; `Update` **replaces** the entry set with the given one —
`Get`/`Update` round-trip, and a replace can express deletion. The
merge-on-`Update` posture of `values.Record` does *not* transfer: a record
merges because unknown keys are schema violations to reject; a map has no
unknown keys, so "merge" would silently become an upsert that can never
remove — surgery belongs to the entry operations, wholesale replacement to
`Update`.

**Path, write, and diff.** `["key"]` is the map step in the one path grammar
(§2.9.2) — read, write (upsert + vivify, §2.9.3), and conditions all walk it
through the same resolver. The commit-diff (§2.9.4) walks a map like a record
— per entry, union of old and new keys, emitting `(path, ChangeType)` with
`Value_Added` / `Value_Updated` / `Value_Deleted` per key — so map changes
feed `KindDataChange` facts and the conditional-event substrate with no new
vocabulary.

**Native `map[string]V` participates through the same adapter seam** (§2.9.5):
a string-keyed map field is of the map kind and is served over the **live** map —
wrap, not convert — exactly as structs and slices already ride `Record` /
`Collection`. Non-string
key types stay opaque leaves (§2.8). This narrows S4's deliberate "map field is
an opaque leaf" fallback to the shapes that genuinely cannot carry a path key.
One **engine note**: a host language's map value may not be *addressable* (Go's
is not), so for a native map the write contract is **entry-level** — the whole
value under a key is replaced or removed, live — while a *composite* value read
out of a native map is a navigable **snapshot** (a deep write into it fails
loud rather than mutating a detached copy). The dynamic `values.Map` has no such
limit; this bounds only the native-interop tier, and the landing SRD records it.

**Standard grounding.** BPMN's own data model needs no dictionary kind —
`ItemDefinition.structureRef` points at "the concrete data structure, typically
an XSD complex type or element" (§8.4.10, Table 8.47), and XSD composes records
and lists; the standard is silent on data-keyed dictionaries. The map kind is
therefore an **engine choice** — a Go-interop and modelling convenience, not a
conformance item — recorded as such, like the other deliberate engine choices,
in SAD-001's engine-choices scope at landing.

#### 2.9.8 A list is read and written whole (v.11)

A list answers `Get` and `Update` as a map does (§2.9.7): for the whole value.
The iteration cursor that `Collection` carried is removed, together with every
method that moved or reported it. `Count`, `GetAll`, `GetKeys`, `Add`, `Insert`,
`Delete` and `Clear` stay.

- **`Get`** returns a snapshot: a Go slice of the element type of the list.
  Changing the slice does not change the list. An element that is itself a `Value`
  is cloned with everything inside it; any other element is copied as Go assigns
  it, so a plain Go pointer still leads to the same object. An empty list yields an
  empty slice, never `nil` and never a panic.
- **`Update`** replaces all elements. It accepts exactly a slice of the element
  type, `[]T`, or a `[]any` whose every element is assignable to `T`; nothing is
  converted, so a `[]string` is refused by a list of `any`. Any other value, an
  untyped `nil` included, is refused with an error that names both types, and the
  list stays as it was, never half replaced. An empty slice empties the list.
- **One element** is read by `GetAt` and written by `SetAt`. `SetAt` at the index
  equal to the length appends. Any other index outside the list is an error, never
  a panic.

A native slice behind an adapter is written in the host's own object; inside a
native map it is a read-only snapshot (§2.9.7).

So `Update` with the result of `Get` copies a list of the same element type
completely, and the copies of §2.4 need no rule of their own for lists.

**Results of iterations keep their kind.** They are collected into one list of `any`.
A scalar is collected as it is; a record, a list or a map is collected as its clone,
and not as a plain Go object. It stays navigable by a path, and a checkpoint can
store it.

**Why the cursor goes.** It made a list the only kind whose `Get` returned a part
of the value: a copy lost every element but one without a word, and an empty list
had no answer. A position belongs to the reader and not to the data: two readers
of one list moved each other's cursor. The engine itself never used it to iterate.

## 3. Consequences

- **Activity I/O has real, availability-gated semantics.** The single input/output
  set gets a genuine required-availability check and association execution — closing
  the engine's data-binding gap (it stood on a partial "default-Ready" check) without
  the complexity of multi-set selection.
- **Behaviour is predictable: no hidden data-driven control.** A process never
  silently blocks on invisible data conditions (no wait, §2.3) and never silently
  picks a different input/output mode based on available data (no multi-set
  selection, §2.8). Missing required data fails loudly; both waiting and branching
  are always something the diagram shows. Two deliberate, documented deviations from
  the standard, flowing from one principle.
- **Service code becomes a real data consumer, without bending the standard.**
  The `Operation` is polymorphic by execution locus: an external message
  operation stays message-only (decoupled, conformant — by locus), while an
  in-process Go operation composes a narrow public reader (process properties +
  runtime variables by name) with optional message I/O and takes its return —
  ambient scope access confined to the in-process kind.
- **The model layer gets simpler and safer.** No `Set` type (the `IoSpec` owns
  parameters directly), selection separated from storage, value-vs-notification
  separated, compile-time-checked event construction, a validated process, and the
  two defects gone — a foundation later element work builds on.
- **Cost: a substantial model-layer refactor.** The I/O graph, the collection
  value, event options, and the process container all change shape; the implementing
  SRD(s) stage this and keep `make ci` green per step. The reader API adds a
  parameter to the service-implementation signature — a public surface change the
  layering ADR later places.
- **(v.6) Data becomes navigable end to end.** One path resolver in the
  data-access seam serves reads, writes, conditions, and expressions — reaching
  `order.items[0].price` is uniform, with no per-consumer special-casing;
  whole-value mapping remains the degenerate (empty-path) case.
- **(v.6) The deferred DataChange facts get a home.** Commit-diff (§2.9.4) is the
  signal ADR-013 reserved `KindDataChange` for; wiring it needs no in-value
  callback, and the same seam later makes conditional events cheap.
- **(v.6) Cost: a new capability, a resolver, a diff, and an adapter seam.** The
  `Record` capability + `values.Record`, path resolution, commit-diff, and the
  adapter registry are real new surface, landed in slices S1–S4 (§2.9.6) each
  keeping `make ci` green.
- **(v.12) Cost: a described type is written down twice**, as a struct and as a
  table. The generated table can't fall behind silently (§2.9.5); one written by hand
  can miss a new field, and only the host can notice it.
- **(v.7) The kind set is complete for Go-shaped data.** With the map kind
  (§2.9.7), every common Go data shape — scalar, slice, struct, string-keyed
  map, nested any way — participates in paths, conditions, mappings, writes,
  and change detection; the one deliberate residue is the non-string-keyed
  native map (§2.8), liftable per-type via the custom-adapter hook.
- **(v.7) Cost: a fourth kind threads through every kind-probe surface.** The
  path grammar gains the quoted-key step; the kind classifier, shape/walk
  helpers, write walker with its vivify rule, commit-diff, and the adapter
  builder each gain one map arm — additive at each seam (no landed surface
  changes shape), landed as slice S5 (§2.9.6) keeping `make ci` green.
- **Maintenance rule.** Data state stays the closed three-value set (§2.1);
  availability gates selection but never waits (§2.3); a value type never embeds
  notification (§2.7). A change that needs a new data state or a data wait reopens
  the relevant decision here, it does not work around it. **(v.6) The in-value
  callback question was reopened and decided:** change is detected by commit-diff
  at the scope (§2.9.4), so the value *still* embeds no notification.

## 4. Alternatives considered

- **Keep the single "are default params Ready?" check.** Cheap, but it ignores the
  optional/required distinction and availability gating entirely, and silently
  mismodels any I/O spec that uses them. Rejected for a real single-set evaluation
  (§2.2).
- **Implement the full multiple-set selection (the standard's §10.4.2).** Ordered
  evaluation of several `InputSet`s, first-available selection, the IORule pairing.
  Conformant to the letter, but it is data-driven branching the diagram does not show
  — the same hidden-control hazard as the data wait — and in practice the feature is
  near-unused (tools barely expose it; engines barely implement it); every real
  alternative input/output mode is clearer as a gateway. Rejected on the modelling
  principle (§2.8); re-adding it would be a reshape (reintroducing a `Set`
  abstraction), an accepted trade-off for the simpler single-set model.
- **Implement the standard's data-availability wait.** Conformant to the letter,
  but introduces exactly the hidden, non-diagram synchronization gobpm rejects
  (§2.3) — unpredictable, unmodellable blocking. Rejected on the modelling
  principle, not on cost.
- **Defer the wait rather than reject it** (the author's first proposal). Treats
  the wait as a future target gated on data-change subscriptions. Rejected by the
  owner: the wait is undesirable *in principle* (hidden synchronization), not
  merely unimplemented — holding it as a target would invite re-introducing the
  hazard. Fail-fast is the permanent semantics.
- **Pass the internal runtime environment to service functors.** Simplest wiring,
  but leaks internal engine types into user-facing service code — the very
  layering coupling a later ADR must remove, and a hard-to-narrow surface.
  Rejected for a narrow public reader (§2.6).
- **Bolt a reader onto every operation** (the v.2 §2.6 shape). Gives ambient
  read access to *all* services, contaminating the standard's message-only
  Operation even for external/conformant ones. Rejected for the locus-based split
  (§2.6): an external message operation stays pure (it cannot receive an
  in-process reader); ambient scope access is confined to the in-process Go kind,
  which the standard already sanctions via the engine-defined `implementationRef`
  mechanism.
- **Force the in-process kind to be message-free** (the v.3/v.4 §2.6 shape).
  Split the kinds by *data-access method* — message-only vs reader-only — so a Go
  functor could not also use messages. Rejected (§2.6 v.5): the conformance
  boundary only requires that *external* services stay message-only; restricting
  *in-process* code from composing message I/O with reader access is gratuitous.
  The split is by execution locus; in-process authors compose both methods.
- **Leave the model-layer shapes as they are and fix only the two bugs.** Cures the
  symptoms, leaves the two-sided I/O graph, the in-value async notifications, the
  runtime-asserted event options, and the unguarded mutable process — the
  structural drag the audit flagged (3.1–3.3). Rejected: the conception needs a
  clean foundation, not a patched one.
- **A richer/extensible `DataState`** (domain states as an engine primitive).
  Rejected: the standard makes domain state values a modelling concern, not an
  engine one; three states suffice for selection and gating, and an open set adds
  surface with no execution semantics behind it.
- **(v.6) Provider-only reach-in** (extend ADR-010's opaque address space). Realize
  `order.items[0].price` entirely as a provider concern — a structural/JSONPath
  provider under `SOURCE/addr`, plus a write-side on the provider contract.
  Rejected: it leaves structure **opaque to the engine**, so conditions and
  expressions can be neither shape-validated nor optimized, change-notification and
  codegen have no first-class home, and every structural feature would live inside
  each provider. Providers stay right for **foreign** data (§2.9.2); engine-managed
  data earns a first-class tree.
- **(v.6) A parallel node-tree type system** (a `Node` union — scalar/list/record
  — beside `Value`, plus a stored `Schema` and a `ToTree/FromTree` codec). The
  first-draft shape. Rejected as cumbersome and un-Go: two type systems with
  adapters between them, a schema to declare and keep in sync, and a conversion
  codec per native type. The chosen model extends the existing `Value` family
  with one capability interface (`Record`, mirroring the existing `Collection`),
  derives shape by traversal, and navigates native objects live (§2.9.1/§2.9.5).
- **(v.12) No `reflect` on any access, for every native struct.** The promise of
  v.6–v.11: walk a type once, then use a cached accessor. It can't be kept: without
  code written for the type, Go reaches a field of an unknown type only through
  `reflect`. Rejected as a rule for all types and kept as what a table gives.
- **(v.6) Generated code as the only way for a native struct.** Rejected: it makes a
  build step the price of admission. It stays a choice per type.
- **(v.12) A generator that writes whole adapters**, with the methods of every
  capability for every type. Rejected: locks, index checks, refusals and the clone
  would be repeated for each type and could differ from the adapter by reflection. A
  table holds only what differs between types, can be read in a review and can be
  written by hand.
- **(v.12) Tables only, without a generator.** Rejected: a table of a large struct is
  dull to write, and nothing tells the host that a new field is missing in it.
- **(v.12) No tables, only a faster adapter by reflection.** The speed alone would
  allow it. Rejected: a wrong name would still show only in a running process.
- **(v.6) Change notification by per-`Value` subscription** (the Camunda model).
  Register a callback on the value object, fire on change. Rejected for *this*
  execution model (§2.9.4): frame-clone-then-replace drops callbacks on clone and
  swaps the whole datum on commit, so the subscription is fragile, and it fires on
  transient frame writes rather than committed variable changes. Commit-diff is
  both more robust here and better aligned with §10.4.2's boundary-scoped
  data-copy semantics.

## 5. Enterprise-readiness recommendations

Advisory, not gating — conventions the landing SRD(s) and later work should follow:

- **Surface data-flow failures as incidents, not panics.** An unavailable required
  input, or no available output where one is required, is an operational event a
  process owner must see and act on. Model it as a structured, classified failure
  (an incident, when the incident/fault-tolerance work lands) carrying which
  activity and which input failed — never a bare error or a silent no-op.
- **Validate I/O specs at build, not just at run.** `Process.Validate()` (§2.7)
  should reject a malformed `IoSpec` (no input set, a set referencing an undeclared
  input) when the model is built, so authoring errors fail at construction with a
  clear message, not mid-execution.
- **Document the no-wait deviation for modellers.** §2.3 is a real divergence from
  BPMN; user-facing docs must state it plainly — "gobpm does not wait for data;
  unavailable required input is an error; model waiting with an event/gateway" —
  so a modeller coming from another engine is not surprised.
- **Keep the service reader read-only and minimal.** The §2.6 reader must not grow
  into a general scope handle; a service that needs to *write* does so through its
  declared outputs, preserving the copy/commit discipline. A read-only reader keeps
  service code from coupling to engine internals.
- **Mask values in data-flow logs.** Logging set selection and association
  evaluation aids debugging, but log *names, ids, states, and availability* — never
  values, which are business-sensitive (consistent with ADR-010's recommendation).

## 6. Open questions

- None. The one-set scope (multiple I/O sets a non-goal), the availability/no-wait
  semantics, the service reader shape, the data-state closed set, and the model-layer
  target shapes are all decided above. **(v.6)** The `Record` capability model,
  the path-addressing syntax and its ADR-010 reconciliation, commit-diff change
  detection (with the `Updater` removal), and the interop with
  native structs are likewise decided (§2.9). The exact `Record`/adapter signatures, the path parser, the traversal
  helpers, the diff algorithm, the tag vocabulary, and the refactor sequencing
  are implementation concerns for the landing SRD(s), not open conception
  questions. **(v.7)** The map kind is likewise decided (§2.9.7): the capability
  shape, sorted enumeration, replace-on-`Update`, the `["key"]` grammar with its
  list/map bracket disambiguation, first-class deletion, and the
  `map[string]V`-only adapter lift (no key stringification, §2.8). The exact
  `Map` signatures, the quoted-step lexer, and the diff/vivify mechanics are the
  landing SRD's concern.

## 7. References

- [SAD-001](SAD-001-vision-and-architecture.md), §14
  Conformance & Compliance Scope; §14.1 registers the two intentional BPMN
  deviations this ADR decides (the no-wait rule §2.3, the single-set rule §2.8).
- [ADR-001 Execution Model](ADR-001-execution-model.md) — the two-layer
  runtime and lifecycle this data flow is synchronous to; the data side it refines.
- [ADR-010 Process Data Model](ADR-010-process-data-model.md) — **where** data
  lives and the runtime contract (container scopes, the data plane, execution
  frames, copy/commit). §2.6 deferred the model-layer semantics decided here; this
  ADR is its sibling continuation. **(v.6)** §2.7 addressable access is the seam the
  structural path walk (§2.9.2) extends, and frame-clone-then-replace is why
  change-detection is commit-diff (§2.9.4).
- [ADR-013 Instance Observability](ADR-013-instance-observability.md) — **(v.6)**
  the `KindDataChange` facts §2.9.4's commit-diff wires; ADR-013 landed the
  vocabulary and deferred the emission to this data-plane rework.
- [ADR-006 Events & Subscriptions](ADR-006-events-and-subscriptions.md) —
  **(v.6)** conditional events, the consumer of §2.9.4's committed
  changed-path seam (`ConditionalEventDefinition.condition` re-evaluated on a
  referenced-variable change); decided there, not here.
- [ADR-002 Extension Architecture](ADR-002-extension-architecture.md) — the
  `ExpressionEngine` the transformation/assignment association shapes evaluate
  through.
- BPMN 2.0 §8.4.10 (ItemDefinition, incl. `structureRef` = "the concrete data
  structure, typically an XSD complex type" — the standard basis for §2.9's
  record/list/scalar tree), §10.4 (Items and Data), §10.4.1 (`itemSubjectRef` MAY
  be omitted — the under-specified/opaque path), §10.4.2 (Execution Semantics for
  Data — the commit-boundary change semantics), §13.3.2 (data binding), and
  `ConditionalEventDefinition.condition` (the future consumer of §2.9.4) — the
  item-aware model, structure, association semantics, and IORule this ADR encodes
  (and, for the data wait, deliberately deviates from); digested in the project's
  spec KB (`docs/bpmn-spec/semantics/data.md`, `elements/data.md`).
- Architecture audit 2026-06-11 (`docs/audit/architecture-audit-2026-06-11.md`) —
  the model-layer findings this ADR's §2.7 remediates (1.6 data items; 3.1 I/O-spec
  complexity and the collection notification coupling; 3.2 event-option adapters;
  3.3 process validation).
- [ADR-033](ADR-033-persistence-and-state.md) — durable serialization of data.
- [ADR-012](ADR-012-execution-layering.md) — placement of the public service reader and node-executor
  contracts.
- [ADR-013](ADR-013-instance-observability.md) — observing instance data from outside the process.

## Document History

| Version | Date | Author | Change |
|---|---|---|---|
| v.13 | 2026-12-29 | Ruslan Gabitov | **Draft.** **§2.4: several sources are also legal with assignments.** **§2.2: two parameters of one direction may not share an item definition.** **§2.9.2: the two escapes of a quoted key, and the characters that a name cannot contain.** **§2.9.5: what `Get` of an adapted struct returns.** **§2.9.7: a key of a map is not empty.** |
| v.12 | 2026-12-28 | Ruslan Gabitov | **§2.9.5: a table describes a struct type to the engine without `reflect`**, checked by the compiler, and a generator writes such tables from the tags. The section now says what the adapter by reflection does: it reaches a field through `reflect` at every access. v.6–v.11 promised the opposite, which no adapter without code for the type can keep. |
| v.11 | 2026-12-26 | Ruslan Gabitov | **§2.9.8: a list is read and written whole**, and the iteration cursor is removed. **§2.9.1: a value does not contain itself, and a clone shares nothing that a path can reach.** **§2.9.4: a diff can fail**, and the commit then applies nothing; a nil element counts as absent. Until now an element that could not be read ended the program. |
| v.10 | 2026-08-28 | Ruslan Gabitov | **Accepted** — landed by SRD-097 across M1 (`data.Assignment`, `WithAssignments`, the shape and cardinality rules), M2 (the expression engine reachable from the execution frame), M3 (the copy path evaluating all three shapes), M4 (the legacy evaluator bounded), M5 (the importer mapping `<transformation>` and `<assignment>` and retiring the three refusals), M6 (the worked example) and M7 (the independent review's findings). §2.4's narrowing of `to` to a data path, the one-shape-at-a-time rule and the source cardinality are all enforced where the association is built. Two engine readings the landing forced, recorded in SRD-097 §10.2: the activity's data context includes the node's **own** output parameters, which win over a same-named scope datum, and an assignment whose target is a Data Store reads the record before writing it back, so the fields it does not name survive. `make ci` green. |
| v.10 | 2026-08-27 | Ruslan Gabitov | **§2.4 says what the association expressions address.** The three shapes were prescribed in v.1 and their two expression-driven forms were never given a contract: a `transformation` and an assignment's `from` are ordinary expressions evaluated through the `ExpressionEngine` against the association as data source, reading sources by name and by **path**; an assignment's **`to` is a data path**, resolved by the same walk and written through §2.9.3's parent-capability rule, so the owner enforces shape and a violating write errors. The narrowing of §10.4.2's "any element in context" to a path is an explicit **engine choice** — the general form demands an lvalue-shaped evaluator this engine has no seam for, a path already addresses everything the engine holds, and practice agrees (Camunda 7's I/O mapping targets a plain variable name — vendored as `docs/camunda7/input-output-mapping.md` so the claim is checkable). Expressions evaluate against the **activity's data context**, not against the association alone: the sources gate execution, they do not narrow visibility. An association carries a transformation **or** assignments, never both — an engine choice, since the standard fixes no order for the combination and nothing exercises it. Sources follow the shape: many are legal only under a transformation, exactly one with neither (§10.4.2 rule 3), which is why a multi-source association travels with a transformation. §2.8 records that mapping a vendor's own I/O mapping onto these shapes is an ADR-024, §2.14 question, not one this ADR decides. No change to §2.1–§2.3, §2.5–§2.7 or §2.9. |
| v.9 | 2026-08-27 | Ruslan Gabitov | §2.5's Start/End special case no longer "stays scheduled": it is decided by [ADR-040](ADR-040-process-io-contract.md), §2.7 — an event's data parameters are association ends, the process's own Start/End events wire to its contract, an event-born launch fills the contract from the payload. Pointer only; no data-flow semantics change. |
| v.8 | 2026-08-26 | Ruslan Gabitov | §2.5's "lands with the messaging/call-activity work" resolved: the process-level I/O — the process's own declared inputs and outputs, bound at launch, read at completion — is decided by [ADR-040](ADR-040-process-io-contract.md); the Start/End event-association special case stays scheduled, now against the event attachment capability (#329). Pointer and re-schedule only; no data-flow semantics change. |
| v.7 | 2026-07-19 | Ruslan Gabitov | **Accepted** (landed whole via SRD-047 — the S5 slice; five milestones, `make ci` green, diff-coverage 98.9%). Added §2.9.7 — the **map kind**, un-deferring the §2.8 "map / dictionary value kind" non-goal now that its stated driver arrived (processes holding data-keyed dictionaries; the landed S4 adapter tier leaving `map[string]V` fields opaque). The kind set becomes `scalar｜list｜record｜map` (§2.9.1): **`data.Map`** is the fourth capability — homogeneous values under **data** keys (a record's keys are schema; a map's keys are data), with key enumeration, entry read/upsert, and **first-class deletion** (keys are data, so entries legitimately disappear). **Determinism over Go's randomized iteration:** every enumeration surface (Keys, walk/shape helpers, commit-diff) uses **sorted key order** — the one order stable across clones/commits/restarts. Dynamic concrete: generic **`values.Map[T]`** mirroring `Array[T]` (homogeneity by type parameter; `Map[any]` for assembled data); whole-value `Update` **replaces** the entry set (the `values.Record` merge rationale does not transfer — a map has no unknown keys to reject, and merge could never delete). Path grammar gains the **`["key"]`** step (double-quoted, backslash-escapable) with bracket disambiguation — bare number = list index, quoted string = map key; write upserts and a following `["key"]` step vivifies an empty dynamic map (§2.9.2/§2.9.3). Commit-diff walks maps per entry (union of keys) emitting the existing `ChangeType` vocabulary (§2.9.4). Adapter tier lifts **`map[string]V`** fields to navigable maps over the live value; **non-string-keyed maps stay opaque leaves** — key stringification rejected as silent, format-ambiguous, irreversible coercion (new §2.8 non-goal; per-type custom adapter is the lift). Standard grounding: BPMN/XSD is record+list and silent on dictionaries (§8.4.10) — the map kind is a recorded **engine choice**, not a conformance item. Phasing gains **S5** (§2.9.6), additive over landed S1–S4. Amends §1.2/§1.3/§2.8/§2.9.1/§2.9.2/§2.9.3/§2.9.6/§3/§6; adds §2.9.7. Lands via the accompanying maps SRD. |
| v.6 | 2026-07-13 | Ruslan Gabitov | **Accepted** (v.6 conception; S1 — the read path — landed by the accompanying wiring SRD, proving the model per §2.9.6; S2–S4 are future slices). Added §2.9 **structural data — navigable values**, closing the "can address a whole value but not reach *into* it" gap that service-task/mapping work exposed. Grounded in the standard's own `ItemDefinition.structureRef` ("the concrete data structure, typically an XSD complex type", §8.4.10). **The value model is the Go way** (§2.9.1): the existing `Value` family gains one capability interface — **`Record`** (ordered `Keys`/`Field`/`SetField`), mirroring the existing `Collection`; kind = which capability a value implements; nesting composes to any depth; one new concrete `values.Record` for dynamic data; **shape is derived by traversing the value graph** (no stored schema artifact); under-specified items stay opaque scalars per §10.4.1. **Path addressing** (`order.items[0].price`) lives in the **data-access seam** (§2.9.2) — one resolver serves mapping, expressions, and **gateway/flow conditions**; reconciled with ADR-010, §2.7 (`/` selects a provider, foreign+opaque; `.`/`[]` walk engine-managed values). **Read and write** both flow through the path (§2.9.3, owner-enforced shape: typed values reject by construction, dynamic records are permissive). **Change detection is commit-diff** (§2.9.4 — the scope diffs committed values into a `(path, ChangeType)` set), chosen over a per-`Value` subscription (fragile under frame-clone-then-replace; commit is the activity boundary §10.4.2's data copies land on); it homes the `KindDataChange` facts ADR-013 deferred, is the future substrate for conditional events (ADR-006), and **deletes the dormant `Updater`/`UpdateCallback` machinery** (zero consumers; `ChangeType` retargeted as the diff vocabulary). **Native-struct interop rides a per-type adapter registry** (§2.9.5): dynamic values need no adapter; the **registration-time reflection builder is the standard** (reflect once per type, cached, off the execution path — a deliberate *bounded* relaxation of the anti-reflection stance, to be recorded as an engine choice in SAD-001); the **codegen generator is the per-type upgrade** on the same seam (compile-checked, reflection-free, adoptable later with no engine change); `gobpm:"..."` struct tags configure the adapter build only. Hot-path reflection stays rejected. Phased **S1–S4** (§2.9.6 — Accepted once S1 proves the model). Honors §2.7's value-vs-notification separation and leaves §2.2/§2.3 untouched. Also refreshed §1.2 to the post-v.5 current state (per the current-state-freshness review rule). Amends §1.2/§1.3/§2.1/§2.8/§3/§4/§6/§7; adds refs ADR-013, ADR-006. Lands via the structural-data SRD(s). |
| v.5 | 2026-06-14 | Ruslan Gabitov | Refined §2.6 to split the kinds by **execution locus**, not by data-access method. The earlier "the Go kind is message-free, the message kind cannot reach scope" framing restricted in-process code gratuitously. New shape: an **external message operation** (`Implementor`, out-of-process) is message-only **by locus** (it cannot receive an in-process reader — the decoupled, conformant path); an **in-process Go operation** receives the reader **and** its optional bound input message, may declare an optional output message, and returns its result — message-based and reader-based access **compose**, the author's choice. The preserved boundary: ambient scope access is confined to in-process code. The node-level message-handling seam (`MessageProducer`/`MessageConsumer` for `SendTask`/`ReceiveTask`/throw-catch events) is deferred to the executor SRD. Amends §2.6/§3/§4. Lands via SRD-011. |
| v.4 | 2026-06-13 | Ruslan Gabitov | Aligned §2.6 to the data-source access model: the Go reader is the public face of the data-plane's addressable read interface ([ADR-010, §2.7](ADR-010-process-data-model.md)) — default scope by plain name, named sources by `SOURCE/var`, discovery via `GetSources`/`List`. Runtime variables are read via the explicit `RUNTIME/<var>` path (a named data source), **not** "by name with the reader hiding the reserved addressing" (dropped) — so engine runtime vars never intersect a process's own `STATE`/`INSTANCE`. No special accessor is needed. Lands via SRD-010 (data plane) + SRD-011 (service reader). Amends §2.6. |
| v.3 | 2026-06-13 | Ruslan Gabitov | Reshaped §2.6: the `Operation` is **polymorphic**, not "a reader handed to every operation." Grounding the standard — an Operation is a pure message-in/message-out contract (`inMessageRef`/`outMessageRef`/`errorRef`), and `implementationRef` leaves the mechanism engine-defined — gobpm makes `Operation` an interface with two kinds: a **message operation** (canonical, decoupled, message-only) and a **Go operation** (gobpm-native: the in-process functor receives a narrow public read-only data reader over process properties + runtime-vars-by-name and **returns its result**, no message ceremony). This keeps the canonical model pure and confines ambient read access to the explicit Go kind (a standard-sanctioned `implementationRef` mechanism), instead of contaminating every operation. The Go operation is registered as a deliberate extension in SAD-001, §14.2. Lands via the service-reader SRD. Amends §2.6/§3/§4. |
| v.2 | 2026-06-13 | Ruslan Gabitov | Dropped the reified `Set` type. With exactly one input/output set per activity (§2.2), a `Set` object only duplicated the `IoSpec`'s per-direction parameter lists; the `IoSpec` now owns its `DataInput`/`DataOutput` parameters directly, with **required/optional/while-executing as per-parameter attributes** (`optional` default `false`) rather than set membership. `InputSet`/`OutputSet` are kept as BPMN vocabulary (IoSpec views), not a stateful type. Supersedes v.1 §2.7's single-ownership `Parameter`↔`Set` graph (landed by SRD-008) — with no `Set`, there is no cross-type graph. §2.8: re-introducing multiple sets would now be a reshape (reintroducing `Set`), not a drop-in extension — an accepted trade-off for the simpler model. Lands via SRD-009. Amends §2.2/§2.7/§2.8/§3/§4. |
| v.1 | 2026-06-13 | Ruslan Gabitov | **Accepted**, first model-layer-hardening part landed via SRD-008 v.1 (`f920b11`, `3658acc`, `7bba5e6`); the §2.7 "freeze after snapshot" was dropped during that landing (the snapshot is already the frozen model) — kept here as the validate-at-registration decision. The §2.2–§2.6 evaluation/reader semantics and the deferred §2.7 items (value-notification split, event-options unification) land via later SRDs. Decides the model-layer data-flow semantics (the layer ADR-010, §2.6 deferred): the item-aware model with a closed three-value data state; **exactly one `InputSet` and one `OutputSet` per activity** with a real required-availability check and association execution — multiple I/O sets and their ordered, data-driven selection + IORule pairing are an explicit **non-goal** (hidden non-diagram branching, near-unused in practice, modelled with gateways instead; structure left extensible if ever demanded); **availability gates the start but never makes the activity wait** — a deliberate documented deviation from §10.4.2 (a data wait is a hidden, non-diagram synchronization → unpredictable; unavailable required input is an error, explicit waiting is modelled with events/gateways); optional/required and while-executing kept *within* the single set; data associations copy in the standard's three shapes; events carry data without sets and never wait; in-process service code receives a **narrow public data reader** (read by name/id over operation inputs, properties, and runtime variables — runtime vars addressable by name); and the model layer is reshaped (single-ownership I/O graph, set-evaluation separated from storage, value-vs-notification separated, compile-time-checked event construction, `Process.Validate()` run at registration (no freeze — the snapshot is already the frozen model), the GetKeys/RemoveParameter defects corrected). Two deliberate BPMN deviations (no data wait, no multiple I/O sets) from one principle — no hidden data-driven control. Refines ADR-001 (data side); sibling of ADR-010. Out of scope: persistence, executor/reader layering, observe-from-outside, data-driven gateways. Rejected: partial "default-Ready" check, full multi-set selection, the standard data wait, deferring (vs rejecting) the wait, leaking the runtime env to functors, bug-fix-only, an extensible DataState. |
