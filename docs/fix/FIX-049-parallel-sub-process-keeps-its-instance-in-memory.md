# FIX-049 «An instance with a parallel Sub-Process never leaves memory, and one that does may repeat or lose work»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/subprocess-tasks-release`.
**Paired doc:** FIX-050 (the same branch: results that are kept in a shared node).
**Upstream:** ADR-025 v.5.1 §2.13; ADR-007 v.2.3 §2.2, §2.4; ADR-006 v.6 §2.9.3;
ADR-020 v.4 §2.12.

**Grounded in (internal artifacts):**
- `internal/instance/activity_exec.go`: `iterDecorator.awaits`, `runParallel`,
  `awaitParallel`; `scope_exec.go`: `scopeExec.awaits`, `awaitDrain`.
- `internal/instance/loop.go`: `dehydratableParked`, `spawn`.
- `internal/instance/mi.go`: `seedStaging`; `correlation.go`: `validateAndAssociate`,
  `markIterationKeyName`, `deriveNamed`; `track.go`: `holdSubscription`.
- `pkg/thresher/subscription_holder.go`: `HoldSubscription`, `ProcessEvent`.

"To release an instance" means here: it leaves memory while it waits (ADR-007 v.2.3 §2.2,
*Dehydrated*).

---

## §1 Symptoms

Each was reproduced by a throwaway test. §1.2 to §1.5, §1.8 and §1.10 also happen on master without a
parallel Sub-Process, or after a restart. §1.6 and §1.9 appear only when §1.1 is repaired.

### §1.1 The instance is never released (#406)

A parallel Multi-Instance Sub-Process with a human task in its body, a repository, three
iterations. All three wait, and the state stays `Active`. The sequential one is released.
Nothing is lost; the instance costs its goroutines for days.

### §1.2 The body of a Sub-Process runs twice

A fork into a human task and a plain Sub-Process with one automatic step. The Sub-Process
ends while the task waits. Sometimes the instance is released just then, and after the
answer to the task the Sub-Process runs again: its step has run 2 times and not 1. All
three race series on master showed it.

### §1.3 A task stays in the inbox after its activity was cancelled

An interrupting boundary fires over a Sub-Process, or over a parallel one, whose instance
has been released. The process goes on through the boundary. The human tasks of the body
are never withdrawn, and people see tasks that nobody can complete.

### §1.4 The results of a parallel Sub-Process become an incident after a restart

A parallel Multi-Instance Sub-Process with an output collection. An engine restart
between two of its completions:

```
set index 2 is out of range (len: 1)
```

### §1.5 A message for the second iteration is lost

A Multi-Instance Sub-Process, one iteration at a time, waits for a message with an
iteration correlation: the first iteration for `a`, the second for `b`. The instance is
released in each wait. The message `a` comes and is taken. The message `b` comes and is
dropped, and the instance waits for ever: 25 runs of 25 on master. The log says

```
Correlation Mismatched correlation_key=iterKey
a wake trigger belongs to another conversation
```

### §1.6 A message wakes an iteration that waits for another one

The same with a parallel Multi-Instance, once §1.1 is repaired. Both iterations wait, the
message `b` comes, and the iteration of `a` goes on with it: 18 runs of 40.

### §1.7 One message serves two iterations with the same key

Two parallel iterations wait with the same value `b`. On master, with a repository, one
message `b` completes both: 15 runs of 15. Without a repository it completes one, and the
other waits for the next message. Found by the external review of this document.

### §1.8 A message that came before its iteration waits is lost

Three parallel iterations wait for `a`, `b` and `c`, and the messages are published before
the instance starts. The broker keeps them, yet an iteration sometimes waits for ever: 13
runs of 160 on master. Found by the check of the milestone that repairs §1.6.

### §1.9 An answer to a task is refused while others answer theirs

Eight people answer the tasks of one released instance at once. One of them gets

```
hydrateForTask: instance "…" is being rebuilt concurrently
```

and has to answer again. The guide promises that the caller doesn't see a release. The cause
is on master too, but 80 runs with an iterated human task didn't show it there.

### §1.10 A canceled track seems to wait for ever

An instance is rebuilt for an answer, and the answer completes the activity: the other
iterations are canceled. Something beside still waits, but the instance stays in memory
until its last wait ends. Seen once in 10 000 runs, on one processor.

---

## §2 Root Cause Analysis

- **§2.1** (§1.1) `iterDecorator.awaits` answers for the iterations that run at once from
  `fanned`, and `runParallel` puts only leaf executors there. For a composite activity
  the list is empty, the answer is `awaitNothing`, and `dehydratableParked` keeps the
  instance. ADR-025 v.5.1 §2.13 decides the opposite for just this example.
  `awaitParallel` doesn't know the release either: it takes `errDehydrated` of an
  iteration for a failure.
- **§2.2** (§1.2) A track sets `TrackEnded` itself and then sends `evEnded`. Between the
  two `dehydratableParked` skips it as ended, though the loop hasn't applied its end: the
  scope of the Sub-Process is still open in the record, and its host is recorded as
  waiting. ADR-007 v.2.3 §2.2 allows a release only when no internal synchronization is
  outstanding.
- **§2.3** (§1.3) `spawn` drops a restored track that was interrupted before its turn. It
  releases the holds of the track and doesn't withdraw its task, because for a new track
  there is none. A restored one was announced before the release.
- **§2.4** (§1.4) `seedStaging` writes the recorded results back by their ordinal into an
  array that is still empty. The staging of a parallel activity is sized once, by
  `presizedStaging`, when it starts, and not when it is restored.
- **§2.5** (§1.5) A key that is used for iterations must not be taken for a key of the
  conversation. The correlator learns its name when a track arms such a wait
  (`markIterationKeyName`). `Restore` checks the message that woke the instance before
  any track has armed, so the value `a` becomes a key of the conversation, is recorded,
  and refuses `b`.
- **§2.6** (§1.6) All iterations wait for one event definition, so the hub has one waiter
  with a holder per iteration. It gives a message to every holder. An instance in memory
  picks the one iteration by its key (`resolveMsgSub`); a holder has no key and wakes its
  own track. The first of them wins. ADR-006 v.6 §2.9.3 asks for exactly one
  subscription.
- **§2.7** (§1.7) The same delivery to every holder. Each holder hands the message to the
  instance, and the instance picks a waiting iteration for each of them anew.
- **§2.8** (§1.8) `checkNodeTypeFor` gives the key of an iteration to the broker first and
  tells the loop about the wait after that; the hold is recorded later still, and each
  holder brings the keys of all iterations. In between the broker hands over the message
  and nobody is found for it. `ApplyProcessorKeys` names this order as the one that loses
  messages.
  A second cause is in the hub. `registerWaiter` starts a waiter and registers it after
  that. A message that the broker has kept fires it in between, `WaiterFired` answers that
  the waiter isn't found, and the waiter stops. It is registered then all the same, and
  the next messages come to nobody. A repeating timer that is due at once ends the same way.
- **§2.9** (§1.9) `awaitClaim` tries to take the latch of an instance three times. Each
  release wakes all who wait, one gets the latch, and a request that loses three times is
  refused.
- **§2.10** (§1.10) `track.run` returned at once if the track had been stopped before its
  goroutine first ran, and left the state as it was. The track of a restored wait then
  reads `TrackWaitForEvent` though it has ended, and `dehydratableParked` takes it for a
  track to which an event is on its way.
- **Not caught**, because the tests of a release have one waiting place, or stop the
  engine instead of releasing the instance; and the tests of the iteration correlation
  use an activity that kept its instance in memory.

---

## §3 Solution

### §3.1 Alternatives considered

For the answer of a parallel composite activity (§1.1):

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The loop looks at the scopes of the activity and decides itself | the loop owns the scopes | a second rule beside `awaits`, which every executor answers (ADR-025 v.5.1 §2.13) | rejected |
| B. The decorator asks all its executors | one contract for leaves and composites | an iteration that has ended needs a mark until the barrier has counted it | chosen |

For a message and its iteration (§1.6):

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. Subscribe each holder with its own key only | no new data | they share one waiter, so each still gets every message: no run changed | rejected |
| B. The rebuilt instance finds the track by the key | the holder stays simple | the engine claims and rebuilds the instance for every holder, and releases the holds of the wrong track | rejected |
| C. The holder gets the key and the value of its iteration and compares; of several that match, the one with the lowest ordinal takes the message | one holder answers; no rebuild for the others | `exec.WaitHolders.HoldSubscription` gets a parameter | chosen |

For iterations with equal values (§1.7):

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The message goes to the iteration with the lowest ordinal | the order of ADR-006 v.6 §2.9.5, the same after a restart; two rows of data with the same value are no error | which of the equal ones gets it is the choice of the engine | chosen |
| A'. To the one that has waited longest | what an instance in memory does today | a restart doesn't know the order | rejected |
| B. The second iteration with the same value is refused | nothing is picked | the data decide whether the instance fails, and the model can't prevent it | rejected |

For the name of an iteration key (§1.5): recording the names would leave the existing
records without them. The model has them, so they are read from there.

### §3.2 Changes by file

- **`internal/instance/activity_exec.go`.** `fanned` holds every executor that runs at
  once. For a composite activity `awaits` answers `awaitScope` if each iteration waits
  for its scope or has been counted by the barrier, and at least one waits. Otherwise the
  answer is `awaitNothing`. An iteration that the record shows as
  completed gets no executor at a restore, so it is not asked, and the barrier counts it
  from the start. `awaitParallel` treats `errDehydrated` as it does
  `errStopped` when the track is released. An iteration is marked as counted after
  `parallelBarrier.took` has recorded its result and before `delivered` asks the loop to
  look again. Between its end and this mark the answer is `awaitNothing`, so no release
  can lose the result.
- **`internal/instance/scope_exec.go`.** `awaits` answers `awaitNothing` when the drain
  of the scope is closed: the wait is over, though its goroutine hasn't gone on.
- **`internal/instance/loop.go`.** The loop counts the tracks whose end it hasn't applied
  (`active`); one that is already `TrackEnded` is among them until its `evEnded` is
  handled. `dehydratableParked` releases only if each of them is found waiting. The
  missing event is on its way, and the loop looks again after it.
  `spawn` withdraws the task of a restored track that it drops. The tasks of iterations are
  registered before the tracks start, so the interruption withdraws them already.
- **`internal/instance/tasks.go`.** The withdrawal of that task.
- **`internal/instance/mi.go`.** `seedStaging` makes a place for each recorded one before
  it writes by ordinal. A parallel activity has recorded a place for each iteration,
  completed or not, and the places without a result stay empty; a sequential one has
  recorded its results only, so the collection gets no trailing `nil`.
- **`internal/instance/snapshot/snapshot.go`, `correlation.go`, `instance.go`.** The
  snapshot lists the names of the iteration keys of its nodes, those inside a container
  included. The correlator has them from the start, and `markIterationKeyName` goes away.
  A value that an earlier engine has recorded under such a name stays in the
  record, because it can't be told from the one that the instance was started with. The
  check of a message passes over it by its name and goes on with the other keys. That is
  what the check does today once an iteration has waited: a key that has a value for each
  iteration says nothing about the conversation (ADR-006 v.6 §2.9.3). Now it holds from the
  start of the instance.
- **`pkg/exec/waitholders.go`, `internal/instance/track.go`, `boundary_watch.go`.**
  `HoldSubscription` gets the iteration of the wait: the declared `CorrelationKey`, the
  value, which may be an empty string, and the ordinals of the parallel iterations that
  the catch runs in, the outermost first. They are read from the path of its scope. The
  iterations of a sequential activity follow one another, so there is nothing to choose
  between. It is
  `nil` for a catch that declares no key, and for a boundary. It is data and no function,
  because a function would keep the released instance in memory.
  If the hold of such a wait is refused, the wait fails, and its iteration gets an incident
  that can be retried. Any other wait falls back to a subscription of the instance. Here
  that would be a second place that chooses, beside the holds of the other iterations, and
  one message could complete two of them.
- **`pkg/thresher/iteration_holder.go` (new), `subscription_holder.go`.** A holder with an iteration key derives the
  key from the message and wakes its instance only if the values are equal. A message
  from which the key can't be derived is for none of them, as it is for an instance in
  memory. A message that is not for this holder is noted at Debug.
  If the record of the instance can't be read, the message is dropped with a warning.
  Of the holders of one catch in one instance, one gets the message: the one with the
  lowest ordinals among those that match and are held when it arrives. The choice is made
  once for a message. The next message chooses anew, also among iterations that have come
  back to the catch. It can't choose a wait that the one before has ended: the waiter of a
  definition hands over one message after another; a wake gives up the hold before it
  returns; and an instance in memory chooses itself, in `resolveMsgSub`, which follows the
  same order and passes over an iteration that has its message.
  The waiter asks the holders in turn. The first one asked chooses and wakes, and the
  others repeat its answer (`messageTurn`). If the instance isn't this engine's any more,
  all of them give up their holds and the message goes back to the broker, also when it
  is for none of them: other iterations may wait at the other engine.
  The broker hears of an iteration only when its wait can be found: the key joins the
  subscription after the loop knows the wait, or after the hold is recorded, and a holder
  brings the key of its own iteration only. Before, `checkNodeTypeFor` told the broker
  first, and a message that the broker had kept for that iteration came to nobody.
  The conversation keys of a holder only widen its subscription at the broker. They refuse
  no message, so an old value among them does no harm.
  After a restart a message may arrive while the iterations are still being held again. It
  chooses among those that are: for the sender equal ones are the same, and waiting for all
  would hold up the message for one that may never come back.
  The holders of a boundary are outside this rule. Two tokens of one iteration at the same
  catch have the same ordinals; which of them is served isn't promised.
- **`internal/instance/track.go`.** `run` ends a track that was stopped before as any other
  stopped one: canceled.
- **`pkg/thresher/wake.go`.** `awaitClaim` waits for its turn until the context of the
  request ends or the engine stops.
- **`internal/eventproc/eventhub/eventhub.go`.** The hub counts, by definition, the
  waiters that are started and not registered yet (`starting`). `WaiterFired` waits for
  the end of a start before it answers that it doesn't know the waiter. The waiter names
  itself in the report. If another one has taken its place meanwhile, that one stays, and
  its own report is still to come.
- **Documents.** `CHANGELOG.md`; `docs/guides/extending/dehydratable-waits.md` and
  `docs/guides/operating/persistence.md` where they show the signature and say what leaves
  memory.
- **`docs/design/ADR-006-events-and-subscriptions.md` §2.9.3** and its Russian twin: which
  of several iterations with equal values gets a message. The section is silent on it. The
  other behaviours are decided in the sections named above.

---

## §4 Verification

### §4.1 Regression tests

| # | Case | Assertion |
|---|---|---|
| T-1 | a parallel Sub-Process with a human task, three iterations, one answer at a time | released before each answer; each iteration runs once; the instance completes |
| T-2 | the same with a timer, a message, a signal, and with a parallel Sub-Process inside a parallel one | released; one signal serves every iteration; it completes |
| T-3 | one iteration works, or waits for a condition, while the others wait | not released; released when the last one waits too |
| T-4 | one iteration has ended and isn't counted yet | not released |
| T-5 | §1.2: a plain Sub-Process beside a human task; the end of its track isn't applied yet | not released; its step runs once |
| T-6 | §1.3: a boundary over a plain, a sequential and a parallel Sub-Process, over an iterated human task in the body, of a released instance | every open task is withdrawn; an answer to it is refused |
| T-7 | a non-interrupting boundary over the Sub-Process; separately, an interrupting one over the task of one iteration, inside the body | every open task can be completed; the task of that iteration is withdrawn, and those of the others can be completed |
| T-8 | §1.4: an output collection; the instance is released, or the engine restarts, between the completions, in any order | the collection has every result at its ordinal |
| T-9 | a sequential Multi-Instance that ends early by its completion condition after a release | the collection has the results so far and nothing behind them |
| T-10 | a completion condition of a parallel Sub-Process that comes true after a release | the other tasks are withdrawn; the instance goes on |
| T-11 | §1.5: a sequential Multi-Instance with an iteration correlation, released before each message | each message reaches its iteration |
| T-12 | §1.6: a parallel one; `b` before `a`, both at once, `b` twice | each iteration gets its own message once |
| T-16 | §1.7: two iterations with the same value, with a repository and without, and after a restart when both are held again; one message, then another, also at once; the same in nested parallel activities, at the ordinals 0/1 and 1/0 | the first message completes the iteration with the lower ordinals, 0/1 before 1/0; the second the other |
| T-17 | §1.8: the messages are published before the instance starts, with a repository and without | each iteration gets its own |
| T-18 | §1.8: a waiter fires before it is registered: one that goes on, one that has ended, one whose start fails | the hub knows the first two; the first stays registered, the second is removed; the third is unknown |
| T-21 | the hold of an iteration with a key is refused | the iteration gets an incident; the instance subscribes nothing |
| T-22 | a waiter that has been replaced reports its fire; each kind of report of a waiter; a filter of the host looks at the hub while it is told | the one in its place stays registered, and the fact names the one that has fired; the report has the waiter's own id; the hub isn't locked |
| T-20 | §1.10: a waiting track is stopped before its goroutine first runs, another one waits | the first is canceled, the instance is released |
| T-19 | §1.9: fifty requests want one instance at once | each gets it in its turn |
| T-13 | an engine starts with a record that has an iteration key among the conversation keys, as an earlier engine writes it; `b` comes through the broker | the message is taken; a message with a foreign value of another, true conversation key is still refused |
| T-14 | a message whose key can't be derived | nobody is woken; a later message with the key is taken |
| T-15 | an engine restart while a parallel Sub-Process is released, and a second one | the rest of the iterations complete; no completed one runs again |

T-1, T-2, T-5, T-6, T-8, T-11 to T-13, T-16 to T-20 fail before the change. T-3, T-4, T-7, T-9, T-10,
T-14, T-15, T-21 and T-22 guard the change itself.

`TestIterationCorrelatedRouting` and `TestIterationRoutingKillAndResume` wait for tracks
in memory; they get to know the release. The fixtures of
`TestIteratedHostReleasesWithItsBody` and
`TestAnUnheldBoundaryOnTheHostKeepsTheInstanceResident` don't count their tracks as
active and are corrected.

### §4.2 The race detector

The tests of `internal/instance` and `pkg/thresher` run 15 times with `-race` before the
audit; T-1, T-5 and T-12 run 500 times on each of one, two, three and four processors.

### §4.3 The gate

`make ci` with PostgreSQL; `make lock-sweep`, because the withdrawal calls the
distributor of the host.

---

## §5 Prevention

T-2 has a row for each kind of wait that has a holder. The rule "the number of active
tracks equals the number of the waiting ones" doesn't depend on the kind of the activity,
so a new one can't bring §1.2 back.

---

## §6 Regressions and side effects

- An instance with a parallel Sub-Process is now released: the host sees `Dehydrated`
  where it saw `Active`, and the store gets a record for each release.
- **Public API:** `exec.WaitHolders.HoldSubscription` has a new parameter. Only somebody
  who implements the interface is concerned.
- A task that is withdrawn now reaches `Withdraw` of the distributor, where before
  nothing came.
- The record keeps its form. An engine of the earlier version can read it.
- Rollback: revert the commits.

Not changed:

- a parallel Sub-Process with an external-worker task keeps its instance in memory: a job
  in flight is active work (ADR-007 v.2.3 §2.4);
- a message for an iteration that has already gone on is dropped, by a holder as by an
  instance in memory;
- a Receive Task keeps its instance in memory (#412);
- a message boundary inside the body of a parallel activity fires in every iteration with
  one message, released or not: 10 runs of 10 on master. A boundary can't declare an
  iteration correlation, so the repair needs a decision of its own.

---

## §7 Related

#406; FIX-050; FIX-047 §1.7 to §1.10 (the release of iterated tasks); FIX-046 (boundaries
of a released instance); SRD-085 (the iteration correlation); #411, #412, #415.

---

## §8 Implementation summary

### §8.1 Commits

| Commit | Subject |
|---|---|
| `8cd35906` | docs: decide how parallel iterations wait, wake and get their results |
| `20ef3789` | fix: let a timer end while its wait is withdrawn |
| `5b62d3f1` | fix: lose and repeat nothing when an instance is released |
| `29a9d1b5` | fix: tell the key of an iteration from that of a conversation |
| `48ad3b3e` | docs: bring the Russian ADR-006 to v.6 |
| `dbe069f9` | fix: give a message to one of the iterations that wait |
| `2d59321d` | fix: serve an early event and a crowd of answers |
| `e39b05a6` | fix: release an instance whose parallel Sub-Process waits |
| `3b503e8b` | fix: end a track that is stopped before it runs |
| `6596916b` | test: let a restored compensation start whenever it can |
| `7714fd0a` | test: wait until the loop knows each iteration that waits |
| `5ae893d9` | test: count a clock that goes on during a look |
| `dc5bf93e` | fix: close the findings of the first external review (FIX-049) |
| `6a5d984d` | fix: tell the host of a fired event without the lock of the hub |

### §8.2 What the plan did not have

- **A message that comes before its wait** (§1.8). Found by the check of the milestone that
  gives a message to one iteration. The second cause, in the hub, came to light in the same
  runs.
- **A crowd of answers** (§1.9). Found by the load tests of FIX-050 on released instances.
- **A track that is stopped before it runs** (§1.10). Found by 14,000 runs of
  the tests of the keys: one of them failed, on one processor.
- **A timer that ends while its wait is withdrawn.** The hub read the state of the timer,
  the timer fired and ended, and it refused the stop; the step got an incident. The hub
  takes such a refusal for a success now. It has no section of its own here.
- **A refused hold and a waiter that has been replaced** (T-21, T-22). First external
  review.
- **A Receive Task that is a parallel Multi-Instance itself.** Its key expression can't
  read the data of its iteration, so it ends in an incident; it never worked. The guide
  promised it, and tells now to use a message catch in a parallel Sub-Process.
- **Tests that depended on the scheduler.** Two expected a goroutine to have begun its work,
  one a wait to be known as soon as it could be read, one a clock to stand still during a
  look. They wait for the fact itself.
- **An event reported under the lock of the hub.** Found while the second review was worked
  in: the filter, the redactor and the logger of the host ran under it (T-22).

### §8.3 Verification

`make ci` with PostgreSQL passes on `6a5d984d`, the last commit that changes code: 16 of 16
steps, 97.4 % of the 427 changed lines covered; `make lock-sweep` is clean. The tests of
`internal/instance`, `pkg/thresher`, the event hub and its waiters, and
`pkg/model/activities` ran 15 times each with the race detector without a failure. T-1, T-5,
T-12, T-17 and T-19 passed 500 times on each of one, two, three and four processors with the
race detector.

### §8.4 Backlog

- A message boundary inside a parallel activity (§6): #416.
- A Receive Task that is a parallel Multi-Instance and reads the data of its iteration for
  its key: an issue of its own.

---

## §9 Open questions

None.
