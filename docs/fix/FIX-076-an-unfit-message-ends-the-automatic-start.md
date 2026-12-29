# FIX-076 «One unfit message ends the automatic start of a process»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/engine-start` (issues #429, #439, #438; the branch holds FIX-073 to FIX-076).
**Paired doc:** ADR-015 v.2 (Draft), changed by this fix.
**Upstream:** ADR-015 v.2 §2.2; ADR-006 v.8 §2.5.

**Grounded in (internal artifacts):**
- `pkg/thresher/instance_starter.go`: `ProcessEvent`; `internal/eventproc/eventhub/waiters/message.go`:
  `processMessageEvent`.

---

## §1 Symptoms

A message comes from which the correlation key of a process can't be read. The log says
`message waiter terminally failed`. From then on no message starts an instance of this process, until
the engine is restarted or the process is registered again.

---

## §2 Root Cause Analysis

- `ProcessEvent` of the starter returns the error of the launch. For the waiter an error of its
  processor is final: it marks itself failed, and the hub removes it.
- **Not caught:** the tests of a failed launch call the starter directly, without the waiter.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The starter reports the failure, drops the event and goes on | one bad message costs one message | the message is lost, with an error in the log | chosen |
| B. Give the message back to the broker | nothing is lost | the same starter gets it again at once, for ever | rejected |
| C. The waiter survives any error of a processor | one place | it would hide a defect of an instance that waits | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/thresher/instance_starter.go`

`ProcessEvent` logs an error with the process, the start node, the event and the cause, and returns
nil.

#### §3.2.2 ADR-015, the guide `operating/correlation.md` and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | a message on which the expression of the key fails, then a good one | an error in the log with the cause; the good one starts an instance |
| T-2 | a signal that doesn't fill a required input of one of two processes | the other process starts, the thrower goes on, and the next signal reaches both |

### §4.2 The gate

As FIX-073 §4.2.

---

## §5 Prevention

ADR-015 v.2 §2.2 states it for every starter.

---

## §6 Regressions and side effects

- The log has another text for such a failure.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-074: when a starter gives an event back.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `6cc2639d` | the documents |
| 2 | `9c26f98f` | T-1 and T-2 |
| 3 | `38788228` | the findings of the review of the documents |
| 4 | the commit of this section | this section |

### §8.2 Empirical findings

An internal agent that hadn't written the change reviewed the documents, and another one the code. No
external reviewer was available. The repairs of stage 4 haven't been reviewed again.

- A probe with the old code proved the defect before the repair.
- A message without a value for the key isn't unfit: only an expression that fails is.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
