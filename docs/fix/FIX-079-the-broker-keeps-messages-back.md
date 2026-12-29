# FIX-079 «The in-memory broker keeps messages back»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/engine-start` (found by the review of FIX-073 and FIX-074).
**Paired doc:** ADR-014 v.3 (Draft), changed by this fix.
**Upstream:** ADR-014 v.3 §2.1; ADR-016 v.2 §2.3.

**Grounded in (internal artifacts):**
- `pkg/messaging/membroker/membroker.go`: `Publish`, `drainInboxLocked`.

---

## §1 Symptom

The engine is paused, 40 messages come, and it goes on. 16 instances start. The other 24 messages stay
in the inbox of the broker until somebody else subscribes for the same name. The same happens at the
start of the engine, and to any subscriber that is slower than its messages.

---

## §2 Root Cause Analysis

- The channel of a subscription has room for 16 messages. What doesn't fit goes into the inbox.
- The inbox is looked through in `Subscribe` and `AddKey` only. Nothing brings the rest when the
  subscriber has made room.
- **Not caught:** two tests stated that the rest stays in the inbox. The conformance suite never
  published more than a few messages.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. A goroutine brings the rest, one message at a time, while there is a rest | the contract of `C()` stays; the inbox stays bounded | one goroutine for each busy subscription | chosen |
| B. A channel without a bound | no goroutine | Go has none; the bound of the inbox would mean nothing | rejected |
| C. The subscriber asks for more | no goroutine | every broker and every subscriber would have to change | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/messaging/membroker/membroker.go`

While the inbox has messages for a busy subscription, `feed` brings them. A new message goes behind
them, so the order stays. `Unsubscribe` waits until `feed` has ended: afterwards nothing comes into the
channel, and the message that was on its way goes to another subscriber or back into the inbox.

#### §3.2.2 `pkg/messaging/messagebroker.go`, `messagingtest/conformance.go`

The contract says it, and the suite checks it for every broker.

#### §3.2.3 ADR-014, the guide `extending/message-broker.md` and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | more messages than there is room for: before the subscription, after it, and with a new key | all come, in order |
| T-2 | a busy subscriber leaves while it reads | nothing comes after `Unsubscribe`, and the next subscriber gets the rest |
| T-3 | 40 messages come during the start or a pause of the engine | 40 instances |
| T-4 | the conformance suite: 200 messages for one subscriber | all come |

### §4.2 The gate

As FIX-073 §4.2, and the race series of `pkg/messaging/...`.

---

## §5 Prevention

T-4 holds for the brokers of the users too.

---

## §6 Regressions and side effects

- A broker of a user that keeps messages back fails the suite now.
- A subscriber that neither reads nor unsubscribes keeps one goroutine.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-073, FIX-074: messages wait with the broker.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `e235f722` | the document, the broker and T-1 to T-4 |
| 2 | the commit of this section | this section |

### §8.2 Empirical findings

An internal agent that hadn't written the change reviewed the documents, and another one the code. No
external reviewer was available. The repairs of stage 4 haven't been reviewed again.

- The defect was found by the review of FIX-073: with the default broker only 16 of the kept messages
  were served.
- Two tests had stated the old behaviour as intended. They are replaced.
- The contract is new for the brokers of users, so the conformance suite may fail for one of them.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
