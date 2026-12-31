# FIX-092 «A join that can't fire ends the instance»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/join-rounds` (issue #452).
**Paired doc:** FIX-062, whose §3.1 this document reverses.
**Upstream:** SAD-001 v.1.3 §14.3; ADR-005 v.7 §2.4.1 and §2.11; ADR-013 v.3 §2.6; ADR-033 v.9 §2.4.

**Grounded in (internal artifacts):**
- `internal/instance/loop.go`: `goesOn`, `loopPreflight`, `finish`, `recheckJoin`, `applyAwaiting`;
  `scope_runtime.go`: `completeScope`; `join_scopes.go`: `leftAtJoins`, `cancelLeftovers`.
- `pkg/model/gateways/complex.go`: `decide`, `evalTriple`; `pkg/exec/exec.go`: the contracts of a
  join.

---

## §1 Symptoms

### §1.1 A token at a Parallel join fails the instance

A process forks into A and B. A goes to a Parallel join, B goes to an End Event. Before FIX-062
the instance ended as `Completed`, and since FIX-062 it ends as `Terminated` with an error:

`parallel join "join" in scope "/joins" can't fire: no token waits at flow "f-b"`

BPMN knows neither end. A token remains in the instance, so it isn't complete (BPMN §13.2), and a
Parallel gateway throws no exception (BPMN §13.4.1). An event that would still end the wait, such as
a timer at the boundary of the Sub-Process, comes too late.

### §1.2 A Complex join fails the instance too

If too many branches go elsewhere, the join ends the instance with `complex gateway activation
rule is unsatisfiable`. By BPMN §13.4.5 its tokens stay blocked.

### §1.3 Joins that wait for each other say nothing

Two Inclusive joins that can each send a token to the other hold the instance, and the host
isn't told why it doesn't end.

### §1.4 An instance that is over still has a token

If an instance fails or is terminated while a token waits at a Parallel join, its last record
and `GetTokens` still show that token as `Alive`.

### §1.5 The contracts of a join look like an extension point

`pkg/exec` offers `SynchronizingJoin`, `ReachabilityJoin`, `ActivationJoin`, `JoinScopes`,
`FlowChecker`, `GuardEval` and `Decision` to every user of the library. BPMN has a closed set of
gateways, and gobpm implements all of them, so nobody has another gateway to write. The guides
present these types as an API all the same.

### §1.6 A developer isn't helped by an instance that waits forever

In production an operator can look at a deadlock and decide. In development and in a test the same
instance only runs into a timeout, and the mistake of the model is found late.

---

## §2 Root Cause Analysis

- **§1.1** `completeScope` and `finish` ask `leftAtJoins` and turn its answer into the error of the
  instance.
- **§1.2** `ComplexGateway.decide` asks for every triple whether the reachable flows can still
  satisfy it. If none can be, it returns `Decision.Aborted`, and `recheckJoin` fails the instance.
- **§1.3** No code asks whether anything but waiting tokens is left in a scope.
- **§1.4** Such a track has no goroutine, so its state changes only if the loop changes it. `finish`
  doesn't.
- **§1.5** The model and the instance are in different packages, and the contracts between them were put
  beside `NodeExecutor`. ADR-005 spoke of new kinds of joins as if a user could add one.
- **§1.6** The engine has one behaviour for all environments.
- **Not caught:** the tests confirm the failure, because ADR-005 asked for it.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The scope stays open, and one check tells of every standstill | one rule for the three joins; the Complex join needs no question about the future | an instance of a wrong model lives until somebody ends it | chosen, ADR-005 v.7 §2.4.1 |
| B. A token at a Parallel join counts as an active track of its scope | the scope is held without a further question | the count also decides when an instance leaves memory and when it parks on incidents; both would need an exception | rejected |
| C. Report where a join finds that it can't fire | the report comes earlier for a Complex join | each join needs a rule of its own, and joins that wait for each other are found by none of them | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/instance`: the scope stays open

- `completeScope` returns without an effect if a token waits at a Parallel join of the scope and
  the scope isn't ended early. What takes the token away later runs in the scope itself or
  ends it from outside, so the end of that asks the scope again.
- For the root, `goesOn` holds the loop as long as such a token is there, the instance isn't
  stopping and it has no open or dead-lettered incident. With an incident the instance leaves memory as
  before (ADR-033 v.9 §2.4). `loopPreflight` asks the same after a restore.
- `leftAtJoins` no longer makes an error. It says only whether there is such a token.
- `finish` cancels the tokens at Parallel joins of an instance that is stopping, before the last save
  (§1.4).

#### §3.2.2 `internal/instance`: the report

After every turn of the loop, and after `askJoins`, each scope in which something has changed is
asked whether it stands still. It does if all of this holds:

- there is a token in it, and every one waits at a join: in `AwaitingMerge`, or parked in
  `AwaitSync`. A token that the join has let go, one on its way and one with an open or a
  dead-lettered incident don't wait;
- no scope is open under it, the handler of an Event Sub-Process included;

- neither it nor a scope around it is ending, a canceled Transaction included; the scopes of a
  compensation handler are asked as usual (as `takeDueScopes` does);
- the instance isn't stopping, detached or leaving memory.

A scope that stands still is reported once. The mark is cleared when a track starts in the
scope or moves to a node of it, so the next standstill is reported again. The marks aren't in the record: after a restore the
tokens arrive again, and the scope is asked then.

A join can't stand directly in an Ad-Hoc Sub-Process, because the model refuses gateways and
sequence flows there. So an offered activity never stands beside a waiting token.

#### §3.2.3 `pkg/observability`

`PhaseStalled = "Stalled"` of `KindScope`, echoed at Warn. The fact names the node of the
Sub-Process and its iteration as the other phases do; for the root scope the node is empty. The new
attribute `AttrWaitingJoins = "waiting_joins"` maps the id of each join to the ids of its incoming
flows without a token, as JSON with sorted keys:

`{"join":["f-b"],"other":["f1","f3"]}`

A list may be empty: at a Complex join all flows may have a token while no guard is true.

#### §3.2.4 `pkg/model/gateways/complex.go`

The Complex join fires if a triple is satisfied and waits otherwise. `evalTriple` no longer asks
whether a triple is alive, and `decide` no longer asks for the reachable flows. So these go:

- the field `Decision.Aborted`;
- the parameter `fc` of `ActivationJoin.Recheck`, which becomes `Recheck(scopeID, eval)`.

The loop still asks the join when a token
leaves a node, because a guard may have become true, and still puts the question off while a token is
on its way onto the join. A guard that can't be evaluated fails the instance as before.

#### §3.2.5 `pkg/exec`: the contracts of a join are internal

The seven types of §1.5 stay in `pkg/exec`. Their comments say that they are a contract between the
gateways and the loop, no extension point, and may change at any time. They can't move to `internal/`:
`pkg/model/gateways` needs them, and of the packages under `pkg/` only `pkg/thresher` may import
`internal/` (ADR-003 v.3 §4.4).

#### §3.2.6 The deadlock and its policy

`pkg/thresher` gets the option `WithDeadlockPolicy(p DeadlockPolicy)` with the values `DeadlockWait`, the
default, and `DeadlockTerminate`. Another value is refused by the option. The policy holds for all
instances of the engine and isn't in the record.

After the report of the standstills the loop asks whether the instance is in a deadlock as ADR-005
v.7 §2.4.1 defines it. The question is put only if at least one scope stands still. The answer is
yes if all of this holds:

- every token waits at a join, or its node is the host of an open scope, or of one that another
  token still occupies, or the thrower of a compensation that waits for its handlers;
- no incident is open or dead-lettered, and no activity of an Ad-Hoc Sub-Process is offered;
- no boundary event and no Event Sub-Process can still fire for a message, a signal, a timer or a
  condition. A timer that has fired its last time and an interrupting boundary of a scope that has already
  been interrupted can't.

A deadlock is reported once: `PhaseDeadlocked = "Deadlocked"` of `KindScope`, at Warn, with the root
scope and `waiting_joins` of all scopes. A restored instance is asked when all its
tokens have come back and its events are armed, and it reports the deadlock again.

Under `DeadlockTerminate` the instance then fails in the way of every failed instance: it ends as
`Terminated`, and `WaitCompletion` returns the error

`instance is in a deadlock: join "join" in scope "/joins" has no token of the flow "f-b"`

with one part for each join, sorted by scope and id. At a join where all flows have a token the part says
`can't fire with the tokens it has`. The caller of a called instance gets this as the error of its Call
Activity.

#### §3.2.7 Guides, README and CHANGELOG

`parallel.md`, `complex.md`, `inclusive.md`: what becomes of a join that can't fire, and how to see it.
`docs/guides/concepts/observability.md`: the two new phases. The guide of the engine's options: the policy, with
the advice to terminate in tests. The
guides of the gateways, `process-execution.md` and `package-map.md` no longer present the contracts as
an API. `README.md` and `README.ru.md` name the Common Executable
Subclass and call the Complex gateway an extension. That subclass belongs to the conformance of modeling
tools (BPMN §2.2.1). The conformance of execution requires the semantics of BPMN §13 (§2.3.1), and the Complex
gateway has its own there (§13.4.5). `CHANGELOG.md`: the entries of #451 and #452 about a failing instance are replaced, because no
release had that behaviour at a Parallel join; the changed behaviour of the Complex join gets an entry; the policy gets one too.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | a branch leaves before a Parallel join: in the root, in a Sub-Process, in the first pass of a loop, in one of three parallel iterations; in a Sub-Process inside an Ad-Hoc Sub-Process; in a compensation handler | the instance stays `Active` with the token at the join; no error, no incident; nothing behind the scope runs, no next pass begins, the other iterations end; one `Stalled` with the scope, the join and the flow; the thrower of the compensation waits |
| T-2 | a Complex join: its count can't be reached, its required flow has no token, its guard is false when all have come, a surplus token stays after a firing | the same; the list of flows is empty where all have come |
| T-3 | two Parallel, two Inclusive and two Complex joins that wait for each other; an Inclusive and a Complex join behind a Parallel one with a token | one `Stalled` that names both joins |
| T-4 | an instance at a standstill is canceled by the host | `Terminated`, no token in `GetTokens` and in the last record |
| T-5 | a standstill in a Sub-Process with a timer at its boundary; in a scope with an interrupting message Event Sub-Process; in one of several parallel iterations when the completion condition comes true | reported although the handler is armed; then the process goes on and completes, no error |
| T-6 | a Cancel End Event of a Transaction while a Sub-Process in it has a token at a join | the Transaction ends by its Cancel boundary, no `Stalled` |
| T-7 | a non-interrupting Event Sub-Process runs beside the waiting token | no report while it runs; a second one after it |
| T-8 | a token waits at a join, and beside it: a step runs, a User Task waits, a child scope is open, an incident is open or dead-lettered | no report |
| T-9 | the incident of T-8 is retried: the branch comes to the join, or goes elsewhere | the first completes; the second stands still and is reported. With a store the instance leaves memory while the incident is open, and does the same after it is rebuilt |
| T-10 | a crash and a restart at a standstill, in the root and in a Sub-Process | the instance stands still again, one new report, no step runs twice |
| T-11 | an instance with a standstill in one Sub-Process and a User Task beside it | it doesn't leave memory; the task can be completed |
| T-12 | a called instance stands still | the caller waits; the cancel of the caller ends both |
| T-13 | the instance fails elsewhere, or a Terminate End Event ends it, while a token waits at a Parallel join | no token in `GetTokens` and in the last record |
| T-14 | an error in the guard of a Complex join | the instance fails, as before |
| T-15 | the fact in the log | one line at Warn |
| T-16 | a deadlock under each policy: in the root, in a Sub-Process, also with a second token before it, in every iteration, also with a second token before them, in a compensation handler, also in that of a canceled Transaction, with joins that wait for each other | one `Deadlocked` with all joins. `DeadlockWait`: the instance stays `Active`. `DeadlockTerminate`: `Terminated`, `WaitCompletion` returns the error with the joins and flows, no token is left |
| T-17 | a standstill beside which something may still happen: a message, signal, timer or conditional boundary event or Event Sub-Process is armed; a User Task waits; an incident is open; an Ad-Hoc activity is offered; a called instance runs or is itself in a deadlock that nobody ends | no `Deadlocked`, and `DeadlockTerminate` doesn't end the instance |
| T-18 | a standstill in a Sub-Process whose boundary waits only for an error, or whose timer has fired its last time; beside a timer Event Sub-Process that has done so; in the interrupting handler of a Sub-Process with an interrupting boundary | `Deadlocked` |
| T-19 | a called instance in a deadlock under `DeadlockTerminate` | its caller gets the error at the Call Activity, and an Error boundary there behaves as for every failed call |
| T-20 | a deadlock under `DeadlockWait`, a crash, a restart under `DeadlockTerminate` | the instance ends after the restart |
| T-21 | an unknown policy | the option is refused, the error names it |

The tests of FIX-062 T-1, T-2, T-3, T-7 and T-8 and those that expect `unsatisfiable` or `Decision.Aborted` change to the
new outcome. T-1 to T-4 fail before the change.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; the tests of `internal/instance`,
`pkg/thresher` and `pkg/model/gateways` run 15 times with the race detector.

---

## §5 Prevention

What becomes of a wrong model is decided by one rule in one place: a scope is over when no token is
left in it. A join decides only whether it fires.

### Known limits

- The check looks at one scope. A Sub-Process at a standstill holds the scope around it, and
  only the inner one is reported.
- Under `DeadlockWait` `WaitCompletion` returns only when its context ends, as for every instance that waits.
- An instance that waits for a message nobody sends is no deadlock: the engine can't know that.
- An armed condition counts as an event that may come, although no step is left to change its data.

---

## §6 Regressions and side effects

- An instance whose Complex join can't fire no longer ends as `Terminated`. A host that relied on the
  error listens to `Stalled` and cancels the instance.
- An instance at a standstill without an open or dead-lettered incident stays in memory until something
  ends it. After a crash it is rebuilt again. A
  shutdown of the engine terminates it, as every instance in memory.
- `Decision.Aborted` and the parameter `fc` are gone from `pkg/exec`. The repository has no user of them
  outside the engine.
- The schema of the record doesn't change.
- Rollback: revert the commits of this document; FIX-062 holds again.

---

## §7 Related

- FIX-062 §3.1 chose the failure. FIX-061 §3.2 brought the surplus token of a Complex join that
  fails the instance.
- FIX-060: what the record holds of a join.

---

## §8 Implementation summary

> ⚠️ TODO: filled after the landing.

---

## §9 Open questions

None.
