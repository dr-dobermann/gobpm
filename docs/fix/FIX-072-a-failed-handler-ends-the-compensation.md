# FIX-072 «A failed handler ends the compensation, and a canceled one is reported as done»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/compensation-handlers` (issues #434 and #446; the branch also holds FIX-070 and
FIX-071).
**Paired doc:** ADR-026 v.2 and ADR-028 v.4 (Draft), changed by this fix.
**Upstream:** ADR-026 v.2 §2.7, §2.11; ADR-028 v.4 §2.1, §2.3; ADR-036 v.2 §2.2, §2.4, §2.6;
ADR-033 v.9 §2.10.

**Grounded in (internal artifacts):**
- `internal/instance/compensation_watch.go`: `runNextCompensation`, `compensationTrackEnded`,
  `finishSweep`; `internal/instance/compensation_ledger.go`: `collectCompensation`,
  `discardLedgers`; `internal/instance/transaction.go`;
  `internal/instance/loop.go`: `settled`, `applyOwned`, `applyFailed`;
  `internal/instance/incident.go`: `retryIncident`, `resolveIncident`, `awaitsArm`;
  `internal/instance/scope_runtime.go`: `stopScopeWork`;
  `internal/instance/scope_handler.go`: `interruptScopeSiblings`.

---

## §1 Symptoms

1. Three activities are to be compensated, and the first handler fails. The other two are never
   compensated, no fact names them, and the throw that waits goes on as if all were done.
2. A Transaction does the same and leaves through its Cancel boundary, which says that everything is
   undone.
3. A retry of the incident runs the handler without its snapshot, so it reads the present data. The
   sweep doesn't go on.
4. An instance is canceled while a handler runs. The activity is reported as `Compensated`.
5. A compensation throw in an Event Sub-Process finds nothing to compensate, so an Event Sub-Process
   that catches the error of a handler couldn't compensate the rest.
6. A throw that doesn't wait compensates in a Transaction, and a Cancel comes before it is over. The
   Transaction leaves through its Cancel boundary at once.

---

## §2 Root Cause Analysis

- The entries leave the ledger when the sweep begins. `compensationTrackEnded` drops the sweep with
  the first failure, and the entries with it.
- An incident knows its node and its scope, and not that the node was a handler.
- `applyOwned` takes every end of the track of a handler for a success, and `settled` turns the
  failure of an interrupted track into an end.
- The end of a scope deletes its running sweeps without a word (`stopScopeWork`), and an interrupting
  Event Sub-Process leaves them.
- `applyCompensate` takes the ledger of the scope in which the throw stands. For a throw in an Event
  Sub-Process that is the scope of the handler, and not the one around it (ADR-026 v.2 §2.2).
- `cancelTransaction` waits for its own sweep only, and that one is empty.
- **Not caught:** `TestCompensateHandlerFailureFaults` had one entry only. No test cancels an instance
  while a handler runs and looks at the facts.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. An incident holds the sweep; a caught error breaks it off, and the rest goes back into the ledger | nothing is lost; the operator or the model decides | the thrower may wait long | chosen |
| B. Go on with the other entries at once, with the incident open | the independent ones are undone sooner | the order is reverse because later work may depend on earlier work; undoing the earlier first may be wrong | rejected |
| C. End the instance on a failed handler | simple | one failed call loses the whole undo | rejected |
| D. Always go on, and report the failure at the end | no waiting | a Transaction would again say that everything is undone | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/compensation_failure.go`, `compensation_watch.go`

- `compensationTrackEnded` reports `Compensated` for a handler that has come to its end, and
  `Terminated` for a canceled one.
- `catchError` looks for the catcher, and `endHandler` acts on what it finds. Caught by a boundary of
  the handler: `Failed`, and the sweep goes on. Not caught, with an incident: the sweep stays. Not
  caught, and the instance ends: `Failed`.
- `breakOffSweeps` ends the sweeps of a scope: `Terminated` for the running handler (`Failed` if it is
  the one whose error was caught), the rest back into the ledger, before the newer entries. A
  Transaction whose sweep is broken off isn't aborting any more.
- `collectCompensation` leaves the entries without a handler in the ledger.
- `compensatedScope` finds the scope that a throw in an Event Sub-Process means. The scope of a
  compensation Event Sub-Process gets a copy of the entries of the Sub-Process that it undoes.
- An abort whose own sweep is over waits while another one runs in its scope (`finishAborts`).

#### §3.2.2 `internal/instance/incident.go`

A retry of a handler gets the snapshot of its entry and takes its place in the sweep. *Resolve* goes on
with the sweep. The instance stays in memory while an incident of a handler is open or dead-lettered,
because the record leaves it out.

#### §3.2.3 `internal/instance/scope_runtime.go`, `scope_handler.go`

Both ends of the work in a scope break its sweeps off. An interrupting Event Sub-Process discards the
ledgers of the nested scopes that it closes.

#### §3.2.4 `internal/instance/checkpoint_capture.go`

The incident of a handler and the watches over it are left out of the record. The restart runs the
handler again. An entry is recorded with the entries folded into it, and an abort that waits is
recorded as a sweep without entries.

#### §3.2.5 `pkg/observability/echolevel.go`

`Compensation/Failed` is logged as a warning.

#### §3.2.6 ADR-026, ADR-028, ADR-033, ADR-036, the guides and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | three entries, the first handler fails once; a throw that waits | an incident; the throw waits; after a retry the handler has its snapshot, and all three are compensated in order |
| T-2 | as T-1, with *resolve*; with *give up* | the sweep goes on; it stays, and a cancel of the instance ends it |
| T-3 | a Transaction whose handler fails | it doesn't leave before the retry; then by the Cancel boundary |
| T-4 | an Error boundary of the Transaction catches the error | the token goes on there; the rest is reported `Discarded`; `Failed` for the handler |
| T-5 | an Error Event Sub-Process inside the scope catches the error and throws a compensation | the rest is compensated; a Transaction then completes by its normal flow |
| T-6 | a boundary event of the handler catches the error | `Failed`, and the sweep goes on |
| T-7 | the instance is canceled, or the scope is ended by a boundary or an interrupting Event Sub-Process, while a handler runs | `Terminated`, no `Compensated`; the rest `Discarded`, or left to the handler |
| T-8 | a throw that doesn't wait; the handler fails | the instance keeps the incident; after a retry it completes |
| T-9 | a restart with an open incident of a handler | the handler runs again, once, and the sweep goes on |
| T-10 | a scope-wide throw and a completed Sub-Process without a handler | the entry stays, and a targeted throw finds the inner one |
| T-11 | the handler is an Event Sub-Process and a step in it fails; the scope around it catches the error of the step | the incident is at the step, and the sweep goes on after a retry; `Failed` |
| T-12 | a Transaction is canceled while the handler of another sweep, of a throw or of a first Cancel, has an incident; with a restart; the incident of the last handler is resolved | it waits for the retry or the resolution; all is undone once, then the Cancel boundary |
| T-13 | the last handler of an abort succeeds at the second attempt | its incident is resolved, not overtaken |
| T-14 | a throw inside a compensation Event Sub-Process; with a restart; the handler has completed a step with a handler of its own | what the Sub-Process has completed is compensated, and the handler's own step only by a targeted throw; otherwise it is `Discarded` |
| T-15 | an interrupting boundary event of the handler fires while its incident is open | `Terminated`, and the sweep goes on |
| T-16 | a broken sweep, with a newer entry in the ledger | the rest stands before the newer entry |
| T-17 | a throw in an Event Sub-Process names an activity completed in it | it is compensated |
| T-18 | an Error End Event in a handler, caught by nobody | the instance fails; `Failed` |
| T-19 | an interrupting Event Sub-Process closes a Sub-Process with a ledger | `Discarded` before the handler goes on |
| T-20 | two compensations of one activity at once, both handlers fail | an incident each; the instance stays in memory |
| T-21 | an abort waits for a sweep, and an Event Sub-Process of the Transaction catches the error of its handler | the abort is over; the Transaction completes by its normal flow |

T-1 to T-21 are in `internal/instance/compensation_failure_test.go`. They replace
`TestCompensateHandlerFailureFaults`.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example. The tests
of the touched packages are run 15 times with the race detector.

---

## §5 Prevention

ADR-026 v.2 §2.11 has a row for every end of a handler. One function ends a sweep early.

**Known limits:**

- After a restart the attempts of an incident of a handler are counted from the start, and a handler
  that the operator gave up runs again (ADR-033 v.9 §2.10).
- Two sweeps of one scope that run at once and are broken off together may leave their rests in the
  ledger in either order.
- The steps inside a boundary handler that is a Sub-Process read the present data, not the snapshot.
- The flow behind a boundary event of the last handler is ended with the abort (ADR-028 v.4 §2.3).

---

## §6 Regressions and side effects

- A process whose handler fails waits for the operator, where it went on before.
- A compensation throw in an Event Sub-Process compensates the scope around it. A scope-wide throw
  no longer compensates what was completed inside the Event Sub-Process; a targeted one still does.
- The record keeps the nesting of the ledger. That is part of schema 8, which no release has yet; an
  older record has the entries side by side and is read as before.
- Rollback: a record with nested entries loses them in an engine without this change.

---

## §7 Related

- FIX-070: which event catches the error of a handler. FIX-071: what a handler reads and writes.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `e572e932` | the documents |
| 2 | `e1adf57b` | the sweep of a failing handler; T-1 to T-11 |
| 3 | `f29468d2` | the findings of the review; T-12 to T-21 |
| 4 | the commit of this section | the findings of the second review; more cases of T-12 and T-14 |

### §8.2 Empirical findings

An internal agent that hadn't written the change reviewed the code and the documents. No external
reviewer was available. Another internal agent reviewed the repairs of stage 3; those of stage 4 haven't
been reviewed again.

- **The abort didn't wait for a sweep that ran already** (symptom 6). The draft looked at the sweep of
  the abort only.
- **The incident of the last handler was closed as overtaken after a successful retry**, because the
  end of the sweep closed the scope first.
- **A throw in a compensation Event Sub-Process compensated nothing**, although ADR-026 promised it.
- **An Error End Event in a handler was reported as `Terminated`.** The instance was stopped before the
  handler was marked as failed; T-18 showed it.
- **An abort hung after the incident of the last handler was resolved.** It went on only after an event
  of a track, and a resolution has none.
- **A scope-wide throw in a compensation Event Sub-Process also undid the handler's own steps**, because
  they stood in one ledger with the copied entries. Steps that nobody compensated vanished without
  `Discarded`.
- Eleven of 26 deliberate defects had stayed without a failing test. T-16 to T-21 cover them, except one
  that changes nothing that can be seen.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
