# FIX-065 «A message that an event throws doesn't find its conversation»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-messages` (issue #432).
**Paired doc:** none.
**Upstream:** ADR-016 v.2 §2.2, §2.3; ADR-014 v.3 §2.2.

**Grounded in (internal artifacts):**
- `pkg/model/events/event.go`: `throwEvent`, `emitDefinition`; `pkg/model/msgflow/send.go`:
  `SendResolved`, `publish`; `pkg/model/activities/send_task_options.go`: `WithCorrelationKey`.

---

## §1 Symptoms

Two instances of an order process wait for `payment received`, each by the key of its order. Another
process pays by a message End Event or by a message Intermediate Throw Event. The message goes out
without a key, so no order gets it. It stays in the inbox of the broker. The same message from a
Send Task arrives.

```go
// emitDefinition
return msgflow.SendResolved(ctx, re, med.Message(), nil)
```

`events.WithCorrelationKey` can't help: the constructors of both events refuse it as an option of a
start event.

---

## §2 Root Cause Analysis

- The sending function takes a key, and a throw event has no place for one, so `emitDefinition` passes
  nil. ADR-016 v.2 §2.3 treats tasks and events alike.
- **Not caught:** the tests of throw events have one receiver, which waits by the name.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. `events.WithCorrelationKey` is accepted by the events that throw a message | one option for one thing; the same words as for a Send Task | — | chosen |
| B. A second option, `WithThrowCorrelationKey` | the type of the start option stays | two options of a package for one key | rejected |
| C. The key is found among the declared keys of the process by the message | nothing to declare on the event | a process may declare several keys for one message; a Send Task does it otherwise | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/model/events/start_options.go`, `start.go`, `end.go`

`WithCorrelationKey` returns an option that a start event and a throw event both take. Its signature
doesn't change. A nil key is refused, as before.

#### §3.2.2 `pkg/model/events/event.go`

`throwEvent` keeps the key, its clone has the same one, and `CorrelationKey` returns it. A key on an
event that throws no message is refused at construction. `emitDefinition` gives the key to
`SendResolved`, which derives the value from the payload and associates it with the sending
instance, as for a Send Task. If the payload has no value for a part of the key, the message goes
by its name only.

#### §3.2.3 Guides and CHANGELOG

`docs/guides/events/message.md` and `docs/guides/operating/correlation.md` name the option for the
sending side.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | two orders wait, one is paid by an End Event and the other by an Intermediate Throw Event | each order gets its own payment |
| T-2 | the option on an End Event, a throw event, their clones, a signal event, a none End Event, a catch event, and with nil | the first four have the key; the others are refused |

T-1 is `pkg/thresher/throw_key_test.go`, T-2 `pkg/model/events/throw_key_test.go`.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example.

---

## §5 Prevention

The comment of the option says for which events it is and what a missing value means.

---

## §6 Regressions and side effects

- A model without the option sends as before.
- An instance that sends by a key takes part in that conversation from then on (ADR-016 v.2 §2.4).
- Rollback: one commit; no stored data changes.

---

## §7 Related

- FIX-063: the receiving side for iterations.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Documents | `32735c0e` | with FIX-066 |
| Code | `a5ab0450` | T-1, T-2 |

### §8.2 Where the work differs from the first draft

Nowhere.

---

## §9 Open questions

None.
