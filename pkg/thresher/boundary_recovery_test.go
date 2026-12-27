package thresher_test

import (
	"context"
	"errors"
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
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// boundedTaskProc builds start → UserTask(guarded by an interrupting boundary
// timer at `when`) → end, with the boundary's exception flow recording that it
// fired. Every id is pinned: cross-engine recovery resolves the recorded ids
// against the recovering engine's own registration.
func boundedTaskProc(
	t *testing.T, key string, when time.Time, escalated *atomic.Bool,
) *process.Process {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start",
		foundation.WithID(key+"-start"))
	require.NoError(t, err)

	ut, err := activities.NewUserTask("approve",
		activities.WithCandidateUsers("operator"),
		activities.WithOutput("result", "string", true),
		activities.WithoutParams(),
		foundation.WithID(key+"-approve"))
	require.NoError(t, err)

	def, err := events.NewTimerEventDefinition(timeExpr(t, when), nil, nil)
	require.NoError(t, err)

	// the boundary is a NODE: its id is pinned like every other, or the
	// recovering engine cannot resolve what the checkpoint recorded.
	bnd, err := events.NewBoundaryEvent("escalate", ut, def, true,
		foundation.WithID(key+"-escalate"))
	require.NoError(t, err)

	lane := pinnedLane(t, key+"-lane", escalated)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	escEnd, err := events.NewEndEvent("esc-end",
		foundation.WithID(key+"-escend"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, ut, bnd, lane, end, escEnd} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, ut)
	link(t, ut, end)
	link(t, bnd, lane)
	link(t, lane, escEnd)

	return p
}

// TestRestartRecoveryBoundaryDeadline covers SRD-071 T-15 (FR-9a) end to end:
// an armed boundary survives a crash and fires at the deadline it was ORIGINALLY
// given, not one recomputed at recovery.
//
// "Approve within X or escalate" is the canonical shape, and before FR-9a the
// checkpoint recorded nothing about the boundary at all: the recovering engine
// re-armed it by re-evaluating the definition, so the escalation clock restarted
// on every recovery. An instance recovered often enough would never escalate —
// silently, since each individual recovery looks correct.
//
// The two engines build the SAME process with DIFFERENT deadlines — a near one
// on engine-1, an hour out on engine-2. That is what a duration-based boundary
// does in reality: "24h from now" resolves to a different instant every time it
// is evaluated, and the recovering engine evaluates it later. So the deadline
// engine-2 would compute for itself is an hour away, and the only way the
// escalation can fire inside this test is if the RECORDED one was restored.
func TestRestartRecoveryBoundaryDeadline(t *testing.T) {
	repo := memrepo.New()
	link1 := &storeLink{Repository: repo}
	dist1 := &annCollector{}
	dist2 := &annCollector{}

	// far enough out for the crash and the recovery to come first
	deadline := time.Now().Add(2500 * time.Millisecond)

	var esc1, esc2 atomic.Bool

	p1 := boundedTaskProc(t, "rr-bnd", deadline, &esc1)

	th1 := bndEngine(t, "engine-1", link1, 80*time.Millisecond, dist1, p1)

	h, err := th1.StartLatest(p1.ID())
	require.NoError(t, err)

	instID := h.ID()

	require.Eventually(t, func() bool { return dist1.count() == 1 },
		2*time.Second, 5*time.Millisecond,
		"the guarded task must park and be announced")

	// The park checkpoint must carry the ARMED BOUNDARY before the crash — it
	// is what holds the recorded deadline. Gating on Status alone raced the
	// checkpoint that adds the boundary, and the assertions below would then
	// fail on a record that was merely young (the same gap waitParkedRecord
	// closes for the track's own wait).
	require.Eventually(t, func() bool {
		rec, ok, _ := repo.Load(context.Background(), instID)
		if !ok || rec.Status != repository.StatusActive {
			return false
		}

		d, uerr := checkpoint.Unmarshal(rec.Payload)

		return uerr == nil && len(d.Boundaries) > 0 && d.Boundaries[0].Timer != nil
	}, 2*time.Second, 5*time.Millisecond,
		"the park checkpoint must record the armed boundary")

	rec, ok, err := repo.Load(context.Background(), instID)
	require.NoError(t, err)
	require.True(t, ok)

	doc, err := checkpoint.Unmarshal(rec.Payload)
	require.NoError(t, err)
	require.NotEmpty(t, doc.Boundaries,
		"the checkpoint must record the armed boundary")
	require.NotNil(t, doc.Boundaries[0].Timer,
		"a timer boundary records the deadline it resolved")
	require.True(t, deadline.Equal(doc.Boundaries[0].Timer.Deadline),
		"the recorded deadline is the one the boundary was armed with")

	// Released from memory, the instance needs the store to run on: engine-1's
	// timer alone can't start its escalation.
	require.Eventually(t, func() bool {
		return h.State() == thresher.StateDehydrated
	}, 2*time.Second, 5*time.Millisecond, "the idle instance must be released")

	// Engine-1 crashes: nothing it does reaches the store any more. Letting only
	// its lease lapse isn't enough, because its timer for the same deadline stays
	// armed, and it would compete with engine-2 for the instance.
	link1.cut.Store(true)

	time.Sleep(120 * time.Millisecond)

	// engine-2's own definition resolves an HOUR out: if the recovery
	// re-evaluated instead of restoring, nothing would fire here.
	p2 := boundedTaskProc(t, "rr-bnd", time.Now().Add(time.Hour), &esc2)

	bndEngine(t, "engine-2", repo, time.Minute, dist2, p2)

	require.Eventually(t, func() bool {
		return esc2.Load()
	}, 6*time.Second, 5*time.Millisecond,
		"the recovered boundary must fire at its RECORDED deadline — a "+
			"re-evaluated one would have restarted the escalation clock")
	require.False(t, esc1.Load(), "a crashed engine runs nothing")
}

// storeLink is the connection of one engine to the shared store. A crashed engine
// has none: after the cut it neither reads nor writes a record.
type storeLink struct {
	repository.Repository
	cut atomic.Bool
	// last lets one more save through, and cuts the engine off then.
	last atomic.Bool
	// saves makes only the saves fail.
	saves atomic.Bool
}

func (l *storeLink) Save(ctx context.Context, rec repository.InstanceRecord) error {
	if l.cut.Load() || l.saves.Load() {
		return errStoreCut
	}

	if l.last.CompareAndSwap(true, false) {
		defer l.cut.Store(true)
	}

	return l.Repository.Save(ctx, rec)
}

func (l *storeLink) Load(
	ctx context.Context, id string,
) (repository.InstanceRecord, bool, error) {
	if l.cut.Load() {
		return repository.InstanceRecord{}, false, errStoreCut
	}

	return l.Repository.Load(ctx, id)
}

func (l *storeLink) ListInFlight(
	ctx context.Context, group string, now time.Time,
) ([]string, error) {
	if l.cut.Load() {
		return nil, errStoreCut
	}

	return l.Repository.ListInFlight(ctx, group, now)
}

var errStoreCut = errors.New("the engine has crashed")

// bndEngine boots a checkpoint-armed engine with a task distributor and the
// given lease TTL.
func bndEngine(
	t *testing.T, name string, repo repository.Repository,
	ttl time.Duration, dist *annCollector, p *process.Process,
) *thresher.Thresher {
	t.Helper()

	th, err := thresher.New(name,
		thresher.WithoutBanner(),
		thresher.WithoutStartupConfig(),
		thresher.WithRepository(repo),
		thresher.WithTaskDistributor(dist),
		thresher.WithEngineGroup(recoveryGroup),
		thresher.WithLeaseTTL(ttl))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	_, err = th.RegisterProcess(p)
	require.NoError(t, err)
	require.NoError(t, th.Run(ctx))

	return th
}
