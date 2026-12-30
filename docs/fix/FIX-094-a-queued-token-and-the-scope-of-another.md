# FIX-094 «A token that waits for a scope acts on the scope of another one»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/join-rounds`.
**Paired doc:** none.
**Upstream:** ADR-018 v.1 §2.2; ADR-023 v.6 §2.5 and §2.10; ADR-025 v.5.1 §2.9.3a.

**Grounded in (internal artifacts):**
- `internal/instance/boundary_watch.go`: `hostChildScope`, `cancelHostScope`, `exitThrough`, `fireBoundary`;
  `scope_decorator.go`: `handleScopeOpen`; `scope_runtime.go`: `cancelScope`, `serveScopeQueue`,
  `releaseScopeHost`, `dropUnattached`; `scope_exec.go`: `handleCancelIterations`; `standstill.go`:
  `boundariesArmed`.

---

## §1 Symptoms

Two tokens come to one Sub-Process. The first is in its scope, and the second waits for the place
(ADR-025 v.5.1 §2.9.3a). Each has its own boundary events, because each has come to the activity.

### §1.1 The boundary event of the waiting token closes the scope of the other one

```
token A: in the Sub-Process          -> its scope is canceled
token B: waits; its boundary fires   -> leaves by the boundary event
```

A test shows it: after the boundary event of B the fact `Scope Canceled` comes for the scope of A.

### §1.2 The boundary event of the waiting token is ignored

An interrupting Event Sub-Process has interrupted the scope of A. An interrupting boundary event of B does
nothing, and B goes on waiting. The check for a deadlock (FIX-092) counts this boundary event as spent too, so
it can end an instance that B's event would still move.

### §1.3 The waiting token waits forever

The boundary event of A closes the scope of A. The place is free, but nobody gives it to B. The instance never
ends, and no fact says why. The same follows when an error or an escalation is caught on the Sub-Process, when
a Transaction is canceled, and when a completion condition ends the iterations of A.

### §1.4 A restart runs the Sub-Process once more

A has left the scope, and B gets the place. The engine saves at once. A isn't gone yet, so the record shows it at
the Sub-Process without a scope. A crash now, and the restored A runs the whole Sub-Process a second time. This
happens also when the scope of A simply ends.

---

## §2 Root cause analysis

`hostChildScope` computes the path of the scope from the place of the token and the activity. The path is the
same for both tokens, and nobody compares the owner, which the entry of the scope names. So §1.1 and §1.2.

The queue belongs to the entry of the scope. `cancelScope` removes the entry, and the queue with it. Who ends a
scope from inside, and `dropUnattached`, serve the queue after that; `cancelHostScope`, `exitThrough` and
`handleCancelIterations` don't. So §1.3.

The request of B asks for a save when its scope is open. If B gets the place from A, this is in the middle of the
turn that takes A away, or before A has heard that its scope is over. So §1.4.

There was no test with two tokens at one Sub-Process and a boundary event.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Decision |
|---|---|
| A. Each token gets a scope with a path of its own, and the queue goes | rejected: ADR-025 v.5.1 §2.9.3a keeps the paths, because the facts carry them |
| B. The boundary events of a waiting token are armed only when it gets the place | rejected: the token is at the activity, and the deadline of its timer runs from there (ADR-018 v.1 §2.1) |
| C. `cancelScope` serves the queue itself | rejected: it is also called for the scopes inside one that is ending, whose tokens are stopped only afterwards; a waiting one would begin its work first |
| D. Ask for the owner of the scope, and serve the queue where a scope is closed from outside | chosen |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/boundary_watch.go`

`hostChildScope` returns a path only if the scope is open and belongs to this token. `fireBoundary`,
`cancelHostScope` and `boundariesArmed` ask it, so all three are right with that.

#### §3.2.2 `internal/instance/scope_runtime.go`, `scope_exec.go`, `boundary_watch.go`

A new `vacateScope` cancels a scope and gives its place to the next token that waits for it. `cancelHostScope`,
`exitThrough`, `handleCancelIterations` and `dropUnattached` call it. The request of a token that is gone is
skipped, as before, and an instance that is ending opens nothing.

The save that the request asks for follows the turn of the loop (`saveDue`). And from the end of its scope until
it has gone on, a token counts as one whose data is ahead of its position (`track.ahead`), so no record is written
in between (ADR-033 v.9 §2.2). A token with iterations goes on from the recorded ones and needs no mark.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | the interrupting boundary event of the waiting token | it leaves by the event; the scope of the other token isn't canceled, its step isn't run again, and the token goes on behind the Sub-Process |
| T-2 | the interrupting boundary event of the token in the scope | the scope is canceled once, and the waiting token runs the Sub-Process |
| T-3 | the interrupting boundary event of the waiting token, while an Event Sub-Process has interrupted the scope | the token leaves by the event, and the handler runs to its end |
| T-4 | the same, with a handler that stands still, under `DeadlockTerminate` | no `Deadlocked` as long as the boundary event may come |
| T-5 | the scope is left by an error, by an escalation, by a canceled Transaction, and by the completion condition of parallel iterations | in each case the waiting token gets the place, and the instance completes |
| T-6 | three tokens, and the second is gone when the place becomes free | the third gets it |
| T-7 | two tokens and a store that keeps every record; the first leaves by the end of its scope, by a boundary event, by an error | no record shows the first token at the Sub-Process once it has left |

Each of them fails without its part of the change.

---

## §5 Prevention

A path names a place, and not who is in it. Code that finds a scope by a computed path compares the owner
before it acts on the scope. The comment of `hostChildScope` says so.

---

## §6 Regressions and side effects

- A waiting token now begins its run where it hung before. A process that relied on the end of the engine to
  get rid of it does its work.
- The form of the record doesn't change. A save may come one event later.
- Rollback: revert the commit of this document.

---

## §7 Related

- FIX-093: found in the review of its code. The defect is older than this branch.
- FIX-092: its check for a deadlock asks the same function.

---

## §8 Implementation summary

As described.

---

## §9 Open questions

None.
