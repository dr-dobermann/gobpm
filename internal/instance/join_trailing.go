package instance

import (
	"maps"
	"slices"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// The trailing tokens of a Complex join (ADR-005, §2.10.1).

// trailingJoins are the ids of the Complex joins that have fired without a token and
// consume it when it comes. Nil is an empty set.
type trailingJoins map[string]struct{}

// has reports whether the token is trailing for the join.
func (tj trailingJoins) has(joinID string) bool {
	_, ok := tj[joinID]

	return ok
}

// ids lists the joins in a stable order, nil if there are none.
func (tj trailingJoins) ids() []string {
	if len(tj) == 0 {
		return nil
	}

	return slices.Sorted(maps.Keys(tj))
}

// newTrailingJoins is the inverse of ids.
func newTrailingJoins(ids []string) trailingJoins {
	var tj trailingJoins

	for _, id := range ids {
		tj = tj.with(id)
	}

	return tj
}

// with returns the set with the join in it.
func (tj trailingJoins) with(joinID string) trailingJoins {
	if tj == nil {
		tj = trailingJoins{}
	}

	tj[joinID] = struct{}{}

	return tj
}

// keepCommonTrailing leaves t trailing only for the joins for which m is too: t goes on
// for both of them.
func (t *track) keepCommonTrailing(m *track) {
	maps.DeleteFunc(t.trailing, func(id string, _ struct{}) bool {
		return !m.trailing.has(id)
	})
}

// markTrailing finds the tokens that the firing of a Complex join leaves behind: those
// that can still come by a flow that has brought nothing, and by none that has. A token
// that can come by both stands before the branches part, and starts a new round. Called
// before the merge is applied; a token on the join itself is on neither way. Loop
// goroutine only.
func (ls *loopState) markTrailing(join flow.Node, runID string, dec exec.Decision) {
	if len(dec.Flows) == len(join.Incoming()) {
		return // every flow has brought its token
	}

	served, open := map[string]bool{}, map[string]bool{}

	links := ls.inst.joinGraph().links

	for _, in := range join.Incoming() {
		way := open
		if slices.Contains(dec.Flows, in.ID()) {
			way = served
		}

		walkBack(in.Source(), join.ID(), links, func(id string) bool {
			way[id] = true

			return false
		})
	}

	for id, node := range ls.scopePositions(runID) {
		if n := node.ID(); open[n] && !served[n] {
			t := ls.inst.tracks[id]
			t.trailing = t.trailing.with(join.ID())
		}
	}
}

// expectedAt are the positions of the tokens in a run of a scope that count for the join:
// all but its trailing ones.
func (ls *loopState) expectedAt(join flow.Node, runID string) map[string]flow.Node {
	pos := ls.scopePositions(runID)

	maps.DeleteFunc(pos, func(id string, _ flow.Node) bool {
		return ls.inst.tracks[id].trailing.has(join.ID())
	})

	return pos
}

// takeArrival notes the arrival of a track that has parked at a join, and reports whether
// it waits there. A Complex join consumes its trailing token. An Inclusive join has noted
// the arrival already. Loop goroutine only.
func (ls *loopState) takeArrival(t *track, node flow.Node) bool {
	aj, ok := node.(exec.ActivationJoin)
	if !ok {
		return true
	}

	if t.interrupted {
		return false
	}

	if t.trailing.has(node.ID()) {
		t.updateState(TrackMerged)
		ls.clearPosition(t)
		t.parkCh <- struct{}{}

		return false
	}

	var inFlowID string
	if in := t.currentStep().inFlow; in != nil {
		inFlowID = in.ID()
	}

	if err := aj.Record(t.scopeID, inFlowID, t.ID()); err != nil {
		ls.inst.fail(arrivalRefused(node, err))
		ls.stopAll()

		return false
	}

	return true
}

// trailingOf returns a copy of the trailing joins of the token of an incident. Its failed
// track goes on to hold them: another firing may add one.
func (inst *Instance) trailingOf(inc *incident) trailingJoins {
	if t := inst.tracks[inc.trackID]; t != nil {
		return maps.Clone(t.trailing)
	}

	return maps.Clone(inc.trailing)
}

// checkTrailing refuses a record that names a trailing join which isn't a Complex join of
// the process.
func (inst *Instance) checkTrailing(doc *checkpoint.Document) error {
	check := func(record string, ids []string) error {
		for _, id := range ids {
			n, ok := inst.s.NodeByID(id)
			if _, complexJoin := n.(exec.ActivationJoin); !ok || !complexJoin || !isJoin(n) {
				return errs.New(
					errs.M("Restore: %s is trailing for %q, which isn't a Complex join",
						record, id),
					errs.C(errorClass, errs.InvalidState),
					errs.D(observability.AttrNodeID, id))
			}
		}

		return nil
	}

	for i := range doc.Tracks {
		if err := check("the track "+doc.Tracks[i].ID, doc.Tracks[i].Trailing); err != nil {
			return err
		}
	}

	for i := range doc.Incidents {
		if err := check("the incident "+doc.Incidents[i].ID,
			doc.Incidents[i].Trailing); err != nil {
			return err
		}
	}

	return nil
}
