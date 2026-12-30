# FIX-064 «A completion condition doesn't end parallel iterations that wait»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-waits` (issues #430, #420 and #445).
**Paired doc:** FIX-063.
**Upstream:** ADR-025 v.5.1 §2.7, §2.15a; ADR-036 v.2 §2.4.

**Grounded in (internal artifacts):**
- `internal/instance/activity_exec.go`: `applyParallel`, `stopRemaining`;
  `scope_exec.go`: `handleCancelIterations`; `mi.go`: `seedSequentialStart`.

---

## §1 Symptoms

A User Task is a parallel Multi-Instance over three items with the condition
`numberOfCompletedInstances >= 1`.

- **§1.1** The first task is completed, and the condition is true. The other two tasks stay open, and
  the token leaves the activity after all three answers.
- **§1.2** After a restart between the answer and the end of the activity the other two tasks are
  offered again.
- **§1.3** The condition fails with an error. The activity gets an incident, and its other
  tasks stay in the inbox. Who completes one gets `TASK_RETRY_AFTER_HYDRATION`, which asks
  to try again and never helps. The retry offers three new tasks beside the old ones.

---

## §2 Root Cause Analysis

- **§1.1** `applyParallel` leaves its loop when no wait is outstanding, and doesn't look at the
  condition. `stopRemaining` cancels a context and closes scopes; a task that waits has neither.
- **§1.2** `seedSequentialStart` answers that a restored activity is over, and the parallel branch
  doesn't use the answer.
- **§1.3** The tasks of a track are withdrawn when it ends (`cleanupTask`), and not when it
  fails.
- **Not caught:** the tests of the condition had Service Tasks and Sub-Processes, and the tests of
  parallel User Tasks had no condition.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The request that closes the scopes of the other iterations also withdraws the waits of a leaf | one step in the loop: no completion comes between the withdrawal and the count | — | chosen |
| B. The decorator withdraws each task by itself | no change in the loop | a completion can come between two withdrawals | rejected |
| C. At a failure the other tasks stay open and are taken over by the retry | it is what ADR-036 §2.4 decides | the retry of one iteration isn't built (#339) | left to #339 |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/activity_exec.go`

- `applyParallel` ends when the condition has held. The iterations that aren't complete count as
  terminated, and their places in the output collection stay empty. A completion of the same
  batch behind the one that has ended the activity isn't counted (ADR-025 §2.15a).
- A restored activity that is over starts nothing (`finishRestored`). It cancels what waits and
  goes on.

#### §3.2.2 `internal/instance/scope_exec.go`

`handleCancelIterations` withdraws the tasks of the host and its waits for messages, and notes that
the condition has held. All of it is one step of the loop, so a record has either the waits or
the note.

#### §3.2.3 `internal/instance/loop.go`

`applyFailed` withdraws the tasks of the track. The comment names #339, because ADR-036 §2.4
wants the other iterations to go on.

#### §3.2.4 ADR-025, guides and CHANGELOG

ADR-025 §2.7 says what a restart does, and §2.15a what happens to a wait for an event and to a
completion that comes at the same time. `docs/guides/iteration/multi-instance.md` describes the
withdrawal.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | the loop cancels the iterations of a leaf | its tasks and messages are gone, those of another track stay; the condition is noted only if it was the reason |
| T-2 | three User Tasks, the second is completed, the condition holds | the instance completes, the result is `[nil ok nil]`, the other two are withdrawn and can't be claimed |
| T-3 | a parallel Receive Task, the condition holds after one message | the instance completes; the message with the other key serves another instance |
| T-4 | the engine crashes between the saved position and the end of the activity | the next engine offers no new task, withdraws the two and completes the activity |
| T-5 | the condition fails, then a retry | the open tasks are withdrawn and can't be claimed; the retry offers three new ones and completes |
| T-6 | a completion that is applied after the condition has held | it isn't counted, and the wait ends |
| T-7 | the condition compares the complete iterations with the active ones, and the instance leaves memory between two completions | the condition gives the same answer after the return, and the second completion counts |
| T-8 | the condition ends two of three iterations | two are counted as terminated |
| T-9 | a Multi-Instance over an empty collection | the step behind it reads an empty output collection |

T-2 to T-5 and T-7 to T-9 are in `pkg/thresher/iteration_stop_test.go`, T-1 and T-6 in
`internal/instance`, which also has a T-3 for the subscription itself.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example.

---

## §5 Prevention

One request ends the iterations of an activity, whether they have scopes or waits.

### Known limits

- A retry of an activity runs all its iterations again, the complete ones too (#339).

---

## §6 Regressions and side effects

- A model with a condition over parallel User Tasks ends earlier than before, as the condition says.
- Rollback: together with FIX-063.

---

## §7 Related

- FIX-063: the waits that end here.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Documents | `a6f141e0` | with FIX-063 |
| Code | `70dd3911` | with FIX-063; T-1 to T-6 |
| Review | the next commit | the counters after a restart, the empty output; T-7 to T-9 |

### §8.2 Where the work differs from the first draft

**A restored condition saw no active iterations.** The engine asks the condition again when a
parallel activity comes back to memory, and told it that nothing runs. A condition such as
"more are complete than active" then held at once, and the activity ended without the
completion that had brought it back. It now sees the counters that it saw before. The defect is
older than this change, which made its result count.

**An activity without iterations published no output collection**, so the step behind it failed
to read one. It publishes an empty one now (ADR-025 §2.6).

### §8.3 Known by design

A completion or a message that the engine has accepted while the condition is being decided
isn't counted (ADR-025 §2.15a). The one who sent it has been told that it was accepted.

---

## §9 Open questions

None.
