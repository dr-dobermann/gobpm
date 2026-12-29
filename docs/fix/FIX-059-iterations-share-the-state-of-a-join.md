# FIX-059 «Iterations share the state of a join»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-29.
**Author:** Ruslan Gabitov.
**Branch:** `fix/joins-per-scope` (issues #448 and #450, each with its own FIX).
**Paired doc:** FIX-060, which builds on this one.
**Upstream:** ADR-005 v.7 §2.4.1, §2.10, §2.11; ADR-009 v.2 §2.2, §2.4; ADR-036 v.2 §2.3, §2.6.

**Grounded in (internal artifacts):**
- `pkg/exec/exec.go`: `SynchronizingJoin`, `ReachabilityJoin`, `ActivationJoin`.
- `pkg/model/gateways`: `ParallelGateway.Arrive`; `InclusiveGateway.Arrive`, `Recheck`,
  `IsTrailing`; `ComplexGateway.Record`, `Recheck`.
- `internal/instance/track.go`: `synchronize`, `synchronizeActivation`; `loop.go`:
  `spawn`, `interrupt`, `applyMerged`, `recheckAwaitingJoins`, `recheckJoin`;
  `reachability.go`: `joinPositions`, `reachesOccupied`; `activation.go`: `guardEval`;
  `incident.go`: `retryIncident`, `dropIncident`, `overtakeIncidents`.

---

## §1 Symptoms

Each case was measured on master (`5ba7de92`).

### §1.1 Steps behind a join are left out in the later iterations (#448)

A Sub-Process of three iterations forks into two branches, joins them and runs one step.
The step must run three times. Five runs for each cell:

| Join | Standard Loop, sequential Multi-Instance | parallel Multi-Instance |
|---|---|---|
| parallel | 3 | 2 or 3 |
| inclusive | **1** | **1**, sometimes a hang |
| complex, threshold 1 or 2 | **1** | **1**, sometimes a hang |

Where it doesn't hang the instance is `Completed`, and nothing is logged.

### §1.2 An iteration waits for its neighbour

Two parallel iterations with an inclusive split and join. Iteration 0 takes branch A only,
iteration 1 takes A and B, and B waits for a condition. Iteration 0 doesn't pass its join
until B of iteration 1 goes on (5 of 5 runs).

### §1.3 A retry of a step that failed in the join never ends

An Inclusive or a Complex join with two conditional outgoing flows, none of which is true.
The gateway fails, an incident opens. The conditions become true and the operator retries:
the retry waits at the join forever, and the incident stays open.

### §1.4 A join doesn't see a branch that comes by a boundary event or a Link

A branch reaches the join only from a boundary event of an activity that still runs, or
from a Link catch whose throw has not been reached yet. The other branch arrives. An
Inclusive join fires at once, and the late token is consumed as a trailing one. A Complex
join with threshold 2 **fails the instance**: "activation rule is unsatisfiable".

### §1.5 A guard doesn't see the data of the iteration

A Complex join in a parallel iteration has a guard that reads `loopCounter`. The value is
not found, no triple holds, and the instance fails. A condition of an outgoing flow of the
same gateway reads the value.

### §1.6 A second token of one flow is left behind

An Exclusive merge leads two tokens to an Inclusive join by one incoming flow, or to a
Complex one. Both come before the other branch. The join fires with the first one; the
second one waits forever, and the instance never ends (6 of 6 runs).

### §1.7 An absorbed token can go on

By reading, confirmed by a test that holds the moment: a token has arrived at an Inclusive
join and hasn't noted yet that it waits, when another one completes the join. The step
behind the join would run twice.

---

## §2 Root Cause Analysis

- **§2.1** All iterations run the nodes of one body (ADR-009 v.2 §2.2). The gateways hold
  one set of `arrived`, `order` and `fired` for the node, so the second iteration finds a
  join that has fired, and parallel iterations put their arrivals into one set.
- **§2.2** `joinPositions` collects the nodes of all live tokens of the instance, whatever
  their scope.
- **§2.3** `retryIncident` starts a track at the failed node. The track runs `synchronize`
  as any other, with no incoming flow, and so it arrives a second time.
- **§2.4** `dropIncident` takes the failed token out of the positions, so a join stops
  waiting for it. ADR-005 v.7 §2.10 wants it to count. `overtakeIncidents` does the same
  rightly, but no join is asked after it. `retryIncident` leaves the position of the failed
  track behind for good, so a join waits for a token that has gone elsewhere.
- **§2.5** `reachesOccupied` walks from a node to the sources of its incoming flows. A
  boundary event and a Link catch have none. The joins are asked again only when a track
  ends, is merged or parks (`recheckAwaitingJoins`, `recheckParked`), and not when a token
  moves on.
- **§2.6** `guardEval` opens its frame at the root scope.
- **§2.7** A token that waits at a Parallel join doesn't hold its scope (`evAwaiting` calls
  `decScope`). If the other branch ends elsewhere, the scope completes, and the track stays
  in the positions and in every later record, under the path of the next pass.
- **§2.8** `Arrive` and `Record` note only the first track of a flow. The firing absorbs
  the noted ones, so nobody wakes the second.
- **§2.9** `updateState` overwrites any state. The loop sets `TrackMerged`, the track then
  sets `TrackAwaitSync` over it, and is woken as if it were the survivor.
- **Not caught:** no test has a joining gateway inside an iterated Sub-Process, and none
  retries an incident of a gateway that joins.

---

## §3 Solution

### §3.1 Alternatives considered

ADR-005 v.7 §5 rejects a copy of the node for each iteration, the state on the loop, and
clearing after the firing. What is left to decide here is how the node tells the scopes
apart.

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. By the path of the scope | the track has it already | passes in turn open their scopes under one path; a canceled track that is still on its way to the join would mark the join of the next pass | rejected |
| B. By an id that the loop gives to every run of a scope | a late token of an ended run can only mark a state that nobody reads | one more field of a track | chosen |
| C. The arrival is made by the loop and not by the track | no late arrival at all | every arrival at a Parallel join waits for the loop; ADR-005 v.7 §2.4 leaves it to the track | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/exec/exec.go`

A breaking change of the contracts of a join. `scopeID` names one run of an execution scope.
It is opaque for the node.

```go
type JoinScopes interface {
	// Withdraw takes back the arrival of a token that is canceled.
	Withdraw(scopeID, trackID string)
	// EndScope forgets the arrivals of a scope that is over.
	EndScope(scopeID string)
}

// SynchronizingJoin: NodeExecutor, JoinScopes and
Arrive(scopeID, incomingFlowID, arrivingTrackID string) (complete bool, merged []string, err error)

// ReachabilityJoin: SynchronizingJoin and
Recheck(scopeID string, fc FlowChecker) (complete bool, survivor string, merged []string)
IsTrailing(scopeID, arrivingTrackID string) bool

// ActivationJoin: NodeExecutor, JoinScopes and
Record(scopeID, incomingFlowID, arrivingTrackID string) (firedAlready bool, err error)
Recheck(scopeID string, eval GuardEval, fc FlowChecker) (Decision, error)
```

- `Arrive` and `Record` return an error for an empty `scopeID` or `arrivingTrackID` and for
  a flow that doesn't come into the gateway. The error names the function and the
  parameter. A host can cause none of them, so it is an invariant violation and fails the
  instance. It opens no incident, because an arrival can't fail (ADR-033 v.9 §2.10).
- `Recheck` and `IsTrailing` of a scope without a state answer "not complete" and "no".
  `Withdraw` and `EndScope` of an unknown scope or track do nothing: a late call is usual.

#### §3.2.2 `pkg/model/gateways`

- New file `joinscopes.go`: the state of one scope (`arrived`, `order`, `fired`) and a table
  of such states by `scopeID` under one mutex. The three gateways use it in place of their
  own fields. `Withdraw` removes the track from `arrived` and `order`.
- `ParallelGateway.Arrive` drops the state of the scope when it fires, so the join is empty
  again. The other two keep it with `fired` set until `EndScope`.
- `Clone` starts with an empty table.
- An Inclusive and a Complex join note every track that comes by a flow. The flow counts
  once; the firing absorbs all of them.

#### §3.2.3 `pkg/model/events`

`IntermediateThrowEvent.LinkTarget()` returns the paired catch, which only the setter knew.

#### §3.2.4 `internal/instance`

- **The id of a scope.** The loop numbers the runs: a scope gets its number when its entry
  is put into `ls.scopes` (`handleScopeOpen`, `adoptRestoredScopes`,
  `adoptRestoredGroups`), and the id is the path and the number. The root scope has one id.
  `spawn` puts the id into the track before its goroutine starts, so every kind of track
  has it: a fork, a handler, a continuation, a retry and a restored one.
  `adoptRestoredIncidents` does the same for the track of an incident, which isn't spawned.
- **The end of a scope.** Every place that takes an entry out of `ls.scopes` calls
  `EndScope` for all joins of the instance: `completeScope`, `cancelScope`,
  `interruptScopeSiblings` and `forget`. They go through one function. The running tracks
  of a scope that ends early are interrupted first, so none of them arrives after it.
- **The leftover of a Parallel join.** When a scope completes, the tokens that still wait at
  a Parallel join in it are over. `completeScope` cancels their tracks and takes them out
  of `position`, so no record has them.
- **The first tokens of an Event Sub-Process** get the flow of the start event that brought
  them. `seedScope` gives them none today, and a start event may lead straight to a join.
- **An interruption.** `interrupt` calls `Withdraw` at once and takes the track out of
  `parked`. A track learns of its cancel later than the loop decides it, so the track
  checks for it and arrives in one step, under a mutex that `interrupt` takes to cancel: it
  arrives before the cancel and is withdrawn, or it doesn't arrive. Without the withdrawal a
  recheck finds arrivals without a token that can still come, and a Complex join fails the
  instance. The position of a running track stays until its end, because a move that is
  still on its way needs it for the compensation ledger; `joinPositions` leaves out
  interrupted tracks. The position of a track without a goroutine, which waits at a Parallel
  join or has an incident, is removed at once, and one that waits is marked as canceled.
- **Reachability.** `joinPositions` takes the tokens of one scope id only, for the occupied
  nodes and for the arrival in transit. `recheckAwaitingJoins`, now `recheckJoins`, asks each
  pair of a join and a scope once.
- **The walk back** goes from a boundary event to the activity it is attached to, and from
  a Link catch to all its throws in the same container. The visited set covers these steps
  too.
- **When a join is asked.** The loop asks the waiting joins of a scope once after each event
  that takes a token of it off a node: an end, a merge, a move, a wait at a Parallel join, a
  failure that is caught, *Resolve* and an overtaken incident. It does so after the whole
  event is handled, so a token that the event has started is already there. While a track
  of the scope owes its fork (`forking`), the joins of the scope aren't asked; `evFork`
  asks them. They aren't asked either while a running track is on an End Event: a
  Terminate there would come too late for a Complex join, which fails the instance as soon
  as its rule can't be satisfied. The end of the track asks them. For the same reason the
  joins of a Transaction that is being canceled, and of the scopes in it, aren't asked
  while the compensation runs; those of a compensation handler are. A Compensation End
  Event that waits for its handlers doesn't hold the joins up.
- **The guard** is evaluated in a frame at the scope of the join.
- **The survivor.** `retryIncident` marks the new track as past the join if the node is a
  converging join, and `synchronize` lets it through. An incident there is always that of
  a survivor. The mark belongs to the step (`stepInfo`) and not to the track: it stays until
  the track leaves the node, and the next step has none. `retryIncident` also takes the
  position of the failed track away when it spawns the new one.
- **Dead letters.** `dropIncident` keeps the position of the failed token, and
  `adoptRestoredIncidents` brings it back for a dead-lettered incident as well, without its
  boundaries. The end of the scope takes the position away. The incident keeps that
  (`scopeGone`, recorded as `scope_gone`), because a later run of the scope has the same
  path: after a restart the dead letter must not hold a position there.

- **`TrackMerged` is final.** `updateState` compares and sets under the lock of the track,
  together with its history, which the loop and the track may write at once here.

#### §3.2.5 Guides and CHANGELOG

`docs/guides/gateways/{parallel,inclusive,complex}.md` and
`docs/guides/concepts/process-execution.md` show the signatures. `CHANGELOG.md`: the new
contracts under *Changed* as **breaking**, the symptoms under *Fixed*.

---

## §4 Verification

### §4.1 Regression tests

T-8 to T-10, T-16, T-17 and T-21 in `internal/instance/join_waits_test.go`, T-1 to T-7 and
T-11 to T-15 in `join_scope_test.go`, T-22 and T-23 in `join_restore_test.go` beside it,
T-18 to T-20 in `pkg/model/gateways`.

| # | Test | Assertion |
|---|---|---|
| T-1 | three iterations, for each kind of iteration and each join: parallel, inclusive, complex with threshold 1 and 2 | the step behind the join runs three times, and the instance completes |
| T-2 | two parallel iterations, one waits in its branch B (§1.2) | the other one passes its join before B goes on |
| T-3 | a pass ends early by a Terminate End Event while one branch waits at the join, and by a completion condition | the next pass waits for both of its own branches |
| T-4 | a branch arrives at the join after its scope was canceled, and the next pass runs under the same path | the next pass waits for both of its own branches |
| T-5 | an interrupting Event Sub-Process starts while one branch waits at a Complex join with threshold 2, and at a Parallel one | the handler runs to its end, and the instance completes |
| T-6 | a join in a non-interrupting Event Sub-Process that runs twice at once | each run passes its own join |
| T-7 | a Sub-Process nested in a branch of an Inclusive join, with a token inside | the outer join waits until the nested Sub-Process ends |
| T-8 | the retry of §1.3, for an Inclusive and a Complex join | one step behind the join, the incident is closed, the instance completes; an Inclusive join further down isn't held up |
| T-9 | a branch of an Inclusive join has an incident: open, then given up; another run with a boundary event that overtakes it and leads elsewhere; another with a retry that succeeds, after which the token goes elsewhere; a first failure that an Error boundary event catches and leads elsewhere; *Resolve* of an activity that has no outgoing flow and has a boundary event to the join | the join waits in the first two cases; it fires in all others, and where there is an exception path, while that path still waits |
| T-10 | the two models of §1.4, with an Inclusive and a Complex join; then the activity ends without its boundary event, and its token goes to an End Event or to a Parallel join that waits for the first one | the join waits; it fires with the late branch, or without it as soon as the activity has ended elsewhere |
| T-11 | the guard of §1.5, in parallel iterations | it reads the value of its own iteration |
| T-12 | parallel iterations execute one join node at the same time, under the race detector | no race |
| T-13 | a pass leaves a token at a Parallel join, because its other branch ends elsewhere | the next pass waits for both of its own branches, and no record has the old token |
| T-14 | a compensable activity has completed, and an interrupting Event Sub-Process starts before the loop hears of the move | the handler compensates the activity |
| T-15 | the start event of an Event Sub-Process leads to a join directly and through an activity | the join waits for both, and the instance completes |
| T-16 | a token has forked and the loop has the move but not the fork, when another track ends | the join doesn't fire before the new branches are there |
| T-17 | two joins directly behind each other | the second one waits for its own branches |
| T-21 | a token waits at a Complex join with threshold 2, and the other branch goes to a Terminate End Event of the Sub-Process; another run in which an End Event fails; a Transaction whose other branch goes to a Cancel End Event, with an Inclusive and a Complex join, while the compensation handler has a join of its own | the Sub-Process ends and the instance completes; the join of the Transaction isn't asked, the one of the handler is; the failed End Event doesn't hold the join up |
| T-18 | the three gateways with two scope ids: arrivals mixed, `EndScope` of one, `Withdraw` of a track | the other scope is untouched; an ended scope starts empty |
| T-19 | `Arrive` and `Record` with an empty scope, an empty track and a foreign flow | an error that names the function and the parameter |
| T-20 | an unknown scope in every other method | no effect and no panic |
| T-22 | two tokens come by one flow and wait, then the other branch comes; each kind of join | one step behind the join, and the instance completes |
| T-23 | a token is absorbed between its arrival and its note that it waits; a Parallel and an Inclusive join | it doesn't go on, and its last state is `TrackMerged` |

T-1, T-2, T-8, T-10, T-11 and T-22 fail on master.

### §4.2 The gate

`make ci` passes, judged by `.ci/last-run.json`. The tests of `internal/instance` and
`pkg/model/gateways` run 15 times with the race detector.

---

## §5 Prevention

T-1 walks the kinds of iteration and the kinds of join in one table, so a new kind is one
more row. The compiler finds every join that doesn't know its scope.

### Known limits

- A cycle of sequence flows inside one scope still fires an Inclusive and a Complex join
  once (ADR-005 v.7 §4). That is #451.
- A scope completes although a token waits at a Parallel join in it (§2.7), as before.
- Two tokens on one incoming flow of one join count as one (ADR-005 v.7 §2.10).

---

## §6 Regressions and side effects

- A process that has relied on steps left out now runs them.
- An Inclusive join waits longer where a boundary event or a Link can still bring a token,
  and where a branch has a dead-lettered incident. Such an instance needs the operator: it
  waits until its scope is canceled.
- A host that implements a join of its own, or calls these methods, has to change its code.
- Rollback: revert the commit.

---

## §7 Related

- FIX-060 keeps the state of a join in the record.
- FIX-057 §8.3 named this defect as its backlog.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Documents | `b1819bd1`, `a0fd5da6` | ADR-005 v.7, ADR-033 v.9, this document and FIX-060 |
| State by scope | `07156920` | `joinscopes.go`, the id of a scope, `Withdraw`, `EndScope`, the guard; T-1 to T-7, T-11 to T-15, T-18 to T-20 |
| When a join is asked | `6c5c4096` | the walk back, `recheckJoins`, the survivor of a retry, dead letters; T-8 to T-10, T-16, T-17, T-21 |
| Two more defects | `1fc4753c` | two tokens of one flow, `TrackMerged`; T-22, T-23 |
| External review | `32e883f5`, `bb1c344f`, `d203e2bc` | the identity of an Event Sub-Process, the dead letter of an earlier pass, the data scope of a failed start, sharper tests |
| Second pass | `a7abbd65` | conditions that are armed after an interruption, subscriptions left by a failed arm |

### §8.2 Where the work differs from the first draft

**A cancel and an arrival race.** The draft withdrew the arrival of a canceled token. A track
learns of its cancel later than the loop decides it, so it could arrive after that. The check
and the arrival are one step now.

**Asking a join more often shows more.** A join that is asked whenever a token leaves a node is
also asked at moments that never mattered before: while a fork is owed, on an End Event that
is about to end the scope, and while a Transaction is being canceled. Each of them needed a
rule in ADR-005 §2.10.

**An Event Sub-Process had one identity for all scopes.** The hub took the armed start events of
all parallel iterations, and of all instances of the process, for one subscriber, so a trigger
started one handler only. The identity names the instance and the scope now.

### §8.3 Backlog

- A join works once in a cycle of sequence flows: #451.
- A scope completes although a token waits at a Parallel join in it: #452.

---

## §9 Open questions

None.
