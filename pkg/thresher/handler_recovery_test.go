package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// lateProc is start → UserTask → end with an Event Sub-Process that a date starts.
func lateProc(
	t *testing.T, key string, when time.Time, late *atomic.Bool,
) *process.Process {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)
	ut, err := activities.NewUserTask("approve",
		activities.WithCandidateUsers("operator"), activities.WithoutParams(),
		activities.WithOutput("result", "string", true), foundation.WithID(key+"-approve"))
	require.NoError(t, err)
	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	es, err := activities.NewSubProcess("late", foundation.WithID(key+"-late"),
		activities.WithTriggeredByEvent())
	require.NoError(t, err)
	def, err := events.NewTimerEventDefinition(timeExpr(t, when), nil, nil)
	require.NoError(t, err)
	ls, err := events.NewStartEvent("late-start", foundation.WithID(key+"-late-start"),
		events.WithTimerTrigger(def))
	require.NoError(t, err)
	lane := pinnedLane(t, key+"-lane", late)
	le, err := events.NewEndEvent("late-end", foundation.WithID(key+"-late-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{ls, lane, le} {
		require.NoError(t, es.Add(e))
	}

	link(t, ls, lane)
	link(t, lane, le)

	for _, e := range []flow.Element{start, ut, end, es} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, ut)
	link(t, ut, end)

	return p
}

// FIX-093 T-5: the date of an Event Sub-Process passes while the engine is down. The next
// engine starts the handler at once, and the instance goes on to its end.
func TestADateThatPassesWhileTheEngineIsDown(t *testing.T) {
	repo := memrepo.New()
	link1 := &storeLink{Repository: repo}
	when := time.Now().Add(700 * time.Millisecond)

	var before, late atomic.Bool

	th1 := bndEngine(t, "engine-1", link1, 80*time.Millisecond, &annCollector{},
		lateProc(t, "rr-late", when, &before))
	h, err := th1.StartLatest("rr-late")
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		rec, ok, _ := repo.Load(context.Background(), h.ID())
		if !ok {
			return false
		}

		d, uerr := checkpoint.Unmarshal(rec.Payload)

		return uerr == nil && len(d.Handlers) == 1 && len(d.Tracks) == 1 &&
			d.Tracks[0].NodeID == "rr-late-approve"
	}, 600*time.Millisecond, 5*time.Millisecond, "the timer is recorded")
	link1.cut.Store(true)

	time.Sleep(time.Until(when) + 50*time.Millisecond)

	th2 := bndEngine(t, "engine-2", repo, time.Minute, &annCollector{},
		lateProc(t, "rr-late", when, &late))
	require.Eventually(t, late.Load, 3*time.Second, 5*time.Millisecond,
		"the handler runs at once")
	require.Eventually(t, func() bool {
		again, ok := th2.Instance(h.ID())

		return ok && again.State() == thresher.StateCompleted
	}, 3*time.Second, 5*time.Millisecond, "the instance completes")
}
