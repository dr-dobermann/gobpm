# FIX-078 «A Receive Task keeps its instance in memory»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/message-delivery` (issue #412; the branch also holds FIX-077).
**Paired doc:** ADR-007 v.2.5 (Draft), changed by this fix.
**Upstream:** ADR-007 v.2.5 §1, §2.3, §2.4; ADR-006 v.8 §2.4, §2.9.5; ADR-025 v.5.1 §2.15a.

**Grounded in (internal artifacts):**
- `pkg/model/activities/receive_task.go`; `renv.Dehydratable`;
- `internal/instance/activity_exec.go`: `armFanOut`; `internal/instance/restore.go`: `restoreTracks`;
- `pkg/thresher/revive.go`: `revive`, `endWait`.

---

## §1 Symptom

An instance that waits in a Receive Task stays in memory with its goroutines until the message comes.
An Intermediate Catch Event with the same message lets the instance leave memory. ADR-007 v.2.5 §1
names the Receive Task among the waits that must not hold a goroutine.

---

## §2 Root Cause Analysis

- `ReceiveTask` doesn't implement `renv.Dehydratable`, so the loop takes it for work.
- With that alone, a Receive Task that repeats would leave memory and never come back. A message
  travels into the wait node of a rebuilt track, and the decorator of a repeating activity doesn't look
  there.
- A parallel Receive Task subscribes in the name of the instance, not of the engine (FIX-063 §5).
- **Not caught:** the tests check that the message comes, not that the instance has left memory.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The instance is rebuilt without the message, and gets it when the activity waits again | the loop chooses the iteration as always; one way for all kinds of repetition | the message waits in the instance for a moment | chosen |
| B. The record tells which iteration the message is for, and that one is rebuilt as woken | no second step | the choice of the iteration would exist twice, in the engine and in the loop | rejected |
| C. The message goes back to the broker while the instance is rebuilt | no new state | the instance may leave memory again before the message returns, and so on without an end (measured) | rejected |
| D. Only a Receive Task that doesn't repeat leaves memory | one line | ADR-007 v.2.5 §1 makes no such exception | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/model/activities/receive_task.go`

`Dehydratable` returns true.

#### §3.2.2 `internal/instance/fired_wait.go` (new), `recorded_wait.go`, `restore.go`, `loop.go`

`WaitOfIterations` tells from the record whether the wait belongs to an activity that repeats. Then
`Restore` keeps the message beside the tracks. The loop delivers it when the activity has armed its
wait, and doesn't let the instance leave memory before. If the activity goes on without a wait, the
answer is `eventproc.ErrNotTaken`. `AwaitTrigger` gives the answer to the engine.

#### §3.2.3 `internal/instance/activity_exec.go`, `track.go`

`armFanOut` hands the one subscription of a parallel activity to the engine, with the keys of all its
iterations.

#### §3.2.4 `pkg/thresher/claim.go`, `revive.go`

The holds of an activity that repeats stay at a wake. The engine waits for the answer of the instance
and refuses the message if it wasn't taken.

#### §3.2.5 ADR-007, the guides and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | a Receive Task that doesn't repeat | the instance leaves memory, and the message brings it back |
| T-2 | a sequential one, with keys and without, and a parallel one | the instance leaves memory before every message; the results are in the order of the items |
| T-3 | all messages come at once while the instance is out of memory | each iteration gets its own |
| T-4 | the activity doesn't wait any more when the instance is back | the message isn't taken |
| T-5 | the instance is lost or stopped before the activity waits | the message isn't taken |

### §4.2 The gate

`make ci`, and the race series of `internal/instance` and `pkg/thresher`.

---

## §5 Prevention

The tests of T-1 and T-2 ask for the state of the instance before each message.

A known limit: a message for none of the iterations of a parallel Receive Task brings the instance
back for nothing, if the broker lets it through. The keys of the subscription keep most of them away.

---

## §6 Regressions and side effects

- An instance with a Receive Task needs its record when the message comes: it leaves memory if the
  engine has a repository. Without one nothing changes.
- The facts `Dehydrated` and `Hydrated` appear for such instances.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-063: the iterations of a Receive Task wait for messages.
- FIX-049 §7 names #412.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `1c2f8a89` | the documents, the code and the tests |
| 2 | the commit of this section | this summary |

### §8.2 Empirical findings

An external reviewer read the code twice, the second time only the repairs, and an internal agent that
hadn't written the change read the documents. Another internal agent broke the code in 43 places. The
repairs of the second reading haven't been reviewed again.

- The removal of the hold had to wait for FIX-077 and FIX-080: an instance that leaves memory gets its
  message through the engine, which must be able to return it and to move its subscription.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
