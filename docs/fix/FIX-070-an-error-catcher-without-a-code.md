# FIX-070 «An Error event without a code catches nothing»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/compensation-handlers` (issue #427; the branch also holds FIX-071 and FIX-072).
**Paired doc:** ADR-006 v.8 (Draft), changed by this fix.
**Upstream:** ADR-006 v.8 §2.6; ADR-023 v.7 §2.6, §2.10; ADR-036 v.2 §2.1.

**Grounded in (internal artifacts):**
- `internal/instance/boundary_watch.go`: `matchErrorBoundary`, `matchErrorScopeChain`,
  `errorBoundaryOn`, `errorHandlerAt`;
  `internal/instance/escalation_watch.go`: `matchEscalationScopeChain`;
  `pkg/model/events/error.go`: `NewErrorEventDefinition`;
  `pkg/convert/bpmn/eventdefs.go`: `buildErrorDef`.

---

## §1 Symptoms

1. An Error boundary event whose `Error` has no code is accepted and catches nothing. The error
   opens an incident. BPMN §10.5.4, Table 10.90, says that it catches any Error.
2. An `errorEventDefinition` without an `errorRef`, which BPMN allows, can't be built and isn't
   imported.
3. An Error or Escalation Event Sub-Process that belongs to the Process itself never starts. It is
   armed, and the error opens an incident all the same. Found by a test of this fix.
4. An Error End Event whose `Error` has no code ends its branch without an error.

---

## §2 Root Cause Analysis

- Three places compare the code of the catcher with the code of the error, and nothing else.
- The walk up the scopes asks for the open scope first and ends if there is none. The Process has
  no entry among the scopes, so its handlers were never asked.
- `EndEvent.Exec` takes an empty code for "no error definition".
- **Not caught:** the tests have a code on both sides, and their handlers belong to a Sub-Process.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. An own constructor, `events.NewAnyErrorEventDefinition` | the model says what it means | one more function | chosen |
| B. `NewErrorEventDefinition(nil)` catches any error | nothing new | an `Error` whose construction failed, and whose error nobody looked at, would become a catcher of everything | rejected |
| C. An error without a code of the program is caught too | a boundary "for everything" | it would hide defects of the program from the operator (ADR-006 v.8 §2.6) | rejected |
| D. The first catcher in the model wins | no ranking | the result depends on the order of the elements in the file | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/code_catch.go` (new)

`catches` tells whether a definition catches a code by name, as any, or not. `handlerFor` and
`boundaryFor` choose the best one of a scope and of a node. Errors and Escalations use them alike.

#### §3.2.2 `internal/instance/boundary_watch.go`, `escalation_watch.go`

Both walks ask the handlers of a scope before they look for its entry, so the Process is asked too.

#### §3.2.3 `pkg/model/events/error.go`, `end.go`, `end_options.go`

`NewAnyErrorEventDefinition` and `ErrorCode`. `Error` returns nil for a definition that catches any
error. `NewEndEvent` refuses an error without a code.

#### §3.2.4 `pkg/convert/bpmn/eventdefs.go`

A missing `errorRef` makes a catcher of any error. At an End Event the model refuses it.

#### §3.2.5 ADR-006, `docs/guides/events/error.md`, CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | an activity with boundaries without a code, without an `Error`, with a matching code and with another one | the matching code wins, then the one without a code; a technical failure opens an incident |
| T-2 | the same for a Sub-Process with boundaries and Event Sub-Processes | the inner level wins before the code is compared |
| T-3 | an Event Sub-Process of the Process, the error or the escalation thrown in the Process and in a Sub-Process | it starts, and the instance completes |
| T-4 | a definition without an `Error` | it has no item; it is cloned; an End Event refuses it |
| T-5 | the import without an `errorRef` | a start event gets it, an End Event is refused |

T-1 to T-3 are in `internal/instance/error_catch_test.go`, T-4 is `TestAnyErrorEventDefinition` in
`pkg/model/events/edef_test.go`, T-5 is in `pkg/convert/bpmn/eventdefs_test.go`.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example. The tests
of the touched packages are run 15 times with the race detector.

---

## §5 Prevention

One function compares the codes for all catchers.

**Known limits:**

- An `escalationEventDefinition` without an `escalationRef` is still refused by the import. An
  `Escalation` without a code catches any escalation.

---

## §6 Regressions and side effects

- An Error boundary without a code begins to catch, and an Event Sub-Process of the Process begins to
  run. A model that relied on the incident gets the modeled path now.
- `NewEndEvent` refuses an error without a code. Its branch ended without a word before.
- An Escalation with a code goes to the catcher with that code, where a catch-all that stood
  first in the model got it.
- Rollback: the format of the record doesn't change.

---

## §7 Related

- FIX-072: a compensation handler that fails, and the scopes that catch its error.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `e572e932` | the documents |
| 2 | `e8068be5` | the catchers without a code, the Process as the last level, the import |

### §8.2 Empirical findings

- An Error or Escalation Event Sub-Process of the Process itself was armed and never asked. The issue
  didn't name it; the tests of the scopes showed it.
- An activity can return an Error with an empty code, because `BpmnError` is a plain struct. The
  review found that a catcher without a code took it. It is a technical failure (ADR-006 v.8 §2.6);
  the repair is in the commit of the review.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
