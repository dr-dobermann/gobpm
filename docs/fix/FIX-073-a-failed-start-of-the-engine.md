# FIX-073 «A failed start leaves the engine half started»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/engine-start` (issues #429, #439, #438; the branch holds FIX-073 to FIX-076).
**Paired doc:** ADR-002 v.5 (Draft), changed by this fix.
**Upstream:** ADR-002 v.5 §4.8; ADR-033 v.9 §2.7, §2.8.

**Grounded in (internal artifacts):**
- `pkg/thresher/thresher.go`: `Run`, `registerAllStarters`; `pkg/thresher/lifecycle.go`: `startSeams`;
  `internal/eventproc/eventhub/eventhub.go`: `Start`, `Shutdown`.

---

## §1 Symptoms

1. `Run` fails, the host repairs the cause and calls it again: "eventHub is already started or
   stopped", for the life of the engine.
2. The migration of the store or the registration of the group fails after the extensions have
   started. None of them is stopped.
3. A message comes while `Run` is still working. It creates an instance on extensions that haven't
   started and a store that isn't migrated.
4. An engine is restarted, and the first message of a running conversation comes before the recovery
   has reached its instance. A second instance is created for the key.
5. `t.timerSvc` is written after the engine has accepted events, without synchronization.

---

## §2 Root Cause Analysis

- `Run` publishes `Started` and subscribes the starters first, and prepares everything else after.
- Each error path of `Run` undoes only the context and the state. The event hub can be started once.
- **Not caught:** the tests of a failed start used a hub that can be started any number of times, and
  looked at the error text.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. Prepare everything, subscribe the starters, recover; an event that starts an instance waits until the end | nothing that can fail comes after the first event; no signal of a recovered instance is missed | a waiting starter | chosen |
| B. Subscribe the starters after the recovery | nothing waits | a signal that a recovered instance throws starts nothing; a failed subscription would have to undo the recovery | rejected |
| C. Refuse a second `Run` | simple | ADR-002 v.4 §4.8 promises it, and a host with a store that isn't up yet needs it | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/thresher/start.go` (new), `thresher.go`

`Run` goes through these steps, and the state is `Starting` meanwhile:

1. the extensions, the migration, the group, the timer service;
2. the event hub;
3. the starters of the processes, the last step that can fail;
4. the recovery;
5. `Started`, and the waiting events go on.

`undoStart` undoes a failed start: it cancels the context of the engine, stops the hub and waits for
its goroutines, so that what they have taken goes back to the broker, gives the wiring of the starters
back, stops the started extensions in the reverse order and makes a new hub.

#### §3.2.2 `pkg/thresher/instance_side.go` (new)

An instance gets an `instanceSide` as its producer of events and its invoker. It allows a recovered
instance to work while the engine is `Starting`. The same methods of `Thresher` refuse the host until
`Started`.

#### §3.2.3 `pkg/thresher/instance_starter.go`

`ProcessEvent` waits for the end of the start (`awaitOpen`). A signal waits in a goroutine of its own,
because the instance that has thrown it goes on. A starter whose version has been removed or superseded
meanwhile doesn't take the event.

#### §3.2.4 ADR-002, the guide `concepts/engine.md` and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | an extension, the migration, the group or the subscription of a starter fails once; `Run` is called again | the second `Run` succeeds, and a message starts an instance |
| T-2 | as T-1 | the started extensions are stopped in the reverse order, before the error returns |
| T-3 | a message comes while an extension starts, and while the recovery runs | no instance before `Started`; one after it |
| T-4 | a restart, and a message with the key of an instance that the recovery hasn't reached | it joins this instance |
| T-5 | a recovered instance waits, throws a signal and calls a process during the recovery | it goes on, and the signal starts an instance |
| T-6 | the host starts a process, registers or propagates an event during the start | `InvalidState` |
| T-7 | a process is registered while `Run` works | it has its starter once |
| T-8 | the start fails after a message has come | the message starts an instance after the second `Run` |
| T-9 | a message waits for the end of the start, and its version is removed or superseded | it starts nothing, and a later version takes it |

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example. The tests
of the touched packages are run 15 times with the race detector.

---

## §5 Prevention

One function undoes a start, whatever has failed. The order of `Run` is stated in ADR-002 v.5 §4.8.

**Known limits:**

- An instance whose lease is still valid at the start, after a crash for example, is recovered when the
  lease has run out. A message with its key that comes before starts a second instance, as the engine
  can't know the first one yet.
- A signal that waits when the engine stops is lost, with a warning in the log.

---

## §6 Regressions and side effects

- `EngineState/Started` comes after the recovery and not before it. A host that watches for this fact
  to send its first message waits longer.
- `State()` is `Starting` until `Run` returns.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-074: a paused engine. FIX-079: all messages that have waited are served. FIX-076: a start that fails.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `6cc2639d` | the documents |
| 2 | `9c26f98f` | the start; T-1 to T-8 |
| 3 | `38788228` | the findings of the review of the documents |
| 4 | `e235f722` | the findings of the review of the code; T-9 |
| 5 | the commit of this section | this section |

### §8.2 Empirical findings

An internal agent that hadn't written the change reviewed the documents, and another one the code. No
external reviewer was available. The repairs of stage 4 haven't been reviewed again.

- **A message that waited for the end of the start could start a removed version.** A waiting event
  wasn't asked again after the wait. T-9 shows it.
- A signal that an instance throws during its recovery hung in the first version, since a start event
  waited for the end of the same recovery. The thrower doesn't wait any more.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
