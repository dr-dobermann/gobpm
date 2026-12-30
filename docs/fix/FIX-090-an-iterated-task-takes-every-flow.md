# FIX-090 «A task that iterates takes every outgoing flow»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/joins-per-scope` (issue #450).
**Paired doc:** none.
**Upstream:** ADR-005 v.7 §2.13, ADR-025 v.5.1 §2.2, §2.3.

**Grounded in (internal artifacts):**
- `internal/instance/activity_exec.go`: `iterDecorator.run`, `finishParallel`, `exitFlows`;
  `std_loop.go`: `loopDecorator.exitFlows`; `pkg/model/activities/flowselect.go`:
  `selectOutgoing`.

---

## §1 Symptoms

A task has two outgoing flows with conditions and a default flow. As a plain task it takes the
flows whose conditions are true. The same task takes all three, whatever the conditions say, if

- it is a parallel Multi-Instance,
- it is a Multi-Instance with no iteration,
- it is a Standard Loop whose condition is false before the first pass.

A sequential Multi-Instance chooses, but by the answer of its last iteration. The conditions are
evaluated in every iteration, before the activity has published its results. A condition over
such a result therefore fails, or reads an older value.

---

## §2 Root cause analysis

A task chooses its flows in its own `Exec` (`selectOutgoing`). The exits of an iterated task
don't run the node again, since each run is an iteration. They returned `node.Outgoing()`,
which is every flow, or what the last pass had answered. The comment at the exit of the loop
said that such a task has no conditional flows; nothing refuses them.

ADR-005 v.6 introduced the rule in §2.13 and said nothing of activities that iterate. The test of
the rule, `TestActivityConditionalFlowsE2E` in `activity_flows_test.go`, has a plain task only.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The activity chooses once, after its iterations | one rule for all kinds; the conditions see the results | an iteration must know that it doesn't choose | chosen |
| B. Take the answer of the last iteration | no new call | no answer without iterations; the results aren't published yet; parallel iterations have no last one | rejected |
| C. Refuse conditions on the flows of an iterated task | simple | the standard allows them (BPMN §13.3.1) | rejected |

### §3.2 Changes by file

#### §3.2.1 `pkg/model/activities/flowselect.go`

`SelectOutgoing` lets the engine ask an activity for its flows without running it. Within an
iteration `selectOutgoing` returns all flows and evaluates nothing; the environment says so
(`ForIteration`), and the caller drops the answer.

#### §3.2.2 `internal/instance/activity_exec.go`, `std_loop.go`

All exits of an iterated task call `chooseFlows`: it opens a frame in the scope of the activity,
after the results are published, and asks the activity. An iterated Sub-Process chooses as
before, when its node runs on the exit.

#### §3.2.3 `internal/instance/execenv.go`, `track.go`

The environment of a node knows whether the node runs for an iteration.

---

## §4 Verification

| # | Test | What it proves |
|---|---|---|
| T-1 | `TestAnIteratedActivityChoosesItsFlowsOnce` in `pkg/thresher/activity_flows_test.go` | loop, sequential and parallel Multi-Instance, each with three iterations and with none: two true conditions, one, none |
| T-2 | `TestAnIterationAsksNoCondition`, the same file | three iterations of a loop, a sequential and a parallel Multi-Instance: the condition is evaluated once and sees the published results |
| T-3 | `TestAnActivityChoosesForItsIterations` in `pkg/model/activities/flowselect_test.go` | the two ways to ask an activity, and the checks of the parameters |

Each exit was put back to the old code, and T-1 failed for its kinds. Without the mark of an
iteration T-2 fails.

---

## §5 Prevention

ADR-005 v.7 §2.13 now says what an activity with iterations does, and also one with none.

---

## §6 Regressions and side effects

- A process whose iterated task has conditions on its flows takes fewer flows than before. If none
  is true and there is no default flow, the activity fails, as a plain one does.
- A condition that reads the output collection of a Multi-Instance without iterations fails, because
  such an activity publishes nothing.
- Rollback: revert the commit.

---

## §7 Related

- FIX-089: found in the same review.

---

## §8 Implementation summary

As in §3. Nothing differs from the draft.

### §8.3 Backlog

None.

---

## §9 Open questions

None.
