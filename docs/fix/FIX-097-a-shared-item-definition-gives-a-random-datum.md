# FIX-097 «Two data of a node with one item definition: a random one is found»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-messages` (the review of ADR-025, issue #418).
**Paired doc:** FIX-067 (the item definition of an iteration's item).
**Upstream:** ADR-010 v.4 §2.1; ADR-025 v.5.1 §2.6, §2.9.2.

**Grounded in (internal artifacts):**
- `internal/scope/frame.go`: `GetDataByID`, `lookup`, `BindLocal`, `Inputs`, `Outputs`.

---

## §1 Symptoms

A node has two data with one item definition, for example two properties, or a property and the input item of its
iteration. An operation or a message that takes its value by the id of that definition gets now the one, now the other.

---

## §2 Root cause analysis

A frame keeps its inputs, outputs, properties and stored values in maps, and `lookup` goes through a map. Go gives a
map no order. ADR-010 §2.1 wants the order of declaration. `Inputs` and `Outputs` list a map too, so an output that is
filled by an item definition was chosen in the same way.

What `BindLocal` gives, the values of an iteration, lay in the map of the properties. ADR-010 says nothing of their
place. FIX-067 lets the model choose the definition of the input item, so it can now be the same as that of a property.

**Not caught:** no test had two data with one definition in a frame.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Decision |
|---|---|
| A. Each kind of data in a frame remembers the order of its declaration; the values of an iteration come after the properties | chosen: ADR-010 §2.1; a property already hides such a value by name |
| B. The values of an iteration come first | rejected: a lookup by id and one by name would find different data |
| C. Refuse two data with one definition | rejected: ADR-010 §2.1 allows it |

### §3.2 Changes by file

- `internal/scope/group.go` (new): the data of one kind, with their order. A repeated name keeps its place.
- `internal/scope/frame.go`: the maps become groups; what `BindLocal` gives has a group of its own behind the properties.
- `docs/guides/iteration/multi-instance.md`: which datum is found.

### §3.3 What the merge with master changes in FIX-067

FIX-067 gave an item without a definition a new id for every iteration. FIX-096 has decided that the values of an
iteration have their names as ids. Both hold: the item has the id of the definition that the model gives, and
otherwise its name (ADR-025 §2.9.2). So a message whose item has the id `order` finds the item `order` without the option.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | seven data with one definition as inputs, properties, values of an iteration, stored values and outputs; a property beside a value of an iteration; a name stored twice | the first declared one is found |
| T-2 | an iteration in every shape, with and without a definition of the model | the item is found by the id of the definition, or by its name |

---

## §5 Prevention

The groups have no way to be read without their order.

---

## §6 Regressions and side effects

A model with two data of one definition in a node gets always the same one now. The data of an execution are committed
in the order of declaration too.

---

## §7 Related

FIX-067, FIX-096.

---

## §8 Implementation summary

| Stage | Commit | Scope |
|---|---|---|
| Documents and code | the commit that adds this document | the order of the data in a frame; T-1, T-2 |

---

## §9 Open questions

None.
