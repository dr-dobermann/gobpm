# FIX-061 «An Inclusive or a Complex join works only once in a cycle of sequence flows»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/join-rounds` (issues #451 and #452, each with its own FIX).
**Paired doc:** FIX-062.
**Upstream:** ADR-005 v.7 §2.10, §2.10.1, §2.11; ADR-033 v.9 §2.1, §2.10; FIX-059 §3.2.4; FIX-060.

**Grounded in (internal artifacts):**
- `pkg/exec/exec.go`: `SynchronizingJoin`, `FiringJoin`, `ReachabilityJoin`,
  `ActivationJoin`; `pkg/model/gateways/joinscopes.go`: `joinState`, `firingScopes`.
- `internal/instance/track.go`: `synchronize`, `synchronizeActivation`; `loop.go`:
  `recheckJoins`, `recheckJoin`, `fireOrJoin`, `applyMerged`, `spawn`; `join_record.go`.

---

## §1 Symptoms

A process forks into A and B, joins them, runs the step C and goes back to the fork until C
has run three times. Measured on master (`5ba7de92`), five runs each:

| Join | C ran | The instance |
|---|---|---|
| parallel | 3 times | `Completed` |
| inclusive | **once** | never ends |
| complex, threshold 1 | **once** | `Completed` |
| complex, threshold 2 | **once** | `Completed` |

---

## §2 Root Cause Analysis

- **The join never forgets that it has fired.** `joinState.fired` is set by the firing and
  cleared only with the scope. `ComplexGateway.Record` answers "fired already" to every
  token of the second round, and the track ends. `InclusiveGateway.Arrive` doesn't note the
  token.
- **The survivor hangs.** `InclusiveGateway.IsTrailing` tells a late token by its absence
  from the arrivals of the firing. The token that went on is among them when it comes back,
  so it isn't consumed and waits forever.
- **Not caught:** ADR-005 deferred the case, but the engine accepts such a model without an
  error, and no test has a cycle with a join.

---

## §3 Solution

### §3.1 Alternatives considered

The rule itself is decided in ADR-005 v.7 §2.10.1, with its alternatives in §5 there. Here
is how it is carried out:

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. A track carries the Complex joins for which it is trailing; the loop notes the arrivals at such a join | forks, retries and records take the mark along; the join has no memory of a firing | the arrival at a Complex join moves to the loop | chosen |
| B. The join keeps the ids of the trailing tracks | the state stays in one place | a fork gets a new id, so the loop has to tell every join of every fork | rejected |
| C. A as above, but the track notes its arrival itself, as now | no change of the protocol | the loop may mark a track as trailing while it is noting its arrival | rejected |

### §3.2 Changes by file

#### §3.2.1 The joins: `pkg/exec`, `pkg/model/gateways`

- `FiringJoin` (`HasFired`, `RestoreFired`) and `ReachabilityJoin.IsTrailing` are removed,
  and `joinState.fired` with them.
- **A firing takes the first token of every flow that has one** out of the state of its scope
  and leaves the rest. This is one function of `joinState` for the Inclusive, the Complex and
  the Parallel join (FIX-062). `Merged` names what it has taken, without the survivor.
- `InclusiveGateway.Arrive` fires if every flow has a token; the arriving track goes on.
  `Recheck` fires if no missing flow can be reached; the earliest token that it takes goes
  on. In a Complex join the latest one that it takes does. `exec.Decision` names the flows
  that have had a token (`Flows`), because the state doesn't have them any more.
- `ActivationJoin.Record` takes the same parameters and returns only an error. The loop calls
  it, not the track.
- `evalTriple` asks a guard only if the count and the required flows are there.

A track that waits at the join already is ignored if it is reported again, and `Withdraw` takes
out one track and keeps the order of the others, as now.

#### §3.2.2 The arrival at a Complex join: `internal/instance/track.go`, `loop.go`

The track only parks (`evParked`). On this event the loop

1. does nothing more if the token was interrupted meanwhile;
2. consumes the token if it is trailing for this join: it becomes `Merged` and names no
   survivor, leaves its position and ends like any merged one, and the other joins of the
   scope are asked;
3. otherwise calls `Record` and asks the join, as now. An error of `Record` fails the
   instance.

#### §3.2.3 The trailing tokens: `internal/instance`

- `track.trailing` is the set of the ids of the joins. Only the loop reads and writes it.
- **At a firing of a Complex join** the loop walks back (FIX-059 §3.2.4) from the flows that
  have brought nothing, and from the flows that have. A token of the scope on the first walk
  and not on the second gets the id of the join, and keeps the ids that it has. An open or a
  dead-lettered incident is asked by the node at which it stands, as every token, and holds the
  set for its token, whose track has ended. All this happens before the survivor goes on.
- **A new track** of a fork or a boundary event gets a copy of the set of its parent. The
  attempt of a retry, and the track that goes on after *Resolve*, get the set of the incident.
- **A merge** at another join (`applyMerged`) leaves the survivor with the ids that the sets
  of all tokens of this firing have in common, its own included. This too happens before it
  goes on, so what it forks gets the reduced set.
- **The token that goes on isn't parked any more** from the firing on (`fireOrJoin`), though it
  still stands on the join. So `joinPositions` sees it as one that is about to arrive, and the
  tokens that are left there wait until it has moved.
- `joinPositions` leaves out the tokens that are trailing for the join it is asked for, also
  where it looks for a token that is about to arrive.

#### §3.2.4 The record: `internal/instance/checkpoint`

`Document.FiredJoins` and `JoinRecord` are replaced by `Trailing []string` in `TrackRecord`
and in `IncidentRecord`. Schema 8 has been in no release and not on master, so its number
stays and nothing reads its earlier form. The restore refuses an id that isn't a converging
Complex gateway of the process; the error names the record and the id.

#### §3.2.5 Guides and CHANGELOG

`docs/guides/gateways/inclusive.md` and `complex.md`: a join in a cycle, and which tokens are
consumed. `complex.md` names the new `Record`. `docs/guides/operating/persistence.md`: the
record of the trailing tokens. `CHANGELOG.md`: *Fixed* and, for the interfaces, *Changed*; an
entry of FIX-059 says that two tokens of one flow are consumed together and is corrected.

---

## §4 Verification

### §4.1 Regression tests

| # | Test | Assertion |
|---|---|---|
| T-1 | the table of §1, for each join; each branch slow in turn | C runs three times, the instance completes |
| T-2 | an Inclusive join and a Discriminator at the head of a cycle: entered by one flow, the cycle comes back by the other, three rounds | the step behind it runs three times |
| T-3 | a Discriminator, and the token of the second round overtakes the slow branch of the first | the slow one is consumed, C runs once in each round |
| T-4 | a fork is reached twice, and its branches lead to a Discriminator, which fires before the second token has passed the fork; that token is in a slow step, or has an incident; and both tokens have passed the fork before the firing | the step behind it runs twice |
| T-5 | a trailing token forks, and both tokens come to the join | both are consumed |
| T-6 | a trailing token sits in an activity with a boundary event that comes twice, or that interrupts it | every token of the event is consumed |
| T-7 | a token fails, the join fires, and then its incident is retried or resolved | the token is consumed |
| T-8 | as T-7, but the incident is dead-lettered, and a cycle leads to a second round | the join fires in the second round while the incident holds the scope |
| T-9 | a trailing token and one that isn't meet at another join; each of them is the survivor once | the token that goes on counts at the first join |
| T-10 | two tokens come to an Inclusive join by one flow, the other flow can't bring any: both before the firing, and one after it | the step behind the join runs twice |
| T-11 | T-1 inside a parallel iteration | every iteration runs C three times |
| T-12 | a restart in the third round with two trailing tokens on their way, and one with a trailing token that has an incident, which is retried or resolved | the record names the trailing tokens; C runs three times, and once in the second case; the instance completes |
| T-13 | a record with a trailing id that isn't in the process, or is a task, an Inclusive join or a diverging Complex gateway; on a track and on an incident | refused, the error names the track or the incident and the id |
| T-14 | the loop asks a Complex join while a token is on it and hasn't parked yet | the join waits for it, unless it is trailing |
| T-15 | the guard of a triple can't be evaluated: its count isn't reached, or it is | the join waits, or another triple fires; then the join returns the error |
| T-16 | two tokens have come by one flow and one by the other, and the token that goes on still stands on the join | the token that is left waits; the join neither fires nor gives up before the other one has moved, and then the second round takes both |

T-1 to T-3, T-4 and T-15 fail on master.

### §4.2 The gate

The landing needs `make ci` to pass, judged by `.ci/last-run.json`, and 15 runs of
`internal/instance` and `pkg/model/gateways` with the race detector.

---

## §5 Prevention

T-1 runs over a Parallel, an Inclusive and two Complex joins, one that waits for both flows and
one that doesn't. Whoever adds a synchronizing join adds its row.

### Known limits

- A token before an exclusive choice between a branch that has come and one that hasn't isn't
  trailing. If it comes to a Discriminator after all, the join fires once more, as the
  standard has it.
- Rounds that overlap behind the fork aren't told apart (ADR-005 v.7 §2.10.1): if the token
  that was to fire the second round goes elsewhere, that round fires nothing.
- Two Inclusive joins that wait for each other's parked tokens wait for good (ADR-005 v.7 §4).
- A token that has fired a join and then fails there, because no outgoing flow can be taken,
  holds the next rounds of that join until its incident is retried or resolved. If the incident
  is dropped, the later rounds don't fire, and the scope waits with the dead letter.

---

## §6 Regressions and side effects

- `exec.FiringJoin` is gone, and `exec.ReachabilityJoin` and `exec.ActivationJoin` change. A
  Complex gateway of an application drops the memory of its firing, returns only an error from
  `Record`, and takes one token of each flow when it fires.
- A model with a cycle and such a join runs its later rounds now. Until now an Inclusive join
  hung in the second round, and a Complex one left it out in silence.
- A late token at an Inclusive join takes part in the next round, and the step behind the join
  runs once more. Until now the token was consumed.
- Two tokens that have come to an Inclusive or a Complex join by one flow aren't consumed
  together any more. The second one waits for the next round, and a Complex join that can't fire
  for it fails the instance.
- Rollback: FIX-062 uses the state of §3.2.1, so both are reverted together. A record of
  schema 8 can't be read by an older engine in any case.

---

## §7 Related

- FIX-059 gives every run of a scope its own state and the walk that §3.2.3 uses.
- FIX-060 records the state of the joins; §3.2.4 replaces a part of that record.

---

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| Documents | `6f40936f` | ADR-005 v.7, ADR-033 v.9, this document and FIX-062 |
| Rounds and trailing tokens | `20a8ac38` | the state by round, `join_trailing.go`, the record; T-1 to T-15 |
| Review | `5a69f9dd` | the token that goes on isn't parked any more; T-16 |

### §8.2 Where the work differs from the first draft

**The token that goes on was taken for one that waits.** After a firing the loop kept it among
the parked tokens until it moved. The first draft forgot the join after its firing, so nothing
asked it again; now it is asked at once, and with a token left behind it gave up the instance
or fired too early. The review found it.

**A trailing token was too wide a term.** The first rule marked every token that could still
come to the join. A token that stands before a choice, or that has just begun the next round,
was consumed by mistake. Only a token that can come by no flow but the late ones is trailing.

### §8.3 Backlog

- A token that waits for one stranded at a Parallel join before it, or two Inclusive joins that
  wait for each other, hold the instance for good without a word. An issue is proposed with the
  PR.

---

## §9 Open questions

None.
