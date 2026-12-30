package instance

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// The state of the joins in the record of an instance (ADR-005, §2.4.1; ADR-033, §2.10).

// joinsSchema is the first schema of a record that has the state of the joins.
const joinsSchema = 8

// firedJoinRecords lists the joins that have fired in the open scopes. A token at a join
// has its own record, and arrives again after a restart.
func (ls *loopState) firedJoinRecords() []checkpoint.JoinRecord {
	open := map[scope.DataPath]string{
		ls.inst.sc.root: ls.runIDOf(ls.inst.sc.root),
	}
	for path, entry := range ls.scopes {
		open[path] = entry.runID
	}

	var out []checkpoint.JoinRecord

	for _, j := range ls.inst.joinGraph().joins {
		fj, ok := j.(firedJoin)
		if !ok {
			continue
		}

		for path, runID := range open {
			if fj.HasFired(runID) {
				out = append(out, checkpoint.JoinRecord{
					NodeID: fj.ID(), ScopePath: string(path),
				})
			}
		}
	}

	slices.SortFunc(out, func(a, b checkpoint.JoinRecord) int {
		return cmp.Or(strings.Compare(a.ScopePath, b.ScopePath),
			strings.Compare(a.NodeID, b.NodeID))
	})

	return out
}

// firedJoin is a node that remembers its firing.
type firedJoin interface {
	flow.Node
	exec.FiringJoin
}

// restoredJoin is a join that fired in a scope before the restart.
type restoredJoin struct {
	join exec.FiringJoin
	path scope.DataPath
}

// restoreFiredJoins reads the fired joins from the record. It refuses a node that isn't a
// join, and a scope that isn't open. The loop restores the joins (adoptRestoredJoins).
func (inst *Instance) restoreFiredJoins(doc *checkpoint.Document) error {
	for i := range doc.FiredJoins {
		rec := &doc.FiredJoins[i]

		n, ok := inst.s.NodeByID(rec.NodeID)

		fj, fires := n.(exec.FiringJoin)
		if !ok || !fires || !isJoin(n) {
			return errs.New(
				errs.M("Restore: the recorded fired join %q isn't a join", rec.NodeID),
				errs.C(errorClass, errs.InvalidState),
				errs.D(observability.AttrNodeID, rec.NodeID))
		}

		path := scope.DataPath(rec.ScopePath)
		if !inst.scopeIsOpen(path) {
			return errs.New(
				errs.M("Restore: the fired join %q is recorded in the scope %q, "+
					"which isn't open", rec.NodeID, rec.ScopePath),
				errs.C(errorClass, errs.InvalidState),
				errs.D(observability.AttrNodeID, rec.NodeID),
				errs.D(observability.AttrScopePath, rec.ScopePath))
		}

		inst.restoredJoins = append(
			inst.restoredJoins, restoredJoin{join: fj, path: path})
	}

	return nil
}

// adoptRestoredJoins tells the joins of their firing before the restart. Called after the
// scopes are adopted, because a scope has a new run, and before a token can arrive.
func (ls *loopState) adoptRestoredJoins() error {
	var err error

	for _, rj := range ls.inst.restoredJoins {
		err = errors.Join(err, rj.join.RestoreFired(ls.runIDOf(rj.path)))
	}

	return err
}

// scopeIsOpen reports whether the data plane has the scope open.
func (inst *Instance) scopeIsOpen(path scope.DataPath) bool {
	return slices.Contains(inst.sc.plane.OpenPaths(), path)
}

// recordedArrival is how a restored token stands at a join.
type recordedArrival struct {
	flow     *flow.SequenceFlow
	survivor bool
}

// recordedArrivals are the restored tokens at the joins, by track id.
type recordedArrivals struct {
	at map[string]recordedArrival
	// leftover are the tokens that waited at a Parallel join of a scope that has ended.
	leftover map[string]bool
}

// joinInScope is a join in one open scope of a record.
type joinInScope struct {
	node flow.Node
	path string
}

// recordedArrivals reads from the record how each token stands at its join.
func (inst *Instance) recordedArrivals(
	doc *checkpoint.Document,
) (*recordedArrivals, error) {
	aa := &recordedArrivals{
		at: map[string]recordedArrival{}, leftover: map[string]bool{},
	}

	// an attempt of a retry at a join is past it: the step that has failed there was
	// that of the survivor
	retried := map[string]bool{}

	for i := range doc.Incidents {
		if incidentStateFromName[doc.Incidents[i].State].open() {
			retried[doc.Incidents[i].TrackID] = true
		}
	}

	unknown := map[joinInScope][]string{}

	for i := range doc.Tracks {
		rec := &doc.Tracks[i]

		n, ok := inst.s.NodeByID(rec.NodeID)
		if !ok {
			continue // restoreTracks refuses it
		}

		if !inst.scopeIsOpen(scope.DataPath(rec.ScopePath)) {
			if err := checkLeftover(rec, n); err != nil {
				return nil, err
			}

			aa.leftover[rec.ID] = true

			continue
		}

		if !isJoin(n) {
			continue
		}

		if rec.Survivor || retried[rec.ID] {
			aa.at[rec.ID] = recordedArrival{survivor: true}

			continue
		}

		if doc.Schema < joinsSchema {
			key := joinInScope{node: n, path: rec.ScopePath}
			unknown[key] = append(unknown[key], rec.ID)

			continue
		}

		f, err := recordedInFlow(rec, n)
		if err != nil {
			return nil, err
		}

		aa.at[rec.ID] = recordedArrival{flow: f}
	}

	for key, ids := range unknown {
		flows, err := inst.freeFlows(doc, key, len(ids))
		if err != nil {
			return nil, err
		}

		for i, id := range ids {
			aa.at[id] = recordedArrival{flow: flows[i]}
		}
	}

	return aa, nil
}

// checkLeftover refuses a token of a scope that isn't open, unless it waits at a Parallel
// join: there it was left behind by a scope that has ended.
func checkLeftover(rec *checkpoint.TrackRecord, n flow.Node) error {
	// the other joins hold their tokens in the scope until they fire
	_, fires := n.(exec.FiringJoin)
	if isJoin(n) && !fires && rec.State == TrackAwaitingMerge.String() {
		return nil
	}

	return errs.New(
		errs.M("Restore: the track %q is recorded in the scope %q, which isn't open",
			rec.ID, rec.ScopePath),
		errs.C(errorClass, errs.InvalidState),
		errs.D(observability.AttrTrackID, rec.ID),
		errs.D(observability.AttrScopePath, rec.ScopePath))
}

// recordedInFlow returns the flow by which the token came to the join n.
func recordedInFlow(
	rec *checkpoint.TrackRecord, n flow.Node,
) (*flow.SequenceFlow, error) {
	for _, f := range n.Incoming() {
		if f.ID() == rec.InFlow {
			return f, nil
		}
	}

	return nil, errs.New(
		errs.M("Restore: the track %q came to the join %q by %q, "+
			"which isn't an incoming flow", rec.ID, n.Name(), rec.InFlow),
		errs.C(errorClass, errs.InvalidState),
		errs.D(observability.AttrTrackID, rec.ID),
		errs.D(observability.AttrNodeID, rec.NodeID))
}

// freeFlows returns the incoming flows by which the tokens of an older record can have
// come: those by which no other token of the scope can come any more. If their number
// leaves a doubt that matters, the record is refused (ADR-033, §2.10). Which token gets
// which flow makes no difference: the join doesn't tell its tokens apart.
func (inst *Instance) freeFlows(
	doc *checkpoint.Document, at joinInScope, tokens int,
) ([]*flow.SequenceFlow, error) {
	occupied := map[string]bool{}

	for i := range doc.Tracks {
		if doc.Tracks[i].ScopePath == at.path {
			occupied[doc.Tracks[i].NodeID] = true
		}
	}

	for i := range doc.Incidents {
		inc := &doc.Incidents[i]
		st := incidentStateFromName[inc.State]

		if inc.ScopePath == at.path && (st.open() || st == incidentDeadLettered) {
			occupied[inc.NodeID] = true
		}
	}

	var free []*flow.SequenceFlow

	for _, in := range at.node.Incoming() {
		if !reachesOccupied(
			in.Source(), at.node.ID(), occupied, inst.joinGraph().links) {
			free = append(free, in)
		}
	}

	aj, activation := at.node.(exec.ActivationJoin)
	_, reachability := at.node.(exec.ReachabilityJoin)

	named := activation && aj.RequiresFlows()

	// an Inclusive join fires without the flows that nobody can come by, so it doesn't
	// matter which of them the tokens take
	if !named && (len(free) == tokens || reachability && len(free) > tokens) {
		return free, nil
	}

	return nil, errs.New(
		errs.M("Restore: the record doesn't say by which flows the tokens at join %q "+
			"came", at.node.Name()),
		errs.C(errorClass, errs.InvalidState),
		errs.D(observability.AttrNodeID, at.node.ID()),
		errs.D(observability.AttrScopePath, at.path),
		errs.D("tokens", itoa(tokens)),
		errs.D("free_flows", itoa(len(free))))
}
