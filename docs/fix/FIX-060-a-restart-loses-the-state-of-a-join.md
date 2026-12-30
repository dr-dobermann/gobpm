# FIX-060 «A restart loses the state of a join»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-29.
**Author:** Ruslan Gabitov.
**Branch:** `fix/joins-per-scope` (issues #448 and #450, each with its own FIX).
**Paired doc:** FIX-059, on which this one builds.
**Upstream:** ADR-033 v.9 §2.1, §2.2, §2.10; ADR-005 v.7 §2.4.1; ADR-036 v.2 §2.2.

**Grounded in (internal artifacts):**
- `internal/instance/checkpoint/document.go`: `CurrentSchema`, `Document`, `TrackRecord`,
  `Unmarshal`.
- `internal/instance/checkpoint_capture.go`: `captureDocument`, `trackRecord`, `eventOwed`;
  `restore.go`: `restoreFrom`, `restoreTracks`, `restoredTrack`; `loop.go`:
  `adoptRestored`, `spawnInitial`, `fireOrJoin`, `applyMerged`, `parkOnIncidents`.
- `internal/instance/scope_runtime.go`: `adoptRestoredScopes`;
  `compensation_watch.go`: `adoptRestoredSweeps`.

---

## §1 Symptoms

### §1.1 A join forgets its arrivals and its firing (#450)

An instance without iterations is saved while a branch still waits, then restored. Then
the last branch arrives. Measured on master (`5ba7de92`), five runs for each row with the
same result:

| At the moment of the record | After the restart |
|---|---|
| parallel join, 2 of 3 branches arrived | `Completed`; the step behind the join is **left out** |
| inclusive join, 2 of 3 arrived | the step runs, then the instance **waits forever** |
| complex join, threshold 3, 2 of 3 arrived | the instance **fails** |
| complex join, threshold 1, already fired | the step runs **twice** |
| any join, 1 of 2 arrived | works |

### §1.2 A restart during a compensation fails

A completed Sub-Process is compensated by its compensation Event Sub-Process. The record is
taken while the handler waits inside. The restored instance is abandoned:

```
restored scope "/sw/sp-6739491826541647173" has no host track — the checkpoint's
scope and track tables disagree
```

---

## §2 Root Cause Analysis

- **§2.1** `TrackRecord` has the node of a token and not the flow that brought it. The
  restored tokens arrive again without a flow. The join marks an arrival by its flow, so
  two of them count as one. With one arrived token the number is right by chance.
- **§2.2** Nothing in the document says that a join has fired, or which token was its
  survivor.
- **§2.3** A track arrives by itself, under the mutex of the node, and the loop hears of it
  later. A record taken in between can show the survivor behind the join and the absorbed
  tokens still in front of it.
- **§2.4** `captureDocument` leaves out the track of a running compensation handler,
  because the sweep record restarts it. It keeps the scopes and the tokens that the handler
  has opened, and the calls that the handler or its scopes have made. After the restore
  they have no host and no caller.
- **Not caught:** the restore tests have no process with a join, and every compensation
  handler in them is a task.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The tokens carry their flow and the survivor's mark, the document lists the fired joins; a restored token arrives again | the join decides by its usual rule; one rule for both cases | a new schema | chosen |
| B. The document has the arrival table of each join | nothing is replayed | the same fact in two tables that can disagree: the token at the join and its mark | rejected |
| C. No record while a token is on its way through a join | no new fields | the arrivals themselves are still lost | rejected |
| D. Schema 7 stays, the new fields are optional | an older engine can take the instance back | it would ignore them and leave steps out in silence, the defect of §1.1 | rejected |
| E. A record of an earlier engine: guess the flow in every case | every instance comes back | a wrong guess skips or repeats a step without a word | rejected, ADR-033 v.9 §2.10 |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/checkpoint/document.go`

`CurrentSchema` becomes 8. An engine without this change refuses such a record.

```go
type TrackRecord struct {
	// …
	// InFlow is the flow that brought the token to a converging join; empty elsewhere.
	InFlow string `json:"in_flow,omitempty"`
	// Survivor says that the token has passed the join and goes on into the node.
	Survivor bool `json:"survivor,omitempty"`
}

// JoinRecord names a join that has fired in an open scope.
type JoinRecord struct {
	NodeID    string `json:"node_id"`
	ScopePath string `json:"scope_path"`
}

type Document struct {
	// …
	FiredJoins []JoinRecord `json:"fired_joins,omitempty"`
}
```

#### §3.2.2 `pkg/exec`, `pkg/model/gateways`

`ReachabilityJoin` and `ActivationJoin` get two more methods. A Parallel join is empty after
it has fired, so it has nothing to tell.

```go
HasFired(scopeID string) bool
// RestoreFired puts the join into the state "has fired, nobody waits".
RestoreFired(scopeID string) error // an empty scopeID is refused
```

`ComplexGateway.RequiresFlows() bool` says whether a triple names required flows.

#### §3.2.3 The record: `internal/instance`

- `trackRecord` writes `InFlow` and `Survivor` of a track whose node is a converging join,
  whether it waits there, is about to arrive or has passed.
- `captureDocument` lists the fired joins of the open scopes. An instance collects its
  joins once, when it is built.
- **A firing is shown whole.** `synchronize` counts a move as owed (`movesOwed`) before
  `Arrive`. If the join isn't complete, it takes the count back before it reports that it
  waits. If it is, `evMerged` says so by `owed`, as `evMoved` does, and `applyMerged` takes
  the count back on the loop. `eventOwed` holds the record
  back in between, and the event that follows writes it. The mark of the survivor is set
  before the event is sent. A join that the loop fires needs nothing of this:
  `fireOrJoin` sets the mark and removes the absorbed tokens in one step of the loop.
- **A running compensation handler.** `captureDocument` leaves out the scopes that the
  handler has opened and everything under them: data, tracks, ledgers, boundaries, sweeps,
  ad-hoc states, incidents and fired joins. An incident of an earlier run of such a scope
  stays. The calls made there and the call of a handler
  that is itself a Call Activity go into the new field `SweepRecord.Calls`, the ids of the
  children, and not into `Document.Calls`. If the handler compensates something itself, its
  sweep is left out too, and the calls of that inner handler go into the sweep around it.
  An instance with an incident in such a scope
  stays in memory without a change: the host of the handler waits for its scope, so the
  loop goes on.

#### §3.2.4 The restore: `internal/instance`

- `restoredTrack` gives the first step its incoming flow and its mark. A survivor passes
  `synchronize`; any other token arrives again. A token that comes to a fired join is
  consumed by the usual rule for a late one.
- A token at a Parallel join whose scope isn't open in the record is left out, in a record of
  any schema: it is a leftover (FIX-059 §2.7). The other joins leave none. At any other node such a token fails the
  restore with an error that names the track and the scope.
- In a record of any schema a token at a join that an open incident names is the attempt of a
  retry, so it is the survivor: it goes on and takes no flow.
- `adoptRestoredSweeps` re-attaches the children that a sweep names and cancels them before
  its handler starts, also when the scope of the sweep is already canceled. A child that
  has ended is left as it is. A child that can't be found fails the restore, as for any
  recorded call.
- `RestoreFired` is called after the scopes are adopted and before the first track is
  spawned.
- A join that the loop decides is asked by the first event after `spawnInitial`, so all
  tokens and incidents are back by then. The arrival at a Parallel join, and the last one at
  an Inclusive join, are decided on the track. That needs no other token: every flow has
  delivered one.
- A record of schema 8 is checked, and the restore fails with an error that names the
  function, the track or the join:

| The record | Outcome |
|---|---|
| a token at a converging join has neither `in_flow` nor `survivor` | refused |
| `in_flow` isn't an incoming flow of the node | refused |
| two tokens wait at one join of one scope with the same `in_flow` | restored: the join counts them as one, as it did before the restart (ADR-005 v.7 §4) |
| a fired join names a node that isn't a join, or a scope that isn't open | refused |

- **A record of schema 7 or older.** For each scope and join, the tokens at the join take
  the free flows, by the rule of ADR-033 v.9 §2.10. A flow is free if the walk back of
  FIX-059 §3.2.4 finds no token of the scope, no open and no dead-lettered incident on it.
  The tokens of the join itself don't count. Any order will do: the join doesn't tell
  its tokens apart otherwise.

| Tokens and free flows | Parallel, Complex without required flows | Inclusive | Complex with required flows |
|---|---|---|---|
| as many flows as tokens | restored | restored | refused |
| more flows | refused | restored | refused |
| fewer flows | refused | refused | refused |

  The error: `the record doesn't say by which flows the tokens at join "<name>" came`,
  with the node, the scope and both numbers.
- **An old record with the scopes of a handler** (§1.2) can be read as well: a scope whose
  recorded host is in no table is left out with everything under it, if the document has a
  sweep that runs in the scope around it. Without such a sweep the restore fails as before.
  A call in such a record belongs to a handler, and its child is canceled, in two cases: its
  track stands in a scope that is left out, or its track is in no table and its node is the
  handler that a sweep is running (`Running.HandlerID`). Any other call without a track is
  refused as before.

#### §3.2.5 The children of a handler: `pkg/thresher`, `internal/instance`

Wherever the engine reads `Document.Calls`, it takes the children of the sweeps as well:
`callTree.claim` claims and rebuilds them with their caller, and `endOrphan` ends them.
`giveUp` releases them if the caller can't be restored. Without the claim such a child isn't
in the engine, and its cancel does nothing. A called instance is resumed before its caller,
so it may run for a moment before it is canceled.

#### §3.2.6 Guides and CHANGELOG

`docs/guides/operating/persistence.md`: what a restart does with a join, and when a record
of an earlier engine is refused. `CHANGELOG.md`: §1.1 and §1.2 under *Fixed*, schema 8 and
the refusal under *Changed*.

---

## §4 Verification

### §4.1 Regression tests

T-1 to T-18 and T-21 in `internal/instance/join_restore_test.go`, T-19 and T-20 in
`pkg/thresher/join_restore_test.go`.

| # | Test | Assertion |
|---|---|---|
| T-1 | the rows of §1.1, each for a branch that comes and for one that never comes | the step behind the join runs as often as without a restart |
| T-2 | the same join in the second of three iterations, for the three kinds of iteration | every iteration runs the step once |
| T-3 | a record of every save while the branches of each join arrive | each instance restored from it runs the step exactly once |
| T-4 | the survivor is recorded in the join node | it goes on, and no token waits |
| T-5 | the survivor has an incident at the join; restart, then retry | the step runs once |
| T-6 | a branch has an open incident when the record is written; restart | the join doesn't fire before the retry |
| T-7 | in the root scope and in an iteration: a fired Inclusive and a fired Complex join, the late branch comes after the restart | the token is consumed |
| T-8 | the refused records of schema 8, §3.2.4 | an error that names the track or the join |
| T-9 | records of schema 7: each cell of the second table of §3.2.4 | the outcome of the cell |
| T-10 | a record of schema 7 where a free flow could still get a token from a boundary event, a Link or a dead-lettered incident | that flow isn't given away |
| T-11 | the restart of §1.2, with a new record and with one of schema 7 | the handler runs again from its beginning, and the instance completes |
| T-12 | an incident inside the handler of §1.2; the same with a restart before the retry | a retry finishes the compensation; after the restart the handler runs again, and the record has no incident of the first run |
| T-13 | a scope without a host and without a sweep | refused as before |
| T-14 | on the loop, `Arrive` has completed the join and `evMerged` isn't applied yet, when a record is asked for | nothing is written, and the event that follows writes it |
| T-15 | after a join that the loop has fired, the survivor forks | no record is written between the move and the fork |
| T-16 | two tokens at one join with the same `in_flow` | restored, and the join counts one |
| T-21 | a restored instance with a fired join is recorded and restored once more | the join still consumes its late token |
| T-17 | a record of schema 7 has a leftover token of a closed scope; the same scope with a token at another node | the first is left out, and the instance completes; the second is refused |
| T-18 | a record of schema 7 with the retry of FIX-059 §1.3 that waits at an Inclusive and at a Complex join | the retry goes on, and the incident is closed |
| T-19 | an engine with a repository: the handler is a Call Activity, or calls one inside, in two parallel iterations or from a handler of its own, and the child waits; the engine is restarted, with a record of schema 8 and of schema 7 | the record of each first child is `Terminated`, the handler calls anew, once for each, the caller completes |
| T-20 | the same, and the caller can't be restored; the same, and the scope of the sweep is canceled at the start | no child of the handler goes on running |

T-1, T-3, T-7 and T-11 fail on master.

### §4.2 The gate

`make ci` passes, judged by `.ci/last-run.json`. The tests of `internal/instance` and
`pkg/thresher` run 15 times with the race detector.

---

## §5 Prevention

T-3 reads every record that is written during a join. A new state of a join that isn't
recorded shows there, whatever the moment.

### Known limits

- A record of an earlier engine can't say that a join has fired. A late branch counts there
  as a first one, as it does today (ADR-033 v.9 §2.10).
- A record of schema 7 doesn't tell a leftover of an earlier pass from a token of the present
  one under the same path. If their number happens to match the free flows, the join fires.
- The number of free flows says nothing about two tokens that have come by one flow. If a
  record of schema 7 has them at a Parallel join, and nobody can come by another flow any
  more, that flow counts as taken. Before the restart such an instance could never end.
- A record doesn't say in which order the tokens have come. Which of them goes on may differ
  after a restart; the step behind the join is the same.
- A record of schema 4 to 6 doesn't name the host of a scope. With the scope of a running
  handler it is refused, as before.
- The effects of a compensation handler are repeated from its beginning after a restart, as
  for a task today. Its old called instance may do a step before it is ended (§3.2.5).

---

## §6 Regressions and side effects

- An instance that this version has saved can't be restored by an earlier one. In a group of
  engines all of them have to be updated before an instance moves between them.
- An instance of an earlier version whose record is refused stays in the store as it is. It
  went on before, with a step left out or repeated.
- A child instance that a compensation handler was waiting for is canceled by a restart, and
  the handler starts a new one.
- Rollback: revert the commit. The records of schema 8 can't be read after that.

---

## §7 Related

- FIX-059 gives each scope its own state; a record without that would mix the iterations.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Documents | `b1819bd1`, `a0fd5da6` | ADR-033 v.9, this document |
| Joins in the record | `1fc4753c` | schema 8, the check of a record, the free flows of an older one; T-1 to T-10, T-14 to T-18, T-21 |
| An endless activity | `dc8af28c` | the step of an activity with parallel iterations |
| Compensation handlers | `e8d5483c` | `handler_record.go`, `SweepRecord.Calls`, the claim of the children; T-11 to T-13, T-19, T-20 |
| External review | `bb1c344f`, `d203e2bc` | the calls of an inner sweep, incidents of an earlier run, sharper tests |

### §8.2 Where the work differs from the first draft

**A handler has no track.** The draft named a handler by the track of its caller. A handler that
is a Call Activity itself is in no table, so the node of the running handler tells it.

**A compensation handler may compensate.** Its own sweep is left out of the record with the
rest, and the calls of that inner handler were lost with it. They go into the sweep around
it.

**An activity with parallel iterations never ended** if it had no outgoing flow. Every
compensation handler with parallel iterations is such an activity, and a test of this change
found it.

### §8.3 Backlog

A crash between the record of a caller and that of its called instance can still lose one of
them. ADR-033 §2.10 has to decide what happens then. It gets an issue of its own.

---

## §9 Open questions

None.
