package instance

import (
	"context"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// The Transaction Sub-Process abort (ADR-028, §2.3): a Cancel End Event
// inside a Transaction aborts it in a fixed, load-bearing order — compensate
// the completed activities, terminate the residual live ones, then leave
// through the Cancel boundary. Cancel is a direct-resolution event: the loop
// resolves it locally (never the hub), reusing the ADR-026 compensation sweep
// as the ACID-like barrier before teardown. All state is loop-owned.

// cancelTransaction aborts the Transaction Sub-Process enclosing the track that
// reached a Cancel End Event (ADR-028, §2.3). Step 1 runs first and on its own: a
// wait-mode, scope-wide compensation sweep over the Transaction scope's ledger,
// so every compensation handler completes BEFORE the abort proceeds — the
// teardown in finalizeTransaction discards the very ledger the sweep consumes, so
// it must run last. The scope is flagged aborting so a residual track draining to
// zero mid-sweep does not resume the host normally (decScope); the finalize owns
// the teardown, driven off the sweep's completion.
//
// The abort is dispatched on the scope's transaction binding (ADR-028, §2.1): the
// compensate binding — the engine's own coordinator, and the one a scope bound to
// nothing defaults to — runs the sweep below; any other binding is an invariant
// violation, since registration refuses a method no coordinator performs
// (validateTransactionCoverage), and is reported as a Failed compensation naming
// the method, after which the scope is torn down WITHOUT a sweep — silently
// compensating where the document asked for another coordinator is the one
// outcome the binding exists to prevent.
func (ls *loopState) cancelTransaction(ctx context.Context, t *track) {
	entry, ok := ls.scopes[t.scopePath]
	if !ok || entry.aborting {
		return // the Transaction is over, or it is being canceled already
	}

	entry.aborting = true

	method := boundMethod(entry)
	sweep := &compSweep{
		path:   t.scopePath,
		txHost: entry.host,
	}

	if method != activities.TransactionCompensate {
		ls.inst.report(observability.Fact{
			Kind:  observability.KindCompensation,
			Phase: observability.PhaseFailed,
			Details: map[string]string{
				observability.AttrScopePath:         string(t.scopePath),
				observability.AttrTransactionMethod: string(method),
				observability.AttrError: "the scope is bound to a method no " +
					"coordinator performs; the abort tears the scope down " +
					"without compensating",
			},
		})
		ls.finishSweep(ctx, sweep)

		return
	}

	ls.inst.report(observability.Fact{
		Kind:  observability.KindCompensation,
		Phase: observability.PhaseThrown,
		Details: map[string]string{
			observability.AttrScopePath:         string(t.scopePath),
			observability.AttrTransactionMethod: string(method),
		},
	})

	sweep.queue = ls.collectCompensation(t.scopePath, "")

	if len(sweep.queue) == 0 {
		ls.finishSweep(ctx, sweep) // nothing to compensate — finalize at once.

		return
	}

	ls.runNextCompensation(ctx, sweep)
}

// finalizeTransaction completes a Transaction abort once its compensation sweep
// has drained (ADR-028, §2.3). cancelScope terminates the residual live tracks
// under the Transaction scope and discards the now-consumed ledger; the host
// then leaves through the Cancel boundary — the boundary's outgoing flow
// replaces the host's normal continuation. A Transaction without a Cancel
// boundary simply ends there: the abort tears the host down and no token
// continues (ADR-028, §2.4).
func (ls *loopState) finalizeTransaction(
	ctx context.Context, sweep *compSweep,
) {
	entry, ok := ls.scopes[sweep.path]
	if !ok {
		return
	}

	// a throw may have begun to undo activities before the abort (ADR-028, §2.3)
	if ls.compensating(sweep.path) {
		ls.aborts[sweep.path] = sweep

		return
	}

	ls.exitThrough(ctx, sweep.path, entry.host, cancelBoundaryOn(entry.node))
}

// compensating reports whether a sweep of the scope or of one under it is running.
func (ls *loopState) compensating(path scope.DataPath) bool {
	for _, run := range ls.sweeps {
		if underScope(run.sweep.path, path) {
			return true
		}
	}

	return false
}

// finishAborts goes on with the aborts that nothing holds any more.
func (ls *loopState) finishAborts(ctx context.Context) {
	if ls.stopping {
		return
	}

	for path, sweep := range ls.aborts {
		if !ls.compensating(path) {
			delete(ls.aborts, path)
			ls.finalizeTransaction(ctx, sweep)
		}
	}
}

// cancelBoundaryOn returns the Cancel boundary event attached to node, or nil.
// A Transaction carries at most one always-interrupting Cancel boundary (ADR-028,
// §2.4); it is the model-declared exit the abort routes control to.
func cancelBoundaryOn(node flow.Node) flow.BoundaryEvent {
	host, ok := node.(boundaryHoster)
	if !ok {
		return nil
	}

	for _, bev := range host.BoundaryEvents() {
		for _, d := range bev.Definitions() {
			if d.Type() == flow.TriggerCancel {
				return bev
			}
		}
	}

	return nil
}
