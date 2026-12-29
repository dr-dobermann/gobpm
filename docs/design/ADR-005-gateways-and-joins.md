# ADR-005: Gateways & Joins

| Field   | Value                                                     |
| ------- | --------------------------------------------------------- |
| Status  | Draft |
| Version | v.7 |
| Date    | 2026-12-29 |
| Owner   | Ruslan Gabitov                                            |
| Refines | [ADR-001 Execution Model](ADR-001-execution-model.md) |

> **Scope.** This ADR decides the **routing gateways** and the track-coordination
> model they share: **Parallel** (split §2.2 + synchronizing join §2.3–§2.4),
> **Exclusive** (split §2.8; its merge is the non-synchronizing pass-through §2.3),
> and **Inclusive** (split §2.9 + synchronizing **OR-join** §2.10), **Complex**
> (split §2.9 + an **activation-driven synchronizing join** §2.11), and **Event-Based**
> (a **deferred choice** §2.12 — the gate subscribes all its arms and routes by
> first-fire). The OR-join pins a **conservative, two-tier,
> re-evaluated-on-token-death** realization of the standard's synchronizing merge
> (§2.10); the Complex join reuses that machinery with an activation-rule completion
> (§2.11).
>
> **Implementation status.** Parallel, the Exclusive and Inclusive splits, the
> Inclusive **OR-join** (§2.10), and the **Complex** gateway (§2.11 — the
> activation-driven threshold join) are all implemented (with the accompanying SRDs).
> The **Event-Based** gateway (§2.12) — the gate-as-router deferred choice — is
> implemented for the **Exclusive mid-flow** form (via SRD-024); the Parallel
> instantiator (correlation-gated) remains deferred (§2.12.7); Conditional arms
> landed later — decided in [ADR-006, §2.7](ADR-006-events-and-subscriptions.md).
> The deferrals in §4 remain.

## 1. Context

BPMN routes the flow of control through **gateways**. A diverging gateway forks
token flow onto multiple outgoing paths; a converging gateway merges or
synchronizes incoming paths. The standard ([§13.4](../bpmn-spec/semantics/gateways.md))
defines distinct gateway types — Exclusive, Parallel, Inclusive, Complex,
Event-Based — each with its own fork-activation and join-synchronization rule.

[ADR-001](ADR-001-execution-model.md) established the engine's execution model:
an Instance owns one or more **tracks** (each a thread of execution carrying a
flow position); the **token** is a logical projection of a track's position; a
fork creates a track per additional branch (the arriving track continuing on
one); and **all instance-scoped lifecycle state is mutated by a single
event-loop goroutine** — tracks report progress as events and never mutate that
state directly. ADR-001 deliberately left two gateway concerns to this ADR:
which outgoing flows a fork activates (by gateway type), and what happens at a
converging node (join/merge).

This ADR decides both **for the Parallel gateway**, and in doing so fixes how
**synchronization** is owned in the two-layer model — which has a consequence for
the node-execution contract (§2.5).

## 2. Decision

### 2.1 Gateway behaviour is per type; the standard's object model is fixed

Each BPMN gateway type carries its own routing rule, so the engine realises each
type as its own node behaviour rather than a central switch over a type tag. A
gateway's direction (converging / diverging / mixed) and its sequence flows come
from the standard's gateway object model, which is the fixed ground truth; the
engine implements the standard's taxonomy, it does not invent one.

### 2.2 Parallel split — activate all outgoing

A diverging Parallel gateway produces one token on **every** outgoing sequence
flow, unconditionally (§13.4.1): no condition evaluation, no default flow, and it
cannot fail. In the two-layer model this is the ordinary fork — the arriving
track continues on one activated flow and each remaining activated flow becomes a
new track. (Its counterpart, the **Exclusive split** — exactly *one* outgoing
flow chosen by condition — is §2.8.)

### 2.3 Join — synchronizing vs non-synchronizing

A converging node (more than one incoming flow) either synchronizes or it does
not, decided **by gateway type**:

- **Non-synchronizing** — an Exclusive merge, or an activity's uncontrolled merge
  (which BPMN treats as an implicit Exclusive): each arriving token passes
  straight through and continues independently. No waiting, no consumption.
- **Synchronizing** — Parallel (and later Inclusive): the gateway waits for the
  expected set of incoming tokens, then consumes them and emits its outgoing
  token(s).

For the **Parallel join** the expected set is **one token on each incoming flow**
(§13.4.1): it fires only when every incoming flow has delivered a token, and
consumes exactly one token per flow (excess tokens on a flow are not consumed).

### 2.4 Synchronization is owned by the synchronizing node

A synchronizing gateway owns its synchronization **completely**: its
**arrival state** (which incoming flows have delivered a token in the present round,
§2.10.1 — node-owned state per [ADR-009](ADR-009-per-instance-node-graph.md), kept
apart for every execution scope, §2.4.1), its **completion rule**
(Parallel: every incoming flow has arrived; Inclusive, later: the reachable
subset), and the **serialization** that makes concurrent arrivals safe (a
**per-node mutex**). The track does what the node tells it; it does **not** ask
the loop to decide. The loop keeps only **lifecycle bookkeeping** — the track
registry and the awaiting/ended accounting — it no longer decides synchronization.
(This is the whole synchronization concern on the node; there is no
mechanism-on-the-loop / rule-on-the-node split — the only per-type variation is
the completion rule each synchronizing gateway implements.)

Two tracks can reach the join **concurrently** (separate goroutines), so the
node's arrival step is **atomic under its own mutex**: record the arriving flow,
test the completion rule, and — when complete — yield the awaiting tracks, all in
one critical section.

- **A non-completing arrival ends the track's goroutine.** The track enters the
  intermediate state **`AwaitingMerge`** and its **goroutine returns** — it is
  *not* suspended and cannot be resumed; the track object is **retained** as a
  record (`evAwaiting` tells the instance to keep it as *awaiting* — neither active
  nor ended). It is **not** marked `Merged` yet: until the join fires, which
  arrival is the survivor is unknown.
- **The completing arrival is the survivor.** Under the node mutex it has
  collected the awaiting tracks' ids. It **first completes the join** — declaring
  the merge (`evMerged`) so the loop flips each awaiting track to **`Merged`** (its
  token becomes `Consumed`) — **before** the node runs (§2.5: synchronization
  settles before execution). It **then** executes the join node and
  continues/forks on the outgoing flows.

No new track is created at a join — the continuation **rides the completing
arrival** (ADR-001's 1:1 track:position discipline holds). Which arriving track
survives is simply whichever token completes the set; BPMN requires only one
token out per outgoing flow.

**Convergence is not a parent edge.** A token reaching a join has *many*
predecessors (every branch that converged), but a token records a **single**
parent (its fork origin). The merge therefore does **not** re-parent the survivor
or fold the absorbed tracks into its lineage — doing so would make the survivor
claim a track it spawned as its own parent, a cycle that breaks history
reconstruction. Convergence is instead represented by each absorbed track's own
terminal (`Consumed`) entry at the join node; the survivor keeps its creation
lineage intact.

**Race-safety.** In one execution scope only the survivor executes the join node.
Survivors of different scopes may execute it at once, so `Exec` changes nothing on the
node. The arrival state is node-local under the node's mutex and
per-instance ([ADR-009](ADR-009-per-instance-node-graph.md)) — never raced
across tracks or instances. (The cross-instance shared-node race an earlier draft
deferred to a persistence ADR is already resolved by ADR-009.)

The concrete protocol — the events a track sends the loop, how a track decides
what to do at a node, and the state/rendezvous diagrams — is §2.7.

**The history shows where a token went.** In the history that a host reads, the path
of an absorbed track names the survivor (`MergedInto`). This edge points forward, from
the absorbed track to the one that went on, so it adds no parent and makes no cycle. A
token that is consumed as a trailing one (§2.10.1) joined nothing and names none.

#### 2.4.1 Each execution scope has its own arrival state

All iterations of a Sub-Process, and all its runs, share its join nodes. Such a node
therefore keeps its arrival state apart for every **execution scope**
([ADR-023, §2.1](ADR-023-sub-process-and-call-activity.md)): the root scope of the
instance, and the scope of every single run of a Sub-Process. Such a run is a pass or an
iteration, a run of a plain Sub-Process or a Transaction, or a run of an Event Sub-Process
handler, of which several may go on at once.

- **An arrival counts only in the scope of its token.** Branch A of one iteration and
  branch B of another never complete a join together.
- **The state ends with its scope**, however the scope ends: its work is done, a
  Terminate End Event or a completion condition ends it early, it is canceled, or it
  fails. The next pass begins with an empty join that has not fired, also where it
  opens its scope under the same path.
- **A token of a scope that is over leaves no mark.** Such a token may still be on its
  way to the join when its scope ends. It is withdrawn and counts in no other scope.
- **An interrupting Event Sub-Process** doesn't end the scope that it interrupts, but the
  tokens that wait at the joins of that scope are withdrawn, and their marks with them.
- **A firing takes one token of each incoming flow that has one**, the one that came first
  (BPMN §13.4.1, §13.4.3, §13.4.5). If more have come by one flow, the others stay. After it
  the join decides anew (§2.10.1), so a cycle of sequence flows can pass it as often as it
  goes round.
- **A token that is left at a Parallel join fails the instance.** The question is asked when the
  scope would end because nothing holds it any more: no running step, no waiting event, no child
  scope and no incident. No token can complete the join then. The scope doesn't end as
  completed, because the steps behind the join have been left out: the instance fails with an
  error that names the join and the flows that have brought no token. No incident is opened,
  because there is no step to retry. BPMN §13.4.1 lets a Parallel gateway throw no exception, so
  this is an engine choice: by the standard the instance would wait forever. A scope that is
  ended early, by a Terminate, an Error or a Cancel End Event, by a completion condition or by
  an interrupting boundary event of its Sub-Process, drops such a token without an error.
- **A survivor stays the survivor.** If it fails in an Inclusive or a Complex join, because a
  condition of an outgoing flow can't be evaluated or no flow is selected, a retry of its incident
  ([ADR-036, §2.3](ADR-036-incidents-and-fault-tolerance.md)) executes the node and
  doesn't arrive at the join again.

> Example. A Sub-Process of three iterations forks into A and B, joins them and runs the
> step C. C runs three times, with a Parallel join, an Inclusive one and a Complex one that waits for
> both flows, and with every kind of iteration.

A restart keeps this state:
[ADR-033, §2.10](ADR-033-persistence-and-state.md).

### 2.5 Node-execution contract — a single Execute

A node's responsibility is to **execute**: produce its outgoing tokens (a
gateway's routing) or perform its activity. Synchronization (§2.4) is a separate
concern the synchronizing node settles **before** it executes — via its `Arrive`
step, not through pre-/post-execution hooks — so the node-execution contract
collapses to a **single Execute step**. The earlier
pre-/post-execution hooks (a node "prologue" and "epilogue") existed when nodes
drove flow control; under track coordination they are redundant and are
**removed**. The concerns they were used for move to the layer that owns them:

- A catch/receive node's **subscription** to a message/signal is owned by the
  event & subscription machinery (ADR-006), which suspends and later resumes the
  track; the node's Execute consumes the delivered event. It is not a node
  prologue/epilogue.
- A human task's **registration** for interaction is part of executing that task
  (its Execute registers, then awaits the outcome), not a separate hook.

Where this contradicts the current node interface, the implementation removes the
hooks and relocates their logic — the concept leads, the code follows.

### 2.6 Token consumption stays narrow

Tokens are consumed only at End Events and Terminate, as the absorbed tokens of a
synchronizing join (§2.4), as the **trailing tokens** of a Complex join (§2.10.1 — a
discriminator / partial join ignores the arrivals past the activating one), and on
withdrawal. A non-synchronizing merge never consumes tokens.

### 2.7 Track ↔ Instance coordination (mechanics)

A track runs autonomously in its own goroutine, advancing node by node. At each
node it asks the node what to do; only a **synchronizing join** changes the
track's course. The Instance's single event-loop goroutine owns **lifecycle
bookkeeping** — the track registry and the awaiting/ended accounting; it is told
about lifecycle changes through events but does **not** decide synchronization.
Events flow track → loop — notifications; the loop never blocks waiting for a
reply. The one twist is a **parked** track: it suspends *itself* right after
notifying and waits for the loop's later resume signal (§2.10 / §2.11).

| Event (track → loop) | Raised when                                                                                 | Loop does                                                                           |
| -------------------- | ------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------- |
| **spawn**            | a fork activated extra outgoing flows                                                       | creates + registers one track per extra flow                                        |
| **awaiting**         | a **Parallel** join arrival did not complete it, and the track's **goroutine returned**       | records the track as *awaiting* — neither active nor ended; the track object is kept |
| **parked**           | a **reachability** join arrival (OR §2.10 / Complex §2.11) did not complete it, and the track **suspended its goroutine** on a resume channel | records the track as *awaiting-sync*; its goroutine stays alive (still counted) until the loop **wakes** it — resume as survivor, or consume as merged |
| **merged**           | the completing track declares the absorbed tracks (by id)                                   | the loop resolves the ids and flips each to `Merged`, removing them from *awaiting* |
| **ended**            | the track terminated (end event, canceled, failed)                                          | deregisters it; when none remain active or awaiting, completes the instance         |

**What drives each event — uniform structural rules, not the node.** A track does
**not** ask the node "what event should I fire". It derives events from structure,
and only **one** question is node-specific:

- **Fork** is driven by how many flows `Exec` returns. For **any** node the track
  continues on one activated flow and emits `spawn` for the rest. The node
  controls only the *count* (Exclusive returns one → no fork; Parallel and an
  uncontrolled activity-split return all → fork). A Task forks
  in the same way over the flows that §2.13 selects — there is no node-type-specific
  fork logic.
- **Merge** is **only** a synchronizing-join concern. A non-synchronizing merge —
  a Task, an intermediate event, or an Exclusive gateway reached by more than one
  incoming flow — is **pass-through**: each arriving token executes the node
  independently and continues, with **no event and no consumption** (BPMN's
  uncontrolled merge = implicit Exclusive).

**How a track decides what to do at a node.** At node N the track asks the single
node-specific question: does N implement `SynchronizingJoin` **and** have more
than one incoming flow? If not, it executes N locally (a normal node, a split, or
a non-synchronizing merge). If so, it calls **`N.Arrive(its incoming flow)`** —
atomic under N's mutex (§2.4) — which returns one of exactly two answers: *stop
and wait* → park (a **Parallel** join enters `AwaitingMerge` and the goroutine
**returns**; a **reachability** join — OR §2.10 / Complex §2.11 — enters
`AwaitSync` and the goroutine **suspends** on a resume channel); *execute* →
proceed as the survivor.

```mermaid
flowchart TD
    A[Track positioned at node N] --> B{"N is a synchronizing join AND<br/>has more than one incoming flow?"}
    B -- no --> C["Execute N locally<br/>(normal node, split, or non-synchronizing merge)"]
    B -- yes --> E["Call N.Arrive(incoming flow)<br/>(atomic under N's mutex)"]
    E --> F{Join complete?}
    F -- no --> G["Enter AwaitingMerge, emit evAwaiting,<br/>goroutine returns (token still Alive)"]
    F -- yes --> H["Complete the join: emit evMerged (loop flips<br/>awaiting tracks to Merged); then execute N (survivor)"]
    C --> D[Continue / spawn on N's outgoing flows]
    H --> D
```

**Synchronizing-join rendezvous** — two branches converge on join `J`; the
*completing* (second) arrival survives, the first is absorbed:

```mermaid
sequenceDiagram
    participant A as Track A
    participant J as Join node J
    participant L as Instance loop
    participant B as Track B
    A->>J: Arrive via flow fa (under J mutex)
    Note over J: record fa, not complete
    A->>L: evAwaiting
    Note over A: enter AwaitingMerge, goroutine returns
    B->>J: Arrive via flow fb (under J mutex)
    Note over J: record fb, complete, hand back awaiting set
    Note over B: declare merge of A (loop flips A to Merged)
    B->>L: evMerged with merged A
    Note over B: now execute J, then fork
    B->>L: spawn extra outgoing
    Note over B: continue on first outgoing flow
```

Which branch arrives first is immaterial — J's mutex serializes the arrivals, so
whichever token *completes* the set is the survivor.

**Track lifecycle** — `AwaitingMerge` (Parallel) is intermediate: the goroutine
has already returned; the track object is retained as a record until the join
fires. A **reachability** join (OR/Complex) instead uses `AwaitSync`: the
goroutine is **suspended, not returned**, and the loop **resumes** it when the
join fires (§2.10 / §2.11):

```mermaid
stateDiagram-v2
    [*] --> Running
    Running --> AwaitingMerge: Parallel join arrival, not completing (goroutine returns)
    Running --> AwaitSync: reachability join arrival, not completing (goroutine suspends)
    Running --> Ended: End event or completing arrival finishes
    Running --> Canceled: context cancel
    Running --> Failed: execution error
    AwaitingMerge --> Merged: join fires (loop flips)
    AwaitSync --> Running: join fires, this track is survivor (loop wakes + resumes)
    AwaitSync --> Merged: join fires, this track absorbed (loop wakes + flips)
    Merged --> [*]
    Ended --> [*]
    Canceled --> [*]
    Failed --> [*]
```

J's mutex makes arrival atomic, so exactly one arrival per join completes the set
and becomes the survivor; the rest enter `AwaitingMerge` (Parallel — their
goroutines have returned) or `AwaitSync` (reachability joins — their goroutines
are suspended) and are flipped to `Merged` when it fires. No track is created at a join; the continuation rides the
completing arrival (§2.4).

**Forking on the outgoing flows** (unchanged from ADR-001, §4.4). After a node's
`Exec` returns the activated outgoing flows, the track **continues on one itself**
— preferring a flow that loops back to the same node (a cyclic/self flow) if one
exists, otherwise the first — and emits **spawn** for the remaining flows, one new
track each. Parallel split feeds this with **all** outgoing flows (§2.2); the
mechanic is otherwise the same as any fork.

**Mixed gateway (N incoming *and* M outgoing).** BPMN permits one Parallel
gateway to both converge and diverge. This needs **no special machinery** — it is
the join half followed by the fork half on the **one surviving track**: the
completing arrival joins (emits `evMerged`), executes the node (`Exec` returns all
M outgoing), then forks (continues on one, emits `spawn` for the rest). So the
instance receives **`evMerged` then `spawn`** consecutively from the same
goroutine; the loop applies them FIFO (merge bookkeeping, then track creation).
The survivor stays **active across both events** — it never ends between them — so
the instance cannot prematurely complete; net, N tokens are consumed and M
produced (N−1 merged + survivor → survivor + M−1 spawned).

### 2.8 Exclusive split — data-based exclusive choice (first matching condition)

A diverging **Exclusive** gateway routes the arriving token to **exactly
one** outgoing flow — the data-based exclusive choice (§13.4.2, Table 13.2):

- The outgoing flows carry **condition expressions**, evaluated **in declared
  order**. The **first** condition that evaluates `true` selects that flow, and
  **no further conditions are evaluated** (short-circuit).
- If **no** condition is `true`, the token takes the **default** flow (the
  gateway's `default` attribute, §13.4.2).
- If no condition is `true` **and** there is no default flow, the gateway **fails**
  with an exception (§13.4.2) — an unroutable token is a modelling error, never a silent
  drop. What follows a failed node is decided in
  [ADR-036, §2.1](ADR-036-incidents-and-fault-tolerance.md).
- **Order is significant**: model authors express branch priority through the
  ordering of the gateway's outgoing flows (§13.4.2 engine note).

This is the per-type split rule §2.1 anticipates and the counterpart of the
Parallel split (§2.2): where Parallel returns **all** outgoing flows, Exclusive
returns **exactly one**. It therefore feeds the §2.7 fork mechanic with a single
flow — the surviving track continues on it and emits **no `spawn`** (no fork).
The Exclusive **merge** needs nothing new: it is the non-synchronizing
pass-through already decided in §2.3/§2.7 — each incoming token fires the gateway
independently, with no waiting and no consumption (BPMN's uncontrolled merge =
implicit Exclusive). So a *mixed* Exclusive gateway (N incoming, M outgoing) is
simply pass-through-per-arrival followed by the choose-one split, with no
synchronization.

The conditions are the standard's `FormalExpression` on the sequence flow,
evaluated against the instance's data. The **evaluation mechanics** — which
expression engine runs them, the data scope they read, how an evaluation error is
surfaced, and how a conditionless non-default flow is treated — are the
accompanying SRD's to pin (code-grounded); this ADR fixes only the **selection
rule** above, standard-grounded.

### 2.9 Inclusive split — fork every matching condition

A diverging **Inclusive** gateway routes the token to **every** outgoing
flow whose condition is `true` — one or more branches (§13.4.3, Table 13.3):

- All outgoing conditions are evaluated (no ordering guarantee); a token is
  produced on **each** flow whose condition is `true`.
- If **no** condition is `true`, the token takes the **default** flow.
- If no condition is `true` and there is no default, the gateway **fails**
  (§13.4.3), as in §2.8.

It is the §2.1 per-type split that sits between Parallel (all flows,
unconditional — §2.2) and Exclusive (exactly one — §2.8): Inclusive returns the
**conditionally-true subset** (≥1). Once the subset is chosen it feeds the §2.7
fork mechanic unchanged — the surviving track continues on one, `spawn` for the
rest. Evaluation mechanics are the SRD's (as §2.8).

### 2.10 Inclusive (OR) join — the synchronizing merge

The converging Inclusive gateway is the **synchronizing merge** (WCP-7):
it waits for every missing flow by which a token *could still* come, then fires once. It is a
synchronizing join (§2.3/§2.4) with a **non-local completion rule**: its decision looks at
the tokens of its whole execution scope and not just at its own incoming flows. The Complex
join does so too (§2.11).

**Normative rule (§13.4.3, Table 13.3).** The join activates if and only if at least one
incoming flow has a token **and**, for every directed path (not visiting the join)
from a token-bearing flow to an *empty* incoming flow of the join, there is *also*
a path from that token to an already-*marked* incoming flow, which doesn't visit the join
either. On firing it consumes
one token per marked incoming flow, evaluates all outgoing conditions and forks
the true subset (default/exception per §2.9) — a §2.10 join immediately followed
by a §2.9 split on the survivor.

The diamond, and the decision the join makes on every arrival and whenever a token leaves a node:

```mermaid
flowchart LR
    s((start)) --> S{OR-split}
    S -->|cond| A[branch A]
    S -->|cond| B[branch B]
    S -->|cond| C[branch C]
    A --> J{OR-join}
    B --> J
    C --> J
    J --> e((end))
```

```mermaid
flowchart TD
    ev[a token arrives at the join,<br/>or a token of its scope leaves a node] --> mark[mark the arriving flow, if any]
    mark --> any{has any token arrived?}
    any -->|no| rest([nothing to decide])
    any -->|yes| allq{every incoming<br/>flow marked?}
    allq -->|yes| fire([FIRE: merge once, then split the outgoing])
    allq -->|no| reach{can any live token still reach<br/>an un-marked incoming flow?<br/>backward over the static graph,<br/>conditions ignored, cycle-guarded}
    reach -->|yes| wait([wait — keep the arrivals parked])
    reach -->|no| fire
```

**Engine realization (gobpm choice — conservative, two-tier, re-evaluated on token
death).** The spec's refinement clause is rarely material; gobpm realizes the
practical, conservative form Camunda 7 proves out (internal analysis: *Camunda 7 —
Inclusive Gateway join*), with one deliberate improvement over it:

- **Two-tier activation.** *Fast path* — a token has arrived on **every** incoming flow → fire,
  no analysis, also while one more token is on its way. *Slow path* — a **reachability** test
  over the static per-instance node graph (ADR-009): if **no** active track can still reach an
  un-marked incoming flow of the join, fire; otherwise wait. Concretely it walks **backward**
  from each un-marked incoming flow toward the start — that flow is still reachable if a live
  token sits anywhere on its backward closure (the walk short-circuits on the first one and
  never crosses the join). The walk is **cycle-guarded** (a visited-set, so cyclic models can't
  hang the decision) and **ignores flow conditions** (a token's future condition outcomes are
  unknowable at decision time, so it is treated as able to traverse any structural path). This
  is the conservative *single*-reachability-per-track form, not the spec's two-path refinement
  clause. It never fires too early, but it may wait where the standard lets the join fire, and
  two joins that wait for each other's tokens then wait for good (§4).
- **Only tokens of the same execution scope count.** A token of another iteration, or
  of the parent scope, can't reach the join: a sequence flow doesn't cross the boundary
  of a Sub-Process (BPMN §7.6.1). A token inside a nested Sub-Process counts through the
  token that waits on the Sub-Process node in the scope of the join. The same tokens
  decide whether an arrival is still in transit (below).
- **A token also moves without a sequence flow in two cases, and the walk follows both.**
  A boundary event is reached from the activity that it is attached to: as long as a token
  is on the activity, the event may still send one to the join. A Link catch is reached
  from every Link throw of its name ([ADR-006, §2.8](ADR-006-events-and-subscriptions.md)).
  BPMN speaks only of paths of sequence flow (BPMN §13.4.3), so the boundary event is an
  engine choice, and it errs toward waiting too.
- **A token whose step has failed still counts** while its incident is open: the join
  waits for the retry. It counts after *Give up* too, because a dead-lettered incident
  still holds its scope ([ADR-036, §2.6](ADR-036-incidents-and-fault-tolerance.md)). After
  *Resolve* or a retry that succeeds the token goes on, and there is no moment at which it
  doesn't count. Only an incident that a handler has overtaken is a death like any other.
- **Re-evaluated on token death, not only on arrival.** The completion rule is
  re-checked both when a token **arrives** at the join **and** when any track
  **dies** (ends / is canceled / is merged elsewhere) — a death can remove the last
  token that could still reach an un-marked flow. A token that moves on can do the same:
  an activity that has ended takes its boundary events with it. So the rule is re-checked
  whenever a token leaves a node, and not before all tokens of a fork are there. A token
  that has come to an End Event is asked about when it has ended there: the event may end
  the whole scope (Terminate, Error, Cancel), and then the join has nothing to decide.
  After a Cancel the joins of the Transaction aren't asked while it is compensated; a join
  inside of a compensation handler is. In
  Camunda 7 the join is checked *only* on arrival, so an interrupted awaited branch hangs
  the join **forever**. Here it fires without another arrival.
- **Per-incoming-flow marking** (not a per-gateway token count), so the rule is correct in
  every round of a cycle (§2.10.1).
- **Ownership stays §2.4.** The join owns its arrival state under its **per-node
  mutex**; arrivals are atomic. The only widening is that its completion rule reads
  the **positions of the live tokens of its scope** (supplied by the loop) — the node still
  owns the *decision*, it just consults a wider marking than Parallel's local count. The
  loop notes an arrival when the token has parked. So an arrival, a firing and the choice
  of the trailing tokens (§2.10.1) follow one another, and none happens within another.

**Park-and-resume.** This is the one capability a plain (Parallel) join does not need. A
Parallel arrival either completes the join and continues, or its token waits there without a
goroutine; nothing has to be woken. An OR-join can complete with **no further arrival** (the
death case), so a token that arrives but cannot yet complete the join must **park** — it
suspends in place, still counted as a live token holding its position, neither ended nor
absorbed — until the engine's re-check settles its fate. The engine re-checks an awaiting join
on **two triggers**: every later **arrival** at it, and every token of its scope that **leaves a
node** (above). When the check completes the join, the engine wakes the tokens that the firing
takes (§2.4.1): one **resumes** as the survivor, the others are **consumed** (merged). A token
that the firing doesn't take stays parked. A token already **in transit onto** the join (on an
incoming flow but not yet registered) is an imminent arrival and **defers** the check until it
registers, so a sibling about to mark a flow is never raced into a premature fire. A survivor
that still stands on the join, also with an incident, defers the next check in the same way:
nobody knows yet where it goes.

```mermaid
sequenceDiagram
    participant T as arriving token
    participant J as OR-join
    participant E as engine loop
    T->>E: park (suspend, still a live token)
    E->>J: arrive — mark this incoming flow
    alt it has brought the last missing flow
        E-->>T: resume as survivor (last-in), the others that the firing takes are consumed
    else must wait
        Note over E: re-check on every later arrival AND whenever a token leaves a node
        E->>J: a death left no live token able to reach an un-marked flow
        E-->>T: the first-in resumes as survivor, the others that the firing takes are consumed
    end
```

**Firing & the survivor.** An **arrival** that completes the join is the
**survivor** — the completing arrival (**last-in**) continues straight on, consumes
the marked tokens, then executes and forks the outgoing subset (§2.9), exactly like
Parallel. That is so when it has brought the last missing flow. In every other firing the
loop has found that nothing more can come, and it **promotes the earliest-arrived token**
(**first-in**) of those that the firing takes; the rest of them are consumed. Which token
goes on doesn't change where it goes: one token leaves the join either way. The history shows
which one it was.

#### 2.10.1 Rounds: a join that has fired begins anew

A cycle of sequence flows brings tokens to the same join again. A join therefore has
**rounds** in one execution scope: a round ends when the join fires, and the next one begins
at once. A token that comes after the firing counts in the next round.

**The Parallel and the Inclusive join need no more than that.** An Inclusive join fires only
when no token can bring a missing flow any more. What comes later comes by a flow that has
already brought a token, or it has gone round a cycle from the join itself. By the standard this
is a new activation (BPMN §13.4.3), so the token takes part in the next round. Tokens that a
firing has left waiting are the first ones of that round, and the join is asked about them as
soon as the survivor has left it.

**A Complex join fires before all have come**, so tokens of the round that has ended may still
be on their way. With a Discriminator these are the slower branches. Such a token is
**trailing** for this join, and the join has to swallow it.

- **Which tokens are trailing** is decided at the firing, by the walk of §2.10. A token of the
  scope is trailing if it can still reach a flow that has brought nothing in this round, and can
  reach none that has. A token that can reach both isn't: it may stand before the branches part
  and start all of them anew. An exclusive choice between two branches looks the same to the
  walk, so a slow token before one may fire the join once more. The question about the two ways
  is that of BPMN §13.4.5, which asks it to find out for which flows the gateway still waits;
  gobpm asks it once, at the firing, for every token. The tokens that the firing takes aren't
  trailing for this join, and neither are those that the survivor forks.
- **The join consumes a trailing token** when it comes, whichever round goes on by then. It
  marks no flow and fires nothing.
- **A trailing token hands this on** to every token that comes from it by a fork or by a
  boundary event, also to each of a boundary event that repeats. A token that goes on from
  another join is trailing only if all tokens that this firing took are, its own included:
  one that counts must not be lost because it has met one that doesn't.
- **The next round doesn't wait for a trailing token**: the walk leaves it out.

```mermaid
flowchart LR
    s((start)) --> S{{fork}}
    S --> A[A]
    S --> B[B, slow]
    A --> J{"Discriminator, 1 of 2"}
    B --> J
    J --> C[C]
    C --> X{again?}
    X -->|yes| S
    X -->|no| e((end))
```

> Example. A comes, the join fires, and B is trailing: it can reach only the flow that has
> brought nothing. C runs and leads back to the fork, so A and B run a second time. The B of
> the first round comes now and is consumed. The A of the second round fires the join again.
> With three rounds C runs three times.

**Engine choice.** By the standard a Complex gateway has a second phase after the firing: it
waits for a token on every flow that has brought none, unless none is expected, consumes them,
may send tokens to its outgoing flows once more, and only then begins anew (BPMN §13.4.5). gobpm
doesn't wait for them and sends nothing out, so a model whose outgoing conditions ask for the
phase can't be run as it is meant. The phase looks at the flows and not at the tokens. A
Discriminator may stand at the head of a cycle: the process enters it by one flow, and the cycle
comes back by the other. The token that went on is then the one that the gateway waits for, and
it is swallowed when it comes back.

**Rounds that overlap behind the fork aren't told apart.** A token doesn't say to which round it
belongs, in the standard as well as here. Let A1 and B1 of one round and A2 and B2 of the next
one be on their way at the same time. A1 fires a Discriminator, and both B are trailing. A2
fires it again, so C runs twice, as it should. But gobpm consumes every trailing token, where
the standard consumes one for each flow: if A2 goes elsewhere, the second round fires nothing
here, and by the standard the second B fires it. In the same way a Partial Join counts A1 and
B2 together.

### 2.11 Complex gateway — activation-driven synchronizing join (discriminator / partial join)

The Complex gateway is the general synchronizing gateway: it fires on its **own, gateway-level
condition**, not only on flow conditions. It is **required by Process Execution Conformance like
every other gateway**: §13.4.5 gives it a complete operational semantics, and BPMN 2.0.2 §2.3.1
obliges a conformant tool to "fully support and interpret the operational semantics" — there is
no subset to sit above. It also expresses patterns the other four cannot: the **Structured
Discriminator** (WCP-9) and the **Structured Partial Join** (WCP-30). The blocking variants
(WCP-28, WCP-31) hold a new round back until the old one has ended, and gobpm doesn't (§2.10.1).
This is why it is *valuable*, not why it is *optional*.

> **Corrected in v.5.** v.1–v.4 described this gateway as "an explicit extension
> above the Common Executable Subclass (conformance §2.1.3)". Both halves were
> wrong. There is no §2.1.3, and the Common Executable Subclass is a sub-class of
> Process **Modeling** Conformance (§2.2.1) — for tools that *emit* executable
> models, mandating XML Schema, WSDL and XPath — never this engine's target. The
> gateway was required all along. Behaviour is unchanged: this version corrects
> the justification, not the contract.

**Normative model (§13.4.5).** Each incoming gate carries an `activationCount` (tokens
on that flow); the gateway has an `activationExpression` — a Boolean over those counts
(e.g. `x1 + … + xm ≥ 3`), optionally over process data — and runs a **two-phase**
machine: *waitingForStart* (when the expression turns true, consume the arrived
tokens, evaluate outgoing conditions, emit the true subset / default) →
*waitingForReset* (wait for the trailing tokens — with the **Inclusive graph-reachability**
cutoff for ones that can no longer arrive — consume them, evaluate the outgoing conditions
once more, emit what they select, if anything, then re-arm). Diverging, it behaves as the
Inclusive split.

```mermaid
flowchart LR
    A[A] --> X{"Complex join<br/>fire when an activation triple is met"}
    B[B] --> X
    C[C] --> X
    X --> k((continue))
```

**Engine realization (gobpm choice — activation as guarded count-thresholds).**

- **Diverging** Complex = the Inclusive split (§2.9): fork the conditionally-true
  outgoing subset (default / exception as §2.9).
- **Converging** Complex = a **synchronizing join driven by an activation rule** — a
  disjunction of **triples** `(condition, count, requiredFlows)`:
  - **`condition`** — an optional data guard: an ordinary flow-style expression over
    **process data** (absent = always true). It reads what the condition of an outgoing
    flow of the gateway would read: the data that is visible in the execution scope of
    the join;
  - **`count`** — how many incoming flows must have arrived (the total);
  - **`requiredFlows`** — an optional set of incoming flows that must be **among** the
    arrived.

  The gateway **fires when some triple is satisfied**: its `condition` holds, `arrived
  ≥ count`, and every `requiredFlows` gate has arrived. The bare threshold "N of M" is
  the degenerate triple `(—, N, ∅)` — **N = 1** the Discriminator, **1 < N < M** the
  Partial Join, **N = M** waits for every flow, as a Parallel join does; a guard makes the threshold
  data-dependent; `requiredFlows` pins specific gates ("the CFO branch must be one of
  the two").

  > **Engine note — activation as a disjunction of guarded count-thresholds, not a
  > count-expression.** gobpm does **not** realize §13.4.5's `activationExpression` by
  > injecting per-gate `activationCount`s into the expression's namespace — that would
  > force reserved variable names that collide with process variables. Instead the
  > activation is **structured**: each triple's data `condition` stays a pure
  > process-data expression, while the **count** and the **gate identities**
  > (`requiredFlows`) live in the triple itself, never in the expression. The data
  > namespace is untouched (no reserved names, no prefixes), and the rule still covers
  > count thresholds, data-aware activation, and per-gate
  > requirements. It omits two shapes: a *non-monotonic* count (e.g. "exactly
  > 2"), which §13.4.5 itself steers modelers away from to avoid oscillation, and a count
  > of several tokens on one flow, because a triple counts flows. The
  > standard's `activationExpression` is documented above and remains the reference.

- **Reuses §2.10 wholesale.** The converging Complex gateway is a synchronizing join
  (§2.4): it **parks** non-completing arrivals and the engine **re-checks it on every
  arrival and whenever a token of its scope leaves a node** — the same park/resume + reachability machinery as
  the OR-join. Only the **completion rule** differs. Let `arrived` = the incoming
  flows that have delivered a token and `reachable` = the un-marked incoming flows
  still reachable by a live token (the §2.10 backward test):

```mermaid
flowchart TD
    ev[a token arrives at the join,<br/>or a token of its scope leaves a node] --> any{has any token arrived?}
    any -->|no| rest([nothing to decide])
    any -->|yes| fq{"some triple satisfied?<br/>cond AND arrived ≥ count AND required ⊆ arrived"}
    fq -->|yes| fire([FIRE — the latest token that it takes survives, fork the outgoing subset])
    fq -->|no| dead{"every triple dead?<br/>count unreachable, or a required gate unreachable"}
    dead -->|yes| abort([ABORT — activation unsatisfiable, throw and fail the instance])
    dead -->|no| exh{"can no missing flow be reached?"}
    exh -->|yes| nomatch([THROW — arrivals exhausted, no activation matched])
    exh -->|no| wait([wait — park the arrivals])
```

  - **Fire** when some triple is satisfied (`condition` true, `|arrived| ≥ count`,
    `requiredFlows ⊆ arrived`): of the tokens that the firing takes the latest one is the
    **survivor** (last-in), and the others are consumed. It then executes and forks the outgoing
    subset (flow conditions, default and exception of §2.9). The join fires once, also if
    several triples are satisfied.
  - **Abort** when **every** triple is **dead** — provably never satisfiable:
    `|arrived| + |reachable| < count` (its count can never be reached) **or** a
    `requiredFlows` gate is neither arrived nor reachable (a mandatory gate can never
    come). The gateway then **throws** and fails the instance instead of blocking
    forever — the OR-join death-trigger anti-hang (§2.10) applied to the activation
    rule. Every count is a `≥` threshold (monotonic) and gate-reachability is
    structural, so what the test calls dead can't fire any more. A triple may stay
    alive a while longer than it could: a token before an exclusive choice counts for both of
    its branches until it has taken one.
  - **Exhaustion no-match** — when no missing flow can bring a token any more (`reachable`
    empty) and no triple whose flows are there has a `condition` that holds, the gateway
    **throws** "arrivals exhausted, no activation matched". One more token on a flow that has
    one doesn't put this off. A guard is asked again whenever the join is asked. Data alone
    doesn't ask it: a value that is written counts at the next arrival or departure, and after
    the last one it comes too late.
  - **A guard is evaluated only when the flows of its triple are there**, in the order of the
    triples, until one fires. So an error in the guard of a triple that can't fire yet does
    no harm.
  - **A join that can't fire fails the instance**, whether by abort, by exhaustion or
    because a `condition` can't be evaluated. It opens no incident: the join has not
    fired, so there is no token whose step could be retried.
  - **Wait** otherwise: the arrival parks.

- **After a firing** §2.10.1 applies: the join consumes its trailing tokens and begins a new
  round at once.

**Validation — every triple is bounded.** For each triple: `1 ≤ count ≤ M` (M = the
gateway's incoming-flow count — `count < 1` would fire on nothing, `count > M` is
unsatisfiable from the start), `count ≥ |requiredFlows|` (cannot demand more specific
gates than the budget allows), and every id in `requiredFlows` is an actual incoming
flow. `count ≥ 1` and the `count ≥ |requiredFlows|` check run when the gateway is
built; **`count ≤ M`** and the flow-id membership are checked at **process validation
(registration)**, once the incoming flows are linked — a process with an out-of-range
activation rule is **rejected, not run**. At least one triple is required.

**Scope.** The converging activation join (firing, abort, exhaustion no-match, the rounds
of §2.10.1), the §2.9 diverging split, and the activation validation are the **whole**
Complex gateway. The attribute `waitingForStart` of the standard isn't offered to the
conditions: without a second phase it would always be true.

### 2.12 Event-Based gateway (deferred choice)

The Event-Based gateway is a **deferred choice** (WCP-16): a pass-through on its
incoming side that, instead of evaluating data conditions, **waits for one of several
events** and routes by **which event happens first**
(`bpmn-spec/semantics/gateways.md` §13.4.4, Table 13.4 — "choice of outgoing branch is
**deferred** until one of the subsequent Tasks or Events completes"). Its arms are
intermediate **catch events** (Message, Timer, Signal, Conditional) or **Receive
Tasks** (the spec's "Events/Tasks following an Event Gateway", §10.6.6). Two
configurations exist — `eventGatewayType` **Exclusive** (default) and **Parallel**. The
**Exclusive** choice may sit **mid-flow** or **at process start**; **Parallel** is
**start-only** — an instantiation construct (§2.12.3), used with `instantiate=true`.

#### 2.12.1 The gate is the subscriber and the router (the core mechanic)

The whole gateway reduces to one idea: **the gate itself owns the wait.** When the
gate activates, *it* subscribes to **every arm's** event — the gate is the single
event receiver for all its arms. The token **does not leave the gate** onto any arm; it
stays at the gate until an event fires (Table 13.4 — the branch is *deferred*, so no
branch is taken, hence no token is produced on one, until a completion). On a fire the
gate **routes** the event into the winning arm: it hands the event to that arm's own
catch/receive behaviour (the arm binds its message/payload exactly as a standalone
catch event or Receive Task would), then lets the single token continue **down that
arm's path**.

```mermaid
sequenceDiagram
    participant L as instance loop
    participant G as event-based gate (subscriber)
    participant H as event delivery (ADR-006)
    participant A as winning arm (catch/receive)
    L->>G: token arrives — activate
    G->>H: subscribe arm-1, arm-2, arm-3
    Note over G,H: token rests at the gate, no arm holds a token
    H-->>G: arm-2 event fires
    G->>A: route the event into arm-2's catch/receive behaviour
    G->>H: unsubscribe arm-1, arm-3 (Exclusive)
    G->>L: advance the token onto arm-2's path
```

**No token ever sits on an arm, so there is nothing to "withdraw".** An arm is a catch
event or Receive Task **with an outgoing flow**; a token there would have to leave via
that flow — by the termination rule a token only ever rests at a node with **no**
outgoing flow (`bpmn-spec/state-machines/process-lifecycle.md` — "all tokens MUST reach
an end node (a node with no outgoing sequence flows)"). So the losing arms never
receive a token; the gate simply **drops their subscriptions**.

> **Engine note — the spec's `Ready → Withdrawn` is subscription bookkeeping, not a
> token.** The standard describes the arms as activities that go `Inactive → Ready` when
> the gate fires and, for the losers, `Ready → Withdrawn`
> (`bpmn-spec/semantics/gateways.md`, "Race-withdrawal interaction with Activity
> Lifecycle"). gobpm realizes that lifecycle on the **gate's subscription set**:
> *armed* = the gate holds that arm's subscription, *withdrawn* = the gate dropped it.
> There is no arm token and therefore **no withdrawn-token producer** — the
> `TokenWithdrawn` token-state reserved for this gateway is **retired** (an earlier
> guess that the race would mint loser tokens; it does not). If race-losers ever need
> to be visible in the instance history, that is a node-level "armed-but-not-taken"
> record, decided by the observability slice — never a token.

#### 2.12.2 Exclusive (default) — first event wins

The first arm to fire is the choice: the gate emits **one** token onto that arm's path
and drops every other subscription. Because the gate is a single subscriber feeding the
instance's serialized event intake, the race is **loop-owned** — the loop processes
fires one at a time and the first it processes wins; a sibling event that arrives a hair
later finds its subscription already gone (the same single-writer discipline as the
synchronizing joins, §2.4/§2.10/§2.11). One token in, one token out; the alternatives
were never tokens.

#### 2.12.3 Parallel — an instantiation construct (start-only)

Per the spec the **Parallel** configuration exists **only at process start**: every
`eventGatewayType=Parallel` mention is tied to instantiation
(`bpmn-spec/semantics/gateways.md` — "*If used at Process start* with
`eventGatewayType=Parallel`…"; `state-machines/process-lifecycle.md`), and the mid-flow
§13.4.4 text describes only the Exclusive race (§2.12.2). **There is no mid-flow Parallel
event gateway** — a mid-flow event gateway is always the Exclusive deferred choice. The
Parallel instantiator is detailed in §2.12.4.

Its completion semantics is a **completion gate, not a barrier** (verified against the
BPMN PDF — §10.6.6, §13.2). The first event creates the instance and its path proceeds;
the other events stay armed and **each subsequent path proceeds as its own event
arrives**; only the instance's **completion** waits for all of them (§10.6.6: when the
first event instantiates, "the other Events … are not disabled … still waiting and are
expected to be triggered before the Process can normally complete"; §13.2: a "Process
instance completes only if all Events that succeed a Parallel Event-Based Gateway have
occurred"). No arm is held back waiting for its siblings.

#### 2.12.4 At process start — the instantiating gate

When the gate has no incoming flow and `instantiate=true`, it is an **instantiator**:
the subscriber is the gate **at the definition level** (engine-owned, the same shape as
the message-start instance-starter, [ADR-015](ADR-015-event-triggered-instantiation.md)),
not a token in a running instance. Only **message-based** arms are permitted at start
(`bpmn-spec/semantics/gateways.md` Engine note).

- **Exclusive start:** each matching event **creates a new instance** and that instance
  proceeds on its one creating arm — it does **not** wait for the gate's other events
  (`bpmn-spec/state-machines/process-lifecycle.md`, "Event-Based Gateway as
  instantiator"). There is no withdrawal — the arms are independent instance births.
- **Parallel start:** the first event **creates one instance**; every **subsequent**
  event of that gate is **correlated to that same instance** ("they MUST share
  correlation info with the first") and feeds its remaining arms **as it arrives** —
  the instance's **completion** is gated on all the events having fired, not a barrier
  (§2.12.3). Depends on **message correlation**
  ([ADR-016](ADR-016-message-correlation.md)) — see §2.12.7.

The instantiation axis changes only **who owns the subscription** (engine vs in-instance
token) and adds correlation for Parallel-start; the §2.12.1 routing — subscribe-all,
fire-routes-to-winner — is identical.

#### 2.12.5 Validation (registration-time)

The gate's well-formedness is structural and knowable once flows are linked, so it is
checked at registration (the per-node validation hook §2.11 introduced). A malformed
gate is rejected before a snapshot is built:

1. **At least two outgoing arms** — a deferred choice needs alternatives.
2. **Every arm is a permitted node type** — an intermediate catch event (Message /
   Timer / Signal / Conditional) or a Receive Task; no other node may follow the gate
   (BPMN §10.6.6 — valid triggers are Message/Signal/Timer/Conditional; Error, Cancel,
   Compensation and Link are not).
3. **Each arm has exactly one incoming flow — the gate.** The gate owns the arm's wait;
   a second incoming flow would let a token reach the arm independently of the gate,
   which the gate-driven arm cannot service. (Engine constraint, from §2.12.1.)
4. **No `conditionExpression` on the gate's outgoing flows.** The branch is chosen by
   the racing event, never by a data condition — a condition on an arm flow is
   meaningless here. (Engine constraint.)
5. **A Receive-Task arm carries no attached (boundary) events** (BPMN §10.6.6: "Receive
   Tasks used in an Event Gateway configuration MUST NOT have any attached Intermediate
   Events"). Consistent with §2.12.1 — the gate absorbs the receive's wait, so there is
   no independently-`Active` receive activity for a boundary to attach to.
6. **At start (`instantiate=true`): every arm is message-based** (Message catch or
   Receive Task) — timer/signal/conditional cannot instantiate
   (`bpmn-spec/semantics/gateways.md` Engine note).
7. **Parallel-start arms must carry correlation** so subsequent events route to the
   created instance (`bpmn-spec/state-machines/process-lifecycle.md`).
8. **A Message intermediate catch event and a Receive Task must not coexist** as arms of
   one gate (BPMN §10.6.6: "If Message Intermediate Events are used … Receive Tasks MUST
   NOT be used … and vice versa") — both consume messages, so the configuration is
   ambiguous. Timer/Signal catch events mix freely with a Receive Task.

> **Engine note — the only forbidden mix is Message-catch + Receive-Task.** BPMN §10.6.6
> lets a gate's arms be intermediate catch events and Receive Tasks "in any combination"
> *except* that a **Message** intermediate event and a Receive Task may not coexist —
> both consume messages, so which one a given message routes to is ambiguous. gobpm
> enforces exactly that: Timer/Signal catch arms mix freely with a Receive Task; only the
> message-vs-message pairing is rejected. This ban guards a real ambiguity, so — unlike a
> gratuitous restriction — it is enforced, not parametrized.

#### 2.12.6 Why this is one mechanic, not four

The configurations are **one** algorithm — *subscribe all arms; on a fire, route the
event into the winner and emit on its path* — with two orthogonal knobs (Parallel being
defined only at start):

| | **Exclusive** | **Parallel** (start-only) |
| --- | --- | --- |
| **mid-flow** | first fire → one token; drop the rest | *n/a — not a BPMN construct; mid-flow is always Exclusive* |
| **start** | each fire → a new instance | each arm proceeds as its event fires; completion gated on all |

Withdrawal appears in **no** cell (there are never arm tokens); correlation appears in
only **one** (Parallel-start). The gate is, in effect, a Complex-gateway activation
rule (§2.11) moved to the **event** side: a policy over *which events fired* deciding
*which arm flows open* — which is why richer policies (N-of-M, guarded) would slot into
the same router should the standard ever need them.

#### 2.12.7 Scope

The decided model above is complete. Implementation is sliced by dependency readiness
(carried by the accompanying SRD):

- **Ready now** — Exclusive **mid-flow** (Message/Timer/Signal arms + Receive Task):
  pure §2.12.1 routing over existing catch-event delivery; no new subsystem.
- **Ready, additive** — the **Exclusive instantiator** (each event a new instance;
  reuses born-from-event, [ADR-015](ADR-015-event-triggered-instantiation.md)).
- **Gated on correlation** — the **Parallel instantiator** (start-only), which needs
  same-instance correlation of subsequent triggers ([ADR-016](ADR-016-message-correlation.md),
  whose conversation-token threading is itself deferred); its **completion-gate**
  semantics is verified (§2.12.3 — §10.6.6 / §13.2).
- **Gated on a waiter** — **Conditional** arms: the conditional event has no waiter yet
  (it must re-evaluate on data change, not fire once), so it is a valid arm in the model
  but not armable until that waiter lands. *Landed later — decided in
  [ADR-006, §2.7](ADR-006-events-and-subscriptions.md): loop-owned (no hub
  waiter), re-evaluated on the commit-diff.*

### 2.13 The outgoing flows of an activity

An activity with several outgoing flows chooses among them when it completes. Apart
from the default flow, a flow without a condition is always taken, and a flow with one is
taken if the condition is true. The default flow is taken if none of the conditions of
the others is true (BPMN §10.3, Table 10.3). So a flow without a condition and the
default flow may be taken together.

If nothing is selected, because every flow has a condition, all of them are false and
there is no default, the activity fails with a classified error. BPMN §13.3.1 treats such
flows as an inclusive split, and that one demands an exception here (BPMN §13.4.3,
Table 13.3).

## 3. Consequences

- The engine gains real fork/join: any process using Parallel split
  and/or synchronizing join executes correctly — lifting it from linear-only to
  branching control flow (roadmap M1 MVP).
- The synchronizing node gains arrival accounting + a **per-node mutex**; the loop
  gains *awaiting*/*merged* bookkeeping (no decision logic). A Parallel non-completing
  arrival enters **`AwaitingMerge`** and its goroutine returns; a reachability join
  (OR/Complex) enters **`AwaitSync`** and its goroutine suspends until the loop
  resumes it (§2.7 / §2.10 / §2.11).
- The synchronizing-join seam (§2.4) is the reusable basis for Inclusive/Complex.
- The node interface simplifies to one Execute (§2.5); the prologue/epilogue hooks
  are removed and their logic relocated.
- A Parallel join whose expected incoming set can never complete (an upstream
  exclusive choice bypasses one incoming branch) **fails the instance** once nothing else
  runs in its scope (§2.4.1). It is a modeling error, and the author learns of it at once.
- The engine gains **data-based routing**: Exclusive chooses one branch by
  condition (§2.8), Inclusive forks the true subset (§2.9) — so a process can
  branch on data, not just fork unconditionally (Parallel). XOR completes the
  XOR/AND pair (epic #81); OR-split + the OR-join (§2.10) cover epic #93's
  Inclusive half. Both splits reuse the per-type framing (§2.1) and the §2.7 fork
  mechanic unchanged.
- The synchronization model (§2.4) gains its first **non-local** completion
  rule (the OR-join, §2.10): the loop re-evaluates an awaiting OR-join on **token
  death**, not only arrival, and can **fire a join itself** (promoting an awaiting
  track to survivor) — a new loop path Parallel never needed. This is what removes
  the classic Camunda-7 "OR-join hangs when the awaited branch is interrupted" trap.

## 4. Deferred / out of scope

- **OR-join refinement clause.** §2.10 takes the conservative
  single-reachability form; the standard's two-path refinement clause (a token
  that can *also* reach a marked incoming flow does not block) is **not**
  implemented. It matters where two Inclusive joins can each send a token to the other: each
  waits for the token that is parked at the other one.
- **Event-Based gateway sub-parts.** The gateway itself is **decided in §2.12** (the
  gate-as-router deferred choice). The `TokenWithdrawn` producer this bullet once
  anticipated is **retired** — there are no arm tokens to withdraw (§2.12.1). One
  sub-part stays deferred: the **Parallel instantiator**, which needs same-instance
  correlation of subsequent triggers ([ADR-016](ADR-016-message-correlation.md)).
  **Conditional arms** landed later — decided in
  [ADR-006, §2.7](ADR-006-events-and-subscriptions.md): loop-owned,
  re-evaluated on the commit-diff, no hub waiter (§2.12.7).
- *(Resolved, no longer deferred:* the non-synchronizing-merge shared-node data
  race is fixed by [ADR-009](ADR-009-per-instance-node-graph.md)'s per-instance
  node graph — each instance owns its node objects, so a merge over one node no
  longer races across instances. Per-execution data flow within an instance is
  [ADR-010](ADR-010-process-data-model.md)'s concern.)*

## 5. Alternatives considered

- **A copy of the join node for every iteration.** Rejected: a node is bound to its
  flows and neighbours, so the whole body would be cloned for every pass, only to keep
  apart a state that belongs to a few of its nodes.
- **The arrival state on the event loop, keyed by scope and node.** Rejected: it splits
  the synchronization between the loop and the node again (below, "Mechanism-on-the-loop
  / rule-on-the-node split").
- **Clearing the state after the firing** instead of keeping it by scope. Rejected:
  parallel iterations would still mix their arrivals.
- **The second phase of BPMN §13.4.5 for the Complex join.** Rejected: a join at the head of
  a cycle would consume the token that comes back (§2.10.1).
- **Every token that can still reach the join is trailing**, whatever flow it can take.
  Rejected: a token before the fork would be lost with all the branches that it starts.
- **A number of the round in every token** that is raised at each firing. Rejected: a cycle
  may have several joins, and each has rounds of its own.
- **Letting an instance wait at a Parallel join that can't fire.** Rejected: nobody learns
  why it doesn't end. **Completing it with a warning** was rejected too: a model that leaves
  steps out must not look like a success (§2.4.1).
- **First-arrived survivor** (vs. completing/last). Rejected: it forces the first
  track to wait and any merging track to touch the shared node; a completing-
  arrival survivor whose non-survivors never execute the node is simpler and
  race-avoiding (§2.4).
- **Spawning a fresh continuation track at the join.** Rejected: violates
  ADR-001's "no new track is created at a join" and the 1:1 track handoff.
- **A central gateway-type switch.** Rejected: per-type node behaviour is open for
  extension; a central switch is a closed set that every new gateway must edit.
- **Loop-serialized decision + verdict channel** (an earlier draft of this ADR):
  the track emits an `arrive` event and *blocks* on a reply channel while the loop
  records the arrival and decides. Rejected: now that the node owns its
  per-instance state ([ADR-009](ADR-009-per-instance-node-graph.md)), the
  track can ask the node directly; the loop round-trip and the verdict channel are
  unnecessary overhead. A narrow per-node mutex is simpler and clearer (§2.4).
- **A blocking node** (a node — or track — that keeps a goroutine **suspended**
  until siblings arrive). Rejected: an awaiting track's goroutine **returns**; the
  track is retained as an object in `AwaitingMerge`, so no goroutine is held
  (§2.7).
- **Mechanism-on-the-loop / rule-on-the-node split.** Rejected: with node-owned
  state and a per-node mutex the node owns the whole synchronization concern; the
  only per-type variation is the completion rule. There is no mechanism/policy
  layering to maintain.
- **Keeping the prologue/epilogue hooks.** Rejected (§2.5): redundant under track
  coordination; subscription and registration belong to their owning layers.

## 6. References

- [ADR-001 Execution Model](ADR-001-execution-model.md) — the two-layer
  runtime (fork §4.4; join relocated §4.5; runtime-state ownership §4.7).
- [ADR-009 Per-instance node graph](ADR-009-per-instance-node-graph.md) — the
  per-instance node graph the join's arrival state lives on; resolves the
  shared-node data race an earlier draft deferred.
- [bpmn-spec/semantics/gateways.md](../bpmn-spec/semantics/gateways.md) (§13.4 —
  Exclusive §13.4.2, Inclusive §13.4.3 + Table 13.3),
  [token-flow.md](../bpmn-spec/semantics/token-flow.md) — normative gateway/token
  semantics.
- Camunda 7's OR-join served as the engine precedent: an internal reference
  analysis of it informed §2.10's conservative, two-tier,
  re-evaluated-on-token-death realization and the deviations gobpm
  deliberately keeps or fixes.

## 7. Open questions

- **None.** The routing gateways — Parallel, Exclusive, Inclusive (split + join),
  Complex (activation join, §2.11), and Event-Based (deferred choice, §2.12) — are
  decided. The OR-join refinement clause and the Event-Based Parallel-instantiator are
  deliberate deferrals (§4), not open questions.

## Document History

| Version | Date | Author | Change |
|---|---|---|---|
| v.1 | 2026-06-09 | Ruslan Gabitov | Authored in full for the **Parallel (AND) gateway** (split + synchronizing join), landed with its accompanying SRD. Decisions: per-type gateway behaviour (no central type switch); Parallel split produces a token on every outgoing flow; **synchronization is owned by the synchronizing node** — it holds its per-instance arrival state ([ADR-009](ADR-009-per-instance-node-graph.md), Accepted), the completion rule, and a **per-node mutex** that makes a concurrent `Arrive` atomic; a non-completing arrival enters the intermediate **`AwaitingMerge`** state and its goroutine returns (the track object is retained as a record, instance notified via `evAwaiting`); the **completing arrival** is the survivor — it first completes the join (declares the absorbed track ids via `evMerged`; the loop flips each to `Merged`) **before** executing the node, then executes and forks; the survivor's creation lineage is left intact (convergence is recorded by the absorbed tracks' own terminal `Consumed` entries, not by re-parenting the survivor); the loop keeps only awaiting/ended bookkeeping. The **node-execution contract collapses to a single Execute** — the prologue/epilogue hooks are removed and their concerns (subscription → ADR-006; interaction registration → the task's Execute) relocated. Inclusive/Complex/Event-Based and loops/excess tokens are deferred (§4); the non-synchronizing-merge shared-node race is **resolved by ADR-009**. Supersedes the v.1 Draft seed and an interim loop-serialized/verdict-channel draft (rejected once ADR-009 made the node own its state — §5). Refines ADR-001. |
| v.1 | 2026-06-11 | Ruslan Gabitov | **Accepted**, landed via SRD-005 v.1. Two contract details settled during implementation and folded back into §2.4/§2.7: the node's `Arrive` exchanges **track ids** (not `*track`/`any`), keeping the model-layer node free of the runtime type; and the merge does **not** fold the absorbed tracks into the survivor's lineage — a token at a join has many predecessors but a token records one parent, so convergence is carried by the absorbed tracks' own terminal `Consumed` entries (folding produced a cyclic parent edge). Refines ADR-001. |
| v.2 | 2026-06-19 | Ruslan Gabitov | Accepted. Completes the **routing-gateway** conception with three new sections. **§2.8 Exclusive (XOR) split** — data-based exclusive choice (§13.4.2, Table 13.2): conditions in declared order, **first-true** (short-circuit), **default** when none, **instance failure** when none + no default; counterpart of §2.2 (Parallel = all) returning exactly one → §2.7 fork with no `spawn`; XOR merge was already the non-sync pass-through (§2.3/§2.7). **§2.9 Inclusive (OR) split** — fork the conditionally-**true subset** (≥1), default/exception as XOR (§13.4.3). **§2.10 Inclusive (OR) join** — the synchronizing merge (WCP-7, §13.4.3/Table 13.3): a **non-local** completion rule realized as gobpm's **conservative, two-tier** form (fast path = all incoming marked; slow path = condition-ignoring, cycle-guarded **reachability** DFS over the ADR-009 static graph — fire when no active track can still reach an un-marked incoming flow), **re-evaluated on token death as well as arrival** (the loop re-checks awaiting OR-joins on any track end/cancel/merge and can itself fire the join by promoting an awaiting track to survivor) — deliberately fixing Camunda 7's arrival-only deviation that hangs an OR-join when the awaited branch is interrupted; per-incoming-flow marking; ownership/mutex stay §2.4. Conservative variant chosen over the spec refinement clause (rarely material, errs only toward waiting). Implementation sliced: **XOR + OR-split first, OR-join its own SRD**; evaluation/reachability mechanics delegated to those SRDs (code-grounded). Answers the v.1 OR-join open question (§7); Complex/Event-Based and loop re-arming remain deferred (§4). Standard-grounded against `bpmn-spec/semantics/gateways.md` §13.4.2/§13.4.3; OR-join informed by the internal Camunda 7 OR-join analysis (§6). Refines ADR-001. The Exclusive/Inclusive splits and the OR-join (§2.10) all land in this change-set. |
| v.3 | 2026-06-19 | Ruslan Gabitov | Accepted. Adds **§2.11 Complex gateway** — an **activation-driven synchronizing join** (Discriminator / Partial Join, WCP-9/28/30/31; an explicit extension above the Common Executable Subclass, conformance §2.1.3). Converging Complex reuses §2.10's park/resume + reachability **wholesale**, changing only the completion rule. Activation is a disjunction of **triples** `(condition, count, requiredFlows)`: it **fires** when some triple holds — its data `condition` true, `arrived ≥ count`, and the `requiredFlows` gates all arrived; the completing arrival survives (last-in) and forks the outgoing subset (§2.8–§2.9); trailing tokens consumed. **Abort** (throw, fail the instance) when every triple is dead — count unreachable or a required gate unreachable — plus an Exclusive-style exhaustion no-match; the §2.10 anti-hang applied to the activation rule (exact, since counts are monotonic `≥` thresholds). Diverging Complex = the §2.9 split. **Engine note:** gobpm realizes §13.4.5's `activationExpression` as the structured triple form — the `count` and gate identities (`requiredFlows`) live in the triple, the `condition` stays a pure process-data expression — so per-gate `activationCount`s never enter the data namespace (no reserved names / collisions) while still covering count-thresholds, data-aware activation, and per-gate requirements; non-monotonic count rules are the omitted shape (§13.4.5 discourages them). **Validation:** per triple `1 ≤ count ≤ M`, `count ≥ |requiredFlows|`, `requiredFlows ⊆ incoming` — build + registration; out-of-range rejected. Scope: the single-pass converging activation join + the diverging split + the validation — **complete for the acyclic engine, no Complex-specific follow-up**; re-arming after a fire is the standard phase-2 *reset*, the engine-wide loop deferral identical to Parallel/OR (§4). Standard-grounded against `bpmn-spec/semantics/gateways.md` §13.4.5 + `conformance.md`. Also reconciles **§2.7** (the track→loop protocol) to document the reachability-join **block-park** (`AwaitSync` / `evParked` — the goroutine suspends and the loop resumes it) alongside the Parallel `AwaitingMerge` (goroutine returns) — a v.2 OR-join behaviour the §2.7 text had not captured. Refines ADR-001. The activation join lands in this change-set. |
| v.4 | 2026-06-20 | Ruslan Gabitov | Accepted. Adds **§2.12 Event-Based gateway** — the **deferred choice** (WCP-16, §13.4.4): a pass-through that subscribes to all its arms (intermediate Message/Timer/Signal/Conditional catch events or Receive Tasks) and routes by **which event fires first**. Core model — **the gate is the sole subscriber and router**: the token rests at the gate (never on an arm — a catch/receive node with an outgoing flow cannot hold a token, per the process-lifecycle termination rule), and on a fire the gate routes the event into the winning arm's own catch/receive behaviour and advances the token onto that arm's path. **Exclusive** (default): first fire wins, the other subscriptions dropped — a **loop-owned** race. **Parallel** is **start-only** (an instantiation construct — no mid-flow Parallel in BPMN, §10.6.6): a **completion gate** (verified §10.6.6/§13.2) — each arm proceeds as its event fires, only the instance's completion waits for all. **Instantiation** (`instantiate=true`, message-arms only): Exclusive-start = each event a new instance; Parallel-start = first event creates one instance, subsequent events correlate to it. **Retires the `TokenWithdrawn` state** — the spec's arm `Ready→Withdrawn` is subscription bookkeeping on the gate, not a token, so there is no withdrawn-token producer (correcting the earlier §4 anticipation). **Validation** (registration, via the §2.11 per-node hook): ≥2 arms; each arm a permitted catch/receive node with exactly one incoming flow (the gate); no `conditionExpression` on arm flows; no boundary events on a Receive-Task arm; message-only arms at start; correlation on Parallel-start. The only forbidden arm mix is a **Message catch event + a Receive Task** (BPMN §10.6.6 — both consume messages, ambiguous); Timer/Signal catch arms mix freely with a Receive Task. Standard-grounded against `bpmn-spec/semantics/gateways.md` §10.6.6/§13.4.4 + `state-machines/process-lifecycle.md` (§13.2), verified against the BPMN 2.0 PDF. Resolves the §4 Event-Based deferral; the Parallel instantiator (needs ADR-016 correlation) and Conditional arms (need a conditional waiter) stay deferred (§2.12.7). Conception-ahead; the gate lands with the accompanying SRD. Refines ADR-001. |
| v.5 | 2026-08-02 | Ruslan Gabitov | Accepted. **Correction only — no contract change.** §2.11 described the Complex gateway as "an explicit extension above the Common Executable Subclass (conformance §2.1.3)". Both halves were wrong. There is no §2.1.3: §2.1 is *General*, §2.2 is Process **Modeling** Conformance, and Process **Execution** Conformance is **§2.3** — the mis-citation traceable to §2.1's own cross-reference paragraph, which is off by one against the spec's headings. And the **Common Executable Subclass is a Process *Modeling* sub-class** (§2.2.1), intended for tools that *emit* executable models and mandating XML Schema, WSDL and XPath — never this engine's target, since gobpm uses Go types, Go operations and goexpr/Lua by design. Consequence for this ADR: the Complex gateway is **not an extension**. §13.4.5 gives it a complete operational semantics and §2.3.1 obliges a conformant tool to "fully support and interpret" that semantics, so it was required all along; the WCP-9/28/30/31 patterns are why it is *valuable*, not why it was *optional*. The gateway's behaviour, validation and runtime protocol are untouched — every §2.11 prescription stands as written, which is why incoming pins to v.4 remain valid. Corrects the same erratum family as §10.3.4.1's Table 8.49 misreference; the scope authority itself was fixed in `docs/bpmn-spec/conformance.md` and [SAD-001](SAD-001-vision-and-architecture.md), §14. |
| v.6 | 2026-12-29 | Ruslan Gabitov | Accepted. **§2.13, new: the outgoing flows of an activity**, with an error when none is selected. **§2.4: the history names the survivor of a join.** **§2.6, §2.10: a token that reaches an Inclusive join after it has fired is consumed.** |
| v.7 | 2026-12-29 | Ruslan Gabitov | **Draft.** **§2.4.1, new: each execution scope has its own arrival state of a join.** Until now all iterations of a Sub-Process shared one state, so an Inclusive or a Complex join worked in the first of them only, and parallel iterations mixed their branches. **§2.10: reachability counts only the tokens of the same scope, and a token with an open or a dead-lettered incident counts.** §2.8, §2.9: a gateway without a flow to take fails as a node, and ADR-036, §2.1 decides what follows; the text said that the instance fails. §2.11: a Complex join that can't fire still fails the instance. §2.10: the walk also goes from a boundary event to its activity and from a Link catch to its throws, and the join is asked again whenever a token leaves a node. §2.4.1: a firing takes one token of each flow. §2.11: a guard reads the data of the scope of the join. §4: the deferred loop is a cycle of sequence flows, not an iteration. **§2.10.1, new: a join that has fired begins a new round**, so a cycle of sequence flows can pass an Inclusive and a Complex join as often as it goes round. Until now such a join worked in the first round only, and §4 deferred the case. A Complex join consumes the late tokens of an ended round. An Inclusive join takes a late token as a new activation, as the standard says; v.6 let it consume the token. **§2.4.1: a token that is left at a Parallel join fails the instance**, and a further token of one flow stays for the next round; §3 said that the instance waits, and the engine completed it. Seven alternatives in §5. |
