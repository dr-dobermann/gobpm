# FIX-074 «A paused engine starts instances from messages»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/engine-start` (issues #429, #439, #438; the branch holds FIX-073 to FIX-076).
**Paired doc:** ADR-013 v.3 and ADR-015 v.2 (Draft), changed by this fix.
**Upstream:** ADR-013 v.3 §2.5; ADR-015 v.2 §2.2.

**Grounded in (internal artifacts):**
- `pkg/thresher/thresher.go`: `UpdateState`, `UnregisterEvent`, `launchInstanceFromEvent`;
  `internal/instance/eventproducer.go`: `unregisterEvent`.

---

## §1 Symptoms

1. The engine is paused. `StartProcess` is refused, but a message or a signal starts an instance.
2. An instance leaves a wait while the engine is paused, by a cancel for example. Its subscription
   stays, and later takes a message that is meant for another instance (FIX-069 for a paused engine).
3. `Shutdown` meets a pause of another goroutine. It returns nil, and the engine isn't stopped.

---

## §2 Root Cause Analysis

- The pause changes the state, and the starters don't look at it.
- `Shutdown` changes the state it has read. If that has changed meanwhile, it takes the engine for
  stopped by someone else.
- `UnregisterEvent` is refused unless the engine is `Started`, as the calls are that begin something.
- **Not caught:** the tests of the pause look at the state only.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. Withdraw the starters' subscriptions at the pause, and subscribe the latest versions when the engine goes on | the messages wait where they wait for any absent subscriber | a signal passes unheard | chosen |
| B. Keep the subscriptions and hold the events in memory | signals are kept too | an unbounded queue in memory that a stop loses | rejected |
| C. Refuse each event | simple | the message is lost | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/thresher/starters.go` (new), `thresher.go`

`UpdateState` withdraws the starters after `Paused` and subscribes them for `Started`. If they can't
be subscribed, the engine stays paused and the error is returned. A subscription that can't be
withdrawn is reported by the error too, but the engine is paused. The engine is `Started` only when all
starters have subscribed; a message that comes to one of them before waits for the outcome. One call
of `UpdateState` runs at a time, and another one is refused, because a lock would be held while the
broker subscribes (ADR-002 v.5 §4.8).

#### §3.2.2 `pkg/thresher/instance_starter.go`

A starter that gets an event while the engine is paused or stops doesn't take it
(`eventproc.ErrNotTaken`), and the broker has the message again.

#### §3.2.3 `pkg/thresher/thresher.go`, `UnregisterEvent` and `Shutdown`

A paused engine lets a wait be given up. `Shutdown` tries again if the state has changed between its
two steps.

#### §3.2.4 ADR-013, ADR-015, the guide `concepts/engine.md` and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | a message comes to a paused engine | no instance; one after the engine goes on |
| T-2 | a message is being delivered to a starter at the moment of the pause | as T-1 |
| T-3 | a signal is thrown while the engine is paused | the throw is refused, no instance |
| T-4 | a version is registered or removed while the engine is paused | after it goes on, the latest version starts, once |
| T-5 | a starter can't be subscribed when the engine goes on | an error, the engine is paused, and nothing has started; the next attempt succeeds |
| T-6 | an instance that waits for a message is canceled while the engine is paused | the message goes to the next instance |
| T-7 | an engine stops while a start message is delivered | the message is with the broker |
| T-8 | `Shutdown` and pauses run at once | the engine is stopped when `Shutdown` returns |
| T-9 | an instance of a paused engine begins a wait, a throw or a call | `InvalidState` |
| T-10 | the broker calls `UpdateState` while it is asked to subscribe | `InvalidState`, no hang |

### §4.2 The gate

As FIX-073 §4.2.

---

## §5 Prevention

ADR-015 v.2 §2.2 says when a starter works. The end of a wait is never refused.

---

## §6 Regressions and side effects

- Rollback: nothing stored changes.

---

## §7 Related

- FIX-069: a subscription ends with its wait. FIX-079: all messages of a pause are served.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `6cc2639d` | the documents |
| 2 | `9c26f98f` | the pause; T-1 to T-9 |
| 3 | `38788228` | the findings of the review of the documents |
| 4 | `e235f722` | the findings of the review of the code; T-5 for several start events, T-10 |
| 5 | the commit of this section | this section |

### §8.2 Empirical findings

An internal agent that hadn't written the change reviewed the documents, and another one the code. No
external reviewer was available. The repairs of stage 4 haven't been reviewed again.

- **A resumption that failed had started instances already**: the first start event was subscribed
  before the second one failed. Nothing starts now until all are subscribed.
- **`UpdateState` held a lock while the broker of the host was called.** A second call is refused now
  instead of waiting.
- `Shutdown` and a pause at the same moment could leave the engine paused after `Shutdown` had returned.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
