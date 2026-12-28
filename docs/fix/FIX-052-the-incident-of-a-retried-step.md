# FIX-052 «A retried step leaves its incident open or its Sub-Process miscounted»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/subprocess-tasks-release` (found by FIX-050 T-9).
**Paired doc:** none.
**Upstream:** ADR-036 v.2 §2.2, §2.4, §2.5.

**Grounded in (internal artifacts):**
- `internal/instance/incident.go`: `retryIncident`, `raiseIncident`,
  `overtakeIncidents`, `resolveIncident`, `closeIncidentsOnProgress`.
- `internal/instance/loop.go`: `apply`, `applyFailed`; `scope_runtime.go`:
  `decScopePinned`, `incidentHoldsScope`, `adoptRestoredScopes`.

---

## §1 Symptoms

A step has failed, its incident is open, and the operator retries it. Each case below
happens in every run on master.

- **§1.1** The retry ends with a BPMN error, and an Error boundary on the step catches it.
  The process goes on through the boundary, but the incident stays `open`, so the instance
  never completes.
- **§1.2** The step has no outgoing flow, and the retry succeeds. The incident stays
  `open`, and the instance never completes.
- **§1.3** The step stands in a Sub-Process, and an interrupting boundary fires on it while
  the retry runs. The Sub-Process closes at once: the lane behind the boundary is
  cancelled, and the process goes on after the Sub-Process.
- **§1.4** The step stands in a Sub-Process, and the engine restarts while the retry waits,
  for an answer to a human task for example. The retry succeeds, and the Sub-Process never
  completes.

---

## §2 Root Cause Analysis

- **§2.1** (§1.1, §1.2) An incident is closed as resolved when the track of the retry moves
  to the next node (`applyMoved`). A track that is caught by an Error boundary, and one
  that ends at its step, don't move.
- **§2.2** (§1.3, §1.4) An open incident keeps its scope open by a count of its own, a pin.
  `retryIncident` gives the pin up, because the new track has a count. But nothing records
  that. `overtakeIncidents` gives the pin up once more, so the scope of §1.3 drains while
  the lane runs. `adoptRestoredScopes` counts a pin for every open incident, and the track
  of the retry beside it, so the scope of §1.4 never drains.
- **Not caught**, because the tests of a retry have the step at the top level of the
  process, where there is no scope to count, and let the retry succeed and move on.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The incident keeps its pin while the retry runs, and the track has a count beside it | the pin has one rule | every end of a retry has to give the pin up, the normal one included, where the incident is closed today without touching the scope | rejected |
| B. The incident knows that its retry runs | one place decides whether there is a pin | a field that a restore has to set | chosen |
| C. The field is written into the record | the restore reads it | the record has it already: the track that the incident names is among the restored ones only if it is a running attempt | rejected |

### §3.2 Changes by file

- **`internal/instance/incident.go`.** A field `attempting`: set by `retryIncident`, cleared
  when the attempt fails and the incident is raised again. An operator can retry twice
  before the first retry has ended; if both fail, the incident takes one count and gives
  the other up. A pin is given up in one function, `releasePin`, which does nothing while
  a retry runs.
- **`internal/instance/scope_runtime.go`.** `incidentHoldsScope` says no while a retry runs.
  `adoptRestoredScopes` sets the field first.
- **`internal/instance/loop.go`.** A track that ends at its step closes its incident as
  resolved, as a move does. A failure that a boundary, or a handler of the scope, has
  caught closes it as overtaken: an interrupting boundary on a node with an incident does
  so (ADR-036 v.2 §2.4), and an Error boundary always interrupts.
- **`CHANGELOG.md`.**

---

## §4 Verification

| # | Case | Assertion |
|---|---|---|
| T-1 | a retry is interrupted by an Error boundary and by a signal boundary, at the step and at the Sub-Process around it | the lane runs, and the process doesn't go on after the Sub-Process before the lane has ended; the incident is `overtaken`; the instance completes |
| T-2 | the engine restarts while the retry waits for an answer | the task keeps its id; after the answer the Sub-Process and the instance complete |
| T-3 | a retry of a step without an outgoing flow | the incident is `resolved`; the instance completes |
| T-4 | a Call Activity whose called process succeeds first and is refused at the retry (FIX-050 T-9) | the boundary catches the second outcome; the instance completes |
| T-5 | the retry in a Sub-Process fails too, and the next one succeeds | the incident is `resolved`; the Sub-Process and the instance complete |
| T-6 | the instance is cancelled while the retry waits | it ends `Terminated`; the incident isn't `resolved` |
| T-7 | in a Sub-Process, a second retry before the first has ended; both fail, the next one succeeds | the Sub-Process and the instance complete |

T-2, T-3, T-4 and the two cases of T-1 at the step fail before the change in every run. The two
at the Sub-Process passed: the scope is closed as a whole there. They and T-5 to T-7 guard
the change.

---

## §5 Prevention

T-1 and T-2 have the retried step inside a Sub-Process, where the count matters.

---

## §6 Regressions and side effects

- An instance that stayed active for ever completes. A host that waited for the operator to
  close such an incident doesn't have to any more.
- An instance that was recorded with the leftover incident of §1.1 or §1.2 keeps it. The
  operator closes it with `Resolve` or `Give up` as before.
- No public signature and no record format changes.
- Rollback: revert the commit.

---

## §7 Related

FIX-047 (boundaries over an incident); SRD-079 (incidents).

Not in this fix: whether an operation of the operator on an incident whose retry already
runs should be refused. ADR-036 v.2 is silent on it, and today it is accepted.

---

## §8 Implementation summary

### §8.1 Commits

| Commit | Subject |
|---|---|
| `6b86de5d` | fix: settle the incident of a retried step |

### §8.2 What the plan did not have

A second retry before the first has ended (T-7) kept the count of the scope twice. Found by
the check of the milestone.

### §8.3 Verification

`make ci` with PostgreSQL passes on `6a5d984d`, the last commit that changes code: 16 of 16
steps, 97.4 % of the 427 changed lines covered; `make lock-sweep` is clean.

### §8.4 Backlog

The question of §7, whether a second operation on a running retry should be refused, is
open in ADR-036 and has no issue yet.

---

## §9 Open questions

None.
