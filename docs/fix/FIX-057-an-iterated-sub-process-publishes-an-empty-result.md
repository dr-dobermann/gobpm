# FIX-057 «An iterated Sub-Process publishes an empty result»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-29.
**Author:** Ruslan Gabitov.
**Branch:** `fix/stuck-instances` (issues #444, #440, #411 and #447, each with its own FIX).
**Paired doc:** none.
**Upstream:** ADR-025 v.5.1 §2.6, §2.6.1, §2.13; ADR-036 v.2 §2.1; ADR-033 v.8 §2.10.

**Grounded in (internal artifacts):**
- `internal/instance/result_assembly.go`: `take`, `openResults`, `publish`.
- `internal/instance/activity_exec.go`: `buildIteration`, `iterationFor`,
  `compositeIterationFor`; `std_loop.go`: `runPass`.
- `internal/instance/scope_exec.go`: `run`, `captureIterationOutput`;
  `scope_runtime.go`: `completeScope`; `scope_decorator.go`: `iterationCapture`.

---

## §1 Symptoms

A Sub-Process that is iterated declares a result: an array (`WithLoopResultArray`) or a map
(`WithResultMap`, `WithLoopResultMap`). Every iteration writes the item. The activity
completes, and the published result is empty: an array without a value, a map without an
entry. A task with the same declaration fills it (#411).

| Iteration | Declared result of a Sub-Process |
|---|---|
| Standard Loop | array and map empty |
| sequential Multi-Instance | map empty |
| parallel Multi-Instance | map empty |

`WithOutputCollection`, the collection of the standard, works for a Sub-Process.

---

## §2 Root Cause Analysis

- **§2.1** A result is taken from an iteration by `resultAssembly.take`. The decorators
  hand it to the executor of a task as its `capture`, which runs in the frame of the
  iteration. For a composite activity `buildIteration`, `compositeIterationFor` and
  `runPass` return before that, so nobody calls `take`. `publish` then publishes what
  `openResults` made: an empty value.
- **§2.2** The output collection has a path of its own for a composite: the loop reads the
  item out of the child scope before it closes the scope (`captureIterationOutput`,
  `captureSequentialOutput`). The declared result was added later and has no such path.
- **Not caught:** the tests of the declared results use a User Task.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The loop takes the result from the child scope before it closes, through the cell that the executor already hands over (`iterationCapture`) | the same moment and the same owner as for the output collection; `take` stays the one rule for both kinds of activity | the key of a map is evaluated on the loop | chosen; the loop reads the other outputs of the scope already, and ADR-025 v.5.1 §2.12 says so now |
| B. The scope stays open after its drain until the executor has taken the result | the key is evaluated off the loop | a drained scope that is still open is a new state, which a save, a release and a cancel would have to know | rejected |
| C. The declaration is refused for a composite activity | no code for it | ADR-025 v.5.1 §2.6.1 promises the result to every iterated activity | rejected |

### §3.2 Changes by file

#### §3.2.1 `docs/design/ADR-025-activity-iteration-loop-and-multi-instance.md`

§2.6.1 doesn't say what an iteration without a result leaves. A task leaves a gap today,
and the text says so for both kinds of activity. The output collection of the standard isn't
meant: a Sub-Process that doesn't write its item fails, as before. §2.12 says that the loop
reads what an iteration leaves in its scope. The document is a Draft, so the version stays.

#### §3.2.2 `internal/instance`

- `iterationCapture` gets the assembly, the ordinal and an error. The three places of §2.1
  fill it when the activity declares a result.
- `captureIterationOutput` opens a frame at the child scope and calls `take` whenever the
  cell has an assembly, also when it names no item of an output collection. The two are
  independent.
- `take` gives the array an empty slot for an iteration without a result. It gave none
  before, so the array of a loop was too short when its last pass had no result.
- The frame stands at the scope of the iteration, so the key sees what the body wrote there
  and the runtime values of the iteration, `loopCounter` and the names of ADR-025 v.5.1
  §2.9.2: those are published in that scope or, for a sequential pass, in the one around
  it. `compositeIterationFor` published only `loopCounter`; it adds the others.
- New `takeIteration`, which `completeScope` uses too. A Terminate End Event
  (`terminateScope`) and the completion condition of an Ad-Hoc Sub-Process (`routeAdHoc`)
  end the scope without `completeScope`, so the result, the item of the output collection
  and the position of the pass were lost. Both paths take them before the scope is closed.
  An output that isn't there is a gap, also if the condition was met when nothing else ran:
  the iteration ended by `completeScope` then, and the missing item ended the instance.
- New `endScopeEarly` for both paths. The host of a restored scope may not have attached to
  it yet. Everything in the scope ends then, and the attach ends the scope itself
  (`endPending`); before, the host opened the scope anew and the pass ran twice.
- New `drainRestoredScopes` in place of `completeRestoredAdHoc`. A record can show an open
  scope with nothing in it: a drain or an end that waits for the attach, or a Transaction
  that has left through its parent. An instance restored from it waited forever. A
  restored scope without a track, an incident, an offer or an abort is over now, and the
  attach completes it. This also helps the records that are already in a store.
- The record of a scope has one more optional field, `ending`: the scope was ended from
  inside, so an output that it didn't reach stays a gap after a restart. The number of the
  schema stays, because a record without the field reads as before.
- `eventOwed`, before `moveOwed`: a record also waits for the end of a track that the loop
  hasn't heard of yet. A failure would be missing in it, and its scope would seem to be over.
- `confirmOwner`: a request asks the store itself whose the instance is when its save has to
  wait. It was accepted before on an instance that another engine had.
- `loopDecorator.run` doesn't test the condition again for a restored pass whose scope is
  open: the pass has begun (ADR-025 v.5.1 §2.3). The host left the loop otherwise, and
  nobody closed the scope. `dropUnattached` cancels the scopes of a host that fails before
  it has attached.
- New mark `scopeGone` of a track whose scope was canceled with it. Passes in turn open
  their scopes under one path, and the late end of a branch of the last pass was counted in
  the scope of the next one, which was closed before its work was done. `decScope`,
  `settled` and `recordLeafCompletion` leave out what such a track still reports. A late
  escalation or compensation of it is dropped with a warning in the log.
- The array gets an empty slot for every pass that is missing before the one it takes. A
  record of an earlier engine has an array without any.
- `awaitDrain`: a fanned-out iteration that has drained and is canceled at the same moment
  counts as completed. Its result is taken by then.
- An error of `take`, such as an empty key, goes into the cell, and the executor returns it
  after the drain. So it fails the activity and opens an incident, as it does for a task,
  and doesn't fail the whole instance. The pass isn't counted as completed then.

A restored activity needs nothing more: the assembly is saved with its track and restored
before the executor attaches to its scope again.

#### §3.2.3 `CHANGELOG.md`

Two entries under *Fixed*.

---

## §4 Verification

### §4.1 Regression tests

In `internal/instance/composite_result_test.go`. The body of the Sub-Process writes the item
from the number of its iteration.

| # | Test | Assertion |
|---|---|---|
| T-1 | Standard Loop with an array | slot *i* holds the result of pass *i* |
| T-2 | a map: Standard Loop, sequential and parallel Multi-Instance | one entry for each iteration; the key is made of `loopCounter` and of a value that the iteration wrote in its own scope |
| T-3 | an empty key, for the three kinds | an incident on the Sub-Process; nothing is published; the instance isn't terminated |
| T-4 | an iteration that doesn't write the item: a pass in the middle, and the last one | array: it has one slot for each pass, and that one is empty; map: no entry; the others are there |
| T-5 | iteration 0 is done, iteration 1 waits inside its open Sub-Process; the instance is saved and restored | every iteration has its value once, and the body of iteration 0 ran once |
| T-6 | a parallel Multi-Instance with an output collection and a map | both are filled |
| T-7 | a fanned-out iteration has drained when its context is canceled | it ends as completed |
| T-8 | every iteration ends by a Terminate End Event, or by the completion condition of an Ad-Hoc Sub-Process while another activity runs | the result and the output collection have the values; a pass that didn't write one is a gap, also when the condition is met and nothing else runs |
| T-9 | a record with an empty array and two completed passes | the third pass gets its slot, the first two are empty |
| T-10 | a restored pass ends by a Terminate End Event before its host has attached | the pass isn't run again, and its output is there |
| T-11 | every record that is written while a restored scope ends or drains before the attach, or a Transaction leaves through its parent | the instance restored from it completes; an output that an ended pass didn't reach is a gap |
| T-12 | the same with a running compensation, an armed Event Sub-Process and an open incident in the scope | no further handler starts, the event is disarmed, the incident is overtaken, and the scopes under it are closed |
| T-13 | a track has ended and the loop hasn't heard of it | no record is written until it has |
| T-14 | a pre-tested loop is restored in an open pass whose body has made the condition false | the pass goes on and gives its result, and there is no next one |
| T-15 | the host fails before the attach | an incident; its retry opens a new scope, and the instance completes |
| T-16 | a request when the save has to wait and another engine has the instance | it is refused with `errs.NotOwner` |

T-1 to T-3, T-5 and T-6 fail on master with an empty result.

### §4.2 The gate

`make ci` passes, judged by `.ci/last-run.json`.

---

## §5 Prevention

The tests walk the three kinds of iteration in one table, so a new kind is one more row.

---

## §6 Regressions and side effects

- A process that declared such a result gets it filled. An output collection gets the
  item of an iteration that ended early, where it had a gap. A process that has an empty key now gets
  an incident instead of an empty map.
- No public signature changes. The record gets the optional field `ending`; an engine
  without this change ignores it.
- An instance that was saved in the middle of such an activity by an engine without this
  change keeps the gaps of the iterations that had already completed.
- A retry of the incident runs the whole activity again, as it does for a task today.
  ADR-025 v.5.1 §2.14 wants it to go on with the iterations that are done; that is #339.
- Rollback: revert the commit.

---

## §7 Related

- FIX-055, FIX-056 and FIX-058: the other fixes of this branch.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Document | `8d82c83e` | this document, ADR-025 §2.6.1 and §2.12 |
| Code | `2827f266` | the capture of the result, early ends, `scopeGone`, T-1 to T-9 |
| Review 1 | `65255d48` | `endScopeEarly`, gaps when nothing else runs, late throws, T-10 |
| Review 2 | `3a0f68d4` | records of a scope that is over, `eventOwed`, T-12 and T-13 |
| Review 3 | `1bcb005c` | `drainRestoredScopes`, `ending`, `confirmOwner`, the test of an open pass, T-11 and T-14 to T-16 |

### §8.2 Where the work differs from the first draft

The draft filled the result where the scope drains. An iteration can end in other ways, and
each one showed a further defect, most of them older than this change: the ends from
inside, the late events of a canceled branch, and the records that are taken at such a
moment.

**Holding a record back was wrong.** `3a0f68d4` wrote no record while a scope waited for
its host. A host that never attaches then stopped every later record. A record of any
moment has to be readable, so the restore was made right instead (`1bcb005c`).

### §8.3 Backlog

A joining gateway keeps its arrivals in the node, which all iterations share. Steps behind
a join are left out in the later iterations, and with an inclusive join in parallel
iterations the instance can wait forever. That needs a decision in ADR-005 and changes
interfaces of `pkg/exec`, so it gets an issue of its own.

---

## §9 Open questions

None.
