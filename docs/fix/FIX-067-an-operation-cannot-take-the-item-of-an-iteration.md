# FIX-067 «The message of an operation can't take the item of an iteration»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-messages` (issue #418).
**Paired doc:** ADR-025 v.5.1 (Draft), completed by this fix.
**Upstream:** ADR-025 v.5.1 §2.6; ADR-024 v.8 §2.15.

**Grounded in (internal artifacts):**
- `pkg/model/service/operation.go`: `BindInput`; `internal/instance/mi.go`: `miBinding`,
  `prepareIteration`; `internal/instance/activity_exec.go`: `iterationLocals`;
  `internal/instance/scope.go`: `bindValueAt`; `pkg/convert/bpmn/loopchar.go`: `loopItem`.

---

## §1 Symptoms

A Multi-Instance gives an iteration its element under the name of `WithInputCollection(ref, item)`. An
operation with an input message, in the engine or for a worker, doesn't find it:

```
GetDataByID: no data with ItemDefinition id "v" visible from "/p/sp-body-3"
```

The model needs a task in between that puts the value under the right id. An operation that reads the
element by its name works.

---

## §2 Root Cause Analysis

- `BindInput` looks for the datum by the id of the message's item. `bindValueAt` and `iterationLocals`
  make an item definition for the element with a generated id, new for every iteration.
- The model can't name the id. In the standard `inputDataItem` is a `DataInput` with an
  `itemSubjectRef` (BPMN §10.3.8, Table 10.29); ours had the name only. The import reported the
  `itemSubjectRef` as dropped.
- **Not caught:** the test of FIX-050 that needed the element in a message put a task before it, which
  was the way around.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The model gives the element an item definition by an option | what the standard has; the import can fill it | one more option to know | chosen |
| B. The element takes the definition of the collection | nothing to declare | that definition describes the collection (`isCollection`), and a search by its id would find the element or the whole collection, depending on the scope | rejected |
| C. `BindInput` looks by the name of the item too | nothing to declare | an operation would find data by an equal word; everywhere else the id decides | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/model/activities/multiinstance.go`

`WithInputItemDefinition(def)` and `InputItemDefinition()`. A nil definition is refused, and so is one
without `WithInputCollection`. The engine uses the id; the value comes from the collection.

#### §3.2.2 `internal/instance`: `mi.go`, `activity_exec.go`, `scope_decorator.go`, `scope.go`

The id goes with the element to the three places that bind it: the frame of a leaf iteration, the
scope of a parallel iteration of a Sub-Process, and that of a sequential one.

#### §3.2.3 `pkg/convert/bpmn/loopchar.go`

The `itemSubjectRef` of an `inputDataItem` becomes the definition. One that names nothing is refused,
as at a data object. That of an `outputDataItem` is still reported as dropped, because the engine reads the
result by its name.

#### §3.2.4 Guide and CHANGELOG

`docs/guides/iteration/multi-instance.md`.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | an operation with an input message, as the iterated task and in an iterated Sub-Process; parallel and sequential | it gets each element once, in order if sequential |
| T-2 | the same for the job of a worker in a parallel Sub-Process | the payload of each job is the element |
| T-3 | the option with a definition, without one, with nil, with a cardinality | the last two are refused |
| T-4 | the import of an `inputDataItem` with an `itemSubjectRef` | it is the definition and isn't reported; an unknown one is refused |

T-1 and T-2 are in `pkg/thresher/item_definition_test.go`, T-3 in
`pkg/model/activities/multiinstance_test.go`, T-4 in `pkg/convert/bpmn/loopchar_test.go`.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example.

---

## §5 Prevention

The guide shows the option next to an operation with an input message.

**Known limit:** if another datum in the same scope has the same id, the one with the lower name is found
(ADR-010 v.4 §2.1). The element of a sequential Sub-Process is bound in the scope around the activity, so
the id of a process property shouldn't be given to it.

---

## §6 Regressions and side effects

- A model without the option works as before.
- **A document whose `inputDataItem` names an unknown item definition is refused by the import**, where the
  attribute was ignored.
- Rollback: one commit; the format of the record doesn't change.

---

## §7 Related

- FIX-050: the test that needed the way around.
- FIX-068: the id of an item is lost when the instance comes back from its record.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Document, code | `4395d864` | T-1 to T-4 |

### §8.2 Where the work differs from the first draft

The review of the documents found that a record lost the id of an item definition, so the operation
failed after a restart. The defect concerns every datum: FIX-068.

---

## §9 Open questions

None.
