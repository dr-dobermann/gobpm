# FIX-098 «A message reaches the wrong wait, and what it brings goes unnoticed»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-30.
**Author:** Ruslan Gabitov.
**Branch:** `fix/iteration-messages` (the external review of the branch).
**Paired doc:** FIX-065, FIX-066, FIX-067, FIX-097.
**Upstream:** ADR-006 v.8 §2.7, §2.9.1, §2.9.3; ADR-010 v.4 §2.1; ADR-016 v.2 §2.2, §2.4; ADR-018 §2.2; ADR-025 v.5.1
§2.6.1, §2.9.2.

**Grounded in (internal artifacts):** `correlation.go`, `boundary_watch.go`, `message_watch.go`, `scope_handler.go`,
`datachange.go` in `internal/instance`; `internal/scope/frame.go`; the option types of `pkg/model/events` and
`pkg/model/activities`; `pkg/convert/bpmn/loopchar.go`.

---

## §1 Symptoms

| # | What a user sees |
|---|---|
| S-1 | An instance sends its first message and a wait that already stands doesn't get the answer, because its subscription doesn't have the new key. |
| S-2 | A message of another conversation fires an event, if a track names the conversation while the loop reads the message, or if the key of the message can't be read. |
| S-3 | An instance restored from an old record takes the messages of others: the record had the key of an iteration among those of the conversation. |
| S-4 | A message for a held boundary event fires two events that share a definition, or the event of the next iteration. A message that has woken the instance does the same. |
| S-5 | A message or signal changes a datum through a boundary event or an Event Sub-Process, and a Conditional event that depends on it stays asleep. |
| S-6 | A step that a boundary event or an Event Sub-Process has interrupted replaces the item of that event by its own late result. |
| S-7 | A restored boundary event whose message has come fails the instance, if the broker refuses a subscription that it or another event of the same activity doesn't need any more. |
| S-8 | A boundary event of a retried activity: the producer reads the host while the loop replaces it (a data race), and the hub doesn't find the subscription at its end, because its id has changed. |
| S-9 | The output collection gets the input item of an iteration in place of the value that the iteration has written under its name. |
| S-10 | Of two properties of a node with one item definition a random one is found, in every new process again. |
| S-11 | An input item named `loopCounter`, or with a definition of that id, hides behind the ordinal. A second `inputDataItem` in a file replaces the first without a word. |
| S-12 | Two events with one definition can't wait at the same time without a key: the instance fails. |
| S-13 | A record of the older schema with two parallel activities of one node, in two iterations of an outer one, restores neither: each takes the other for one of its iterations. |

---

## §2 Root cause analysis

- **S-1, S-2:** `associate` told only whether it had stored the key. One caller ignored that, the other took "not stored"
  for "equal". The error of a derivation was logged, and the check went on as if the key didn't cover the message.
- **S-3:** `restoreKeys` took every key of the record.
- **S-4:** the way through the hub picks one watch (`addressee`), the way through a holder fired all that stand.
- **S-5:** the changes that `Commit` gives were dropped in both places where the loop writes for an event.
- **S-6:** the item was written before the host was canceled.
- **S-7:** only a timer that is due was left without a subscription.
- **S-8:** the id of the watch and its instance were read through the host.
- **S-9:** after the node had ended the frame asked the outputs first, but not what `Put` had stored.
- **S-10:** the options of a node collected its properties in a map. FIX-097 repaired the frame, which gets them later.
- **S-11:** the options of a Multi-Instance didn't ask `CheckReservedName`; the reader overwrote its field.
- **S-12:** the check for a second wait compared the definitions. BPMN lets several events refer to one definition
  (`eventDefinitionRefs`, BPMN §10.5.1), and ADR-006 §2.9.3 lets two events wait for one message.
- **S-13:** `legacyLeafIterations` took every other track on the node for an iteration of the group.

**Not caught:** the tests of FIX-065 to FIX-067 had one event for a definition, sorted the results of parallel
iterations before they compared them, and had no condition beside a message.

---

## §3 Solution

### §3.1 Alternatives considered

| Question | Decision |
|---|---|
| A message whose key can't be read, while the instance has that key | it isn't of the conversation: an incomplete key matches nothing (BPMN §8.4.2, ADR-016 §2.2). Rejected: to let it pass, as before |
| Conditions after an event has written | evaluated when the event has fired to its end. Rejected: right after the commit, because a condition may interrupt the same activity in between |
| Two events with one definition in a holder | the loop picks one, as it does for the hub. Rejected: a second hold per event, the holder knows a track and a definition only |
| A reserved name of an item | refused at the build, as for every other datum. Rejected: an order between the two, the model would read a wrong value silently |

### §3.2 Changes by file

- `internal/instance/correlation.go`: a sent key extends the waits; `adopt` compares and stores the keys of a
  message in one step, so a refused message leaves nothing behind; an unreadable key; the keys of an old record; an iteration key that can't be derived is logged.
- `internal/instance/message_watch.go`: `addressee` gets the watches to choose from, and each may have a key of its own.
- `internal/instance/boundary_watch.go`: a held message and a waking one go through `addressee`; `planOne` builds all
  watches, those that are due and interrupt fire, and only then the rest is armed (`armPlanned`); nothing is armed in an
  instance that ends; the watch has its own instance and id.
- `internal/instance/datachange.go`, `scope.go`, `scope_handler.go`: `dataChanged` for what the loop writes.
- `internal/scope/frame.go`, `group.go`: what a node has written comes first in its result; a lookup builds no lists.
- `internal/instance/restore.go`: an iteration of an old record is looked for in the scope of its host, and the hosts of
  other groups are left out.
- `pkg/model/events`, `pkg/model/activities`: the properties of a node keep their order.
- `pkg/model/activities/multiinstance.go`, `pkg/convert/bpmn/loopchar.go`: S-11.

---

## §4 Verification

| # | Test | Assertion |
|---|---|---|
| T-1 | `TestASentKeyReachesTheWaits` | S-1 |
| T-2, T-14 | `TestAConversationNamedMeanwhile` (a refused message leaves no key), `TestAnUnreadableKeyMatchesNoConversation` | S-2 |
| T-3 | `TestAnIterationKeyOfAnOldRecordIsLeftOut` | S-3 |
| T-4, T-15, T-16 | `TestAHeldMessageFiresOneEvent`, `TestAWakingMessageFiresOneEvent`, `TestAWakingMessageOfAnotherIteration` | S-4 |
| T-5 | `TestTheItemOfAnEventMovesConditions` | S-5, four shapes |
| T-6, T-17 | `TestTheStepEndsBeforeTheItemIsWritten`, `TestTheSiblingsEndBeforeTheHandlerWrites` | S-6 |
| T-7, T-8, T-18 | `TestAComeEventNeedsNoSubscription`, `TestAFailedFireArmsNothing`, `TestADueTimerIsShownWhenItIsArmedAgain` | S-7, and what an observer sees of it |
| T-9 | `TestAnEventComesDuringARetry` | S-8, with the race detector |
| T-10 | `TestAPutComesBeforeTheInputInTheResult` | S-9 |
| T-11, T-12 | `TestAnItemWithAReservedNameIsRefused`, `TestMultiInstanceWithTwoItems` | S-11 |
| T-13 | `TestPropertiesKeepTheirOrder` | S-10 |
| T-19 | `TestTwoFanOutsOfOneNodeInAnOldRecord` | S-13 |
| T-20 | `TestTwoEventsOfOneDefinitionWait` | S-12 |

The tests of FIX-067 compare the ordinal together with the item now.

---

## §5 Prevention and known limits

A held message that finds no event any more is dropped, and two messages with one key that arrive together may both be
given to one iteration (FIX-066 §5). Issue #415 decides how the loop answers for a message. A record of schema 5 doesn't
say which of two parallel activities of one node *in one scope* an iteration belongs to, so both run it again.

---

## §6 Regressions and side effects

A model with a reserved item name, and a file with two items of one kind, are refused now. A Conditional event may fire
earlier than before: at the message, and not at the next activity.

---

## §7 Related

FIX-065, FIX-066, FIX-067, FIX-097.

---

## §8 Implementation summary

| Stage | Commit | Scope |
|---|---|---|
| Documents and code | the commit that adds this document | S-1 to S-13 |

---

## §9 Open questions

None.
