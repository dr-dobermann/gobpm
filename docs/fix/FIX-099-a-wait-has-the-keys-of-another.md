# FIX-099 «A wait has the keys of another one»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-31.
**Author:** Ruslan Gabitov.
**Branch:** `fix/ended-waits` (found when FIX-069 was merged with FIX-063 and FIX-098, and by the review; no issue).
**Paired doc:** FIX-069; ADR-017 v.2 (Draft), changed by this fix.
**Upstream:** ADR-017 v.2 §2; ADR-005 v.7 §2.12.5; ADR-006 v.8 §2.1, §2.4, §2.5, §2.9.3; ADR-016 v.2 §2.4.

**Grounded in (internal artifacts):** `messageWait` and `correlator` in `internal/instance/correlation.go`;
`declareWait`, `armWaiters`, `unregisterEvent` and `newTrack` in `track.go`; `dispatchMessage` and
`applyWaitPlane` in `loop.go`; `wait_lost.go`; `validateArm` in `pkg/model/gateways/event_based.go`.

---

## §1 Symptoms

| # | What a user sees |
|---|---|
| S-1 | A catch event without a key waits beside a catch event in a parallel Multi-Instance activity, which waits by the key of its iteration. The message for the first one never reaches it, and the instance waits for ever. |
| S-2 | A correlation key leaves a subscription, so the engine subscribes anew, and the broker refuses. The instance of a token that still waits doesn't learn of it: no incident, and it waits for ever. |
| S-3 | A message of another conversation is reported as foreign several times, once for each token that waits at the event. |
| S-4 | An Event-Based Gateway has taken one of its events, and the token waits already at the next catch event or Receive Task. A signal or a timer of the losing arm that comes late ends this wait, though it isn't what the node waits for. |
| S-5 | The hub fails to withdraw one arm of a gateway. The other arms stay subscribed and take messages for others. |
| S-6 | A process whose Event-Based Gateway leads to an End Event, a throw event or another Event-Based Gateway is accepted. |
| S-7 | The engine holds one arm of a gateway, and another one can't subscribe while the track is being made. The hold stays, and takes a message or wakes the instance for nobody. |
| S-8 | An instance is canceled while the key expression of a wait runs. The expression doesn't hear of it, and the cancellation waits until it is done. |

S-2 and S-3 exist only on this branch, between FIX-069 and the later fixes of `master`. The others are on `master`.

---

## §2 Root cause analysis

- **S-1:** the correlator kept the iteration keys of all tracks in one map, and `Instance.CorrelationKeys` gave all of
  them to every wait. A wait without a key of its own should take every message of its name, but it named a foreign key,
  so the broker brought it only messages with that key. The waits that the engine holds, boundary events and iterated
  activities had their own keys already.
- **S-2:** FIX-063 added `eventproc.WaitLoser`, and the instance implemented it. FIX-069 made `messageWait` the
  subscriber, which didn't. The two merge without a conflict, and the hub skips a subscriber without this interface.
- **S-3:** the loop remembered a message only when it was delivered, not when it was refused.
- **S-4:** the loop asked only whether the track waits, not for what. A node accepts every event that it is given.
- **S-5:** `unregisterEvent` returned at the first error.
- **S-6:** `validateArm` asks for the methods of an event that can be caught, and the throw events and the gateway itself
  have them too.
- **S-7:** a track that fails gives its holds up through the loop, which doesn't know a track that was never made.
- **S-8:** `iterationKeyAt` evaluated the expression with `context.Background()`.
- **Not caught:** S-1 had no test with two kinds of waits in one instance. S-2 was caught by the tests of FIX-063.

---

## §3 Solution

### §3.1 Alternatives considered

| Alternative | Pros | Cons | Decision |
|---|---|---|---|
| A. The subscriber carries the key of its iteration | the key lives as long as its wait; no list to keep up to date | — | chosen |
| B. The correlator keeps the map, and gives each track its own entry | smaller change | a second place that has to forget the key when the wait ends | rejected |

For S-4 the loop compares the event with the definitions of the node where the track stands. A number for each wait would
also tell two passes of one node apart, but every subscriber, holder and record would have to carry it, and the event of
such a late arm is at least of the kind that the node waits for.

### §3.2 Changes by file

- `internal/instance/correlation.go`: `messageWait` has the key of its iteration and names it together with those of the
  conversation. The list of iteration keys in `correlator` and `Instance.CorrelationKeys` are gone.
- `internal/instance/wait_lost.go`: `messageWait` implements `WaitLoser` and names its track, so only this track fails.
- `internal/instance/loop.go`: `dispatchMessage` remembers the message before it is judged, as `fireMessage` does.
  `applyWaitPlane` drops an event that isn't for the node of the track; a signal is compared by its name.
- `internal/instance/track.go`: the key goes to the subscriber. The refresh of the keys after a wait is gone: the hub
  does it when a subscriber leaves. `unregisterEvent` goes on after an error, and `newTrack` gives up its holds if it fails.
- `internal/instance/message_watch.go`: the key expression has the context of the track, or that of the instance if a
  watch waits. A wait that a cancellation breaks off isn't a failure: `run` ends the track as canceled, and `failWatch` in
  `boundary_watch.go` stops the instance without an error.
- `pkg/model/gateways/event_based.go`: an End Event, an Intermediate Throw Event and another Event-Based Gateway
  are refused as arms.
- ADR-017 §2 says which keys a subscription names, and who learns that it is lost. The document describes the present
  now.
- `docs/guides/concepts/event-processing.md`: the way of an event through the loop.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | `TestAWaitDoesNotTakeTheKeyOfAnother` | S-1; fails without the fix |
| T-2 | `TestAServedIterationTakesNoMessage`, with and without a repository | the key of a served iteration leaves with its wait |
| T-3 | `TestAForeignMessageIsJudgedOnce` | S-3 |
| T-4 | `TestConversationKeyValues` | the keys of two waits, one of them in an iteration |
| T-5 | `TestALostWaitIsAnIncident`, `TestALostSubscriptionIsAnIncident`, `TestALostWaitIsToldOnce` | S-2 |
| T-6 | `TestALateEventIsNotForTheNextWait` | S-4, and a signal is known by its name |
| T-7 | `TestAWithdrawalGoesOnAfterAnError` | S-5 |
| T-8 | `TestEventBasedGatewayValidate`, "arm waits for nothing" | S-6 |
| T-9 | `TestAnEndedWaitTakesNoMessage`, "a Receive Task" | the wait of a canceled Receive Task ends too |
| T-10 | `TestATrackThatIsNotMadeHoldsNothing` | S-7 |
| T-11 | `TestACancellationEndsTheKeyExpression` | S-8, for a catch event and a boundary event |
| T-12 | `TestTheKeyExpressionEndsWithItsTrack` | S-8, if only one token is interrupted |

T-1, T-2, T-9 and T-11 are in `pkg/thresher/ended_wait_test.go`, the others in `internal/instance`;
`TestALostSubscriptionIsAnIncident` is in `pkg/thresher`, T-8 in `pkg/model/gateways`.

The landing needs `make ci` to pass, judged by `.ci/last-run.json`. The tests of the touched packages are run 15 times
with the race detector.

---

## §5 Prevention and known limits

`wait_lost.go` lists the subscribers that implement `WaitLoser`, and `messageWait` is one of them.

- A message that comes between the end of a wait and its withdrawal may still be taken (FIX-069 §5).
- A late event of an arm that has lost ends the next wait if the token has come back to its gateway meanwhile, and a
  late signal also ends a wait for a signal of the same name at another node (ADR-017, §3). A message and a timer can't
  do the latter: every node of an instance has event definitions of its own.
- In the same way, the news that a subscription is lost may come when the token has come back and subscribed anew. The
  new wait then gets the incident.
- A message that is handed to an instance while it leaves memory may be lost (#415). `TestEqualValuesAreServedInOrder`
  shows it about once in a thousand runs under load, on `master` too.

---

## §6 Regressions and side effects

A process with an Event-Based Gateway that leads to an End Event, a throw event or another gateway of this kind is refused at registration. The format
of the record doesn't change.

---

## §7 Related

FIX-063, FIX-069, FIX-098.

---

## §8 Implementation summary

| Stage | Commit | Scope |
|---|---|---|
| Documents and code | the merge commit that adds this document | S-1 to S-8 |

---

## §9 Open questions

None.
