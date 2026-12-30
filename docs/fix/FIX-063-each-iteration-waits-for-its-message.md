# FIX-063 «A parallel Receive Task waits for one message only, and its key can't read the item»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-waits` (issues #430, #420 and #445).
**Paired doc:** FIX-064.
**Upstream:** ADR-006 v.7 §2.9.3, §2.9.5; ADR-025 v.5.1 §2.15a; ADR-016 v.2 §2.4.

**Grounded in (internal artifacts):**
- `internal/instance/track.go`: `armWaiters`, `iterationKey`; `activity_exec.go`:
  `parkIterations`; `loop.go`: `dispatchToParked`; `decorator_events.go`: `eventSubs`.

---

## §1 Symptoms

A Receive Task is a parallel Multi-Instance over three items and names its key by
`WithIterationCorrelation`.

- **§1.1** The expression can't read the item of its iteration: the activity ends in an
  incident, in a sequential Multi-Instance too (#420).
- **§1.2** With an expression that reads nothing of the iteration, one message with a foreign key
  completes the whole activity, and the results are `[zzz nil nil]`. With a repository the
  right messages leave it active for ever (#430).
- **§1.3** An interrupting boundary event ends the activity, and its subscription stays. The
  next message with that key is lost there, and another instance waits in vain.
- **§1.4** One iteration has got its message, and the others still wait. A second message with its key,
  meant for another instance, is taken and dropped, and that instance waits for ever.

---

## §2 Root Cause Analysis

- **§1.1** The key is computed when the token arrives at the activity. The iterations don't
  exist yet, and the frame of the key has only the scope of the token.
- **§1.2** `armWaiters` records each wait under the ordinal of the track, so all iterations are
  one wait. The decorator, which is the subscriber, had no keys, so the loop didn't compare
  them. With a repository the engine held the subscription instead of the decorator, and its
  delivery went to the track, where no iteration takes it.
- **§1.3** The subscription was withdrawn by the pass that took its message. Nothing withdrew it when
  the activity ended in another way.
- **§1.4** The decorator forgets the key of the served iteration, but the subscription at the broker keeps
  it: a `messageWaiter` can add a key and never takes one away. The tests asked about the end of the activity
  and not about the end of one wait.
- **Not caught:** the tests with a key had a message catch in a parallel Sub-Process, where
  each iteration has a track of its own. ADR-006 §2.9.5 describes the decorator, and no test
  had a parallel activity that waits for a message by itself.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The decorator keeps one subscription for each definition, with the keys of its waiting iterations, and the loop gives a message to one of them | it is what ADR-006 §2.9.5 decides; the hub learns nothing of iterations | the loop has one more way of delivery | chosen |
| B. Each iteration subscribes by itself | the way of the Sub-Process | nobody owns the subscriptions, which §2.9.5 rejects; two of them with one key get one message twice | rejected |
| C. Refuse such a model at registration | small | the model is right, and ADR-006 §2.9.3 allows it | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/track.go`

A wait for an event has two steps. `declareWait` computes the key over the data of the
iteration, tells the decorator the key and the loop the wait. `armWaiters` subscribes; a
parallel activity subscribes in `armFanOut`, after all its iterations have declared. The arrival
of the token at an iterated activity declares nothing: its iterations do.

#### §3.2.2 `internal/instance/activity_exec.go`, `decorator_events.go`, `std_loop.go`

- A parallel activity declares the waits of all iterations and subscribes once then, so a
  message that is waiting in the broker finds the iteration it belongs to.
- `eventSubs` keeps the key of each waiting iteration. The broker gets the keys of the
  conversation and those keys.
- When the decorator leaves the activity in any way, `endWaits` withdraws what is left. An
  instance that leaves memory keeps its waits.
- The identity of the subscriber has the track besides the instance and the node: two
  iterations of an outer Sub-Process are two subscribers.
- The engine doesn't hold the subscription of a parallel activity. The instance stays in memory, as
  every instance with a Receive Task does (#412); to release this one, the hold is needed too.

#### §3.2.3 `internal/eventproc/eventhub`: `eventhub.go`, `waiters/message.go`

When a wait with a key ends and the waiter has others, the hub asks the waiter to compare its keys with those of
its processors. If the broker has a key that no processor names any more, the waiter ends its subscription, gives
back to the broker what is left in the channel, and subscribes anew with the keys that remain. In between a message
waits in the broker, so none is lost. The broker is called without a lock of the hub.
A waiter makes one change of its keys at a time, an added key included, and each compares with the processors as they are then, so a late one
can't bring a dead key back. A key that the conversation or another waiting iteration has too stays.

The same step serves the iterations of a parallel Sub-Process with a message catch: there each track is a
processor, and its key leaves with it.

Rejected: a method `RemoveKey` of `messaging.Subscription`. Every adapter of a host would have to have it, and a
broker whose key is a queue binding does the same work as for a new subscription.

If the broker refuses the new subscription, the waiter fails, and every activity that still waits at it gets an incident,
as when the broker refuses the first one.

#### §3.2.4 `internal/instance/loop.go`

- A wait names its iteration and its key. A message goes to the first of those that wait for
  its key, in the order of ADR-006 §2.9.3, and to nobody if none does.
- The gate of the conversation (ADR-016 §2.4) holds for an iterated Receive Task as for every
  other wait for a message.
- The hub brings one message to each subscriber. Two decorators of one node, in two iterations of an
  outer activity, therefore bring it twice; the loop serves one iteration and drops the
  second copy.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | parallel and sequential, with and without a repository; a foreign key, then the keys in another order than the items | the foreign message completes nothing; the results stand at the places of their items |
| T-2 | two items with one key | the first message goes to the lower ordinal, the second to the other |
| T-3 | an item without a key | an incident; no subscription is left, and the next message serves another instance |
| T-4 | a restart after one of three messages, parallel and sequential | the served iteration stays served, the other two wait and complete |
| T-5 | an outer parallel Sub-Process runs the same Receive Task twice, with the same keys | one message ends one wait, and four messages complete the instance |
| T-6 | an interrupting boundary event ends the activity, parallel and sequential, with and without a repository | the messages serve the next instance, and the engine holds no subscription |
| T-7 | a message with the key of a waiting iteration from another conversation | it is dropped, the next one of the conversation is taken |
| T-8 | the message of a decorated wait in the loop | nobody waits: nothing changes; one of two waits: the track still waits; the second copy serves nobody |
| T-9 | the subscriber of a parallel activity | one subscription with the keys of the waiting iterations; it is withdrawn after the last one |
| T-10 | the hub refuses the subscription | an incident |
| T-11 | one of three iterations has got its message, and another instance waits with the same key; parallel Receive Task and parallel Sub-Process, with and without a repository | the second message with that key completes the other instance; the two other iterations still get theirs |
| T-12 | two iterations have one key, and one of them is served | the key stays, and the second message serves the other |
| T-13 | messages lie in the channel when the keys change | they are given back, and none is lost |
| T-14 | the broker refuses the new subscription, and two activities still wait | an incident of each |
| T-15 | two waits end at once, and a third begins | the broker has exactly the live keys |

T-1 to T-7 are in `pkg/thresher/iteration_receive_test.go`. T-8 to T-10 are in `internal/instance`:
T-8 is `TestAMessageGoesToOneIteration`, T-9 and T-10 are in its `iteration_receive_test.go`.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example.

---

## §5 Prevention

The loop has one function that says which wait gets a message. The end of an activity withdraws
its subscriptions in one place, whichever way it ends.

### Known limits

- A message that the waiter has already taken from the channel when the wait of its key ends is dropped by the
  loop, with a fact, instead of going back to the broker (#415).
  The same happens to a message whose key the conversation has too, if no iteration waits for it any more.

- A message that comes while the pass before is leaving its wait can be lost (#415). It concerns
  a sequential activity whose messages come at once.
- An instance with a parallel Receive Task doesn't leave memory (#412).
- A sequential Receive Task without a key inside a parallel Sub-Process fails the instance:
  two waits without a key are ambiguous (ADR-006 §2.9.3). The error says it.

---

## §6 Regressions and side effects

- A message that belongs to another conversation no longer completes an iteration of a
  Receive Task.
- Rollback: together with FIX-064, which ends the waits by the same function. The record of an
  instance has no new fields.

---

## §7 Related

- FIX-049 repaired the keys of iterations in a Sub-Process and found #420.
- FIX-064: the completion condition ends these waits.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Documents | `a6f141e0` | this document, FIX-064, ADR-006, ADR-025 |
| Code | `70dd3911` | the waits of the iterations and their end; T-1 to T-6, T-8 to T-10 |
| Review | the next commit | T-7, and the last message of a definition stays known (§8.2) |

### §8.2 Where the work differs from the first draft

**The second copy of a message was known only while somebody waited.** The loop forgot the last
message of a definition together with its last wait. The second subscriber could begin to wait
before its copy came, and take it. Now the last message stays known.

---

## §9 Open questions

None.
