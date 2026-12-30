# FIX-080 «A subscription stays behind when its instance moves»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/message-delivery` (issue #414; the branch also holds FIX-077, FIX-078 and FIX-081).
**Paired doc:** ADR-033 v.9 and ADR-014 v.4 (both Draft), changed by this fix.
**Upstream:** ADR-033 v.9 §2.8; ADR-007 v.2.5 §2.4; ADR-014 v.4 §2.1.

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
its channel, in its order, and closes it. The channel may just be filled by the goroutine that serves a
busy subscriber, so the change waits for that goroutine to end. What the new subscription doesn't match is
offered to the others after that. A move drops nothing: the limit of the inbox applies again when the
next message is put there. A message with a key isn't given to a wildcard while a subscriber with that
key exists, as in `Publish`.

#### §3.2.3 `pkg/messaging/messagingtest/conformance.go`

Two cases for a broker that offers the interface; they are skipped for others.

#### §3.2.4 `internal/eventproc/eventproc.go`, `internal/eventproc/eventhub/waiters/message.go`

`InstanceWait` marks a processor that is a wait of an instance. The waiter names such a wait by the id
of its event definition. The start events of a process and the processors of the host subscribe
without a name. A channel that the broker has closed ends the waiter, and the hub and the processor
are told, the latter by `WaitMoved`. If the subscription had no name, that is logged as an error. A waiter
that fails while it runs ends its goroutine, also with a broker that doesn't close the channel.

#### §3.2.5 `internal/eventproc/eventhub/eventhub.go`

Two registrations for one definition at the same time built two waiters, and the hub stopped one of
them. With one subscription per wait the second would end that of the first, and the hub might keep the
first. The second registration waits for the first now and joins its waiter. If the hub is stopped
meanwhile, it is refused.

#### §3.2.6 `pkg/thresher/subscription_holder.go`, `revive.go`

The holder gives its hold up at `WaitMoved`. An engine that rebuilds an instance which another one has
had meanwhile withdraws its old holds first, so that the instance subscribes anew. If the rebuild
fails, it takes them back before it gives the instance back: another engine that claims it after that
has the last subscription.

#### §3.2.7 ADR-033, ADR-014, the guides and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | B takes the instance over, and the message comes | it is published once, B goes on, and A holds nothing |
| T-2 | the instance returns to A; with a broker that moves subscriptions and with one that can't | A gets the message |
| T-3 | the message comes while the instance moves | it is served |
| T-4 | conformance: a wait moves; waits are kept apart | the new subscription gets what was left, the old channel is closed, another wait keeps its own |
| T-5 | several registrations for one definition at the same time | one waiter is built |
| T-6 | a key is added to a subscription that is over | nothing comes into its channel |
| T-7 | the hub is stopped while a registration waits for the waiter of another one | it is refused, and no waiter is built |
| T-8 | a wait moves while 60 messages for it are published | the new subscription gets all that is left, in order; the old channel is empty and closed |
| T-9 | the new subscription doesn't match what is left | another subscriber gets it, and the limit of the inbox holds |
| T-10 | a wildcard subscribes while messages wait for a busy subscriber with their key | it gets none, until that subscriber is over |
| T-11 | the broker closes a channel by itself | the hub and the wait are told |
| T-12 | a running waiter loses its subscription, and the broker doesn't close the channel | its goroutine ends |
| T-13 | the instance can't be rebuilt | the engine subscribes first and gives the claim back then |
| T-14 | another subscription has the key of a wait that moves | the successor gets what is left |
| T-15 | the old subscription is ended while the wait moves | nothing is left in it when `Unsubscribe` is over; the successor gets all, in order |
| T-16 | a start event and the wait of an instance subscribe | only the latter names its wait |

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
- An engine that stands still for longer than its lease may subscribe for an instance that another
  engine has by then, and ends the subscription of that one. The next message comes to it, is returned,
  and waits with the broker until the instance waits anew. The broker doesn't know the claims.
- If the rebuild of an instance fails and the broker then refuses the subscription that the engine takes
  back, the engine doesn't listen for that wait. It logs an error.
- Two waits of one definition register the same new key at once, and the broker refuses the key. Only
  the first registration fails; the second one isn't told.

---

## §6 Regressions and side effects

- A broker without the interface works as before.
- A broker that closes a channel by itself ends the waiter now with the state `Ended`, where it was
  `Stopped`, and the engine gives up its hold of the wait. The instance waits again when it is rebuilt
  for another reason.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-045 introduced the return of a message; FIX-077 widened it.
- FIX-081: a defect that the tests of this fix have found.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `eb241007` | the documents and the code; T-1 to T-5, together with FIX-081 |
| 2 | `2cf4b8c7` | the findings of the reviews; T-6 to T-13 |
| 3 | `061db87f` | the findings of the second reading; T-14 to T-16 |
| 4 | the commit of this section | this summary |

### §8.2 Empirical findings

An external reviewer read the code twice, the second time only the repairs, and an internal agent that
hadn't written the change read the documents. Another internal agent broke the code in 43 places. The
repairs of the second reading haven't been reviewed again.

- **The hub built two waiters for one definition** if two registrations came at once. Nobody noticed as
  long as both could listen. T-5.
- **The handover between the goroutines of the broker was thought through for one order only.** The
  first version could write into a closed channel, which ends the program, change the order, and leave
  messages for nobody. The successor now waits until the old goroutine is over. T-8, T-9.
- **The second reading found the neighbouring orders:** another subscriber was served before the
  successor (T-14), the old holder could return what the successor had as well (T-15), and a small limit
  of the inbox dropped messages because of the move alone (T-9).
- The conformance suite asked every broker for an order that the contract doesn't promise. The check
  stands in the tests of the built-in broker now.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
