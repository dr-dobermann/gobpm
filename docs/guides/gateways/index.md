---
title: Gateways
description: The gateway family: split/merge semantics and how to choose one.
---

# Gateways

A **gateway** controls how sequence flows converge and diverge in a process. It
does no work and has zero effect on cost/time — it only routes tokens: merging
them on input (a **join**), splitting them on output (a **split**), or both. The
gateway *kind* picks the routing rule; the *direction* (converging / diverging /
mixed) is a well-formedness constraint on how many flows may attach. gobpm
implements the full BPMN gateway set from `pkg/model/gateways`.

This page is the family map — the class tree, every member with its role and
page, and the shared attributes and construction pattern all five gateways
share. Each kind has its own reference page for its options and runtime
behavior.

## The family

```mermaid
classDiagram
    class Gateway {
        +Direction() GDirection
        +DefaultFlow() *SequenceFlow
        +NodeType() flow.NodeType
    }
    Gateway <|-- ExclusiveGateway
    Gateway <|-- ParallelGateway
    Gateway <|-- InclusiveGateway
    Gateway <|-- ComplexGateway
    Gateway <|-- EventBasedGateway
```

Every concrete gateway embeds the base `gateways.Gateway`, inheriting its
direction, default-flow, and node behavior; each adds its own `Exec` (the
routing rule) and `Clone`.

## Choosing one

Most processes need only the first three:

| You want to… | Use | Page |
|---|---|---|
| Take one path by condition (first-true, with a default) | Exclusive (XOR) | [exclusive.md](exclusive.md) |
| Fork all paths, then synchronize them | Parallel (AND) | [parallel.md](parallel.md) |
| Fork every true path, then join whichever ran | Inclusive (OR) | [inclusive.md](inclusive.md) |

The remaining two cover advanced synchronization and deferred choice:

| You want to… | Use | Page |
|---|---|---|
| Fire a join on an activation rule (N-of-M, required flows, a guard) | Complex | [complex.md](complex.md) |
| Wait, and let the first event that fires decide the path | Event-based | [event-based.md](event-based.md) |

## The members

| Type | Split semantics | Join semantics | Constructor |
|---|---|---|---|
| `ExclusiveGateway` | route to the first outgoing flow whose condition is true; else the default | pass-through (first arrival flows on) | `NewExclusiveGateway(opts…)` |
| `ParallelGateway` | fork every outgoing flow unconditionally | synchronize — fire once every incoming flow has arrived | `NewParallelGateway(opts…)` |
| `InclusiveGateway` | fork every outgoing flow whose condition is true | OR-join — fire once no live token can still reach an un-arrived incoming flow | `NewInclusiveGateway(opts…)` |
| `ComplexGateway` | the inclusive split (conditionally-true subset) | activation-driven — fire once a rule holds, wait otherwise (a disjunction of `Triple`s, or a bare N-of-M threshold) | `NewComplexGateway(opts…)` |
| `EventBasedGateway` | deferred choice — subscribe to every arm's event; the first to fire wins its arm | (diverging only) | `NewEventBasedGateway(opts…)` |

> The bare `gateways.New(opts…)` builds an untyped `Gateway` — the shared base,
> not a routing kind. Reach for a concrete constructor above for real flow
> control.

## What if a join can't fire

A join waits for tokens. If a branch has gone another way, or two joins wait for each other, the
tokens may never come. BPMN has no error for this: the Process isn't complete as long as a token
is in it. So the engine lets it wait and shows you where it stands.

| Fact | It says | It carries |
|---|---|---|
| `Scope` / `Stalled` | nothing is left in this scope but tokens at joins. An event may still end that, such as a timer at the boundary of the Sub-Process | the scope, and `waiting_joins`: each join with its incoming flows without a token |
| `Scope` / `Deadlocked` | the same holds for the whole instance, and no event can end it any more | the root scope, and `waiting_joins` of all scopes |

Both are written to the log at Warn. What becomes of an instance in a deadlock is your choice:

```go
eng, err := thresher.New("dev",
    thresher.WithDeadlockPolicy(thresher.DeadlockTerminate))
```

- `DeadlockWait`, the default, lets the instance wait, as BPMN says. In production an operator can
  look at it, and cancel it by its handle.
- `DeadlockTerminate` ends it as `Terminated`, and `WaitCompletion` returns an error that names the
  joins and the flows. Use it in development and in tests: a mistake of the model is seen at once,
  and the test doesn't run into its timeout.

A process that waits for a message nobody sends is no deadlock: the engine can't know that.
Design: [ADR-005, §2.4.1](../../design/ADR-005-gateways-and-joins.md).

## Shared attributes

Every gateway carries the base `Gateway` state and methods:

| Member | Role |
|---|---|
| `Direction() GDirection` | the gateway's declared direction (see below). |
| `DefaultFlow() *flow.SequenceFlow` | the fall-through flow when no condition matches (Exclusive/Inclusive/Complex). |
| `UpdateDefaultFlow(f)` / `MustUpdateDefaultFlow(f)` | set the default flow (checked / panicking). |
| `NodeType() flow.NodeType` | the node kind, for the flow graph. |
| `Node()` | the gateway as a `flow.Node`. |
| `AcceptIncomingFlow` / `SupportOutgoingFlow` / `TestFlows` | flow-attachment validation. |

### Direction (`GDirection`)

`GDirection` is a well-formedness constraint on the flows a gateway may carry,
set with the `WithDirection` option (default `Unspecified`):

| Constant | Meaning |
|---|---|
| `Unspecified` | may have multiple incoming **and** outgoing flows. |
| `Converging` | must have multiple incoming, must **not** have multiple outgoing (a pure join). |
| `Diverging` | must have multiple outgoing, must **not** have multiple incoming (a pure split). |
| `Mixed` | must have both multiple incoming and outgoing. |

> A gateway with no incoming sequence flow is **not** supported by gobpm — the
> BPMN "instantiate on divergence" rule is deliberately not implemented. Every
> gateway must have at least one incoming flow.

## Construction pattern

All five constructors follow the same shape — variadic `options.Option`,
returning `(*T, error)`, never a panic:

```go
func NewParallelGateway(opts ...options.Option) (*ParallelGateway, error)
```

Every gateway accepts the base and gateway options:

| Option | Effect |
|---|---|
| `foundation.WithID(id)` | set the element id (else derived from the name). |
| `foundation.WithDoc(...)` | attach documentation. |
| `options.WithName(name)` | set the diagram name. |
| `gateways.WithDirection(dir)` | declare the direction (above). |

Two kinds add their own typed option families, covered on their pages:

| Kind | Extra option family | Options |
|---|---|---|
| Complex | `ComplexOption` | `WithActivationThreshold(n)`, `WithActivation(triples…)` (each a `Triple` built with `NewTriple`, `WithGuard`, `WithRequired`) — exactly one required. |
| Event-based | `EventBasedOption` | `WithInstantiate()`, `WithEventGatewayType(t)` (`ExclusiveEvents` / `ParallelEvents`), `WithCorrelationKey(key)`. |

## See also

- Members: [Exclusive](exclusive.md) · [Parallel](parallel.md) · [Inclusive](inclusive.md) · [Complex](complex.md) · [Event-based](event-based.md)
- Related guides: [Sequence flows & associations](../foundation/flows.md) · [Expressions](../data/expressions.md)
- Design: [ADR-005 — Gateways and joins](../../design/ADR-005-gateways-and-joins.md)
- Full API: `go doc github.com/dr-dobermann/gobpm/pkg/model/gateways`
</content>
</invoke>
