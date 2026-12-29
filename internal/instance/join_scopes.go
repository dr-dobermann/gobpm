package instance

import (
	"strconv"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// scopeRunID names one run of the scope at path. Passes in turn open their scopes under
// one path, so the path alone doesn't tell a late token of an ended pass from a token of
// the present one (ADR-005, §2.4.1).
func scopeRunID(path scope.DataPath, run int) string {
	return string(path) + "#" + strconv.Itoa(run)
}

// openScope puts the entry of an opened scope into the table and numbers its run. Every
// entry comes into the table here. Loop goroutine only.
func (ls *loopState) openScope(path scope.DataPath, entry *scopeEntry) {
	ls.scopeRuns++
	entry.runID = scopeRunID(path, ls.scopeRuns)
	ls.scopes[path] = entry
}

// removeScope takes a scope out of the table, and the joins forget what arrived in it.
// Every entry leaves the table here. Loop goroutine only.
func (ls *loopState) removeScope(path scope.DataPath) {
	entry, ok := ls.scopes[path]
	if !ok {
		return
	}

	delete(ls.scopes, path)
	ls.endJoins(entry.runID)
}

// runIDOf names the present run of the scope at path. The root has one run, which lasts
// as long as the instance.
func (ls *loopState) runIDOf(path scope.DataPath) string {
	if entry, ok := ls.scopes[path]; ok {
		return entry.runID
	}

	return scopeRunID(path, 0)
}

// joins lists the converging nodes of the instance, those inside the composites too.
func (ls *loopState) joins() []exec.JoinScopes {
	if ls.joinNodes != nil || ls.inst.s == nil {
		return ls.joinNodes
	}

	ls.joinNodes = []exec.JoinScopes{}

	ls.inst.s.Walk(func(n flow.Node) bool {
		if j, ok := n.(exec.JoinScopes); ok && len(n.Incoming()) > 1 {
			ls.joinNodes = append(ls.joinNodes, j)
		}

		return true
	})

	return ls.joinNodes
}

// endJoins makes every join forget a run of a scope that is over.
func (ls *loopState) endJoins(runID string) {
	for _, j := range ls.joins() {
		j.EndScope(runID)
	}
}

// withdrawArrival takes back what a canceled track has marked at a join. Without it a
// join would count a branch that has no token (ADR-005, §2.4.1).
func (ls *loopState) withdrawArrival(t *track) {
	for _, j := range ls.joins() {
		j.Withdraw(t.scopeID, t.ID())
	}
}

// cancelAtJoin marks a canceled token that has waited at a Parallel join. It has no
// goroutine to do it, so the loop is the only writer of its state.
func cancelAtJoin(t *track) {
	if t.inState(TrackAwaitingMerge) {
		t.updateState(TrackCanceled)
	}
}

// cancelLeftovers ends the tokens that still wait at a Parallel join of a scope that has
// completed: such a token doesn't hold its scope (ADR-005, §2.4.1). A record would
// otherwise carry them under the path of the next pass. They have no goroutine, so the
// loop is the only writer of their state.
func (ls *loopState) cancelLeftovers(runID string) {
	for id := range ls.position {
		t := ls.inst.tracks[id]
		if t == nil || t.scopeID != runID || !t.inState(TrackAwaitingMerge) {
			continue
		}

		t.updateState(TrackCanceled)
		ls.clearPosition(t)
	}
}

// scopePositions are the positions of the tokens that run in one run of a scope. A track
// that is interrupted keeps its position until its end, for the compensation ledger, but
// it can't bring a token to a join any more.
func (ls *loopState) scopePositions(runID string) map[string]flow.Node {
	pos := map[string]flow.Node{}

	for id, node := range ls.position {
		if t := ls.inst.tracks[id]; t != nil &&
			t.scopeID == runID && !t.interrupted {
			pos[id] = node
		}
	}

	return pos
}
