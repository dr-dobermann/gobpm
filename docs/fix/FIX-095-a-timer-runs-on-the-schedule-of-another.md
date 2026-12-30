# FIX-095 «A timer runs on the schedule of another token»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/join-rounds`.
**Paired doc:** none.
**Upstream:** ADR-006 v.7 §2.9.2; ADR-033 v.9 §2.1.

**Grounded in (internal artifacts):**
- `internal/eventproc/eventhub/eventhub.go`: `registerWaiter`, `joinExistingWaiter`, `publishWaiter`,
  `UnregisterEvent`, `WaiterFired`; `waiters/timer.go`: `timeWaiter`, `AddEventProcessor`, `processTimerEvent`.

---

## §1 Symptoms

Two waits of one instance have the same timer. The second begins later and fires together with the first:

```
timer of 1 s;  first wait at 0.0 s,  second at 0.7 s
second fires at 1.0 s, after 0.3 s instead of 1 s
```

It was measured at the hub with two subscribers of one definition. In a process this needs two windows of one
element at the same time:

- two tokens at one activity with a timer boundary event, or at one timer catch event;
- parallel iterations of a Sub-Process with a timer inside, or with a timer Event Sub-Process.

A repeating timer has the same defect: the later wait gets only the cycles that are left of the first one. After
a restart each wait has its own recorded deadline, and the one that is armed first decides for all.

A timer also leaves a false entry in the log now and then, although it has worked:
`ERROR timer waiter delivery failed … waiter isn't found`. The fact `Fired` is missing then. The logs of a series of
15 runs of `pkg/thresher` have it dozens of times.

A timer that is stopped at the very moment when it comes sometimes delivers its event all the same. The tests of
this fix showed it once in 90 runs.

A one-shot timer that a durable holder has taken (ADR-007 v.2.4 §2.4) is right: the holder has one entry for each
wait.

---

## §2 Root cause analysis

The hub keeps one waiter for each id of an event definition. A second subscriber joins the waiter that is there.
For a signal or a message this is right, because one event is for all. A timer has no event from outside: its waiter
is the schedule, and `AddEventProcessor` takes the subscriber without asking for its deadline.

ADR-006 v.7 §2.9.2 decides it already: a timer has "its own registration (per-execution schedules; nothing is
shared)". The code doesn't do it.

A token unregisters itself when its event has come. The hub removes the waiter then, and the waiter reports its
firing only after that. The hub doesn't know it any more and answers with an error.

The goroutine of a timer waits for the stop and for the clock at once. If both have come, Go takes either, and the
timer didn't look at its state before it delivered. The waiter of a message does.

There was no test with two waits of one timer that begin at different times.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Decision |
|---|---|
| A. Each wait gets a copy of the definition with an id of its own | rejected: records, holders and wakes find a wait by the id of the definition (ADR-007 v.2.4 §2.4) |
| B. One waiter with a schedule for each subscriber | rejected: it is a second hub inside the waiter |
| C. The hub keeps a waiter for each pair of a timer and its subscriber | chosen |

### §3.2 Changes by file

#### §3.2.1 `internal/eventproc/eventhub/eventhub.go`

The key of the table of waiters is the id of the definition, and for a timer also the subscriber. So a second
subscriber finds no waiter and gets its own. `UnregisterEvent` takes away the waiter of its subscriber. A waiter
that has fired its last time names itself by its id, and the hub removes this one, not that of a neighbour.

`WaiterFired` reports the fact `Fired` also for a waiter that the hub doesn't know any more.

A second registration of the same subscriber changes nothing, as now.

A timer isn't thrown, so `PropagateEvent` with its definition reaches nobody. It reports the fact `Dropped`, as for
every definition without a waiter. Until now it returned an error if a timer waited. `RemoveWaiter` doesn't find a
timer either: it goes with its subscriber.

#### §3.2.2 `internal/eventproc/eventhub/waiters/timer.go`

A timer waiter has one subscriber. `AddEventProcessor` refuses another one. After the last firing it answers with
`ErrWaiterOver`, as the waiter of a message does, and the hub makes a new one.

A stopped timer begins no delivery. One that has begun before the stop goes on, and the instance drops the event of
a wait that is over. A timer whose subscriber has failed ends, as before, and now tells the hub, which
forgets it.

If the hub doesn't know the waiter any more, the timer has ended as it should, and nothing is logged.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | two subscribers of one timer at different times, with a clock of the test | each fires after its own duration |
| T-2 | the same with three cycles | each gets three |
| T-3 | one of them is unregistered, or has fired its last time | the other still fires |
| T-4 | two tokens at one activity with a timer boundary event; parallel iterations with a timer Event Sub-Process | the event of each comes at its own time |
| T-5 | the instance of T-4 is restored with two recorded deadlines | each fires at its own. The parallel iterations prove the change; the two tokens are served by a durable holder and worked before |
| T-6 | the subscriber leaves on its event, and registers again at once | no error in the log, the fact `Fired` comes, and the new wait fires |
| T-7 | a timer is stopped, and its time comes at once | no event |

---

## §5 Prevention

T-4 and T-5 run two windows of one element at once. A new kind of wait needs such a test.

---

## §6 Regressions and side effects

- The hub has more waiters: one for each waiting timer. Each has a goroutine, as now.
- Timers that fired too early fire at their time.
- Rollback: revert the commit of this document.

---

## §7 Related

- FIX-093: found in the review of its code. The defect is older than this branch.

---

## §8 Implementation summary

As described.

---

## §9 Open questions

None.
