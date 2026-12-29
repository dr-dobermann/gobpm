package instance

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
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

	if !isEventSubHandler(entry.node) {
		return
	}

	// an Event Sub-Process works in the scope around it (ADR-023, §2.10)
	if err := ls.inst.sc.plane.PassResults(path, ownNames(entry.node)...); err != nil {
		ls.failInvariant("the scope of a handler isn't open: %v", err)
	}
}

// ownNames are the names of the Data Objects that a Sub-Process declares.
func ownNames(node flow.Node) []string {
	h, ok := node.(dataObjectHost)
	if !ok {
		return nil
	}

	dobjs := h.DataObjects()
	names := make([]string, 0, len(dobjs))

	for _, do := range dobjs {
		names = append(names, do.Name())
	}

	return names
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

	for _, inc := range ls.inst.incidents {
		if t := ls.inst.tracks[inc.trackID]; t != nil && t.scopeID == entry.runID {
			inc.scopeGone = true
		}
	}
}

// runIDOf names the present run of the scope at path. The root has one run, which lasts
// as long as the instance.
func (ls *loopState) runIDOf(path scope.DataPath) string {
	if entry, ok := ls.scopes[path]; ok {
		return entry.runID
	}

	return scopeRunID(path, 0)
}

// joinGraph is what the joins need to know of the graph of the instance. The graph doesn't
// change, so it is collected once.
type joinGraph struct {
	// links are the Link throws by their catch.
	links linkThrows
	// joins are the converging nodes, those inside the composites too.
	joins []exec.JoinScopes
}

// linkSource is a Link throw as the graph has paired it.
type linkSource interface {
	flow.Node

	LinkTarget() flow.Node
}

// joinGraph collects the joinGraph on the first use: a restore needs it before the
// loop runs.
func (inst *Instance) joinGraph() *joinGraph {
	if inst.graph != nil {
		return inst.graph
	}

	g := &joinGraph{links: linkThrows{}}
	inst.graph = g

	if inst.s == nil {
		return g
	}

	inst.s.Walk(func(n flow.Node) bool {
		if j, ok := n.(exec.JoinScopes); ok && isJoin(n) {
			g.joins = append(g.joins, j)
		}

		if l, ok := n.(linkSource); ok && l.LinkTarget() != nil {
			id := l.LinkTarget().ID()
			g.links[id] = append(g.links[id], n)
		}

		return true
	})

	return g
}

// isJoin reports whether a token synchronizes with others at the node.
func isJoin(n flow.Node) bool {
	_, ok := n.(exec.JoinScopes)

	return ok && len(n.Incoming()) > 1
}

// endJoins makes every join forget a run of a scope that is over.
func (ls *loopState) endJoins(runID string) {
	for _, j := range ls.inst.joinGraph().joins {
		j.EndScope(runID)
	}
}

// withdrawArrival takes back what a canceled track has marked at a join. Without it a
// join would count a branch that has no token (ADR-005, §2.4.1).
func (ls *loopState) withdrawArrival(t *track) {
	for _, j := range ls.inst.joinGraph().joins {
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

// leftAtJoins is the error of the scope at path if it has nothing more to do while a token
// waits at a Parallel join there: the steps behind the join have been left out (ADR-005,
// §2.4.1). Nil if there is no such token. Loop goroutine only.
func (ls *loopState) leftAtJoins(path scope.DataPath) error {
	runID := ls.runIDOf(path)
	joins := map[string]flow.Node{}
	came := map[string]map[string]bool{} // join id -> the flows that have a token

	for id, node := range ls.position {
		t := ls.inst.tracks[id]
		if t == nil || t.scopeID != runID || !t.inState(TrackAwaitingMerge) {
			continue
		}

		if joins[node.ID()] == nil {
			joins[node.ID()], came[node.ID()] = node, map[string]bool{}
		}

		if in := t.currentStep().inFlow; in != nil {
			came[node.ID()][in.ID()] = true
		}
	}

	if len(joins) == 0 {
		return nil
	}

	left := make([]string, 0, len(joins))

	for _, id := range slices.Sorted(maps.Keys(joins)) {
		var missing []string

		for _, in := range joins[id].Incoming() {
			if !came[id][in.ID()] {
				missing = append(missing, strconv.Quote(in.ID()))
			}
		}

		left = append(left, fmt.Sprintf(
			"parallel join %q in scope %q can't fire: no token waits at flow %s",
			id, string(path), strings.Join(missing, ", ")))
	}

	return errs.New(
		errs.M("%s", strings.Join(left, "; ")),
		errs.C(errorClass, errs.InvalidState),
		errs.D(observability.AttrScopePath, string(path)))
}

// cancelLeftovers ends the tokens that still wait at a Parallel join of a scope that
// ends early by its completion condition: such a token doesn't hold its scope (ADR-005,
// §2.4.1). A record would otherwise carry them under the path of the next pass. They
// have no goroutine, so the loop is the only writer of their state.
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

// dropPosition takes a token off its node. A join that waits for it is asked after the
// event (askJoins). Loop goroutine only.
func (ls *loopState) dropPosition(trackID string) {
	if _, ok := ls.position[trackID]; !ok {
		return
	}

	delete(ls.position, trackID)
	ls.joinsDue(trackID)
}

// joinsDue asks for a new decision of the joins in the scope of a track: a token has left
// a node there, or has come to a join.
func (ls *loopState) joinsDue(trackID string) {
	if t := ls.inst.tracks[trackID]; t != nil {
		ls.dueScopes[t.scopeID] = struct{}{}
	}
}

// askJoins asks the waiting joins of every scope in which a token has left a node: a join
// may have waited for that token alone (ADR-005, §2.10). It runs after the whole event, so
// a token that the event has started is in its place already. A scope in which a track
// still owes its fork waits for the fork: the new branches aren't in their places yet.
func (ls *loopState) askJoins() {
	if ls.stopping {
		return
	}

	if due := ls.takeDueScopes(); len(due) != 0 {
		ls.recheckJoins(due)
	}
}

// takeDueScopes returns the due scopes that have nothing to wait for. A scope waits for an
// owed fork, and for a running track on an End Event: the event may end the scope, and
// then its joins have nothing to decide. The end of that track asks them.
func (ls *loopState) takeDueScopes() map[string]struct{} {
	if len(ls.dueScopes) == 0 {
		return nil
	}

	owed := map[string]struct{}{}

	for id := range ls.forking {
		if t := ls.inst.tracks[id]; t != nil {
			owed[t.scopeID] = struct{}{}
		}
	}

	for id, n := range ls.position {
		// a Compensation End Event that waits for its handlers ends nothing else
		_, waits := ls.waiting[id]

		if t := ls.inst.tracks[id]; t != nil && t.running && isEnd(n) && !waits {
			owed[t.scopeID] = struct{}{}
		}
	}

	for path, entry := range ls.scopes {
		if ls.inCanceled(path) {
			owed[entry.runID] = struct{}{}
		}
	}

	due := map[string]struct{}{}

	for id := range ls.dueScopes {
		if _, waits := owed[id]; !waits {
			due[id] = struct{}{}
			delete(ls.dueScopes, id)
		}
	}

	return due
}

// inCanceled says whether the scope belongs to a Transaction that is being canceled: its
// joins have nothing to decide any more. A compensation handler runs under that scope too,
// but it has to complete.
func (ls *loopState) inCanceled(path scope.DataPath) bool {
	for entry := ls.scopes[path]; entry != nil; entry = ls.scopes[entry.parent] {
		if entry.aborting {
			return true
		}

		if entry.host == nil {
			continue
		}

		if _, handler := ls.sweeps[entry.host.ID()]; handler {
			return false
		}
	}

	return false
}

// isEnd reports whether the node is an End Event.
func isEnd(n flow.Node) bool {
	en, ok := n.(flow.EventNode)

	return ok && en.EventClass() == flow.EndEventClass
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
