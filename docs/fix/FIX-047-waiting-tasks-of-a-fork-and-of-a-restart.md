# FIX-047 «A fork into a waiting task stops the instance; a worker's job is lost at a restart»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/lease-ownership` (found while FIX-045 was implemented).
**Paired doc:** none.
**Upstream:** ADR-033 v.6 §2.3, §2.5; ADR-021 v.1 (`Job.ID` is the idempotency
key); ADR-001 v.6 (one goroutine writes the state of an instance).

**Grounded in (internal artifacts):**
- `internal/instance/track.go` — `checkActivityWaitKind`, `parkHumanTask`,
  `parkServiceTask`, `parkCallActivity`, `humanTaskIdentity`.
- `internal/instance/tasks.go` — `recordBornWaiter`; `loop.go` — `spawnForks`,
  `spawn`; `jobs.go` — `onJobWaiting`.
- `docs/guides/operating/persistence.md` — the table of what a restart does.

---

## §1 Symptoms

Each was reproduced by a throwaway test.

### §1.1 A fork straight into two human tasks hangs the instance

`start` has two outgoing flows, each into a human task. In 12 runs of 12, with a
repository and without one, the loop of the instance stops: the second task is never
announced, and `Cancel` returns only when its context ends. The stack of the loop:

```
instance.(*Instance).emit
instance.(*track).parkHumanTask
instance.newTrack
instance.(*loopState).spawnForks
instance.(*Instance).loop
```

With two external-worker tasks, one job of two is enqueued. Signal catches in the
same place work.

### §1.2 A worker's job is not enqueued again after a restart

```
jobs enqueued: before restart=1 after restart=0
```

The guide says "re-enqueued to the dispatcher", and so does the comment of `Restore`.
The instance waits for ever: the queue of the default dispatcher ends with the
engine, and a report from a queue that survives is refused, because the instance
doesn't know the job.

### §1.3 Two human tasks in a row have one id

Found by reading. The id of a task is kept in the track and never cleared, so the
next task of the same track takes it over. A repeated completion of the first task
completes the second.

### §1.4 A restart loses a branch of a fork

Found by the test of §1.2. A fork into two waiting tasks leaves a record with one
track, and nothing is written after it until something else happens. A restart from
that record goes on with one branch and completes without the other:

```
"tracks":[{"state":"TrackWaitForEvent","node_id":"fork-job-b", …}]
```

### §1.5 An iterated worker task has a job too many

Found by the check of this change. A worker task with a Standard Loop or a sequential
Multi-Instance enqueues a job when the token arrives, and another one for its first
pass. A report on the first of them completes a pass that nobody has worked on.

### §1.6 A looped task begins again after a restart

Found by the test of §1.5. The number of the pass of a looped task isn't in the
record, so a restart runs the completed passes once more.

### §1.7 An iterated human task can't be completed after its instance has left memory

Found by the second check of this change. A human task with a Standard Loop or a
sequential Multi-Instance lets the instance leave memory. After that nobody can
complete it, with one engine or with two:

```
task "3062319014155415499" not found or already completed
```

### §1.8 The declared result of an iterated activity loses its first entries

Found while §1.7 was repaired. A Multi-Instance with `WithResultMap`, or a loop with
`WithLoopResultMap` or `WithLoopResultArray`, publishes at its end what its
iterations have given. After the instance has left memory or the engine was
restarted, the result has only the entries of the later iterations.

### §1.9 A second release or restart runs completed passes again

Found by the test of §1.8. A sequential Multi-Instance or a looped Sub-Process that
is restored in its second pass, and leaves memory once more before this pass is done,
is recorded in its first pass. A person has to answer again what was answered.

### §1.10 An instance stays in memory after an action, or leaves it while it works

Found by a test of §1.9 that failed once in about two hundred runs. An instance that
came back for an action on a task stays in memory if its next wait comes before the
action has returned. After `Take` alone it stays always, and so does a parallel
Multi-Instance after an answer. The opposite happens to an iterated task that runs one
pass at a time: an event that comes just after the answer makes the instance leave
memory with no wait at all, and it never ends.

### §1.11 An action rebuilds an instance that is still saving itself

Found by the stress run of §1.10. An action that comes between the state `Dehydrated`
and the last save goes on from the record before that save.

---

## §2 Root Cause Analysis

- **§2.1** A forked track is built on the goroutine of the loop, where it must not
  send to the loop. `checkNodeType` passes `atConstruction` for that, and event
  catches, calls and compensation throws obey it. `parkHumanTask` and
  `parkServiceTask` don't get it. The comment of the second one says that a service
  task can't be reached at construction; a fork does reach it.
- **§2.2** `recordBornWaiter` registers what a track waits for from its birth, and a
  restored track is one. It knows human tasks, calls and compensation throws, but not
  jobs. The id of the job isn't in the record either.
- **§2.3** `humanTaskIdentity` mints an id only if the slot of the track is empty.
- **§2.4** `advance` in `track.go` sends three events: the move, the wait of the new
  node, and the fork. The wait is a checkpoint, and at that moment the loop doesn't
  know the other branches. ADR-033 v.6 §2.2 asks for a consistent cut between any two
  events. The fork is no checkpoint, and a branch that is born waiting sends no event
  of its own.
- **§2.5** `checkActivityWaitKind` leaves an iterated human task to its passes, and
  doesn't do so for a worker task.
- **§2.6** `loopDecorator.run` publishes the pass on the track for a composite only.
- **§2.7** Only a parallel Multi-Instance records the ids of its tasks. The action that
  brings the instance back is served before the iteration waits again, so the loop
  has to know the task from the record (`adoptRestoredTasks`).
- **§2.8** `resultAssembly` belongs to the decorator and isn't recorded. Only the
  output collection of a Multi-Instance is.
- **§2.9** The position of an iterated activity is recorded from `iterMirror`, which a
  restored loop creates anew with the first report of the activity. Until then the
  record has none. The mirror also outlives its activity: the next one on the same
  track takes it over.
- **§2.10** An action pins the instance in memory, and the loop looks whether it is
  idle only after an event. Neither the end of the pin nor the end of an iteration is
  one. The track of a parallel Multi-Instance also keeps the state of the step that it
  has run, though it waits again. A sequential pass that has got its completion stays
  in the set of the waiting ones (`capParked`), and `loopDecorator` doesn't count the
  completion as being on its way.
- **§2.11** `hydrateForTask` looks at the state of the instance, and not at the end of
  its loop as a trigger does.
- **Not caught**, because the tests of parallel branches put a gateway or an
  automatic step before the task, or drive the first branch only, and no test
  restarts an engine with a job in flight.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. Build forked tracks on their own goroutine | removes the class of the error | the loop would no longer be the only writer of positions (ADR-001 v.6) | rejected |
| B. Give `events` a buffer | one line | the same hang, later | rejected |
| C. Pass `atConstruction` to the two, and register a job at birth | the rule of the neighbours | every new wait has to follow it; a test per kind stands over it | chosen |

For the id of the job after a restart: a new one is simpler, but a worker that has
done the job could not recognise it. The recorded one is used.

### §3.2 Changes by file

- **`internal/instance/track.go`.** `parkHumanTask` and `parkServiceTask` don't send
  at construction. The id of a job is kept in the slot of the track, and the record
  carries it as it does the id of a human task. The slot is cleared when the track
  leaves the node or the pass. `evMoved` announces the fork that follows it. An
  iterated worker task isn't parked at its arrival.
- **`internal/instance/loop.go`.** Between a move and its fork the loop writes no
  record and doesn't leave memory. The save that was due is made after the fork.
  A track shows its new node before the loop hears of the move, so `movesOwed` of the
  track counts such a move from the start, and a save that finds one waits for its
  event. The same holds for a move off an activity that can be compensated: a record
  without the event lacks the completion. Other moves don't hold a save up.
  One event for both would be simpler, but then the other branches start before this
  one has armed its wait, and a signal that they throw at once is lost.
- **`internal/instance/std_loop.go`.** The pass of a looped task is recorded, and a
  restart goes on with it.
- **`internal/instance/checkpoint/document.go`.** `TrackRecord` gets two optional
  fields. `pass` is the running pass of a task whose passes follow one another: its
  number, the id of its human task and who may act on it. `results` is the declared
  result so far. `loop_counter` can't serve for the pass: a record of an earlier
  engine may have there the number of a looped Sub-Process that the token has left.
- **`internal/instance/result_assembly.go`.** The assembly is reachable from the track,
  is recorded and restored. An iteration that runs again replaces its own entry.
- **`internal/instance/iter_mirror.go`, `loop.go`.** The mirror begins with the recorded
  position, knows its activity, and is dropped when the track moves on.
- **`pkg/tasks/workerdispatcher.go`, `localdispatcher`, `internal/instance/jobs.go`.**
  A queue that has outlived the engine refuses the second copy of a job, and that
  would be an incident. `tasks.ErrDuplicateJob` is a part of the contract now, and
  the engine takes it for success.
- **`internal/instance/checkpoint_capture.go`.** A checkpoint is also written after an
  event or a request that gave birth to a waiting track.
- **`internal/instance/tasks.go`.** `recordBornWaiter` hands a job to `onJobWaiting`. The
  task of a pass is adopted from the record as those of a parallel Multi-Instance
  are. If it is completed before its iteration waits again, it isn't announced a
  second time.
- **`internal/instance/instance.go`, `loop.go`, `activity_exec.go`.** The loop has a
  channel `idle`: the last `UnpinResident` and the end of an iteration ask it to look
  again. After an iteration the track waits again if others do.
- **`internal/instance/decorator_events.go`, `std_loop.go`, `track.go`.** A completion
  ends the wait of its pass, and every iterated activity counts it until the pass has
  taken it.
- **`pkg/thresher/tasks.go`.** An action waits for the end of the loop
  (`awaitParked`).
- **Documents.** ADR-033 v.6 §2.5: a recovered job is enqueued again under its id.
  `docs/guides/operating/persistence.md`, `external-workers.md` and
  `docs/guides/extending/worker-dispatcher.md`: the same id. `CHANGELOG.md`.

---

## §4 Verification

| # | Case | Assertion |
|---|---|---|
| T-1 | a fork straight into two nodes of each waiting kind: human task, worker task, call, message, signal, timer, conditional; with a repository and without | both wait; the instance answers `Cancel` |
| T-2 | T-1 for human and worker tasks, completed | the instance completes |
| T-3 | a restart with a job in flight | the job is enqueued again under the same id; its report completes the instance |
| T-4 | two human tasks in a row | two ids; a repeated completion of the first is refused |
| T-5 | the dispatcher refuses the job of a forked track | an incident of that step, as for a job in the middle of a track |
| T-6 | §1.4: every record that a fork into two waiting nodes writes; a save between the step of a track and its event, for a fork, a compensable activity and a plain move | it has both branches or none; the save waits, and the completion is in the record; a plain move is saved at once |
| T-7 | a fork into a long step and a worker task | the job is in the record while the step runs |
| T-8 | T-3 with a queue that outlives the engine and a worker that holds the job | no incident; the report of that worker completes the instance |
| T-9 | a fork whose own branch arms a wait, successfully and not | the fork follows the arm; it comes in both cases |
| T-10 | a fork into two worker tasks with three passes each, a loop and a sequential Multi-Instance, and a restart in the second pass | one job for each pass; the interrupted pass keeps its id; three passes in all |
| T-11 | two looped tasks in a row | each runs all its passes |
| T-12 | a worker task that a host starts in an ad-hoc sub-process | its job is in the record at once |
| T-13 | a human task with three iterations: a loop, a sequential and a parallel Multi-Instance, with a declared array or map and without; the instance leaves memory between them, or another engine takes it over | three answers complete it; each task keeps its id; the result has all three |
| T-14 | two iterated activities in a row: human tasks, worker tasks, Sub-Processes; two restarts before each answer, one before the last, none | each answer is asked for once; each activity publishes its own result |
| T-15 | a recorded result that doesn't fit the activity; a result that can't be recorded; a record of an earlier engine | an error; an error; the loop begins with its first pass |
| T-16 | `Take`, again and again, and an answer that is followed by another task | the instance leaves memory after each |
| T-17 | an action during the last save | it waits; the instance isn't `Detached` and completes |

T-1 (the first two kinds), T-3, T-4, T-6 to T-8, T-10, T-13, T-14, T-16 and T-17
fail before the change. T-9
and T-11 guard this change itself. The gate is that of
FIX-045 §4.3.

---

## §5 Prevention

T-1 has a row for each waiting kind.

---

## §6 Regressions and side effects

- A job that was in flight at the restart may be done twice, if the queue has
  survived as well. ADR-021 v.1 requires a worker to use `Job.ID` as the idempotency key,
  and the id stays the same.
- A record written before the change has no id of the job: such a job gets a new one.
  It has no pass of a looped task either, so such a loop begins again.
- A value that the checkpoint can't encode in a declared result makes the save fail,
  as it does for any other data of the instance.
- Rollback: revert the commit.

---

## §7 Related

FIX-045; ADR-033 v.6 §2.3 (at least once).

---

## §8 Implementation summary

Commits `4c38e9f3`, `de0f41e0` (§1.10, §1.11) and `f556b8ac` (branch
`fix/lease-ownership`).

- The first version let the other branches start before this one had armed its wait, and
  gave an iterated worker task a job too many. The review found both.
- The order of the events was not enough for §1.4. A capture reads the position directly
  from the track, which has moved before the loop hears of it. One of fifteen runs with
  the race detector showed a record with one branch; `f556b8ac` counts such moves.
- A record written before the change keeps its `loop_counter` and is read.

---

## §9 Open questions

None.
