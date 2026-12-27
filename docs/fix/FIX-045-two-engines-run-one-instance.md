# FIX-045 «Two engines on one store run the same instance»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/lease-ownership`.
**Issue:** #405.
**Paired doc:** none.
**Upstream:** ADR-033 v.6 §2.8, §2.10 (ownership of an instance; raised to this
version here); ADR-013 v.3 §2.6 (the state `Detached`).

**Grounded in (internal artifacts):**
- `pkg/thresher/wake.go` — `claimForWake`, `rebuildAndContinue`,
  `wakeInstanceAttempt`, `reportWakeFailure`.
- `pkg/thresher/timer_service.go` — `fireDue`, `deferHold`, `timerHold`;
  `subscription_holder.go` — `wakeFromSubscription`, `reportDropOrFailure`.
- `pkg/thresher/recovery.go` — `recoverInstances`, `claimRecord`, `recoverOne`,
  `finishOrphanedChild`; `pkg/thresher/handle.go` — `WaitCompletion`, `Cancel`.
- `internal/instance/checkpoint_capture.go` — `checkpointNow`;
  `internal/instance/loop.go` — `loop`, `exitLoop`, `stopAll`, `drop`,
  `parkOnIncidents`.
- `pkg/thresher/discovery.go` — `Forget`, `instanceTerminal` (`StageSettled`);
  `invoker.go` — `childProcess`, `lazyChild`.
- `pkg/repository/repository.go` — `Lease`, `Repository`.

**Terms.** *Held*, *lost* and *released* are used as ADR-033 v.6 §2.8 defines
them. A *hold* is a timer or a subscription that an engine keeps for a
dehydrated instance.

---

## §1 Symptoms

Each symptom was reproduced on `72768eae` by a throwaway test: two live engines
of one group over one in-memory store, each with its own clock. The process is
start → timer → `lane` → `after` → end; the third case has no timer.

### §1.1 A trigger takes the instance from a working engine

Both engines hold the timer. Engine 1 wakes the instance and is inside `lane`
when the timer of engine 2 fires. Engine 2 takes the record although the lease
of engine 1 is valid. From then on every save of engine 1 is refused
(`CheckpointDeferred`), it still reports `Completed`, and the store keeps the
instance `Active`.

### §1.2 A finished instance comes back

Engine 1 has finished the instance. The timer of engine 2 rebuilds it from the
terminal record and reports `Hydrated` and `Completed` a second time.

### §1.3 A step longer than the lease runs twice

Engine 1 is inside `lane` for longer than the lease window (30 s by default) and
writes nothing meanwhile. Engine 2 starts, sees an expired lease and recovers
the instance. Both engines run `lane`, and both run `after` as well:

```
lane1=1 after1=1 lane2=1 after2=1
```

Both report `Completed`. The first repetition is allowed (effects are
at-least-once, ADR-033 v.6 §2.3); the second is not, because the refused save
after `lane` had already told engine 1 that the instance was no longer its own.

### §1.4 `Cancel` of an instance that waits for an operator is lost

Found while the cases of a release were enumerated; one engine is enough. A
service task fails, no retry is scheduled, and the instance leaves memory with
one open incident. `Cancel` returns only when its context ends, and the instance
stays as it was:

```
cancel: state=Active err=context deadline exceeded
```

### §1.5 A called instance outlives its canceled caller

The same defect one level lower, reproduced with one engine. The called instance
waits for a timer outside memory. `Cancel` of the caller returns `Terminated`,
but the child stays `Dehydrated`, and when its timer fires it runs its steps:

```
parent=Terminated child=Dehydrated
after timer: child=Completed lane=1 after=1
```

### §1.6 `Cancel` waits for a scheduled retry

Found while §1.4 was repaired. A step fails and its retry is due in an hour.
`Cancel` and `Thresher.Shutdown` return only when their context ends, because the
loop waits for the retry of an instance that is stopping:

```
cancel: state=Terminating err=context deadline exceeded
```

### §1.7 The deadline of a released timer is lost

Found by the tests of §1.4. The last save before an instance leaves memory has no
deadline. An engine that starts after that deadline can't rebuild the instance:

```
track state=TrackDehydrated timer=<nil>
recovery failed for instance … couldn't use past time as a timer
```

ADR-033 v.6 §2.5 says that an overdue timer fires once, immediately. Before the
deadline the instance is rebuilt, but a timer with a duration starts anew. `Cancel`
fails the same way, because it rebuilds the instance.

### §1.8 A finished instance is woken by its old deadline

Found by the tests of §1.5. An instance waits for a timer outside memory, and less
than an hour before the deadline it is rebuilt for a `Cancel`. It ends
`Terminated`. At the deadline it is rebuilt again and runs to its end.

---

## §2 Root Cause Analysis

### §2.1 A wake doesn't look at the record

`claimForWake` checks only the group. It reads neither the status nor the lease,
and a lost compare-and-set makes it read the record and claim again:

```go
if err := repo.Save(ctx, rec); err != nil {
	lastErr = err

	continue // the record moved under us — re-read and re-claim
}
```

The retry exists for one case: the dehydrating loop of the same engine publishes
`Dehydrated` first and saves after it (`exitLoop`), so a wake can come between.
The same retry overrides another engine.

### §2.2 The lease is neither renewed nor released

`checkpointNow` is the only writer of the lease of a running instance. A quiet
instance writes nothing, so its lease expires under it. At dehydration it writes
a full lease again, so another engine cannot tell a waiting instance from a
running one until the window is over.

### §2.3 A refused save changes nothing

`checkpointNow` treats every failed save alike:

```go
if err := inst.Repository().Save(ctx, rec); err != nil {
	inst.reportCheckpointDeferred("save: " + err.Error())

	return
}
```

A refusal because of a new owner (`errs.ConcurrentUpdate`) and an unreachable
database both leave the instance running.

### §2.4 The end is announced before it is saved

`exitLoop` calls `settleFinalState` and `markSettled` and only then writes the
terminal checkpoint, so the host learns of a completion that the store may
refuse.

### §2.5 A claim is not given back

`recoverOne` and `rebuildAndContinue` claim first and look for the pinned
process version later. If the rebuild fails, the record names an owner that runs
nothing.

### §2.6 A cancel is sent to an instance without a loop

`InstanceHandle.Cancel` sends the request through a rebuild only if the state is
`Dehydrated`. An instance that `parkOnIncidents` let go has no loop either, but
its state stays `Active`, so the request cancels a context that nobody reads.
`childProcess.Terminate` and `lazyChild.Terminate` in `pkg/thresher/invoker.go`
call `Instance.Cancel` whatever the state is.

The loop also counts the scheduled retries as work left, and doesn't ask whether
the instance is stopping (§1.6). `rebuildForOp` and `wakeInstanceAttempt` don't
look, once they have the latch, whether the wake that held it before has brought
the instance back: a second rebuild runs a second loop. Nor do they look whether
that wake has run the instance to its end: then a `Cancel` rebuilds it from its
final record and stores `Terminated` over `Completed`. An incident operation on a
finished instance does the same without any race.

### §2.7 The record and the holds of a released wait

- `trackRecord` in `internal/instance/checkpoint_capture.go` writes the deadline
  only for a track in `TrackWaitForEvent`. At the last save the state is already
  `TrackDehydrated` (§1.7).
- `releaseHolds` in `internal/instance/track.go` withdraws the holds only if
  `held` is set, and that means "the whole wait is held". A deadline that has come
  near is waited for in memory, so a rebuilt track is not `held`, and the hold of
  its earlier life stays (§1.8). The same is true for a gateway that has a near
  timer and a message: the subscription for the message outlives the instance.
- A rebuilt timer has its deadline from the record, but `checkNodeType` computes the
  plan again and overwrites it. A date gives the same deadline, a duration a new one
  (§1.7).
- `ReleaseWaits` withdraws all holds of a track. When a step fails, the boundaries
  stay armed over its incident (ADR-036 v.2 §2.4), but their holds go with the
  track's own.

### §2.8 Why it was not caught

`git grep` over `*_test.go` finds tests with two engines in
`boundary_recovery_test.go`, `call_recovery_test.go`, `dehydration_test.go`,
`restart_recovery_test.go` and others. In all of them the first engine is
stopped or cut off from the store before the second one acts. No test has two
engines that both work and both reach the store.

---

## §3 Solution

The rules are those of ADR-033 v.6 §2.8. This section says where they live.

### §3.1 Alternatives considered

The alternatives to the rules are in ADR-033 v.6 §4 (G to J). For the
implementation:

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. A renewal goroutine of the engine that walks over all instances | one timer | touches the record version, which belongs to the loop of the instance: two writers, and the renewal would refuse the loop's own save | ❌ rejected |
| B. A renewal in the loop of the instance | the loop stays the only writer | one timer per instance in memory | ✅ chosen |
| C. A method `Renew` in the `Repository` port | writes the lease only, not the payload | every store has to change, including those of the users | ❌ rejected — `Load` and `Save` are enough: one read and one write per third of the window |
| D. Keep the last payload in memory for the renewal | no read | the state of every quiet instance is in memory twice | ❌ rejected |
| E. Keep the retry of a lost compare-and-set and add a check of the owner | smaller change | the wake still races with the own last save and may read the state before it | ❌ rejected — the wake waits for the end of the loop (`Instance.Done`) |

### §3.2 Contracts

**`pkg/errs`:** the class `NotOwner = "NOT_OWNER"` — another engine holds the
instance or has finished it. The error carries the instance id and, if there is
one, the owner.

**`pkg/thresher`:**
- `StateDetached InstanceState = "Detached"`.
- `WaitCompletion` returns `StateDetached` and an `errs.NotOwner` error for a
  lost instance. For an instance that has left memory it reads the record once
  in a lease window:

  | The record | Result |
  |---|---|
  | finished or gone | the instance becomes lost here: its holds are released, and the result is that of a lost one |
  | another engine holds it by a valid lease | the error, with the state the instance has here; the state and the holds stay |
  | anything else, or it cannot be read | goes on waiting |
- `Cancel`, the incident operations and the task actions return the same error
  for a lost instance and when the claim is refused.
- `Cancel` reaches an instance that waits for an operator the way it reaches a
  dehydrated one: through a rebuild. An engine without a repository has nothing
  to rebuild from and returns the error of the incident operations
  (`errs.OperationFailed`).
- `Terminate` of a called instance does the same. It is called from the loop of
  the caller, so it doesn't wait: the rebuild runs in a goroutine of the engine,
  and a failure is logged and reported as the fact `Failed` of the child.
  Recovery or the next trigger then finishes the cascade (ADR-033 v.6 §2.10).
- `Forget` accepts a lost instance, and `StageSettled` lists it: nothing of it
  runs here.

**`pkg/observability`:** the phase `Detached` of `KindInstanceState`, with the
details `engine_id` (this one) and `owner_engine_id` (the present one, empty if none).
The facts `Recovered` and `Hydrated` get `prev_owner_engine_id` if the claim took an
expired lease of another engine.

### §3.3 Changes by file

#### §3.3.1 `internal/instance/ownership.go` — new file

- **Renewal.** The loop has one more channel, armed for a third of the window
  after the last attempt to write the lease, through the engine's clock. When it
  fires, the loop loads the record and saves it with a new expiry, the payload
  unchanged. The loop itself does it, so it stays the only writer. An instance
  without checkpointing has no such channel. One whose first save never
  succeeded has no record: it writes a checkpoint instead.
- **Classification of a refused save.** One function serves the checkpoint, the
  renewal and the release. It loads the record and answers *lost*, *finished
  here*, *take this version and save again*, or *undecided* by the table of
  ADR-033 v.6 §2.8. It saves again once; a second refusal is undecided until the
  next save.
- **Loss.** `detach` ends the loop of a lost instance. It differs from `stopAll`
  and `drop` in what it leaves alone:

  | | `stopAll` and `drop` | `detach` |
  |---|---|---|
  | contexts of the tracks, parked goroutines | canceled, woken | the same |
  | holds, event handlers of the scopes | released | the same |
  | human tasks | withdrawn from the distributor | left there |
  | called instances | terminated | left running; each finds out by its own save |
  | state | `Terminating`, then `Terminated` | `Detached` |
  | ledgers, error handling, compensation | discarded or run | nothing |
  | last checkpoint | written | not written |
  | the channel of completion (`settled`) | closed | not closed; the instance has a channel of its own for the loss |

  The channel of completion stays open for two reasons: the watcher of a Call
  Activity waits on it and would resume the caller as after a normal end, and
  the engine may claim the same instance again later, with the same channel. The
  caller of a lost child needs no signal. A child is claimed elsewhere only
  together with its caller, so the next save or renewal of the caller decides
  about the caller itself.

#### §3.3.2 `internal/instance/checkpoint_capture.go`, `loop.go`

- A save that is refused goes to the classification; any other error is reported
  as `CheckpointDeferred`, as now.
- The checkpoint of a dehydration and of `parkOnIncidents` writes an empty owner
  and the same incarnation. (`Suspend` is not implemented yet, so the third way
  out of memory has no code.) A restored instance that has nothing but incidents
  for an operator leaves in `loopPreflight`: it saves the record that it was
  restored from with an empty owner. If a `Cancel` came with the rebuild, it
  goes through `exitLoop` instead and ends `Terminated`.
- `exitLoop` writes the terminal checkpoint first and then settles the state,
  reports it and closes `settled`. If the save says *lost*, the instance is
  detached instead; *finished here* counts as a save that arrived. The status to
  be written is passed to the capture, because the state of the instance does
  not have it yet.
- `loopPreflight` ends a restored instance without tracks the same way; today it
  sets `Completed` and leaves without a checkpoint and without closing
  `settled`.
- A restored instance that can't take over what its record holds (`adoptRestored`,
  `spawnInitial`) becomes `Detached` with the cause, instead of `Terminated`, and
  its lease is given back when the last step that has begun has ended. Today it
  ends for this engine, and its record stays leased and not finished. A `Cancel`
  or an incident operation that came with the rebuild gets the cause as its
  answer; today it waits until its context ends.
- The completion of a human task saves the instance first: the task leaves the
  distributor with it, and the task of a lost instance belongs to the new owner.
  If this save, or the one after an incident operation or an activation in an
  ad-hoc sub-process, finds the loss, the caller gets `errs.NotOwner`.

#### §3.3.3 `pkg/thresher/claim.go` — new file

`claimForWake` and `claimRecord` become one function that decides by the table
of claims of ADR-033 v.6 §2.8. Its input is the instance id and, for a trigger,
the wait that fired. Its answer is one of: *claimed* with the record, *held
elsewhere* with the owner, *finished*, *wait gone*. The last three are errors of
one type, `refusal`. An engine without a repository has no record to decide by, so
it refuses with an ordinary error and loses nothing. Before it claims, it decodes
the checkpoint and checks the registered version. A record that
changes in between is read again, in three attempts at most (`claimAttempts`); after
that the answer is an error.

- **The wait in the record.** The hold's track must be in the document, and the
  node at which it stands, or a boundary event that guards this node, must have
  the definition of the hold. If the record has a deadline for this wait, it
  must equal the one the hold was armed with. `timerHold` gets a field for it,
  because `deferHold` overwrites `deadline` with the time of the next attempt.
  `WaitRecorded` in `internal/instance/recorded_wait.go` makes the comparison.
- **A record that is behind.** If the wait isn't in the record, but the record has
  the incarnation of the instance that this engine ran, the last save has failed. The
  instance is rebuilt without the trigger and arms its waits by the record. A claim
  that is given back leaves its number with the instance in memory, so the next
  attempt still sees that nobody else has had the record.
- **The caller.** If the document names a caller, the lease of the caller's
  record is read. For a trigger, an unfinished caller whose record doesn't name
  this engine as the owner gives *held elsewhere*, whether its lease is valid or
  not. Recovery claims a child through its caller, as now. A finished caller
  makes `endOrphan` end the child, and the answer is *finished*; a
  caller that is gone is an error. Both are what recovery does now. `Cancel` alone
  claims the child of a finished caller, because it ends the child itself.
- **Recovery** doesn't claim a valid lease of its own engine id either. The
  listing doesn't return such an instance, but `recoverTree` can meet one as
  a child. It belongs to the previous run of the engine, and the second listing
  finds it.
- **The incarnation** in the record is raised by one with every claim.
- **Giving back.** If the rebuild fails after the claim, the lease is saved with
  an empty owner. A failure to do so is logged, and the lease expires.
- **A call tree** (`callTree` in the new file `pkg/thresher/revive.go`) is claimed
  whole and restored whole before any instance of it runs; then the children start
  first, as now. If a part fails, nothing has run yet: `Instance.Discard` withdraws
  what the restored instances have subscribed to, and all the claims are given back.
  A wake, an operation and a recovery all go this way. A called instance that the
  engine has already isn't claimed, but if another engine holds its record by a valid
  lease, the tree isn't rebuilt.
- **A caller that can't take its call over** finds that out only when it runs. It
  leaves this engine then (`giveUp`), and the engine option `WithChildRelease` makes
  its called instances leave as well. One that has left memory has no loop to be told:
  the engine takes its latch, releases its holds and gives its lease back.

#### §3.3.4 `pkg/thresher/wake.go`, `timer_service.go`, `subscription_holder.go`, `handle.go`, `invoker.go`

- Before the claim, a wake waits until the loop of the instance has ended, or
  the engine stops. It gets there only if this engine has the instance and it is
  dehydrated, so all that is left of the loop is its last save.
- The answers of a claim lead to:

  | Answer | Timer | Message or signal |
  |---|---|---|
  | claimed | the hold that fired is released, as now | the same |
  | finished | all holds of the instance are released; it becomes `Detached` | the same |
  | wait gone | this hold is released | the same |
  | held elsewhere | the hold is deferred by `WithWakeRetryBackoff`; logged at Debug, because it is tried again | the hold stays; the trigger is dropped and logged at Warn with the owner |
  | an error | the hold is deferred; the fact `Failed`, as now | the hold stays; the fact `Failed`, as now |

  The callback of the timer service returns whether the hold is done with, instead
  of whether the instance was woken.

- An instance is registered between `Instance.Bind`, which gives it its context, and
  `Instance.Start`. Before, it was registered after it had started, so a trigger that
  came in between didn't find it.
- `childProcess` in `invoker.go` keeps the handle of a called instance and not the
  instance itself: a child that leaves memory comes back as another object, and the
  caller read the outcome and the outputs of the old one.
- A rebuilt instance keeps the time at which its process began. `Run` overwrote the
  restored time, so the record and `STARTED_AT` named the last rebuild.

- `rebuildForOp` serves the cancel of §1.4 and §1.5: `Cancel` and `Terminate` go
  there when the loop of the instance has ended without a final state and the
  instance is not `Detached`. `Terminate` does it on a goroutine of the engine,
  because the loop of the caller must not wait for the store; if it fails, the
  fact `Failed` names the child and its caller. If another engine has the child, that
  is no failure, and it is logged at Debug.
- A request of the host that waits for the latch waits no longer than its context
  allows. A caller that comes back to an engine that has lost the called instance reads
  its end from the record.
- Whoever gets the latch checks that the loop has ended before it rebuilds. If it
  has not, another request has brought the instance back, and this one is delivered
  to the live instance. If the instance has finished, `Cancel` returns its final
  state, an incident operation is refused with `errs.InvalidState`, and a trigger is
  dropped and logged at Debug.
- `internal/instance`: a stopping instance doesn't wait for retries; the last save
  writes the deadline of a released wait; a track remembers apart from `held` that
  the engine has holds of it, and a rebuilt track assumes so. A restored wait keeps
  its recorded plan until the track leaves the node. The boundaries that were held
  are held again after an incident.

#### §3.3.5 `pkg/thresher/recovery.go`

- A second listing runs one lease window after the first, in the context of the
  engine. Both skip the instances that this engine has (but see §3.3.6) and that are not
  detached. A detached one that is claimed again keeps its handle, as after a
  dehydration; a call of `WaitCompletion` that has already returned the error is
  not repeated.
- `finishOrphanedChild` leaves a child whose caller another engine holds without
  the fact `Failed`; it logs at Debug. The terminal record that it writes for a
  child of a finished caller is a claim: it raises the incarnation and names
  this engine, or the engine that ran the child would take the end for its own.
  What the child has called ends with it, whatever the order of the listing.

#### §3.3.6 What the review of the branch added

- **A renewal writes the checkpoint that the store has missed.** An instance that only
  waits has no other occasion to save it (`renewLease`).
- **An outdated copy doesn't keep an instance away.** This engine has it out of memory,
  and another one has claimed it since: the second listing and a caller that comes back
  claim it like one that this engine doesn't have (`recoverListed`, `checkHeldChild`).
- **A correlation key stays with its conversation.** A start with the key joins an
  instance that goes on elsewhere, and asks the store whether it does (`freeEndedKey`).
  If the engine that took it over has crashed, the start brings it back.
- **A lost instance isn't claimed while its last step still runs here** (`claimInstance`),
  or the engine would have two of it. A later request, or another
  engine, finds it.
- **A discarded instance withdraws its messages as well.** The instance is subscribed to
  them, and not the track (`Discard`).
- **A record of an earlier engine keeps the task of its running pass** in a sequential
  Multi-Instance (`restoreIteration`).
- `pkg/tasks/taskstest`: a case for a job that is enqueued again.

#### §3.3.7 Documents

- `docs/guides/operating/persistence.md`: effects are at-least-once; sharing one
  store; the end of *Dehydration*.
- `docs/guides/operating/instance-lifecycle.md`: the state `Detached` and what a
  host does with it.
- `docs/guides/extending/repository.md`: who writes the lease and when.
- `docs/guides/reference/engine-options.md`: `WithLeaseTTL`,
  `WithWakeRetryBackoff`.
- `pkg/repository/repositorytest`: a case for a lease that is renewed and released, so
  that every store is checked.
- `examples/restart-recovery`: the crash was shown by leaving a working engine alone,
  which renews its lease now, so the example cuts it off from the store. Its engines get
  one group: each was a group of its own, so the second one never recovered anything.
- ADR-022 v.6 §2.5: the keys `engine_id` and `owner_engine_id`.
- `CHANGELOG.md`: Added, Changed (the order of the last save and the report),
  Fixed.
- The comments of the code that refers to ADR-033 §2.8 and §2.10, as listed by
  `make ref-check`.

---

## §4 Verification

T-1 to T-19 run engines of one group over one store, working and with access to it,
unless a row says otherwise. T-20 to T-29 are about one engine. The test sets the clocks.

### §4.1 Regression tests

| # | Case | Assertion |
|---|---|---|
| T-1 | §1.1 | engine 2 claims nothing; engine 1 finishes; the record is `Completed`; `lane` and `after` ran once |
| T-2 | T-1, engine 1 is cut off from the store right after its claim and its lease expires | the deferred timer of engine 2 wakes the instance and finishes it |
| T-3 | §1.2 | nothing is rebuilt; engine 2 has no holds of the instance; its state there is `Detached` |
| T-4 | §1.3 with a step of four windows | engine 2 recovers nothing; the step ran once |
| T-5 | §1.3 with engine 1 cut off during the step and connected again after engine 2 recovered it | no step begins on engine 1 after its save has found the loss (steps don't wait for a save, so some may begin before); engine 1 is `Detached`; `WaitCompletion` there returns `errs.NotOwner` with the owner |
| T-6 | T-5 at the last step of the process | engine 1 never reports `Completed` |
| T-7 | the store fails and comes back, nobody claims | the instance goes on and saves again |
| T-8 | a save arrives and its answer is lost: in the middle, and the last one | the next save takes the version; the end is reported; the instance is not lost |
| T-9 | loss with a parked human task and a called instance | the task is not withdrawn, the child is not terminated, the caller is not resumed |
| T-10 | loss of an instance with compensation and an Error boundary | neither runs |
| T-11 | dehydration; waiting with open incidents | the record has no owner and keeps the incarnation |
| T-12 | the table of claims, a row per case, for a timer, a boundary timer, a message, a signal, a task action, an incident operation and `Cancel` | the outcome of the row; the hold is kept or released as it says |
| T-13 | a claim for a child whose caller engine 1 owns, by a valid and by an expired lease | refused; no fact `Failed` at a start of engine 2 |
| T-14 | the pinned version is not registered; the rebuild fails; the same for the second child of a call tree | no claim; the lease is given back; of a call tree, nothing runs and nothing is claimed |
| T-15 | an engine restarts under its id at once after a crash | the second listing recovers the instance, once |
| T-16 | a wake between the state `Dehydrated` and the last save (the store holds the save) | one claim, and the saved state is the dehydrated one |
| T-17 | `WaitCompletion` on engine 1 for a dehydrated instance that engine 2 woke, and that engine 2 finished | the error within one window; the state and the holds as §3.2 says |
| T-18 | `Forget` and `StageSettled` with a lost instance | accepted; listed |
| T-19 | renewal and release with PostgreSQL and SQLite | the lease in the store as in memory |
| T-20 | §1.4, one engine | `Cancel` returns `Terminated`, and the record is terminal; without a repository it returns an error |
| T-21 | §1.5, one engine; the same after a restart | the child ends `Terminated`, its record is terminal, no step of it runs |
| T-22 | the timer of a child whose caller's record is finished (the cancel didn't reach it) | the child's record becomes `Terminated`; no step runs |
| T-23 | §1.6: `Cancel` and `Shutdown` with a retry due in an hour | the end at once; no retry runs |
| T-24 | a cancel, an incident operation and a timer that wait for the latch while another request brings the instance back | the request is done; the incarnation shows no needless rebuild |
| T-25 | §1.7 with a date and with a duration: an engine starts after the deadline; a second timer follows | the first fires at once, the second at its own time |
| T-26 | §1.8; a gateway with a near timer and a message, and the timer wins | nothing wakes the instance; no subscription is left |
| T-27 | a cancel and an incident operation that wait for a wake, and that wake finishes the instance | the final record stands; `Cancel` returns `Completed`, the operation is refused |
| T-28 | a restored step with a signal boundary fails | the engine holds the subscription, and the signal wakes the instance |
| T-29 | the store fails to take a checkpoint of an instance that only waits | the next renewal writes it; if that fails too, the lease is renewed alone |
| T-30 | another engine has claimed an instance that is out of memory here, and has left it; the same for a called instance | the listing, or the recovery of the caller, claims it again |
| T-31 | a start with the key of an instance that has gone on elsewhere, and of one that has ended there, and of one that a crashed engine has left | it joins; it starts a new instance; it joins, and the instance comes back |
| T-32 | the last step of a lost instance goes on here after the lease has run out | nothing claims the instance here |

T-1, T-3 to T-6 and T-20 to T-28 fail before the change. The tests of
`claimForWake` in `wake_internal_test.go` and
`TestRecoveryAffinityUnclaimableChild` are changed only where they assert the
old rule.

### §4.2 The race detector

The tests of `internal/instance` and `pkg/thresher` run 15 times with `-race`
before the audit.

### §4.3 The gate

`make ci` with PostgreSQL; `make lock-sweep`, because the claim and the renewal
call the store.

---

## §5 Prevention

- The tests of §4.1 share helpers (`waitEngine`, `claimCases`, `storeLink`) that start
  working engines over one store and cut one off, so that the next change of a wait or of a state can be tried there.

## §6 Regressions and side effects

### §6.1 What may rely on the old behaviour

- **A host that reads the lease of a waiting instance** finds no owner. In the
  repository: `examples/restart-recovery` and the tests that wait for
  `Lease.Owner`; those that look at a dehydrated instance are changed.
- **The number of writes grows**: one read and one write per instance in memory
  and third of the window. `WithLeaseTTL` controls it.
- **`WaitCompletion` returns after the last save**, so a slow store delays it.
  When it returns a final state, the record is terminal, which it was not
  before, unless the store failed.
- **`WaitCompletion` can return an error while the instance is alive** on
  another engine. A host with one engine per group never sees it.
- **A new engine that starts takes every waiting instance of the group at once**
  and holds its waits too, where it did so after the end of the lease. The claim
  decides who wakes.

### §6.2 Rollback

Revert the commits. The format of the record and the port do not change, and an
older engine reads an empty owner as an expired lease (`Lease.Expired`, and the
listing of every store). Engines of both versions in
one group are safe only as far as the older one is.

## §7 Related

- ADR-033 v.6 §2.8, §2.10, §4, §5; ADR-007 v.2.2 §2.4 (the holders).
- #406 — an instance that is never released from memory; its lease is renewed
  as long as the engine runs.

## §8 Implementation summary

### §8.1 Stages by commit (branch `fix/lease-ownership`)

| Commit | Scope |
|---|---|
| `3153fa85` | the documents, before the code |
| `bde04a06` | milestone 1: §1.4 to §1.8, an instance outside memory is reached |
| `4c38e9f3`, `de0f41e0`, `f556b8ac` | FIX-047 |
| `3f1178b0` | FIX-046 |
| `f176699f` | milestone 2: a refused save, the loss, the state `Detached` |
| `57b838e7` | milestone 3: the claim by the record, whole call trees |
| `c1bf32cb` | milestone 4: renewal, release, the second listing, `WaitCompletion` |
| `87d8d406` | the end-to-end tests of PostgreSQL |
| `061c1af8` | what the audit of the code against the documents found |
| `bb4d8a59`, `fbbc4f5c`, `57742f35` | what the review of the branch found: §3.3.6 |

### §8.2 Empirical findings against the draft

- **A call tree is claimed and restored whole.** The draft claimed the caller and then
  its calls one by one, so a failure in the middle left a part of the tree running.
- **A given-back claim counts as this engine's own.** Without that, the next attempt took
  the number for that of another engine and gave a wait up that nobody else had.
- **An engine can hold a called instance that another one runs** and not know it yet, so
  its record is read as well before its caller comes back.
- **Steps don't wait for a save.** After a cut the old engine may begin further steps
  until a save or a renewal finds the loss. The draft of T-5 promised less.
- **A wake latch can outlive the engine that took it.** A request that waited over a
  restart of the engine took the latch for its own.
- **Tests and an example that showed a crash by leaving an engine alone** proved the
  absence of the renewal. They cut the engine off from the store now.
  `examples/restart-recovery` proved nothing before: its engines were in two groups.
- **A copy that is out of date blocks an instance.** The rule that an engine skips what it
  already has met an instance that another engine had moved on: nothing here could wake it,
  and its caller would have waited for ever. The review of the branch found it.
- **Two defects next to the change** are fixed here: a rebuilt instance got a new start
  time, and an instance was registered after it had started.

### §8.3 Backlog

None in this document. ADR-033 v.6 §5 names the search for orphans while an engine runs.

## §9 Open questions

None.
