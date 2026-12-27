# restart-recovery

Demonstrates **instance checkpoints and restart recovery** (ADR-033 /
SRD-070): one shared repository, two engines, one crash.

```
engine-1: start → park on timer → checkpoint → 💥 abandoned
engine-2: claim the expired lease → restore at the RECORDED deadline
          → the timer fires → complete
```

What the trace shows:

- **Checkpoints at lifecycle transitions.** With an explicitly
  configured repository (`thresher.WithRepository`), every instance
  writes a consistent-cut checkpoint at its observable transitions —
  activation, node completion, wait parks, the terminal. The
  zero-config engine stays volatile (no repository configured = no
  overhead).
- **The crash is not a shutdown.** A graceful stop writes a terminal
  record; a crash leaves the record `Active` with an **ownership lease**
  (`WithLeaseTTL`) that nobody renews any more. A working engine renews it
  every third of the window, so the example cuts engine-1 off from the
  store (`link.go`). Recovery lists only claimable records — not finished,
  and without a valid lease.
- **Both engines belong to one group** (`thresher.WithEngineGroup`). An
  engine recovers the instances of its own group only, and without the
  option each engine is a group of its own.
- **Recovery re-enters the node.** Engine-2 claims the record under a
  higher lease incarnation, re-clones the **pinned process version**
  and respawns the parked track at its node. The timer re-arms at the
  **recorded absolute deadline** — a Duration never restarts, and an
  overdue deadline fires once, immediately.
- **Effects are at-least-once, state is exactly-once.** Engine-1 lives on
  in the same OS process and still fires its copy in memory (both
  `[engine-…]` lines print), but nothing of it reaches the store. An engine
  that is only cut off for a while finds out at its next save or renewal
  that the instance belongs to another one, and gives its copy up.
- **Stable element ids are the deployment-parity contract.** Every
  node carries `foundation.WithID(...)`: the recovering engine resolves
  the checkpoint's recorded node ids against ITS registration of the
  same process version — two engines building the model without pinned
  ids would mint different ones.

## Run

```bash
cd examples/restart-recovery && go run .
```

Expected output: the park + crash lines, engine-2's recovery,
both engines' timer effects, and the closing `✓` naming `engine-2` as
the record's final owner.
