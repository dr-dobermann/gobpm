package instance

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/exec"
)

// A dead letter of an earlier pass doesn't hold the present one, which has the same path.
// Otherwise the pass wouldn't end after a restart.
func TestAnEarlierPassHoldsNothing(t *testing.T) {
	ls, _, _ := joinLoop(t, "inclusive")
	path, err := ls.inst.sc.root.Append("sp-body")
	require.NoError(t, err)

	for _, state := range []incidentState{incidentOpen, incidentDeadLettered} {
		inc := &incident{id: "i", state: state, scopePath: path}
		ls.inst.incidents = map[string]*incident{"i": inc}
		require.Equal(t, 1, ls.incidentPins(path), state)

		inc.scopeGone = true
		require.Zero(t, ls.incidentPins(path), state)
	}
}

// What an earlier run of a scope has left isn't of the handler that has the path now, and
// the children of a sweep that is left out go to the one around it.
func TestWithoutHandlersKeepsTheRest(t *testing.T) {
	const root, opened = "/p", "/p/sp-undo"

	doc := &checkpoint.Document{
		Scopes: []checkpoint.ScopeRecord{
			{Path: root}, {Path: opened, HostTrack: "gone"},
		},
		Sweeps: []checkpoint.SweepRecord{
			{
				ScopePath: root, Calls: []string{"outer"},
				Running: &checkpoint.LedgerRecord{HandlerID: "undo"},
			},
			{ScopePath: opened, Calls: []string{"inner"}},
		},
		Incidents: []checkpoint.IncidentRecord{
			{ID: "old", ScopePath: opened, ScopeGone: true},
			{ID: "new", ScopePath: opened},
		},
	}

	got := withoutHandlers(doc)
	require.Equal(t, doc.Scopes[:1], got.Scopes)
	require.Equal(t, doc.Incidents[:1], got.Incidents)
	require.Len(t, got.Sweeps, 1)
	require.Equal(t, []string{"outer", "inner"}, got.Sweeps[0].Calls)
	require.Equal(t, []string{"outer"}, doc.Sweeps[0].Calls, "the source stays")

	// a sweep that runs no handler has opened nothing, so the scope is a mistake
	doc.Sweeps = []checkpoint.SweepRecord{{ScopePath: root}}
	require.Equal(t, doc.Scopes, withoutHandlers(doc).Scopes)
}

// Only a Parallel join leaves a token behind when its scope ends.
func TestOnlyAParallelJoinHasLeftovers(t *testing.T) {
	for kind, left := range map[string]bool{
		"parallel": true, "inclusive": false, "complex 2": false,
	} {
		_, join, _ := joinLoop(t, kind)
		err := checkLeftover(&checkpoint.TrackRecord{
			ID: "left", NodeID: "join", State: TrackAwaitingMerge.String(),
			ScopePath: "/joins/gone",
		}, join)
		if left {
			require.NoError(t, err, kind)
		} else {
			require.ErrorContains(t, err, "which isn't open", kind)
		}
	}
}

func TestAReattachWithoutAChildIsAnError(t *testing.T) {
	ls, _, _ := joinLoop(t, "inclusive")
	ls.inst.callReattach = func(string) (exec.ChildProcess, error) { return nil, nil }

	_, err := ls.reattachCall("child")
	require.ErrorContains(t, err, `no child "child"`)
}
