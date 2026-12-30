# FIX-096 «Iterated activities read each other's values, and a repeated call starts too many instances»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-waits` (issue #336 and the review of ADR-025).
**Paired doc:** FIX-063 and FIX-064 (the waits of iterations).
**Upstream:** ADR-025 v.5.1 §2.2, §2.4, §2.6, §2.7, §2.9.2, §2.13; ADR-023 v.6 §2.7; ADR-033 v.9 §2.1, §2.10.

**Grounded in (internal artifacts):**
- `internal/instance`: `std_loop.go` (`bindPassData`), `mi.go` (`bindIteration`, `bindMICounters`,
  `captureOutput`), `scope_exec.go`, `track.go` (`checkActivityWaitKind`, `parkCallActivity`), `calls.go`,
  `tasks.go` (`recordBornWaiter`), `checkpoint/document.go`.

---

## §1 Symptoms

- **§1.1** Two iterated activities run on parallel branches. Each reads the `loopCounter`, the `ITERATION_*` values, the
  counts and the item of the other. After the activity the values are still there. It concerns a Standard Loop and a
  sequential Multi-Instance.
- **§1.2** The iterations of a parallel Multi-Instance don't find `numberOfInstances` until the first of them has
  completed.
- **§1.3** `RUNTIME/ITERATIONS` has no entry for a Standard Loop, and none for a Multi-Instance before its first
  completion.
- **§1.4** A Call Activity that repeats three times starts four instances. A parallel one goes on without waiting for
  the instances it has called, and their outputs are lost (#336).
- **§1.5** A sequential iteration that gives no output gets the value of the one before, or fails. ADR-025 §2.6 wants an
  empty slot. After an early end the output collection of a sequential activity is shorter than its input.
- **§1.6** A negative cardinality runs no iteration and reports nothing.

§1.1 and §1.4 were measured with test processes, the others read in the code.

---

## §2 Root cause analysis

- **§1.1, §1.2** The values of a sequential iteration and the counts are written into the scope around the activity,
  which everything beside it reads and writes too. A parallel iteration has its values in its own frame, but not the
  counts, and these are written at a completion only.
- **§1.3** The register is written where an iteration of a Multi-Instance completes, and nowhere else.
- **§1.4** `checkActivityWaitKind` doesn't ask whether a node with a called process iterates. So the arrival of the token
  makes one call, and each iteration one more. The end of a called instance is sent to the track, and
  a parallel iteration doesn't read there.
- **§1.5** `captureOutput` reads the item from the enclosing scope after the commit, where the value of the pass before
  still lies.
- **§1.6** `for i < n` with a negative `n` is an empty loop.
- **Not caught:** every test ran one iterated activity alone. The refusal of an iterated Call Activity was planned in
  #336 and never written.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Decision |
|---|---|
| A. Every value of an iteration is bound to its frame or to its child scope; the counts are bound in the evaluation that needs them | chosen: ADR-025 §2.9.2 |
| B. A scope for the iterated activity that holds the values | rejected: ADR-025 §2.2a |
| C. Refuse an iterated Call Activity at registration | rejected: the standard allows it, and the parts it needs exist |
| D. A scope executor for the calls | rejected: the scope would be empty (ADR-025 §4) |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/std_loop.go`, `mi.go`, `scope_exec.go`, `mi_behavior.go`

- Nothing is written into the scope around the activity except the results of ADR-025 §2.6.1. A leaf gets its values
  in the frame, a composite in its child scope, in all shapes, and after a restore too.
- An iteration gets the counts as they are at its start. The conditions of ADR-025 §2.9.2 get the present ones in
  the frame of the evaluation.
- The register of `RUNTIME/ITERATIONS` is written at the activation, at every completion and when the remaining
  iterations are cancelled, for a Standard Loop too.
- The result is taken from the frame of a leaf or from the child scope of a composite, and never from the scope around
  the activity. If there is none, the slot is empty.
- The output collection has a slot for each counted iteration.
- A negative cardinality is an error that names the activity and the value.

#### §3.2.2 `internal/instance/track.go`, `calls.go`, `tasks.go`

- The arrival of a token at an iterated Call Activity calls nothing. Each iteration parks like an iterated User Task
  and names its ordinal, and the loop launches the call with the inputs of this iteration.
- The end of a called instance goes to the decorator, with its ordinal. The outputs go into the frame of the iteration.
- If the activity ends early or fails, or a boundary event interrupts it, the loop terminates the called instances that still run.

#### §3.2.3 `internal/instance/checkpoint/document.go`, restore

`CallRecord` gets `Ordinal`, and the unused `IterationEntry.ChildID` goes. The schema becomes 9. A record of schema
8 is read as before. If it has a call at an iterated activity, it can't tell the iteration, and the restore fails
with an error that names the activity.

The record of a call stays until its iteration is recorded as completed. If the called instance has ended meanwhile,
the restore takes its result from its own record and doesn't call again. If the record says that the completion
condition has held, the restore terminates the called instances that are left and takes no outputs from them.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | two iterated tasks on parallel branches: Standard Loop, sequential, parallel; the same with Sub-Processes | each reads its own ordinal, identity, item and counts |
| T-2 | a task after the activity | none of the names is found; `RUNTIME/ITERATIONS` answers |
| T-3 | the first iteration of each shape; an early end | `numberOfInstances` (Multi-Instance only) and the entry of `ITERATIONS` are there; at the end it counts the cancelled ones |
| T-4 | a completion condition, a behavior condition and a conditional flow behind a Multi-Instance; a loop condition | the first three read the counts of their moment; the loop condition reads `loopCounter` and finds no counts |
| T-5 | an iteration without output, and one whose output is `null`, in every shape; an early end of a sequential activity | an empty slot at its place; as many slots as iterations |
| T-6 | a negative cardinality | an incident that names the value |
| T-7 | a restore in the middle of a sequential Sub-Process | the values of the iteration are there |
| T-8 | a Call Activity as sequential and parallel Multi-Instance with the item as input, and as Standard Loop with `loopCounter` as input and a declared array | as many instances as iterations; each output in its slot; the activity ends after the last |
| T-9 | a restart with three running calls, and one between the end of an instance and the next save | no instance is called twice; each output in its slot |
| T-10 | the completion condition holds, or an interrupting boundary event fires, while two calls run; the same with a restart right after the condition | both instances are terminated, their records say so, and their outputs are not taken |
| T-11 | a called instance fails with a BPMN error, and without one | the Error boundary event catches the first; the second is an incident of the activity (#339, see §5); in both cases the other calls are terminated |
| T-12 | two iterated Call Activities at once | the outputs don't mix |
| T-13 | a record of schema 8 with a call at an iterated activity | the restore fails and names the activity |

The examples of iteration run, and `make ci` passes, judged by `.ci/last-run.json`.

---

## §5 Prevention

One function binds the values of an iteration, for every shape. A test of iteration runs two iterated activities at
once, not one.

### Known limits

- A failed iteration ends the whole activity in an incident, and a retry begins it again. ADR-025 §2.14 wants only the
  failed one to run again (#339). For a Call Activity the
  retry calls all its instances anew.
- If the engine stops between the start of a called instance and the save of its caller, the caller doesn't know it
  after the restart and calls again. A single Call Activity has the same window. So has the end: if the engine stops after an
  interruption is recorded and before the called instance has ended, that instance stays active.
- The token doesn't show its iterations (#339), and the compensation of a Multi-Instance is #327.

---

## §6 Regressions and side effects

- **Breaking:** a node after an iterated activity no longer reads `loopCounter`, the counts or the item by their
  plain names. Of the counts it finds the total, the completed and the terminated in `RUNTIME/ITERATIONS`; the ordinal
  and the item are over.
- **Breaking:** a value that an iteration writes only into the scope around the activity is no longer its result.
- **Breaking:** the output collection of a sequential activity that ends early has empty slots at its end.
- **Breaking:** a negative cardinality is an error.
- Rollback: an engine without this change can't read a record of schema 9.

---

## §7 Related

ADR-025 is corrected in the same branch: it now says where each value lives and how a call repeats.

---

## §8 Implementation summary

To be written after the landing.

---

## §9 Open questions

None.
