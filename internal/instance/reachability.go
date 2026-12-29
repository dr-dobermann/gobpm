package instance

import (
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// fixedFlowChecker is an exec.FlowChecker bound to a precomputed occupied-node set, so a join
// recheck evaluates reachability against the SAME token-position snapshot it used for its
// in-transit guard. This avoids the recheck double-read race: sampling positions twice would let
// a token slipping from a branch (reachable) to the join (arrived-pending) be invisible to both
// reads, yielding a spurious unsatisfiable-rule abort (and the symmetric missed abort).
type fixedFlowChecker struct {
	occupied map[string]bool
	links    linkThrows
}

// CheckFlows reuses the bound snapshot instead of re-reading live token positions.
func (f fixedFlowChecker) CheckFlows(
	node flow.Node,
	flows []*flow.SequenceFlow,
) ([]*flow.SequenceFlow, error) {
	return checkFlowsWith(node, flows, f.occupied, f.links)
}

// checkFlowsWith returns the subset of flows still reachable from a live token, given a fixed
// occupied-node snapshot built from the loop-owned position view (ADR-017, §2).
func checkFlowsWith(
	node flow.Node,
	flows []*flow.SequenceFlow,
	occupied map[string]bool,
	links linkThrows,
) ([]*flow.SequenceFlow, error) {
	joinID := node.ID()

	reachable := make([]*flow.SequenceFlow, 0, len(flows))

	for _, f := range flows {
		if f == nil {
			continue
		}

		if src := f.Source(); src != nil &&
			reachesOccupied(src, joinID, occupied, links) {
			reachable = append(reachable, f)
		}
	}

	return reachable, nil
}

// joinPositions derives, from the loop-owned position/parked maps, reduced to the scope of
// the join (scopePositions), the occupied-node set used for
// reachability AND whether a token is imminently arriving at joinNode (sitting on the join but
// not yet parked there). It reads ONLY the loop's own maps — never another track's
// currentStep/inState cross-goroutine (ADR-017, §2) — which is what makes the recheck race-free:
//
//   - position holds every LIVE track's current node (a dead track was dropped on its
//     evEnded/evFailed/evMerged), so every entry counts as occupied — a freshly forked track
//     too, seeded at spawn before it records any history;
//   - a token on joinNode that is not in parked is between its evMoved onto the join and its
//     evParked — an imminent arrival the caller must wait for, not decide around. A parked
//     entry at the join is a settled arrival (TrackAwaitSync), not in transit.
//
// joinNode may be nil (plain occupied-set query); then inTransit is always false.
func joinPositions(
	joinNode flow.Node,
	position, parked map[string]flow.Node,
) (occupied map[string]bool, inTransit bool) {
	occupied = make(map[string]bool, len(position))

	for id, n := range position {
		occupied[n.ID()] = true

		if joinNode != nil && n.ID() == joinNode.ID() {
			if _, isParked := parked[id]; !isParked {
				inTransit = true
			}
		}
	}

	return occupied, inTransit
}

// linkThrows lists the Link throws by the id of the catch that they lead to.
type linkThrows map[string][]flow.Node

// predecessors are the nodes from which a token can come to n: the sources of its flows,
// the activity that a boundary event is attached to, and the throws of a Link catch
// (ADR-005, §2.10).
func (l linkThrows) predecessors(n flow.Node) []flow.Node {
	pp := append([]flow.Node{}, l[n.ID()]...)

	if be, ok := n.(flow.BoundaryEvent); ok {
		if host := be.AttachedTo(); host != nil {
			pp = append(pp, host)
		}
	}

	for _, in := range n.Incoming() {
		if src := in.Source(); src != nil {
			pp = append(pp, src)
		}
	}

	return pp
}

// reachesOccupied reports whether any node on a backward path from start (toward the
// process start) currently holds a live token. The join node (stopID) is never traversed
// — a path "through the join" does not count — which also bounds the walk; the visited
// set additionally guards cycles so a cyclic model cannot hang it.
func reachesOccupied(
	start flow.Node, stopID string, occupied map[string]bool, links linkThrows,
) bool {
	return walkBack(start, stopID, links,
		func(id string) bool { return occupied[id] })
}

// walkBack shows found every node on a backward path from start until it says true, and
// reports whether it did. The node stopID is never entered.
func walkBack(
	start flow.Node, stopID string, links linkThrows, found func(id string) bool,
) bool {
	visited := map[string]bool{stopID: true}
	stack := []flow.Node{start}

	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		id := n.ID()
		if visited[id] {
			continue
		}

		visited[id] = true

		if found(id) {
			return true
		}

		stack = append(stack, links.predecessors(n)...)
	}

	return false
}

// interface check — fixedFlowChecker is the only FlowChecker: every recheck builds a snapshot
// from the loop-owned position view.
var _ exec.FlowChecker = fixedFlowChecker{}
