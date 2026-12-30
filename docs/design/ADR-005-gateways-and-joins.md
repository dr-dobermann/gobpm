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
> (§2.11). Every join keeps its arrival state apart for each execution scope (§2.4.1).
> A join that has fired begins a new round (§2.10.1), and a scope isn't complete as long as a
> token waits at one of its joins (§2.4.1). The outgoing flows of an activity follow §2.13.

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

This ADR decides both for every type of gateway, and in doing so fixes how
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
flow, unconditionally (BPMN §13.4.1): no condition evaluation, no default flow, and it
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
- **Synchronizing** — Parallel, Inclusive (§2.10) and Complex (§2.11): the gateway waits
  for the expected set of incoming tokens, then consumes them and emits its outgoing
  token(s).

For the **Parallel join** the expected set is **one token on each incoming flow**
(BPMN §13.4.1): it fires only when every incoming flow has delivered a token, and
consumes exactly one token per flow (excess tokens on a flow are not consumed).

### 2.4 Synchronization is owned by the synchronizing node

A synchronizing gateway owns its synchronization **completely**:

- its **arrival state**: which incoming flows have delivered a token in the
  present round (§2.10.1). The state lives on the node
  ([ADR-009](ADR-009-per-instance-node-graph.md)) and is kept apart for every execution
  scope, so each iteration of a Sub-Process has a state of its own (§2.4.1);
- its **completion rule**, which depends on the type:
  - Parallel: every incoming flow has delivered a token;
  - Inclusive: every incoming flow that a token of the scope can still reach has delivered
    one (§2.10);
  - Complex: the activation rule of the gateway holds (§2.11);
- the **serialization** that makes concurrent arrivals safe: a **per-node mutex**.

The node decides whether it fires, and the track does what the node tells it. The loop keeps
the **lifecycle bookkeeping**, which is the track registry and the awaiting/ended accounting,
and it tells an Inclusive or a Complex join when to look again: after an arrival that left the
question open, and when a token leaves another node, because the rule can come true without an
arrival (§2.10). It decides only what no single join can see: which tokens are trailing
(§2.10.1), and whether a scope has come to a standstill (§2.4.1).

At a Parallel and at an Inclusive join the track reports its arrival to the node itself. The
answer of a Parallel join is final then, and so is that of an Inclusive one whose flows have all
delivered. At a Complex join the track only waits, and the loop notes the arrival: it alone
knows whether the token is trailing, and the rule may read process data. The node answers when
the loop asks it (§2.11).

Two tracks can reach the join **concurrently** (separate goroutines), so every step of the
node on its arrival state is **atomic under its own mutex**: to record the arriving flow, to
test the completion rule, and to hand out the tracks that the firing absorbs.

- **An arrival that doesn't complete the join waits**, unless it is a trailing token of a
  Complex join; then it is consumed (§2.10.1). At a Parallel join the track enters
  the intermediate state **`AwaitingMerge`** and its **goroutine returns**: only a further
  arrival can complete this join, so nothing will have to be resumed. The track object is
  **retained** as a record (`evAwaiting` tells the instance to keep it as *awaiting* —
  neither active nor ended). At an Inclusive or a Complex join the track enters
  **`AwaitSync`** and its goroutine is **suspended**, because such a join may fire without
  an arrival and then resumes one of the waiting tracks (§2.10). In neither case is the
  track marked `Merged` yet: until the join fires, which arrival is the survivor is
  unknown.
- **One track of a firing is its survivor**, and the others are absorbed. If the arrival itself
  completes the join, it is the survivor: it **first** declares the merge (`evMerged`), so that
  the loop flips each absorbed track to **`Merged`** (its token becomes `Consumed`), and
  **then** executes the join node and continues/forks on the outgoing flows (§2.5:
  synchronization settles before execution). If the loop has asked the join, the loop marks the
  absorbed tracks itself and resumes the survivor: the first arrival at an Inclusive join
  (§2.10), the latest one at a Complex join (§2.11), each among the tokens that the firing takes.

No new track is created at a join — the continuation **rides the survivor**
(ADR-001's 1:1 track:position discipline holds). Which track survives makes no
difference to the result; BPMN requires only one token out per outgoing flow.

**Convergence is not a parent edge.** A token reaching a join has *many*
predecessors (every branch that converged), but a token records a **single**
parent (its fork origin). The merge therefore does **not** re-parent the survivor
or fold the absorbed tracks into its lineage — doing so would make the survivor
claim a track it spawned as its own parent, a cycle that breaks history
reconstruction. Convergence is instead represented by each absorbed track's own
terminal (`Consumed`) entry at the join node; the survivor keeps its creation
lineage intact.

**Race-safety.** Of the tokens of one firing only the survivor executes the join node.
Survivors of different scopes, or of two rounds
of one scope, may execute it at once, so `Exec` changes nothing on the
node. The arrival state is changed only under the node's mutex, and every process
instance has nodes of its own ([ADR-009](ADR-009-per-instance-node-graph.md)), so
neither tracks nor instances race for it.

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
  fails. The next pass begins with an empty join, also where it
  opens its scope under the same path.
- **A token of a scope that is over leaves no mark.** Such a token may still be on its
  way to the join when its scope ends. It is withdrawn and counts in no other scope.
- **An interrupting Event Sub-Process** doesn't end the scope that it interrupts, but the
  tokens that wait at the joins of that scope are withdrawn, and their marks with them.
- **A firing takes one token of each incoming flow that has one**, the one that came first
  (BPMN §13.4.1, §13.4.3, §13.4.5). If more have come by one flow, the others stay for
  the next round (§2.10.1). So a cycle of sequence flows can pass a join as often as it goes
  round.
- **A scope isn't complete as long as a token waits at one of its joins.** By the standard a
  Process and a Sub-Process complete only when no token remains in them (BPMN §13.2 and
  §13.3.4). If a branch has gone another way, a join may never fire. The scope then neither
  completes nor fails. It stands still until something ends it, for example the host cancels the
  instance, a boundary event interrupts the Sub-Process, an Event Sub-Process interrupts the
  scope, or another iteration of a parallel Multi-Instance meets its completion condition. The
  token is dropped then without an error. The engine doesn't look for a way out:
  only the author of the model knows what it should do.
- **A standstill is reported**; this is an engine choice. It is reached when nothing is left in a
  scope but tokens that wait at joins: no running step, no token that waits for an event, no child
  scope, and no open or dead-lettered incident. A
  scope that is ending, or lies in one that is ending, doesn't stand still; the scopes of a compensation
  handler are asked as usual. A boundary event or an Event Sub-Process that is only armed doesn't count: it may still end the
  standstill, but nothing in the scope moves. The engine reports a standstill once
  ([ADR-013, §2.6](ADR-013-instance-observability.md)) and names the scope, the joins, and the
  flows of each that have brought no token. The instance goes on, and its tokens show where it
  stands. A new standstill of the scope, after something has moved in it, is reported again, and so
  is one that is found after a restart.
- **A deadlock is a standstill of the whole instance that no event can end.** This is an engine
  choice too. Every token waits at a join, or for a
  scope or a compensation handler of which the same is true. No activity of an Ad-Hoc Sub-Process is
  offered. There is no open or dead-lettered incident. No
  boundary event and no Event Sub-Process can still fire for a message, a signal, a timer or a
  condition. A timer that has fired its last time doesn't count, and neither does an interrupting event
  of a scope that has already been interrupted. One that waits for an error, an escalation, a cancel or
  a compensation doesn't count either, because only a step that runs can throw these. The engine judges
  each process instance by itself: a caller that waits for a called instance in a deadlock isn't in one,
  and an event of the caller, which may still cancel the called instance, doesn't count for it. Within
  the instance only the host can end a deadlock. The engine reports it once, after the standstills of the
  scopes; an instance that is rebuilt after a restart reports it again. What
  happens then is a setting of the engine
  ([SAD-001, §14.3](SAD-001-vision-and-architecture.md)):

  | Policy | The instance | For |
  |---|---|---|
  | `DeadlockWait`, the default | goes on waiting, as the standard says | production: an operator looks at the instance and decides |
  | `DeadlockTerminate` | ends as `Terminated`, with an error that names the joins and the flows without a token | development and tests: a join that can never fire, by a mistake of the model or by a limit of §4, is seen at once, and a test doesn't run into its timeout |

  The setting isn't a part of the record: after a restart the policy of the present engine holds. A
  called instance that ends so is a failed call for its caller.
- **A survivor stays the survivor.** If it fails in an Inclusive or a Complex join, because a
  condition of an outgoing flow can't be evaluated or no flow is selected, a retry of its incident
  ([ADR-036, §2.3](ADR-036-incidents-and-fault-tolerance.md)) executes the node and
  doesn't arrive at the join again.

> Example. A Sub-Process of three iterations forks into A and B, joins them and runs the
> step C. C runs three times. This holds for a Parallel join, for an Inclusive one, for a Complex
> one that waits for both flows, and for every kind of iteration.

A restart keeps this state, apart from the order of arrival:
[ADR-033, §2.10](ADR-033-persistence-and-state.md).

### 2.5 Node-execution contract — a single Execute

A node's responsibility is to **execute**: produce its outgoing tokens (a
gateway's routing) or perform its activity. Synchronization (§2.4) is a separate
concern the synchronizing node settles **before** it executes, when a token arrives or the
loop asks it. So the node-execution contract is a **single Execute step**, without
pre-/post-execution hooks. What such hooks would do belongs to the layer that owns it:

- A catch/receive node's **subscription** to a message/signal is owned by the
  event & subscription machinery (ADR-006), which suspends and later resumes the
  track; the node's Execute consumes the delivered event. It is not a node
  prologue/epilogue.
- A human task's **registration** for interaction is part of executing that task
  (its Execute registers, then awaits the outcome), not a separate hook.

### 2.6 Token consumption stays narrow

Tokens are consumed only where a path ends (an End Event, a Terminate, a node without outgoing
flows), as the absorbed tokens of a
synchronizing join (§2.4), as the **trailing tokens** of a Complex join (§2.10.1 — a
discriminator / partial join ignores the arrivals past the activating one), and on
withdrawal. A non-synchronizing merge never consumes tokens.

### 2.7 Track ↔ Instance coordination (mechanics)

A track runs autonomously in its own goroutine, advancing node by node. At each
node it asks the node what to do; only a **synchronizing join** changes the
track's course. The Instance's single event-loop goroutine owns **lifecycle
bookkeeping** — the track registry and the awaiting/ended accounting; it is told
about lifecycle changes through events. Whether a join fires is the decision of the node; the
loop's own part is named in §2.4.
Events flow track → loop — notifications; the loop never blocks waiting for a
reply. The one twist is a **parked** track: it suspends *itself* right after
notifying and waits for the loop's later resume signal (§2.10 / §2.11).

| Event (track → loop) | Raised when                                                                                 | Loop does                                                                           |
| -------------------- | ------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------- |
| **spawn**            | a fork activated extra outgoing flows                                                       | creates + registers one track per extra flow                                        |
| **awaiting**         | a **Parallel** join arrival did not complete it, and the track's **goroutine returned**       | records the track as *awaiting* — neither active nor ended; the track object is kept |
| **parked**           | an Inclusive arrival (§2.10) did not complete the join, or a token came to a Complex join (§2.11), where the loop then notes the arrival, and the track **suspended its goroutine** on a resume channel | records the track as *awaiting-sync*; its goroutine stays alive (still counted) until the loop **wakes** it — resume as survivor, or consume as merged. A trailing token of a Complex join is consumed at once (§2.10.1) |
| **merged**           | an arrival has completed the join and declares the absorbed tracks (by id); if the loop has asked the join, it marks them without an event | the loop resolves the ids and flips each to `Merged`, removing them from *awaiting* |
| **ended**            | the track terminated (end event, canceled, failed)                                          | deregisters it; when no token is left in the instance, completes it. A *parked* and an *awaiting* track still have their token, so both hold the instance (§2.4.1). An open incident keeps the instance too ([ADR-036, §2.6](ADR-036-incidents-and-fault-tolerance.md)) |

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
node-specific question: is N a synchronizing join with more than one incoming flow? If
not, it executes N locally (a normal node, a split, or a non-synchronizing merge). A retry of a
survivor (§2.4.1) does so too. At a Complex join it parks at once. At a Parallel or an
Inclusive one it reports its arrival with its incoming flow, atomic under N's mutex (§2.4),
and does what N answers:

| Join | N answers | The track |
|---|---|---|
| Parallel, Inclusive | *execute*: this arrival has completed the join | goes on as the survivor |
| Parallel | *wait* | enters `AwaitingMerge`, and its goroutine **returns** |
| Inclusive | *wait* | enters `AwaitSync`, and its goroutine is **suspended** on a resume channel until the loop resumes or absorbs it |
| Complex | isn't asked | the same; the loop consumes the token if it is trailing, otherwise it notes the arrival and asks N |

```mermaid
flowchart TD
    A[Track positioned at node N] --> B{"N is a synchronizing join AND<br/>has more than one incoming flow?"}
    B -- "no, or a survivor that has passed the join" --> C["Execute N locally<br/>(normal node, split, or non-synchronizing merge)"]
    B -- "yes, Parallel or Inclusive" --> E["Report the arrival to N<br/>(atomic under N's mutex)"]
    B -- "yes, Complex" --> PC["Enter AwaitSync, emit evParked,<br/>goroutine suspended"]
    PC --> TR{"Is the token trailing for N?"}
    TR -- yes --> X([Track ends as Merged])
    TR -- "no, the loop notes the arrival" --> R
    E --> F{What does N answer?}
    F -- "wait, Parallel" --> G["Enter AwaitingMerge, emit evAwaiting,<br/>goroutine returns (token still Alive)"]
    F -- "execute" --> H["Emit evMerged (loop flips<br/>awaiting tracks to Merged); then execute N (survivor)"]
    F -- "wait, Inclusive" --> P["Enter AwaitSync, emit evParked,<br/>goroutine suspended"]
    P --> R{"The loop asks N:<br/>does it fire?"}
    R -- "no, ask again later" --> R
    R -- "yes, this is the survivor" --> C
    R -- "yes, this one is absorbed" --> X
    C --> D[Continue / spawn on N's outgoing flows]
    H --> D
```

**Parallel join rendezvous** — two branches converge on join `J`; the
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
    Running --> AwaitSync: Inclusive arrival, not completing, or any arrival at a Complex join (goroutine suspends)
    Running --> Ended: End event or completing arrival finishes
    Running --> Canceled: context cancel
    Running --> Failed: execution error
    AwaitingMerge --> Merged: join fires (loop flips)
    AwaitSync --> Running: join fires, this track is survivor (loop wakes + resumes)
    AwaitSync --> Merged: join fires and absorbs it, or it is trailing (loop wakes + flips)
    AwaitingMerge --> Canceled: its scope ends or is interrupted
    AwaitSync --> Canceled: its scope ends or is interrupted
    Merged --> [*]
    Ended --> [*]
    Canceled --> [*]
    Failed --> [*]
```

J's mutex makes every step atomic, so each firing has exactly one survivor. The other tokens
that it takes, in `AwaitingMerge` (Parallel) or in `AwaitSync` (reachability joins), are flipped
to `Merged`. No track is created at a join; the continuation rides the
survivor (§2.4).

**Forking on the outgoing flows** ([ADR-001, §4.4](ADR-001-execution-model.md)). After a node's
`Exec` returns the activated outgoing flows, the track **continues on one itself**
— preferring a flow that loops back to the same node (a cyclic/self flow) if one
exists, otherwise the first — and emits **spawn** for the remaining flows, one new
track each. Parallel split feeds this with **all** outgoing flows (§2.2); the
mechanic is otherwise the same as any fork.

**Mixed gateway (N incoming *and* M outgoing).** BPMN permits one gateway to both
converge and diverge. For a Parallel one this needs **no special machinery** — it is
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
one** outgoing flow — the data-based exclusive choice (BPMN §13.4.2, Table 13.2):

- The outgoing flows carry **condition expressions**, evaluated **in declared
  order**. The **first** condition that evaluates `true` selects that flow, and
  **no further conditions are evaluated** (short-circuit).
- If **no** condition is `true`, the token takes the **default** flow (the
  gateway's `default` attribute, §13.4.2).
- If no condition is `true` **and** there is no default flow, the gateway **fails**
  with an exception (BPMN §13.4.2) — an unroutable token is a modelling error, never a silent
  drop. What follows a failed node is decided in
  [ADR-036, §2.1](ADR-036-incidents-and-fault-tolerance.md).
- Of several outgoing flows, one without a condition that isn't the default is never selected:
  nothing says when to take it. A single outgoing flow, as behind a merge, is always taken.
- **Order is significant**: model authors express branch priority through the
  ordering of the gateway's outgoing flows (BPMN §13.4.2 engine note).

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

The conditions are the standard's `FormalExpression` on the sequence flow, evaluated against the
data that is visible in the scope of the gateway. A condition that can't be evaluated fails the
gateway, as a missing default does.

### 2.9 Inclusive split — fork every matching condition

A diverging **Inclusive** gateway routes the token to **every** outgoing
flow whose condition is `true` — one or more branches (BPMN §13.4.3, Table 13.3):

- All outgoing conditions are evaluated (no ordering guarantee); a token is
  produced on **each** flow whose condition is `true`.
- If **no** condition is `true`, the token takes the **default** flow.
- If no condition is `true` and there is no default, the gateway **fails**
  (BPMN §13.4.3), as in §2.8.
- A flow without a condition that isn't the default is never selected, as in §2.8.

It is the §2.1 per-type split that sits between Parallel (all flows,
unconditional — §2.2) and Exclusive (exactly one — §2.8): Inclusive returns the
**conditionally-true subset** (≥1). Once the subset is chosen it feeds the §2.7
fork mechanic unchanged — the surviving track continues on one, `spawn` for the
rest. Conditions are evaluated as in §2.8.

### 2.10 Inclusive (OR) join — the synchronizing merge

The converging Inclusive gateway is the **synchronizing merge** (WCP-7):
it waits for every missing flow by which a token *could still* come, then fires once. It is a
synchronizing join (§2.3/§2.4) with a **non-local completion rule**: its decision looks at
the tokens of its whole execution scope and not just at its own incoming flows. The Complex
join does so too (§2.11).

**Normative rule (BPMN §13.4.3, Table 13.3).** The join activates if and only if at least one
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
  track reports its arrival itself. At a Complex join the loop does it when the token has
  parked, so there an arrival, a firing and the choice of the trailing tokens (§2.10.1) follow
  one another, and none happens within another.

**Park-and-resume.** This is the one capability a plain (Parallel) join does not need. A Parallel
arrival either completes the join and continues, or its token waits there without a goroutine;
nothing has to be woken. An OR-join can complete with **no further arrival** (the death case), so
a token that arrives but cannot yet complete the join must **park** — it suspends in place, still
counted as a live token holding its position, neither ended nor absorbed — until the engine's
re-check settles its fate. The engine re-checks an awaiting join on **two triggers**: every
**arrival** that doesn't complete it, and every token of its scope that **leaves a node**
(above). When the check completes the join, the engine wakes the tokens that the firing takes
(§2.4.1): one **resumes** as the survivor, the others are **consumed** (merged). A token that the
firing doesn't take stays parked. A token already **in transit onto** the join (on an incoming
flow but not yet registered) is an imminent arrival and **defers** the check until it registers,
so a sibling about to mark a flow is never raced into a premature fire. A survivor that still
stands on the join, also with an incident, defers the next check in the same way: nobody knows
yet where it goes.

```mermaid
sequenceDiagram
    participant T as arriving token
    participant J as OR-join
    participant E as engine loop
    T->>J: arrive — mark this incoming flow
    alt it has brought the last missing flow
        J-->>T: go on as survivor (last-in)
        T->>E: declare the merge, the others that the firing takes are consumed
    else must wait
        T->>E: park (suspend, still a live token)
        Note over E: check now AND whenever a token arrives here or leaves a node
        E->>J: no live token can reach an un-marked flow
        E-->>T: the first-in resumes as survivor, the others that the firing takes are consumed
    end
```

**Firing & the survivor.** An **arrival** that brings the last missing flow is the
**survivor** — the completing arrival (**last-in**) continues straight on, consumes
one token of each other flow, then executes and forks the outgoing subset (§2.9), exactly like
Parallel. In every other firing the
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
firing has left waiting are the first ones of that round, and an Inclusive join is asked about them
as soon as the survivor has left it.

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
    s((start)) --> M{merge}
    M --> S{{fork}}
    S --> A[A]
    S --> B[B, slow]
    A --> J{"Discriminator, 1 of 2"}
    B --> J
    J --> C[C]
    C --> X{again?}
    X -->|yes| M
    X -->|no| e((end))
```

> Example. A comes, the join fires, and B is trailing: it can reach only the flow that has
> brought nothing. C runs and leads back to the merge before the fork, so A and B run a second time. The B of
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
every other gateway**: BPMN §13.4.5 gives it a complete operational semantics, and BPMN 2.0.2 §2.3.1
obliges a conformant tool to "fully support and interpret the operational semantics" — there is
no subset to sit above. It also expresses patterns the other four cannot: the **Structured
Discriminator** (WCP-9) and the **Structured Partial Join** (WCP-30). The blocking variants
(WCP-28, WCP-31) hold a new round back until the old one has ended, and gobpm doesn't (§2.10.1).
This is why it is *valuable*, not why it is *optional*.

**Normative model (BPMN §13.4.5).** Each incoming gate carries an `activationCount` (tokens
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
  > count-expression.** gobpm does **not** realize BPMN §13.4.5's `activationExpression` by
  > injecting per-gate `activationCount`s into the expression's namespace — that would
  > force reserved variable names that collide with process variables. Instead the
  > activation is **structured**: each triple's data `condition` stays a pure
  > process-data expression, while the **count** and the **gate identities**
  > (`requiredFlows`) live in the triple itself, never in the expression. The data
  > namespace is untouched (no reserved names, no prefixes), and the rule still covers
  > count thresholds, data-aware activation, and per-gate
  > requirements. It omits two shapes: a *non-monotonic* count (e.g. "exactly
  > 2"), which BPMN §13.4.5 itself steers modelers away from to avoid oscillation, and a count
  > of several tokens on one flow, because a triple counts flows. The
  > standard's `activationExpression` is documented above and remains the reference.

- **It waits as the OR-join does.** The converging Complex gateway is a synchronizing join
  (§2.4): it **parks** every arrival until it fires, and the engine asks it again at every arrival
  and whenever a token of its scope leaves a node (§2.10), because a guard may read data that the
  step has changed. It differs in the **completion rule**, in that the loop notes the arrival
  (§2.4), in the survivor and in its trailing tokens (§2.10.1). Let `arrived` = the incoming
  flows that have delivered a token:

```mermaid
flowchart TD
    ev[a token arrives at the join,<br/>or a token of its scope leaves a node] --> any{has any token arrived?}
    any -->|no| rest([nothing to decide])
    any -->|yes| fq{"some triple satisfied?<br/>cond AND arrived ≥ count AND required ⊆ arrived"}
    fq -->|yes| fire([FIRE — the latest token that it takes survives, fork the outgoing subset])
    fq -->|no| wait([wait — keep the arrivals parked])
```

  - **Fire** when some triple is satisfied (`condition` true, `|arrived| ≥ count`,
    `requiredFlows ⊆ arrived`): of the tokens that the firing takes the latest one is the
    **survivor** (last-in), and the others are consumed. It then executes and forks the outgoing
    subset (flow conditions, default and exception of §2.9). Several triples that
    are satisfied make one firing.
  - **Wait** otherwise. If no triple can be satisfied any more, because too many branches have
    gone elsewhere, the join waits for good. BPMN §13.4.5 leaves the tokens blocked in this case,
    and §2.4.1 says what becomes of the scope.
  - **A guard is evaluated only when the flows of its triple are there**, in the order of the
    triples, until one fires. So an error in the guard of a triple that can't fire yet does
    no harm. Data alone doesn't ask the join: a value that is written counts at the next arrival
    or departure, and after the last one it comes too late.
  - **A guard that can't be evaluated fails the instance.** It opens no incident: the join has not
    fired, so there is no token whose step could be retried.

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

The attribute `waitingForStart` of BPMN §13.4.5 isn't offered to the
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
**start-only** — an instantiation construct (§2.12.3), used with `instantiate=true`. How a
Conditional arm waits is decided in [ADR-006, §2.7](ADR-006-events-and-subscriptions.md).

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

**No token of a mid-flow gate ever sits on an arm, so there is nothing to "withdraw"** (a
Parallel start is different, §2.12.4). An arm is a catch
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
> There is no arm token, so no token is ever withdrawn.

#### 2.12.2 Exclusive (default) — first event wins

The first arm to fire is the choice: the gate emits **one** token onto that arm's path
and drops every other subscription. Because the gate is a single subscriber feeding the
instance's serialized event intake, the race is **loop-owned** — the loop processes
fires one at a time and the first it processes wins; a sibling event that arrives a hair
later finds its subscription already gone. One token in, one token out; the alternatives
were never tokens.

#### 2.12.3 Parallel — an instantiation construct (start-only)

Per the spec the **Parallel** configuration exists **only at process start**: every
`eventGatewayType=Parallel` mention is tied to instantiation
(`bpmn-spec/semantics/gateways.md` — "*If used at Process start* with
`eventGatewayType=Parallel`…"; `state-machines/process-lifecycle.md`), and the mid-flow
BPMN §13.4.4 text describes only the Exclusive race (§2.12.2). **There is no mid-flow Parallel
event gateway** — a mid-flow event gateway is always the Exclusive deferred choice. The
Parallel instantiator is detailed in §2.12.4.

Its completion semantics is a **completion gate, not a barrier** (verified against the
BPMN PDF — §10.6.6, §13.2). The first event creates the instance and its path proceeds;
the other events stay armed and **each subsequent path proceeds as its own event
arrives**; only the instance's **completion** waits for all of them (BPMN §10.6.6: when the
first event instantiates, "the other Events … are not disabled … still waiting and are
expected to be triggered before the Process can normally complete"; BPMN §13.2: a "Process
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
  (§2.12.3). There is no gate token to hold the instance, so it begins with a token on every
  arm: the one whose event has come goes on, and each of the others waits at its arm for its
  own event. None of them is withdrawn. Depends on **message correlation**
  ([ADR-016](ADR-016-message-correlation.md)).

The instantiation axis changes **who owns the subscription**: the engine until the instance is
created, and then, for a Parallel start, the tokens at the arms. It adds correlation for a
Parallel start. That an event is routed to its own arm is the same everywhere (§2.12.1).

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

Withdrawal of a token appears in **no** cell: the arms of an Exclusive gate hold none, and
those of a Parallel start all go on. Correlation appears in only **one** (Parallel-start). The gate is, in effect, a Complex-gateway activation
rule (§2.11) moved to the **event** side: a policy over *which events fired* deciding
*which arm flows open*.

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

An activity that iterates chooses once, when all its iterations are over, and also if there was
none. An iteration chooses nothing. The conditions read the data that is visible in the scope
of the activity, with the results that the iterations have published there
([ADR-025, §2.6](ADR-025-activity-iteration-loop-and-multi-instance.md)).

## 3. Consequences

- A process branches and synchronizes: Parallel forks unconditionally, Exclusive chooses one
  branch by a condition (§2.8), Inclusive forks every branch whose condition is true (§2.9),
  and the three joins bring the branches together. The splits share the fork mechanic of
  §2.7.
- A synchronizing node keeps its arrival state per execution scope, under a **per-node mutex**.
  The loop keeps the *awaiting*/*merged* bookkeeping, tells a join when a scope is over, and
  asks an Inclusive or a Complex join again when a token leaves a node of its scope. It also
  notes the arrivals at a Complex join, consumes its trailing tokens (§2.10.1) and reports a
  scope that has come to a standstill (§2.4.1). The
  record of an instance holds this state
  ([ADR-033, §2.10](ADR-033-persistence-and-state.md)).
- A join that has fired begins anew, so it works in every round of a cycle (§2.10.1).
- A join can fire without an arrival (§2.10). If an awaited branch is interrupted, an Inclusive
  join goes on, where one that decides only on arrivals hangs.
- BPMN has a closed set of gateways, and gobpm implements all of them. So the
  contracts between a join and the loop are no extension point. They stand in a public package only
  because the model must not import the engine
  ([ADR-003, §4.4](ADR-003-module-layout.md)), and they may change at any time.
- The node interface has one Execute (§2.5).
- A Parallel join that a branch bypasses, because an exclusive choice before it leads elsewhere,
  never fires. This is a modeling error. The scope of the join stands
  still until something ends it, and the engine reports it (§2.4.1). The same holds for a Complex join whose rule can't be satisfied.

## 4. Limits

- **The refinement clause of the Inclusive join.** By the standard a token that can *also* reach
  a flow that has delivered doesn't hold the join up (BPMN §13.4.3, Table 13.3). gobpm lets it
  hold the join up (§2.10): the join never fires too early, but it may wait longer.
- **Joins that wait for each other.** Where two Inclusive or Complex joins can each send a token
  to the other, each may wait for the token that is parked at the other one. In the same way an
  Inclusive join waits for a token that never leaves a Parallel join before it. The scope comes
  to a standstill (§2.4.1).
- **Rounds that overlap behind a fork.** A join can't tell their tokens apart (§2.10.1). To keep
  them apart, put the part into a Sub-Process and iterate that: each iteration has its own
  scope and its own join state (§2.4.1).
- **The second phase of the standard's Complex gateway** (BPMN §13.4.5) has no counterpart: the
  join begins anew at once (§2.10.1).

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
- **Failing every instance in which a join can't fire any more.** Rejected: the standard knows no such
  failure. The scope just isn't complete, and an event may still end it. Only a deadlock can't be
  ended by an event, and there the host chooses (§2.4.1). **Completing the
  instance** was rejected too: a token remains in it, and a model that leaves steps out must not
  look like a success (§2.4.1).
- **The policy as a property of the process.** Rejected: the same process is tested and then runs in
  production, and it shouldn't be changed between the two.
- **The first arrival as the survivor of every firing.** Rejected for a firing by an arrival: it
  forces the first track to wait and any merging track to touch the shared node; a completing-
  arrival survivor whose non-survivors never execute the node is simpler and race-avoiding
  (§2.4). A firing by the loop has no arrival to ride, and there an Inclusive join lets the first
  one go on (§2.10) and a Complex join the latest one (§2.11).
- **Spawning a fresh continuation track at the join.** Rejected: violates
  ADR-001's "no new track is created at a join" and the 1:1 track handoff.
- **A central gateway-type switch.** Rejected: it would take the rule of a gateway away from the node
  that holds its flows, its conditions and its arrival state.
- **A loop-serialized decision with a verdict channel**: the track emits an `arrive` event and
  *blocks* on a reply channel while the loop records the arrival and decides. Rejected: the
  node owns its per-instance state ([ADR-009](ADR-009-per-instance-node-graph.md)), so
  the track can ask it directly. What a token elsewhere can change is asked by the
  loop (§2.10, §2.11), and at a Complex join the loop notes the arrival too, because it alone
  knows whether the token is trailing (§2.10.1).
- **A blocking Parallel join** that keeps the goroutine of a waiting track
  **suspended** until its siblings arrive. Rejected: only an arrival completes this join,
  so the goroutine **returns** and the track is retained as an object in
  `AwaitingMerge` (§2.7). An Inclusive and a Complex join do suspend it, because they may
  fire without an arrival (§2.10).
- **Mechanism-on-the-loop / rule-on-the-node split.** Rejected: with node-owned
  state and a per-node mutex the node owns the decision to fire. The loop tells it when to
  look again and where the tokens stand. Only the trailing tokens are kept by the loop: they
  outlive a round and hand the mark on when they fork (§2.10.1).
- **Hooks before and after the execution of a node.** Rejected (§2.5): redundant under track
  coordination; subscription and registration belong to their owning layers.

## 6. References

- [ADR-001 Execution Model](ADR-001-execution-model.md) — the two-layer
  runtime: ADR-001, §4.4 (the fork) and ADR-001, §4.7 (who owns the runtime state).
- [ADR-009 Per-instance node graph](ADR-009-per-instance-node-graph.md) — the
  per-instance node graph the join's arrival state lives on, so that instances
  don't race for a node.
- [ADR-023, §2.1](ADR-023-sub-process-and-call-activity.md) (the execution scope),
  [ADR-033, §2.10](ADR-033-persistence-and-state.md) (the record of a join) and
  [ADR-036, §2.2](ADR-036-incidents-and-fault-tolerance.md) (what a failed step does to its
  scope).
- [bpmn-spec/semantics/gateways.md](../bpmn-spec/semantics/gateways.md) (§13.4 —
  Parallel §13.4.1, Exclusive §13.4.2, Inclusive §13.4.3 + Table 13.3, Event-Based §13.4.4,
  Complex §13.4.5),
  [token-flow.md](../bpmn-spec/semantics/token-flow.md) — normative gateway/token
  semantics.
- Camunda 7's OR-join served as the engine precedent: an internal reference
  analysis of it informed §2.10's conservative, two-tier,
  re-evaluated-on-token-death realization and the deviations gobpm
  deliberately keeps or fixes.

## 7. Open questions

None.

## Document History

| Version | Date | Author | Change |
|---|---|---|---|
| v.1 | 2026-06-09 | Ruslan Gabitov | Authored in full for the **Parallel (AND) gateway** (split + synchronizing join), landed with its accompanying SRD. Decisions: per-type gateway behaviour (no central type switch); Parallel split produces a token on every outgoing flow; **synchronization is owned by the synchronizing node** — it holds its per-instance arrival state ([ADR-009](ADR-009-per-instance-node-graph.md), Accepted), the completion rule, and a **per-node mutex** that makes a concurrent `Arrive` atomic; a non-completing arrival enters the intermediate **`AwaitingMerge`** state and its goroutine returns (the track object is retained as a record, instance notified via `evAwaiting`); the **completing arrival** is the survivor — it first completes the join (declares the absorbed track ids via `evMerged`; the loop flips each to `Merged`) **before** executing the node, then executes and forks; the survivor's creation lineage is left intact (convergence is recorded by the absorbed tracks' own terminal `Consumed` entries, not by re-parenting the survivor); the loop keeps only awaiting/ended bookkeeping. The **node-execution contract collapses to a single Execute** — the prologue/epilogue hooks are removed and their concerns (subscription → ADR-006; interaction registration → the task's Execute) relocated. Inclusive/Complex/Event-Based and loops/excess tokens are deferred (§4); the non-synchronizing-merge shared-node race is **resolved by ADR-009**. Supersedes the v.1 Draft seed and an interim loop-serialized/verdict-channel draft (rejected once ADR-009 made the node own its state — §5). Refines ADR-001. |
| v.1 | 2026-06-11 | Ruslan Gabitov | **Accepted**, landed via SRD-005 v.1. Two contract details settled during implementation and folded back into §2.4/§2.7: the node's `Arrive` exchanges **track ids** (not `*track`/`any`), keeping the model-layer node free of the runtime type; and the merge does **not** fold the absorbed tracks into the survivor's lineage — a token at a join has many predecessors but a token records one parent, so convergence is carried by the absorbed tracks' own terminal `Consumed` entries (folding produced a cyclic parent edge). Refines ADR-001. |
| v.2 | 2026-06-19 | Ruslan Gabitov | Accepted. Completes the **routing-gateway** conception with three new sections. **§2.8 Exclusive (XOR) split** — data-based exclusive choice (§13.4.2, Table 13.2): conditions in declared order, **first-true** (short-circuit), **default** when none, **instance failure** when none + no default; counterpart of §2.2 (Parallel = all) returning exactly one → §2.7 fork with no `spawn`; XOR merge was already the non-sync pass-through (§2.3/§2.7). **§2.9 Inclusive (OR) split** — fork the conditionally-**true subset** (≥1), default/exception as XOR (§13.4.3). **§2.10 Inclusive (OR) join** — the synchronizing merge (WCP-7, §13.4.3/Table 13.3): a **non-local** completion rule realized as gobpm's **conservative, two-tier** form (fast path = all incoming marked; slow path = condition-ignoring, cycle-guarded **reachability** DFS over the ADR-009 static graph — fire when no active track can still reach an un-marked incoming flow), **re-evaluated on token death as well as arrival** (the loop re-checks awaiting OR-joins on any track end/cancel/merge and can itself fire the join by promoting an awaiting track to survivor) — deliberately fixing Camunda 7's arrival-only deviation that hangs an OR-join when the awaited branch is interrupted; per-incoming-flow marking; ownership/mutex stay §2.4. Conservative variant chosen over the spec refinement clause (rarely material, errs only toward waiting). Implementation sliced: **XOR + OR-split first, OR-join its own SRD**; evaluation/reachability mechanics delegated to those SRDs (code-grounded). Answers the v.1 OR-join open question (§7); Complex/Event-Based and loop re-arming remain deferred (§4). Standard-grounded against `bpmn-spec/semantics/gateways.md` §13.4.2/§13.4.3; OR-join informed by the internal Camunda 7 OR-join analysis (§6). Refines ADR-001. The Exclusive/Inclusive splits and the OR-join (§2.10) all land in this change-set. |
| v.3 | 2026-06-19 | Ruslan Gabitov | Accepted. Adds **§2.11 Complex gateway** — an **activation-driven synchronizing join** (Discriminator / Partial Join, WCP-9/28/30/31; an explicit extension above the Common Executable Subclass, conformance §2.1.3). Converging Complex reuses §2.10's park/resume + reachability **wholesale**, changing only the completion rule. Activation is a disjunction of **triples** `(condition, count, requiredFlows)`: it **fires** when some triple holds — its data `condition` true, `arrived ≥ count`, and the `requiredFlows` gates all arrived; the completing arrival survives (last-in) and forks the outgoing subset (§2.8–§2.9); trailing tokens consumed. **Abort** (throw, fail the instance) when every triple is dead — count unreachable or a required gate unreachable — plus an Exclusive-style exhaustion no-match; the §2.10 anti-hang applied to the activation rule (exact, since counts are monotonic `≥` thresholds). Diverging Complex = the §2.9 split. **Engine note:** gobpm realizes §13.4.5's `activationExpression` as the structured triple form — the `count` and gate identities (`requiredFlows`) live in the triple, the `condition` stays a pure process-data expression — so per-gate `activationCount`s never enter the data namespace (no reserved names / collisions) while still covering count-thresholds, data-aware activation, and per-gate requirements; non-monotonic count rules are the omitted shape (§13.4.5 discourages them). **Validation:** per triple `1 ≤ count ≤ M`, `count ≥ |requiredFlows|`, `requiredFlows ⊆ incoming` — build + registration; out-of-range rejected. Scope: the single-pass converging activation join + the diverging split + the validation — **complete for the acyclic engine, no Complex-specific follow-up**; re-arming after a fire is the standard phase-2 *reset*, the engine-wide loop deferral identical to Parallel/OR (§4). Standard-grounded against `bpmn-spec/semantics/gateways.md` §13.4.5 + `conformance.md`. Also reconciles **§2.7** (the track→loop protocol) to document the reachability-join **block-park** (`AwaitSync` / `evParked` — the goroutine suspends and the loop resumes it) alongside the Parallel `AwaitingMerge` (goroutine returns) — a v.2 OR-join behaviour the §2.7 text had not captured. Refines ADR-001. The activation join lands in this change-set. |
| v.4 | 2026-06-20 | Ruslan Gabitov | Accepted. Adds **§2.12 Event-Based gateway** — the **deferred choice** (WCP-16, §13.4.4): a pass-through that subscribes to all its arms (intermediate Message/Timer/Signal/Conditional catch events or Receive Tasks) and routes by **which event fires first**. Core model — **the gate is the sole subscriber and router**: the token rests at the gate (never on an arm — a catch/receive node with an outgoing flow cannot hold a token, per the process-lifecycle termination rule), and on a fire the gate routes the event into the winning arm's own catch/receive behaviour and advances the token onto that arm's path. **Exclusive** (default): first fire wins, the other subscriptions dropped — a **loop-owned** race. **Parallel** is **start-only** (an instantiation construct — no mid-flow Parallel in BPMN, §10.6.6): a **completion gate** (verified §10.6.6/§13.2) — each arm proceeds as its event fires, only the instance's completion waits for all. **Instantiation** (`instantiate=true`, message-arms only): Exclusive-start = each event a new instance; Parallel-start = first event creates one instance, subsequent events correlate to it. **Retires the `TokenWithdrawn` state** — the spec's arm `Ready→Withdrawn` is subscription bookkeeping on the gate, not a token, so there is no withdrawn-token producer (correcting the earlier §4 anticipation). **Validation** (registration, via the §2.11 per-node hook): ≥2 arms; each arm a permitted catch/receive node with exactly one incoming flow (the gate); no `conditionExpression` on arm flows; no boundary events on a Receive-Task arm; message-only arms at start; correlation on Parallel-start. The only forbidden arm mix is a **Message catch event + a Receive Task** (BPMN §10.6.6 — both consume messages, ambiguous); Timer/Signal catch arms mix freely with a Receive Task. Standard-grounded against `bpmn-spec/semantics/gateways.md` §10.6.6/§13.4.4 + `state-machines/process-lifecycle.md` (§13.2), verified against the BPMN 2.0 PDF. Resolves the §4 Event-Based deferral; the Parallel instantiator (needs ADR-016 correlation) and Conditional arms (need a conditional waiter) stay deferred. Conception-ahead; the gate lands with the accompanying SRD. Refines ADR-001. |
| v.5 | 2026-08-02 | Ruslan Gabitov | Accepted. **Correction only — no contract change.** §2.11 described the Complex gateway as "an explicit extension above the Common Executable Subclass (conformance §2.1.3)". Both halves were wrong. There is no §2.1.3: §2.1 is *General*, §2.2 is Process **Modeling** Conformance, and Process **Execution** Conformance is **§2.3** — the mis-citation traceable to §2.1's own cross-reference paragraph, which is off by one against the spec's headings. And the **Common Executable Subclass is a Process *Modeling* sub-class** (§2.2.1), intended for tools that *emit* executable models and mandating XML Schema, WSDL and XPath — never this engine's target, since gobpm uses Go types, Go operations and goexpr/Lua by design. Consequence for this ADR: the Complex gateway is **not an extension**. §13.4.5 gives it a complete operational semantics and §2.3.1 obliges a conformant tool to "fully support and interpret" that semantics, so it was required all along; the WCP-9/28/30/31 patterns are why it is *valuable*, not why it was *optional*. The gateway's behaviour, validation and runtime protocol are untouched — every §2.11 prescription stands as written, which is why incoming pins to v.4 remain valid. Corrects the same erratum family as §10.3.4.1's Table 8.49 misreference; the scope authority itself was fixed in `docs/bpmn-spec/conformance.md` and [SAD-001](SAD-001-vision-and-architecture.md), §14. |
| v.6 | 2026-12-29 | Ruslan Gabitov | Accepted. **§2.13, new: the outgoing flows of an activity**, with an error when none is selected. **§2.4: the history names the survivor of a join.** **§2.6, §2.10: a token that reaches an Inclusive join after it has fired is consumed.** |
| v.7 | 2026-12-29 | Ruslan Gabitov | **Draft.** **§2.4.1, new: each execution scope has its own arrival state of a join.** Until now all iterations of a Sub-Process shared one state, so an Inclusive or a Complex join worked in the first of them only, and parallel iterations mixed their branches. **§2.10: reachability counts only the tokens of the same scope, and a token with an open or a dead-lettered incident counts.** §2.8, §2.9: a gateway without a flow to take fails as a node, and ADR-036, §2.1 decides what follows; the text said that the instance fails. **§2.11: a Complex join whose rule can't be satisfied any more waits**; until now it failed the instance. §2.10: the walk also goes from a boundary event to its activity and from a Link catch to its throws, and the join is asked again whenever a token leaves a node. §2.4.1: a firing takes one token of each flow. §2.11: a guard reads the data of the scope of the join. **§1, §2.3 to §2.7, §3, §5: the text tells of all types of joins.** It was written for the Parallel one, spoke of the Inclusive one as a later work, and of one arrival state for an instance. **§4 names the limits of the joins; plans and the state of the implementation are gone from the document**, with the former point 2.12.7: the Parallel instantiator and the Conditional arms are a part of the engine. **§2.10.1, new: a join that has fired begins a new round**, so a cycle of sequence flows can pass an Inclusive and a Complex join as often as it goes round. Until now such a join worked in the first round only. A Complex join consumes the late tokens of an ended round. An Inclusive join takes a late token as a new activation, as the standard says; v.6 let it consume the token. **§2.4.1: a scope isn't complete as long as a token waits at one of its joins, and a standstill and a deadlock are reported**; for a deadlock the host chooses between waiting and terminating; §3 said that the instance waits, and the engine completed it. A further token of one flow stays for the next round. New alternatives in §5. **§2.13: an activity that iterates chooses its flows once, after all iterations**; the text was silent, and a Multi-Instance took every flow. §2.12.1, §2.12.4: an instance of a Parallel start has a token on every arm; the text said that no arm ever has one. |
