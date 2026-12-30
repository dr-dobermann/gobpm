package instance

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// waitsAtJoin says whether nothing but another token can move t: it waits at a Parallel
// join without a goroutine, or it is parked at another one. Loop goroutine only.
func (ls *loopState) waitsAtJoin(t *track) bool {
	if t.interrupted {
		return false
	}

	_, parked := ls.parked[t.ID()]

	return parked || (!t.running && t.inState(TrackAwaitingMerge))
}

// tokenLeft says whether a token waits at a Parallel join of a run of a scope. Nothing
// counts such a token in its scope, but the scope isn't complete as long as it is there
// (ADR-005, §2.4.1).
func (ls *loopState) tokenLeft(runID string) bool {
	for id := range ls.position {
		t := ls.inst.tracks[id]
		if t != nil && t.scopeID == runID && t.inState(TrackAwaitingMerge) {
			return true
		}
	}

	return false
}

// awaitsJoin says whether the instance goes on only for a token at a Parallel join of its
// root scope: an event or the host may still end the wait. With an incident the instance
// leaves memory (ADR-033, §2.4).
func (ls *loopState) awaitsJoin() bool {
	return !ls.stopping && !ls.detached && !ls.dehydrating &&
		ls.inst.openIncidents() == 0 && ls.inst.deadLetters() == 0 &&
		ls.tokenLeft(ls.runIDOf(ls.inst.sc.root))
}

// reportStandstills reports every scope in which nothing is left but tokens that wait at
// joins (ADR-005, §2.4.1), once for each standstill. It runs after every turn of the loop,
// so a scope in which something moves is seen moving in between.
func (ls *loopState) reportStandstills() {
	if ls.stopping || ls.detached || ls.dehydrating {
		return
	}

	still := ls.standstills()

	for runID, waiting := range still {
		if _, reported := ls.stalled[runID]; !reported {
			ls.reportStalled(runID, waiting)
		}
	}

	ls.stalled = still
	ls.checkDeadlock()
}

// deadlockPolicy is the capability by which the engine says what becomes of an instance
// in a deadlock (ADR-005, §2.4.1). It is read by assertion, so the contract
// renv.EngineRuntime doesn't grow a method.
type deadlockPolicy interface {
	TerminatesOnDeadlock() bool
}

// checkDeadlock reports a deadlock of the instance once and ends the instance if the
// policy of the engine says so.
func (ls *loopState) checkDeadlock() {
	was := ls.deadlocked

	ls.deadlocked = ls.inDeadlock()
	if was || !ls.deadlocked {
		return
	}

	// also the tokens at joins of a scope that waits for another one: it isn't among the
	// standstills
	var waiting []*track

	for id := range ls.position {
		if t := ls.inst.tracks[id]; t != nil && ls.waitsAtJoin(t) {
			waiting = append(waiting, t)
		}
	}

	joins := stuckJoins(waiting)

	ls.inst.report(observability.Fact{
		Kind:  observability.KindScope,
		Phase: observability.PhaseDeadlocked,
		Details: map[string]string{
			observability.AttrScopePath:    string(ls.inst.sc.root),
			observability.AttrWaitingJoins: missingFlows(joins),
		},
	})

	if p, ok := ls.inst.EngineRuntime.(deadlockPolicy); ok && p.TerminatesOnDeadlock() {
		ls.inst.fail(deadlockError(joins))
		ls.stopAll()
	}
}

// inDeadlock says whether only the host can move the instance: every token waits at a
// join, or for a scope or a compensation handler of which the same is true, and no event
// can come (ADR-005, §2.4.1). The watchers and the handlers have only events that come
// from outside a step: the others are found when they are thrown.
func (ls *loopState) inDeadlock() bool {
	// an operator may still answer a dead letter, also one whose scope is over; an open
	// incident has its token
	if len(ls.stalled) == 0 || ls.inst.deadLetters() > 0 ||
		ls.handlersArmed() || ls.boundariesArmed() {
		return false
	}

	held := map[string]struct{}{}

	for id := range ls.position {
		t := ls.inst.tracks[id]
		if t == nil {
			continue
		}

		if t.interrupted ||
			(!ls.waitsAtJoin(t) && !ls.waitsForScope(t) && !ls.waitsForSweep(t)) {
			return false
		}

		held[t.scopeID] = struct{}{}
	}

	// a scope without a token is about to open or to close, or it offers an activity: an
	// offer is made only when nothing runs in the Ad-Hoc Sub-Process
	for _, entry := range ls.scopes {
		if _, has := held[entry.runID]; !has {
			return false
		}
	}

	return true
}

// boundariesArmed says whether a boundary event may still come. A timer that has fired its
// last time doesn't, nor does an interrupting one whose scope is interrupted (fireBoundary).
func (ls *loopState) boundariesArmed() bool {
	for _, ww := range ls.watchers {
		for _, w := range ww {
			child, composite := ls.hostChildScope(w.host)
			spent := composite && w.boundary.CancelActivity() && ls.scopeInterrupted[child]

			if !w.fired && !spent {
				return true
			}
		}
	}

	return false
}

// waitsForScope says whether t waits for the end of scopes, its own or the one that has
// the place of its own. An iterated activity waits only if each of its iterations does:
// one that opens its scope or hands over its result is at work.
func (ls *loopState) waitsForScope(t *track) bool {
	if t.awaits() == awaitScope {
		return true
	}

	queued := map[int]struct{}{}

	for _, entry := range ls.scopes {
		for i := range entry.queue {
			r := &entry.queue[i]
			if r.host != t {
				continue
			}

			// a request without a segment is that of the only run
			if r.segment == "" {
				return true
			}

			queued[r.ordinal] = struct{}{}
		}
	}

	if len(queued) == 0 {
		return false
	}

	h := t.exec.Load()
	if h == nil {
		return false
	}

	d, ok := h.e.(*iterDecorator)

	return ok && d.waitsForScopes(queued)
}

// waitsForSweep says whether t has thrown a compensation and waits for its handlers.
func (ls *loopState) waitsForSweep(t *track) bool {
	for _, run := range ls.sweeps {
		if run.sweep.thrower == t {
			return true
		}
	}

	return false
}

// standstills finds the runs of scopes that stand still, with their waiting tokens. A
// token elsewhere holds its scope: a step that runs, a wait for an event, the host of an
// open child scope, an incident.
func (ls *loopState) standstills() map[string][]*track {
	var still map[string][]*track

	for id := range ls.position {
		if t := ls.inst.tracks[id]; t != nil && ls.waitsAtJoin(t) {
			if still == nil {
				still = map[string][]*track{}
			}

			still[t.scopeID] = append(still[t.scopeID], t)
		}
	}

	if still == nil {
		return nil
	}

	for id := range ls.position {
		if t := ls.inst.tracks[id]; t != nil && !ls.waitsAtJoin(t) {
			delete(still, t.scopeID)
		}
	}

	for path, entry := range ls.scopes {
		// a restored scope is asked when its host has come back to it
		if entry.awaitAttach || entry.endPending != "" || ls.inCanceled(path) {
			delete(still, entry.runID)
		}
	}

	return still
}

// reportStalled reports the standstill of one scope: its joins, and the flows of each
// that have brought no token.
func (ls *loopState) reportStalled(runID string, waiting []*track) {
	fact := observability.Fact{
		Kind:  observability.KindScope,
		Phase: observability.PhaseStalled,
		Details: map[string]string{
			observability.AttrScopePath:    string(waiting[0].scopePath),
			observability.AttrWaitingJoins: missingFlows(stuckJoins(waiting)),
		},
	}

	for _, entry := range ls.scopes {
		if entry.runID != runID {
			continue
		}

		fact.NodeID, fact.NodeName = entry.node.ID(), entry.node.Name()
		addLoopCounter(fact.Details, scopeFactOrdinal(entry))
	}

	ls.inst.report(fact)
}

// stuckJoin is a join in one run of a scope at which tokens wait, with the incoming flows
// that have brought none.
type stuckJoin struct {
	scope, runID string
	node         flow.Node
	missing      []string
}

// stuckJoins finds the joins at which the tokens of tt wait, sorted by scope and id.
func stuckJoins(tt []*track) []stuckJoin {
	type place struct{ runID, nodeID string }

	found := map[place]stuckJoin{}

	for _, t := range tt {
		step := t.currentStep()
		at := place{t.scopeID, step.node.ID()}

		j, seen := found[at]
		if !seen {
			j = stuckJoin{
				scope: string(t.scopePath), runID: t.scopeID, node: step.node,
				missing: []string{},
			}

			for _, in := range step.node.Incoming() {
				j.missing = append(j.missing, in.ID())
			}

			slices.Sort(j.missing)
		}

		j.missing = slices.DeleteFunc(j.missing,
			func(id string) bool { return cameBy(step.inFlow, id) })
		found[at] = j
	}

	return slices.SortedFunc(maps.Values(found), func(a, b stuckJoin) int {
		return cmp.Or(
			cmp.Compare(a.scope, b.scope),
			cmp.Compare(a.node.ID(), b.node.ID()),
			cmp.Compare(a.runID, b.runID))
	})
}

// missingFlows writes, for every join, the flows without a token, as JSON with sorted
// keys. A flow that is missing in any run of the scope of its join is named.
func missingFlows(joins []stuckJoin) string {
	missing := map[string][]string{}

	for _, j := range joins {
		id := j.node.ID()

		// not nil, which JSON writes as null
		all := append([]string{}, missing[id]...)
		all = append(all, j.missing...)
		slices.Sort(all)
		missing[id] = slices.Compact(all)
	}

	raw, err := json.Marshal(missing)
	if err != nil { // a map of strings has nothing that JSON can't hold
		return err.Error()
	}

	return string(raw)
}

// deadlockError names every join of a deadlock and what it lacks.
func deadlockError(joins []stuckJoin) error {
	parts := make([]string, 0, len(joins))

	for _, j := range joins {
		lack := "can't fire with the tokens it has"

		if len(j.missing) > 0 {
			quoted := make([]string, 0, len(j.missing))
			for _, f := range j.missing {
				quoted = append(quoted, strconv.Quote(f))
			}

			lack = "has no token of the flow " + strings.Join(quoted, ", ")
		}

		parts = append(parts,
			fmt.Sprintf("join %q in scope %q %s", j.node.ID(), j.scope, lack))
	}

	return errs.New(
		errs.M("instance is in a deadlock: %s", strings.Join(parts, "; ")),
		errs.C(errorClass, errs.InvalidState))
}

// cameBy says whether in is the flow flowID.
func cameBy(in *flow.SequenceFlow, flowID string) bool {
	return in != nil && in.ID() == flowID
}
