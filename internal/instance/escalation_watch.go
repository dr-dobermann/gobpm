package instance

import (
	"context"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// applyEscalate resolves an escalation raised by a throw on ev.track
// (ADR-023, §2.6). It walks the track's scope chain to the innermost matching
// catcher; an escalation that misses up to the root is logged, never faulted
// (ADR-006, §2.2). Unlike applyFailed it does NOT tear down the throwing
// track — the token continues (an Escalation Intermediate Throw) or ends
// normally (an Escalation End Event) on its own, and only an interrupting
// catcher cancels its scope. Runs on the loop goroutine.
func (ls *loopState) applyEscalate(ctx context.Context, ev trackEvent) {
	ls.reportEscalationThrown(ev)

	if !ls.matchEscalationScopeChain(ctx, ev.track, ev.escCode) {
		ls.reportUnresolvedEscalation(ev)
	}
}

// reportEscalationThrown emits the Thrown fact at the throw site — the throwing
// node (the loop's position for ev.track) plus the code — the escalation peer of
// the fault's KindFault/Thrown (track.go). It opens the Thrown → Caught /
// Unresolved triple (ADR-013, §2.6).
func (ls *loopState) reportEscalationThrown(ev trackEvent) {
	f := observability.Fact{
		Kind:    observability.KindEscalation,
		Phase:   observability.PhaseThrown,
		Details: map[string]string{observability.AttrEscalation: ev.escCode},
	}

	if node := ls.position[ev.track.ID()]; node != nil {
		f.NodeID = node.ID()
		f.NodeName = node.Name()
	}

	ls.inst.report(f)
}

// matchEscalationScopeChain walks the throwing track's enclosing composites,
// innermost first (ADR-023, §2.6): at each open scope an Escalation boundary on
// the composite host whose escalationRef code matches catches. Escalation is
// non-critical, so a catch never faults the instance; and it is
// non-interrupting-capable (ADR-018): an interrupting boundary cancels the
// scope as a unit and the exception flow replaces the host's continuation (the
// Error idiom), while a non-interrupting one spawns a parallel token on the
// boundary's outgoing and the scope runs on. An event without a code catches any
// escalation (ADR-006, §2.6). Returns false when
// the chain misses up to the root. Runs on the loop goroutine.
func (ls *loopState) matchEscalationScopeChain(
	ctx context.Context,
	t *track,
	code string,
) bool {
	for path := t.scopePath; ; {
		// an event-sub Escalation handler INSIDE this scope catches before the
		// Escalation boundary ON the scope host (ADR-023, §2.10: the inline handler
		// is the more inner catcher), mirroring matchErrorScopeChain.
		if ls.catchEscalationHandler(ctx, path, code) {
			return true
		}

		entry, ok := ls.scopes[path]
		if !ok {
			return false // the Process is the last level, and it has no boundary
		}

		if bev := boundaryFor(entry.node, escalationCodeOf, code); bev != nil {
			ls.catchEscalationBoundary(ctx, path, entry, bev, code)

			return true
		}

		path = entry.parent
	}
}

// catchEscalationHandler fires the event-sub Escalation handler armed at path,
// if one matches the code, and reports whether it caught (ADR-023, §2.10). A
// non-interrupting handler always catches — it forks a concurrent handler and
// the scope runs on. An interrupting handler catches unless the scope's
// interrupting budget is already spent, in which case the escalation keeps
// propagating outward. It is a non-fault catch — runScopeHandler /
// runNonInterruptingHandler are the same dispatch fireScopeHandler uses.
func (ls *loopState) catchEscalationHandler(
	ctx context.Context,
	path scope.DataPath,
	code string,
) bool {
	w := handlerFor(ls.scopeHandlers[path], escalationCodeOf, code)
	if w == nil {
		return false
	}

	if w.interrupting && ls.scopeInterrupted[path] {
		return false // budget spent — propagate to an outer catcher.
	}

	ls.inst.report(observability.Fact{
		Kind:     observability.KindEscalation,
		Phase:    observability.PhaseCaught,
		NodeID:   w.handler.ID(),
		NodeName: w.handler.Name(),
		Details:  map[string]string{observability.AttrEscalation: code},
	})
	ls.reportHandler(w, observability.PhaseFired)

	if w.interrupting {
		ls.runScopeHandler(ctx, w, nil)
	} else {
		ls.runNonInterruptingHandler(ctx, w, nil)
	}

	return true
}

// catchEscalationBoundary fires a matched Escalation boundary. Non-interrupting
// (cancelActivity=false, ADR-018): a parallel token is spawned on the boundary's
// outgoing and the host scope runs on undisturbed. Interrupting: the scope
// cancels as a unit and the exception flow replaces the host's continuation (the
// Error idiom). Either way it is a non-fault catch (ADR-023, §2.6).
func (ls *loopState) catchEscalationBoundary(
	ctx context.Context,
	path scope.DataPath,
	entry *scopeEntry,
	bev flow.BoundaryEvent,
	code string,
) {
	ls.inst.report(observability.Fact{
		Kind:     observability.KindEscalation,
		Phase:    observability.PhaseCaught,
		NodeID:   bev.ID(),
		NodeName: bev.Name(),
		Details:  map[string]string{observability.AttrEscalation: code},
	})

	if !bev.CancelActivity() {
		// non-interrupting: a parallel token on the boundary's outgoing; the
		// host scope is left running.
		ls.leaveBy(ctx, entry.host, bev)

		return
	}

	// interrupting: the scope cancels as a unit and the exception flow replaces
	// the host's continuation (the host is canceled).
	ls.exitThrough(ctx, path, entry.host, bev)
}

// reportUnresolvedEscalation logs an escalation that reached the scope-chain
// root with no matching catcher (ADR-006, §2.2). It is NOT a fault —
// execution continues; the fact echoes at Warn (a throw with no reachable
// catcher is a likely modeling mistake), so an unresolved escalation is
// always observable, never silently dropped.
func (ls *loopState) reportUnresolvedEscalation(ev trackEvent) {
	ls.inst.report(observability.Fact{
		Kind:    observability.KindEscalation,
		Phase:   observability.PhaseUnresolved,
		Details: map[string]string{observability.AttrEscalation: ev.escCode},
	})
}
