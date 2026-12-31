# FIX-068 «A datum loses the id of its item definition when the instance comes back»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-messages` (found by the review of FIX-067).
**Paired doc:** ADR-033 v.9 (Draft), completed by this fix.
**Upstream:** ADR-033 v.9 §2.1, item 3; ADR-010 v.4 §2.1.

**Grounded in (internal artifacts):**
- `internal/instance/checkpoint/codec.go`: `EncodeData`, `DecodeData`, `datum`;
  `internal/instance/checkpoint/decode.go`: `wrapDatum`; `internal/instance/restore.go`:
  `restoreScopes`.

---

## §1 Symptoms

A process waits, for example at a User Task, and the engine has a repository. The instance leaves memory
and comes back. An operation behind the wait takes a datum by the id of its item definition:

```
GetDataByID: no data with ItemDefinition id "order_in" visible from "/rv/sp-bd-0"
```

Without a repository the same process works. The lookup by the name works in both cases.

---

## §2 Root Cause Analysis

- `EncodeData` writes the name, the state and the value of a datum. `wrapDatum` makes an item definition
  for the value with a new generated id.
- `restoreScopes` puts the restored data over those that the model gives, so a property of the process
  loses its id too, and not only what a step has written.
- **Not caught:** the tests of the codec compared the name, the state and the value. The tests with an
  input message ran without a repository, or had no wait before the operation.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The record keeps the id | holds for every datum, whoever has written it | the record grows by an id for each datum | chosen |
| B. The restore takes the id from the model | the record stays as it is | the model knows the properties only, not the item of an iteration or the payload of a message | rejected |

### §3.2 Changes by file

#### §3.2.1 `internal/instance/checkpoint`: `codec.go`, `decode.go`

`datum` gets the field `item`. `wrapDatum` makes the definition with this id. Without the field, in a
record of an earlier engine, the id is generated as before. The scopes, the snapshots of the
compensation ledger and the data of an incident go through the same functions.

The number of the schema stays 8: no engine with it has been released.

#### §3.2.2 ADR-033 and CHANGELOG

§2.1, item 3, names the id.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | an operation behind a User Task, with a repository; the datum is a property of the process, or the item of an iteration | it is found by the id after the instance has come back |
| T-2 | a datum of a record without the id | it is read, and its definition has a generated id |

T-1 is in `pkg/thresher/item_definition_test.go`, T-2 in `internal/instance/checkpoint/codec_test.go`,
where every round trip compares the id as well.

The landing needs `make ci` to pass, judged by `.ci/last-run.json`; it runs every example.

---

## §5 Prevention

The round trip of the codec compares every property of a datum by which something looks for it.

---

## §6 Regressions and side effects

- A record is longer by the id of each datum.
- An instance that an earlier engine has recorded stays without the ids until the data are written again.
- Rollback: an engine without this fix ignores the field.

---

## §7 Related

- FIX-067: the item of an iteration gets a definition of the model.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Document, code | `5f8b16ed` | T-1, T-2 |

### §8.2 Where the work differs from the first draft

Nowhere.

---

## §9 Open questions

None.
