package gateways

import (
	"slices"
	"strings"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// arrival is a token that waits at a converging gateway.
type arrival struct {
	flowID  string
	trackID string
}

// joinState is what a converging gateway knows of one run of an execution scope: the
// tokens that wait, as they came. Several may have come by one flow.
type joinState struct {
	arrivals []arrival
}

// mark notes a track that comes by the flow. A track that has come already isn't noted
// again.
func (st *joinState) mark(flowID, trackID string) {
	if !slices.ContainsFunc(st.arrivals,
		func(a arrival) bool { return a.trackID == trackID }) {
		st.arrivals = append(st.arrivals, arrival{flowID: flowID, trackID: trackID})
	}
}

// marked reports whether a token waits that has come by the flow.
func (st *joinState) marked(flowID string) bool {
	return slices.ContainsFunc(st.arrivals,
		func(a arrival) bool { return a.flowID == flowID })
}

// unmarked returns the flows by which no token has come.
func (st *joinState) unmarked(incoming []*flow.SequenceFlow) []*flow.SequenceFlow {
	var ff []*flow.SequenceFlow

	for _, in := range incoming {
		if !st.marked(in.ID()) {
			ff = append(ff, in)
		}
	}

	return ff
}

// firing takes the earliest token of each flow that has one, and leaves the others for the
// next round (ADR-005, §2.4.1).
func (st *joinState) firing() []arrival {
	var (
		taken, left []arrival
		served      = map[string]bool{}
	)

	for _, a := range st.arrivals {
		if served[a.flowID] {
			left = append(left, a)

			continue
		}

		served[a.flowID] = true
		taken = append(taken, a)
	}

	st.arrivals = left

	return taken
}

// absorbed are the tracks of a firing without the one that goes on.
func absorbed(taken []arrival, survivor string) []string {
	var ids []string

	for _, a := range taken {
		if a.trackID != survivor {
			ids = append(ids, a.trackID)
		}
	}

	return ids
}

// joinScopes is the arrival state of a converging gateway, separate for each run of an
// execution scope (ADR-005, §2.4.1). The zero value is ready to use. The mutex
// serializes the tracks that arrive at once.
type joinScopes struct {
	states map[string]*joinState
	mu     sync.Mutex
}

// Withdraw takes back the arrival of a track that is canceled. An unknown scope or track
// is ignored: the track may not have arrived yet.
func (js *joinScopes) Withdraw(scopeID, trackID string) {
	js.mu.Lock()
	defer js.mu.Unlock()

	st := js.states[scopeID]
	if st == nil {
		return
	}

	st.arrivals = slices.DeleteFunc(st.arrivals,
		func(a arrival) bool { return a.trackID == trackID })
}

// EndScope forgets the arrivals of a scope that is over. An unknown scope is ignored.
func (js *joinScopes) EndScope(scopeID string) {
	js.mu.Lock()
	defer js.mu.Unlock()

	delete(js.states, scopeID)
}

// arriveAndCount notes an arrival and fires the join if every incoming flow has a token
// then. The arriving track goes on: it has brought the last missing flow.
func (js *joinScopes) arriveAndCount(
	incoming []*flow.SequenceFlow, scopeID, flowID, trackID string,
) (complete bool, merged []string) {
	js.mu.Lock()
	defer js.mu.Unlock()

	st := js.of(scopeID)
	st.mark(flowID, trackID)

	if len(st.unmarked(incoming)) != 0 {
		return false, nil
	}

	return true, absorbed(st.firing(), trackID)
}

// of returns the state of a scope and creates it on the first arrival. The caller holds
// the mutex.
func (js *joinScopes) of(scopeID string) *joinState {
	if st := js.states[scopeID]; st != nil {
		return st
	}

	if js.states == nil {
		js.states = map[string]*joinState{}
	}

	st := &joinState{}
	js.states[scopeID] = st

	return st
}

// checkArrival checks the parameters of an arrival; method is named in the error.
func checkArrival(
	method string, incoming []*flow.SequenceFlow, scopeID, flowID, trackID string,
) error {
	for _, p := range []struct{ name, value string }{
		{"scopeID", scopeID},
		{"arrivingTrackID", trackID},
	} {
		if strings.TrimSpace(p.value) == "" {
			return errs.New(
				errs.M("%s: %s is empty", method, p.name),
				errs.C(errorClass, errs.InvalidParameter))
		}
	}

	if !slices.ContainsFunc(incoming, func(f *flow.SequenceFlow) bool {
		return f.ID() == flowID
	}) {
		return errs.New(
			errs.M("%s: incomingFlowID %q isn't an incoming flow", method, flowID),
			errs.C(errorClass, errs.InvalidParameter))
	}

	return nil
}
