package thresher_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// rowProc builds start → nodes in a row → end.
func rowProc(t *testing.T, key string, nodes ...flow.Element) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)
	require.NoError(t, p.Add(start))

	branch(t, p, key, start, nodes...)

	return p
}

// branch adds nodes in a row after from, which the process has, and an end after
// them.
func branch(
	t *testing.T, p *process.Process, key string, from flow.Element,
	nodes ...flow.Element,
) {
	t.Helper()

	id := key + "-end-of"

	for _, n := range nodes {
		require.NoError(t, p.Add(n))
		link(t, from, n)
		from = n
		id += "-" + n.ID()
	}

	end, err := events.NewEndEvent("end", foundation.WithID(id))
	require.NoError(t, err)
	require.NoError(t, p.Add(end))
	link(t, from, end)
}

// heldStep is a step that waits for the gate and ignores its cancellation.
func heldStep(
	t *testing.T, id string, runs *atomic.Int32, gate <-chan struct{}, err error,
) flow.Element {
	t.Helper()

	return countingTask(t, id, runs, func() error {
		<-gate

		return err
	})
}

// steal gives the record of an instance to another engine, as a claim does.
func steal(t *testing.T, repo repository.Repository, id, owner string) {
	t.Helper()

	rec, ok, err := repo.Load(context.Background(), id)
	require.NoError(t, err)
	require.True(t, ok)

	rec.Lease = repository.Lease{
		Owner: owner, Incarnation: rec.Lease.Incarnation + 1,
		Expiry: rec.Lease.Expiry.Add(time.Hour),
	}
	require.NoError(t, repo.Save(context.Background(), rec))
}

func requireNotOwner(t *testing.T, err error, owner string) {
	t.Helper()

	var ae *errs.ApplicationError

	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.NotOwner), err)
	require.Equal(t, owner, ae.Details[observability.AttrOwnerEngineID])
}

func running(t *testing.T, runs *atomic.Int32, n int32) {
	t.Helper()

	require.Eventually(t, func() bool { return runs.Load() == n },
		5*time.Second, time.Millisecond)
}

// FIX-045 T-5, T-6 and T-18: an engine without its store runs a step past its lease,
// and another engine takes the instance over and finishes it.
func TestALostInstanceIsDetached(t *testing.T) {
	var runs1, runs2, next, after1, after2 atomic.Int32

	gate1, gate2 := make(chan struct{}), make(chan struct{})
	found := make(chan struct{})
	close(gate2)

	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	cord := &storeLink{Repository: repo}
	proc := func(
		runs, after *atomic.Int32, gate, nextGate chan struct{},
	) *process.Process {
		// steps don't wait for a save, so the next one may have begun when a save
		// finds the loss
		return rowProc(t, "lost", heldStep(t, "lost-step", runs, gate, nil),
			heldStep(t, "lost-next", &next, nextGate, nil),
			countingTask(t, "lost-after", after, func() error { return nil }))
	}
	p1 := proc(&runs1, &after1, gate1, found)
	p2 := proc(&runs2, &after2, gate2, gate2)

	th1, _ := waitEngine(t, "engine-1", cord, clk, membroker.New(),
		&annCollector{}, p1)
	fw := &factWatch{}
	t.Cleanup(th1.Observe(fw).Cancel)

	h, err := th1.StartLatest(p1.ID())
	require.NoError(t, err)
	running(t, &runs1, 1)

	_, saved, err := repo.Load(context.Background(), h.ID())
	require.NoError(t, err)
	require.True(t, saved)

	cord.cut.Store(true)
	clk.Advance(2 * time.Minute)

	th2, _ := waitEngine(t, "engine-2", repo, clk, membroker.New(),
		&annCollector{}, p2)
	h2, ok := th2.Instance(h.ID())
	require.True(t, ok)

	st, err := h2.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)

	cord.cut.Store(false)
	close(gate1)
	renewed(t, clk, func() bool { return h.State() == thresher.StateDetached })

	st, err = h.WaitCompletion(shortCtx(t))
	require.Equal(t, thresher.StateDetached, st)
	requireNotOwner(t, err, "engine-2")
	require.Equal(t, thresher.StateDetached, h.State())
	close(found)
	require.Eventually(t, func() bool {
		return thresher.LoopEnded(h) && fw.saw(observability.KindInstanceState,
			observability.PhaseDetached)
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, 1, fw.count(observability.KindInstanceState,
		observability.PhaseDetached))
	require.Zero(t, fw.count(observability.KindInstanceState,
		observability.PhaseCompleted), "nobody is told that it finished here")
	require.Zero(t, after1.Load(), "no step begins after the loss is found")
	require.EqualValues(t, 1, after2.Load())

	lost := fw.last(observability.KindInstanceState, observability.PhaseDetached)
	require.Equal(t, "engine-1", lost.Details[observability.AttrEngineID])
	require.Equal(t, "engine-2", lost.Details[observability.AttrOwnerEngineID])

	ids, err := th1.Instances(thresher.InstanceQuery{Stage: thresher.StageSettled})
	require.NoError(t, err)
	require.Equal(t, []string{h.ID()}, ids)
	require.NoError(t, th1.Forget(h.ID()))
}

// Whoever acts on a lost instance gets the same answer, also while a step of it runs
// on, and the record stays as the new owner has it.
func TestActingOnALostInstance(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var stuck, step, failed atomic.Int32

	gate, next := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(gate) })

	p, err := process.New("acted", foundation.WithID("acted"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("acted-start"))
	require.NoError(t, err)
	require.NoError(t, p.Add(start))

	branch(t, p, "acted", start, heldStep(t, "stuck", &stuck, gate, nil))
	branch(t, p, "acted", start, heldStep(t, "next", &step, next, nil))
	branch(t, p, "acted", start, humanNode(t, "human"))
	branch(t, p, "acted", start, countingTask(t, "failing", &failed,
		func() error { return errors.New("the step fails") }))

	repo, dist := memrepo.New(), &withdrawals{}
	th := ownerEngine(t, repo, dist, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, &stuck, 1)
	require.Eventually(t, func() bool {
		return h.OpenIncidents() == 1 && dist.count() == 1
	}, 5*time.Second, time.Millisecond)

	incidentID, taskID := h.Incidents()[0].ID, dist.taskIDs()[0]
	require.NoError(t, th.Claim(shortCtx(t), taskID, utActor{id: "operator"}))

	stealSaved(t, repo, h.ID(), "engine-9", taskID)

	rec, _, err := repo.Load(context.Background(), h.ID())
	require.NoError(t, err)

	close(next)

	st, err := h.WaitCompletion(shortCtx(t))
	require.Equal(t, thresher.StateDetached, st)
	requireNotOwner(t, err, "engine-9")
	require.False(t, thresher.LoopEnded(h), "a step runs on")

	for name, act := range map[string]func() error{
		"cancel": func() error {
			_, err := h.Cancel(shortCtx(t))

			return err
		},
		"retry":   func() error { return h.RetryIncident(shortCtx(t), incidentID) },
		"resolve": func() error { return h.ResolveIncident(shortCtx(t), incidentID) },
		"drop":    func() error { return h.DropIncident(shortCtx(t), incidentID) },
		"claim": func() error {
			return th.Claim(shortCtx(t), taskID, utActor{id: "operator"})
		},
		"take": func() error {
			_, err := th.Take(shortCtx(t), taskID, utActor{id: "operator"})

			return err
		},
		"complete": func() error {
			return th.Complete(shortCtx(t), taskID, utActor{id: "operator"},
				taskResult(t))
		},
	} {
		t.Run(name, func(t *testing.T) { requireNotOwner(t, act(), "engine-9") })
	}

	require.Zero(t, dist.withdrawn.Load(), "the task belongs to the new owner")

	after, _, err := repo.Load(context.Background(), h.ID())
	require.NoError(t, err)
	require.Equal(t, rec, after)
}

// withdrawals is a distributor that counts what is taken back.
type withdrawals struct {
	annCollector
	withdrawn atomic.Int32
}

func (w *withdrawals) Withdraw(context.Context, string) error {
	w.withdrawn.Add(1)

	return nil
}

// ownerEngine is waitEngine with another distributor.
func ownerEngine(
	t *testing.T, repo repository.Repository, dist *withdrawals,
	procs ...*process.Process,
) *thresher.Thresher {
	t.Helper()

	th, err := thresher.New("engine-1",
		thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
		thresher.WithRepository(repo), thresher.WithTaskDistributor(dist),
		thresher.WithClock(clocktest.New(dehydrationEpoch)),
		thresher.WithEngineGroup("waits"), thresher.WithLeaseTTL(time.Minute))
	require.NoError(t, err)

	for _, p := range procs {
		_, err = th.RegisterProcess(p)
		require.NoError(t, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, th.Run(ctx))

	return th
}

// stealSaved gives the record away once it holds what it has to and doesn't change
// any more.
func stealSaved(
	t *testing.T, repo repository.Repository, id, owner string, holds ...string,
) {
	t.Helper()

	last := int64(-1)

	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), id)
		if err != nil || !ok {
			return false
		}

		for _, h := range holds {
			if !bytes.Contains(rec.Payload, []byte(h)) {
				return false
			}
		}

		quiet := rec.RecVersion == last
		last = rec.RecVersion

		return quiet
	}, 5*time.Second, 30*time.Millisecond)

	steal(t, repo, id, owner)
}

// FIX-045 T-9: the called instance and the caller of a lost one.
func TestALostCallerLeavesItsChild(t *testing.T) {
	var step, after atomic.Int32

	next := make(chan struct{})
	child := rowProc(t, "lc-child", humanNode(t, "lc-human"))
	p, err := process.New("lc", foundation.WithID("lc"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("lc-start"))
	require.NoError(t, err)
	require.NoError(t, p.Add(start))

	call, err := activities.NewCallActivity("call", child.ID(),
		foundation.WithID("lc-call"))
	require.NoError(t, err)

	branch(t, p, "lc", start, call, countingTask(t, "lc-after", &after, nil))
	branch(t, p, "lc", start, heldStep(t, "lc-next", &step, next, nil))

	repo, dist := memrepo.New(), &withdrawals{}
	th := ownerEngine(t, repo, dist, child, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	ch := childOf(t, th, h.ID())
	running(t, &step, 1)
	stealSaved(t, repo, h.ID(), "engine-9", ch.ID())
	close(next)

	_, err = h.WaitCompletion(shortCtx(t))
	requireNotOwner(t, err, "engine-9")
	require.Equal(t, thresher.StateDehydrated, ch.State())

	// the call tree belongs to the owner of the caller, and so does this task
	who := utActor{id: "operator"}
	require.NoError(t, th.Claim(shortCtx(t), dist.taskIDs()[0], who))
	requireNotOwner(t, th.Complete(shortCtx(t), dist.taskIDs()[0], who,
		taskResult(t)), "engine-9")
	require.Equal(t, thresher.StateDehydrated, ch.State())
	require.Zero(t, dist.withdrawn.Load())
	require.Never(t, func() bool { return after.Load() > 0 },
		300*time.Millisecond, 10*time.Millisecond)
}

// FIX-045 T-9, the other side: a lost child doesn't resume its caller.
func TestALostChildDoesNotResumeItsCaller(t *testing.T) {
	var step atomic.Int32

	gate := make(chan struct{})
	child := rowProc(t, "ld-child", heldStep(t, "ld-step", &step, gate, nil))
	p := callerOf(t, "ld", child)
	repo := memrepo.New()
	th := ownerEngine(t, repo, &withdrawals{}, child, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, &step, 1)

	ids, err := th.Instances(thresher.InstanceQuery{ParentID: h.ID()})
	require.NoError(t, err)
	require.Len(t, ids, 1)

	stealSaved(t, repo, ids[0], "engine-9")
	close(gate)

	ch, ok := th.Instance(ids[0])
	require.True(t, ok)

	_, err = ch.WaitCompletion(shortCtx(t))
	requireNotOwner(t, err, "engine-9")
	require.Never(t, func() bool { return h.State() != thresher.StateActive },
		300*time.Millisecond, 10*time.Millisecond)
}

// FIX-045 T-10: a step that fails after the loss is caught by nobody, and nothing is
// undone.
func TestALostInstanceHandlesNoError(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var stuck, stuckToo, step, lane atomic.Int32

	gate, next := make(chan struct{}), make(chan struct{})

	fails, err := events.NewBpmnError("E1", errors.New("the step fails"))
	require.NoError(t, err)

	p, err := process.New("le", foundation.WithID("le"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("le-start"))
	require.NoError(t, err)
	require.NoError(t, p.Add(start))

	host := heldStep(t, "le-host", &stuck, gate, fails)

	branch(t, p, "le", start, host)
	branch(t, p, "le", start, heldStep(t, "le-next", &step, next, nil))

	// a step that can be undone, one that runs over the loss, and an end that undoes
	var worked, undone atomic.Bool

	ced, err := events.NewCompensationEventDefinition(nil, true)
	require.NoError(t, err)

	undo, err := events.NewEndEvent("undo", events.WithCompensationTrigger(ced),
		foundation.WithID("le-undo"))
	require.NoError(t, err)

	work, held := laneTask(t, "work", &worked), heldStep(t, "le-held", &stuckToo, gate, nil)

	for _, e := range append([]flow.Element{work, held, undo},
		compGuardE2E(t, work, "undo-work", &undone)...) {
		require.NoError(t, p.Add(e))
	}

	link(t, start, work)
	link(t, work, held)
	link(t, held, undo)

	bpErr, err := bpmncommon.NewError("fails", "E1", nil)
	require.NoError(t, err)

	eed, err := events.NewErrorEventDefinition(bpErr)
	require.NoError(t, err)

	be, err := events.NewBoundaryEvent("caught", host.(flow.ActivityNode), eed, true,
		foundation.WithID("le-caught"))
	require.NoError(t, err)
	require.NoError(t, p.Add(be))
	branch(t, p, "le", be, countingTask(t, "le-lane", &lane, nil))

	repo := memrepo.New()
	th := ownerEngine(t, repo, &withdrawals{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, &stuck, 1)
	running(t, &stuckToo, 1)
	running(t, &step, 1)
	stealSaved(t, repo, h.ID(), "engine-9")
	close(next)

	_, err = h.WaitCompletion(shortCtx(t))
	requireNotOwner(t, err, "engine-9")

	close(gate)
	require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
		5*time.Second, time.Millisecond)
	require.Zero(t, lane.Load())
	require.True(t, worked.Load())
	require.False(t, undone.Load())
	require.Zero(t, h.OpenIncidents())
	require.Equal(t, thresher.StateDetached, h.State())
}

// How a store breaks a save. A driver that repeats a save whose answer it has lost
// gets a refusal: the version is the next one already.
const (
	saveFails = iota
	answerLost
	savedAndRefused
)

// fickleStore breaks one save, by its number.
type fickleStore struct {
	repository.Repository
	saves  atomic.Int32
	breaks int32
	how    int
}

func (f *fickleStore) Save(ctx context.Context, r repository.InstanceRecord) error {
	if f.saves.Add(1) != f.breaks {
		return f.Repository.Save(ctx, r)
	}

	if f.how == saveFails {
		return errStoreCut
	}

	if err := f.Repository.Save(ctx, r); err != nil {
		return err
	}

	if f.how == savedAndRefused {
		return f.Repository.Save(ctx, r)
	}

	return errStoreCut
}

// FIX-045 T-7 and T-8: a store that fails once doesn't take the instance away,
// whichever save it is.
func TestAStoreThatFailsOnceTakesNothingAway(t *testing.T) {
	run := func(t *testing.T, breaks int32, how int) (int32, repository.Status) {
		var first, second atomic.Int32

		repo := &fickleStore{
			Repository: memrepo.New(), breaks: breaks, how: how,
		}
		p := rowProc(t, "fickle", countingTask(t, "f-1", &first, nil),
			countingTask(t, "f-2", &second, nil))
		clk := clocktest.New(dehydrationEpoch)
		th, _ := waitEngine(t, "engine-1", repo, clk, membroker.New(),
			&annCollector{}, p)
		fw := &factWatch{}
		t.Cleanup(th.Observe(fw).Cancel)

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		// the last save is repeated after a short pause
		require.Eventually(t, func() bool {
			clk.Advance(time.Second)

			return h.State() == thresher.StateCompleted
		}, 5*time.Second, 5*time.Millisecond)

		_, err = h.WaitCompletion(shortCtx(t))
		require.NoError(t, err)
		require.EqualValues(t, 1, first.Load())
		require.EqualValues(t, 1, second.Load())
		require.Zero(t, fw.count(observability.KindInstanceState,
			observability.PhaseDetached))

		// two saves may become one, if the loop still waits for the event of a track, so
		// not every run gets as far as the save that breaks
		broke := breaks > 0 && repo.saves.Load() >= breaks
		if broke && how != savedAndRefused {
			require.Eventually(t, func() bool {
				return fw.count(observability.KindInstanceState,
					observability.PhaseCheckpointDeferred) == 1
			}, 5*time.Second, time.Millisecond, "a save that failed is reported")
		}

		rec, _, err := repo.Load(context.Background(), h.ID())
		require.NoError(t, err)

		doc, err := checkpoint.Unmarshal(rec.Payload)
		require.NoError(t, err)

		if rec.Status == repository.StatusCompleted {
			require.EqualValues(t, thresher.StateCompleted, doc.Status)
		}

		return repo.saves.Load(), rec.Status
	}

	all, st := run(t, 0, saveFails)
	require.Equal(t, repository.StatusCompleted, st)
	require.Greater(t, all, int32(2))

	for n := int32(1); n <= all; n++ {
		t.Run(fmt.Sprintf("the answer to save %d is lost", n), func(t *testing.T) {
			_, st := run(t, n, answerLost)
			require.Equal(t, repository.StatusCompleted, st)
		})

		t.Run(fmt.Sprintf("save %d arrives and is refused", n), func(t *testing.T) {
			_, st := run(t, n, savedAndRefused)
			require.Equal(t, repository.StatusCompleted, st)
		})

		t.Run(fmt.Sprintf("save %d fails", n), func(t *testing.T) {
			_, st := run(t, n, saveFails)
			require.Equal(t, repository.StatusCompleted, st)
		})
	}
}

// lateClaim gives the record to another engine just before the last save.
type lateClaim struct {
	repository.Repository
	t *testing.T
}

func (l *lateClaim) Save(ctx context.Context, r repository.InstanceRecord) error {
	if r.Status.IsTerminal() {
		steal(l.t, l.Repository, r.ID, "engine-9")
	}

	return l.Repository.Save(ctx, r)
}

// FIX-045 T-6: an end that the store doesn't accept is no end.
func TestAnEndAfterTheLossIsNotReported(t *testing.T) {
	p := rowProc(t, "late", countingTask(t, "late-step", new(atomic.Int32), nil))
	th := ownerEngine(t, &lateClaim{Repository: memrepo.New(), t: t},
		&withdrawals{}, p)
	fw := &factWatch{}
	t.Cleanup(th.Observe(fw).Cancel)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return thresher.LoopEnded(h) && fw.saw(observability.KindInstanceState,
			observability.PhaseDetached)
	}, 5*time.Second, time.Millisecond)

	st, err := h.WaitCompletion(shortCtx(t))
	require.Equal(t, thresher.StateDetached, st)
	requireNotOwner(t, err, "engine-9")
	require.Equal(t, thresher.StateDetached, h.State())
	require.Zero(t, fw.count(observability.KindInstanceState,
		observability.PhaseCompleted))
}

// Whoever waits for an instance learns of its loss also after it has come back to
// memory as another object.
func TestTheWaitFollowsARebuiltInstance(t *testing.T) {
	var step atomic.Int32

	gate := make(chan struct{})
	repo, dist := memrepo.New(), &withdrawals{}
	p := rowProc(t, "moved", humanNode(t, "m-human"),
		heldStep(t, "m-step", &step, gate, nil))
	th := ownerEngine(t, repo, dist, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	got := make(chan error, 1)

	go func() {
		_, err := h.WaitCompletion(shortCtx(t))
		got <- err
	}()

	time.Sleep(20 * time.Millisecond) // the wait begins on the first object
	completeTask(t, th, dist.taskIDs()[0])
	running(t, &step, 1)
	stealSaved(t, repo, h.ID(), "engine-9")
	close(gate)
	requireNotOwner(t, <-got, "engine-9")
}

func TestWaitCompletionNeedsAContext(t *testing.T) {
	p := rowProc(t, "no-ctx", humanNode(t, "nc-human"))
	th := ownerEngine(t, memrepo.New(), &withdrawals{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	_, err = h.WaitCompletion(nil) //nolint:staticcheck // the point of the test
	require.ErrorContains(t, err, "WaitCompletion: ctx is nil")
}

// last returns the latest fact of a kind and a phase.
func (fw *factWatch) last(
	k observability.Kind, p observability.Phase,
) observability.Fact {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	var out observability.Fact

	for _, f := range fw.facts {
		if f.Kind == k && f.Phase == p {
			out = f
		}
	}

	return out
}

// A trigger that waits for the last save of a dehydration doesn't take the instance
// back if this save finds that another engine has it.
func TestAWakeLeavesALostInstance(t *testing.T) {
	var hit atomic.Bool

	repo := &slowLastSave{
		Repository: memrepo.New(),
		reached:    make(chan struct{}), goOn: make(chan struct{}),
	}
	p := longTimerProc(t, "lost-wake", dehydrationEpoch.Add(2*time.Hour), &hit)
	th, fw, clk, stop := bootDehydrationEngine(t, "engine-lw", repo, p)
	t.Cleanup(stop)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	<-repo.reached
	steal(t, repo.Repository, h.ID(), "engine-9")
	clk.Advance(3 * time.Hour)
	time.Sleep(50 * time.Millisecond) // the wake waits for the save now
	close(repo.goOn)

	_, err = h.WaitCompletion(shortCtx(t))
	requireNotOwner(t, err, "engine-9")
	require.Never(t, func() bool {
		return hit.Load() || fw.saw(observability.KindInstanceState,
			observability.PhaseHydrated)
	}, 150*time.Millisecond, 10*time.Millisecond)

	rec, _, err := repo.Load(context.Background(), h.ID())
	require.NoError(t, err)
	require.Equal(t, "engine-9", rec.Lease.Owner)
}

// An action on an instance whose loss nobody has noticed yet finds it out itself.
func TestAnActionFindsTheLossItself(t *testing.T) {
	for _, name := range []string{"retry", "resolve", "drop", "complete"} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var stuck, failed atomic.Int32

			gate := make(chan struct{})
			t.Cleanup(func() { close(gate) })

			p, err := process.New("found", foundation.WithID("found"))
			require.NoError(t, err)

			start, err := events.NewStartEvent("start",
				foundation.WithID("found-start"))
			require.NoError(t, err)
			require.NoError(t, p.Add(start))

			branch(t, p, "found", start, heldStep(t, "stuck", &stuck, gate, nil))
			branch(t, p, "found", start, humanNode(t, "human"))
			branch(t, p, "found", start, countingTask(t, "failing", &failed,
				func() error { return errors.New("the step fails") }))

			repo, dist := memrepo.New(), &withdrawals{}
			th := ownerEngine(t, repo, dist, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			running(t, &stuck, 1)
			require.Eventually(t, func() bool {
				return h.OpenIncidents() == 1 && dist.count() == 1
			}, 5*time.Second, time.Millisecond)

			incidentID, taskID := h.Incidents()[0].ID, dist.taskIDs()[0]
			require.NoError(t, th.Claim(shortCtx(t), taskID,
				utActor{id: "operator"}))
			stealSaved(t, repo, h.ID(), "engine-9", taskID)

			requireNotOwner(t, map[string]func() error{
				"retry": func() error {
					return h.RetryIncident(shortCtx(t), incidentID)
				},
				"resolve": func() error {
					return h.ResolveIncident(shortCtx(t), incidentID)
				},
				"drop": func() error {
					return h.DropIncident(shortCtx(t), incidentID)
				},
				"complete": func() error {
					return th.Complete(shortCtx(t), taskID,
						utActor{id: "operator"}, taskResult(t))
				},
			}[name](), "engine-9")
			require.Zero(t, dist.withdrawn.Load())
			require.Equal(t, thresher.StateDetached, h.State())
		})
	}
}

// strictStore refuses a canceled context, as a database does.
type strictStore struct{ repository.Repository }

func (s strictStore) Save(ctx context.Context, r repository.InstanceRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	return s.Repository.Save(ctx, r)
}

func TestTheEndOfACanceledInstanceIsSaved(t *testing.T) {
	var runs atomic.Int32

	gate := make(chan struct{})
	repo := strictStore{memrepo.New()}
	p := rowProc(t, "strict", heldStep(t, "strict-step", &runs, gate, nil))
	th := ownerEngine(t, repo, &withdrawals{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, &runs, 1)
	time.AfterFunc(20*time.Millisecond, func() { close(gate) })

	st, err := h.Cancel(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateTerminated, st)

	rec, _, err := repo.Load(context.Background(), h.ID())
	require.NoError(t, err)
	require.Equal(t, repository.StatusTerminated, rec.Status)
}

// The end of a caller doesn't reach a child that another engine has.
func TestTheEndOfACallerLeavesALostChild(t *testing.T) {
	var step atomic.Int32

	gate := make(chan struct{})
	child := rowProc(t, "le-child", heldStep(t, "le-child-step", &step, gate, nil))
	p := callerOf(t, "le-caller", child)
	repo := memrepo.New()
	th := ownerEngine(t, repo, &withdrawals{}, child, p)
	fw := &factWatch{}
	t.Cleanup(th.Observe(fw).Cancel)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, &step, 1)

	ids, err := th.Instances(thresher.InstanceQuery{ParentID: h.ID()})
	require.NoError(t, err)
	require.Len(t, ids, 1)
	stealSaved(t, repo, ids[0], "engine-9")
	close(gate)

	ch, ok := th.Instance(ids[0])
	require.True(t, ok)
	_, err = ch.WaitCompletion(shortCtx(t))
	requireNotOwner(t, err, "engine-9")

	st, err := h.Cancel(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateTerminated, st)
	require.Never(t, func() bool {
		return fw.saw(observability.KindInstanceState, observability.PhaseFailed)
	}, 100*time.Millisecond, 10*time.Millisecond)

	rec, _, err := repo.Load(context.Background(), ids[0])
	require.NoError(t, err)
	require.Equal(t, "engine-9", rec.Lease.Owner)
	require.False(t, rec.Status.IsTerminal())
}
