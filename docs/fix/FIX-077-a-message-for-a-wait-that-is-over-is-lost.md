# FIX-077 «A message for a wait that is over is lost»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/message-delivery` (issues #415, #414, #412).
**Paired doc:** ADR-006 v.8, ADR-017 v.2 and ADR-033 v.9 (Draft), changed by this fix.
**Upstream:** ADR-006 v.8 §2.4; ADR-017 v.2 §2; ADR-033 v.9 §2.8.

**Grounded in (internal artifacts):**
- `internal/instance`: `Instance.ProcessEvent`, `boundaryWatch.ProcessEvent`,
  `scopeHandlerWatch.ProcessEvent`, `WakeParkedTrack`, `FireBoundary`, `dispatchMessage`,
  `fireMessage`, `fireHeldBoundary`;
- `internal/eventproc/eventhub/waiters/message.go`: `deliver`, `unaskedOrEnd`;
- `pkg/thresher/subscription_holder.go`: `wakeFromSubscription`.

---

## §1 Symptoms

1. An instance in memory waits at an Event-Based Gateway for a message or a timer. The timer fires,
   and the message comes before the gateway has ended its subscriptions. The message is dropped,
   although the broker would have kept it had it come a moment later.
2. The same happens to the second of two messages that come one after the other, to a message for a
   boundary event whose activity has just completed, and to one for an instance that is being ended.
3. An instance that is out of memory gets a message, and the store doesn't answer at that moment. The
   engine reports the failed wake, and the message is lost. A timer is tried again.
4. The last save of an instance fails, and it leaves memory. A message for its present wait finds a
   record that doesn't have this wait. The instance goes on from the record, and the message is lost.

---

## §2 Root Cause Analysis

- `ProcessEvent` returns as soon as the loop has read the event. What the loop does with it stays
  there: `dispatchMessage` and `fireMessage` drop what nobody waits for.
- The way back exists: `eventproc.ErrNotTaken` makes the waiter publish the message again (FIX-048).
  Only the holders of the engine use it.
- `wakeFromSubscription` treats a failed wake as the end of the message.
- `revive` drops the trigger if the record is behind the wait, and reports success.
- **Not caught:** no test looked at the broker after a message had come too late.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The loop answers whether the message was taken, and the waiter returns it if not | one rule for all ways in; the way back exists | the goroutine of the subscription waits for the loop | chosen |
| B. The loop itself publishes the message again | nobody waits | the subscription is still there and gets the message again at once; the loop calls the host's broker | rejected |
| C. The broker takes a message back by an acknowledgment | exact also at a crash | changes the contract of every broker; it is a matter of its own | rejected here |
| For symptom 3: return the message | short | the same subscription gets it at once, and the engine spins | rejected; the engine keeps it and tries again |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/event.go`, `loop.go`, `message_watch.go`, `boundary_watch.go`

An event with a message carries a channel for the answer. The loop answers every event that it has
read: `taken`, or `eventproc.ErrNotTaken` if nothing has said otherwise, so that a new branch that
forgets the answer returns the message and doesn't lose it. A loop that has ended answers for the
events it hasn't read. The rows of ADR-006 v.8 §2.4 decide.

#### §3.2.2 `internal/instance/correlation.go`, `scope_handler.go`, `wake.go`

The four ways in wait for the answer: the wait of a track or of an iterated activity, a boundary
event, an Event Sub-Process, and a holder of the engine.

#### §3.2.3 `internal/eventproc/eventhub/waiters/message.go`

A subscriber that registers again while the waiter asks the others counts as not asked. Otherwise the
waiter would end under it. The iterations of an activity need nothing of the kind: a parallel activity
registers its one subscription after all of them have declared their waits, and a sequential one ends
each wait before the next.

#### §3.2.4 `pkg/thresher/wake.go`, `subscription_holder.go`, `revive.go`

An answer `ErrNotTaken` of an instance in memory is a refusal of the class `waitGone`: the hold is
given up and the message goes back, unless the instance has taken the same hold again. A wake that
fails is repeated after the pause of `WithWakeRetryBackoff`. The stop of the engine ends the
repetition and returns the message, and so does the end of the hold. A message for a wait that the
record doesn't have is refused after the rebuild, by the same class.

#### §3.2.5 ADR-006, ADR-017, ADR-033, the guides and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | an Event-Based Gateway takes one message, and another one for its other arm comes before the subscriptions end | the second message is with the broker |
| T-2 | two messages come for one wait at once | the second one is with the broker, and the next instance takes it |
| T-3 | the loop gets a message for a boundary event or an Event Sub-Process that isn't armed | it answers that the message isn't taken |
| T-4 | a message comes to an instance that is being ended, or that another engine has | not taken |
| T-5 | a message of another conversation, or for no iteration that waits | it is dropped, and the wait goes on |
| T-6 | the passes of a sequential activity wait for one message each, and all messages come at once | every pass gets one |
| T-7 | a subscriber registers again while the waiter asks another one | it is asked; the waiter goes on |
| T-8 | a holder brings a message to an instance in memory whose wait is over | the hold is given up, the message is with the broker |
| T-9 | the store fails at the first wake | the message wakes the instance at the next attempt |
| T-10 | the engine stops, the hold is released, or another engine takes the instance, between two attempts | the message is with the broker |
| T-11 | a message comes for a wait that the record doesn't have | the instance goes on from the record and gets the message at that wait |
| T-12 | a message comes for a boundary event or an Event Sub-Process whose scope another event has interrupted | not taken |
| T-13 | the activity ends while the loop hands a message to one of its iterations | not taken |
| T-14 | the track that a message is for has got its event already | not taken |

### §4.2 The gate

`make ci`, and the race series of `internal/instance`, `pkg/thresher` and
`internal/eventproc/eventhub/...`.

---

## §5 Prevention

ADR-006 v.8 §2.4 has the table of the answers. The default answer is "not taken".

A known limit: if one iteration of an event takes a message and a second one with the same key comes
at once, while other iterations still wait at that event, the second is dropped as one for no
iteration. Its key is still a key of the subscription, so returning it would bring it back at once.

---

## §6 Regressions and side effects

- A message that was lost until now stays with the broker, and a later wait for the same message and
  key takes it. A process that relied on the loss sees an old message there.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-048: a message for an instance of another engine goes back.
- FIX-069: a subscription ends with its wait.
- FIX-066 §5: two messages with one key for two held boundary events.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `2119244b` | the documents and the code; T-1 to T-11 |
| 2 | `2cf4b8c7` | the findings of the reviews; T-12, T-13 |
| 3 | `5a203e30` | a test that proves that a stopping instance takes no message |
| 4 | `061db87f` | the findings of the second reading; T-14 |
| 5 | the commit of this section | this summary |

### §8.2 Empirical findings

An external reviewer read the code twice, the second time only the repairs, and an internal agent that
hadn't written the change read the documents. Another internal agent broke the code in 43 places. The
repairs of the second reading haven't been reviewed again.

- **A message for a boundary event of an interrupted scope was still lost.** The watch was there, so the
  loop answered "taken", and then nothing ran. T-12.
- **A message was lost if its activity ended while the loop handed it over.** T-13.
- **A waiter that failed after it had been stopped closed one channel twice**, which ends the program.
- **A backlog longer than the channel of a subscription changes its order.** Returned messages stand
  behind those that the broker still holds. With 30 messages for 30 sequential passes most came in
  another order, with 12 none did, and none was lost. ADR-006 v.8 §2.4 says so now.
- Twelve of the 43 deliberate defects stayed without a failing test. Four of them have one now, and
  three concerned code that has been rewritten since. One of the others is worth naming: no test
  notices if the engine ignores that a woken instance hasn't taken its message (`triggerTaken`); only
  the answer of the instance is tested.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
