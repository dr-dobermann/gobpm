# FIX-071 «A handler loses what it writes, or fails on a property»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/compensation-handlers` (issue #435; the branch also holds FIX-070 and FIX-072).
**Paired doc:** ADR-023 v.7 and ADR-026 v.2 (Draft), changed by this fix.
**Upstream:** ADR-023 v.7 §2.10; ADR-026 v.2 §2.5; ADR-010 v.4 §2.3.

**Grounded in (internal artifacts):**
- `internal/scope/scope.go`: `Commit`, `SnapshotAt`; `internal/scope/frame.go`: `Frame.Commit`,
  `InstantiateInputs`, `BindLocal`;
  `internal/instance/scope_decorator.go`: `handleScopeOpen`, `seedOpenedScope`;
  `internal/instance/compensation_watch.go`: `seedFrameInputs`;
  `internal/instance/restore.go`: `restoreScopes`.

---

## §1 Symptoms

1. A step of an Event Sub-Process sets `flag` to 7. After the end of the handler it is 0 again. So
   it is for a compensation, for an interrupting start and for a non-interrupting one.
2. A compensation handler at a boundary fails if the process declares a property: "compensation
   snapshot datum isn't a parameter".
3. A compensation handler at a boundary fails if it has an input whose name is in the snapshot:
   "duplicate parameter name".

---

## §2 Root Cause Analysis

- An Event Sub-Process opens a scope of its own, as every Sub-Process does. A step commits into the
  scope it runs in, and the scope is dropped at its end.
- `seedFrameInputs` puts the snapshot among the inputs of the node. Inputs are parameters, and the
  snapshot holds properties and Data Objects as they are. The declared inputs of the node come into
  the same map, which refuses a name twice.
- **Not caught:** the handlers of the tests read and don't write, and the data of their processes
  are results of tasks, which are parameters.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The scope of an Event Sub-Process passes the results of its steps to the scope around it | the engine's own data stay inside; the scope still counts tokens and holds the snapshot | the data plane learns one more kind of scope | chosen |
| B. No own scope for an Event Sub-Process | nothing to pass | two handlers at once would share the names of their iterations, and the snapshot would have no place | rejected |
| C. Copy the changed data out at the end of the handler | small | the enclosing scope sees them late: a conditional event or a join there works with old data, and a handler that is canceled loses all | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/scope/scope.go`

`PassResults(path, own)` marks a scope: results go to the scope around it, except for the names in
`own`. `CommitResults` stores the results of a step by this rule. A name that the scope holds itself,
which is a part of the snapshot, is replaced there too, so that the next step reads the new value.
`Commit` stores where it is told, as before; the engine uses it for its own data.

#### §3.2.2 `internal/scope/frame.go`

`Frame.Commit` uses `CommitResults`.

#### §3.2.3 `internal/instance`

- `openScope` opens a scope and marks that of an Event Sub-Process; `own` are its Data Objects. The
  restore does the same, so the record needs nothing new.
- The results of a Multi-Instance and of a Call Activity are results of a step too.
- `commitWakeInputs` stores the outputs of a task that woke the instance. It runs in the loop, after
  the scopes are restored, because they decide where a result goes. `Restore` did it before.
- The snapshot goes to the local data of the frame (`BindLocal`), as copies: a second run of the
  handler reads the same values.

#### §3.2.4 ADR-023, ADR-026, the guides and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | an Event Sub-Process writes: interrupting, non-interrupting, compensation | the enclosing scope has the value |
| T-2 | a compensation Event Sub-Process of two steps; the first writes a name of the snapshot | the second reads the written value, and the snapshot for the other names |
| T-3 | an Event Sub-Process with a Data Object, and a Multi-Instance and a Call Activity in one | the Data Object and `loopCounter` stay inside, the collection and the outputs go out |
| T-4 | an embedded Sub-Process inside a handler; a handler inside a handler | the first keeps its data, the second passes through both |
| T-5 | a compensation handler at a boundary; the process has a property and a Data Object, the handler an input of the same name | it runs, and reads the snapshot and its own input |
| T-6 | a restart while a handler waits | what it writes afterwards goes out too |
| T-7 | `PassResults` and `CommitResults` with wrong parameters | an error; nothing is stored |

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example. The tests
of the touched packages are run 15 times with the race detector.

---

## §5 Prevention

The place of a result is decided in one function of the data plane.

**Known limits:** none.

---

## §6 Regressions and side effects

- What an Event Sub-Process writes stays, and overwrites a datum of the same name. A model that
  counted on the loss sees the value now.
- Rollback: the format of the record doesn't change.

---

## §7 Related

- FIX-072: the second run of a handler after an incident.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `e572e932` | the documents |
| 2 | `132f897f` | the results of an Event Sub-Process, the snapshot of a boundary handler |

### §8.2 Empirical findings

None beyond §2.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
