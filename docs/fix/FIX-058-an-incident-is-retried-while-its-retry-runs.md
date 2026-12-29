# FIX-058 «An incident is retried while its retry runs»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-29.
**Author:** Ruslan Gabitov.
**Branch:** `fix/stuck-instances` (issues #444, #440, #411 and #447, each with its own FIX).
**Paired doc:** none.
**Upstream:** ADR-036 v.2 §2.3, §2.6.

**Grounded in (internal artifacts):**
- `internal/instance/incident.go`: `handleIncidentRequest`, `retryIncident`,
  `raiseIncident`, the field `attempting`.
- `internal/instance/scope_runtime.go`: `adoptRestoredScopes`.

---

## §1 Symptoms

An operator retries an incident, and the step takes a while. A second `RetryIncident`, from
the same operator or another one, is accepted, and the step runs twice at the same time. A
payment is made twice. `ResolveIncident` is accepted too: the process goes on behind the
step while the step still runs (#447).

---

## §2 Root Cause Analysis

- **§2.1** An incident stays open while its retry runs (ADR-036 v.2 §2.3).
  `handleIncidentRequest` asks only whether it is open, so every operation passes.
- **§2.2** ADR-036 didn't say what an operation does then. FIX-052 found the question and
  made only the count of the scope right for it, its T-7.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The three operations are refused while a retry runs | no step runs twice; one rule for all operations | the operator can't give up a step that hangs, and cancels the instance instead | chosen |
| B. An operation cancels the running retry first | the operator always gets their way | a canceled step may have had its effect already, and the next one repeats it | rejected |
| C. Only a second retry is refused | the smallest change | *resolve* beside a running step continues the process twice when the step succeeds | rejected |

### §3.2 Changes by file

#### §3.2.1 `docs/design/ADR-036-incidents-and-fault-tolerance.md`

§2.3 gets the rule. The document is a Draft, so the version stays.

#### §3.2.2 `internal/instance/incident.go`

`handleIncidentRequest` refuses an operation on an incident whose `attempting` is set, with
an error of the class `errs.InvalidState` that names the incident and says that a retry
runs. `attempting` is set by `retryIncident`, for a scheduled retry too, is cleared when
the attempt fails, and is set again after a restart when the track of the attempt has come
back (`adoptRestoredScopes`). That happens before the request which brought the instance
back is served. `New` and `Restore` give every instance a data plane, so none is left out.

#### §3.2.3 The guide *Incidents* and the comments of `RetryIncident`, `ResolveIncident`, `DropIncident`

They name the refusal.

#### §3.2.4 `CHANGELOG.md`

One entry under *Fixed*.

---

## §4 Verification

### §4.1 Regression tests

In `pkg/thresher/incident_running_retry_test.go`. The retried step waits until the test
lets it go.

| # | Test | Assertion |
|---|---|---|
| T-1 | retry, resolve and give up while the retry runs | each is refused with `errs.InvalidState`; the step has run once more, not twice |
| T-2 | the step is let go and succeeds | the incident is resolved, and the instance completes once |
| T-3 | the step fails again | the incident is open, and a retry is accepted |
| T-4 | a scheduled retry that its deadline starts | the operations are refused while it runs |
| T-5 | another engine takes the instance over while the retry waits for a human | the operations are refused there; the human ends the step, and the instance completes |
| T-6 | cancel while the retry runs | the instance is terminated |
| T-7 | an operator retries before the deadline of a scheduled retry | accepted; the step is held, the deadline passes, and nothing else starts |

T-1, T-4 and T-5 fail on master. FIX-052 T-7 retried twice on purpose; that can't happen any
more, and its test is replaced by T-1 and T-3 in a Sub-Process.

### §4.2 The gate

`make ci` passes, judged by `.ci/last-run.json`.

---

## §5 Prevention

The check stands in the one place through which every operation passes, so a new operation
is refused as well.

---

## §6 Regressions and side effects

- A host that sent *retry* twice gets an error for the second one. The first goes on.
- An operator can end a retry that hangs only by canceling the instance. An interrupting
  boundary of the step still ends it and closes the incident as overtaken; FIX-052 T-1
  covers that.
- Rollback: revert the commit.

---

## §7 Related

- FIX-052, which named the question.
- FIX-055, FIX-056 and FIX-057: the other fixes of this branch.

---

## §8 Implementation summary

| Stage | Commit | Scope |
|---|---|---|
| Document | `8d82c83e` | this document, ADR-036 §2.3 and §2.6 |
| Code | `10aaae6f` | the refusal, the guide, T-1 to T-7 |
| Review | `65255d48` | T-6 cancels a step that waits for its context; the guide says when `Cancel` waits |

The work follows §3.

**Backlog:** none.

---

## §9 Open questions

None.
