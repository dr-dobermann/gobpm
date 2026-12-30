# FIX-062 «An instance completes although a token waits at a Parallel join»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/join-rounds` (issues #451 and #452, each with its own FIX).
**Paired doc:** FIX-061.
**Upstream:** ADR-005 v.7 §2.4.1.

**Grounded in (internal artifacts):**
- `internal/instance/loop.go`: `evAwaiting`; `scope_runtime.go`: `completeScope`,
  `decScope`; `join_scopes.go`: `cancelLeftovers`.
- `pkg/model/gateways/parallel.go`: `ParallelGateway.Arrive`.

---

## §1 Symptoms

### §1.1 A step is left out, and the instance is `Completed`

A process forks into A and B. A goes to a Parallel join J. B comes to an exclusive split with
one flow to J and one to an End Event, and takes the second one. The step behind the join never
runs, and the instance ends as `Completed` without a word. The same happens inside a
Sub-Process.

### §1.2 A second token of one flow is lost

An Exclusive merge leads two tokens to a Parallel join by one flow before the other branch
comes. The join keeps the second one only. The first one waits for nobody, and a later token
of the other branch doesn't find it.

---

## §2 Root Cause Analysis

- **§1.1** A token that waits at a Parallel join has no goroutine and doesn't hold its scope:
  `evAwaiting` lowers the number of active tracks. The scope drains, and `cancelLeftovers`
  ends such a token quietly.
- **§1.2** `ParallelGateway.Arrive` replaces the track that is noted for the flow.
- **Not caught:** ADR-005 §3 said that such an instance waits. No test had such a model.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. When the scope has drained, a token at a Parallel join fails the instance | needs no walk; also finds Parallel joins that wait for each other, and surplus tokens | the error comes when the last branch has ended, not at once | chosen, ADR-005 v.7 §2.4.1 |
| B. Ask by the walk of §2.10 whether a token can still come | the error comes earlier in some cases | the walk errs toward waiting, so joins that block each other look possible to it, and A is needed all the same | rejected |
| C. Refuse such a model at registration | the earliest moment | whether a branch is taken is known only when it runs | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/instance`

Where a scope ends because its work is done (`completeScope`), and where the root has nothing
left that holds the instance, the loop looks for tokens in `AwaitingMerge` of that run of the
scope. Only a Parallel join leaves a token in this state. An open or a dead-lettered incident,
a child scope and a waiting event hold the scope, so this moment doesn't come before they are
over. The question comes before anything else that the end of the scope does: the iteration isn't
counted, no next pass begins, and the step behind the Sub-Process doesn't run. If there is such a
token, the instance ends as `Terminated` with one error and without an incident, as at a Complex
join that can't fire. For each such join, in the order of their ids, the error
names the node, the path of the scope and the incoming flows without a token:

`parallel join "J" in scope "/p/sp-1" can't fire: no token waits at flow "f2"`

A set that is complete fires at once, so at least one flow has no token then. Every other end
of a scope still drops the tokens quietly (`cancelLeftovers`). A token that was interrupted on its
way into the join is canceled before the scope is asked (`applyAwaiting`).

#### §3.2.2 `pkg/model/gateways/parallel.go`

`Arrive` keeps the tracks of a flow in the order of their coming and takes the first of each
when it fires, by the function of FIX-061 §3.2.1. What is left stays for the next firing. An
arrival brings one token, so it completes at most one set.

#### §3.2.3 The record

Tokens of one flow at a Parallel join are recorded as they are (FIX-060) and come again after
a restart, in the order of the track table. Which of them goes first changes the history
and, if one of them is trailing for a Complex join further on (FIX-061), which pair of tokens
stays trailing. FIX-060 already leaves out a leftover token of a closed scope in a record of an
earlier engine.

#### §3.2.4 Guides and CHANGELOG

`docs/guides/gateways/parallel.md`: what happens to a join that can't fire. `CHANGELOG.md`:
*Changed*, because an instance that ended as `Completed` fails now.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | §1.1 in the root, in a Sub-Process, in the first and in the second pass of a loop and in one of three parallel iterations; and a model whose tokens all pass by the join | the instance is `Terminated`, the error names the join, the scope and the flow, no incident is open, the step behind the Sub-Process doesn't run and no next pass begins; the last model completes |
| T-2 | two Parallel joins that wait for each other | the same, both are named |
| T-3 | §1.2 with one token of the other branch | the join fires once, then the instance fails: a token is left |
| T-4 | §1.2 with two tokens of the other branch | the step runs twice, the instance completes |
| T-5 | a token waits at the join of a Sub-Process, and the Sub-Process is ended by Terminate, by an Error that a boundary event catches, by Cancel of a Transaction, by a completion condition or by an interrupting boundary event | no error of the join; the process goes on by the flow of the Sub-Process or by that of its boundary event |
| T-6 | the first or the second of two tokens of one flow is withdrawn | the other one still counts, the withdrawn one doesn't |
| T-7 | a restart with two tokens of one flow at the join, and one or two on the way by the other flow | T-3 and T-4 as without a restart |
| T-8 | a token waits at the join, and the other branch has an open or a dead-lettered incident | the instance goes on waiting; after a retry it completes if the branch comes to the join, and fails if it goes elsewhere |
| T-9 | a token waits at the join, and an interrupting Event Sub-Process starts in that scope | the token is withdrawn, the handler runs, the scope completes without an error |

T-1, T-3 and T-4 fail on master.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example.

---

## §5 Prevention

The end of a scope asks for the tokens that no goroutine speaks for. The joins take a token out of
their state in one function only (FIX-061 §3.2.1), so none of them can drop a second one again.

### Known limits

- A scope that something else holds doesn't come to this check. A token at an Inclusive or a
  Complex join waits for the one that is left at a Parallel join before it, because nothing
  tells it that this one can't go on, and both wait for good.

---

## §6 Regressions and side effects

- A model that leaves a branch before a Parallel join at which another token waits ends as
  `Terminated` with an error and not as `Completed`. If the branch has to come, the author
  repairs its way to the join; if it may stay away, an Inclusive join is the right one.
- Rollback: together with FIX-061, see there in §6.

---

## §7 Related

- FIX-059 §2.7 cancels the leftover tokens; this document says when that is an error.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Documents | `6f40936f` | ADR-005 v.7, this document |
| The check | `20a8ac38` | `leftAtJoins`, the end of a scope and of an iteration; T-1 to T-8 |
| Review | `5a69f9dd` | an interrupted token isn't counted as left; T-9 |

### §8.2 Where the work differs from the first draft

**An interrupted token looked like one that is left.** The loop closed the scope before it had
taken the interrupted token off its join, so an interruption could end in this error. The order
is reversed.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
