package gateways

import (
	"context"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// ParallelGateway represents a BPMN parallel (AND) gateway. Diverging, it
// activates every outgoing flow unconditionally (a fork); converging, it
// synchronizes its incoming flows — it owns its arrival state, separate for each
// execution scope, and serializes concurrent arrivals with its own mutex
// (ADR-005, §2.4 and §2.4.1, ADR-009).
type ParallelGateway struct {
	joinScopes
	Gateway
}

// NewParallelGateway creates a new ParallelGateway.
//
// Available options are:
//   - foundation.WithID
//   - foundation.WithDoc
//   - options.WithName
//   - gateways.WithDirection
func NewParallelGateway(opts ...options.Option) (*ParallelGateway, error) {
	g, err := New(opts...)
	if err != nil {
		return nil,
			errs.New(
				errs.M("gate building failed"),
				errs.C(errorClass, errs.BulidingFailed),
				errs.E(err))
	}

	return &ParallelGateway{
			Gateway: *g,
		},
		nil
}

// Clone returns a per-instance copy of the ParallelGateway: the embedded Gateway
// is cloned (direction and default flow shared by reference, fresh shell, empty
// flows, no container) and the synchronizing-join state (mutex, arrival set)
// starts fresh. See ADR-009.
func (pg *ParallelGateway) Clone() (flow.Node, error) {
	return &ParallelGateway{
		Gateway: pg.clone(),
	}, nil
}

// Arrive records that arrivingTrackID reached the join on incomingFlowID and
// reports whether the join is now complete in the scope scopeID (every incoming
// flow has delivered a token there). It is atomic under the gateway's own mutex, so concurrent track
// arrivals are serialized.
//
// A non-completing arrival is recorded and returns false. The completing arrival
// returns true and merged — the ids of every track absorbed into the
// join (the completing arrival itself is the survivor and is omitted) — and
// clears the arrival state of the scope for reuse. An empty scopeID or
// arrivingTrackID is an error.
func (pg *ParallelGateway) Arrive(
	scopeID, incomingFlowID, arrivingTrackID string,
) (complete bool, merged []string, err error) {
	if err := checkArrival(
		"ParallelGateway.Arrive", pg.Incoming(),
		scopeID, incomingFlowID, arrivingTrackID); err != nil {
		return false, nil, err
	}

	pg.mu.Lock()
	defer pg.mu.Unlock()

	st := pg.of(scopeID)
	st.arrived[incomingFlowID] = []string{arrivingTrackID}

	if len(st.arrived) < len(pg.Incoming()) {
		return false, nil, nil
	}

	for _, ids := range st.arrived {
		if ids[0] != arrivingTrackID {
			merged = append(merged, ids[0])
		}
	}

	delete(pg.states, scopeID)

	return true, merged, nil
}

// Node returns the gateway as its concrete flow node, so a track reaching it via
// a sequence flow (flow.Target().Node()) dispatches it as the ParallelGateway —
// not the embedded base Gateway, which is not a NodeExecutor.
func (pg *ParallelGateway) Node() flow.Node {
	return pg
}

// Exec activates every outgoing sequence flow of the gateway, unconditionally
// (ADR-005, §2.2): no condition evaluation, no default flow, and it cannot
// fail. The same rule drives the diverging split (1->N) and, for a converging
// or mixed gateway, the continuation of the surviving track.
func (pg *ParallelGateway) Exec(
	_ context.Context,
	_ renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	return pg.Outgoing(), nil
}

var (
	_ exec.NodeExecutor      = (*ParallelGateway)(nil)
	_ exec.SynchronizingJoin = (*ParallelGateway)(nil)
)
