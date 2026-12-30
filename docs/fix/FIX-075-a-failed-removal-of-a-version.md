# FIX-075 «A failed removal of a version can't be repeated»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/engine-start` (issues #429, #439, #438; the branch holds FIX-073 to FIX-076).
**Paired doc:** ADR-019 v.2 (Draft), changed by this fix.
**Upstream:** ADR-019 v.2 §2.5; ADR-013 v.3 §2.5.

**Grounded in (internal artifacts):**
- `pkg/thresher/thresher.go`: `UnregisterVersion`, `UnregisterProcess`; `pkg/thresher/locked.go`:
  `removeVersionLocked`, `removeKeyLocked`.

---

## §1 Symptoms

1. `UnregisterVersion` returns an error of the event hub. The version is out of the registry, and its
   starters still start instances of it. A second call says that the version isn't registered.
2. The previous version can't be promoted. The key has no automatic start any more, and nothing can
   repeat the promotion.
3. `UnregisterProcess` has the first symptom too.
4. A version is removed from a paused engine. Its starters stay.

---

## §2 Root Cause Analysis

- Both functions change the registry first and the subscriptions after it.
- The subscriptions are changed only if the state is `Started`.
- **Not caught:** the tests checked that the error comes, and not what is left.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. Move the subscriptions first, then change the registry; put them back if that fails | a failed call changes nothing | a short time without a subscriber, as before | chosen |
| B. Change the registry first and put the version back on an error | — | another call sees the version vanish and come back | rejected |
| C. Remove the version whatever happens, and report the starters | the version is gone | a starter that can't be withdrawn starts instances of a version that isn't there | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/thresher/thresher.go`

`UnregisterVersion` and `UnregisterProcess` withdraw the starters, subscribe those of the version that
is the latest next, and then change the registry. A starter that the hub doesn't know any more is
withdrawn already. The fact `Unregistered` comes when the version is removed.

#### §3.2.2 `pkg/thresher/locked.go`

`versionAfterLocked` tells which version would be the latest, without a change.

#### §3.2.3 ADR-019, the guide `operating/registering-and-versioning.md` and CHANGELOG

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | the starters of the version can't be withdrawn, once | an error; the version is registered and starts instances; the second call removes it |
| T-2 | the previous version can't be subscribed, once | as T-1, and the second call promotes |
| T-3 | T-1 for `UnregisterProcess` | as T-1 |
| T-4 | the hub doesn't know the starter any more | the version is removed |

The paused engine is T-4 of FIX-074.

### §4.2 The gate

As FIX-073 §4.2.

---

## §5 Prevention

ADR-019 v.2 §2.5 has the rule for a registration and for both removals.

---

## §6 Regressions and side effects

- A removal that fails leaves the version registered, where it was gone before.
- Rollback: nothing stored changes.

---

## §7 Related

- FIX-074: the starters of a paused engine.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| 1 | `6cc2639d` | the documents |
| 2 | `9c26f98f` | the removal; T-1 to T-4 |
| 3 | `38788228` | the findings of the review of the documents |
| 4 | the commit of this section | this section |

### §8.2 Empirical findings

An internal agent that hadn't written the change reviewed the documents, and another one the code. No
external reviewer was available. The repairs of stage 4 haven't been reviewed again.

- A failed registration uses up its version number, because the version is recorded first. The
  documents say it now.
- The lock of one process key is held while its start events are changed. ADR-002 v.5 §4.8 names it as an
  exception.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
