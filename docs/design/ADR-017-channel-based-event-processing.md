# ADR-017: Channel-based event processing (single-writer execution model)

| Field | Value |
|---|---|
| Status | Draft |
| Version | v.2 |
| Date | 2026-12-31 |
| Owner | Ruslan Gabitov |
| Refines | [ADR-001 Execution Model](ADR-001-execution-model.md) |

> An event reaches a waiting track through the **loop** of its instance and the **channel** of the
> track. Whoever brings the event only reports it to the loop. The loop alone decides who gets it,
> and it alone keeps the positions of the tokens by which joins are decided. So a second event for
> one wait, the end of a wait and the arrival of a token are ordered by one goroutine.

---

## 1. Context & problem

By ADR-001 the lifecycle of an instance has one writer, its loop. Tracks run nodes on goroutines of
their own and report to the loop through `inst.events`.

Events come from outside of this order: a message from a goroutine of the hub that serves the
broker, a timer from the goroutine of the clock, a signal from the goroutine of the track that
throws it, which may belong to another instance. If such a goroutine changed the track that waits,
the track would have two writers. Two events could then both win the choice of an Event-Based
Gateway, and a track could run a node that somebody else has just moved it from.

The same holds in the other direction. A join has to know where the other tokens are. If it read
that from the tracks while they run, it would see a token between two nodes, and take a join that
can still complete for one that can't.

So this decision answers two questions: how does an event get into a track, and from where does the
loop know the positions of the tokens.

## 2. Decision

Both are answered by the loop that the engine has already: it dispatches the events, and it owns
the view of the tokens.

### Rule 1 — an event goes through the loop to the channel of the track

A track that waits blocks on its channel `evtCh`, until an event comes, its context is canceled, or
the instance leaves memory (ADR-007, §2.1). A producer calls
`ProcessEvent` of the subscriber, which only puts the event into `inst.events` and returns. The
loop is the **only sender** to the channel of a track. The track binds the payload and goes on, on
its own goroutine.

The loop keeps the set of the tracks that wait and haven't got their event. When it gives a track
an event, it takes the track out of that set in the same step. The next event for this track finds
nobody and is dropped: it's the other arm of an Event-Based Gateway, or a copy. If the track waits
already at the next node, the loop gives it only an event that this node waits for: the same event
definition, or a signal of the same name.

An activity whose iterations wait at the same time has one track for all of them. There the loop
gives the event to the decorator, which knows the iteration (ADR-006, §2.9.5).

**Who subscribes at the hub** depends on whether the trigger is correlated:

| Wait | Subscriber | What the loop gets |
|---|---|---|
| a signal or a timer of a track | the track | the event and the track |
| a message of a track | the wait of the track, in the name of the instance | the event; the loop finds the track |
| an activity with iterations of its own, as a Receive Task in a loop | its decorator (ADR-006, §2.9.5) | the event and the decorator |
| a boundary event, an Event Sub-Process | its watch (ADR-006, §2.3) | the event and the watch |

Conditional events, errors, escalations, compensation and links don't subscribe at the hub. Their
source is in the instance itself, and the loop or the track resolves them there (ADR-006, §2.6,
§2.7 and §2.8, ADR-023, §2.6, ADR-026, §2.2).

**Why a message is special.** The conversation that a message belongs to is a matter of the whole
instance (ADR-016, §2.4; BPMN §8.4.2), so the loop checks it, and the loop finds the track by the
event definition and, for a wait in an iteration, by the key of that iteration (ADR-006, §2.9.3). A
signal isn't correlated (BPMN §10.5.1), and a timer belongs to the wait that has set it. For them
the subscriber says already which track is meant.

**The subscription belongs to the wait**, for every trigger:

- The wait of a track has the identity of the track, not that of the instance. It ends when the wait ends: by its
  event, by a cancellation or by a failure. A wait of several events that can't subscribe one of
  them takes back the others. If the engine holds the wait of a track that has left memory, the
  subscription is that of the holder (ADR-007, §2.4).
- For a message it names the keys of the conversation and the key of its own iteration, if it has
  one. It doesn't name the keys of other iterations: a wait without a key of its own would then
  get only messages for the others.
- If it is lost while the wait goes on, the wait learns of it and fails (ADR-006, §2.5).
- That of an iterated activity lasts as long as one of its iterations waits. When one of them has
  its message, only its key leaves (ADR-006, §2.5).

A subscription of the whole instance would outlive the waits it was made for, and take messages
that are for other instances.

Several tracks may wait at one event for a message, each by the key of its iteration. Each of them
is a subscriber, so the hub hands the same message to the loop several times. The loop takes it
once and drops the copies, also when the message is refused because it belongs to another
conversation.

```mermaid
sequenceDiagram
    participant W as message waiter of the hub
    participant I as wait of the track
    participant L as loop
    participant T as track (blocked on evtCh)
    W->>I: ProcessEvent(message)
    I->>L: event on inst.events
    Note over L: a copy of a message it has had? drop
    Note over L: find the track by definition and iteration key
    alt the message is of this conversation
        Note over L: the track waits no longer
        L->>T: evtCh
        T->>T: bind the payload, go on
    else it is of another one
        Note over L: drop, the track waits on
    end
```

### A signal reaches every catcher

The hub finds the catchers of a signal by its name (ADR-006, §2.1) and calls `ProcessEvent` of
each. Each call puts the event into the loop of the instance of that catcher, and that loop sends
it to the track. The goroutine that throws the signal changes no track. A signal that nobody waits
for isn't an error (ADR-006, §2.4).

```mermaid
sequenceDiagram
    participant Th as track that throws
    participant H as hub
    participant A as catcher in instance A
    participant LA as loop of A
    participant TA as track of A
    Th->>H: signal
    H->>A: ProcessEvent, for each catcher in turn
    A->>LA: event on inst.events
    H-->>Th: return
    LA->>TA: evtCh
```

### Rule 2 — the loop owns the view of the tokens

A track reports every move to the loop, and the loop decides only by what it has heard whether
another token can still reach a join. The arrivals are the state of the join itself
([ADR-005, §2.4](ADR-005-gateways-and-joins.md)).

The view has two maps:

- **position**: the node of every live token;
- **parked**: the join at which a track is suspended until the loop has decided (ADR-005, §2.10 and
  §2.11). Such a token still stands at the join, so it's in *position* too.

| What the loop hears or does | position | parked |
|---|---|---|
| a track is started | its first node | none |
| it has moved to a node | that node | removed |
| it is suspended at a join | kept | that join, if the track is still in *position* |
| it waits for the others at a Parallel join | kept; removed if it was interrupted | none |
| it has been merged into another | removed | removed |
| it has left memory while it waits | kept | none |
| it has failed, and there is an incident | kept (ADR-036, §2.4) | none |
| it has ended, or failed without an incident | removed | removed |
| the instance is being stopped | all removed | all removed |

A node is occupied if a token of the view stands at it. The report of a suspended track names its
join, so the loop doesn't have to find it out from *position*.

**A merge may overtake a suspension.** Several branches come to one join. Each records its arrival,
then reports. The last one may report the merge before an earlier one has reported that it's
suspended. The merge has removed the earlier token by then, so its late report finds no live token
and is dropped.

```mermaid
sequenceDiagram
    participant T1 as track T1 (came first)
    participant T2 as track T2 (completes the join)
    participant L as loop
    T1->>L: moved to the join
    T2->>L: moved to the join
    T2->>L: merged, T1 is absorbed
    Note over L: T1 removed from the view
    T1->>L: suspended at the join
    Note over L: T1 isn't live, dropped
```

**While an instance is being stopped** the view is empty, and a report of a suspended track is
dropped. The cancellation of its context ends the track.

**What the loop reads from a track itself.** A lock of the track guards its state and its steps. The
loop takes it to write the end of a track that has been merged, to write the record of the instance
(ADR-033, §2.2), and to look at a track that stands still. No decision about a join is made from
these reads.

## 3. Consequences

- **An Event-Based Gateway never has two winners**, without a lock. Both arms come to one loop, also
  if one is a message and the other a timer.
- **Nobody sends to a track after the loop has heard of its end.** The loop that sends is the one
  that removes the track from the set of those that wait, and it does one thing at a time. An event
  that a failed track hasn't taken is lost with it: a retry is a new track (ADR-036, §2.3). The loop closes the
  channels when the instance is stopped, and sends nothing afterwards.
- **The channel has one place, and this isn't an option of the engine.** The loop sends one event
  for each time that a track waits, so one place is enough, and the loop never blocks on a track that
  hasn't begun to read.
- **An event is dropped only if nobody waits for it**: the wait it was for is over, or it's a message
  of another conversation or of no iteration that waits.
- **An event may be older than the wait it ends.** A signal that was thrown shortly before the token
  came, for an arm that has lost, ends the next wait for a signal of the same name. So does the
  event of a lost arm if the token has come back to its gateway. The standard gives a signal no
  addressee (BPMN §10.5.1), so nobody can tell them apart by what they say.
- **Order:** the loop takes the events of an instance in the order in which they come to it. There is
  no order between instances.
- **A producer waits until the loop has taken its event, or has ended.** A producer is never the loop
  itself, so they can't wait for each other. A signal goes to its catchers one after another, so a
  busy instance delays those behind it. The loop runs no nodes, which keeps this short. For a
  message it reads the correlation keys, and for a boundary event or an Event Sub-Process it writes
  what the event has brought.
- **A delivery to a track costs two hand-overs between goroutines** instead of one.
- **A message may still be lost at the end of a wait.** The wait ends in the loop and its
  subscription a moment later in the hub. A message that comes in between finds nobody and is
  dropped.
- **What the loop owns changes serially.** The nodes of the instance still run at the same time, each on
  the goroutine of its track, and so do different instances.

## 4. Alternatives considered

- **A. The loop dispatches, and owns the positions (chosen).** One mechanism orders the delivery, the
  choice between several events, the end of a wait and the joins.
- **B. A lock at each place** where a producer or the loop touches a track. *Rejected:* each new
  place has to work out the right order again, and a place that is forgotten is a rare and silent
  race.
- **C. One lock for the instance.** *Rejected:* a lock held while a node runs stops the other tracks,
  and code of the host that is called under it can block the instance (ADR-001).
- **D. The producer sends to the channel of the track.** One hand-over less. *Rejected:* the producer
  would have to know which tracks wait, which is a second list beside that of the loop, and the
  choice between two events would need a lock again.
- **E. The instance subscribes for every trigger.** *Rejected:* the instance would have to find the
  catchers of a signal and the owner of a timer again, though the subscriber names them already.
- **F. The instance has one subscription for a message, which ends with the last wait for it.** The
  hub would bring each message once. *Rejected:* somebody would have to count the waits, while the
  tracks subscribe and end by themselves. The subscription for each wait needs only that the loop
  knows a copy.

## 5. References

- [ADR-001 Execution Model](ADR-001-execution-model.md): the loop is the only writer of the state of
  an instance.
- [ADR-005 Gateways & Joins](ADR-005-gateways-and-joins.md): what a join decides by the view.
- [ADR-006 Events & Subscriptions](ADR-006-events-and-subscriptions.md): what is delivered to whom,
  and the life of a waiter.
- [ADR-007 In-Memory Long Waits](ADR-007-in-memory-long-waits.md): the waits that the engine holds.
- [ADR-014 Message Handling](ADR-014-message-handling.md) and
  [ADR-016 Message Correlation](ADR-016-message-correlation.md): the broker matches a message by name
  and key, and the loop checks the conversation.
- BPMN 2.0: §8.4.2 (correlation), §10.5.1 (publication of messages and signals).

**Open questions:** None.

## Document History

| Version | Date | Author | Change |
|---|---|---|---|
| v.2 | 2026-12-31 | Ruslan Gabitov | **Draft.** §2, Rule 1: the subscription for a message belongs to the wait of a track and not to the Instance. It names the keys of the conversation and that of its own iteration, and it ends with its wait, a canceled one included, as for every trigger. The subscribers of iterated activities, boundary events and Event Sub-Processes are named. §2, Rule 2: the loop knows which tracks are suspended at a join; the arrivals are the state of the join itself (ADR-005, §2.4). The document describes the present: the state before v.1, the plan of the landing and the recommendations are removed. |
| v.1 (Accepted) | 2026-06-26 | Ruslan Gabitov | **Accepted** — conception decided and fully realized; both slices landed on `feat/adr-017-eps-rework`. **Rule 1 (inbound)** via SRD-027: a waiting track parks on `t.evtCh`, producers emit to the loop (`evDeliver`), the loop is the sole dispatcher; the busy-spin and the per-track event mutex are gone; an O(1) `signalName → subscribers` index replaces the broadcast scan; the Instance is the hub `EventProcessor` for Message (instance-owned correlation), the track for Signal/Timer. **Rule 2 (outbound)** via SRD-028: the loop owns the `position`/`parked` view, fed by `evMoved` + a node-carrying `evParked`; `joinPositions` is pure over those maps; the dead live `FlowChecker` is removed; `t.m` is retained for the quiescent merged-track finalization seam (full removal a deliberate non-goal — `track` is unexported within the instance package). The race-freedom gate is exercised: `make ci` green, `pkg/thresher` under `-race` ×40 clean, diff-coverage 99.7%. |
| v.1 (Draft) | 2026-06-25 | Ruslan Gabitov | Draft conception of the EPS concurrency model: a waiting track **parks on a channel** fed **only by the per-instance loop** (producers emit to the loop, never send to the track directly) and **never exposes mutable state for others to read** (the loop owns the shared view of positions/joins). Extends ADR-001's single-writer principle to both event delivery and cross-goroutine state reads, making the loop the single **dispatcher** of inbound events so teardown, broadcast fan-out, and deferred-choice atomicity fall out of one mechanism; eliminates the foreign-goroutine / cross-read race class by construction; preserves ADR-006 / ADR-014 / ADR-016 delivery semantics. The hub-facing `EventProcessor` is **per-trigger**: the **Instance** for Message (correlation — conversation keys, lazy association, keyed subscription — is instance-owned, so the fine `validateAndAssociate` runs **in the loop**, which resolves the target track via a per-instance `eDef → track` index) and the **track** for Signal/Timer (no correlation; broadcast/clock address the track directly). Signal matching becomes a `signalName → subscribers` index (the O(n) scan dropped); a general polymorphic match key, and the instance-vs-track boundary, are deferred until more event kinds land. Lands as two SRD slices (inbound, then outbound) on one branch. |
