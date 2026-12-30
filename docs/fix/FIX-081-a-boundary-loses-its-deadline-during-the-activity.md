# FIX-081 «A boundary loses its deadline during the activity»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/message-delivery` (found while working on FIX-080).
**Paired doc:** ADR-007 v.2.5 (Draft), changed by this fix.
**Upstream:** ADR-007 v.2.5 §2.3, §2.4; ADR-036 v.2 §2.4.

**Grounded in (internal artifacts):**
- `internal/instance/track.go`: `releaseHolds`, `deliver`; `internal/instance/restore.go`: `restoreTracks`;
- `internal/instance/boundary_watch.go`: `planBoundary`, `armOne`;
- `pkg/thresher/timer_service.go`, `subscription_holder.go`: `ReleaseWaits`.

---

## §1 Symptoms

### §1.1 The deadline disappears

A User Task runs three times, one pass after the other, and has an interrupting timer boundary of 24
hours. After 23 hours the first pass is completed. The deadline passes, and nothing happens: the task
waits for its second pass forever.

### §1.2 The instance fails when its message comes

A Receive Task has a reminder: a non-interrupting timer boundary with a fixed date. The reminder
fires. Then the message comes, and the instance fails:

```
arm boundary "mv-bnd" on activity "mv-recv" failed … couldn't use past time as a timer
```

With a duration instead of a date the reminder would begin anew.

---

## §2 Root Cause Analysis

- **§1.1:** the engine holds the wait of the node and those of its boundaries under one track.
  `deliver` ends the wait of the node by `ReleaseWaits`, which withdraws all holds of the track. For an
  activity that runs once this doesn't matter, because it ends at once.
- **§1.2:** a wake by a message goes on in a new track. The recorded plan of a boundary is stored under
  the id of the old one, so the new track doesn't find it and arms the boundary from the model.
  Since FIX-078 this concerns the Receive Task, the only activity that is woken in this way.
- **Not caught:** the boundary tests of released instances have activities that run once, and no wake
  of the activity after its reminder.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The end of a wait withdraws the holds of the node only | the holds have their kind already | a new method of `exec.WaitHolders` | chosen for §1.1 |
| B. The loop holds the boundaries again after each pass, as it did for an incident | no new method | a moment without a hold, in which a message is missed | rejected |
| C. The recorded plans move to the track that goes on | one place | — | chosen for §1.2 |
| D. The woken track keeps the id of the old one | no move | ADR-007 v.2.5 §2.3 decides for a new track | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/exec/waitholders.go`

The new method `EndWait`: it withdraws the holds of the kind `WaitNode`. `ReleaseWaits` stays for a track
that is over.

#### §3.2.2 `pkg/thresher/timer_service.go`, `subscription_holder.go`, `wake.go`

`EndWait` for deadlines, also for one that is being armed, and for subscriptions.

#### §3.2.3 `internal/instance/track.go`, `decorator_events.go`, `loop.go`, `boundary_watch.go`

`endHeldWait` where a wait ends and the track goes on, or fails. `retakeBoundaryHolds` is removed: the
boundaries of a failed activity stay held.

#### §3.2.4 `internal/instance/restore.go`, `instance.go`

`moveBoundaryPlans` gives the recorded plans to the woken track.

#### §3.2.5 ADR-007, the guide on dehydratable waits and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | a reminder has fired, then the Receive Task gets its message, or the User Task is completed | the instance completes, the reminder has run once, no hold is left |
| T-2 | a sequential User Task with a deadline of 24 hours; a pass ends after 23 | the deadline fires after 24 hours from the start |
| T-3 | the wait of a node ends while its deadline, or that of a boundary, is held or being armed | only the deadline of the node is withdrawn |

The tests of incidents with an armed boundary (ADR-036 v.2 §2.4) cover the removal of
`retakeBoundaryHolds`.

### §4.2 The gate

`make ci`, and the race series of `internal/instance` and `pkg/thresher`.

---

## §5 Prevention

ADR-007 v.2.5 §2.4 says now how long the hold of a boundary lasts.

---

## §6 Regressions and side effects

- Your own implementation of `exec.WaitHolders` needs `EndWait`.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-078 lets a Receive Task leave memory; FIX-080 has the test that found §1.2.

---

## §8 Implementation summary

To be filled after the landing.

---

## §9 Open questions

None.
