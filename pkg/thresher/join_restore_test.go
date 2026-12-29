package thresher_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
)

// The ways in which a compensation handler calls a process.
const (
	handlerCalls  = iota // the handler is the Call Activity
	callsInside          // it is a Sub-Process with the Call Activity
	callsNested          // it is a Sub-Process that compensates itself, and that handler calls
	callsRepeated        // it is callsInside with two parallel iterations
)

// adder is a process or a Sub-Process that is being built.
type adder interface{ Add(flow.Element) error }

// fillChain adds the nodes to the container, one behind the other between two plain events.
func fillChain(t *testing.T, c adder, nodes ...flow.Element) {
	t.Helper()

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)
	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	nodes = append(append([]flow.Element{start}, nodes...), end)
	for _, n := range nodes {
		require.NoError(t, c.Add(n))
	}

	for i := range nodes[1:] {
		link(t, nodes[i], nodes[i+1])
	}
}

// compensate fills the container with an activity and its compensation.
func compensate(t *testing.T, c adder, callee string, way int) {
	t.Helper()

	work, err := activities.NewSubProcess("work")
	require.NoError(t, err)
	fillChain(t, work)

	ced, err := events.NewCompensationEventDefinition(nil, true)
	require.NoError(t, err)
	throw, err := events.NewIntermediateThrowEvent("throw", ced)
	require.NoError(t, err)

	var handler flow.ActivityNode

	switch way {
	case callsInside, callsNested, callsRepeated:
		opts := []options.Option{activities.WithCompensation()}

		if way == callsRepeated {
			mi, err := activities.NewMultiInstance(activities.WithCardinality(mixCard(t, 2)))
			require.NoError(t, err)

			opts = append(opts, activities.WithLoop(mi))
		}

		sub, err := activities.NewSubProcess("undo", opts...)
		require.NoError(t, err)

		if way == callsNested {
			compensate(t, sub, callee, handlerCalls)
		} else {
			call, err := activities.NewCallActivity("invoke", callee)
			require.NoError(t, err)
			fillChain(t, sub, call)
		}

		handler = sub

	default:
		handler, err = activities.NewCallActivity(
			"undo", callee, activities.WithCompensation())
		require.NoError(t, err)
	}

	bnd, err := events.NewCompensationBoundaryEvent("comp", work, ced, handler)
	require.NoError(t, err)
	require.NoError(t, c.Add(bnd))
	require.NoError(t, c.Add(handler))
	fillChain(t, c, work, throw)
}

// callingHandler is a process whose compensation handler calls callee.
func callingHandler(
	t *testing.T, key string, callee *process.Process, way int,
) *process.Process {
	t.Helper()

	p, err := process.New("compensating", foundation.WithID(key))
	require.NoError(t, err)
	compensate(t, p, callee.ID(), way)

	return p
}

// heldCallee is a process that waits in its task for the gate.
func heldCallee(t *testing.T, gate <-chan struct{}) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	op, err := gooper.New("held", func(ctx context.Context, _ service.DataReader,
		_ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		select {
		case <-gate:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	require.NoError(t, err)

	p, err := process.New("callee", foundation.WithID("hc-callee"))
	require.NoError(t, err)
	start, err := events.NewStartEvent("start")
	require.NoError(t, err)
	task, err := activities.NewServiceTask("held", op, activities.WithoutParams())
	require.NoError(t, err)
	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, task, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, task)
	link(t, task, end)

	return p
}

func docOf(
	t *testing.T, repo repository.Repository, id string,
) (repository.InstanceRecord, *checkpoint.Document) {
	t.Helper()

	rec, doc, err := loadDoc(repo, id)
	require.NoError(t, err)

	return rec, doc
}

// loadDoc is docOf for a polled condition, which mustn't fail the test.
func loadDoc(
	repo repository.Repository, id string,
) (repository.InstanceRecord, *checkpoint.Document, error) {
	rec, ok, err := repo.Load(context.Background(), id)
	if err != nil {
		return rec, nil, err
	}

	if !ok {
		return rec, nil, fmt.Errorf("no record of %q", id)
	}

	doc, err := checkpoint.Unmarshal(rec.Payload)

	return rec, doc, err
}

// parkedHandlerCall stops the engine when the handler has called and its children wait.
func parkedHandlerCall(
	t *testing.T, repo repository.Repository, caller, callee *process.Process, calls int,
) (callerID string, children []string) {
	t.Helper()

	cord := &storeLink{Repository: repo}
	th, _, cancel := bootCallEngine(t, "engine-1", cord,
		80*time.Millisecond, caller, callee)
	t.Cleanup(cancel)

	h, err := th.StartLatest(caller.ID())
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, doc, err := loadDoc(repo, h.ID())
		if err != nil || len(doc.Sweeps) != 1 || len(doc.Sweeps[0].Calls) != calls {
			return false
		}

		children = doc.Sweeps[0].Calls
		for _, id := range children {
			rec, ok, _ := repo.Load(context.Background(), id)
			if !ok || rec.Status != repository.StatusActive {
				return false
			}
		}

		return len(doc.Calls) == 0
	}, 3*time.Second, 5*time.Millisecond, "the call of the handler is recorded")

	cord.cut.Store(true) // the crash

	return h.ID(), children
}

// asSchema7 rewrites the stored record as an earlier engine wrote it: the call stands
// among the calls of the instance, and the scope of the handler is there.
func asSchema7(t *testing.T, repo repository.Repository, id string, way int) {
	t.Helper()

	rec, doc := docOf(t, repo, id)
	call := checkpoint.CallRecord{
		ChildID: doc.Sweeps[0].Calls[0],
		NodeID:  doc.Sweeps[0].Running.HandlerID, TrackID: "gone",
	}
	doc.Sweeps[0].Calls = nil

	if way == callsInside {
		path := doc.Sweeps[0].ScopePath + "/sp-undo"
		call.TrackID, call.NodeID = "in", "invoke"
		doc.Scopes = append(doc.Scopes, checkpoint.ScopeRecord{
			Path: path, HostTrack: "gone", Ordinal: -1})
		doc.Tracks = append(doc.Tracks, checkpoint.TrackRecord{
			ID: "in", NodeID: call.NodeID, State: "TrackWaitForEvent", ScopePath: path})
	}

	doc.Calls = []checkpoint.CallRecord{call}

	payload, err := doc.Marshal()
	require.NoError(t, err)

	var m map[string]any
	require.NoError(t, json.Unmarshal(payload, &m))
	m["schema"] = 7

	rec.Payload, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, repo.Save(context.Background(), rec))
}

// FIX-060 T-19: a restart while the called instance of a compensation handler waits.
func TestAHandlerCallsAnewAfterARestart(t *testing.T) {
	for name, tc := range map[string]struct {
		way, calls int
		old        bool
	}{
		"the handler calls":           {way: handlerCalls, calls: 1},
		"the handler calls, schema 7": {way: handlerCalls, calls: 1, old: true},
		"it calls inside":             {way: callsInside, calls: 1},
		"it calls inside, schema 7":   {way: callsInside, calls: 1, old: true},
		"its own handler calls":       {way: callsNested, calls: 1},
		"it calls twice at once":      {way: callsRepeated, calls: 2},
	} {
		t.Run(name, func(t *testing.T) {
			gate := make(chan struct{})
			repo := memrepo.New()
			callee := heldCallee(t, gate)
			caller := callingHandler(t, "hc-caller", callee, tc.way)
			callerID, children := parkedHandlerCall(t, repo, caller, callee, tc.calls)

			if tc.old {
				asSchema7(t, repo, callerID, tc.way)
			}

			time.Sleep(120 * time.Millisecond) // the lease lapses

			_, fw, cancel := bootCallEngine(t, "engine-2", repo,
				time.Minute, caller, callee)
			defer cancel()

			for _, id := range children {
				requireStatus(t, repo, id, repository.StatusTerminated)
			}

			close(gate)
			requireStatus(t, repo, callerID, repository.StatusCompleted)

			starts := fw.callStarts()
			require.Len(t, starts, tc.calls, "the handler has called once more")

			// every child, old or new, has its own id
			ids := map[string]bool{}
			for _, id := range children {
				ids[id] = true
			}

			for _, f := range starts {
				ids[f.Details[observability.AttrChildInstanceID]] = true
			}

			require.NotContains(t, ids, "")
			require.Len(t, ids, 2*tc.calls)
		})
	}
}

// FIX-060 T-20: the caller can't be restored, and gives the child of its handler back.
func TestACallerThatIsLostGivesTheCallOfItsHandlerBack(t *testing.T) {
	gate := make(chan struct{})
	defer close(gate)

	repo := memrepo.New()
	callee := heldCallee(t, gate)
	caller := callingHandler(t, "hg-caller", callee, handlerCalls)
	callerID, children := parkedHandlerCall(t, repo, caller, callee, 1)

	rec, doc := docOf(t, repo, callerID)
	doc.Scopes = append(doc.Scopes, checkpoint.ScopeRecord{
		Path: doc.Scopes[0].Path + "/sp-stray/sp-deep", HostTrack: "nobody"},
		checkpoint.ScopeRecord{
			Path: doc.Scopes[0].Path + "/sp-stray", HostTrack: doc.Tracks[0].ID})

	var err error

	rec.Payload, err = doc.Marshal()
	require.NoError(t, err)
	require.NoError(t, repo.Save(context.Background(), rec))
	left, _ := docOf(t, repo, children[0])
	time.Sleep(120 * time.Millisecond) // the lease lapses

	_, fw, cancel := bootCallEngine(t, "engine-2", repo,
		time.Minute, caller, callee)
	defer cancel()

	require.Eventually(t, func() bool {
		return fw.notBack(callerID) != ""
	}, 5*time.Second, 5*time.Millisecond, "the restore of the caller fails")
	require.Contains(t, fw.notBack(callerID), "sp-stray")

	require.Eventually(t, func() bool {
		child, _, err := loadDoc(repo, children[0])

		return err == nil && child.Lease.Owner == "" &&
			child.Lease.Incarnation > left.Lease.Incarnation &&
			child.Status == repository.StatusActive
	}, 5*time.Second, 5*time.Millisecond, "the child is taken and given back")
	require.Empty(t, fw.callStarts())
}

// notBack is the reported reason why the recovery of the instance has failed.
func (fw *factWatch) notBack(id string) string {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	for _, f := range fw.facts {
		if f.Kind == observability.KindInstanceState &&
			f.Phase == observability.PhaseFailed &&
			f.Details[observability.AttrInstanceID] == id {
			return f.Details[observability.AttrError]
		}
	}

	return ""
}
