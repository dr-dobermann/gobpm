# FIX-066 «One message fires the boundary event of every iteration»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-messages` (issue #416).
**Paired doc:** ADR-006 v.8, changed by this fix.
**Upstream:** ADR-006 v.8 §2.9.1, §2.9.3; ADR-016 v.2 §2.4; ADR-023 v.6 §2.10.

**Grounded in (internal artifacts):**
- `internal/instance/boundary_watch.go`: `boundaryWatch`, `holdBoundary`, `applyBoundary`,
  `fireBoundary`; `internal/instance/scope_handler.go`: `armScopeHandlers`;
  `internal/instance/loop.go`: `dispatchMessage`, `applyOwned`.

---

## §1 Symptoms

A boundary event and the start of an Event Sub-Process are called a *watch* here: they wait beside
an activity or a scope, and no token stands at them.

### §1.1 A message fires every iteration

A parallel Multi-Instance Sub-Process has a task with a message boundary in its body. One message
fires the boundary in all iterations: 3 of 3, in 10 runs of 10, with a repository and without.

### §1.2 A message fires the watch of another conversation

Two instances of an order process, A and B, are started by messages with the key of the order. Each
has a task with a boundary for `payment received`. The payment of B interrupted the task of A in 1
of 12 runs of a probe, and in 2 of 10 of another. A catch event in the same place was right in 12
of 12. An Event Sub-Process lacks the same check.

### §1.3 The message of a boundary can't be read

The step behind a message boundary reads the item of the message and gets `OBJECT_NOT_FOUND`, in 20
runs of 20. The guide *Boundary events* promises that it is there.

---

## §2 Root Cause Analysis

- **§1.1:** each iteration arms its own watch and subscribes it with the hub, which gives a message to
  every subscriber. An execution that waits has a second step for that: `dispatchMessage` looks for
  the one to which the key of the message belongs. A watch fires directly.
- **§1.2:** a watch gave the hub no correlation keys, and an empty set of keys matches every
  envelope. `dispatchMessage` checks the conversation once more, and a watch didn't.
- **§1.3:** the item is bound by the execution that waited, in its own frame. A boundary has none, so
  nobody bound it.
- **Not caught:** the tests of message watches have one instance and one iteration, and no step reads
  the item.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. A watch declares its key by `events.WithIterationCorrelation`, as a catch event does. A watch without one in a parallel body is refused at registration | one rule for all waits; a model that can't work is found before it runs | a model that used such a boundary to stop all iterations is refused; it needs a boundary of the Multi-Instance itself | chosen |
| B. Without a key, all iterations fire as before | no model breaks | a message serves one waiter (ADR-006 v.8 §2.9.2); the exception would hold for watches only | rejected |
| C. Without a key, the first iteration fires | no model is refused | an arbitrary choice that looks like a decision | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/message_watch.go` (new)

Both kinds of a watch have an address: the conversation of the instance, the key of the iteration and
its ordinals. `addressWatch` works it out when the watch is armed. If a second watch of the same
event has to be armed and one of them has no key, the instance fails.

A message fires a watch by two ways: `fireMessage` for one that the hub brings, and
`fireHeldBoundary` for one that a holder of the engine brings, which already names its watch.
Both check the conversation. `fireMessage` takes a message once, although every watch brings it.
Of the watches with its key it chooses the one with the lowest ordinals. Then it checks the
conversation.

`bindBoundaryItem` writes the item into the scope of the guarded activity before the token leaves.
If this fails, the instance fails.

#### §3.2.2 `internal/instance/boundary_watch.go`, `restore.go`, `recorded_wait.go`

A trigger that a holder of the engine reports carries its message now, so `FireBoundary` has a
parameter for it, and a wake keeps it until the boundary is armed again. A wake whose message belongs
to another conversation is refused, as for a catch event. The hold of a boundary names its
iteration. If no holder takes such a hold, the instance fails, as for a catch event.

#### §3.2.3 `internal/instance/scope_handler.go`, `loop.go`

The start of an Event Sub-Process is addressed when it is armed and fires by `fireMessage`.

#### §3.2.4 `internal/instance/snapshot/snapshot.go`

`checkParallelBody` refuses a wait for a message without a key in the body of a parallel activity, at
any depth. Before this only the parallel Receive Task was refused at registration; a catch event
failed the running instance.

#### §3.2.5 `pkg/thresher`: `wake.go`, `subscription_holder.go`, `iteration_holder.go`

The holder of subscriptions accepts an iteration for a boundary too, chooses among such holds as
among those of catch events, and gives the message to the boundary.

#### §3.2.6 Guides and CHANGELOG

`events/boundary.md`, `events/event-subprocess.md`, `events/message.md`,
`iteration/multi-instance.md` and `operating/correlation.md`.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | three iterations, two of them with one key; a boundary and an Event Sub-Process, interrupting and not; with and without a repository | a message fires the watch of its key, the first of two equal ones; one without a match fires none; the step behind reads the message |
| T-2 | two orders wait in the same way | each gets its own payment; one whose payload belongs to nobody fires none, though the broker was given the key of A |
| T-3 | a body with a catch, a Receive Task, a boundary, an Event Sub-Process, a throw event, an Event-Based Gateway; with and without a key; one level deeper; sequential | the first four are refused without a key in a parallel body, everything else is accepted |
| T-4 | two tokens at one catch, and at one activity with a message boundary, without a key | the instance fails and names the missing correlation |
| T-5 | the key of a watch can't be evaluated | the instance fails |
| T-6 | the hold of a boundary | it has the keys, the value and the ordinals; one that nobody takes fails the instance |
| T-7 | the item of a boundary can't be bound | the instance fails |
| T-8 | an interrupting boundary event (message, signal, error, escalation) leads back to its activity, which another message boundary guards too | the activity runs again and the instance completes |
| T-9 | a holder brings a message of another conversation to an armed boundary | it doesn't fire, and the next message fires it |

T-1 and T-2 are in `pkg/thresher/message_watch_test.go`, and without an engine in
`internal/instance/message_watch_test.go`, with T-5 to T-7. T-3 is
`internal/instance/snapshot/parallel_body_test.go`, and by registration
`TestKeylessConcurrentWaitersRefused` in `pkg/thresher`; T-4 is
`TestTwoTokensAtOneMessageAreRefused` in `internal/instance/msg_routing_test.go`. T-8 is
`pkg/thresher/boundary_back_test.go`, and T-9 is `TestAHeldBoundaryKeepsToItsConversation` in
`internal/instance/message_watch_test.go`.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example. The tests
of the touched packages are run 15 times with the race detector.

---

## §5 Prevention

- ADR-006 v.8 §2.9.3 says that the correlation holds for every wait for a message and names the
  four kinds.
- The start of a handler and a boundary event fire by the same function, so a new kind of watch
  can't leave out a check.

**Known limits:**

- An Event-Based Gateway has no option for an iteration key. In a parallel body it works while one of its
  executions waits for a message at a time; a second one fails the instance.
- A watch and a catch event that wait for one message in one instance have separate
  subscriptions, and the message serves one of them. Which one isn't defined (ADR-006 v.8
  §2.9.3).
- A key declared on an arm of an Event-Based Gateway isn't used.
- An Error or Escalation boundary gives no data to its flow, as before.
- A non-interrupting message boundary without a key that leads back to its own activity fails the
  instance: two tokens then wait for one message.
- Two messages with one key may come together while the engine holds the boundaries of two
  iterations with that key. Both are then given to the first iteration, and the second message is
  lost.

---

## §6 Regressions and side effects

- **A model that worked by accident is refused:** a message boundary, a catch event, a Receive
  Task or an Event Sub-Process without a key in the body of a parallel Multi-Instance. To stop
  all iterations by one message, put the boundary on the Multi-Instance. To stop one, declare
  `events.WithIterationCorrelation`.
- The item of a signal that fires a boundary event is written into the scope of the guarded
  activity too. It was not written before, and it replaces a datum of the same name there.
- An instance with two tokens at activities guarded by one keyless message boundary fails, where one
  message fired both.
- The item of a message overwrites the data with the same name in the scope of the guarded activity, as that
  of a catch event in the same place does.
- Rollback: the format of the record doesn't change.

---

## §7 Related

- FIX-063 and FIX-064: the iterations of a Receive Task.
- FIX-065: the key of a message that an event throws.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Documents | `32735c0e` | with FIX-065 |
| Code | `8d0538c0` | T-1 to T-7 |
| Review of the documents | `5f8b16ed` | the ADR, the guides and this document |
| Review of the code | `592d1fe6` | the flow back to an activity; T-8, T-9 |
| Series of runs | the next commit | the step of the activity is canceled before its waits end; `TestInterruptingBoundaryDiscardsIgnoredCtxResult` checks the order |

### §8.2 Where the work differs from the first draft

**A flow back to the guarded activity failed the instance.** An interrupting boundary event may lead
back to its own activity, for a retry or a reminder. The engine started the new token before the old
one had left, so for a moment two tokens waited for one message without a key. The refusal of
§3.2.1 then failed the instance. The same had happened before this fix to a Receive Task whose
boundary event led back to it. `leaveBy` ends the waits of the activity first now, for every
interrupting boundary event.

---

## §9 Open questions

None.
