# FIX-056 «Without a repository an incident is out of reach»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-29.
**Author:** Ruslan Gabitov.
**Branch:** `fix/stuck-instances` (issues #444, #440, #411 and #447, each with its own FIX).
**Paired doc:** none.
**Upstream:** ADR-036 v.2 §2.2, §2.6; ADR-033 v.8 §2.2; ADR-013 v.3 §2.3.

**Grounded in (internal artifacts):**
- `internal/instance/loop.go`: `goesOn`, `exitLoop`, `parkOnIncidents`, `release`.
- `pkg/thresher/handle.go`: `submitIncidentOp`; `incident_ops.go`: `rebuildForOp`.

---

## §1 Symptoms

An engine without a repository runs a process whose only step fails. The incident is open
and nothing else runs. `RetryIncident`, `ResolveIncident`, `DropIncident` and `Cancel` all
fail with "no repository to rebuild instances from". The instance never ends, and nobody
can reach it (#440).

`TestCancelWithoutARepositorySaysItCannotReachTheInstance` and the guide
*Instance lifecycle* describe that as the behaviour.

---

## §2 Root Cause Analysis

- **§2.1** When the last track has ended in an incident, `goesOn` is false, and the loop
  ends through `parkOnIncidents`. It asks only for open incidents and dead letters, and
  then calls `release`, which writes the record from which the instance comes back.
  Without a repository nothing is written.
- **§2.2** An operation of the operator finds the loop ended and asks the engine to
  rebuild the instance (`rebuildForOp`). There is no record to rebuild it from.
- **§2.3** The release of a waiting instance does ask for the repository. The exit for
  incidents was written without that question, and ADR-036 v.2 §2.2 didn't name the case.
- **Not caught:** the tests of the operations use a repository. The one test without it
  asserts the error.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The loop stays while an incident is open or dead-lettered and there is no repository | the operations and a cancel reach the live loop as they do beside a running branch | one goroutine per such instance | chosen; ADR-033 v.8 §2.2 says the same of an instance that waits for an event |
| B. The engine keeps the record in its own memory | no goroutine | a second state of record, which ADR-033 v.8 §2.2 rules out | rejected |
| C. The loop ends, and an operation starts it again on the same instance | no goroutine | the loop, its channels and its ledgers are built for one run | rejected |

### §3.2 Changes by file

#### §3.2.1 `docs/design/ADR-036-incidents-and-fault-tolerance.md`

§2.2 says that the instance stays in memory without a repository. The document is a Draft,
so the version stays.

#### §3.2.2 `internal/instance/loop.go`

`goesOn` has one more reason: the instance saves no record (`cpOwner` is empty, as it is
in an engine without a configured repository), isn't stopping, and has an
open incident or a dead letter. The loop then waits as it does for a scheduled retry. The
reason is gone when no open incident and no dead letter is left; the instance then goes on
and completes by the ordinary rules. A cancel sets `stopping`, and it ends as terminated.

A cancel can be seen between two events, by `drainCancel`, right after `goesOn` has said
yes. Then nothing is left that could wake the loop, and it would hang. So the loop asks
`goesOn` again after `drainCancel`. The same gap was there for a scheduled retry.

#### §3.2.3 The guides *Instance lifecycle* and *Incidents*

They say what happens without a repository.

#### §3.2.4 `CHANGELOG.md`

One entry under *Fixed*.

---

## §4 Verification

### §4.1 Regression tests

In `pkg/thresher/incident_volatile_test.go`, on an engine without a repository. Every case
begins when the incident is open and no step runs, and first checks for a while that the
loop doesn't end. On master it ends there.

| # | Test | Assertion |
|---|---|---|
| T-1 | retry, and the step succeeds | the instance completes; the step has run twice |
| T-2 | resolve, with a human task behind the step | the step has run once; the instance completes only when the task is done |
| T-3 | cancel with an open incident, and after *give up* | the instance is terminated; the step has run once |
| T-4 | *give up*, then a retry | the retry is refused because the incident is closed; the instance is still active |
| T-5 | the engine stops while the incident is open | the loop of the instance ends |
| T-6 | in `internal/instance`: the context is canceled on the goroutine of the loop, while it reports the failure of the last track; without a retry, and with one that is scheduled for an hour later | the loop ends without another event |

T-6 is there for `drainCancel`. T-1 to T-4 fail on master with the error of §1. T-3 replaces
`TestCancelWithoutARepositorySaysItCannotReachTheInstance`, and T-1 replaces
`TestIncidentOpOnVolatileParkedInstance`. Tests of `internal/instance` that wait for the end
of the loop with an open incident give their instance a record now. With a repository the instance
leaves memory as before: `TestCancelOfAnInstanceThatWaitsForAnOperator`.

### §4.2 The gate

`make ci` passes, judged by `.ci/last-run.json`.

---

## §5 Prevention

The comment of the new condition names the reason, ADR-036 §2.2.

---

## §6 Regressions and side effects

- Without a repository an instance with an open incident or a dead letter keeps its loop,
  one goroutine, until the last of them is resolved or overtaken, the instance is canceled
  or the engine stops. After *give up* only the last two are left.
- A host that waits for such an instance waits as long. It did before too: the instance
  never ended.
- The boundary events of the failed step can fire while its incident is open. *Give up*
  disarms them, as before.
- Rollback: revert the commit.

---

## §7 Related

- FIX-055, FIX-057 and FIX-058: the other fixes of this branch.

---

## §8 Implementation summary

| Stage | Commit | Scope |
|---|---|---|
| Document | `8d82c83e` | this document, ADR-036 §2.2 |
| Code | `5f841aa3` | `goesOn`, the guides, T-1 to T-6 |
| Review | `65255d48` | the comment of `InstanceHandle.Cancel`, a sentence of the changelog that this change made untrue |

The work follows §3.

**Backlog:** none.

---

## §9 Open questions

None.
