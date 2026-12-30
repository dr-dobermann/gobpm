package instance

import (
	"context"
	"slices"
	"strconv"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// How a compensation handler ends, and what becomes of its sweep (ADR-026, §2.11).

// sweepRun is one running handler of a sweep and its ledger entry. It is kept by the id of
// the handler's track, also while the handler has an open incident.
type sweepRun struct {
	sweep *compSweep
	entry *ledgerEntry
	// failing says that an error from inside the handler looks for its catcher.
	failing bool
}

// report tells how the handler stands.
func (r *sweepRun) report(ls *loopState, phase observability.Phase) {
	ls.inst.report(observability.Fact{
		Kind:     observability.KindCompensation,
		Phase:    phase,
		NodeID:   r.entry.activityID,
		NodeName: r.entry.activityName,
		Details: map[string]string{
			observability.AttrScopePath: string(r.sweep.path),
			observability.AttrOrdinal:   strconv.Itoa(r.entry.ordinal),
		},
	})
}

// endPhase is the phase of a handler that hasn't come to its end.
func (r *sweepRun) endPhase() observability.Phase {
	if r.failing {
		return observability.PhaseFailed
	}

	return observability.PhaseTerminated
}

// seedHandler gives the track of a handler the snapshot of its activity: an Event
// Sub-Process has it in its scope, an activity in its frame (ADR-026, §2.5).
func (le *ledgerEntry) seedHandler(ht *track) {
	if le.handlerEventSub {
		ht.compScopeSeed = le.snapshot
		ht.compFolded = le.folded
	} else {
		ht.compFrameSeed = le.snapshot
	}
}

// compensationTrackEnded goes on with a sweep whose handler is over. A handler that a
// boundary event of its own has canceled is over too, and it isn't done.
func (ls *loopState) compensationTrackEnded(ctx context.Context, t *track) {
	run, ok := ls.sweeps[t.ID()]
	if !ok {
		return
	}

	phase := observability.PhaseCompensated
	if !t.inState(TrackEnded) {
		phase = run.endPhase()
	}

	ls.endHandler(ctx, t.ID(), phase)
}

// endHandler reports the end of the handler with this track, if it is one, and starts the
// next one of its sweep.
func (ls *loopState) endHandler(
	ctx context.Context, trackID string, phase observability.Phase,
) {
	run, ok := ls.sweeps[trackID]
	if !ok {
		return
	}

	delete(ls.sweeps, trackID)
	run.report(ls, phase)
	ls.runNextCompensation(ctx, run.sweep)
}

// markFailing marks the handlers in which the track has failed, itself included, and
// returns them.
func (ls *loopState) markFailing(t *track) []*sweepRun {
	var runs []*sweepRun

	if run, ok := ls.sweeps[t.ID()]; ok {
		runs = append(runs, run)
	}

	for entry := ls.scopes[t.scopePath]; entry != nil; entry = ls.scopes[entry.parent] {
		if entry.host == nil {
			continue
		}

		if run, ok := ls.sweeps[entry.host.ID()]; ok {
			runs = append(runs, run)
		}
	}

	for _, run := range runs {
		run.failing = true
	}

	return runs
}

// catchError looks for the event that catches the error of the track, and reports whether
// there is one. A handler that the catcher ends has failed; one inside of which the error
// is caught goes on.
func (ls *loopState) catchError(ctx context.Context, t *track) bool {
	runs := ls.markFailing(t)

	caught := ls.matchErrorBoundary(ctx, t) || ls.matchErrorScopeChain(ctx, t)

	for id, run := range ls.sweeps {
		if !slices.Contains(runs, run) {
			continue
		}

		// a boundary event of a composite handler has canceled it, and its end is still
		// to come
		if ht := ls.inst.tracks[id]; ht == nil || !ht.interrupted {
			run.failing = false
		}
	}

	return caught
}

// breakOffSweeps ends the sweeps of the scopes under path, but not those under kept, if it
// is given: whatever ends the work of a scope ends its compensation too. What hasn't begun
// goes back into the ledger.
func (ls *loopState) breakOffSweeps(path, kept scope.DataPath) {
	for id, run := range ls.sweeps {
		at := run.sweep.path
		if !underScope(at, path) || kept != "" && underScope(at, kept) {
			continue
		}

		delete(ls.sweeps, id)
		run.report(ls, run.endPhase())
		ls.returnToLedger(run.sweep)

		if run.sweep.txHost != nil {
			ls.dropAbort(at)
		}
	}

	for at := range ls.aborts {
		if underScope(at, path) && (kept == "" || !underScope(at, kept)) {
			ls.dropAbort(at)
		}
	}
}

// dropAbort forgets the abort of a Transaction: if its scope goes on, it isn't being
// canceled any more (ADR-028, §2.3).
func (ls *loopState) dropAbort(at scope.DataPath) {
	delete(ls.aborts, at)

	if entry, ok := ls.scopes[at]; ok {
		entry.aborting = false
	}
}

// returnToLedger puts the entries that the sweep hasn't begun back, in the order of their
// completion. What has completed since is younger.
func (ls *loopState) returnToLedger(sweep *compSweep) {
	if len(sweep.queue) == 0 {
		return
	}

	back := slices.Clone(sweep.queue)
	slices.Reverse(back)

	sweep.queue = nil
	ls.ledgers[sweep.path] = append(back, ls.ledgers[sweep.path]...)
}

// moveHandler gives the sweep of a handler that has failed the track of its next attempt,
// with the snapshot of the first one.
func (ls *loopState) moveHandler(failedID string, attempt *track) {
	run, ok := ls.sweeps[failedID]
	if !ok {
		return
	}

	delete(ls.sweeps, failedID)
	ls.sweeps[attempt.ID()] = run
	run.entry.seedHandler(attempt)
}

// compensatedScope is the scope that a throw in at compensates. A throw in an Event
// Sub-Process means the scope around it (ADR-026, §2.2), unless it names an activity that
// the handler has completed itself. A handler of a compensation undoes a scope that is over,
// and a throw in it means what was completed there: its own scope has these entries.
func (ls *loopState) compensatedScope(at scope.DataPath, ref string) scope.DataPath {
	for {
		entry, ok := ls.scopes[at]
		if !ok || !isEventSubHandler(entry.node) {
			return at
		}

		if ls.undoes(at) {
			return at
		}

		if ref != "" && holdsEntry(ls.ledgers[at], ref) {
			return at
		}

		at = entry.parent
	}
}

// undoes reports whether at is the scope of an Event Sub-Process that runs as the handler
// of a compensation.
func (ls *loopState) undoes(at scope.DataPath) bool {
	entry, ok := ls.scopes[at]
	if !ok || entry.host == nil || !isEventSubHandler(entry.node) {
		return false
	}

	_, undoes := ls.sweeps[entry.host.ID()]

	return undoes
}

// holdsEntry reports whether a targeted throw finds the activity in the ledger.
func holdsEntry(book []*ledgerEntry, ref string) bool {
	return slices.ContainsFunc(book, func(le *ledgerEntry) bool {
		return le.activityID == ref && le.handlerID != "" || holdsEntry(le.folded, ref)
	})
}
