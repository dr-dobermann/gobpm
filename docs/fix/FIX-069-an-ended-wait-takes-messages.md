# FIX-069 «A wait that has ended takes messages for others»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/ended-waits` (found while FIX-066 was tested; no issue).
**Paired doc:** ADR-017 v.2 (Draft), changed by this fix.
**Upstream:** ADR-017 v.2 §2; ADR-006 v.8 §2.4, §2.9.4.

**Grounded in (internal artifacts):**
- `internal/instance/track.go`: `armWaiters`, `unregisterEvent`, `awaitTrigger`;
  `internal/instance/restore.go`: `Discard`;
  `internal/eventproc/eventhub/waiters/waiters.go`: `sameProcessor`.

---

## §1 Symptoms

An instance waits for a message at a catch event or a Receive Task. It is canceled, or the
scope with the wait is interrupted. Then another instance waits for a message of the same name, and
the message comes. It is lost: the second instance goes on waiting.

A probe with an engine without a repository lost the message in 5 runs of 5 after a cancellation, and in
3 of 3 after the first instance had got its own message and completed.

---

## §2 Root Cause Analysis

- `armWaiters` subscribed the *instance* for a message, and `unregisterEvent` withdrew the *track*. The
  hub finds a subscription by the id of the subscriber, so it found none. It answered "not
  found", which counts as "already gone", and the subscription stayed for the life of the engine.
- A wait that a cancellation ends called `unregisterEvent` for no trigger. A signal or a timer that
  came later was dropped without harm, but its subscription stayed too.
- A wait that never began left its subscriptions as well: the instance was canceled while the wait
  was being armed, or one arm of an Event-Based Gateway couldn't be subscribed.
- **Not caught:** the tests looked at the instance that waits, not at the one that comes after it.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. Each wait subscribes in the name of the instance, by its own id | the subscription ends with the wait; one rule for all triggers | several tracks at one event bring one message several times, and the loop has to take it once | chosen |
| B. One subscription of the instance, withdrawn when its last wait for the message ends | one copy of a message | somebody has to count the waits, on the loop, while the tracks subscribe by themselves | rejected |
| C. Withdraw the instance at its end only | small | an interrupted wait keeps taking messages while the instance lives | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/correlation.go`, `track.go`

`messageWait` is the subscriber: it has the id of the track, and it passes the message and the
question for the correlation keys to the instance. `unregisterEvent` withdraws the same subscriber.
`withdrawWait` does it for a wait of a canceled or a failed track, at the one place where a track
ends, and for a wait that can't be armed whole. A wait of an instance that leaves memory isn't
withdrawn there, because the engine holds it.

An iterated activity is subscribed by its decorator and withdraws by itself, as before.

#### §3.2.2 `internal/instance/loop.go`

`dispatchMessage` remembers the message that a wait of a track has got, as it did for iterations, so
the second copy isn't taken for a new message.

#### §3.2.3 `internal/instance/restore.go`

`Discard` withdraws the waits of the tracks, and needs no second step for messages.

#### §3.2.4 `internal/eventproc/eventhub/waiters/message.go`

The subscription of a served wait may be withdrawn before its waiter has reported the delivery. The
hub doesn't know the waiter any more, and that isn't an error.

#### §3.2.5 ADR-017 and CHANGELOG

§2 says to whom the subscription belongs and when it ends.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | an instance at a catch event gets its message and completes, or is canceled, or a boundary event interrupts the scope of the catch; another instance waits | the message goes to the other instance |
| T-2 | an instance gets its message and completes; the next message comes before anybody waits | the next instance gets it |
| T-3 | two tokens of one instance wait at two events | the end of one wait leaves the other |
| T-4 | an instance with a message boundary or a message Event Sub-Process is canceled | as T-1 |
| T-5 | as T-1, with a repository | as T-1 |
| T-6 | the subscriber of a message catch | it has the id of the track and speaks for the instance |
| T-7 | an instance is canceled while its wait is being subscribed | as T-1 |
| T-8 | an Event-Based Gateway of two messages, one of which can't be subscribed | an incident; the other message goes to the next instance, five times |

T-1 to T-5, T-7 and T-8 are in `pkg/thresher/ended_wait_test.go`, T-6 is `TestCheckNodeTypeRegistersPerTrigger` in
`internal/instance/inbound_delivery_test.go`. T-1, T-2, T-7 and T-8 fail without the fix. T-3, T-4
and T-5 pass without it too and guard the other ways to wait.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example. The tests
of the touched packages are run 15 times with the race detector.

---

## §5 Prevention

ADR-017 v.2 §2 gives one rule for all triggers: a subscription ends with its wait.

**Known limits:**

- A message that comes in the moment between the end of a wait and its withdrawal may still be
  taken. FIX-069 makes this moment short and doesn't remove it.

---

## §6 Regressions and side effects

- Several tokens of one instance at one catch event are several subscribers of the engine where there
  was one. The broker still sees one subscription.
- Rollback: the format of the record doesn't change.

---

## §7 Related

- FIX-066: the waits of boundary events and Event Sub-Processes.

---

## §8 Implementation summary

| Commit | What |
|---|---|
| `175e052c` | the subscriber of a wait, its withdrawal after a cancellation, ADR-017 |
| `0ba508e4` | the withdrawal at every end of a track and of a wait armed in part; the late report of a waiter |

The second commit came from the review of the first one: a track that was canceled before it began to
wait never reached the withdrawal.

`make ci` passed on `0ba508e4`, 16 of 16 steps. The tests of `internal/instance`, `pkg/thresher` and
`pkg/model/gateways` ran 15 times each with the race detector, 45 of 45 green.

---

## §9 Open questions

None.
