# SAD-001: goBpm Vision & Architecture

| Field | Value |
|---|---|
| Status | Draft |
| Version | v.1.3 |
| Date | 2026-12-30 |
| Owner | Ruslan Gabitov |
| Supersedes | — |
| Conformance scope | [docs/bpmn-spec/conformance.md](../bpmn-spec/conformance.md) |

## 1. Purpose

This document is the top-level architectural definition of **goBpm**. It establishes vision, scope, system boundaries, principles, module layout, and references to subordinate ADRs that crystallize specific decisions. Every ADR in this project refers up to this SAD; this SAD is the single coherent picture of "what we are building and why."

It is **not** an implementation plan. Implementation specifics (per-feature requirements, migration steps, deployment topology) live in SRDs and FIXes that reference this document.

### 1.1 Document classes used in this project

| Class | Purpose | Lifecycle |
|---|---|---|
| **SAD** | Top-level architecture; vision + system boundaries + principles | Concept-level. Versioned. Evolves over time as the architecture matures. |
| **ADR** | Architecture Decision Record — one concrete decision (execution model, module layout, ...) | Concept-level. Versioned. Each version is the current contract for that decision. |
| **SRD** | Software Requirements Document — what a specific landing must deliver | Implementation-level. One document per landing. Not retroactively edited after the landing — it is the historical snapshot of intent. |
| **FIX** | Fix design document — root cause + solution for a bug landing | Implementation-level. One document per fix landing. Same single-shot discipline as SRD. |

SAD and ADR are the right places for the kind of content this document carries. SRDs and FIXes will accompany specific implementation landings and reference back to whichever SAD/ADRs they implement.

## 2. Vision

> **goBpm is a native Go BPMN 2.0 engine designed to embed directly into Go applications as a minimal, robust library — and to scale up to a standalone process server through additive runtime components, without forcing users to ship dependencies they do not need.**

Two distinct user journeys are first-class:

1. **Embedded library use.** A Go developer imports `github.com/dr-dobermann/gobpm`, constructs an engine with `thresher.New(id)` (zero options applies all defaults), registers a process, runs it. No external services required. The engine lives in the same process as the host application.

2. **Standalone runtime use.** An operator deploys a `gobpm-server` binary that exposes the engine over HTTP/gRPC, persists state to a real database, integrates with the organization's identity provider, and emits OpenTelemetry traces and Prometheus metrics. The runtime is built on the library — it is not a fork or a parallel implementation.

Both journeys MUST work with high quality. The library MUST NOT carry runtime baggage; the runtime MUST NOT reimplement the engine.

## 3. Goals

| # | Goal | Rationale |
|---|---|---|
| G1 | **BPMN 2.0 execution semantics** (BPMN §2.3.1): the operational semantics of BPMN §13, with all five gateways. It is the first part of Process Execution Conformance (§14) | Conformance to the standard is the first priority of the product (§14.3). See [docs/bpmn-spec/conformance.md](../bpmn-spec/conformance.md). |
| G2 | **Minimal core library: zero non-stdlib runtime dependencies in the engine hot path** | Embeddability requires not forcing transitive deps onto host applications. |
| G3 | **Out-of-the-box usability** | Zero-option `thresher.New(id)` produces a working engine with no wiring (defaults are the default). New users get a working example in <20 lines. |
| G4 | **Extensibility at every infrastructure concern** | Persistence, events, security, observability, expressions, human-task distribution, timers, message correlation backends — all behind interfaces. |
| G5 | **Predictable execution model** | Single event-loop goroutine per Process instance owns state; each track (thread of execution) runs in its own goroutine; the token is a projection of a track's position; `context.Context` is the cancellation contract. |
| G6 | **Production runtime as additive overlay** | Multitenancy, AuthN/Z, diagnostics, profiling, HTTP/gRPC APIs live in a separate module. Library users pay no cost for them. |
| G7 | **Solo-developer maintainability** | Code organized for incremental development. Multi-module monorepo over multi-repo split. Clear vertical slices over horizontal layers. |
| G8 | **Observable by default, not by accident** | Every state transition emits structured events; default observability is no-op; production observability is plug-in. |

## 4. Non-Goals

| # | Non-Goal | Reason |
|---|---|---|
| N1 | BPMN modeler / diagram editor | Out of project scope. Users author BPMN externally (Camunda Modeler, bpmn.io). |
| N2 | DMN engine (decision tables) | Distinct standard. May integrate via `BusinessRuleTask` calling an external DMN engine. |
| N3 | Choreography execution | Separate conformance subclass; excluded per [docs/bpmn-spec/conformance.md](../bpmn-spec/conformance.md). |
| N4 | Collaboration metamodel execution | `Pool`, `Participant`, `MessageFlow` at the Collaboration level are out of execution conformance. Inter-process messaging covered by Message events. |
| N5 | Diagram Interchange (DI/DC) | Visual layout metamodel. Not part of execution conformance. |
| N6 | BPEL mapping | Separate conformance subclass; not pursued. |
| N7 | BPMN XML parser, as a core library concern | The parser will exist (it has to, for adoption), but it is a separate concern that constructs the in-memory model the engine consumes. Core library accepts pre-built models. **Landed** ([ADR-024](ADR-024-process-interchange-converters.md), [SRD-051](../srd/SRD-051-bpmn-converter.md)) as the package `pkg/convert/bpmn` behind the `pkg/convert` seam, bidirectional (import **and** export). It is a package rather than the `doc-source/` module §9 originally reserved: the parser is stdlib `encoding/xml`, so it costs core no dependency, and the invariant N7 protects — the engine never imports the converter — holds by import direction. The engine still only accepts pre-built models; a host blank-imports the format it wants and registers the result itself. |
| N8 | `startQuantity` / `completionQuantity` ≠ 1 (Activity token-quantity attributes) | **Deliberate engine choice, not a gap.** These `Activity` attributes (default 1) act as an *implicit* Parallel Gateway (`completionQuantity` > 1 emits N tokens per outgoing flow) or an *implicit* AND-join (`startQuantity` > 1 waits for N tokens) — with **no diagram notation**. The token multiplication / join is invisible on the canvas, making process behaviour opaque, which is exactly why they are discouraged. Camunda 7/8 (the alignment target) does not support them (both treated as 1). gobpm keeps the default-1 behaviour; a modeller wanting parallel fan-out or a join uses an **explicit Parallel Gateway** — visible, and already supported. The model still carries the attributes (`WithStartQuantity` / `WithCompletionQuantity`) for XML round-trip fidelity; the runtime honours only the default 1. |

> **Note on distribution / clustering.** Distribution is NOT a non-goal — see §13 Distribution & Scale. Task-level remote execution (ServiceTask / GlobalTask on external workers via an engine-owned fetch-and-lock job queue, ADR-021) and instance-level distribution (sticky routing per instance ID with persistence-based failover) are within the architectural envelope as additive overlays on the single-process foundation. Cluster-wide shared state (cross-node correlation, signal broadcast, shared variables) is an open question, addressable via DB-backed Repository + event broadcast — to be tackled when concrete demand materializes.

## 5. Stakeholders & Use Cases

| Stakeholder | Primary use case | Critical needs |
|---|---|---|
| **Embedded library user** (Go application developer) | Embed a BPMN engine in a Go application that already has its own HTTP, persistence, observability | Minimal deps; clean API; works without external services in tests; sensible defaults |
| **Runtime operator** | Deploy `gobpm-server` as a standalone BPMN service for the organization | Production persistence, multitenancy, AuthN/Z, observability, diagnostics, HA-readiness |
| **Extension developer** | Write a custom Repository / Authorization / Tracer / Expression adapter | Small, stable, well-documented interfaces; conformance contracts for each |
| **BPMN modeler** | Author BPMN 2.0 XML to be executed by goBpm | Strict spec conformance; clear feedback on unsupported elements; predictable runtime semantics |
| **Process owner / business user** | Observe, diagnose, intervene on running instances | Diagnostic API; history; instance state inspection; manual intervention (move token, retry, terminate) |

## 6. Quality Attributes

Priority levels: **P0** = mandatory for v.1.0; **P1** = required before public release; **P2** = nice-to-have, tracked.

| Attribute | Priority | Tactic |
|---|---|---|
| BPMN conformance | P0 | Conformance test suite (MIWG fixtures + project-internal); KB at [docs/bpmn-spec/](../bpmn-spec/index.md) as normative reference; each implemented element cross-checked against KB |
| Robustness | P0 | Goroutine-leak-free architecture; `context.Context` cancellation cascade; no token spawned for long-wait states (rehydration model); a deadlock at joins is found and reported |
| Minimal core deps | P0 | `core` go.mod limited to stdlib; its test libraries are the exception. All other deps live in adapter or runtime modules. |
| Out-of-the-box usability | P0 | Zero-option `thresher.New(id)` constructor (applies all defaults) + working example under 20 lines |
| Extensibility | P1 | Functional option per extension: `Repository`, `ExpressionEngine`, `WorkerDispatcher`, `MessageBroker`, `Clock`, `Logger`, `Tracer`, `MetricsRecorder`, `AuthorizationProvider`, `TaskDistributor` (ADR-020) |
| Testability | P1 | All extension interfaces mockable (mockery); execution tests don't require external services; deterministic clock injection |
| Observability | P1 | Every state transition (per BPMN lifecycle) emits a typed event. **Default policy: visible-by-default, silenceable on opt-out.** `Logger` defaults to `slog.Default()` so production deployments don't accidentally lose telemetry. `Tracer` and `MetricsRecorder` default to no-op only because Go stdlib has no sensible default for them (OpenTelemetry adapter ships separately). Users who want less noise opt out explicitly by passing a discarding logger (`thresher.WithLogger(...)`). |
| Documentation | P1 | This SAD + ADRs + bpmn-spec KB + per-element reference + examples + runtime operator guide |
| Security | P2 | Authz hook points in core (sensitive operations defined); AuthN provider model; no built-in policy engine (delegated to runtime / adapter) |
| Performance | P2 | Goroutine-per-token gives natural parallelism; benchmarks track per-element latency; no early optimization beyond avoiding obvious sinks (no map-allocation in hot paths). **Bounded-reflection engine choice (ADR-011, §2.9.5):** the fields of a host's struct are read by runtime reflection in `pkg/model/data/adapters` and nowhere else. That is the default, at tens of nanoseconds per access. A host that wants the compiler to check the fields gives the type a table, which a generator writes from the tags. |
| Distribution | P2 | Quickstart Docker image bundles runtime with sane defaults; single static binary for embedded `gobpm-server` use |

## 7. System Context

```mermaid
flowchart TB
    model["BPMN 2.0 model<br>in-memory Go objects or parsed BPMN XML"]

    subgraph core["goBpm core library"]
        engine["Engine · Snapshot · Orchestrator · Tokens"]
        ext["Extension interfaces:<br>Repository, EventHub, Logger, Tracer,<br>MetricsRecorder, ExpressionEngine, …"]
        defs["Default in-memory / no-op implementations"]
    end

    host["Host Go application — embedded library use:<br>import gobpm, create and run the engine"]
    runtime["gobpm-runtime:<br>HTTP/gRPC API, Tenancy, AuthN/AuthZ,<br>Diagnostics, Profiling, Observability"]
    adapters["Adapter modules:<br>postgres, otel, oidc, casbin, redis-broker, …"]

    model -->|registers into| core
    host -->|imports| core
    runtime -->|imports| core
    runtime -->|imports| adapters
    adapters -->|implement core interfaces| core
```

Dependency direction is **always from outside in**: runtime imports core; adapters provide implementations of core interfaces; host applications import core directly. Core depends on nothing outside its own module.

## 8. Architecture Overview

### 8.1 Layer model (within `core`)

Layers are ordered **top (highest) → bottom (lowest)**:

| Layer | Package(s) | Contents |
|---|---|---|
| **Public API** | `pkg/` | `thresher.Thresher`, `thresher.New(...)`, `pkg/model/*` (BPMN element constructors), extension interfaces |
| **Instance lifecycle** | `internal/instance/`, `internal/runner/`, `internal/exec/` | Orchestrator + Token |
| **Event processing** | `internal/eventproc/` | EventHub, waiters |
| **Scope** | `internal/scope/` | hierarchical data |
| **Snapshot** | `internal/instance/snapshot/` | immutable process definitions, the execution input |
| **Model** | `pkg/model/` | BPMN element types (Activity, Event, Gateway, Flow, Data, ...) |

Dependencies flow **downward only**. Higher layers depend on lower; lower layers know nothing of higher.

### 8.2 Key responsibilities

| Component | Responsibility |
|---|---|
| **Engine (`thresher`)** | Top-level façade. Holds extension implementations. Manages Process registry and Process Instance lifecycle. The name `thresher` (current `pkg/thresher`) is retained — it is the project's identity for "the BPM engine." |
| **Snapshot** | Immutable, validated representation of a Process definition. Engine accepts a Snapshot, not a mutable model. |
| **Orchestrator** | One goroutine per Process Instance. Owns instance state. Receives `TokenEvent`s from tokens, applies state transitions, spawns new tokens, persists checkpoints. |
| **Token** | One goroutine per active token. Executes the element under the token (Task, Gateway evaluation, Event wait). Communicates back to Orchestrator via channel. |
| **EventHub** | Internal event distribution. Routes Message / Signal / Timer / Conditional triggers to subscribed waiters across instances. |
| **Scope** | Hierarchical data context. Resolves DataObject visibility, Property scoping, correlation key scope. |
| **Repository** (interface) | Persists Process Instance state, history, message inbox. Default: in-memory. |
| **All other extension interfaces** | Allow injection of `Logger`, `Tracer`, `MetricsRecorder`, `ExpressionEngine`, `WorkerDispatcher`, `MessageBroker`, `Clock`, `AuthorizationProvider`. |

Detailed execution semantics: **ADR-001 Execution Model**. Detailed extension model: **ADR-002 Extension Architecture**.

## 9. Module Layout

Multi-module monorepo. Each subdirectory listed with its own `go.mod` versions independently and isolates its dependency tree from sibling modules.

```
github.com/dr-dobermann/gobpm/                           ← repo root
├── go.mod                                                ← core library (current state)
├── cmd/                                                  ← thin CLI entry points (current)
├── pkg/                                                  ← public API of core (current)
│   ├── model/                                            ← BPMN element types
│   ├── thresher/                                         ← engine façade (keep name `thresher`)
│   ├── errs/, set/                                       ← utilities
│   └── (future: extension interfaces — repository, observer, ...)
├── internal/                                             ← core internals (current)
│   ├── instance/, runner/, exec/, eventproc/,
│   │   scope/, interactor/, renv/
├── examples/                                             ← multi-module already
│   ├── basic-process/   (own go.mod)
│   ├── simple-timer/    (own go.mod)
│   └── timer-event/     (own go.mod)
├── runtime/                                              ← FUTURE — gobpm-server (own go.mod)
│   ├── server/            HTTP / gRPC API
│   ├── tenancy/           multi-tenant context propagation
│   ├── auth/              AuthN + AuthZ glue
│   ├── obs/               observability wiring
│   ├── diag/              diagnostic endpoints
│   └── cmd/gobpm-server/  the runnable binary
├── adapters/                                             ← FUTURE — each own go.mod
│   ├── postgres/          Repository implementation
│   ├── otel/              Tracer + MetricsRecorder via OpenTelemetry
│   ├── oidc/              AuthN provider
│   ├── casbin/            AuthZ policy engine
│   └── redis-broker/      MessageBroker implementation
└── docs/                                                 ← shared documentation
    ├── design/            ← this directory
    ├── adr/, srd/
    ├── analytics/
    └── bpmn-spec/         ← normative BPMN 2.0 reference KB
```

### 9.1 Import direction rules

- **`core` (root module)** depends only on Go stdlib. Nothing else, except for the libraries of its tests. No imports from `runtime/`, `adapters/`, `examples/`.
- **`runtime/`** imports `core` and selected `adapters/*` chosen by the operator. No imports from `examples/`.
- **`adapters/*`** each import `core` (to satisfy its interfaces) and the relevant third-party SDK (e.g., `lib/pq` for postgres adapter). No imports across adapters.
- **`examples/*`** each import `core` directly. They demonstrate library usage; they do NOT depend on `runtime/`.

### 9.2 Evolution — scaffold upfront

Today: only `core` and `examples/` exist as modules.

**Scaffold all target modules upfront**, even if they are initially empty placeholders. Rationale: establishing import-direction discipline (§9.1) on day 1 is much cheaper than retrofitting it later. An empty `runtime/go.mod` + a single `doc.go` documents the intent and reserves the boundary; the first real code lands without restructuring.

Concretely, the first pass establishes:

- `runtime/` with `go.mod` + `doc.go` + `cmd/gobpm-server/main.go` (stub: prints "not yet implemented")
- `adapters/` directory with at least one placeholder module (e.g., `adapters/memory/` for the default in-memory Repository extracted from core's reference impl)
- Cleanup of obsolete or misplaced files in `docs/` (excalidraw scratch files, stale README index, etc. — to be triaged before this SAD is accepted)
- Import-direction rules (§9.1) enforced in CI from day 1 (`go vet` + a `make lint-modules` target that fails on disallowed import edges)

Subsequent modules (`adapters/postgres/`, `adapters/otel/`, ...) are added when their first concrete consumer materializes — but always into the established structure, never via reorg.

### 9.3 Future option: split to separate repositories

If the monorepo becomes unwieldy (unlikely while solo-developed, possible at scale), the multi-module structure makes the split a directory-move operation:
- `runtime/` → `github.com/dr-dobermann/gobpm-runtime`
- `adapters/postgres/` → `github.com/dr-dobermann/gobpm-postgres`
- etc.

Detailed module layout decision and import rules: **ADR-003 Module Layout**.

## 10. Execution Model (overview)

Detailed in **ADR-001 Execution Model** (Accepted). Key points captured here for vision-level coherence:

- **One event-loop goroutine per Process Instance.** Owns the instance state. Single-threaded mutation — no locks on instance state.
- **One track goroutine per thread of execution.** A `track` carries its current flow position and executes the element there, reporting back via a typed event channel. The **token** is a *projection* of a track's current step (the BPMN control position), not a stored object or a goroutine of its own.
- **`context.Context` is the cancellation contract.** The instance owns the root context. Each track gets a derived context. Terminate End Event → cancel root context → all tracks see `ctx.Done()` → graceful exit.
- **Save / restore instance context is a P0 capability.** The engine MUST be able to checkpoint a Process Instance's full execution context to the `Repository` and reconstitute it later — into either the same runtime process (after a restart) or a different one (for migration / failover / distribution). Goroutines are the **execution medium**, persistence is the **state of record**.
- **Long waits do NOT hold goroutines.** A UserTask waiting 3 days externalizes state to `Repository`. The track goroutine exits. When the trigger arrives (human submits form, timer fires, message arrives), the instance rehydrates from persistence and spawns a fresh track. Combined or alternative mechanisms (event-driven wake-up, polling, push from external system) are all valid — the persistence + rehydration contract is invariant.
- **Persistence checkpoints align with lifecycle transitions.** State persisted at every observable BPMN state transition (per `docs/bpmn-spec/state-machines/activity-lifecycle.md`).
- **On runtime start / restart**, the runtime queries `Repository` for in-flight instances and rehydrates them. Recovery should be straightforward and bounded — not a fragile dance.
- **Instances are created by an explicit start *or* by an event.** Beyond `StartProcess`, a **message start event** or an instantiating `ReceiveTask` spawns an instance when a matching message arrives — the instance is *born from the event* (the start node pre-fired, its payload bound), created by a definition-level **instance-starter** (ADR-014/ADR-015). **Message correlation** (ADR-016) decides whether a message creates a new instance or routes to an existing one, by a composite key derived from the payload; a `WithManualStart` registration opts a process out of auto-instantiation (tests / back-pressure).

### 10.1 What "instance" means, and what the other things are called

Three different runtime objects were all being called an *instance*, and the
overload cost real work: a document could say "each instance resolves its own
performer" and be read three ways, one of which was implemented and two of
which were not. The vocabulary is therefore fixed here, once, for every
document and every identifier in the tree.

| Term | What it is | What it is NOT |
|---|---|---|
| **Instance** | A **process instance** — one execution of a process definition, owning its event loop, its data plane and its checkpoint. | Nothing else. This is the only thing the word names. |
| **Node executor** (a *node unit* where it is decorated) | The runtime object that runs ONE node once and owns that node's wait (ADR-025, §2.13). | Not an "instance of a node". Gateways and events have executors too, and no decorator — so *unit* is reserved for the decorated case rather than used as a synonym. |
| **Iteration** | One execution of an activity that iterates — one pass of a Standard Loop, one member of a Multi-Instance. It has its own frame, its own ordinal, its own parked-work identity. | Not an "instance", and not a track: a leaf iteration has no track of its own. |
| **Host** (the *decorator*) | The object that owns an activity's iterations: it holds their waits, applies their completions serially, and answers for them to everything outside the node (ADR-025, §2.13b.1, §2.15a). | Not a scheduler over N independent things — the iterations run under its control, not beside it. |

**Why the distinction is load-bearing rather than tidy.** A process instance is
what the engine persists, restores and counts. A node executor is what owns a
wait. An iteration is what a person is actually working on when three approvals
are offered at once — and it is what an identity, a performer and a result are
*per*. Collapsing the three into one word made it possible to write a
requirement about iterations, implement it for the process instance, and have
both readings look correct on the page.

**Eligibility follows from this.** A human task's eligibility is resolved ONCE,
at the announcement, in the data context of the **iteration** being announced —
so a fan-out over three reviewers names three different people. It is frozen on
the registry entry and only *checked* afterwards; the host is what routes an
action to the iteration it belongs to (ADR-020, §2.7, ADR-025, §2.15).

**The tree says this too.** The identifiers that predated this section were
renamed to match it — `activityIteration`, `iterationOutputs`,
`iterationState`, `parkIterations` and their neighbours — along with the
comments around them, the guides, the examples and `CLAUDE.md`. The rename was
its own change-set, reviewed on its own, because a rename that large is a poor
thing to read alongside behaviour.

Three families keep the older spelling **on purpose**, and renaming them would
be a mistake rather than a cleanup:

- **BPMN's own taxonomy.** The construct is a *Multi-Instance*; the attributes
  are `numberOfInstances`, `numberOfActiveInstances`,
  `numberOfCompletedInstances` and `numberOfTerminatedInstances`; and Table
  10.30 splits an *inner* instance from an *outer* one. Where the engine
  departs from the standard it says so explicitly (ADR-025, §2.9a) rather than
  departing quietly by renaming.
- **The process instance's own machinery.** Its loop and goroutine, its
  residency — release, dehydration, rehydration (SRD-071) — its checkpoint,
  and a Call Activity's **child instance**, which is a process instance
  however many iterations sit above it.
- **Accepted one-shot documents.** An Accepted SRD or FIX is a snapshot of what
  was decided at that moment and is never retro-edited, whatever vocabulary it
  used at the time.

## 11. Extension Model (overview)

Detailed in **ADR-002 Extension Architecture**. Key points:

- Go-idiomatic: interfaces + functional options.
- Every infrastructure concern has a default implementation in core (no-op or in-memory) so a zero-option `thresher.New(id)` works.
- Production implementations live in `adapters/*` modules.
- Assembly: `thresher.New(id, thresher.WithRepository(r), thresher.WithLogger(l), thresher.WithTracer(t), ...)`.

Initial extension interface set (subject to refinement in ADR-002):

| Interface | Purpose | Default impl |
|---|---|---|
| `Repository` | Instance + history + inbox persistence | in-memory |
| `EventHub` | Event distribution (already in repo) | in-memory |
| `ExpressionEngine` | FormalExpression evaluation | Go-native expr eval |
| `TaskDistributor` | UserTask routing to humans | no-op; the embedder provides a real one (ADR-020, §2.2) |
| `WorkerDispatcher` | Asynchronous job queue (enqueue + fetch-and-lock + report) for ServiceTask / GlobalTask external workers (§13.2, ADR-021) | in-process (in-memory queue + local worker pool) |
| `MessageBroker` | Message correlation inbox | in-memory |
| `Clock` | Timer source (testability) | `time.Now` wrapper |
| `Logger` | Structured logging | `slog.Default()` — visible by default; pass a discarding logger via `thresher.WithLogger(...)` for low-noise environments |
| `Tracer` | Distributed tracing | no-op |
| `MetricsRecorder` | Counter / gauge / histogram emission | no-op |
| `AuthorizationProvider` | Authorization decision at sensitive ops | "allow all" |

## 12. Runtime Environment (overview)

Detailed in **ADR-004 Runtime Environment Contract**. Lives in `runtime/` submodule.

| Concern | Ownership | Notes |
|---|---|---|
| Multitenancy | Runtime, propagated to core via `context.Context` | Core accepts tenant-aware context, uses as scoping key for `Repository` lookups. Runtime enforces isolation policy. |
| AuthN | Runtime | Pluggable identity providers: OIDC, JWT, mTLS. Core does not authenticate. |
| AuthZ | Hook points in core; policy engine in runtime / adapter | Core defines sensitive operations (start process, claim user task, cancel instance, ...) and calls `AuthorizationProvider.Authorize(...)`. Default impl allows all. Production impl wired via adapter. |
| Observability | Hooks in core; wiring in runtime / adapter | Core emits via `Logger`, `Tracer`, `MetricsRecorder`. Runtime wires OpenTelemetry. |
| Diagnostics | Runtime | REST API: instance state dump, token positions, history query, manual intervention (move token, retry, terminate). |
| Profiling | Runtime + core hooks | Built-in `pprof` endpoint; per-element latency metrics; BPMN-specific stuck-token / deadlock alerts. |
| HTTP / gRPC API | Runtime | Public surface for non-Go clients. Maps engine operations to wire protocol. |

## 13. Distribution & Scale

> _**Status: preliminary, subject to refinement.** This section was sketched in the first review round but explicitly deferred for deeper discussion before SAD acceptance. The headline framing (additive overlay; an engine-owned async fetch-and-lock job queue per ADR-021; persistence as the foundation) is the working direction. The task-level worker-execution model is now decided in **ADR-021**; remaining specifics — remote protocol choice (ADR-004), cluster-wide state design — will be refined here or relocated to a dedicated Distribution & Scale ADR before this SAD flips to Accepted._

Single-process execution is the foundation. Distribution is achieved as an **additive overlay** through extension points and runtime-level dispatching — never by rewriting the core orchestration model.

### 13.1 Levels of distribution

| Level | Mechanism | Status |
|---|---|---|
| **Single-instance, single-node** | Event-loop + track goroutines, all in one process (the foundation, §10) | Always supported |
| **Task-level remote execution** | Selected tasks (ServiceTask, GlobalTask) execute on external workers that **fetch-and-lock** jobs from an engine-owned asynchronous queue (ADR-021) | Extension point; in-process in-memory queue in 0.1.x (ADR-021), remote transport in ADR-004; see §13.2 |
| **Instance-level distribution** | Each Process Instance pinned to one runtime node via sticky routing (consistent hash on instance ID); failover via persistence rehydration (§10) | Feasible by design; deferred until multi-node deployment demand materializes |
| **Cluster-wide shared state** | Cross-node visibility of Signals / Message correlation / shared variables | Open question; solvable via DB-backed `Repository` + event broadcast + correlation-backend extension. To be addressed when concrete demand materializes. |

### 13.2 Task-level remote execution model

The runtime exposes an **asynchronous job queue** — the Camunda external-task model, decided in **ADR-021 Service Task Execution Model** (concrete remote protocol — HTTP long-poll, gRPC stream, or similar — to be decided in ADR-004). The flow:

1. The engine **enqueues** a job — bounded by the activity's DataInputs, not the full instance context — onto the queue, keyed by topic, and **parks** the task. The engine holds no live call; only a queued job and a parked track, both persistable.
2. A worker **fetches-and-locks** jobs for the topics it can execute (declaring its capabilities via the fetch), executes locally, and **reports** the outcome (complete / status / BPMN error / technical fail).
3. The report re-enters the owning Orchestrator, which resumes the parked instance. A technical fail **re-enqueues with backoff** (job retries); a lock that expires without a report (worker crash) makes the job fetchable again.

**Why an engine-owned fetch-and-lock queue** *(revised — supersedes the earlier "direct dispatch, not a queue" sketch; full rationale in ADR-021, §2.4)*: pull decouples the engine from worker addressing and holds **no live in-flight call**, so an instance waiting on a worker is **dehydratable** (the job sits in the store, the track is parked) — directly enabling persistence-based failover (§13.3) instead of blocking it. Retry-as-re-enqueue and crash-resilience-as-lock-expiry fall out for free. The original concern — third-party broker dependency, extra failure domain, queue infrastructure most deployments don't need — is avoided by keeping the queue **engine-owned**, not an external broker: the default is an **in-memory** queue + local worker pool (zero extra infrastructure); a durable store arrives only with persistence (ADR-009), and a remote wire protocol only when a deployment needs out-of-process workers (ADR-004). The topology stays two-tier (engine + worker); failure handling still aligns with the Orchestrator that owns the instance.

This is **just another extension** implementing the `WorkerDispatcher` interface (§11) — no architectural change to core required. Library users who don't need it pay nothing for it (default impl is an in-process in-memory queue with a local worker pool).

### 13.3 Persistence and recovery as the foundation

All distribution modes — single-process restart, instance failover, multi-node deployment — rest on the engine's ability to **save and restore instance context** cleanly:

- Instance state checkpointed at every observable BPMN lifecycle transition (per [docs/bpmn-spec/state-machines/activity-lifecycle.md](../bpmn-spec/state-machines/activity-lifecycle.md)).
- On runtime start / restart, the runtime queries the `Repository` for in-flight instances and rehydrates them — re-spawning the event loop + track goroutines as needed.
- Long-wait states (UserTask, multi-day timers, awaiting external Message) do NOT hold goroutines — they release them and rely on rehydration when the trigger arrives. See §10.

Robust save/restore is a P0 quality (§6). Without it, neither restart recovery nor instance-level distribution is achievable.

### 13.4 Open question: cross-cluster shared state

When goBpm runs multi-node, certain BPMN constructs require cluster-wide visibility:

- **Signals** — a thrown Signal MUST reach all catching handlers across all instances, regardless of which node owns each instance.
- **Message correlation** — an arriving Message MUST find its target instance even if owned by a different node than the one receiving the Message.
- **Shared correlation keys** across long-lived Conversations spanning multiple instances.

These are solvable through the extension model:
- `MessageBroker` backed by Redis Streams / Kafka / etc. for inter-node message routing.
- Event broadcast layer (an extension of `EventHub`) for Signal distribution.
- DB-backed `Repository` providing cluster-shared visibility into in-flight instances.

The detailed design is **out of v.1 scope** — to be addressed in a future Distribution & Scale ADR when concrete multi-node demand materializes.

### 13.5 Cluster-configuration validation (forward-looking note)

When goBpm runs in cluster mode, certain extension configurations are fundamentally incompatible — in-memory `Repository`, in-memory `MessageBroker`, in-memory `EventHub`, fake `Clock`, and so on cannot honor cluster semantics. Each adapter SHOULD declare its cluster compatibility via the `ClusterAware` optional interface (per [ADR-002, §8.3](ADR-002-extension-architecture.md)); the runtime layer validates declared compatibility at startup when `cluster_mode` is enabled, and refuses to start with incompatible adapters wired. The substantive treatment — routing strategies, signal-broadcast backplane requirements, the full hard-block / warn / forces-explicit-choice matrix — lives in that future Distribution & Scale ADR.

## 14. Conformance & Compliance Scope

**Conformance is claimed by a *tool*, and the library is not the tool.** The standard's conformance clauses are addressed to an implementation a user deploys — "**The tool** claiming Process Execution Conformance type MUST…" (§2.3.1, §2.3.2). `goBpm` ships as two things (§2): an **embeddable library** and, built on it, the **`gobpm-server`** product. The conformance target therefore splits along that same line, and the two halves are sequenced: the library first, the server after.

| BPMN 2.0.2 requirement | Owner | State |
|---|---|---|
| **§2.3.1 Execution Semantics** — "MUST fully support and interpret the operational semantics and Activity life-cycle"; non-operational elements MAY be ignored | **the library** | the engine's target; substantially built |
| **§2.3.2 Import of Process Diagrams** — "MUST support import of BPMN Process diagram types including its definitional Collaboration" | **the `gobpm-server` product**, via the converter (N7, `pkg/convert/bpmn`) | the converter reads the in-scope element set, the definitional Collaboration included, less the constructs its capability register still tracks; the server surface that *claims* the requirement is the remaining half |
| **`GlobalTask` as a `CallActivity` target** (§10 — "the elements … called by Call Activities … are: Process and GlobalTask") | **the library**, through the process registry | a global task is a callable process ([ADR-023](ADR-023-sub-process-and-call-activity.md), §2.7); the converter builds it and the registry serves it |

**Why `GlobalTask` needs no separate registry.** A `GlobalTask` is reuse **by reference**: one definition at `Definitions` scope, called by many `CallActivity`s. Reuse by reference needs a registry of callable definitions — and the engine already has exactly one, the **process registry** the `CallActivity` resolves against. The standard puts a `Process` and a `GlobalTask` on the same footing as callables (§10), and §13.3.4 gives a call the semantics of the called Process either way, so the engine realizes a global task as a **process whose body is that one task** and registers it under the global task's id ([ADR-023](ADR-023-sub-process-and-call-activity.md), §2.7): one registration, any number of callers, versioned like any definition. Nothing on the call path distinguishes the two, and no second registry is invented for a distinction the standard does not draw.

Two consequences worth stating, because both were read the other way while this was open. The converter's obligation is to **build** that process, not to refuse the element and not to inline a copy of the task at each call site — inlining would convert reuse-by-reference into duplication, which is a different diagram than the one drawn ([ADR-024](ADR-024-process-interchange-converters.md), §2.13). And the *authoring* need the element exists to serve is still covered by construction in Go: the element exists in BPMN because **XML has no functions** — a file cannot call a builder, so the standard needs a named, referenceable definition to get reuse at all — while a Go constructor returning a configured task *is* a reusable definition, and a parameterizable one. What the library gained here is the by-reference path for definitions that arrive **as documents**, which is precisely what a modeller's file carries.

**Scope basis: §13 operational semantics, not a modeling sub-class.** The in-scope element set is derived from the families Clause 13 gives operational semantics to — process instantiation and termination (§13.2), activities including Sub-Process, Call Activity, Ad-Hoc, Loop and Multi-Instance (§13.3), all five gateways (§13.4), and all event positions including boundary, event sub-process and compensation (§13.5) — together with the **supporting classes** required to express them (data, foundation, correlation, operations, human interaction), which Clause 13 consumes but does not separately animate. That two-tier structure is the standard's own, and it is what [conformance.md](../bpmn-spec/conformance.md) enumerates as the authoritative in/out list.

**Model-only carriers: held for BPMN loading, invisible to execution.** A third tier sits between the executed set and the out-of-scope list: elements the standard makes non-operational but a diagram states — `Lane`/`LaneSet`, and the §8.4.1 artifacts `Association`, `TextAnnotation` and `Group`. The model **carries** them because the §2.3.2 loading obligation and the converters' semantic round-trip can only re-emit what the model holds; **execution ignores them entirely**, as §2.3.1 permits — no runtime type reads one, no engine decision consults one, and none of their state exists on an instance. They are part of the engine's BPMN *loading* fidelity, not of its execution semantics.

The model still checks the lanes that it carries, since a wrong one could not be written back as a valid diagram. A lane may name only nodes of its own container, nested lane sets included. All partition elements of one lane set have the same type (BPMN §10.8), and the engine compares the Go types of those that are given as elements; a lane without one is not compared.

**What `goBpm` claims today.** §2.1 is strict about the middle ground: an implementation only partially matching the compliance points "can claim only that the software was **based on** this International Standard, but cannot claim compliance or conformance." So the honest present-tense claim is: *the library implements §13 execution semantics for the element set in `conformance.md`, with the deviations registered in §14.1.* Conformance itself is a claim for the server to make once §2.3.2 is met across the element set.

> **Two citation errors corrected here (2026-08-02).** Earlier revisions cited "§2.1.2" for Process Execution Conformance and "§2.1.3" for the element basis. **Neither clause exists**: §2.1 is *General*, §2.2 is Process **Modeling** Conformance, and Process **Execution** Conformance is **§2.3**. The error is traceable to the specification itself — §2.1's cross-reference paragraph is off by one against its own headings ("the Process Execution Conformance type SHALL comply with … sub clause 2.2"), a second erratum of the same family as §10.3.4.1's Table 8.49 misreference. The **Common Executable Subclass** was also the wrong basis: §2.2.1 defines it as an alternative to full Process **Modeling** Conformance — a sub-class for *modeling tools that emit executable models* — and it mandates that the data-type language "MUST be XML Schema", the service-interface language "MUST be WSDL" and the data-access language "MUST be XPath". `goBpm` uses Go types, Go operations and `goexpr`/Lua by design, so that sub-class was never the applicable target. A consequence: **ComplexGateway stops being an "extension"** — §13.4.5 gives it full operational semantics, so §2.3.1 always required it.

Conformance verification:
- Per-element implementation reviewed against [docs/bpmn-spec/elements/](../bpmn-spec/index.md) (structural attributes) and [docs/bpmn-spec/state-machines/](../bpmn-spec/index.md) + [docs/bpmn-spec/semantics/](../bpmn-spec/index.md) (behavior).
- **Element-coverage suite** — an in-repo module binding every element in `conformance.md` to executable evidence, so the register is verified by CI rather than by hand. Operational elements are proven by a suite-owned scenario; supporting classes by a guard-checked binding to a named test. The MIWG public fixtures are a later, separate question: they exercise *interchange*, so they belong with §2.3.2 and the server.
- Each released version pinned to a BPMN-spec snapshot SHA so the claim above is reproducible against the extract it was checked with.

### 14.1 Deliberate deviations from BPMN 2.0

Some normative behaviours of the standard are **intentionally not implemented** — not "not yet" (those are tracked in the roadmap as unbuilt elements), but a design decision *not* to implement them.

Most of them fall into two families. The first, and the reason this section exists: **gobpm rejects hidden, data-driven control that the process diagram does not show.** Implicit behaviour a modeller cannot see on the diagram is unpredictable and unmodellable; where the standard expresses control through invisible data conditions, gobpm requires the modeller to express it **explicitly** with the constructs the diagram does show (events, gateways). The second family is narrower and has nothing to do with diagram visibility: a behaviour whose **only** conformant implementation would need a subsystem the engine deliberately does not have — an external directory, a registry of identities. Those rows say so plainly and name what would close them, because they are the ones a future decision could reverse. The rows about the joins belong to neither: there the reading of the standard would break a cycle or need a costlier search, and the ADR that a row names gives the reason.

| BPMN behaviour (spec) | gobpm decision & why |
|---|---|
| **Data-availability wait** (§10.4.2) — an activity whose input data is unavailable *waits* until it becomes available. | **Not implemented.** A data wait is a hidden synchronization: a token sits and waits on a condition absent from the diagram. gobpm treats an unavailable *required* input as an **error/incident**, never a wait. A process that must pause until data is present models that with a catch event or a gateway — visible on the diagram. |
| **Multiple input/output sets + data-driven selection** (§10.4.2) — an activity may declare several `InputSet`/`OutputSet`s; the engine selects, in declaration order, the first whose data is available, with an IORule pairing inputs to outputs. | **Not implemented.** Selecting a set by which data happens to be available is hidden, non-diagram branching — the same hazard as the data wait — and the feature is near-unused in practice (tooling barely exposes it; engines barely implement it). gobpm models **one `InputSet` and one `OutputSet`** per activity; genuine alternative input/output modes are modelled with gateways or boundary events. The optional/required and while-executing distinctions are kept *within* the single set, so nothing practical is lost; the model is shaped so multi-set selection can be added as an extension if a real demand ever appears. **Consequence — `InputOutputBinding` collapses to an implicit identity binding.** BPMN gives a `CallableElement` `ioBinding: InputOutputBinding [0..*]` so that, where several `InputSet`/`OutputSet`s exist, a binding can say *which pair* goes with which `Operation` (§10.4.3: "binds one Input and one Output of the InputOutputSpecification to an Operation of a Service Interface"). With exactly one of each there is nothing to select, so the binding carries no information and needs no identity: it is realized by the `Operation` contract itself — `BindInputOnly` binds the input message from the activity's data, and `Execute` returns the item committed as its output. A separate binding object would be a type with exactly one possible value. This is recorded because the *absence of the named type* otherwise reads as a missing element rather than as what it is — a direct consequence of the deviation above. |
| **Underspecified item-aware element** — BPMN makes an `ItemAwareElement`'s `itemSubjectRef`/structure optional (`0..1`), so a Property / DataObject MAY be declared with no structure and filled at runtime. | **Not supported.** In gobpm an `ItemDefinition`'s structure *is* its value — an immutable, typed `Variable[T]` bound at construction with no setter to install a value where none exists. A value-less item-aware element therefore can never be filled, so **a process declaring one cannot be executed**; it is rejected at snapshot/registration rather than admitted as a dead placeholder. The "declare empty, fill at runtime" intent is expressed with a **typed-zero value** (`NewVariable(0)` / `""`). |
| **`DataObjectReference`** (§10.4.1) — a visual pointer to a `DataObject`; the same object may appear at multiple diagram points, each reference carrying its own `dataState`. | **Not implemented as a distinct element — collapsed into the referenced `DataObject`** (ADR-030). Both of its purposes are diagram-motivated: *avoiding spaghetti wiring* (one object drawn in many places) has no meaning in a programmatic model, and *per-appearance `dataState`* is engine-defined (state-value semantics are §10.4.1 out-of-scope) and unused by gobpm's readiness-only `DataState`. Execution is identical to the `DataObject` (data flows into/out of the underlying object), so the indirection would add API surface without capability. **BPMN→model translation rules (for the XML converter, N7):** (1) a `dataObjectReference` maps to its `dataObjectRef` target `DataObject`; (2) a `dataInput`/`dataOutputAssociation` whose `sourceRef`/`targetRef` is a `dataObjectReference` **retargets** to that `DataObject`; (3) multiple references to one object all collapse to the single `DataObject`; (4) a reference's `dataState` is **not preserved** (gobpm's `DataObject` carries one readiness state) — a model needing the same data in divergent states at different points is the deferred `DataObjectReference` feature, revisited on concrete demand. |

| **Directory-based resource assignment** (§10.3.1, Table 10.5) — a `ResourceRole` may name its people through `resourceRef` + `resourceParameterBindings`, resolved by a query "e.g., into an Organizational Directory" (§8.4.12 *Resources*). | **Not implemented; rejected at registration** for the authorizing role kinds (ADR-020, §2.5.4). Table 10.5 gives a role **two mutually exclusive** ways to name people, and it says so in its own attribute text — `resourceRef` "should not be specified when `resourceAssignmentExpression` is provided", and vice versa. gobpm implements the **expression** mode completely: an assignment expression "MUST return Resource entity related data types, like Users or Groups", which is exactly what a `HumanPerformer` / `PotentialOwner` resolves to, so expression-based assignment is conformant and executed. The **directory** mode needs an organizational directory the engine has no business owning — identity and org structure belong to the embedder — so a `HumanPerformer` or `PotentialOwner` carrying a `resourceRef` is **refused when the process is registered**, on the same principle as the value-less item-aware element above: a declaration the engine can never satisfy is refused at build time rather than admitted and silently ignored at run time. **Declarative** kinds (a bare `ResourceRole`, a `Performer`) are unaffected — they grant no authorization whether or not they resolve, so a directory-held resource named there is a conformant annotation, which is what Table 10.3's "a specific individual, a group, an organization role or position, or an organization" describes. **What would close it:** the directory / resource-query subsystem ADR-020, §7 defers; the same model then executes with no change. |
| **Reassignment to a group-only nominee** — an engine transferring a task to a person eligible solely through a group. | **Not supported** (ADR-020, §7). `Reassign` validates its nominee against the frozen eligible set, but group membership can only be **authenticated for a present actor**, who reports its own groups; it cannot be asserted for an absent one. So a task eligible only via `candidateGroups` — or via a role resolving to group identifiers — can be claimed by any member and reassigned to none. This is a consequence of having no identity subsystem rather than a modelling choice, and it is bounded: the task remains claimable by every eligible member, so no work is stranded. **What would close it:** the same directory subsystem as the row above. |
| **`DataState` as an open label** (§10.4.1) — BPMN attaches a `DataState` to an `ItemAwareElement` and leaves its `name` unconstrained, assigning the value **no semantics** at all. | **Replaced by a closed, engine-meaningful state model** (ADR-010, §2.1). gobpm's `SrcState` has exactly two values that the engine acts on — unavailable and ready — and data associations gate on them. An open label would add a surface the engine cannot act on: the standard defines no behaviour for any state name, so an arbitrary state would be an inert passenger that *looks* like it governs data flow. The closed pair carries the one distinction execution actually needs, and the "declare your own state" intent is expressed with process data. Consequence: a model needing the same data in divergent named states at different points is not expressible — the same limitation as the `DataObjectReference` row above, and it is revisited on the same concrete demand. |
| **The second phase of the Complex Gateway** (§13.4.5) — after its firing the gateway waits for the tokens of the other flows and then resets. | **Not implemented.** The join begins a new round at once and consumes the late tokens of the round before ([ADR-005, §2.10.1](ADR-005-gateways-and-joins.md)). A join at the head of a cycle would otherwise consume the token that comes back. |
| **The refinement clause of the Inclusive join** (§13.4.3, Table 13.3) — a token that can also reach a flow that has already delivered doesn't hold the join up. | **Not implemented.** Such a token holds the join up ([ADR-005, §2.10 and §4](ADR-005-gateways-and-joins.md)). The join never fires too early, but it may wait longer. |
| **Token quantities** (§10.3, Table 10.3) — `startQuantity` and `completionQuantity` other than 1. | **Not executed** (N8). They are a join or a fork that the diagram doesn't show. |

These deviations are conformance-relevant (the two data-flow rows are part of §10.4.2, the resource rows of §10.3.1) and are recorded here so a reader coming from another engine is not surprised; this section is the authoritative register of intentional gobpm non-implementations of the standard.

### 14.2 Deliberate extensions to BPMN 2.0

gobpm also adds capabilities **beyond** the standard, through the standard's own extensibility points. These are additive — they remove no conformant behaviour — and are recorded here so the divergence from a strict reading is explicit.

| gobpm capability | Standard basis & why |
|---|---|
| **Data-keyed map value kind** — beside the standard's record and list, a value may be a `data.Map`: a homogeneous dictionary whose keys are run-time **data** (arbitrary strings), addressed `["key"]`, enumerated in sorted order, with first-class entry deletion (ADR-011, §2.9.7, landed by SRD-047). A host's native `map[string]V` participates live through the adapter tier; **native-map writes are entry-level** (`SetEntry`/`DeleteEntry` replace whole values, composite entries are read-navigable frozen snapshots) because a Go map value is not addressable — a deep write into a composite map entry fails loud rather than mutating a detached copy. Non-string-keyed native maps stay opaque leaves (no key stringification). | BPMN's data model is `ItemDefinition.structureRef` = an XSD complex type or element (§8.4.10) — record + list; the standard is **silent** on data-keyed dictionaries. The map kind is therefore a Go-interop and modelling **convenience**, additive (it removes no conformant behaviour) and not a conformance item — recorded here as the deliberate divergence. The addressability-bounded write contract is the engine's choice, not the standard's. |
| **A settable `taskPriority`** — a `UserTask` may declare a priority (`WithTaskPriority`), which the engine reports to the `TaskDistributor` on `TaskInfo` (ADR-020, §2.11). | BPMN defines `taskPriority` as a UserTask **instance** attribute (§10.3.4.1, Table 10.14), and its entire normative text is "Returns the priority of the User Task" — a *reader*, with no scale, no direction, no default and no §13 behaviour that consumes it. Being an instance attribute, **no XML definition can set it**; Camunda's own `camunda:priority` extension exists for that reason. gobpm implements the conformant reader and adds the setter as an extension, so the value is useful to an embedder ordering an inbox. The engine assigns it **no meaning**: it does not sort, schedule, escalate or route on it, and deliberately does not feed it to an Ad-Hoc Router — inventing an ordering the standard declined to give, under the standard's name, would mislead every reader arriving from another engine. Any `int` is accepted, negatives included, because the standard supplies no range to validate against. |
| **A decomposed `timeCycle`** — a recurrence is declared as two typed expressions, `timeCycle` carrying the repetition **count** (an `int`) and `timeDuration` the **interval**, rather than as the standard's single string. `NewISO8601Timer("R3/PT10H")` and `NewISO8601TimerExpr` accept the standard's own notation and disassemble it into that pair, so the decomposition is an internal representation rather than an authoring requirement (SRD-077). | BPMN types all three timer attributes as `Expression` and requires `timeCycle`'s value to conform to the ISO 8601 **recurring interval** format (§10.5.5, Table 10.101) — one string carrying both numbers. gobpm stores them separately because a programmatic model has types where XML has only text: `(count, interval)` is checked by the compiler, while `R3/PT10H` is checked by a parser at run time. The two denote the **same schedule**, so no conformant recurrence is inexpressible; what differs is where the pair lives. The consequence the standard does constrain — mutual exclusivity — is preserved for `timeDate` and `timeDuration`, and a lone `timeCycle` is refused because a count without an interval schedules nothing. **Unbounded recurrence** (`R/PT10H`) is deliberately not supported: no element can consume it safely, since a cycle reaches BPMN only through a non-interrupting boundary and every other position settles on the first firing (SRD-077 §4.6). |
| **`gobpm:lite` as the engine's expression language, and the JUEL equivalence** — the engine interprets exactly one text expression language, `gobpm:lite`, and treats **JUEL** — the language a Camunda-authored diagram writes its conditions in — as a *source dialect* of it: an importer rewrites JUEL into `gobpm:lite` rather than interpreting it, so the engine keeps one expression semantics however many notations reach it. The grammars agree on comparison (`== != < <= > >= `), arithmetic (`+ - * / %`), member and index access (`order.customer.tier`, `rates["EUR"]`), parentheses, and literals; they differ in delimiters (`${…}`), in how booleans are spelled (`&&`/`\|\|`/`!` against `and`/`or`/`not`), and in the variable-access idiom (`execution.getVariable("x")` against a bare `x`) — all mechanical. **What `gobpm:lite` does not have, and a rewrite therefore refuses rather than approximates:** the conditional (ternary) operator; the `empty` operator; the word forms `div`, `mod`, `eq`, `ne`, `lt`, `gt`, `le`, `ge`; bitwise `&` and `\|`; **arbitrary calls** — the language has three builtins (`has`, `len`, `time`) and no way to invoke a host bean, a method or a function namespace; implicit runtime objects other than reading a named datum; and composite templates (`${a}${b}`), which are string interpolation rather than an expression. | BPMN types every condition, assignment and completion criterion as an `Expression`/`FormalExpression` and makes the language a per-expression attribute (`FormalExpression.language`, 0..1) over a document-level default (`Definitions.expressionLanguage`, 0..1, whose schema default is XPath), declining to mandate any particular one. The standard is therefore **silent** on which language a tool must implement, and supplying one is an engine choice rather than a divergence. What is recorded here as deliberate is the consequence: a definition written in a language the engine does not interpret is **refused when it is read**, naming the language, instead of being carried inert and faulting at the first decision that needs it. The refusal list above is the price of holding one semantics — every omitted construct is one whose meaning would otherwise have to be guessed, and a guessed condition routes a token the wrong way with nothing to trace it back to. |
| **Go operation with a data reader** — a `ServiceTask`'s `Operation` may be implemented as an in-process Go functor that receives a narrow, public, read-only data reader (process properties + the engine's runtime variables `STARTED_AT`/`STATE`/`TRACKS_CNT`, by name) and returns its result. It composes this with the standard message-in/message-out contract as the author chooses — reader only, message I/O only, or both (§8.4.3, §13.3.3). | The standard fixes only the Operation's *message contract*; `implementationRef` leaves the implementation **mechanism engine-defined**. A Go functor with a data accessor is one such mechanism. The split is by **execution locus**: an external (out-of-process) message operation stays pure and message-only by locus; ambient read access is confined to the in-process Go kind, so it does not bend the standard for conformant/external services. |

### 14.3 How a question of behaviour is decided

1. **The standard comes first.** Where BPMN defines a behaviour, the engine behaves so. A deviation
   is a decision of its own and stands in §14.1.
2. **Where the standard is silent or has several readings, the user comes first.** The engine takes
   the behaviour that is convenient and predictable for those who model, embed and operate it. The
   practice of established engines, for example Camunda, is a guide. The decision says that it is a
   choice of the engine and not a rule of the standard.
3. **The engine executes a model and doesn't repair it.** A model may be correct by the notation and
   still hang. The engine doesn't look for a way out. It shows what the process waits for, so that
   the user can understand it and act.
4. **Where environments need different behaviour, the user chooses.** The setting belongs to the
   engine, and its default is the behaviour of the standard.

## 15. Repository & Release Strategy

### 15.1 Repository

**Multi-module monorepo.** Single git repo at `github.com/dr-dobermann/gobpm`. Multiple `go.mod` files at module roots inside the repo.

Justification:
- **Solo-developer cognitive load:** one repo, one issue tracker, one CI config, single PR per cross-cutting change.
- **Clean dependency isolation:** users importing `github.com/dr-dobermann/gobpm` (core) do not get `runtime/` or any `adapters/*` deps.
- **Independent versioning:** modules can release at their own pace (`core v0.5`, `runtime v0.2`, `adapters/postgres v0.1`).
- **Easy split-out later:** if monorepo becomes unwieldy, any submodule moves to its own repo in a single directory-move operation.

Justification details: **ADR-003 Module Layout**.

### 15.2 Release artifacts

| Audience | Artifact | Source |
|---|---|---|
| Library users | Go module `github.com/dr-dobermann/gobpm` | `go get` |
| Runtime operators (quickstart) | Single static binary `gobpm-server` with bundled in-memory defaults | `go install github.com/dr-dobermann/gobpm/runtime/cmd/gobpm-server` |
| Runtime operators (production) | Docker image with configurable adapters | Container registry (TBD: GHCR vs Docker Hub) |
| Modelers | (eventually) BPMN XML samples + working examples | `examples/` in repo |

Versioning follows semver per module. The core library is the version-of-record for "the BPMN engine"; runtime tracks its own version.

### 15.3 Release 0.1.0 — MVP element scope

`goBpm`'s conformance **target** is the operational semantics of BPMN §13 (§14); 0.1.0 is the **first milestone toward** that target, not a reduction of it. The 0.1.0 element set is chosen by **real-world frequency**, not spec completeness: empirical BPMN-usage studies (zur Muehlen & Recker; large model-repository analyses) and BPMS-vendor telemetry consistently show a **Pareto distribution** — a core of ~10–15 element types covers ~80–90% of executable models, while most of the 100+ notation elements are rare. 0.1.0 delivers that high-frequency core so the engine is *usable for the majority of real automation* before the long tail is filled in.

**In 0.1.0 — all executable** (the planned element set is complete):

| Category | Elements |
|---|---|
| Events | None Start / None End; Intermediate Catch/Throw for **Timer**, **Message**, **Signal**; **Error End** (throw); **Terminate End** |
| Tasks | **Service**, **User**, **Send**, **Receive** |
| Gateways | **Exclusive**, **Parallel**, **Inclusive** (split + OR-join), **Complex**, **Event-Based** |
| Boundary events | interrupting + non-interrupting **Timer** / **Message** / **Signal** / **Error** boundary events |
| Messaging | cross-instance Message correlation (conversation keys) |

The three highest-frequency gaps that opened 0.1.0 have all landed: **boundary events**
([ADR-018](ADR-018-boundary-events-and-activity-interruption.md), SRD-029) — Timer-boundary first,
then Message/Signal/Error on the same infrastructure; **error handling** — Error End Event (throw) +
Error Boundary Event (catch) with `ErrorEventDefinition`/BpmnError propagation (epic #79; cross-scope
and Sub-Process propagation deferred with #85 to 0.2.0 — the **Error scope-chain** has since landed
there with the embedded Sub-Process, SRD-049, and boundary-on-CallActivity with SRD-050;
boundary-on-SubProcess landed there too — closing #79); and the **Terminate End Event**
(SRD-030) — abnormal whole-instance termination on the loop's native event lane, completing the
instance-termination story in the runtime ([ADR-001](ADR-001-execution-model.md), §4.6,
[ADR-006](ADR-006-events-and-subscriptions.md), §2.2).

**Deferred to 0.2.0:** Embedded **Sub-Process** and **Call Activity** (#85) — high value for reuse/structure, but a self-contained increment 0.1.0 does not block on. *(Both have since landed in the 0.2.x line — the embedded Sub-Process as a nested scope, [ADR-023](ADR-023-sub-process-and-call-activity.md)/SRD-049; the Call Activity as a child instance, SRD-050 — closing #85.)*

**Deferred to later releases** (tracked as epics, ordered by frequency, not spec order): Script & Business-Rule/DMN tasks (#87) *(has since landed — both tasks on their pluggable rule/script seams, with the decision-table and Lua adapter modules)*, Multi-Instance / Loop (#88) *(has since landed — the standard loop and sequential/parallel Multi-Instance with `behavior`)*, Conditional events (#89) *(has since landed)*, Compensation / Escalation / Cancel / Link events (#90) *(has since landed — all four)*, Transaction & Event Sub-Process (#91) *(has since landed — the interrupting and non-interrupting Event Sub-Process and the Transaction with Cancel)*, Ad-hoc Sub-Process (#92), Data Objects / Data Store (#82), Timer persistence & hydration (#84), Observability / Event Core (#76), Fault Tolerance — incidents/retry/DLQ (#80), and the platform epics (versioning #94, migration #95, multi-tenancy/IAM #73, forms #75, expression layer #74 *(has since landed — the language-routed expression engines with the `gobpm:lite` text battery)*, admin tools #96). **Manual Task** is deliberately deprioritised — the engine treats it as a pass-through (no token block), so it carries near-zero execution value.

**Permanent non-goals** are unchanged — see **§4** (no modeler, no DMN *engine*, no Choreography/Collaboration-metamodel execution, no DI, no BPEL, parser-as-separate-module) and the spec-level deviations in **§14.1**. The authoritative in/out element list remains [conformance.md](../bpmn-spec/conformance.md); this section is **release phasing** over it.

## 16. References

### Subordinate ADRs

| ID | Title | Scope |
|---|---|---|
| ADR-001 | Execution Model | An instance owns tracks, one goroutine each; its event loop is the only writer of its state; a token is a projection of a track; cancellation cascades through the context. |
| ADR-002 | Extension Architecture | The catalogue of extension interfaces, their default implementations, assembly by functional options, and the conventions for adapter modules. |
| ADR-003 | Module Layout | One repository with several Go modules: what is public, what is internal, which module may import which, and how each is versioned. |
| ADR-004 | Runtime Environment Contract | What the standalone server owns around the engine: startup and shutdown, API, tenancy, authentication, observability, diagnostics and health checks. |
| ADR-005 | Gateways & Joins | What each gateway type activates and which joins synchronize: Parallel, Exclusive, Inclusive, Complex and Event-Based. |
| ADR-006 | Events & Subscriptions | How a trigger reaches a running instance, who owns a waiter, what delivery guarantees, and how Terminate, Error, Conditional and Link events work. |
| ADR-007 | In-Memory Long Waits | A fully idle instance releases all its goroutines, and a trigger brings it back by a continuation fork. |
| ADR-009 | Per-Instance Node Graph | Each instance clones the node graph, so the runtime state of a node belongs to one instance and is written by its loop only. |
| ADR-010 | Process Data Model | Data lives in container scopes, one node execution works on one frame, and data is addressed by name or through a named source. |
| ADR-011 | Process Data Flow | How data enters and leaves an activity: one input and one output set, associations, the operation, structural values with paths, and the adapters for native Go types. |
| ADR-012 | Execution Layering | The model implements public execution contracts and imports no `internal/*`; CI enforces the boundary. |
| ADR-013 | Observability & Control | The handle of an instance, the taxonomy of observable events, one reporter feeding observers and the log, and the policy of what an observer may see. |
| ADR-014 | Message Handling | Send and Receive Tasks and message events over a pluggable broker, through one producer and consumer seam. |
| ADR-015 | Event-Triggered Instantiation | A start event or an instantiating Receive Task creates an instance through a starter that belongs to the definition. |
| ADR-016 | Message Correlation | Which instance a message belongs to: correlation keys, conversation tokens, and what happens to a message without a target. |
| ADR-017 | Channel-Based Event Processing | Events reach a track through its channel, and the loop alone owns delivery and the positions of tokens. |
| ADR-018 | Boundary Events & Activity Interruption | A boundary event is a watch of the loop over the time its activity runs; interrupting cancels the activity, non-interrupting adds a track. |
| ADR-019 | Definition Versioning | A registration has a key and a version and is frozen; how a start picks a version, and which version starts by itself. |
| ADR-020 | Human Interaction Execution Model | A User Task is a wait with authorized reading and completion: eligibility, ownership, the distributor and the view of a task. A Manual Task passes through. |
| ADR-021 | Service Task Execution Model | Work runs in the process or at an external worker through a job queue: how outcomes are classified, retried and timed out. |
| ADR-022 | Error Propagation & Logging Policy | Every error is returned or logged, once; where logging is allowed, at which level, and with which attributes. |
| ADR-023 | Sub-Process & Call Activity | Execution scopes as a tree: the embedded Sub-Process, the Event Sub-Process, the error scope chain, and the Call Activity with its child instance. |
| ADR-024 | Process Interchange | The converter seam and the BPMN 2.0 XML converter: what import covers, the languages in a definition, and what happens to everything else. |
| ADR-025 | Activity Iteration | Standard Loop and Multi-Instance: how iterations are counted, isolated, fed and collected, and the node executor and the decorator that carry them. |
| ADR-026 | Compensation | Undoing completed work: the ledger of completed activities and the handlers that a throw event triggers. |
| ADR-027 | Business Rule Task | The rule-engine seam with a function registry as its default. |
| ADR-028 | Transaction Sub-Process | How Cancel aborts a transaction: running work is torn down and completed work is compensated. |
| ADR-029 | Decision Table Engine | A rule-engine adapter with hit policies over rules written as Go functions. |
| ADR-030 | Data Objects & Data Store | A Data Object is a named container of its scope; a Data Store is a port of the engine to storage outside it. |
| ADR-031 | Script Task | The script-engine seam, routed by `scriptFormat`; Lua is an adapter. |
| ADR-032 | Expression Engines | Several expression engines side by side, routed by `language`, with a light text evaluator in the core. |
| ADR-033 | Persistence & State | What a checkpoint holds and when it is written, dehydration and recovery, suspension, and the lease when several engines share a store. |
| ADR-034 | Data-Layer Generics Policy | The value interfaces stay dynamic; generics belong to the edges, such as the typed extraction of a value. |
| ADR-035 | Ad-Hoc Sub-Process | A Router decides what runs next instead of sequence flows; how activities are selected and when the container completes. |
| ADR-036 | Incidents | A failure that the model does not handle is durable state: what raises an incident, how it is retried, and how an operator resolves it. |
| ADR-037 | SQL Repository Adapters | The shape shared by the SQL adapters: connections, encodings, migrations and the declaration of cluster compatibility. |
| ADR-039 | Standard Artifacts | Association, Group and Text Annotation are carried by the model and never executed. |
| ADR-040 | Process I/O | The declared inputs and outputs of a process: how they are bound, validated and read. |
| — | Distribution & Scale | Planned: what §13 sketches, when a deployment on several nodes needs it. It takes the next free number then. |

### Reference material

- [docs/bpmn-spec/](../bpmn-spec/index.md) — BPMN 2.0 Process Execution Conformance KB
- [docs/bpmn-spec/conformance.md](../bpmn-spec/conformance.md) — in-scope / out-of-scope element list
- [docs/analytics/gobpm Development Roadmap.md](../analytics/gobpm%20Development%20Roadmap.md) — phased roadmap
- BPMN 2.0 specification PDF: `docs/BPMN formal-13-12-09.pdf` (OMG formal/2013-12-09, v2.0.2)

## Appendix A — Glossary

| Term | Meaning |
|---|---|
| **Engine** | The top-level façade exposed by the core library. Holds extension implementations and the Process registry. |
| **Process** | A BPMN 2.0 Process definition (model). |
| **Snapshot** | An immutable, validated representation of a Process. The Engine accepts a Snapshot, not a mutable model. |
| **Process Instance** | A running execution of a Process. Owned by one Orchestrator goroutine. **The only thing the bare word *instance* names** — see §10.1. |
| **Orchestrator** | The goroutine owning a single Process Instance's state. Receives token events, applies state transitions. |
| **Node executor** | The runtime object that runs one node once and owns that node's wait. A *node unit* where it is decorated. Not "an instance of a node" (§10.1, ADR-025, §2.13). |
| **Iteration** | One execution of an iterating activity — one pass of a Standard Loop, one member of a Multi-Instance. Owns its frame, its ordinal and its parked-work identity (§10.1). |
| **Host** | The object that owns an activity's iterations: it holds their waits, applies their completions serially, and answers for them to everything outside the node. Also called the *decorator* (§10.1, ADR-025, §2.13b.1). |
| **Token** | The BPMN-theoretical concept of "execution presence" at a flow node. In goBpm it is a *projection* of a track's current step (computed on demand), not a stored object; the **track** is the goroutine that executes the node's behavior and reports back to the instance (per ADR-001). |
| **Rehydration** | Reconstruction of an in-memory Process Instance from its persisted state, when a long-wait trigger fires. |
| **Extension interface** | A Go interface defining an extension point (Repository, Logger, Tracer, ...). Default impl ships in core; production impls in adapter modules. |
| **Adapter module** | A module under `adapters/*` providing a concrete implementation of one or more extension interfaces. |
| **Runtime** | The `runtime/` submodule. The standalone server hosting the engine, providing HTTP/gRPC API, multitenancy, AuthN/Z, observability. |

## Document History

| Version | Date | Author | Change |
|---|---|---|---|
| v.1.3 | 2026-12-30 | Ruslan Gabitov | **§14.3, new: how a question of behaviour is decided.** G1, §6 and §15.3 name the conformance by BPMN §2.3.1 and no longer by the Common Executable Subclass, which is a class of modeling tools. §14 — **`GlobalTask` moves from the server side to the library.** Reuse by reference needs a registry of callable definitions, and the process registry already is one: a global task is a callable process whose body is that one task, registered under its id and called like any process ([ADR-023](ADR-023-sub-process-and-call-activity.md), §2.7), so the converter builds that process instead of refusing the element ([ADR-024](ADR-024-process-interchange-converters.md), §2.13). The authoring rationale is unchanged — the element exists because XML has no functions, and a Go constructor covers that need by construction — but the by-reference path now exists for definitions arriving as documents. The §2.3.2 row's state is refreshed to what the converter actually reads. §6 and §9.1 no longer allow the core a UUID library: the standard library has one. |
| v.1.2 | 2026-08-25 | Ruslan Gabitov | §14 names the **model-only carrier tier** explicitly: `Lane`/`LaneSet` and the §8.4.1 artifacts (`Association`, `TextAnnotation`, `Group`) are carried by the model for **BPMN loading** (§2.3.2 + the converters' semantic round-trip) and are **invisible to execution** (§2.3.1) — no runtime type reads them, no instance state holds them. No change to vision, module boundaries, or any other scope row. |
| v.1.1 | 2026-07-30 | — | Down-ref update from the landing of [ADR-024](ADR-024-process-interchange-converters.md) / [SRD-051 v.2](../srd/SRD-051-bpmn-converter.md): §9 module tree — the `doc-source/` reservation is **retired**, since the BPMN converter shipped as the package `pkg/convert/bpmn` inside the root module rather than as its own module; N7 annotated with what actually landed and why a package satisfies it. Also dropped the §References link to `docs/analytics/Analysis of the gobpm project.md`, deleted as obsolete in `8159359`. No change to vision, scope, principles, or any other module boundary. |
| v.1 | 2026-05-29 | Ruslan Gabitov | Initial draft, incorporating first review round: §1.1 document-class taxonomy; observability default = **visible** (`slog.Default()`) with explicit opt-out for low-noise environments; §9.2 scaffold modules upfront, not incrementally; §10 emphasize save/restore + recovery as P0; §11 add `WorkerDispatcher` extension; §13 new "Distribution & Scale" section flagged **preliminary, subject to refinement** (deferred for deeper discussion before SAD acceptance); N8 clustering reframed from non-goal to additive overlay; `thresher` name retained for the engine façade. |
