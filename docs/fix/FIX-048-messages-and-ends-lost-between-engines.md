# FIX-048 «A message or an end of an instance is lost between two engines»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/lease-ownership`.
**Issue:** #405.
**Extends:** FIX-045, which introduced the defects of §1.1 and §1.4 and left that of
§1.2 open.
**Upstream:** ADR-033 v.7 §2.8 (a message for an instance of another engine, the
last save), §2.3; ADR-006 v.6 §2.4 (a message that nobody was given); ADR-007
v.2.3 §2.4, §2.5.

**Grounded in (internal artifacts):**
- `pkg/thresher/subscription_holder.go`: `subHolder.ProcessEvent`,
  `wakeFromSubscription`, `reportDropOrFailure`, `dropSubscriptions`.
- `internal/eventproc/eventhub/waiters/message.go`: `runMessageService`,
  `processMessageEvent`, `deliver`, `Stop`.
- `pkg/messaging/messagebroker.go`: `MessageBroker`, `Subscription`;
  `pkg/messaging/membroker/membroker.go`: `Publish`, `Unsubscribe`.
- `internal/instance/loop.go`: `finish`; `checkpoint_capture.go`:
  `writeCheckpoint`; `ownership.go`: `saveRecord`, `renewLease`.
- `pkg/thresher/handle.go`: `WaitCompletion`; `invoker.go`: `childProcess`.

**Terms.** A *subscription hold* is the `subHolder` that an engine keeps for a wait
of an instance, together with its subscription. It is not the lease: an engine can
have a subscription hold for an instance whose lease names another engine. A save
is *refused* or *fails* as ADR-033 v.7 §2.8 defines it.

---

## §1 Symptoms

Each was reproduced on `e6de3405` by a throwaway test.

### §1.1 A message for an instance of another engine is lost

Engine 1 has had the instance and is still subscribed for its message. The record
names engine 9 as the owner, and engine 9 is subscribed at the same broker. The
broker gives the message to engine 1:

```
sender gets: <nil>
WARN a trigger is dropped: another engine has the instance
the owner got nothing
```

Before FIX-045 engine 1 took the instance and the message arrived.

### §1.2 An end that is not saved is reported as any other

The last save fails, and the version of the record hasn't changed. `WaitCompletion`
returns `Completed` and no error, and the record stays `Active`. After the lease
has expired, engine 2 starts, recovers the instance and finishes it again. The
only trace is the fact `CheckpointDeferred`.

### §1.3 Messages in the channel of an ended subscription are lost

One engine is enough. Two messages are published to one subscription, and the
subscriber takes the first and unsubscribes. A new subscription for the same name
gets nothing: the second message has stayed in the channel of the old one, which
holds up to 16 in `membroker`.

### §1.4 A message of another conversation is reported as a failure of the engine

An instance out of memory gets a message whose content belongs to another
conversation. The message is dropped, as it should be, but the engine reports
`InstanceState Failed` at Error, and the operator looks for a failure that didn't
happen. Found by the test of T-8.

### §1.5 A timer is late if the clock moves while it is set

A race run of `TestABoundaryGuardsAnOpenIncident` failed once in 60: the timer of a
restored instance didn't fire after the clock had passed its moment. Only a test clock
moves that far at once, but the users of the library test with `clocktest` too.

---

## §2 Root Cause Analysis

### §2.1 The refusal is based on a repetition that nobody makes

ADR-033 v.6 §2.8 says that the sender repeats a refused message. `Publish`
returns success as soon as a subscription has the message, and the port has no
acknowledgement. `reportDropOrFailure` therefore logs the drop, and
`subHolder.ProcessEvent` returns no error to the waiter. The rule was written in
the same change as the code, and the code was checked against the rule only.

The cases `waitGone` and `finishedAlready` of the same function lose a message in
the same way: a subscription for a wait that is over takes a message that another
instance may wait for. `wakeInstanceAttempt` does so as well: for an instance that
is over here it returns no error.

### §2.2 The last save is made once

`finish` treats `saveUndecided` as `saveDone`. ADR-033 §2.2 names the terminal
states among those that must never be lost, and §2.8 v.6 allowed it.

### §2.3 Unsubscribing abandons what was taken

`runMessageService` ends its subscription on every way out and doesn't look into
the channel afterwards. The comment of `membroker.Unsubscribe` says that the
messages left there are abandoned.

### §2.4 A class is looked for in the outermost error only

FIX-045 wraps the error of a rebuild in one that names the instance. The check for
`WAKE_CORRELATION_DROP` uses `errors.As`, which stops at the outer error, and that
one has other classes. Its test calls `reportDropOrFailure` with a bare error.

### §2.5 A moment is turned into a duration

`Clock` waits for a duration only. The timer service reads the time, subtracts it from
the moment, and then calls `After`. If the clock is advanced in between, the wait is too
long by that amount. The renewal of the lease, the retry of an incident, the retry of
a job and the timer of an instance in memory do the same.

### §2.6 Why it was not caught

No test asks where a refused message goes; they check that the instance isn't
taken. No test lets the store fail at the last save and then starts a second
engine. The conformance suite of the broker does hold the rule of one receiver
(`testPointToPointSingleDelivery`), but the comment of the port doesn't state it,
and nobody asked what it means for two engines.

---

## §3 Solution

### §3.1 Alternatives considered

ADR-033 v.7 §4 K, L and M hold the alternatives of behaviour. Within the
implementation:

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The holder publishes the message again itself | the waiter doesn't change | it has the event definition and not the envelope: the correlation key is gone | ❌ rejected |
| B. The holder answers that it doesn't take the message, and the waiter returns the envelope | the envelope is at hand; one mechanism for §1.1 and §1.3 | one more meaning of the answer of `ProcessEvent` | ✅ chosen |
| C. The error of an unsaved end goes into `LastErr` of the instance | no new field | a caller would take a completed child for a failed one | ❌ rejected |
| D. The unsaved end has an error of its own beside `LastErr` | a caller goes on as before | one more field | ✅ chosen |

### §3.2 Contracts

**The answer of a processor.** `eventproc` gets the sentinel error
`ErrNotTaken`: the processor hasn't taken the event and will take no other one
for this wait. `subHolder.ProcessEvent` returns it for a message in the cases
`heldElsewhere`, `waitGone` and `finishedAlready`; an instance that is over here
is the last of them. It returns it also if the stop of the engine has interrupted
the wake. The holder logs then at Debug that the message goes back. For a signal nothing
changes, the warning included.

**A stop during a wake.** An engine that is being stopped brings no instance back. It
checks this before the rebuilt instances run, and gives the claim back. Otherwise the instance would be terminated at once by
the stop, and its end saved, though another engine could go on with it. The interrupted
wake or recovery is logged and not reported as a failure of the instance.

**The waiter of a message.** What it does with the answers of its processors:

| Answers, the first row that fits decides | What the waiter does |
|---|---|
| any error but `ErrNotTaken` | fails, as today |
| at least one has taken the message | goes on, as today |
| all answer `ErrNotTaken`, or no processor is left | returns the message and ends |
| the waiter was stopped before it has given the message to a processor | returns the message and ends |

A processor that joins while the others refuse the message is asked too. If none is
left to ask, the waiter ends in the same step, and one that has ended takes no
processor: it answers `ErrWaiterOver`, and the hub builds another waiter. Without
this an instance that comes back at that moment would wait for ever.

**Returning.** On every way out, the ordinary end of a wait included, the waiter

1. unsubscribes;
2. publishes the message that its processors have not taken, if there is one;
3. reads what is left in the channel without waiting, and publishes it in the
   order in which it came.

A message that a receiver has rejected by its correlation is dropped, as today.
The publications run in a context that isn't canceled with the engine and ends
after five seconds, so that a broker that doesn't answer can't keep the engine
from stopping. A failed publication is logged at Error with the name of the
message and its correlation key; the others are still tried.

This relies on three promises of the port:

- a message that matches no subscription is kept, and `Publish` reports success
  for it. The conformance suite holds this already
  (`testPublishThenSubscribeDrains`);
- `Unsubscribe` leaves in the channel what was put there;
- it puts nothing there after it has returned.

`membroker` keeps the last two, and the comment of `Subscription` now states them.

**The subscription hold** that was given the message is given up in all three
cases. The other holds of the instance stay: each finds out by its own trigger.
The lease isn't touched, because it names another engine. If the instance comes
back to this engine, its rebuild holds the wait again. If it has come back before
the hold is given up, the hold stays and the message is delivered once more.

**The broker port.** The comment of `MessageBroker` says that a message is given
to one subscription, also if several match equally.

**The last save.** `finish` repeats `writeCheckpoint` by its answer:

| Answer | Meaning | What `finish` does |
|---|---|---|
| `saveDone` | the save has arrived, or the record shows that an earlier one had | reports the end |
| `saveLost` | the record is gone or has another incarnation | detaches: `errs.NotOwner` |
| `saveUndecided` | the save has failed, or was refused and the record didn't settle it | tries again |
| `saveImpossible`, new | the state cannot be written | reports the end that isn't saved |

How it repeats:

- the first pause is a thirtieth of the lease window, and each next one is twice
  as long, up to a third of the window. A pause of a third from the start would
  delay every end by ten seconds after a failure that lasted one;
- the loop stops at the cases of the table in ADR-033 v.7 §2.8. The end of the
  lease is that of the last save that arrived, the claim included, or, if none
  has, one window after the first attempt. The renewal has stopped with the loop of events, so the
  repetitions end within one lease window. The last attempt is made when the lease
  expires;
- the pauses run on the engine's clock. A trigger or an event that comes in a pause
  is dropped, as after the end: the timer service is one for all instances and must
  not wait;
- a move that no event has settled does not hold the last save back: the loop of
  events has ended, so nothing would settle it any more;
- a cancel of the instance doesn't end the loop, the stop of the engine does. The
  instance gets the engine's stop signal by an option of its constructor;
- every failed attempt is reported by `CheckpointDeferred`, as today.

**The unsaved end.** `errs.NotSaved` is a new class. `WaitCompletion` returns the
state that the instance has reached here, `Completed` or `Terminated`, together
with an error of this class, joined with the error that stopped the instance, if
there is one. `Detached` stays the state of a lost instance. `childProcess` doesn't look at it.

**The class of an error.** `instance.HasClass` looks through all errors that an
error wraps. The checks for a foreign conversation, a refused save, a task that is to
be repeated and a broken invariant use it.

**A wait for a moment.** `clock.At(c, t)`, a new function of the public package, reads
the time once more after it has set the wait, and sets it again if the clock has moved,
three times at most. The timer of an instance in memory sets its first wait before its
goroutine starts.
It is public because `pkg/` may not import `internal/`, and the dispatcher needs it.

### §3.3 Changes by file

| File | Change |
|---|---|
| `internal/eventproc/eventproc.go` | `ErrNotTaken`, `ErrWaiterOver` |
| `internal/eventproc/eventhub/eventhub.go` | an ended waiter is replaced |
| `internal/eventproc/eventhub/waiters/message.go` | the table of answers; returning |
| `pkg/thresher/subscription_holder.go` | the answer of the holder; the subscription hold is given up |
| `pkg/messaging/messagebroker.go`, `membroker/membroker.go` | the contract in words |
| `pkg/thresher/wake.go`, `recovery.go` | a trigger for an instance that is over here is refused, not dropped; a stop is no failure |
| `internal/instance/restore.go`, `pkg/thresher/revive.go` | a rebuilt instance knows when the lease of its claim ends; nothing comes back during a stop |
| `docs/design/ADR-033`, `ADR-006`, `ADR-007` | the decisions |
| `internal/instance/last_save.go` (new), `loop.go`, `ownership.go`, `checkpoint_capture.go`, `instance.go` | the repeated last save; the unsaved end; the option |
| `internal/instance/error_class.go` (new), `incident.go`, `ownership.go`, `pkg/thresher/claim.go`, `tasks.go`, `subscription_holder.go` | the class of a wrapped error |
| `pkg/clock/at.go` (new), `pkg/thresher/timer_service.go`, `internal/instance/incident.go`, `ownership.go`, `internal/eventproc/eventhub/waiters/timer.go`, `pkg/tasks/localdispatcher/localdispatcher.go` | a wait for a moment |
| `pkg/errs/errors.go` | `NotSaved` |
| `pkg/thresher/handle.go`, `thresher.go` | the error of `WaitCompletion`; the option is passed |
| `docs/guides/operating/persistence.md`, `instance-lifecycle.md`, `docs/guides/extending/message-broker.md`, `repository.md` | both rules, the shared broker, the repeated message |
| `CHANGELOG.md` | Changed, Fixed |

---

## §4 Verification

| Test | What it proves |
|---|---|
| T-1 | §1.1: the message reaches the owner that is subscribed at the same broker |
| T-2 | the owner isn't subscribed yet: the broker keeps the message and gives it to the owner later |
| T-3 | three engines, two stale subscriptions: the owner gets the message once |
| T-4 | a non-interrupting boundary under T-1 fires once |
| T-5 | the wait is over, or the instance is finished: another instance that waits for the message gets it |
| T-6 | a signal in the same case is dropped with a warning and not published |
| T-7 | §1.3: messages left in the channel are returned in their order: after the ordinary end of a wait, a stop, a cancel and a failure |
| T-8 | §1.4: a message of another conversation is not returned, the subscription stays, and no failure is reported |
| T-9 | a failed publication is logged, and the rest is still published; every publication has a deadline, so a broker that doesn't answer doesn't keep the engine from stopping |
| T-10 | the instance comes back to an engine that has given the wait up: it holds the wait again |
| T-11 | the store fails twice and recovers: one end, no error, the record is terminal, and `WaitCompletion` returns only then |
| T-12 | the store fails until the lease expires: `Completed` with `errs.NotSaved`; `Terminated` with both errors |
| T-13 | meanwhile a second engine cannot claim the instance |
| T-14 | the instance is lost during the repetitions: `errs.NotOwner` |
| T-15 | the engine is stopped during the repetitions: `Shutdown` doesn't wait for the lease; a cancel of the instance doesn't end them |
| T-16 | a value that is not serializable: one attempt, `errs.NotSaved` |
| T-17 | a child with an unsaved end: its caller goes on |
| T-18 | a timer of another instance fires on time during the repetitions |
| T-19 | a processor that joins during a refusal gets the message, and an ended waiter is replaced |
| T-20 | an instance that comes back during a refusal keeps its wait and gets the message |
| T-21 | the engine stops while a message wakes an instance, and the store fails, goes on or has taken the claim: the message is returned, and the instance stays free for another engine |
| T-22 | §1.5: the clock moves while a wait is set, past the moment or closer to it: the wait ends at the moment |

Every rule is broken once to see a test fail. `internal/instance`, `pkg/thresher`
and the waiters run 15 times under the race detector. Then `make ci`.

---

## §5 Prevention

A rule that refuses something names who acts on the refusal and by what call it is told;
ADR-033 v.7 §2.8 does so for each kind of trigger. A test of a refusal goes through
the engine and not through the function that reports it.

---

## §6 Regressions and side effects

- `WaitCompletion` may return later than before if the store fails at the end of
  an instance: up to one lease window.
- A host that takes any error of `WaitCompletion` for a failed instance sees one
  for a completed instance whose end isn't saved.
- With a repository, an instance whose data can't be serialized completes with
  `errs.NotSaved`. Its end wasn't saved before either, and nobody was told.
- A returned message may be received after a later one.
- A late request to an instance that is repeating its last save, for example the
  report of a worker, is answered when the repetitions end. Before, the loop had
  ended at once.
- No public signature changes, and the record keeps its form. `clock.At` and
  `errs.NotSaved` are new.
- Rollback: revert the commits.

Not changed:

- a message whose wake fails for another reason, for example because the store
  doesn't answer, is reported and lost. Only the stop of the engine is no such
  reason: a message whose wake it interrupts is returned;
- a message that has been handed to an instance in memory which no longer waits
  for it is dropped by its loop. The loop doesn't answer the waiter (ADR-017), and
  an answer would touch every way a message is delivered: `ProcessEvent` of an
  instance, a decorator and a boundary, and `WakeParkedTrack`. The window is
  between the first message and the end of the subscription;
- a message that at least one track of an instance rejects by its correlation, while
  the others no longer wait, is dropped: a rejection counts as an answer.

---

## §7 Related

FIX-045 (the ownership of an instance), FIX-046 (boundaries of a released
instance), #405.

---

## §8 Implementation summary

### §8.1 Commits

| Commit | Subject |
|---|---|
| `5e36cd3a` | docs: decide where a message and an unsaved end of an instance go |
| `8ed1c5b0` | fix: return a message that an ended subscription has taken |
| `c8425130` | fix: repeat the last save of an instance while its lease is valid |
| `e4d6e0fe` | fix: keep the wait of an instance that comes back during a refusal |
| `480ebe5f` | docs: tell how messages and unsaved ends behave in a group |
| `89a036d8` | fix: close the findings of the review of FIX-048 |
| `ed53ce73` | test: let the second listing pass before the lease of the caller ends |
| `0e4de981` | fix: find the class of an error that is wrapped |
| `a0ba19d5` | fix: bring no instance back while the engine stops |
| `8dd90a25` | fix: keep a timer exact when the clock moves while it is set |
| `5a1ad448` | fix: close the findings of the last review of FIX-048 |

### §8.2 What the plan did not have

- **A processor that joins during a refusal** (T-19, T-20). The waiter ended while an
  instance came back to it, and the instance waited for ever. Found by the check of the
  first two milestones. `ErrWaiterOver` and the repeated wake came from it.
- **The lease of a rebuilt instance** (`TestTheClaimBoundsTheLastSave`). It counted from
  the first attempt to save the end and not from the claim, so another engine could
  claim the instance while the save was still being repeated. First external review.
- **A stop during a wake** (T-21). The first external review found that the message was
  lost, the second that the instance was terminated for good.
- **The class of a wrapped error** (§1.4). Found when T-8 got a test that goes through
  the engine.
- **A wait for a moment** (§1.5). Found by the race series. The third external review
  added the timer of an instance in memory, the bound of three attempts, and the
  recovery that a stop interrupts.

### §8.3 Verification

`make ci` on the last commit that changes code: 16 of 16 steps, with PostgreSQL, diff
coverage 96.2 %. Race runs of the instance, the thresher, the waiters and the hub: 15
each, all clean.

### §8.4 Backlog

- The subscriptions of an instance move with it to another engine: an issue of its own.
- A message that an instance in memory no longer waits for (§6): an issue of its own.

---

## §9 Open questions

None.
