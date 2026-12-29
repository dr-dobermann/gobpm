# FIX-055 «An instance with a required input can't be restored»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-29.
**Author:** Ruslan Gabitov.
**Branch:** `fix/stuck-instances` (issues #444, #440, #411 and #447, each with its own FIX).
**Paired doc:** none.
**Upstream:** ADR-040 v.3 §2.2, §2.9; ADR-013 v.3 §2.6; ADR-033 v.8 §2.5, §2.8; ADR-007
v.2.4 §2.3.

**Grounded in (internal artifacts):**
- `internal/instance/instance.go`: `New`, `seedInitialData`; `io_contract.go`:
  `bindContract`; `activation.go`: `announceCreated`; `restore.go`: `Restore`,
  `restoreFrom`, `restoreScopes`.
- `pkg/thresher/revive.go`: `rebuild`, `revive`.

---

## §1 Symptoms

A process declares a required input `amount`, is launched with a value and waits at a
timer. The engine has a repository. Both cases happen in every run on master
(`a03d65b8`).

### §1.1 The instance doesn't come back

| What brings it back | What happens |
|---|---|
| the timer fires, and the instance has left memory | `InstanceState Failed reason=wake` |
| another engine takes it over after a crash | `InstanceState Failed reason=recovery` |
| another engine takes over its caller, which waits in a Call Activity | `InstanceState Failed reason=recovery` for the caller; neither comes back |

The error is the same each time:

```
the instance "8574060419128676130" doesn't rebuild
process "contract-wake": required input "amount" is unbound at launch
```

The step after the timer never runs. The record stays active, so each engine that starts
later tries again and fails again. The same process without the input comes back.

### §1.2 A restored instance is reported as created again

An observer gets a second `InstanceState Created` for an instance that comes back, with a
contract or without. A host that counts the started instances by this fact counts one of
them twice.

---

## §2 Root Cause Analysis

- **§2.1** `Restore` builds the instance with `New`, the constructor of a launch, and fills
  it from the record afterwards (`restoreFrom`). `New` runs `seedInitialData`, and that
  calls `bindContract`, which looks for the inputs in the data that the launch delivered. A
  restore delivers none: the values are in the record and are committed later, by
  `restoreScopes`. So the first required input refuses. ADR-040 v.3 §2.9, item 3, says that
  a restore never binds again.
- **§2.2** `New` calls `announceCreated` after `seedInitialData` in every case. It asks
  `cfg.restoredID` only before `createTracks`.
- **Not caught:** the tests of a contract (`process_io_test.go`, `io_contract_test.go`)
  restore nothing, and no process in the tests of a wake or a recovery declares an input.
  No test counts `Created`.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. A restore gives the recorded values to `New` as delivered data | `New` stays as it is | it binds again, which ADR-040 forbids: the process may have changed the value, and the root scope holds more than the inputs, so the contract would refuse the rest | rejected |
| B. `bindContract` leaves out the check of a required input when the instance is restored | one line | the binding still runs at a restore, and `Created` needs a condition of its own | rejected |
| C. `New` does what belongs to a launch in one place, and only for a launch | one condition for the seed, the contract, `Created` and the first tracks | three neighbouring steps of `New` move | chosen |
| D. A constructor of its own for a restore | no condition at all | most of `New` is the same for both, and the two copies would drift apart | rejected |

### §3.2 Changes by file

#### §3.2.1 `docs/design/ADR-013-instance-observability.md`

No document says how often `Created` is reported, and an observer sees it. ADR-013 is a
Draft, so §2.6 gets the rule without a new version:

> An instance reports `Created` once, when it is launched. An instance that is rebuilt from
> its durable record reports `Hydrated` or `Recovered` instead.

#### §3.2.2 `internal/instance/instance.go`

`New` asks `cfg.restoredID` once. For a launch, a new method `launch` runs the steps that
stand in `New` today, in the same order: `seedInitialData`, `announceCreated`, the
conversation key, `createTracks`. For a restore `New` runs none of them: the record gives
the data, the keys and the tracks.

The conversation key is a part of it because a restore has none to give: `Restore` passes
no `withConversationKey`, and `restoreFrom` brings the recorded keys.

#### §3.2.3 `CHANGELOG.md`

Two entries under *Fixed*.

---

## §4 Verification

### §4.1 Regression tests

In `pkg/thresher/contract_restore_test.go`. The process doubles `amount` before the timer
and copies it into its output after it. So the result shows whether the value of the scope
came back (42) or the one of the launch (21).

| # | Test | Assertion |
|---|---|---|
| T-1 | `TestAContractedInstanceWakes`: the timer wakes the instance | it completes with the result 42; `Created` is reported once, `Hydrated` once |
| T-2 | `TestAContractedInstanceRecovers`: another engine takes it over after the deadline | it completes there with the result 42; the second engine reports `Recovered` and no `Created` |
| T-3 | `TestACalledContractedInstanceRecovers`: the caller and the called instance come back | the caller completes and has read 42; the second engine reports `Recovered` for both and no `Created` |
| T-4 | T-1 with an optional input, once delivered and once not | the step after the timer finds the delivered value; the input that was not delivered is absent |
| T-5 | `TestARestoredInstanceIsCreatedOnce`: a process without a contract, one instance woken by its timer, another taken over by a second engine | both complete; `Created` is reported once from the launch to the end of the first; the second engine reports `Recovered` and no `Created` |

`Created` is counted when the observer has got `Completed`: an observer gets the facts in
the order of their reports, but later (ADR-013 v.3 §2.2). `Hydrated` and `Recovered` are
awaited on their own, because the engine reports them after it has started the instance
again, so `Completed` may come first.

T-1 to T-4 fail on master with the error of §1.1: the process of T-4 has the required input
beside the optional one. T-5 fails there on the second `Created`.

The refusals of a launch stay covered by `TestLaunchRefusesUnboundRequiredInput` and
`TestLaunchRefusesUndeclaredDatum`, and "no `Created` for a refused launch" by
`io_contract_test.go`.

### §4.2 The gate

`make ci` passes, judged by `.ci/last-run.json`.

---

## §5 Prevention

The steps of a launch stand in one method, so a step that is added there doesn't run at a
restore. Its comment says that `Restore` doesn't call it and why.

---

## §6 Regressions and side effects

- **An instance that is stuck now comes back** when an engine with this change starts: its
  record is active and complete. A timer whose deadline has passed fires at once.
- **`Created` comes once.** A host that took the second one for a sign of a return listens
  to `Hydrated` and `Recovered`, which are reported as before.
- No public signature and no record format changes.
- Rollback: revert the commit.

---

## §7 Related

- FIX-054, whose review found §1.1.
- #440, #411 and #447: the other fixes of this branch.

---

## §8 Implementation summary

| Stage | Commit | Scope |
|---|---|---|
| Document | `a8cc9934` | this document, ADR-013 |
| Code | `e78689d7` | the restore, the report of `Created`, T-1 to T-5 |

The work follows §3. Every state from which an instance comes back is covered: a wake, a
takeover, and a called instance.

**Backlog:** none.

---

## §9 Open questions

None.
