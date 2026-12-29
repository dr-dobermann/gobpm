package instance

import (
	"context"
	"strconv"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// The compensation sweep (ADR-026, §2.2, §2.4 and §2.6): a Compensation throw
// resolves DIRECTLY against the completion ledger — never the hub. Targeted
// (activityRef) or scope-wide (reverse completion order), handlers run
// SEQUENTIALLY as spawned tracks; a wait-for-completion thrower parks and
// resumes when the sweep drains. Unresolved compensation is logged, never
// silent, never a fault. All state is loop-owned.

// compensationDoneTrigger is the internal trigger of the sweep-completion
// sentinel the loop delivers to a parked wait-throw (the scopeDone pattern).
const compensationDoneTrigger flow.EventTrigger = "gobpm:compensation-done"

// compensationDone is the synthetic completion delivered to the parked
// thrower's evtCh when the sweep drains.
type compensationDone struct {
	flow.EventDefinition
}

// newCompensationDone mints one completion sentinel.
func newCompensationDone() *compensationDone {
	return &compensationDone{}
}

// GetItemsList reports no payload: the sentinel embeds a nil
// flow.EventDefinition, so without this override the promoted method
// nil-derefs the moment anything asks — and the delivery path asks every
// definition for its item (track.deliver's capture).
func (*compensationDone) GetItemsList() []*data.ItemDefinition { return nil }

// Type implements flow.EventDefinition for the sentinel.
func (*compensationDone) Type() flow.EventTrigger {
	return compensationDoneTrigger
}

// ID implements foundation identity for the sentinel (never registered).
func (*compensationDone) ID() string { return "gobpm-compensation-done" }

// compSweep is one in-flight compensation run: the remaining entries (already
// in invocation order), the parked thrower to resume (nil for a
// fire-and-forget throw), and the scope context handlers spawn in.
type compSweep struct {
	thrower *track
	// txHost tags a Transaction-abort sweep (ADR-028, §2.3): when set, the sweep
	// drives finalizeTransaction (terminate residuals, exit via the Cancel
	// boundary) once it drains, instead of resuming a parked compensation thrower.
	txHost *track
	path   scope.DataPath
	queue  []*ledgerEntry
	wait   bool
}

// applyCompensate resolves a Compensation throw (ADR-026, §2.2 and §2.4):
// report Thrown, collect the targeted entry or the scope's whole ledger in
// reverse completion order (consuming them — a compensated entry leaves the
// ledger), and start the sequential sweep. A wait-for-completion thrower is
// registered parked-and-undelivered so the drain can resume it. Runs on the
// loop goroutine.
func (ls *loopState) applyCompensate(ctx context.Context, ev trackEvent) {
	if ev.compWait {
		ls.waiting[ev.track.ID()] = struct{}{}
	}

	details := map[string]string{
		observability.AttrScopePath: string(ev.track.scopePath),
	}
	if ev.compRef != "" {
		details[observability.AttrActivityRef] = ev.compRef
	}

	ls.inst.report(observability.Fact{
		Kind:    observability.KindCompensation,
		Phase:   observability.PhaseThrown,
		Details: details,
	})

	sweep := &compSweep{
		path: ev.track.scopePath,
		wait: ev.compWait,
	}
	if ev.compWait {
		sweep.thrower = ev.track
	}

	sweep.queue = ls.collectCompensation(ev.track.scopePath, ev.compRef)

	if len(sweep.queue) == 0 {
		ls.reportUnresolvedCompensation(ev)
		ls.finishSweep(ctx, sweep)

		return
	}

	ls.runNextCompensation(ctx, sweep)
}

// collectCompensation consumes the matching ledger entries at path: the one
// targeted entry (searched through folded children too), or — scope-wide —
// every entry in REVERSE completion order (ADR-026, §2.4; folded children of a
// swept entry ride with their parent entry and are not separately queued in
// this landing — recursive default compensation is ADR-026's designed-for).
func (ls *loopState) collectCompensation(
	path scope.DataPath,
	ref string,
) []*ledgerEntry {
	book := ls.ledgers[path]

	if ref == "" {
		delete(ls.ledgers, path)

		out := make([]*ledgerEntry, 0, len(book))
		for i := len(book) - 1; i >= 0; i-- {
			if book[i].handlerID != "" {
				out = append(out, book[i])
			}
		}

		return out
	}

	rest, found := extractLedgerEntry(book, ref)
	ls.ledgers[path] = rest

	if found == nil || found.handlerID == "" {
		return nil
	}

	return []*ledgerEntry{found}
}

// extractLedgerEntry removes and returns the entry with activityID == ref,
// searching folded children recursively (a targeted throw may address an
// activity inside a completed Sub-Process — ADR-026, §2.2).
func extractLedgerEntry(
	book []*ledgerEntry,
	ref string,
) ([]*ledgerEntry, *ledgerEntry) {
	for i, le := range book {
		if le.activityID == ref {
			return append(book[:i:i], book[i+1:]...), le
		}

		if rest, found := extractLedgerEntry(le.folded, ref); found != nil {
			le.folded = rest

			return book, found
		}
	}

	return book, nil
}

// runNextCompensation pops the sweep's next entry, reports Compensating, and
// spawns its handler as a track (the runScopeHandler spawn shape). The sweep
// advances on the handler track's evEnded and aborts on its evFailed.
func (ls *loopState) runNextCompensation(ctx context.Context, sweep *compSweep) {
	if ls.stopping || len(sweep.queue) == 0 {
		ls.finishSweep(ctx, sweep)

		return
	}

	le := sweep.queue[0]
	sweep.queue = sweep.queue[1:]

	handler, ok := ls.compensationNodeByID(le.handlerID)
	if !ok {
		ls.inst.fail(errs.New(
			errs.M("compensation handler %q of %q isn't in the instance graph",
				le.handlerName, le.activityName),
			errs.C(errorClass, errs.ObjectNotFound)))
		ls.stopAll()

		return
	}

	ls.inst.report(observability.Fact{
		Kind:     observability.KindCompensation,
		Phase:    observability.PhaseCompensating,
		NodeID:   le.activityID,
		NodeName: le.activityName,
		Details: map[string]string{
			observability.AttrScopePath: string(sweep.path),
			observability.AttrOrdinal:   strconv.Itoa(le.ordinal),
		},
	})

	ht, err := newTrack(handler, ls.inst, nil)
	if err != nil {
		ls.inst.fail(errs.New(
			errs.M("couldn't start compensation handler %q", le.handlerName),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err)))
		ls.stopAll()

		return
	}

	ht.scopePath = sweep.path
	if le.handlerEventSub {
		// the handler is a compensation Event Sub-Process: it parks as a scope host
		// and its fresh child scope is seeded with the snapshot at open (shadowing
		// reads).
		ht.compScopeSeed = le.snapshot
	} else {
		// a boundary-handler activity reads the snapshot through its frame;
		// its writes commit to the live scope (ADR-026, §2.5).
		ht.compFrameSeed = le.snapshot
	}

	ls.sweeps[ht.ID()] = &sweepRun{sweep: sweep, entry: le}
	ls.inst.trackCount.Add(1)
	ls.spawn(ctx, ht)
}

// compensationNodeByID resolves a handler node in the instance's cloned graph:
// the top-level node map first, then a walk into each composite's inner graph
// (a handler recorded from inside a Sub-Process — its boundary-linked activity
// or its compensation Event Sub-Process — lives there, not at the top level).
func (ls *loopState) compensationNodeByID(id string) (flow.Node, bool) {
	if n, ok := ls.inst.s.Nodes[id]; ok {
		return n, true
	}

	var find func(nodes []flow.Node) (flow.Node, bool)
	find = func(nodes []flow.Node) (flow.Node, bool) {
		for _, n := range nodes {
			if n.ID() == id {
				return n, true
			}

			if c, ok := n.(interface{ Nodes() []flow.Node }); ok {
				if f, found := find(c.Nodes()); found {
					return f, true
				}
			}
		}

		return nil, false
	}

	for _, n := range ls.inst.s.Nodes {
		if c, ok := n.(interface{ Nodes() []flow.Node }); ok {
			if f, found := find(c.Nodes()); found {
				return f, true
			}
		}
	}

	return nil, false
}

// sweepRun ties a spawned handler track to its sweep and the entry it
// compensates, for the evEnded/evFailed hooks.
type sweepRun struct {
	sweep *compSweep
	entry *ledgerEntry
}

// compensationTrackEnded advances the sweep when a handler track finishes
// (ADR-026, §2.7): an end reports Compensated, also for a handler that was
// canceled, and runs the next entry unless the instance is stopping; a failure
// aborts the sweep (#434) — the handler's fault travels the ordinary Error chain
// (`Compensating → Failed`). When the sweep is over either way, finishSweep
// resumes the thrower. Returns false when the track is not a sweep handler. Runs
// on the loop goroutine.
func (ls *loopState) compensationTrackEnded(
	ctx context.Context,
	t *track,
	failed bool,
) bool {
	run, ok := ls.sweeps[t.ID()]
	if !ok {
		return false
	}

	delete(ls.sweeps, t.ID())

	if failed {
		ls.finishSweep(ctx, run.sweep)

		return true
	}

	ls.inst.report(observability.Fact{
		Kind:     observability.KindCompensation,
		Phase:    observability.PhaseCompensated,
		NodeID:   run.entry.activityID,
		NodeName: run.entry.activityName,
		Details: map[string]string{
			observability.AttrScopePath: string(run.sweep.path),
			observability.AttrOrdinal:   strconv.Itoa(run.entry.ordinal),
		},
	})

	ls.runNextCompensation(ctx, run.sweep)

	return true
}

// finishSweep resumes a wait-for-completion thrower once the sweep has
// drained (or resolved to nothing / aborted): the loop delivers the
// completion sentinel through the standard parked-dispatch contract. On a
// stopping instance the resume is dropped — the teardown already closed the
// parked tracks' channels (the fireScopeHandler stopping discipline).
func (ls *loopState) finishSweep(ctx context.Context, sweep *compSweep) {
	// a Transaction-abort sweep: the ACID-like compensation barrier drained, so
	// finalize the abort — terminate the residual tracks and exit via the Cancel
	// boundary (ADR-028, §2.3). Skipped while stopping: a tearing-down instance
	// abandons the exit.
	if sweep.txHost != nil {
		if !ls.stopping {
			ls.finalizeTransaction(ctx, sweep)
		}

		return
	}

	if ls.stopping || !sweep.wait || sweep.thrower == nil {
		return
	}

	ls.dispatchToParked(ctx, trackEvent{
		kind:  evDeliver,
		track: sweep.thrower,
		eDef:  newCompensationDone(),
	})

	sweep.thrower = nil // resume once
}

// adoptRestoredSweeps resumes the checkpoint-recorded compensation sweeps
// (ADR-033, §2.10): the queue rebuilds from the records with the RUNNING
// entry prepended — its handler re-runs (an effect; at-least-once per
// ADR-033, §2.3, well-defined over the immutable snapshot) — the parked
// thrower re-registers for the drain's sentinel, and a Transaction-abort
// sweep re-marks its scope aborting so residual drains keep deferring to
// finalizeTransaction. What the interrupted handlers had called is ended first, also for
// a sweep whose scope is canceled. Runs on the loop goroutine, after the initial spawns.
func (ls *loopState) adoptRestoredSweeps(ctx context.Context) error {
	if err := ls.endHandlerCalls(); err != nil {
		return err
	}

	for i := range ls.inst.restoredSweeps {
		rec := &ls.inst.restoredSweeps[i]

		sweep := &compSweep{
			path: scope.DataPath(rec.ScopePath),
			wait: rec.Wait,
		}

		// a track spawned before may have canceled the scope of the sweep
		if ls.scopeCanceled(sweep.path) {
			continue
		}

		if rec.ThrowerTrack != "" {
			thrower, ok := ls.inst.tracks[rec.ThrowerTrack]
			if !ok {
				return errs.New(
					errs.M("restored sweep names thrower track %q, which "+
						"the track table does not carry", rec.ThrowerTrack),
					errs.C(errorClass, errs.InvalidState))
			}

			sweep.thrower = thrower
			ls.waiting[thrower.ID()] = struct{}{}
		}

		if rec.TxHostTrack != "" {
			txHost, ok := ls.inst.tracks[rec.TxHostTrack]
			if !ok {
				return errs.New(
					errs.M("restored sweep names Transaction host %q, which "+
						"the track table does not carry", rec.TxHostTrack),
					errs.C(errorClass, errs.InvalidState))
			}

			sweep.txHost = txHost

			if entry, ok := ls.scopes[sweep.path]; ok {
				entry.aborting = true
			}
		}

		// the running entry re-runs, then the remaining queue in order.
		recs := make([]*checkpoint.LedgerRecord, 0, len(rec.Queue)+1)
		if rec.Running != nil {
			recs = append(recs, rec.Running)
		}

		for j := range rec.Queue {
			recs = append(recs, &rec.Queue[j])
		}

		for _, lr := range recs {
			entry, err := ledgerEntryFromRecord(ctx, lr)
			if err != nil {
				return err
			}

			sweep.queue = append(sweep.queue, entry)
		}

		ls.runNextCompensation(ctx, sweep)
	}

	return nil
}

// scopeCanceled reports whether path is a sub-process scope that isn't open any
// more.
func (ls *loopState) scopeCanceled(path scope.DataPath) bool {
	_, open := ls.scopes[path]

	return !open && path != ls.inst.sc.root
}

// reportUnresolvedCompensation logs a throw that resolved to nothing — an
// unknown or never-completed activityRef, one whose entry has no handler of its
// own, or a scope-wide sweep over a ledger that is empty or has no entry with a
// handler (ADR-026, §2.6). It is NOT a fault — execution continues; the fact
// echoes at Warn (the cross-cutting uncaught-events-always-log rule).
func (ls *loopState) reportUnresolvedCompensation(ev trackEvent) {
	details := map[string]string{
		observability.AttrScopePath: string(ev.track.scopePath),
	}
	if ev.compRef != "" {
		details[observability.AttrActivityRef] = ev.compRef
	}

	ls.inst.report(observability.Fact{
		Kind:    observability.KindCompensation,
		Phase:   observability.PhaseUnresolved,
		Details: details,
	})
}

// seedFrame gives a compensation handler the snapshot of its activity as the local data
// of its frame (ADR-026, §2.5): reads resolve there first, and a commit doesn't touch
// them. They are copies, so another run of the handler reads the same. Runs on the
// handler track's goroutine.
func seedFrame(f *scope.Frame, seed []data.Data) error {
	local := make([]data.Data, 0, len(seed))

	for _, d := range seed {
		cp, err := cloneNamed(d.Name(), d)
		if err != nil {
			return errs.New(
				errs.M("couldn't copy %q of the compensation snapshot", d.Name()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		local = append(local, cp)
	}

	return f.BindLocal(local...)
}

// applyThrowPropagation routes the non-fault throw propagations — Escalation
// and Compensation — keeping the loop's apply dispatch under its complexity
// budget.
func (ls *loopState) applyThrowPropagation(ctx context.Context, ev trackEvent) {
	if ev.kind == evEscalate {
		ls.applyEscalate(ctx, ev)

		return
	}

	ls.applyCompensate(ctx, ev)
}
