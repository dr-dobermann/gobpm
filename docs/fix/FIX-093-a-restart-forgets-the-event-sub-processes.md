# FIX-093 «A restart forgets the Event Sub-Processes of a Sub-Process»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/join-rounds` (issue #452).
**Paired doc:** none.
**Upstream:** ADR-023 v.6 §2.10; ADR-033 v.9 §2.1.

**Grounded in (internal artifacts):**
- `internal/instance/loop.go`: `start`; `scope_handler.go`: `armScopeHandlers`, `fireScopeHandler`,
  `runScopeHandler`; `scope_decorator.go`: `handleScopeOpen`, `reattachScope`; `boundary_watch.go`:
  `fireBoundary`; `join_scopes.go`: `removeScope`; `conditional.go`: `armCondBoundary`,
  `armCondScopeHandler`; `checkpoint_capture.go`: `boundaryRecords`; `checkpoint/document.go`:
  `BoundaryRecord`; `waiters/timer.go`: `TimerPlan`, `DeadlineHinter`.

---

## §1 Symptoms

### §1.1 A trigger finds nobody after a restart

A Sub-Process with a signal Event Sub-Process waits. The engine crashes and restores the instance. The
signal comes, and nothing happens. Under `DeadlockTerminate` (FIX-092 §3.2.6) the instance even ends with
`instance is in a deadlock` if its token waits at a join: the engine sees no event that can still come.

### §1.2 A handler is interrupted by its own scope

An interrupting Event Sub-Process of the Process runs. After a restart it is armed again. A second trigger
cancels the running handler and starts it anew.

### §1.3 A scope is interrupted only once in the life of the instance

A Sub-Process repeats, or is entered again by a cycle. Its interrupting Event Sub-Process has interrupted
one run. In the next run its trigger is ignored, and so is an interrupting boundary event of the Sub-Process.

### §1.4 A timer begins anew, a condition fires twice

- The timer of an Event Sub-Process counts from the restart. One that has fired fires again.
- A timer with a date that passed while the engine was down ends the instance with
  `couldn't use past time as a timer`.
- A condition has fired and stays true. After the restart it fires again, at a boundary event that doesn't
  interrupt and at such an Event Sub-Process.

### §1.5 A boundary event interrupts what an Event Sub-Process has interrupted

An interrupting Event Sub-Process runs in a Sub-Process, and the instance is restored because the interrupting
boundary event of this Sub-Process has come. The boundary event cancels the handler. Without the restart it
would be ignored (ADR-023 v.6 §2.10).

### §1.6 A second run waits for the restored one

A non-interrupting Event Sub-Process runs, and the engine restarts. The next trigger starts nothing until the
restored run is over. Without the restart both run at once.

### §1.7 A late end counts in the next run of a scope

An interrupting Event Sub-Process cancels a step in a nested Sub-Process, and the step doesn't obey at once. The
outer Sub-Process is run again. The late end counts in the new run of the nested scope and closes it while its
own step still runs.

---

## §2 Root cause analysis

`armScopeHandlers` is called in two places: `start` arms the handlers of the root, and `handleScopeOpen`
those of a scope that opens. A restored scope doesn't open: its host attaches to it. So §1.1. `start` doesn't
ask whether a handler already runs. So §1.2.

`scopeInterrupted` is kept by the path of the scope and was cleared only when the instance ends. All runs of
a Sub-Process have the same path. So §1.3.

The record names the armed boundary events and not the armed Event Sub-Processes, and of a condition it holds
no value. So §1.4: `RegisterEvent` reads the expression of the timer again, and `armCondScopeHandler` and
`armCondBoundary` begin without a last value.

`spawnInitial` arms the boundary events, and one whose event has come fires there. Which scopes are
interrupted is known only later. So §1.5.

A run of a non-interrupting handler has a number in the path of its scope. The counter began at zero after a
restart, so the new run got the path of the old one and waited for the place. So §1.6.

`interruptScopeSiblings` closed the nested scopes by its own loop and didn't mark their tokens as those of an
ended run, as `cancelScope` does. So §1.7.

The tests of Event Sub-Processes had no restart and no second run of the scope.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Decision |
|---|---|
| A. The record names the interrupted scopes | chosen |
| A'. They follow from the tokens and the incidents of the handlers | rejected: a dead letter keeps a scope open behind the handler, and nothing in the record tells then that the scope was interrupted |
| B. Arm the handlers when the host attaches | rejected: the root needs a second way, and until then the scope looks as if no event could come |
| C. Arm all of them once, when the tokens and the incidents are back | chosen, with A |
| D. The deadline and the last value stay out of the record, as a known limit | rejected: a deadline that has passed ends the instance, and a handler that runs twice does its work twice |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/scope_handler.go`, `loop.go`

`armRestoredHandlers` takes the place of the arming of the root in `start`. It arms the handlers of the root and
of every open scope, the outer ones first. These get none, as in an instance that was not restarted:

- a scope that the record names as interrupted;
- a scope that is ending or whose work is over, and a canceled Transaction;
- a scope that a handler armed before it has closed: a condition that is true fires while it is armed.

The interrupted scopes are taken over before the tokens are spawned, so a boundary event that has come knows them.

A handler that can't be armed after a restart gives the record back, as every other failure of a restore does. In a new
instance it still ends the instance. In a new instance there is only the root. A condition that can't be evaluated
ends the instance in both cases, as it does after every change of data: a restore wouldn't help.

The deadline of a timer is fixed once, by the watch, and the hub takes it from there (`DeadlineHinter`), as for a
boundary event. Only the interval of a repeating timer is read by both. A timer that has fired its last time isn't
reported as armed after a restart.

The numbers of the non-interrupting runs go on from the highest restored one, those of failed runs included.

The nodes of a scope come from a map, so of two conditions that become true together now one and now the other
fired. The handlers are armed in the order of their ids.

`interruptScopeSiblings` cancels the nested scopes with `cancelScope`: their tokens, ledgers and compensations end
as they do everywhere else, and the facts of iterations have the right ordinal.

#### §3.2.2 `internal/instance/join_scopes.go`, `boundary_watch.go`

`removeScope` takes the mark of the scope away. An interrupting boundary event sets none any more: it closes
the scope in the same turn of the loop, and its handlers are disarmed with it.

The event of a boundary names its watch. One that the hub still delivers for an earlier visit of the activity
isn't taken for the present visit.

A boundary event stays armed over the incident of its activity. If no holder takes it again, it waits at the hub;
until now nobody waited for it then.

#### §3.2.3 `internal/instance/checkpoint/document.go`, `checkpoint_capture.go`, `instance.go`

A new table `handlers` holds one row for every armed Event Sub-Process with a timer or a condition: the path of
the scope, the id of the Event Sub-Process, the deadline and the cycles that are left, whether the timer has
fired its last time, and whether the condition was true. A row of `boundaries` gets the same mark for its
condition. All of them are optional, and the number of the schema stays: a record of an earlier engine has none
of them, and its timers and conditions begin anew, as they did.

A list `interrupted` holds the paths of the scopes that an interrupting Event Sub-Process has taken.

#### §3.2.4 `internal/instance/conditional.go`

A restored condition begins with its recorded value. It fires only if it was false and is true now.

#### §3.2.5 `internal/eventproc/eventhub/waiters`

`EventProcessors` returned the list that the waiter goes on changing. It returns a copy. A timer with a date
set two waits at the clock and dropped one; it sets one.

#### §3.2.6 `pkg/thresher/step_record_test.go`, `instance_starter_internal_test.go`

The test of FIX-089 T-3 let parallel iterations write one variable, and they may end in any order. Rarely it
failed without a defect. Now each writes its own.

`TestCorrelationKeyReleasedAfterInstanceEnds` read who holds the key before the new instance was bound to it. It
waits for that now.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | a restart at a standstill in a Sub-Process with an interrupting Event Sub-Process, under `DeadlockTerminate`; `armRestoredHandlers` over an open, an ended and a canceled scope, and over an interrupted one | no `Deadlocked`; the trigger runs the handler, and the instance completes. Only the open scope is armed |
| T-2 | a restart while an interrupting handler runs, in the root and in a Sub-Process | nothing is armed; the handler runs to its end and the instance completes |
| T-3 | the same with a handler that doesn't interrupt, and one more trigger | it is armed again, and the second run doesn't wait for the first |
| T-4 | a Sub-Process that repeats twice, interrupted in each pass | the handler runs in both |
| T-5 | a timer of an Event Sub-Process, in the root and in a Sub-Process, with a restart before it fires, after its date has passed, between two cycles (also after the date of the next one) and after its last firing | it fires at the recorded deadline; at once; for the cycles that are left; not again |
| T-6 | a condition that has fired and stays true, at a boundary event and at an Event Sub-Process that don't interrupt, and a restart; then it becomes false and true again | one firing before the change, a second one after it |
| T-7 | a condition that becomes true with the restart, in an outer Sub-Process whose inner one has a handler | the outer handler runs, and nothing is armed in the inner scope |
| T-8 | a record of a scope whose work is over, with a condition that is true; and one in which the interrupting handler has ended while an interrupted step still runs | no handler starts, and the scope completes |
| T-9 | a restart by the interrupting boundary event of a Sub-Process while its interrupting handler runs | the handler runs to its end |
| T-10 | the hub refuses a handler after a restart, and in a new instance | the record is given back; the instance ends |
| T-11 | a record without the table `handlers` | the instance is restored, the timer begins anew |
| T-12 | a dead letter in a scope, an interrupting handler runs to its end there, and a restart; in the root and in a Sub-Process | the handler isn't armed again |
| T-13 | a step in a nested Sub-Process ends late, after the next run has begun; a failed step in the scope | the new run goes on until its own step ends; the failed one can't be retried any more |
| T-14 | three conditional handlers, given in another order each time | they are armed in one order |
| T-15 | an event of a boundary for an earlier visit | the present visit goes on, and its own event is taken |
| T-16 | a boundary event that no holder takes again after an incident | it waits at the hub; the instance fails if the hub refuses it |
| T-17 | restored runs with numbers, one of them failed | the next run gets a higher number |

Each of T-1 to T-17 fails without its part of §3.2. §3.2.5 has no test of its own: the race needs a scope that
closes while the hub counts its waiters.

---

## §5 Prevention

What guards a scope is armed in two situations, when it opens and when it is restored. A new kind of guard needs a
test of a restart at four moments: before it fires, while its handler runs, after that, and while the scope
closes.

---

## §6 Regressions and side effects

- A restored instance with an armed Event Sub-Process in a Sub-Process stays in memory, as it did before the
  restart (ADR-007 v.2.4 §2.4).
- The record gets the table `handlers`, the list `interrupted` and a mark in `boundaries`, all optional. An earlier engine of the same
  schema ignores them.
- Rollback: revert the commit of this document.

---

## §7 Related

- FIX-092: its deadlock made the lost handlers visible. The defect was found in the review of its code.

---

## §8 Implementation summary

As described.

---

## §9 Open questions

None.
