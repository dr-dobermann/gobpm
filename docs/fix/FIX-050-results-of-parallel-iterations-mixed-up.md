# FIX-050 «Results that arrive together for parallel iterations are mixed up»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/subprocess-tasks-release` (found while FIX-049 was prepared).
**Paired doc:** FIX-049.
**Upstream:** ADR-006 v.6 §2.9.1; ADR-033 v.7 §2.3.

**Grounded in (internal artifacts):**
- `pkg/model/activities/user_task.go`: `ProcessEvent`, `Exec`, `completedOutputs`;
  `service_task.go`: `ProcessEvent`, `execWorkerOutcome`, `outcome`;
  `call_activity.go`: `ProcessEvent`, `Exec`, `outcome`.
- `pkg/model/activities/receive_task.go`: `Exec`, which already does it right.
- `internal/instance/track.go`: `deliver`; `execenv.go`: `ReceivedItem`;
  `internal/scope/frame.go`: `SetReceived`, `Received`.

---

## §1 Symptoms

All on master, with a parallel Multi-Instance Sub-Process, and without a repository too.

### §1.1 The result of a worker replaces another one

Eight iterations with an external-worker task each; the eight reports come at once, with
the results `r0` to `r7`. A step behind the task reads the result in its own iteration.
Without the race detector 84 runs of 100 lose at least one:

```
map[r0:1 r1:1 r2:1 r4:2 r5:1 r6:1 r7:1]
```

`r3` is lost, and its iteration goes on with `r4`. Nothing is reported. With the race
detector 20 runs of 20 fail, and up to six results of eight are lost.

### §1.2 The answer of one person is taken for that of another

The same with human tasks: `a2` is there twice and `a4` is missing. The race detector
names `UserTask.completedOutputs`.

### §1.3 The outcome of a called process

The race detector reports `CallActivity.outcome` in 4 runs of 20. The outcome says whether
the called instance has failed, so by the code a failed call can pass for a completed one,
and the reverse. That was not seen, only the race.

---

## §2 Root Cause Analysis

- **§2.1** `deliver` calls `ProcessEvent` of the node, which keeps the completion in a
  field, and `Exec` reads the field later. The tokens of all iterations of a Sub-Process
  walk over the same nodes of the instance, each on its own goroutine. Between the two
  steps of one the other writes.
- **§2.2** ADR-006 v.6 §2.9.1 forbids it: "no mutable payload slot lives on a node". SRD-085
  carried that out for messages: the execution takes the payload, and `ReceiveTask` reads it
  from its environment. The three completions, which come the same way, stayed as they were.
- **§2.3** The snapshot refuses a parallel Multi-Instance directly over a worker task
  (`parksOnWorker`), but not one over a Sub-Process with a worker task inside. There each
  iteration has its own token and its own job, so nothing has to be refused.
- **Not caught**, because the tests give the answers one after another, and each one is
  taken before the next comes.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. A lock in the node | small | no race any more, but still one place for N results | rejected |
| B. A map in the node, by track | the nodes stay as they are | the node still has state of the execution, and somebody has to clean it | rejected |
| C. A copy of the node for each iteration | no node changes | flows, boundaries and the identity of the node refer to the original | rejected |
| D. The execution keeps what was delivered to it, and the node reads it from its environment | the way of `ReceiveTask`; follows ADR-006 v.6 §2.9.1 | the three nodes need an environment that has it | chosen |

### §3.2 Changes by file

- **`pkg/exec`.** An optional capability of the runtime environment,
  `Delivery() flow.EventDefinition`: what was delivered to this execution, `nil` if
  nothing was.
- **`internal/instance/track.go`, `activity_exec.go`, `execenv.go`,
  `internal/scope/frame.go`.** The execution takes the delivered definition where it takes
  the item of a message now, by the same choice in `deliver`: into the executor
  (`nodeExec`) if the receiving task itself is a parallel Multi-Instance, otherwise into
  the track of its token. A task inside a parallel Sub-Process has a track for each
  iteration. When the pass that received it has its frame, the definition moves there
  and the slot is empty at once. `Delivery` answers for this pass only; the next pass has
  `nil` until something is delivered to it. `ReceivedItem` stays.
- **`pkg/model/activities/user_task.go`, `service_task.go`, `call_activity.go`.** The
  fields go away. `ProcessEvent` still refuses a definition of a foreign type, and keeps
  nothing. `deliver` calls it first and hands the definition to the execution only if the
  node has accepted it. `Exec` reads the delivery and checks its type:

  | Delivery | User Task | Service Task of a worker | Call Activity |
  |---|---|---|---|
  | its own type | binds the outputs | applies the outcome | fails if the outcome does |
  | none | goes on without outputs | an error | goes on |
  | a foreign type | an error | an error | an error |
  | a `nil` pointer of its own type | an error | an error | an error |
  | the environment can't carry one | an error | an error | an error |

  Without a delivery the first and the last behave as now. The Service Task would
  dereference a `nil` today. The last row is the rule of `ReceiveTask`: otherwise a result
  would be lost without a word.
- **Documents.** `CHANGELOG.md`.

---

## §4 Verification

### §4.1 Regression tests

| # | Case | Assertion |
|---|---|---|
| T-1 | §1.1: eight iterations, eight reports at once: results; a mix of results, business errors and statuses | each iteration has its own |
| T-2 | §1.2: the same with answers to human tasks, with a repository and without | each iteration has its own |
| T-3 | §1.3: eight calls at once, one of which fails | exactly that iteration fails |
| T-4 | an iterated human task, parallel and sequential, and one with a Standard Loop | each pass has its own answer; a pass without outputs has none of the pass before |
| T-5 | a task whose instance is released, or restored after a restart, before the answer; a crash after the answer is accepted and before the step is done | the answer is bound; the task waits again under its id |
| T-6 | the table of §3.2, each cell | as the table says |
| T-7 | two iterations, for each of the three nodes: the completion of A is accepted, A is held before `Exec`, that of B is accepted, A goes on; for the call A fails and B doesn't | each has its own outcome |
| T-8 | `ProcessEvent` of every node of the model with a definition that it accepts, and that carries data or an outcome where the kind has one | it is accepted; the node equals a copy taken before, which shares no map, slice or pointer with it |
| T-9 | a task of each of the three kinds takes the completion A, its own `Exec` fails, and it is retried | it waits anew and takes the completion B |

T-7 and T-8 fail before the change in every run. T-1 to T-3 depend on the moment; they stay
as a load on the real path.

### §4.2 The race detector and the gate

The tests of `internal/instance`, `pkg/thresher` and `pkg/model/activities` run 15 times
with `-race`, and T-1 to T-3 100 times on each of one, two, three and four processors; no run may
fail or report a race. `make ci` with PostgreSQL passes. The runs are shared with FIX-049.

---

## §5 Prevention

T-8 holds the rule of ADR-006 v.6 §2.9.1 for every node, those to come included: a new node
type has to be added to its list, and a second test compares the list with the types that
implement `ProcessEvent`.

---

## §6 Regressions and side effects

- Who runs `Exec` of a User Task, a Call Activity or a Service Task of a worker with an
  environment of their own has to provide `Delivery`. In the repository only unit tests do
  it. A Service Task without a worker doesn't ask for it.
- A Call Activity refuses a foreign definition with `TypeCastingError`, as the other two do,
  and no longer with `InvalidParameter`. The error of a User Task names it by `node_id`, not
  by `task_id`.
- No public signature changes; `Delivery` is new.
- Rollback: revert the commits.

Not changed: a completion that is accepted lives in memory until the step is done, as it
did in the node. The record has the wait until then. After a crash in between the task
waits again under its id and can be completed again (ADR-033 v.7 §2.3). The instance can't be
released in between, because the track isn't waiting.

---

## §7 Related

FIX-049; SRD-085 (the same for messages); #355 (a parallel Multi-Instance directly over a
worker task).

---

## §8 Implementation summary

### §8.1 Commits

| Commit | Subject |
|---|---|
| `8cd35906` | docs: decide how parallel iterations wait, wake and get their results |
| `2ad0fee2` | fix: keep results that arrive together with their iterations |

### §8.2 What the plan did not have

- **The data of a task inside a Sub-Process.** T-1 and T-2 couldn't be written: a worker task
  there didn't find its input, and an assignee was nobody. That is FIX-051.
- **The incident of a retried step.** T-9 left an open incident behind. That is FIX-052.

### §8.3 Verification

`make ci` with PostgreSQL passes on `6a5d984d`, the last commit that changes code: 16 of 16
steps, 97.4 % of the 427 changed lines covered; `make lock-sweep` is clean. T-1, T-2, T-3
and T-5 passed 100 times on each of one, two, three and four processors with the race
detector. T-7 and T-8 failed before the change in every run.

### §8.4 Backlog

None.

---

## §9 Open questions

None.
