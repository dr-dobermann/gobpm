# FIX-091 «The result of an iteration is that of another one»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/joins-per-scope` (issue #450).
**Paired doc:** none.
**Upstream:** ADR-025 v.5.1 §2.6.1.

**Grounded in (internal artifacts):**
- `internal/scope/frame.go`: `Frame.lookup`; `internal/instance/result_assembly.go`:
  `resultAssembly.take`, `keyed`; `internal/instance/activity_exec.go`: `iterationOutputs.take`;
  `internal/instance/track.go`: `finalizeNodeExecution`.

---

## §1 Symptoms

A Service Task declares the output `result` over the item `item` and runs three times. The runs give
1, 2 and 3. The declared results of the activity are read behind it:

| Activity | Expected | Read |
|---|---|---|
| Standard Loop with `WithLoopResultArray` | `[1 2 3]` | `[nil 1 2]` |
| parallel Multi-Instance with `WithOutputCollection` | 1, 2, 3 in any order | `[2 1 nil]` in one run, `[nil 1 2]` in another |
| sequential Multi-Instance with `WithOutputCollection` | `[1 2 3]` | `[1 2 3]` |

There is no error. If the output has a value from the beginning (`ReadyDataState`), it isn't filled,
as ADR-011 v.13 §2.2 says; that isn't the defect.

---

## §2 Root cause analysis

The result of an iteration is read from its frame before the frame is committed. `Frame.lookup` leaves
the outputs out on purpose: while the node runs and its outputs are being filled, an output is only
written to, and finding it would hide the data that fills it. The name of the output is then looked
for in the enclosing scope, where an earlier iteration has left its own value, or nothing.

A sequential Multi-Instance reads the result after the commit and isn't affected. A result whose
name is the id of its item is found among the values that the operation has put into the frame. All tests of the
declared results gave the two the same name.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Decision |
|---|---|
| A. Read the results after the commit | rejected: the next commit of a parallel iteration can replace the value first |
| B. Look into the outputs in `take` only | rejected: the key of a map is an expression over the same frame and would still see the old value |
| C. After the outputs are filled, the frame shows them first | chosen |

### §3.2 Changes by file

#### §3.2.1 `internal/scope/frame.go`

`ShowOutputs` marks the end of the node's work on its frame. From then on `lookup` begins with the outputs that
are `Ready`.

#### §3.2.2 `internal/instance/track.go`

`finalizeNodeExecution` calls it after the outputs are filled and before the result is taken.

---

## §4 Verification

| # | Test | What it proves |
|---|---|---|
| T-1 | `TestTheResultOfAnIterationIsItsOwnOutput` in `pkg/thresher/iteration_output_test.go`: a loop, a sequential and a parallel Multi-Instance, and a map for the loop and the parallel one | every iteration gives its own output, and the key of a map is computed from it |

Without §3.2.1 four of the five cases fail; the sequential Multi-Instance passes, as before.

---

## §5 Prevention

A test of a declared output gives the parameter another name than the id of its item: with one name
for both, the frame finds the value on another way.

---

## §6 Regressions / side-effects

Only an activity with a declared result strategy sees the difference. Its results are now those of its iterations.
A model that relied on the shifted ones changes.

---

## §7 Related

FIX-089: the defect was found while its test was reviewed.

---

## §8 Implementation summary

As described.

---

## §9 Open questions

None.
