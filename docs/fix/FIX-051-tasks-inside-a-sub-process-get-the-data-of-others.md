# FIX-051 «Tasks inside a Sub-Process get the data of others or none»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/subprocess-tasks-release` (found by the tests of FIX-050).
**Paired doc:** FIX-050.
**Upstream:** ADR-006 v.6 §2.9.1; ADR-021 v.1 §2.5; ADR-025 v.5.1 §2.15.

**Grounded in (internal artifacts):**
- `internal/instance/jobs.go`: `enqueueJob`; `tasks.go`: `resolveEligibility`;
  `scope.go`: `openFrame`, `openFrameAt`.
- `pkg/model/service/operation.go`: `BindInput`; `pkg/model/msgflow/send.go`: `Send`;
  `pkg/model/activities/service_task.go`: `Exec`, `BindJobInput`.

---

## §1 Symptoms

All on master.

### §1.1 A worker task or an assignment can't see the data of its Sub-Process

A Sub-Process puts a datum into its own scope, and a worker task inside it declares the
datum as its input. The job is never created; the task fails:

```
GetDataByID: no data with ItemDefinition id "v" visible from "/crowd-w"
```

`/crowd-w` is the process, not the Sub-Process. An in-process task at the same place reads
the datum. The assignment of a human task has the same defect: an expression that reads
the item of its iteration resolves to nobody, so nobody can complete the task.

### §1.2 All jobs of one worker task have the same input

A worker task runs twice. The input of the first job is `1` when it is queued, and `2` as
soon as the second job is queued. Eight parallel iterations that queue eight jobs give all
eight the input of one of them. A queue that writes the job down at once, such as one
outside the process, isn't affected if it does so before the next job.

### §1.3 A Send Task sends the data of another iteration

Parallel iterations with a Send Task send one message each. Some messages carry the data of
another iteration. Eight goroutines that call `Send` with one message, 40,000 times in
all, sent foreign data 6,298 to 9,760 times in each of five runs.

---

## §2 Root Cause Analysis

**§1.1.** `enqueueJob` and `resolveEligibility` open their frame with `openFrame`, at the
root of the process. All other frames of a node are opened at the scope of its track. For
the assignment only the case where the human task itself iterates was handled, by binding
the item of the iteration into the frame.

**§1.2 and §1.3.** `BindInput` writes the value into the item of the message that it is
given, and returns that item. The message belongs to the node, and all executions of the
instance share the node. ADR-006 v.6 §2.9.1 forbids it: a node is immutable at runtime. A
queued job keeps the shared item. `Send` copies the value out of it at once, but another
iteration can write in between.

A Service Task inside the engine isn't affected: `Exec` runs a copy of the operation.
`BindJobInput` and `Send` make no copy.

**Why the tests missed them.** The tests of worker tasks have one task at the top level of
the process, and one job. No test sends from parallel iterations.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. `BindJobInput` and `Send` copy the message or the operation, as `Exec` does | only the two affected callers change | every further caller of `BindInput`, which is public, has to know it | rejected |
| B. `BindInput` fills a copy of the message | no caller can get it wrong | a Service Task copies its input message twice | chosen |

### §3.2 Changes by file

- **`internal/instance/jobs.go`, `tasks.go`.** Both frames are opened at the scope of the
  track that runs the task. The input of a job is looked up by the id of its item
  definition, and the data of an assignment by name, as before; both searches now start in
  that scope and go outward. The item of the human task's own iteration is still bound
  into the frame, so it comes before one of the same name of the Sub-Process.
- **`pkg/model/service/operation.go`.** `BindInput` fills the item of a copy
  (`Message.Clone`, which keeps the id) and returns it.
- **`CHANGELOG.md`.**

---

## §4 Verification

| # | Case | Assertion |
|---|---|---|
| T-1 | `BindInput` called twice for one message | the item of the first call keeps its value and its id; the message keeps its own value |
| T-2 | eight parallel iterations with a worker task whose input is a datum of the iteration (FIX-050 T-1); the jobs are kept until all are queued | each job has the input of its iteration |
| T-3 | eight parallel iterations with a human task whose assignee is computed from the item of the iteration (FIX-050 T-2) | each task has its own assignee |
| T-4 | an iterated human task inside an iterated Sub-Process, both with an item of the same name | the assignee comes from the item of the task |
| T-5 | eight goroutines call `Send` with one message and their own data, 40,000 times in all | every message has the data of its sender |

T-1, T-2 and T-3 fail before the change in every run, T-5 did in five runs of five. T-4
guards the change. The race runs are those of FIX-050.

---

## §5 Prevention

T-2 and T-3 run the two paths inside a Sub-Process. T-1 holds the rule for every caller of
`BindInput`.

---

## §6 Regressions and side effects

- An expression of an assignment, or the input of a worker, that names a datum which exists
  both in the process and in the Sub-Process now gets that of the Sub-Process.
- An implementor of an operation that keeps the item it was given finds the value of its own
  call in it later. The item of the operation's message definition no longer changes.
- Who calls `BindInput` and reads the message afterwards, and not the returned item, gets
  the value of the definition without an error. The changelog says so.
- No public signature changes.
- Rollback: revert the commit.

---

## §7 Related

FIX-050 (the same rule for deliveries).

Not in this fix: #417 (`TaskView` has no inputs of the task) and #418 (the message of an
operation can't take the item of an iteration).

---

## §8 Implementation summary

### §8.1 Commits

| Commit | Subject |
|---|---|
| `8cd35906` | docs: decide how parallel iterations wait, wake and get their results |
| `1ed79ace` | fix: give a task inside a Sub-Process its own data |
| `dc5bf93e` | fix: close the findings of the first external review (FIX-049) |

### §8.2 What the plan did not have

The external review asked for a second function beside `BindInput`, because its callers
don't see the change. The reason of §3.1 stands: no caller can get the data of others. The
changelog and the guide to operations name the change instead.

### §8.3 Verification

`make ci` with PostgreSQL passes on `6a5d984d`, the last commit that changes code: 16 of 16
steps, 97.4 % of the 427 changed lines covered; `make lock-sweep` is clean. T-1, T-2 and T-3
failed before the change in every run, T-5 in five runs of five.

### §8.4 Backlog

#417 and #418 (§7).

---

## §9 Open questions

None.
