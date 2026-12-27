# FIX-046 «What an instance waits for is lost or repeated when it can leave memory»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/lease-ownership` (found while FIX-045 was implemented; its claim
by the record relies on this).
**Paired doc:** FIX-045.
**Upstream:** ADR-007 v.2.2 §2.3, §2.4 (raised to this version here); ADR-006 v.6
§2.2; ADR-033 v.6 §2.5; ADR-036 v.2 §2.4.

**Grounded in (internal artifacts):**
- `internal/instance/boundary_watch.go` — `armOne`, `planBoundary`,
  `holdBoundary`, `boundariesHeld`, `disarmBoundaries`, `fireBoundary`.
- `pkg/thresher/subscription_holder.go` — `HoldSubscription`,
  `wakeFromSubscription`; `timer_service.go` — `fireDue`; `wake.go` —
  `wakeInstanceAttempt`, `rebuildAndContinue`.
- `internal/instance/checkpoint_capture.go` — `boundaryRecords`;
  `internal/instance/checkpoint/document.go` — `BoundaryRecord`.

---

## §1 Symptoms

One engine with a repository. A human task is guarded by a boundary event whose
outgoing flow leads to `lane`. Each symptom was reproduced by a throwaway test.

### §1.1 A signal or a message doesn't fire the boundary

The task waits, the signal of the boundary arrives. Without a repository `lane`
runs; with one it doesn't, whether the boundary interrupts or not:

```
before: state=Dehydrated lane=0
fired:  state=Active     lane=0
later:  state=Active     lane=0
```

The signal is lost, and the instance waits for the task that the boundary was to
cancel.

### §1.2 The deadline of a boundary stops the application

The instance is in memory when the deadline of its timer boundary passes, for
example because the guarded activity is a call:

```
panic: runtime error: invalid memory address or nil pointer dereference
  thresher.(*Thresher).wakeInstanceAttempt
  thresher.(*timerService).fireDue
```

FIX-045 has put a check there, so that its own test could run. With the check the
deadline is left to the arm of the instance, and it is lost if the instance leaves
memory at that moment.

### §1.3 A boundary that has fired fires again after a restart

A non-interrupting timer boundary fires, the task goes on, and the engine is
restarted:

```
fired=1
after restart fired=2
```

### §1.4 A timer arm of an Event-Based Gateway opens an incident

An Event-Based Gateway waits for a message or a deadline, the instance leaves
memory, and the deadline passes:

```
event-based gateway: no arm owns the fired event
```

### §1.5 The later of two timers wins

An Event-Based Gateway with timers at +4 h and +9 h goes on along the second one.

### §1.6 A boundary doesn't guard an open incident for long

ADR-036 v.2 §2.4 keeps the boundaries armed over the incident of their activity. If
the instance has parked, nothing fires them, and after a restart they are gone.

### §1.7 An Event Sub-Process misses its event

An instance with an armed Event Sub-Process leaves memory like any other. The signal
that the handler waits for reaches nobody.

### §1.8 An instance never completes after its failed step was canceled

A step of a Sub-Process has an open incident, and the Sub-Process is canceled: by its
boundary, by an Event Sub-Process or by its Terminate End Event. The incident stays
open, and the instance waits for an operator whom nothing asks.

### §1.9 A repeating timer boundary loses its interval after a restart

The time left to the recorded deadline becomes the interval of the cycles after it.

---

## §2 Root Cause Analysis

- **§2.1** `HoldSubscription` takes the kind of the wait and ignores it (the
  parameter is `_ exec.WaitKind`), so `wakeFromSubscription` delivers the trigger of
  a boundary to the node that the token is parked on. ADR-007 v.2.1 §2.3 forbids
  that: it "fires the wrong element".
- **§2.2** The deadline of a boundary wakes with a nil trigger.
  `wakeInstanceAttempt` reads the trigger of a live instance without a check.
- **§2.3** An armed boundary has two sources: `armOne` gives it to the holder and
  also registers it on the hub. ADR-007 v.2.1 §2.4 names one, the holder.
- **§2.4** `boundaryRecords` writes the deadline of a boundary that has fired like
  that of one that has not, and a restore takes a passed deadline for one missed.
- **§2.5** `HoldSubscription` for a wait that is held already replaces the entry and
  leaves the earlier subscriber on the hub, so one signal arrives twice. A rebuild
  without a trigger does this to every wait. Found by reading.
- **§2.6** (§1.4) `CloneForInstance` gives the timer and message definitions new ids
  each time a graph is cloned, and a rebuild clones it. The trigger names the old id.
  For the same reason a hold taken after a rebuild didn't replace the earlier one.
- **§2.7** (§1.5) A track keeps one deadline. Each arm overwrites it, and then every
  arm is held for the last one.
- **§2.8** (§1.6) `boundaryRecords` skips a track that isn't live, and a failed one
  isn't. A retry moved the arms to its track, and the holds stayed under the old one.
- **§2.9** (§1.7) `maybeDehydrate` and `parkOnIncidents` ask the tracks and their
  boundaries. The handlers of a scope belong to no track.
- **§2.10** (§1.8) Only an interrupting boundary of the failed step itself closes the
  incident. `cancelScope` and `interruptScopeSiblings` stop tracks, and a failed
  track has ended already.
- **§2.11** (§1.9) `timeWaiter` keeps one duration for the first wait and the rest.
- **Not caught**, because the tests of boundaries with a repository use a timer, an
  instance that has left memory, and one start of the engine.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. Keep both sources, and let the holder be silent while the instance is in memory | small | a trigger that comes while the instance leaves memory is lost: the arm has gone, and the holder trusts it | rejected |
| B. Don't hold message and signal boundaries; the instance stays in memory | smallest | contradicts ADR-007 v.2.2 §2.4; "approve or cancel by a message" keeps every such instance in memory | rejected |
| C. A held boundary has one source, the holder, and a wake names the boundary | the rule that already serves the waits of a track; one path for a live and a released instance | the wake carries what it is for | chosen |

### §3.2 Contracts

- `instance.PendingTrigger` gets `Boundary bool`: the trigger belongs to a boundary
  over the track `TrackID`, and `EDef` is the definition that the boundary was armed
  with.
- `(*Instance).FireBoundary(trackID, eDefID string) (bool, error)` offers it to the
  loop. A boundary that is no longer armed is dropped; the result is false only if
  the loop has ended. An empty id is an error.
- `exec.WaitHolders` gets `MoveWaits(instanceID, fromTrackID, toTrackID string)`.
- `PinDefinitions(owner string) error` on `events.Event`, `activities.ReceiveTask`
  and `snapshot.Snapshot` gives the timer and message definitions the id
  `events.PinnedDefinitionID(owner, nodeID, index)`; `instance.New` calls it with the
  id of the instance. A signal keeps its shared id.
- `checkpoint.TrackRecord` gets `Timers` (`timers,omitempty`), the deadlines by
  definition, if there are several. `Timer` is then the nearest.
- `checkpoint.BoundaryRecord` gets `Fired bool` (`fired,omitempty`): a timer boundary
  that has fired and has no cycle left. The schema stays 7: an engine without this
  change ignores the field and behaves as before.

### §3.3 Changes by file

- **`internal/instance/boundary_watch.go`.** A held boundary isn't registered on the
  hub, and only a registered one is unregistered. A repeating timer isn't held, as
  for a track, because a hold fires once; its instance stays in memory. A boundary
  that has fired and can't fire again counts as held, so it doesn't keep the
  instance. A restored one is neither armed nor fired. The boundary that a wake
  names fires as soon as it is armed; a message or a signal boundary stays armed if
  it doesn't interrupt.
- **`internal/instance/track.go`.** A plan for each timer of the wait. It ends with
  the wait.
- **`internal/instance/incident.go`.** The arms of a failed track are recorded and
  restored, a retry takes the holds over, and an instance with an arm that no holder
  took doesn't park. `overtakeIncidents` closes what the cancellation of a scope
  reaches; `cancelScope` and `interruptScopeSiblings` call it. The boundaries over a
  closed incident give up their holds, and so do all of them when the instance
  stops: a failed track reports no end that would disarm them.
- **`internal/instance/scope_handler.go`, `loop.go`.** `handlersArmed` keeps the
  instance in memory. The triggers of the holders come by a channel of their own,
  which the loop doesn't read while it releases the tracks. The holder then finds
  the loop ended and wakes the instance.
- **`internal/eventproc/eventhub/waiters/timer.go`.** `TimerInterval` reads the
  interval of a restored repeating timer.
- **`internal/instance/restore.go`.** With `Boundary` set the tracks are restored as
  without a trigger, and the loop learns which boundary to fire.
- **`pkg/thresher`.** Both holders keep the kind and pass it on. A live instance gets
  the boundary through `FireBoundary`. A wake for a boundary withdraws no holds of
  the track, because the track goes on waiting. The release after a wake takes the
  hold that fired, and not one taken for the same wait since. `HoldSubscription` for a wait that is
  already held with the same keys changes nothing; with other keys it replaces the
  subscriber and withdraws the earlier one.
- **Documents.** ADR-007 v.2.2 §2.3, §2.4; ADR-036 v.2 §2.4 (a Draft, one sentence on
  canceled scopes); the guides `events/boundary.md`, `events/event-subprocess.md`,
  `extending/dehydratable-waits.md`, `operating/persistence.md` and
  `operating/incidents.md`; `CHANGELOG.md`.

---

## §4 Verification

| # | Case | Assertion |
|---|---|---|
| T-1 | signal and message; interrupting or not; the instance in memory and out of it | the boundary fires once; an interrupted task is withdrawn; after a non-interrupting one the task can be completed |
| T-2 | two signals in a row, non-interrupting | it fires twice, not more |
| T-3 | the deadline passes while the instance is in memory | it fires once; no panic |
| T-4 | the deadline passes while the instance leaves memory (the store holds the last save) | it fires once |
| T-5 | §1.3; the instance leaves memory after the firing | it fires once in all |
| T-6 | a repeating timer boundary, with a restart between its cycles | the instance stays in memory until the last cycle; every cycle fires; what passed while the engine was down is one |
| T-7 | a wait that is held is held again, with the same keys and with others | one subscriber on the hub |
| T-8 | a gateway with a timer and a message arm, out of memory and after a restart | the arm that fires goes on, the other is withdrawn, no incident |
| T-9 | a gateway with two timer arms, also after a restart | the earlier one wins |
| T-10 | a boundary over an open incident; interrupting or not; also after a restart | it fires; an interrupting one closes the incident; after another one the step can be retried |
| T-11 | a retry of a step with a boundary | the boundary fires for the new attempt at its first deadline |
| T-12 | an armed Event Sub-Process over a waiting task and over an open incident | the instance stays in memory; the handler runs; the instance completes |
| T-13 | a Sub-Process with an open incident, canceled by its boundary and by its Terminate End Event | the incident is closed, the instance completes |
| T-14 | two timer catches in a row | the record of the second wait has its deadline alone |
| T-15 | the end of an instance with an open incident under a boundary; also after a restart | the engine holds nothing for it |
| T-16 | a trigger comes while the loop releases the tracks | the loop doesn't take it; the instance is woken from its record |

Unit tests: the ids of definitions (`TestPinDefinitions`,
`TestPinDefinitionsReachesNestedNodes`), the record of several timers
(`TestTimerPlansSurviveTheRecord`), the interval
(`TestARestoredRepeatingTimerKeepsItsInterval`), the transfer of holds
(`TestMoveWaits`).

T-1, T-3, T-5, T-8, T-9, T-10, T-12 and T-13 fail before the change. The gate is that of FIX-045 §4.3.

---

## §5 Prevention

A parameter that a function takes and ignores hid the first cause. No linter of the
gate reports `_ exec.WaitKind` in a method of an interface; T-1 stands over it.

---

## §6 Regressions and side effects

- An instance with a repeating timer boundary no longer leaves memory. Before, it
  left and lost all cycles but the first.
- An instance with an armed Event Sub-Process no longer leaves memory. Before, it
  left and lost the event.
- `exec.WaitHolders` has a new method, so an implementation outside this repository
  needs it.
- The deadline of an Event Sub-Process timer isn't recorded: a restart counts its
  duration anew, as before.
- Rollback: revert the commit. A record written with `fired` or `timers` is read by the engine
  before the change.

---

## §7 Related

FIX-045; SRD-071 (boundaries as held waits).

---

## §8 Implementation summary

Commit `3f1178b0` (branch `fix/lease-ownership`).

- The review of the milestone found that a stop of an instance with an open incident
  never released the holds of its boundaries (T-15), and that a trigger could be applied
  while the loop was already letting its tracks go (T-16).
- The claim of FIX-045 decides since `57b838e7` whether a boundary that fires is still in
  the record.

---

## §9 Open questions

None.
