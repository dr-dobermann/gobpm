# FIX-089 «A crash repeats the steps that are over»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/joins-per-scope` (issue #450).
**Paired doc:** FIX-060, which decides what a record says of a join.
**Upstream:** ADR-033 v.9 §2.2, §2.3.

**Grounded in (internal artifacts):**
- `internal/instance/checkpoint_capture.go`: `checkpointTransitions`, `maybeCheckpoint`,
  `eventOwed`; `event.go`: `evMoved`.

---

## §1 Symptoms

Three tasks follow one another, and the engine crashes in the third. After the restart all
three run again. The record was written once, when the instance was created, because no token
of this process waits for anything.

The same holds for a Standard Loop over a task: a crash in its hundredth pass repeats all of
them. A Multi-Instance over a task is saved after every iteration.

ADR-033 v.8 §2.2 names "a node reaching `Completed`" as a moment of a save, and the guide
*Persistence & recovery* promises it to the user.

---

## §2 Root cause analysis

`checkpointTransitions` lists the events after which the loop saves: the end of a track, the
four kinds of waiting and an incident. A token that has left a node reports `evMoved`, and this
event isn't in the table. A save comes only from something else: the scope of a Sub-Process
opens, a fork's branch ends, an iteration of a Multi-Instance is over, a task is claimed. A
sequence of tasks has none of these.

A pass of a Standard Loop over a task (`loopDecorator.run` in `std_loop.go`) doesn't move the
token and opens no scope, so the loop of the instance hears nothing of it. The record has
the number of the pass and the results so far (`TrackRecord.Pass`, `TrackRecord.Results`), and a
restore goes on from them; only nobody asked for the save.

No test looked at a record between two steps. The tests of the restart let an instance wait
for a timer, a message, a task or a condition, and a wait saves.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. Save after every completed node | a crash repeats only the steps since the last save | one save more for each node | chosen |
| B. Change the ADR to what the engine does | no work for the store | a paid service is called again after a crash, and the host can't tell which | rejected by the owner |
| C. Save the progress in batches | fewer saves | as B, for the steps since the last batch | rejected (ADR-033 v.9 §4, N) |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/checkpoint_capture.go`

`evMoved` joins `checkpointTransitions`. The rules that keep a record whole apply to it as to
every other event: no save between a move and its fork, and none while the loop is owed an event
that must not be missing (`eventOwed`).

A token doesn't wait for this save, except where it opens a Sub-Process. The next step may begin while the store answers, so a crash
at that moment repeats the step before it too (ADR-033 v.9 §2.3).

#### §3.2.2 `internal/instance/std_loop.go` and `scope_decorator.go`

Before every pass but the first, a loop over a task asks the loop of the instance for a save
(`savePosition`, the operation `scopeSave`). The number of the pass is set and its data bound
by then, so the record says which pass is the next. A loop over a Sub-Process doesn't ask: it is
saved when the scope of a pass opens or drains.

#### §3.2.3 A record is taken between steps: `checkpoint_capture.go`, `track.go`, `scope_decorator.go`

A token works on while the loop reads the parts of a record. The data was read first and the
tokens last, so a token could commit a step and move on in between: the record then showed the step
as over, without its data, and a restore lost them. Saves were rare before §3.2.1, and in a
process with one token they came when it stood still. With a save after every node this happened
in processes without any branch.

- Before a step writes its data, its track sets a mark (`beginCommit`, `track.ahead`). An output
  association writes into a Data Object before the frame is committed, so the mark comes before it. The mark goes
  when the record can show the step as over: with the move (`advance`), with the number of the
  next pass (`setLoopCounter`), or when the loop has counted the iteration (`scopeIterPost`).
- The loop holds `Instance.cut` while it reads a record, and `beginCommit` waits for it. It is held for the
  reading only, not for the answer of the store.
- If a mark is set when the loop wants to read (`dataAhead`), the save is put off. Every such step
  reports its end to the loop, and the save follows the report.

| Alternative | Decision |
|---|---|
| Read the tokens before the data | rejected: the data could then be newer than the position. A step ran on its own result, and a loop whose condition reads the data lost its last pass |
| The token waits for the save | rejected: every step would wait for the store |
| Put the save off whenever a token has moved during the reading | rejected: in a trial it dropped about half of the saves, and it does nothing for the passes of a loop |

---

## §4 Verification

| # | Test | What it proves |
|---|---|---|
| T-1 | `TestACompletedStepDoesNotRunAgainAfterACrash` in `pkg/thresher/step_record_test.go`, in the process and in a Sub-Process | a crash in the third step: the first two run once in all, the third twice |
| T-2 | `TestACompletedPassDoesNotRunAgainAfterACrash`, the same file, a Standard Loop and a sequential Multi-Instance | a crash in the third pass of four: only the third runs twice |
| T-3 | `TestARecordHoldsTheDataOfItsSteps`, the same file: tasks in a row, a Standard Loop, a sequential and a parallel Multi-Instance | every record of a run has the data of exactly the steps that it shows as over |
| T-4 | `TestAStepIsMarkedBeforeItWritesItsOutputs` in `internal/instance/executenode_test.go` | the mark is set before the outputs are written, so a Data Object isn't ahead of the position either |

`TestAStoreThatFailsOnceTakesNothingAway` breaks every save of a run once. How many saves a
run has isn't fixed any more: two become one if the loop still waits for the event of a track.
The test asks for the report of a failed save only if the run got as far as that save.

Without §3.2.1 T-1 fails: no record ever shows the token at the third step. Without §3.2.2
T-2 fails for the Standard Loop and passes for the Multi-Instance. Without
the lock of §3.2.3 T-3 failed in 6 of 6 runs for the tasks and for the loop, and without the check of the
mark in 6 of 6 for the parallel Multi-Instance.

---

## §5 Prevention

The guide and the ADR named this moment, and the table in the code didn't. ADR-033 v.9 §2.2 now has
the moments of a save as a list. Most of them are events of the table; the opening of a scope,
the iterations, the passes and the changes of an incident are saved where they are handled.

---

## §6 Regressions and side effects

- The store gets more saves: up to one for each node that a token leaves and one for each pass of a
  loop. Two may become one while the loop still waits for the event of a track. The loop of the instance
  waits for each of them. A step waits to write its data while a record is read. A host whose store is slow sees this as a longer run of its
  instances.
- Rollback: revert the commit. The records stay readable.

---

## §7 Related

- ADR-033 v.9 §2.3: effects are repeated at least once. A step that is running at the crash
  still runs again.

---

## §8 Implementation summary

§3.2.3 was added after a review of the code: the first draft had only the two new saves. A second
review refused its first form, which only changed the order of reading. A third one found that a
Data Object was written before the mark (T-4).

### §8.3 Backlog

None.

---

## §9 Open questions

None.
