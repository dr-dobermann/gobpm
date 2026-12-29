# transaction-sub-process

Demonstrates a **Transaction Sub-Process** (SRD-061, ADR-028) — a Sub-Process
variant that aborts atomically on a **Cancel End Event**, the ACID-style
"all-or-nothing" unit in BPMN form.

```
start → (booking Transaction) → end
              ⚡ cancel-bnd → [notify-customer] → cx-end

booking = start → [reserve-seat] → [charge-card] → cancel-booking (Cancel End)
                     ╳ release-seat    ╳ refund-card   (Compensation boundaries)
```

```mermaid
flowchart LR
    start((start)) --> booking[booking Transaction]
    booking --> done((end))
    booking -.->|cancel-bnd| notify[notify-customer]
    notify --> cxEnd((cx-end))
    sStart((s-start)) --> reserve[reserve-seat]
    reserve --> charge[charge-card]
    charge --> cancelBooking(("cancel-booking<br>Cancel End"))
    reserve -.- compReserve((comp-reserve))
    compReserve -.-> release["release-seat<br>isForCompensation"]
    charge -.- compCharge((comp-charge))
    compCharge -.-> refund["refund-card<br>isForCompensation"]
```

`reserve-seat` and `charge-card` complete and enter the Transaction scope's
**completion ledger**, each guarded by a **Compensation boundary** linked to its
undo handler. Reaching the **Cancel End Event** aborts the Transaction in a
fixed order (ADR-028, §2.3):

1. **compensate** the completed activities — scope-wide, **reverse completion
   order**, so `refund-card` runs before `release-seat`, waiting for both;
2. **terminate** any activities still running;
3. **leave** through the interrupting **Cancel boundary** onto `notify-customer`.

Key semantics on display:

- A Cancel End Event is legal **only inside a Transaction** (validated at
  registration); it performs no other end-event behavior (it wins, like
  Terminate).
- The order is load-bearing: compensation runs **before** the scope teardown,
  because the teardown discards the very ledger the compensation sweeps.
- The **Cancel boundary** is a model-declared exit, always interrupting — it is
  resolved by the abort directly, never through the event bus.

The Transaction also carries its two BPMN attributes (ADR-028, §2.7). The
booking states `protocol="saga-v1"` through
`activities.WithTransaction(activities.WithTransactionProtocol("saga-v1"))`;
the model holds it (`tx.Transaction().Protocol()`), the engine never reads
it. The `method` is left to its default, `compensate` — the one coordinator
the engine has. Before the booking runs, the example registers a second copy
whose Transaction names `method="##Store"` and prints what registration
answers: *no transaction coordinator is registered for 1 transaction(s):
"booking" (method "##Store") — this engine coordinates compensate only
(ADR-028, §2.7); model the undo as compensation handlers*. The model carries
any method a document names; it is `RegisterProcess` that refuses one nothing
can perform, while the caller still holds an error and nothing has run.

## Run

```bash
cd examples/transaction-sub-process
go run .
```

Expected: the booking's `method="compensate" protocol="saga-v1"` read-back,
the `##Store` copy refused at registration, then `reserve-seat` and
`charge-card` print, the abort prints the undo handlers **card refunded first,
seat released second**, then the customer notification — and the instance
completes.
