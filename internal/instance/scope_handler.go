package instance

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub/waiters"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// scopeHandlerWatch is one armed Event Sub-Process handler (ADR-023, §2.10):
// the scope-level twin of boundaryWatch. It carries the event-sub node, its
// triggered start, and the start's trigger definition; on a hub fire its
// ProcessEvent emits evScopeHandlerFire to the loop (the boundaryWatch idiom).
// A Conditional-start handler is loopOwned — no hub waiter; its condWatch is
// armed on the loop and fires through the conditional sweep instead.
type scopeHandlerWatch struct {
	inst    *Instance
	handler flow.Node            // the event-sub SubProcess node
	start   flow.EventNode       // its single triggered start
	def     flow.EventDefinition // the start's trigger definition
	// cond is the subscription of a Conditional start. Nil for every other one.
	cond *condWatch
	// deadline is the next firing of a timer, zero for every other trigger.
	deadline time.Time
	path     scope.DataPath // the enclosing scope this handler guards
	// cycles are the firings that a timer has left, 0 or 1 for the last one.
	cycles int
	// interval is the period of a repeating timer.
	interval  time.Duration
	loopOwned bool // Conditional — armed via a condWatch, not the hub
	// registered says that the hub delivers the trigger to this watch.
	registered bool
	// interrupting is the triggered start's isInterrupting: an interrupting fire
	// runs cancel-and-run; a non-interrupting fire forks a concurrent handler
	// instance and leaves the watch armed.
	interrupting bool
	// met is the value of the condition in the record.
	met bool
	// spent says that a timer has fired its last time.
	spent bool
}

// TimerDeadlineHint implements waiters.DeadlineHinter: the hub counts from the deadline
// that the watch has read or restored.
func (w *scopeHandlerWatch) TimerDeadlineHint(string) (time.Time, int, bool) {
	return w.deadline, w.cycles, !w.deadline.IsZero()
}

// ID returns the identity of the watch for the hub. The hub keeps one subscriber per
// identity, and all instances and iterations share the nodes, so the instance and the
// scope are parts of it.
func (w *scopeHandlerWatch) ID() string {
	return "scope-handler:" + w.inst.ID() + ":" + string(w.path) + ":" +
		w.start.ID() + ":" + w.def.ID()
}

// ProcessEvent is called by the hub when the handler's trigger fires: it emits
// evScopeHandlerFire to the loop, where the fire is arbitrated against the
// scope's interrupting budget and run (ADR-023, §2.10). Runs off the hub
// goroutine — it only emits, never mutates loop state.
func (w *scopeHandlerWatch) ProcessEvent(
	_ context.Context,
	eDef flow.EventDefinition,
) error {
	w.inst.emit(trackEvent{
		kind:    evScopeHandlerFire,
		handler: w,
		eDef:    eDef,
	})

	return nil
}

// armScopeHandlers arms the Event Sub-Processes of a scope that opens (ADR-023, §2.10).
// One that can't be armed fails the instance: the scope can't honor what it declares.
func (ls *loopState) armScopeHandlers(
	ctx context.Context,
	nodes []flow.Node,
	path scope.DataPath,
) {
	if err := ls.guardScope(ctx, nodes, path); err != nil {
		ls.inst.fail(err)
		// the stop withdraws what was armed before the failure
		ls.stopAll()
	}
}

// guardScope arms every Event Sub-Process declared directly in nodes at
// the scope path (ADR-023, §2.10): the boundary-watch pattern lifted from an
// activity's window to a scope's window. Called when a scope opens (the
// enclosing composite's inner nodes), and for the open scopes and the root (the
// process's top-level nodes) at the start of the loop. A scope with no event
// sub-processes arms nothing. Runs on the loop goroutine.
func (ls *loopState) guardScope(
	ctx context.Context,
	nodes []flow.Node,
	path scope.DataPath,
) error {
	if ls.stopping {
		return nil
	}

	ws := make([]*scopeHandlerWatch, 0, len(nodes))

	for _, n := range nodes {
		if !isEventSubHandler(n) {
			continue
		}

		start, def, ok := triggeredStartOf(n)
		if !ok {
			// Validate guarantees exactly one triggered start with one
			// definition, so this is unreachable for a validated model.
			continue
		}

		w := &scopeHandlerWatch{
			inst: ls.inst, handler: n, start: start, def: def, path: path,
			interrupting: isInterrupting(start),
		}

		if err := ls.armHandler(w); err != nil {
			ls.scopeHandlers[path] = append(ls.scopeHandlers[path], ws...)

			return errs.New(
				errs.M("arm event sub-process handler %q failed", n.ID()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		ws = append(ws, w)
		ls.reportHandler(w, observability.PhaseArmed)
	}

	if len(ws) == 0 {
		return nil
	}

	ls.scopeHandlers[path] = append(ls.scopeHandlers[path], ws...)

	// Arm the Conditional-start subscriptions AFTER the watch list landed, so
	// an arm-time-true edge that fires immediately sees a consistent registry
	// (the armCondBoundary discipline). One that has fired may have disarmed the rest.
	for _, w := range ws {
		if w.loopOwned && slices.Contains(ls.scopeHandlers[path], w) {
			ls.armCondScopeHandler(ctx, w)
		}
	}

	return nil
}

// armHandler gives the handler the source of its trigger, with what the record holds of
// it (ADR-033, §2.1, item 10).
func (ls *loopState) armHandler(w *scopeHandlerWatch) error {
	rec := ls.inst.handlerPlans[handlerKey{w.path, w.handler.ID()}]

	// A Conditional, Error, Escalation, or Compensation start is not a hub
	// waiter: the Conditional is loop-owned (armed as a condWatch by guardScope); an
	// Error is caught by the scope-chain walk (ADR-023, §2.6) at the throw site
	// (matchErrorScopeChain), an Escalation likewise
	// (matchEscalationScopeChain), and a Compensation start is its enclosing
	// Sub-Process's own compensation handler — recorded into the parent's
	// completion ledger at scope completion (recordScopeCompletion, ADR-026,
	// §2.3) — never hub-armed.
	switch w.def.Type() {
	case flow.TriggerConditional:
		w.loopOwned, w.met = true, rec.Met

		return nil

	case flow.TriggerError, flow.TriggerEscalation, flow.TriggerCompensation:
		return nil

	case flow.TriggerTimer:
		if err := ls.planHandler(w, rec); err != nil {
			return err
		}

		if w.spent {
			return nil
		}
	}

	if err := ls.inst.RegisterEvent(w, w.def); err != nil {
		return err
	}

	w.registered = true

	return nil
}

// planHandler fixes the deadlines of a timer: the recorded ones, or those of its
// expressions, which are read only here. The hub takes them from the watch
// (TimerDeadlineHint), and a recorded deadline that has passed fires at once.
func (ls *loopState) planHandler(
	w *scopeHandlerWatch, rec checkpoint.HandlerRecord,
) (err error) {
	if rec.Timer != nil {
		w.deadline, w.cycles, w.spent = rec.Timer.Deadline, rec.Timer.CyclesLeft, rec.Fired
	} else if w.deadline, w.cycles, err = waiters.TimerPlan(w.def, w, ls.inst); err != nil {
		return err
	}

	if w.cycles > 1 {
		w.interval, err = waiters.TimerInterval(w.def, w, ls.inst)
	}

	return err
}

// markInterrupted finds the restored scopes in which an interrupting handler runs. The
// record doesn't name them: such a handler has a token in the scope, or an incident. It
// comes before the tokens are spawned, because a boundary event that has come fires then
// (ADR-023, §2.10). Loop goroutine only.
func (ls *loopState) markInterrupted(initial []*track) {
	for _, t := range initial {
		if interruptsScope(t.currentStep().node) {
			ls.scopeInterrupted[t.scopePath] = true
		}
	}

	for _, inc := range ls.inst.incidents {
		// a dead letter may outlive its scope, and a later run has the same path
		if _, open := ls.scopes[inc.scopePath]; inc.scopeGone ||
			!open && inc.scopePath != ls.inst.sc.root ||
			!inc.state.open() && inc.state != incidentDeadLettered {
			continue
		}

		if node, ok := ls.incidentNode(inc); ok && interruptsScope(node) {
			ls.scopeInterrupted[inc.scopePath] = true
		}
	}
}

// rootIsOver says whether the record was taken when nothing was left to do in the root: an
// interrupting handler has ended there, and what it has interrupted isn't in the record.
// A restored token at a join runs again until it waits there, so it counts here.
func (ls *loopState) rootIsOver() bool {
	return ls.active == 0 && ls.inst.openIncidents() == 0 && ls.inst.deadLetters() == 0
}

// armRestoredHandlers arms the Event Sub-Processes of the root and of the restored scopes,
// the outer ones first. An interrupted scope has no armed handler any more, and neither has
// one that is ending or whose work is over (ADR-023, §2.10). Loop goroutine only, after
// the tracks and the incidents are back.
func (ls *loopState) armRestoredHandlers(ctx context.Context) error {
	// the plans describe the runs of the scopes that the record knows
	defer clear(ls.inst.handlerPlans)

	if root := ls.inst.sc.root; !ls.scopeInterrupted[root] && !ls.rootIsOver() {
		if err := ls.guardScope(ctx, rootNodes(ls.inst), root); err != nil {
			return err
		}
	}

	paths := slices.SortedFunc(maps.Keys(ls.scopes), func(a, b scope.DataPath) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
	})

	for _, path := range paths {
		// a condition that is true fires while it is armed, and the scopes under it go
		entry, open := ls.scopes[path]
		if !open || ls.scopeInterrupted[path] || entry.endPending != "" ||
			entry.drainPending || ls.inCanceled(path) {
			continue
		}

		sh, ok := entry.node.(scopeHost)
		if !ok {
			continue
		}

		if err := ls.guardScope(ctx, sh.Nodes(), path); err != nil {
			return err
		}
	}

	return nil
}

// interruptsScope says whether a token at node runs an Event Sub-Process that has
// interrupted its scope. A compensation handler interrupts nothing.
func interruptsScope(node flow.Node) bool {
	if !isEventSubHandler(node) {
		return false
	}

	start, def, ok := triggeredStartOf(node)

	return ok && def.Type() != flow.TriggerCompensation && isInterrupting(start)
}

// isInterrupting is the mode of a triggered start: interrupting, unless the node says
// otherwise.
func isInterrupting(start flow.EventNode) bool {
	si, ok := start.(interface{ IsInterrupting() bool })

	return !ok || si.IsInterrupting()
}

// handlersArmed reports whether an Event Sub-Process waits for a trigger that only
// this loop can receive. No holder stands in for one, so the instance has to stay in
// memory (ADR-007, §2.4). A timer that has fired its last time waits for nothing.
func (ls *loopState) handlersArmed() bool {
	for _, ws := range ls.scopeHandlers {
		for _, w := range ws {
			if (w.registered && !w.spent) || w.loopOwned {
				return true
			}
		}
	}

	return false
}

// disarmScopeHandlers tears down every handler armed at path (ADR-023, §2.10):
// the scope drained, was canceled, or its interrupting budget closed, so its
// handlers no longer guard anything. Best-effort hub unregister (a miss is the
// idempotent case). Runs on the loop goroutine.
func (ls *loopState) disarmScopeHandlers(path scope.DataPath) {
	for _, w := range ls.scopeHandlers[path] {
		if w.registered {
			if err := ls.inst.UnregisterEvent(w, w.def.ID()); err != nil {
				ls.inst.Logger().Debug("scope handler disarm failed",
					observability.AttrScopePath, string(path), observability.AttrWaiterID, w.ID(),
					observability.AttrEventDefinitionID, w.def.ID(), observability.AttrError, err.Error())
			}
		}

		ls.reportHandler(w, observability.PhaseDisarmed)
	}

	delete(ls.scopeHandlers, path)
	ls.clearCondScopeHandlers(path)
}

// reportHandler emits one Boundary-family fact for a scope handler's
// arm/disarm/fire lifecycle (ADR-013, §2.6) — the event-sub node, its trigger
// definition, and the scope path.
func (ls *loopState) reportHandler(
	w *scopeHandlerWatch,
	phase observability.Phase,
) {
	ls.inst.report(observability.Fact{
		Kind:     observability.KindBoundary,
		Phase:    phase,
		NodeID:   w.handler.ID(),
		NodeName: w.handler.Name(),
		Details: map[string]string{
			observability.AttrEventDefinitionID: w.def.ID(),
			observability.AttrScopePath:         string(w.path),
		},
	})
}

// fireScopeHandler applies an Event Sub-Process fire on the loop goroutine
// (ADR-023, §2.10) — the scope-level peer of fireBoundary. A late fire whose
// handler already disarmed (its scope closed, the budget spent) is void, the
// armedFor race guard one scope up. Otherwise a non-interrupting fire forks a
// concurrent handler, and an interrupting one is arbitrated against the scope's
// shared interrupting budget and runs the cancel-and-run.
func (ls *loopState) fireScopeHandler(ctx context.Context, ev trackEvent) {
	if ls.stopping {
		return
	}

	w := ev.handler
	if w == nil || !slices.Contains(ls.scopeHandlers[w.path], w) {
		return
	}

	// non-interrupting: fork a concurrent handler instance and leave the watch
	// armed to fire again — no budget, no sibling-cancel, no disarm, the
	// scope-level twin of a non-interrupting boundary.
	if !w.interrupting {
		if w.def.Type() == flow.TriggerTimer {
			w.cycles--
			w.spent = w.cycles <= 0
			w.deadline = ls.inst.now().Add(w.interval)
		}

		ls.reportHandler(w, observability.PhaseFired)
		ls.runNonInterruptingHandler(ctx, w, ev.eDef)

		return
	}

	if ls.scopeInterrupted[w.path] {
		// an interrupting handler (event-sub or boundary) already fired in this
		// scope — the budget is spent, this fire is suppressed.
		return
	}

	ls.reportHandler(w, observability.PhaseFired)
	ls.runScopeHandler(ctx, w, ev.eDef)
}

// runNonInterruptingHandler forks a concurrent handler instance for a
// non-interrupting fire (ADR-023, §2.10): it spawns the handler as a track in
// the enclosing scope with a UNIQUE child-scope segment (so concurrent fires of
// the same handler open distinct scopes instead of serializing through the
// re-entry queue) and that fire's payload bound into the enclosing scope — and
// it does NOT touch the scope's sibling tracks, the interrupting budget, or the
// watch (which stays armed, multi-shot). The enclosing scope's drain accounting
// holds it open until every live handler instance also drains. Runs on the loop
// goroutine.
func (ls *loopState) runNonInterruptingHandler(
	ctx context.Context,
	w *scopeHandlerWatch,
	payload flow.EventDefinition,
) {
	ht, err := newTrack(w.handler, ls.inst, nil)
	if err != nil {
		ls.inst.fail(errs.New(
			errs.M("couldn't start event sub-process %q", w.handler.ID()),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err)))
		ls.stopAll()

		return
	}

	// bind the trigger payload into the enclosing scope, read by the handler's
	// inner nodes via walk-up (as the interrupting handler does). Concurrent
	// non-interrupting handlers share this binding: the payload of a later
	// trigger replaces that of an earlier one (ADR-023, §2.10).
	if payload != nil {
		if err := ls.inst.sc.bindEventPayloadAt(w.path, payload); err != nil {
			ls.inst.fail(err)
			ls.stopAll()

			return
		}
	}

	ls.handlerSeq++
	ht.scopePath = w.path
	ht.scopeSeg = scopeSegment(w.handler) + "-" + strconv.Itoa(ls.handlerSeq)
	ls.inst.trackCount.Add(1)
	ls.spawn(ctx, ht)
}

// runScopeHandler executes the interrupting cancel-and-run for a fired handler
// (ADR-023, §2.10), shared by the trigger-fire path (fireScopeHandler), the
// Error-chain catch (matchErrorScopeChain) and the Escalation catch
// (catchEscalationHandler). It spends the scope's interrupting budget, binds the
// trigger's payload into the enclosing scope (the handler reads it by walk-up),
// spawns the handler as a track in that scope BEFORE canceling the siblings — so
// the enclosing scope's drain counter never prematurely hits zero — then closes
// the scope's remaining handlers. Runs on the loop goroutine.
func (ls *loopState) runScopeHandler(
	ctx context.Context,
	w *scopeHandlerWatch,
	payload flow.EventDefinition,
) {
	ls.scopeInterrupted[w.path] = true

	// the handler's own child scope (E/sp-handler): kept out of the sibling
	// cancel. The handler's executor opens it later, by a request to this loop.
	childPrefix, err := w.path.Append(scopeSegment(w.handler))
	if err != nil {
		ls.inst.fail(err)
		ls.stopAll()

		return
	}

	// bind the trigger's payload into the enclosing scope, so the handler's
	// inner nodes observe the event data by walking up from their own child
	// scope (one scope down from a born-from-event instance's root bind).
	if payload != nil {
		if err = ls.inst.sc.bindEventPayloadAt(w.path, payload); err != nil {
			ls.inst.fail(err)
			ls.stopAll()

			return
		}
	}

	// spawn the handler as a track in the enclosing scope; it reaches its
	// composite node and its executor opens the child scope (handleScopeOpen
	// → seedScope → handlerSeeds, the triggered start treated as fired).
	// spawn's incScope counts it into the enclosing scope before the canceled
	// siblings decrement it, so the scope stays open until the handler itself
	// drains.
	ht, err := newTrack(w.handler, ls.inst, nil)
	if err != nil {
		ls.inst.fail(errs.New(
			errs.M("couldn't start event sub-process %q", w.handler.ID()),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err)))
		ls.stopAll()

		return
	}

	ht.scopePath = w.path
	ls.inst.trackCount.Add(1)
	ls.spawn(ctx, ht)

	// cancel the enclosing scope's other tracks — its data plane STAYS OPEN, so
	// the handler runs in the parent's data context; the handler track and its
	// own child scope are kept.
	ls.interruptScopeSiblings(ctx, w.path, ht.ID(), childPrefix)

	// the scope is interrupted — its other handlers no longer guard it, and the
	// fired handler's own waiter is one-shot.
	ls.disarmScopeHandlers(w.path)
}

// interruptScopeSiblings stops every live track under path except the handler
// track keepID and its own child subtree keepPrefix, and closes the nested
// scopes among the canceled siblings — leaving the enclosing scope's own data
// plane and entry (and the handler's own scope) intact (ADR-023,
// §2.10). It mirrors cancelScope but preserves the scope itself: the handler
// runs on in it, and the stopped siblings decrement the scope's drain counter
// through their own evEnded (each goroutine returns and emits it), so the scope
// completes only once the handler also drains. A canceled nested track's later
// evEnded finds its entry already gone and no-ops, so no stray host-resume
// fires. Runs on the loop goroutine.
func (ls *loopState) interruptScopeSiblings(
	ctx context.Context,
	path scope.DataPath,
	keepID string,
	keepPrefix scope.DataPath,
) {
	for _, t := range ls.inst.tracks {
		if t.ID() == keepID || underScope(t.scopePath, keepPrefix) ||
			!underScope(t.scopePath, path) {
			continue
		}

		t.stop()
		ls.interrupt(t)
	}

	// a step that has failed and waits for the operator is canceled with the
	// others (ADR-036, §2.4)
	ls.overtakeIncidents(ctx, func(inc *incident) bool {
		return underScope(inc.scopePath, path) &&
			!underScope(inc.scopePath, keepPrefix)
	})

	// close the nested scopes STRICTLY under path (the siblings' own
	// composites), deepest-first; path itself and the handler's own child
	// scope (keepPrefix) are preserved.
	sub := []scope.DataPath{}

	for p := range ls.scopes {
		if len(p) > len(path) && underScope(p, path) &&
			!underScope(p, keepPrefix) {
			sub = append(sub, p)
		}
	}

	slices.SortFunc(sub, func(a, b scope.DataPath) int {
		return len(b) - len(a)
	})

	for _, p := range sub {
		entry := ls.scopes[p]
		ls.removeScope(p)
		ls.disarmScopeHandlers(p)

		if err := ls.inst.sc.plane.CloseScope(p); err != nil {
			ls.inst.Logger().Debug("interrupted-scope close failed",
				observability.AttrScopePath, string(p), observability.AttrError, err.Error())
		}

		ls.reportScope(observability.PhaseCanceled, entry.node, p,
			scopeLoopCounter(entry.node, entry.host))
	}
}

// disarmAllScopeHandlers tears down every armed handler across all scopes: the
// instance is finishing (finish), or it is terminating or doesn't belong to this
// engine any more (forget), so no handler here guards anything (ADR-023, §2.10).
func (ls *loopState) disarmAllScopeHandlers() {
	for path := range ls.scopeHandlers {
		ls.disarmScopeHandlers(path)
	}
}

// rootNodes returns the process's top-level nodes as a slice — the source for
// arming the instance-root Event Sub-Process handlers.
func rootNodes(inst *Instance) []flow.Node {
	if inst.s == nil {
		return nil
	}

	nodes := make([]flow.Node, 0, len(inst.s.Nodes))
	for _, n := range inst.s.Nodes {
		nodes = append(nodes, n)
	}

	return nodes
}

// handlerSeeds returns the seed nodes for an Event Sub-Process scope: the
// targets of its triggered start's outgoing flows — the start is treated as
// already fired, so its successors run, each with the flow that brought it: it may be a
// join (ADR-023, §2.10). Empty when the start
// has no outgoing (a degenerate handler).
func handlerSeeds(sh scopeHost) []successor {
	start, _, ok := triggeredStartOf(sh)
	if !ok {
		return nil
	}

	targets := make([]successor, 0, len(start.Outgoing()))
	for _, f := range start.Outgoing() {
		targets = append(targets, successor{node: f.Target().Node(), inFlow: f})
	}

	return targets
}

// triggeredStartOf returns the single triggered Start Event of an event
// sub-process node and its one trigger definition. ok is false if the node is
// not a container or its shape is unexpected (Validate prevents that for a
// registered model).
func triggeredStartOf(n flow.Node) (flow.EventNode, flow.EventDefinition, bool) {
	c, ok := n.(interface{ Nodes() []flow.Node })
	if !ok {
		return nil, nil, false
	}

	for _, inner := range c.Nodes() {
		en, ok := inner.(flow.EventNode)
		if !ok || en.EventClass() != flow.StartEventClass {
			continue
		}

		defs := en.Definitions()
		if len(defs) == 1 {
			return en, defs[0], true
		}
	}

	return nil, nil, false
}
