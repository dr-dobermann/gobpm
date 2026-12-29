# FIX-080 «A subscription stays behind when its instance moves»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/message-delivery` (issue #414; the branch also holds FIX-077, FIX-078 and FIX-081).
**Paired doc:** ADR-033 v.9 (Draft), changed by this fix.
**Upstream:** ADR-033 v.9 §2.8; ADR-007 v.2.5 §2.4; ADR-014 v.3 §2.1.

**Grounded in (internal artifacts):**
- `pkg/messaging/messagebroker.go`, `pkg/messaging/membroker/membroker.go`;
- `internal/eventproc/eventhub/waiters/message.go`: `Service`, `runMessageService`;
- `pkg/thresher/subscription_holder.go`, `pkg/thresher/revive.go`.

---

## §1 Symptom

Two engines share a store and a broker. Engine A has an instance that waits for a message, and engine
B takes the instance over. Both are subscribed now. The broker sees two equal subscribers and may
choose A, which has to give the message back:

```
broker ── message ──> A   "not my instance" ──> publishes it again ──> broker ──> B
```

The message comes later, may lose its place among the others, and is lost if A crashes in between.

---

## §2 Root Cause Analysis

- A subscription has no name. The broker can't know that the two stand for the same wait.
- A learns that it has lost the instance only from its next save or from the next trigger.
- An instance that comes back to A finds the old hold there and keeps it, although the subscription
  behind it may be gone.
- **Not caught:** the tests of FIX-045 show that the message arrives in the end, not how often it has
  been published.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. An optional interface of the broker: one subscription per wait, the last one counts | brokers of users go on working; the engine asks for nothing else | such a broker returns messages as before | chosen |
| B. The same as a new parameter of `Subscribe` | one way | breaks every broker, also those of a single engine | rejected |
| C. A looks at the store before it takes a message | no change of the broker | a reading per message, and the message has left the broker already | rejected |
| D. The owner tells the others to unsubscribe | no change of the broker | the engines of a group don't know each other | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/messaging/messagebroker.go`

The optional interface `WaitSubscriber` with `SubscribeWait(ctx, waitID, name, keys...)`.

#### §3.2.2 `pkg/messaging/membroker/membroker.go`

`SubscribeWait`: a new subscription replaces the one with the same `waitID`, takes over what is left in
its channel and closes it.

#### §3.2.3 `pkg/messaging/messagingtest/conformance.go`

Two cases for a broker that offers the interface; they are skipped for others.

#### §3.2.4 `internal/eventproc/eventproc.go`, `internal/eventproc/eventhub/waiters/message.go`

`InstanceWait` marks a processor that is a wait of an instance. The waiter names such a wait by the id
of its event definition. The start events of a process and the processors of the host subscribe
without a name. A channel that the broker has closed ends the waiter, and the processor is told by
`WaitMoved`.

#### §3.2.5 `internal/eventproc/eventhub/eventhub.go`

Two registrations for one definition at the same time built two waiters, and the hub stopped one of
them. With one subscription per wait the second would end that of the first, and the hub might keep the
first. The second registration waits for the first now and joins its waiter.

#### §3.2.6 `pkg/thresher/subscription_holder.go`, `revive.go`

The holder gives its hold up at `WaitMoved`. An engine that rebuilds an instance which another one has
had meanwhile withdraws its old holds first, so that the instance subscribes anew. If the rebuild
fails, it takes them back.

#### §3.2.7 ADR-033, ADR-014, the guides and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | B takes the instance over, and the message comes | it is published once, B goes on, and A holds nothing |
| T-2 | the instance returns to A; with a broker that moves subscriptions and with one that can't | A gets the message |
| T-3 | the message comes while the instance moves | it is served once |
| T-4 | conformance: a wait moves; waits are kept apart | the new subscription gets what was left, the old channel is closed, another wait keeps its own |
| T-5 | several registrations for one definition at the same time | one waiter is built |
| T-6 | a key is added to a subscription that is over | nothing comes into its channel |

### §4.2 The gate

`make ci`, and the race series of `pkg/thresher`, `internal/instance`, `internal/eventproc/eventhub` and
`pkg/messaging`.

---

## §5 Prevention

T-1 counts the publications. The conformance suite holds the contract for the brokers of users.

Known limits:

- Between the claim of an instance and its new subscription, A may still get a message and returns it.
- One engine listens for the messages of an instance that is out of memory. If it crashes, they wait
  with the broker until another engine brings the instance back: at its start, or by a timer or a
  signal that it holds.

---

## §6 Regressions and side effects

- A broker without the interface works as before.
- A broker that closes a channel by itself ends the waiter now with the state `Ended`, where it was
  `Stopped`.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-045 introduced the return of a message; FIX-077 widened it.
- FIX-081: a defect that the tests of this fix have found.

---

## §8 Implementation summary

To be filled after the landing.

---

## §9 Open questions

None.
