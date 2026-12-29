package gateways

import (
	"slices"
	"strings"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// joinState is what a converging gateway knows of one run of an execution scope.
type joinState struct {
	// arrived holds the tracks that came by each incoming flow. Several may come by one
	// before the join fires.
	arrived map[string][]string
	// order lists the tracks as they came.
	order []string
	fired bool
}

// mark records a track that comes by the flow. The flow counts once, but the join
// absorbs every track that has come (ADR-005, §2.10). A track that has come already isn't
// noted again.
func (st *joinState) mark(flowID, trackID string) {
	if slices.Contains(st.order, trackID) {
		return
	}

	st.arrived[flowID] = append(st.arrived[flowID], trackID)
	st.order = append(st.order, trackID)
}

// unmarked returns the flows by which no token has come.
func (st *joinState) unmarked(incoming []*flow.SequenceFlow) []*flow.SequenceFlow {
	var ff []*flow.SequenceFlow

	for _, in := range incoming {
		if _, marked := st.arrived[in.ID()]; !marked {
			ff = append(ff, in)
		}
	}

	return ff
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

	isTrack := func(id string) bool { return id == trackID }

	for flowID, ids := range st.arrived {
		if ids = slices.DeleteFunc(ids, isTrack); len(ids) == 0 {
			delete(st.arrived, flowID)
		} else {
			st.arrived[flowID] = ids
		}
	}

	st.order = slices.DeleteFunc(st.order, isTrack)
}

// EndScope forgets the arrivals of a scope that is over. An unknown scope is ignored.
func (js *joinScopes) EndScope(scopeID string) {
	js.mu.Lock()
	defer js.mu.Unlock()

	delete(js.states, scopeID)
}

// firingScopes is joinScopes of a gateway that fires once in a scope.
type firingScopes struct {
	joinScopes
}

// HasFired reports whether the gateway has fired in the scope scopeID.
func (fs *firingScopes) HasFired(scopeID string) bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	st := fs.states[scopeID]

	return st != nil && st.fired
}

// RestoreFired says that the gateway fired in the scope scopeID before a restart
// (ADR-005, §2.4.1). What has arrived there is forgotten. An empty scopeID is an error.
func (fs *firingScopes) RestoreFired(scopeID string) error {
	if strings.TrimSpace(scopeID) == "" {
		return errs.New(
			errs.M("RestoreFired: scopeID is empty"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	delete(fs.states, scopeID)
	fs.of(scopeID).fired = true

	return nil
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

	st := &joinState{arrived: map[string][]string{}}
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
