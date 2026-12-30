# FIX-093 «A restart forgets the Event Sub-Processes of a Sub-Process»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/join-rounds` (issue #452).
**Paired doc:** none.
**Upstream:** ADR-023 v.6 §2.10; ADR-033 v.9 §2.1.

**Grounded in (internal artifacts):**
- `internal/instance/loop.go`: `start`; `scope_handler.go`: `armScopeHandlers`, `fireScopeHandler`,
  `runScopeHandler`; `scope_decorator.go`: `handleScopeOpen`, `reattachScope`; `boundary_watch.go`:
  `fireBoundary`; `join_scopes.go`: `removeScope`.

---

## §1 Symptoms

### §1.1 A trigger finds nobody after a restart

A Sub-Process with a signal Event Sub-Process waits. The engine crashes and restores the instance. The
signal comes, and nothing happens. Under `DeadlockTerminate` (FIX-092 §3.2.6) the instance even ends with
`instance is in a deadlock` if its token waits at a join: the engine sees no event that can still come.

### §1.2 A handler is interrupted by its own scope

An interrupting Event Sub-Process of the Process runs. After a restart it is armed again. A second trigger
cancels the running handler and starts it anew.

### §1.3 A scope is interrupted only once in the life of the instance

A Sub-Process repeats, or is entered again by a cycle. Its interrupting Event Sub-Process has interrupted
one run. In the next run its trigger is ignored, and so is an interrupting boundary event of the Sub-Process.

---

## §2 Root cause analysis

`armScopeHandlers` is called in two places: `start` arms the handlers of the root, and `handleScopeOpen`
those of a scope that opens. A restored scope doesn't open: its host attaches to it. So §1.1. `start` doesn't
ask whether a handler already runs. So §1.2.

`scopeInterrupted` is kept by the path of the scope and was cleared only when the instance ends. All runs of
a Sub-Process have the same path. So §1.3.

The tests of Event Sub-Processes had no restart and no second run of the scope.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Decision |
|---|---|
| A. The record names the interrupted scopes | rejected: a new schema for what follows from the rest. A scope is interrupted exactly as long as its interrupting handler has a token in it |
| B. Arm the handlers when the host attaches | rejected: the root needs a second way, and until then the scope looks as if no event could come |
| C. Arm all of them once, when the tokens and the incidents are back | chosen |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/scope_handler.go`, `loop.go`

`armRestoredHandlers` takes the place of the arming of the root in `start`. It marks the scopes in which an
interrupting handler has a token, and arms the handlers of the root and of every other open scope. A scope that
is ending and a canceled Transaction get none, as in an instance that was not restarted. A compensation handler interrupts
nothing. In a new instance there is only the root.

#### §3.2.2 `internal/instance/join_scopes.go`, `boundary_watch.go`

`removeScope` takes the mark of the scope away. An interrupting boundary event sets none any more: it closes
the scope in the same turn of the loop, and its handlers are disarmed with it.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | a restart at a standstill in a Sub-Process with an interrupting Event Sub-Process, under `DeadlockTerminate`; `armRestoredHandlers` over an open, an ended and a canceled scope, and beside each kind of handler | no `Deadlocked`; the trigger runs the handler, and the instance completes. Only the open scope is armed, also beside a compensation handler and one that doesn't interrupt |
| T-2 | a restart while an interrupting handler runs, in the root and in a Sub-Process | nothing is armed; the handler runs to its end and the instance completes |
| T-3 | the same with a handler that doesn't interrupt | it is armed again |
| T-4 | a Sub-Process that repeats twice, interrupted in each pass | the handler runs in both |

Each of them fails without its part of §3.2.

---

## §5 Prevention

What guards a scope is armed in two situations, when it opens and when it is restored. A new kind of guard needs a test
for both.

### Known limits

- The record holds no deadline of a timer Event Sub-Process, neither of the root nor of a Sub-Process. After a
  restart the timer is counted from the beginning, and one that has fired fires again.

---

## §6 Regressions and side effects

- A restored instance with an armed Event Sub-Process in a Sub-Process stays in memory, as it did before the
  restart (ADR-007 v.2.4 §2.4).
- The schema of the record doesn't change.
- Rollback: revert the commit of this document.

---

## §7 Related

- FIX-092: its deadlock made the lost handlers visible. The defect was found in the review of its code.

---

## §8 Implementation summary

As described.

---

## §9 Open questions

None.
