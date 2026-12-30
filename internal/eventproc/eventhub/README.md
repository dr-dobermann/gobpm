# EventHub

The EventHub connects the events of an engine with those who wait for them. There is one hub for each engine.
Why it works as it does is decided in [ADR-006](../../../docs/design/ADR-006-events-and-subscriptions.md).

## How it works

A processor (a token, a boundary event, an Event Sub-Process, a start event) registers for an event definition.
The hub makes a waiter that knows the source of the event, and the waiter calls the processor when the event comes.

| Event | Waiter | Source | Who gets the event |
|---|---|---|---|
| Timer | `waiters/timer.go` | the clock of the engine | the one processor of the waiter |
| Message | `waiters/message.go` | the message broker | the processors of the waiter; an instance checks the correlation |
| Signal | `waiters/signal.go` | `PropagateEvent` | all processors that wait for the name of the signal |

The processors that wait for one message or signal definition share a waiter. A timer isn't shared: its waiter is a
schedule, and each processor has its own (ADR-006, §2.9.2).

The hub doesn't serve conditions, errors, escalations and compensations. The loop of the instance does
(ADR-006, §2.6 and §2.7).

## Life of the hub and of a waiter

- `Start` makes the hub ready to register. `Run` blocks until its context ends. `Shutdown` stops all waiters and
  waits for their goroutines.
- The waiter of a timer or a message runs in a goroutine of its own, that of a signal needs none. A waiter goes when its last processor unregisters, or when it has served its
  last event and says so by `WaiterFired`. Only the hub removes a waiter (ADR-006, §2.5).
- The waiter of a message subscribes at the broker with the correlation keys that its processors name. When a key
  has no processor any more, the waiter subscribes anew without it. If the broker refuses that, the hub tells
  the processors that their waits are lost (`eventproc.WaitLoser`; ADR-006, §2.5).
- `RegisterPersistentEvent` is for a start event with a message or a signal: its waiter serves until it is
  unregistered.
- A signal that nobody waits for is dropped, and the fact `Dropped` says so. The hub keeps no events
  (ADR-006, §2.4).

## Rules for changes

- The hub has one lock, and nothing that can reach the application runs under it: no broker, no observer, and of a
  processor only `ID`, which returns a constant (ADR-002, §4.8). `make lock-sweep` looks for such calls.
- A new kind of waiter implements `eventproc.EventWaiter` and gets a case in `waiters.CreateWaiter`.
