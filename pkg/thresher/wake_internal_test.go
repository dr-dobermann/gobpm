package thresher

import (
	"context"
	"errors"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	gerrs "github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
)

// wakeEpoch anchors the controlled clock of the unit traces.
var wakeEpoch = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// TestHoldTimerWithoutService: without a running timer service (a volatile
// engine — no Repository) a hold is DECLINED, so the caller keeps the wait
// resident on its in-hub waiter rather than losing the timer (SRD-071 FR-3).
func TestHoldTimerWithoutService(t *testing.T) {
	th, err := New("engine-noservice",
		WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)

	err = th.HoldTimer("i-1", "t-1", nil, wakeEpoch.Add(time.Hour), 0, exec.WaitNode)
	require.Error(t, err, "a volatile engine holds nothing")

	// the paired withdraw is a no-op, never a panic.
	th.ReleaseWaits("i-1", "t-1")
}

// The same for a subscription: without a record there is nothing to wake, so the instance
// keeps its wait.
func TestHoldSubscriptionWithoutARepository(t *testing.T) {
	th, err := New("engine-norepo", WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)

	require.ErrorContains(t,
		th.HoldSubscription("i-1", "t-1", wakeMessageDef(t, "ORDER"), nil, exec.WaitNode, nil),
		"no checkpoints")
	require.Empty(t, th.subs)
}

// TestWakeSingleFlightLatch covers §4.6's latch directly: the first claim wins,
// a concurrent one is refused until released.
func TestWakeSingleFlightLatch(t *testing.T) {
	th, err := New("engine-latch", WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)

	_, claimed := th.claimWake("i-1")
	require.True(t, claimed, "the first wake claims")

	done, claimed := th.claimWake("i-1")
	require.False(t, claimed, "a concurrent wake is refused")
	require.NotNil(t, done,
		"a refused claim hands back the channel to wait on — the loser must be "+
			"able to retry its own payload (FIX-037 §1.1)")

	_, claimed = th.claimWake("i-2")
	require.True(t, claimed, "a different instance is unaffected")

	th.releaseWake("i-1")

	select {
	case <-done:
	default:
		t.Fatal("releaseWake must close the channel losers wait on")
	}

	_, claimed = th.claimWake("i-1")
	require.True(t, claimed, "the latch clears on release")
}

// TestTimerServiceReleaseAndIdle covers the service's bookkeeping: an idle
// service holds no deadline, a hold becomes the nearest one, and a release
// withdraws it (idempotently).
func TestTimerServiceReleaseAndIdle(t *testing.T) {
	clk := clocktest.New(wakeEpoch)

	var woke []string

	ts := newTimerService(clk, DefaultWakeRetryBackoff,
		func(id string, _ *instance.PendingTrigger) bool {
			woke = append(woke, id)

			return true
		})

	_, ok := ts.nearest()
	require.False(t, ok, "an idle service holds nothing")

	deadline := wakeEpoch.Add(time.Hour)
	ts.hold(timerHold{instanceID: "i-1", trackID: "t-1", deadline: deadline},
		ts.beginArm("i-1", "t-1", exec.WaitNode))

	got, ok := ts.nearest()
	require.True(t, ok)
	require.True(t, deadline.Equal(got))

	// an earlier hold wins the nearest slot.
	earlier := wakeEpoch.Add(30 * time.Minute)
	ts.hold(timerHold{instanceID: "i-2", trackID: "t-2", deadline: earlier},
		ts.beginArm("i-2", "t-2", exec.WaitNode))

	got, _ = ts.nearest()
	require.True(t, earlier.Equal(got))

	ts.release("i-2", "t-2")
	got, _ = ts.nearest()
	require.True(t, deadline.Equal(got), "the withdrawn hold is gone")

	ts.release("i-2", "t-2") // idempotent

	// nothing is due yet.
	ts.fireDue(context.Background())
	require.Empty(t, woke)

	// past the deadline it fires ONCE and drops the hold (overdue collapses).
	clk.Set(deadline.Add(time.Minute))
	ts.fireDue(context.Background())
	require.Equal(t, []string{"i-1"}, woke)

	ts.fireDue(context.Background())
	require.Equal(t, []string{"i-1"}, woke, "a fired hold is one-shot")
}

// TestTimerServiceRunStops: run returns when its context is canceled, and a
// canceled context stops fireDue mid-batch.
func TestTimerServiceRunStops(t *testing.T) {
	clk := clocktest.New(wakeEpoch)
	ts := newTimerService(clk, DefaultWakeRetryBackoff,
		func(string, *instance.PendingTrigger) bool { return true })

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		ts.run(ctx)
		close(done)
	}()

	// a hold kicks the loop into recomputing its nearest deadline.
	ts.hold(timerHold{
		instanceID: "i-1", trackID: "t-1",
		deadline: wakeEpoch.Add(time.Hour),
	}, ts.beginArm("i-1", "t-1", exec.WaitNode))

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not stop on context cancel")
	}

	// a canceled context aborts the fire batch without waking.
	var woke int

	ts2 := newTimerService(clk, DefaultWakeRetryBackoff,
		func(string, *instance.PendingTrigger) bool {
			woke++

			return true
		})
	ts2.hold(timerHold{
		instanceID: "i-9", trackID: "t-9", deadline: wakeEpoch,
	}, ts2.beginArm("i-9", "t-9", exec.WaitNode))
	ts2.fireDue(ctx)
	require.Zero(t, woke, "a canceled wake batch fires nothing")
}

// wakeSignalDef / wakeMessageDef build REAL definitions — the hub's waiters
// resolve them by concrete type, so a stub would never register.
func wakeSignalDef(t *testing.T, name string) flow.EventDefinition {
	t.Helper()

	sig, err := events.NewSignal(name, nil)
	require.NoError(t, err)

	def, err := events.NewSignalEventDefinition(sig)
	require.NoError(t, err)

	return def
}

func wakeMessageDef(t *testing.T, name string) flow.EventDefinition {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	return events.MustMessageEventDefinition(
		bpmncommon.MustMessage(name, data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID(name+"_in"))), nil)
}

func wakeTimerDef(
	t *testing.T, opts ...options.Option,
) flow.EventDefinition {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	expr, err := goexpr.New(nil,
		data.MustItemDefinition(values.NewVariable(time.Time{})),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(wakeEpoch.Add(time.Hour)), nil
		})
	require.NoError(t, err)

	def, err := events.NewTimerEventDefinition(expr, nil, nil, opts...)
	require.NoError(t, err)

	return def
}

// armedWakeEngine boots a checkpoint-armed, started engine for the holder
// bookkeeping traces.
func armedWakeEngine(t *testing.T, name string) (*Thresher, context.CancelFunc) {
	t.Helper()

	th, err := New(name,
		WithoutBanner(), WithoutStartupConfig(),
		WithRepository(memrepo.New()),
		WithClock(clocktest.New(wakeEpoch)))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, th.Run(ctx))

	return th, cancel
}

// TestHoldAndReleaseWaits covers the per-track hold bookkeeping (SRD-071
// FR-3/FR-7): a track may hold SEVERAL subscriptions (the Event-Based Gateway
// set), and ReleaseWaits withdraws them all at once — plus its timer — and is
// idempotent.
func TestHoldAndReleaseWaits(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-holds")
	defer cancel()

	sigA, sigB := wakeSignalDef(t, "sig-a"), wakeSignalDef(t, "sig-b")

	require.NoError(t, th.HoldSubscription("i-1", "t-1", sigA, nil, exec.WaitNode, nil))
	require.NoError(t, th.HoldSubscription("i-1", "t-1", sigB, nil, exec.WaitNode, nil))
	require.NoError(t, th.HoldSubscription("i-1", "t-2", sigA, []string{"K"}, exec.WaitNode, nil))

	require.NoError(t, th.HoldTimer("i-1", "t-1",
		wakeTimerDef(t), wakeEpoch.Add(time.Hour), 0, exec.WaitNode))

	th.subMu.Lock()
	require.Len(t, th.subs, 3, "each armed wait holds its own subscription")
	th.subMu.Unlock()

	// the winning arm's release withdraws the whole set for THAT track only.
	th.ReleaseWaits("i-1", "t-1")

	th.subMu.Lock()
	require.Len(t, th.subs, 1, "only the other track's hold survives")
	th.subMu.Unlock()

	_, held := th.timerSvc.nearest()
	require.False(t, held, "the track's timer hold went with it")

	th.ReleaseWaits("i-1", "t-1") // idempotent
	th.ReleaseWaits("i-1", "t-2")

	th.subMu.Lock()
	require.Empty(t, th.subs)
	th.subMu.Unlock()
}

// TestSubHolderCorrelationKeys: the holder stands in for the instance, so it
// contributes the same conversation keys the message waiter filters on.
func TestSubHolderCorrelationKeys(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-keys")
	defer cancel()

	eDef := wakeMessageDef(t, "payment")
	require.NoError(t,
		th.HoldSubscription("i-1", "t-1", eDef, []string{"ORD-1"}, exec.WaitNode, nil))

	th.subMu.Lock()
	h := th.subs[subKey{"i-1", "t-1", eDef.ID()}]
	th.subMu.Unlock()

	require.NotNil(t, h)
	require.Equal(t, []string{"ORD-1"}, h.CorrelationKeys(),
		"the holder subscribes to the instance's conversation")
	require.Equal(t, "i-1", h.instanceID)
}

// TestWakeUnknownInstanceIsLoud: a trigger for an instance with no checkpoint
// reports a failure rather than crashing the holder.
func TestWakeUnknownInstanceIsLoud(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-unknown")
	defer cancel()

	eDef := wakeSignalDef(t, "ghost-sig")
	require.NoError(t, th.HoldSubscription("ghost", "t-1", eDef, nil, exec.WaitNode, nil))

	th.subMu.Lock()
	h := th.subs[subKey{"ghost", "t-1", eDef.ID()}]
	th.subMu.Unlock()

	// drives wakeFromSubscription → wakeInstance → the missing-record path.
	require.NoError(t, h.ProcessEvent(context.Background(), eDef))

	err := th.wakeInstance("ghost", &instance.PendingTrigger{
		TrackID: "t-1", EDef: eDef})
	require.Error(t, err, "a wake with no checkpoint is an error, not a panic")
}

// TestWakeSingleFlightWaitsThenRetries is FIX-037 T-1: with a wake already
// latched, a second trigger must WAIT for it and then retry its own delivery.
//
// This test previously asserted the opposite — that the second trigger is "a
// no-op (it will ride the resident loop)" — which was §1.1's defect written
// down as the contract. The in-flight wake carries its own PendingTrigger and
// cannot deliver this one, so returning nil dropped the event while telling the
// hub and the timer service it had been delivered.
func TestWakeSingleFlightWaitsThenRetries(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-latched")
	defer cancel()

	_, claimed := th.claimWake("i-1")
	require.True(t, claimed)

	returned := make(chan error, 1)

	go func() {
		returned <- th.wakeInstance("i-1", &instance.PendingTrigger{
			TrackID: "t-1", EDef: wakeSignalDef(t, "latched-sig")})
	}()

	// It must still be waiting: dropping the trigger would show up here as an
	// immediate return.
	select {
	case <-returned:
		t.Fatal("the second trigger returned instead of awaiting the in-flight wake")
	case <-time.After(150 * time.Millisecond):
	}

	th.releaseWake("i-1")

	select {
	case err := <-returned:
		// The retry runs; "i-1" has no checkpoint here, so it reports rather
		// than claiming success. Loud is the point — silence is what hid it.
		require.Error(t, err,
			"the retried trigger reports its failure instead of vanishing")

	case <-time.After(3 * time.Second):
		t.Fatal("the waiter was not released")
	}
}

// TestAClaimOfAChangingRecordIsBounded: a record that is changed by others between each
// reading and the claim ends in an error, and the trigger isn't dropped silently.
func TestAClaimOfAChangingRecordIsBounded(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-cas")
	defer cancel()

	repo := th.cfg.Repository()
	require.NoError(t, repo.Save(t.Context(), waitingRecord(t, th, "i-cas")))

	loser := &casLoser{Repository: repo}
	th.cfg.repository = loser

	_, err := th.claimInstance(t.Context(), "i-cas", claimToWake, nil)
	require.ErrorContains(t, err, "it keeps changing")
	require.Equal(t, claimAttempts, loser.saves)
}

// TestAClaimRefusesAForeignGroup: a record of another engine group is refused loudly
// (SRD-078 FR-2), instead of stealing across the partition.
func TestAClaimRefusesAForeignGroup(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-own-wake")
	defer cancel()

	repo := th.cfg.Repository()

	require.NoError(t, repo.RegisterGroup(t.Context(), "other-group"))
	require.NoError(t, repo.Save(t.Context(), repository.InstanceRecord{
		ID: "i-foreign", Status: repository.StatusActive,
		Group: "other-group"}))

	_, err := th.claimInstance(t.Context(), "i-foreign", claimToWake, nil)
	require.ErrorContains(t, err, "other-group")
	require.ErrorContains(t, err, th.group)
	require.Zero(t, refusedFor(err), "it is a failure and not a refusal")
}

// casLoser refuses every save, standing in for a record that others keep changing.
type casLoser struct {
	repository.Repository
	saves int
}

func (c *casLoser) Save(context.Context, repository.InstanceRecord) error {
	c.saves++

	return gerrs.New(
		gerrs.M("CAS conflict"),
		gerrs.C(errorClass, gerrs.ConcurrentUpdate))
}

// waitingRecord registers a process with a timer and returns the record of an instance
// of it that waits there.
func waitingRecord(
	t *testing.T, th *Thresher, id string,
) repository.InstanceRecord {
	t.Helper()

	p := shortTimerProcess(t, id+"-proc")

	reg, err := th.RegisterProcess(p)
	require.NoError(t, err)

	doc := &checkpoint.Document{
		InstanceID: id,
		ProcessID:  p.ID(),
		Version:    reg.Version(),
		Status:     "Active",
		Tracks: []checkpoint.TrackRecord{{
			ID: "t-1", State: "TrackDehydrated", NodeID: p.ID() + "-wait",
			ScopePath: "/" + p.Name(),
		}},
	}

	payload, err := doc.Marshal()
	require.NoError(t, err)

	return repository.InstanceRecord{
		ID: id, Status: repository.StatusActive, Group: th.group,
		Payload: payload,
	}
}

// armedTimer is the trigger of the timer that an instance of waitingRecord waits for.
func armedTimer(t *testing.T, id string) *instance.PendingTrigger {
	t.Helper()

	def := wakeTimerDef(t,
		foundation.WithID(
			events.PinnedDefinitionID(id, id+"-proc-wait", 0)))

	return &instance.PendingTrigger{TrackID: "t-1", EDef: def}
}

// addBrokenTrack puts a track into the record that stands at a node which the process
// doesn't have, so that the claim succeeds and the rebuild fails.
func addBrokenTrack(t *testing.T, rec *repository.InstanceRecord) {
	t.Helper()

	doc, err := checkpoint.Unmarshal(rec.Payload)
	require.NoError(t, err)

	doc.Tracks = append(doc.Tracks, checkpoint.TrackRecord{
		ID: "t-broken", State: "TrackReady",
		NodeID: "a-node-this-version-never-had",
	})

	rec.Payload, err = doc.Marshal()
	require.NoError(t, err)
}

// TestRebuildAndContinueFailures covers the rebuild's loud degradations
// (SRD-071 FR-4): a checkpoint that does not decode, and one pinning a process
// version this engine has not registered. Each reports rather than crashing the
// holder that fired.
func TestRebuildAndContinueFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("a checkpoint that doesn't decode", func(t *testing.T) {
		th, cancel := armedWakeEngine(t, "engine-badpayload")
		defer cancel()

		require.NoError(t, th.cfg.Repository().Save(ctx,
			repository.InstanceRecord{
				ID:      "bad-doc",
				Status:  repository.StatusActive,
				Group:   th.group,
				Payload: []byte("not json"),
			}))

		err := th.rebuildAndContinue("bad-doc", &instance.PendingTrigger{
			TrackID: "t-1", EDef: wakeSignalDef(t, "s")})
		require.Error(t, err)
		require.Contains(t, err.Error(), "doesn't decode")
	})

	t.Run("an unregistered pinned version", func(t *testing.T) {
		th, cancel := armedWakeEngine(t, "engine-noversion")
		defer cancel()

		doc := &checkpoint.Document{
			InstanceID: "ghost-proc",
			ProcessID:  "never-registered",
			Version:    1,
			Status:     "Active",
		}

		payload, err := doc.Marshal()
		require.NoError(t, err)

		require.NoError(t, th.cfg.Repository().Save(ctx,
			repository.InstanceRecord{
				ID:      "ghost-proc",
				Status:  repository.StatusActive,
				Group:   th.group,
				Payload: payload,
			}))

		err = th.rebuildAndContinue("ghost-proc", &instance.PendingTrigger{
			TrackID: "t-1", EDef: wakeSignalDef(t, "s")})
		require.Error(t, err)
		require.Contains(t, err.Error(), "isn't registered")
	})

	t.Run("a record that is gone", func(t *testing.T) {
		th, cancel := armedWakeEngine(t, "engine-vanished")
		defer cancel()

		err := th.rebuildAndContinue("no-such-record",
			&instance.PendingTrigger{
				TrackID: "t-1", EDef: wakeSignalDef(t, "s")})
		require.Equal(t, finishedAlready, refusedFor(err))
	})
}

// TestReportWakeFailureIsObservable: a failed wake surfaces as an operator
// fact, never a silent drop.
func TestReportWakeFailureIsObservable(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-report")
	defer cancel()

	sink := &wakeFactSink{}
	sub := th.Observe(sink)

	defer sub.Cancel()

	// the timer-service callback funnels a failing wake into the report.
	unregisteredRecord(t, th, "unregistered")
	require.False(t, th.hydrateFromTimer("unregistered",
		&instance.PendingTrigger{TrackID: "t-1", EDef: wakeSignalDef(t, "s")}),
		"and the hold is kept")

	require.Eventually(t, func() bool {
		return sink.sawFailed()
	}, 2*time.Second, 10*time.Millisecond,
		"a failed wake must be operator-visible")
}

// wakeFactSink collects instance-state failure facts.
type wakeFactSink struct {
	mu    sync.Mutex
	facts []observability.Fact
}

func (w *wakeFactSink) OnFact(f observability.Fact) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.facts = append(w.facts, f)
}

func (w *wakeFactSink) sawFailed() bool { return w.sawFailedBy("wake") }

func (w *wakeFactSink) sawFailedBy(reason string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	for _, f := range w.facts {
		if f.Kind == observability.KindInstanceState &&
			f.Phase == observability.PhaseFailed &&
			f.Details["reason"] == reason {
			return true
		}
	}

	return false
}

// TestWakeResidentInstance covers wakeInstance's RESIDENT fork (SRD-071 FR-3):
// an instance that still holds its loop takes delivery into it rather than
// being rebuilt — the holder reaches the live loop exactly as an in-hub waiter
// would. A trigger whose wait has already moved on is benignly dropped there.
func TestWakeResidentInstance(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	th, cancel := armedWakeEngine(t, "engine-resident")
	defer cancel()

	// a SHORT timer stays resident (sub-threshold — never dehydrates).
	p := shortTimerProcess(t, "wake-resident")

	_, err := th.RegisterProcess(p)
	require.NoError(t, err)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		inst, err := th.instanceByID(h.ID())

		return err == nil && inst.State() == instance.Active
	}, 2*time.Second, 5*time.Millisecond, "the instance must be running")

	// the resident branch: delivered into the live loop, never a rebuild.
	require.NoError(t, th.wakeInstance(h.ID(), &instance.PendingTrigger{
		TrackID: "a-wait-that-moved-on",
		EDef:    wakeSignalDef(t, "resident-sig"),
	}))
}

// shortTimerProcess builds start → short timer → end: it parks but stays
// resident (the deadline is under the dehydration threshold).
func shortTimerProcess(t *testing.T, key string) *process.Process {
	t.Helper()

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start",
		foundation.WithID(key+"-start"))
	require.NoError(t, err)

	expr, err := goexpr.New(nil,
		data.MustItemDefinition(values.NewVariable(time.Time{})),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(wakeEpoch.Add(time.Minute)), nil
		})
	require.NoError(t, err)

	def, err := events.NewTimerEventDefinition(expr, nil, nil)
	require.NoError(t, err)

	wait, err := events.NewIntermediateCatchEvent("wait", def,
		foundation.WithID(key+"-wait"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, wait, end} {
		require.NoError(t, p.Add(e))
	}

	_, err = flow.Link(start, wait)
	require.NoError(t, err)
	_, err = flow.Link(wait, end)
	require.NoError(t, err)

	return p
}

// TestWakeWithdrawsTheTracksHolds covers SRD-071 FR-3a's withdraw-siblings
// step at the level where it is actually observable — the engine's holder
// registry. A track holding a SET (an Event-Based Gateway's arms: a deadline
// plus a subscription) must have ALL of them withdrawn when its wait is woken,
// keyed to the DEHYDRATED track's id — the continuation fork replacing it is a
// fresh track, so nothing else would ever release them. A leaked hold outlives
// the wait it stood for and wakes an instance that has long moved on.
func TestWakeWithdrawsTheTracksHolds(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-withdraw")
	defer cancel()

	const (
		instID  = "i-ebg"
		trackID = "t-gate"
	)

	// the gateway's armed set: a timer arm and a message arm.
	require.NoError(t, th.HoldTimer(instID, trackID,
		wakeTimerDef(t), wakeEpoch.Add(4*time.Hour), 0, exec.WaitNode))
	require.NoError(t, th.HoldSubscription(instID, trackID,
		wakeMessageDef(t, "cancel"), nil, exec.WaitNode, nil))

	require.Equal(t, 1, len(th.subs), "the message arm is held")

	_, armed := th.timerSvc.nearest()
	require.True(t, armed, "the timer arm is held")

	// waking the track ends its wait — the whole set goes, winners and losers.
	th.ReleaseWaits(instID, trackID)

	th.subMu.Lock()
	require.Empty(t, th.subs,
		"the losing message arm's subscription is withdrawn")
	th.subMu.Unlock()

	_, stillArmed := th.timerSvc.nearest()
	require.False(t, stillArmed,
		"the losing timer arm's deadline is withdrawn")
}

// TestHoldSubscriptionGuards covers the decline paths (SRD-071 FR-3): a nil
// definition and a volatile engine both refuse the hold, so the caller keeps
// the wait resident rather than stranding it.
func TestHoldSubscriptionGuards(t *testing.T) {
	t.Run("a nil definition", func(t *testing.T) {
		th, cancel := armedWakeEngine(t, "engine-nildef")
		defer cancel()

		require.Error(t, th.HoldSubscription("i-1", "t-1", nil, nil, exec.WaitNode, nil))
	})

	t.Run("a volatile engine holds nothing", func(t *testing.T) {
		th, err := New("engine-volatile",
			WithoutBanner(), WithoutStartupConfig())
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		require.NoError(t, th.Run(ctx))

		err = th.HoldSubscription("i-1", "t-1",
			wakeSignalDef(t, "vol-sig"), nil, exec.WaitNode, nil)
		require.Error(t, err, "no checkpoint to wake from — decline")
		require.Contains(t, err.Error(), "no checkpoints")
	})

	t.Run("an unregisterable hold releases quietly", func(t *testing.T) {
		th, cancel := armedWakeEngine(t, "engine-unreg")
		defer cancel()

		require.NoError(t, th.HoldSubscription("i-1", "t-1",
			wakeSignalDef(t, "unreg-sig"), nil, exec.WaitNode, nil))

		// tearing the hub down first makes the withdraw fail — ReleaseWaits
		// must absorb it (the hold is gone from the registry regardless).
		require.NoError(t, th.Shutdown(context.Background()))

		th.ReleaseWaits("i-1", "t-1")

		th.subMu.Lock()
		require.Empty(t, th.subs)
		th.subMu.Unlock()
	})
}

// TestWakeFromSubscriptionDropsAForeignConversation covers the benign-drop
// branch (ADR-016): a wake refused because the trigger belongs to another
// conversation is logged and dropped, NOT reported as an engine failure.
func TestWakeFromSubscriptionDropsAForeignConversation(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-drop")
	defer cancel()

	sink := &wakeFactSink{}
	sub := th.Observe(sink)

	defer sub.Cancel()

	h := &subHolder{instanceID: "i-drop", trackID: "t-1", th: th}
	pending := &instance.PendingTrigger{TrackID: "t-1"}

	// a correlation-classed failure must not surface as a wake failure.
	th.reportDropOrFailure(h, pending, wakeSignalDef(t, "drop-sig"), 0,
		gerrs.New(
			gerrs.M("the trigger belongs to another conversation"),
			gerrs.C(correlationDropClass)))

	require.Never(t, sink.sawFailed, 200*time.Millisecond, 20*time.Millisecond,
		"a foreign conversation is a benign drop, not a failure")

	// anything else still reports.
	th.reportDropOrFailure(h, pending, wakeSignalDef(t, "drop-sig"), 0,
		wakeErr("something broke", nil))

	require.Eventually(t, sink.sawFailed, 2*time.Second, 10*time.Millisecond,
		"a real wake failure stays loud")
}

// FIX-048 T-21: a wake or a recovery that the stop interrupts is no failure of the
// instance.
func TestAStopIsNoFailedWake(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-stop")
	defer cancel()

	sink := &wakeFactSink{}
	sub := th.Observe(sink)

	defer sub.Cancel()

	// only the context has ended, so the observer still hears everything
	running := th.engine.Load()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	th.engine.Store(&engineCtx{ctx: ctx, cancel: stop})

	th.reportWakeFailure("i-stop", wakeErr("interrupted", nil))
	th.reportRecoveryFailure("i-stop", wakeErr("interrupted", nil))
	require.Never(t, func() bool {
		return sink.sawFailedBy("wake") || sink.sawFailedBy("recovery")
	}, 100*time.Millisecond, 5*time.Millisecond)

	th.engine.Store(running)
	th.reportRecoveryFailure("i-stop", wakeErr("broken", nil))
	require.Eventually(t, func() bool { return sink.sawFailedBy("recovery") },
		2*time.Second, 5*time.Millisecond)
}

// TestHoldTaskGuards covers the human-task hold (SRD-071 FR-8): a volatile
// engine declines it (no checkpoint to wake from), an armed one records which
// TRACK the task parks so an action can wake that instance, and ReleaseWaits
// clears it with the rest of the track's holds.
func TestHoldTaskGuards(t *testing.T) {
	t.Run("a volatile engine holds nothing", func(t *testing.T) {
		th, err := New("engine-voltask",
			WithoutBanner(), WithoutStartupConfig())
		require.NoError(t, err)

		err = th.HoldTask("i-1", "t-1", "task-1")
		require.Error(t, err)
		require.Contains(t, err.Error(), "no checkpoints")
	})

	// An armed engine ACCEPTS the hold and registers nothing for it: a task
	// wakes its instance through the distributor's own routing, so the hold is
	// the answer "yes, this wait is wakeable", not a record (SRD-071 FR-3b).
	t.Run("an armed engine accepts the hold", func(t *testing.T) {
		th, cancel := armedWakeEngine(t, "engine-task")
		defer cancel()

		require.NoError(t, th.HoldTask("i-1", "t-1", "task-1"))
	})
}

// TestRetryAfterHydration classifies the replay signal: only the engine's own
// "I am releasing" refusal asks for a replay — a real action failure does not.
func TestRetryAfterHydration(t *testing.T) {
	require.False(t, retryAfterHydration(nil))
	require.False(t, retryAfterHydration(wakeErr("something broke", nil)))

	require.True(t, retryAfterHydration(gerrs.New(
		gerrs.M("releasing"),
		gerrs.C(errorClass, instance.TaskRetryClass))))
}

// TestSettledForIsPerInstanceID: the terminal signal is owned per instance ID
// and handed to every rebuild, which is what lets a WaitCompletion survive a
// dehydration cycle (SRD-071).
func TestSettledForIsPerInstanceID(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-settled")
	defer cancel()

	first := th.settledFor("i-1")
	require.NotNil(t, first)
	require.Equal(t, first, th.settledFor("i-1"),
		"a rebuild must inherit the SAME signal, not a fresh one")

	require.NotEqual(t, first, th.settledFor("i-2"),
		"different instances settle independently")
}

// TestWakeOutcomeLabels: the residency fact reports what the wake led to.
func TestWakeOutcomeLabels(t *testing.T) {
	require.Equal(t, "TaskAction", wakeTriggerLabel(nil))
	require.Equal(t, "all", wokenTrackID(nil))
	require.Equal(t, "t-1", wokenTrackID(&instance.PendingTrigger{
		TrackID: "t-1"}))
}

// TestHydrateForTaskWaitsForAnInFlightWake is FIX-037 T-2: a task action that
// loses the wake latch must WAIT for the in-flight rebuild rather than return.
//
// It previously asserted that returning immediately was correct ("deferred to,
// not duplicated"). It was not: residentForTask's contract says the instance it
// hands back "was built already pinned", and this path neither rebuilt nor
// pinned — so onTaskInstance unpinned a pin the call never took (§1.2).
func TestHydrateForTaskWaitsForAnInFlightWake(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-taskwake")
	defer cancel()

	_, claimed := th.claimWake("i-1")
	require.True(t, claimed)

	returned := make(chan error, 1)

	go func() { returned <- th.hydrateForTask(t.Context(), "i-1") }()

	select {
	case <-returned:
		t.Fatal("the task action returned without rebuilding or pinning")
	case <-time.After(150 * time.Millisecond):
	}

	th.releaseWake("i-1")

	select {
	case <-returned: // it proceeds; the outcome depends on the absent record
	case <-time.After(3 * time.Second):
		t.Fatal("the task action was not released")
	}
}

// TestRebuildRefusesABrokenRecord: a checkpoint whose recorded node is not in
// the pinned process version fails the REBUILD loudly (the wake reports rather
// than resurrecting an instance onto a node that no longer exists).
func TestRebuildRefusesABrokenRecord(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-brokennode")
	defer cancel()

	rec := waitingRecord(t, th, "broken-node")
	addBrokenTrack(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))

	err := th.rebuildAndContinue("broken-node", armedTimer(t, "broken-node"))
	require.ErrorContains(t, err, "doesn't rebuild")
	require.False(t, th.hasInstance("broken-node"))

	stored, _, err := th.cfg.Repository().Load(t.Context(), "broken-node")
	require.NoError(t, err)
	require.Empty(t, stored.Lease.Owner, "the claim is given back")
	require.EqualValues(t, 1, stored.Lease.Incarnation)
}

// ownerAtSubscribe notes who has had the instance at each subscription.
type ownerAtSubscribe struct {
	*membroker.Broker

	owner  func() string
	owners []string
}

func (b *ownerAtSubscribe) SubscribeWait(
	ctx context.Context, waitID, name string, keys ...string,
) (messaging.Subscription, error) {
	b.owners = append(b.owners, b.owner())

	return b.Broker.SubscribeWait(ctx, waitID, name, keys...)
}

// FIX-080 T-13: the instance can't be rebuilt. The engine subscribes for it again, and only
// then gives it back: another engine that takes it after that has the last subscription.
func TestAFailedRebuildSubscribesBeforeItGivesBack(t *testing.T) {
	broker := &ownerAtSubscribe{Broker: membroker.New(),
		owner: func() string { return "" }}

	th, err := New("engine-back", WithoutBanner(), WithoutStartupConfig(),
		WithRepository(memrepo.New()), WithMessageBroker(broker),
		WithClock(clocktest.New(wakeEpoch)))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, th.Run(ctx))

	rec := waitingRecord(t, th, "back")
	addBrokenTrack(t, &rec)
	require.NoError(t, th.cfg.Repository().Save(ctx, rec))
	require.NoError(t, th.HoldSubscription("back", "t-9", wakeMessageDef(t, "m"), nil,
		exec.WaitNode, nil))

	broker.owner = func() string { return leaseOf(t, th, "back").Owner }
	require.ErrorContains(t, th.rebuildAndContinue("back", armedTimer(t, "back")),
		"doesn't rebuild")

	require.Equal(t, []string{"", "engine-back"}, broker.owners)
	require.Empty(t, leaseOf(t, th, "back").Owner)
	require.Equal(t, 1, HeldSubscriptions(th))
}

// TestWakeOutcomeReadsTerminalStates: the residency fact distinguishes a wake
// that CONTINUED the flow from one that finished the instance (SRD-071 FR-10).
func TestWakeOutcomeReadsTerminalStates(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	th, cancel := armedWakeEngine(t, "engine-outcome")
	defer cancel()

	p := shortTimerProcess(t, "wake-outcome")

	_, err := th.RegisterProcess(p)
	require.NoError(t, err)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	inst, err := th.instanceByID(h.ID())
	require.NoError(t, err)

	// still running — the wake would report a continuation.
	require.Equal(t, "continued", wakeOutcome(inst))

	// once it settles, the outcome names the terminal state rather than
	// claiming the flow carried on. Which terminal it is depends on whether
	// the cancel or the flow won — both are "not continued", which is the
	// distinction the fact exists to draw.
	inst.Cancel()

	select {
	case <-inst.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the instance did not settle")
	}

	require.Eventually(t, func() bool {
		return wakeOutcome(inst) != "continued"
	}, 3*time.Second, 10*time.Millisecond,
		"a settled instance must not be reported as continuing")
}

// retryActor is a minimal hi.Actor for the task-action traces.
type retryActor struct{ id string }

func (a retryActor) UserID() string   { return a.id }
func (a retryActor) Groups() []string { return nil }

// TestTaskActionRetryExhausts covers the hydrate-and-replay loop (SRD-071
// FR-8): when an action keeps being refused because the instance has no live
// loop, the engine retries a bounded number of times and then reports — it
// neither spins forever nor returns success for work that never happened.
func TestTaskActionRetryExhausts(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	th, cancel := armedWakeEngine(t, "engine-retry")
	defer cancel()

	p := shortTimerProcess(t, "retry-proc")

	_, err := th.RegisterProcess(p)
	require.NoError(t, err)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	inst, err := th.instanceByID(h.ID())
	require.NoError(t, err)

	// drive it terminal: its loop is gone, so every task action it is asked to
	// service is refused with the retry class.
	inst.Cancel()

	select {
	case <-inst.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the instance did not stop")
	}

	// point a task at that finished instance — the shape a task action hits
	// when the instance it belongs to has no loop left to run against.
	th.registerTask(interactor.TaskInfo{
		TaskRef: interactor.TaskRef{TaskID: "ghost-task", InstanceID: h.ID()},
	})

	_, err = th.Take(context.Background(), "ghost-task",
		retryActor{id: "operator"})
	require.Error(t, err,
		"a task action that can never be serviced must report, not hang")
}

// TestTwoTimerHoldsCoexist covers the widened hold key (SRD-071 M10): a track
// can own more than one deadline — an Event-Based Gateway racing two timers
// arms one per arm, and a wait guarded by a timer boundary holds its own
// alongside the boundary's.
//
// Keyed by track alone, as it was through M3–M9, the second hold silently
// REPLACED the first. When the lost one was the earlier deadline, the wait
// fired late with nothing in the logs to say why.
func TestTwoTimerHoldsCoexist(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-two-timers")
	defer cancel()

	early, late := wakeTimerDef(t), wakeTimerDef(t)

	require.NoError(t, th.HoldTimer("i-1", "t-1", early,
		wakeEpoch.Add(time.Minute), 0, exec.WaitNode))
	require.NoError(t, th.HoldTimer("i-1", "t-1", late,
		wakeEpoch.Add(time.Hour), 0, exec.WaitNode))

	th.timerSvc.mu.Lock()
	held := len(th.timerSvc.holds)
	th.timerSvc.mu.Unlock()

	require.Equal(t, 2, held,
		"both of the track's deadlines are held, not one overwriting the other")

	// the EARLIER deadline is the one the service schedules against.
	got, ok := th.timerSvc.nearest()
	require.True(t, ok)
	require.True(t, wakeEpoch.Add(time.Minute).Equal(got),
		"the nearest deadline must be the earlier of the two")

	// releasing the track withdraws EVERY deadline it owns — the all-or-
	// nothing withdrawal ReleaseWaits performs for its subscriptions too.
	th.ReleaseWaits("i-1", "t-1")

	th.timerSvc.mu.Lock()
	remaining := len(th.timerSvc.holds)
	th.timerSvc.mu.Unlock()

	require.Zero(t, remaining, "a released track leaves no deadline behind")
}

// armHookHub wraps the engine's hub so a test can drive something INTO the
// middle of an arm — the only way to pin an interleaving deterministically
// rather than hoping a goroutine race reproduces.
type armHookHub struct {
	eventproc.EventHub

	mu         sync.Mutex
	onRegister func()
	withdrawn  map[string]int // eDefID → successful withdrawals
	armedIDs   []string       // starter ids of the successful arms, in order
	registered int            // total successful arms
	armErr     error          // when set, the next armFails persistent arms fail
	armFails   int            // how many arms still fail (negative = all)
	dropErr    error          // when set, the next withdrawal fails
}

// hookOnce installs a one-shot callback run at the start of the next arm.
func (h *armHookHub) hookOnce(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.onRegister = fn
}

func (h *armHookHub) takeHook() func() {
	h.mu.Lock()
	defer h.mu.Unlock()

	fn := h.onRegister
	h.onRegister = nil

	return fn
}

func (h *armHookHub) RegisterEvent(
	ep eventproc.EventProcessor, eDef flow.EventDefinition,
) error {
	if fn := h.takeHook(); fn != nil {
		fn()
	}

	return h.EventHub.RegisterEvent(ep, eDef)
}

// armedStarters returns the starter ids armed so far, in order.
func (h *armHookHub) armedStarters() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]string{}, h.armedIDs...)
}

// failArms makes the next n starter arms fail, so a test can break the hub
// under a RUNNING engine without racing the eventHub field. n < 0 fails every
// later arm; n == 0 clears the fault.
func (h *armHookHub) failArms(err error, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.armErr = err
	h.armFails = n
}

// RegisterPersistentEvent counts the arms of the instance-STARTER path, which
// is the one T-8 watches: a starter subscription is persistent by nature.
func (h *armHookHub) RegisterPersistentEvent(
	ep eventproc.EventProcessor, eDef flow.EventDefinition,
) error {
	h.mu.Lock()
	armErr := h.armErr

	if armErr != nil && h.armFails != 0 {
		if h.armFails > 0 {
			h.armFails--
		}

		h.mu.Unlock()

		return armErr
	}

	h.mu.Unlock()

	err := h.EventHub.RegisterPersistentEvent(ep, eDef)
	if err == nil {
		h.mu.Lock()
		h.registered++
		// WHICH starter was armed, not just how many: a rollback that re-armed
		// the failed version's starters instead of the previous version's
		// raises the count exactly as the correct one does.
		h.armedIDs = append(h.armedIDs, ep.ID())
		h.mu.Unlock()
	}

	return err
}

func (h *armHookHub) arms() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.registered
}

func (h *armHookHub) UnregisterEvent(
	ep eventproc.EventProcessor, eDefID string,
) error {
	h.mu.Lock()
	err := h.dropErr
	h.dropErr = nil
	h.mu.Unlock()

	if err != nil {
		return err
	}

	err = h.EventHub.UnregisterEvent(ep, eDefID)
	if err == nil {
		h.mu.Lock()
		h.withdrawn[eDefID]++
		h.mu.Unlock()
	}

	return err
}

func (h *armHookHub) withdrawals(eDefID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.withdrawn[eDefID]
}

// hookedWakeEngine is armedWakeEngine with the hub wrapped BEFORE the engine
// starts — the field is read by the running engine, so it may not be swapped
// under it.
func hookedWakeEngine(
	t *testing.T, name string,
) (*Thresher, *armHookHub, context.CancelFunc) {
	t.Helper()

	th, err := New(name,
		WithoutBanner(), WithoutStartupConfig(),
		WithRepository(memrepo.New()),
		WithClock(clocktest.New(wakeEpoch)))
	require.NoError(t, err)

	hub := &armHookHub{EventHub: th.eventHub, withdrawn: map[string]int{}}
	th.eventHub = hub

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, th.Run(ctx))

	return th, hub, cancel
}

// TestReleaseWaitsDuringArmWithdrawsTheHold is FIX-036 T-4: a ReleaseWaits
// landing in the MIDDLE of HoldSubscription must still leave the hub clean.
//
// The arm is two steps — record in t.subs, register on the hub — and a release
// can land between them from either side. Arm-then-record loses the release
// (it scans an empty map, withdraws nothing, and the record appears after it).
// Record-then-arm alone lets the release find the record but unregister a
// holder the hub does not know yet. Both end with a live subscription no track
// waits on. Only recording first AND confirming after the arm closes it.
func TestReleaseWaitsDuringArmWithdrawsTheHold(t *testing.T) {
	th, hub, cancel := hookedWakeEngine(t, "engine-arm-race")
	defer cancel()

	sig := wakeSignalDef(t, "sig-mid-arm")

	// the release fires while the registration is in flight.
	hub.hookOnce(func() { th.ReleaseWaits("i-1", "t-1") })

	require.NoError(t, th.HoldSubscription("i-1", "t-1", sig, nil, exec.WaitNode, nil),
		"the release is authoritative — a withdrawn hold is not a failed one")

	th.subMu.Lock()
	require.Empty(t, th.subs, "the released track holds nothing")
	th.subMu.Unlock()

	require.Equal(t, 1, hub.withdrawals(sig.ID()),
		"the holder must actually leave the hub, not just the map")
}

// TestHoldSubscriptionRollsBackOnArmFailure pins the rollback half: if the hub
// refuses the registration, nothing stays recorded — the record exists only to
// make an ARMED hold releasable.
func TestHoldSubscriptionRollsBackOnArmFailure(t *testing.T) {
	th, err := New("engine-hold-rollback", WithoutBanner(),
		WithoutStartupConfig(), WithRepository(memrepo.New()))
	require.NoError(t, err)

	// The engine is never Run, so RegisterEvent refuses: the hub is not
	// started and the arm cannot succeed.
	err = th.HoldSubscription("i-1", "t-1", wakeSignalDef(t, "sig-x"), nil,
		exec.WaitNode, nil)
	require.Error(t, err)

	th.subMu.Lock()
	defer th.subMu.Unlock()

	require.Empty(t, th.subs, "a hold that never armed must not stay recorded")
}

// TestStartersWiredExactlyOnce is FIX-036 T-8: a process registered while the
// engine is running must reach the hub ONCE, no matter which of the two wiring
// paths gets to it.
//
// RegisterProcess wires under the per-key lock when it sees a started engine;
// Run's sweep wires the latest version of every key without that lock. Run
// publishes Started BEFORE it sweeps, so a registration landing between the two
// is visible to both, and both used to wire it — leaving two live subscriptions
// on one event definition, so a single message spawned two instances.
//
// The interleaving is driven directly rather than raced: calling the sweep
// after a live RegisterProcess is exactly the state that race produces, and the
// sweep is idempotent by construction now.
func TestStartersWiredExactlyOnce(t *testing.T) {
	th, hub, cancel := hookedWakeEngine(t, "engine-wire-once")
	defer cancel()

	before := hub.arms()

	_, err := th.RegisterProcess(msgStartProcess(t, "p-wire", "order placed"))
	require.NoError(t, err)

	wired := hub.arms() - before
	require.Equal(t, 1, wired, "a live registration wires its starter itself")

	require.NoError(t, th.wireLatest(),
		"the sweep must succeed, having nothing left to do")
	require.Equal(t, before+wired, hub.arms(),
		"the sweep must not wire what RegisterProcess already wired")
}

// TestFailedSweepReleasesItsClaims pins the other half of the claim: a sweep
// that cannot wire must hand every claim back. Run rolls the whole start back
// on that failure, so a claim kept across it would make the RETRY find every
// version already marked wired — an engine that starts cleanly with no
// auto-start at all, which is worse than the double-wiring being prevented.
func TestFailedSweepReleasesItsClaims(t *testing.T) {
	th, err := New("engine-sweep-rollback", WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)

	th.registrations["k"] = []*ProcessRegistration{
		{key: "k", id: "r1", version: 1, starters: []*instanceStarter{
			mkStarter(t, "x"),
		}},
	}
	th.eventHub = regFailHub{regErr: errors.New("subscribe boom")}
	th.state.Store(uint32(Started))

	require.Error(t, th.wireLatest())

	th.m.Lock()
	require.False(t, th.registrations["k"][0].wired,
		"a sweep that wired nothing must claim nothing")
	th.m.Unlock()
}

// TestReleaseWaitsDuringHoldTimerRefusesTheArm is FIX-037 T-5: HoldTimer used
// to register its deadline blind, so a ReleaseWaits that ran between the
// method's entry and its hold scanned the service, found nothing to withdraw,
// and was then overtaken by a hold that armed the very wait it had canceled —
// a zombie deadline that later wakes the instance for a track that is gone.
//
// This is the timer counterpart of the subscription window FIX-036 §1.4 closed.
// The interleaving is driven directly rather than raced: the arm is announced,
// the release runs, and only then does the hold land.
func TestReleaseWaitsDuringHoldTimerRefusesTheArm(t *testing.T) {
	ts := newTimerService(clocktest.New(wakeEpoch), time.Second,
		func(string, *instance.PendingTrigger) bool { return true })

	h := timerHold{
		instanceID: "i-1",
		trackID:    "t-1",
		deadline:   wakeEpoch.Add(time.Hour),
	}

	// the ordinary path: an uncontended arm is accepted.
	require.True(t, ts.hold(h, ts.beginArm("i-1", "t-1", exec.WaitNode)),
		"an arm nothing released must be accepted")

	ts.mu.Lock()
	require.Len(t, ts.holds, 1)
	ts.mu.Unlock()

	ts.release("i-1", "t-1")

	// the raced path: the arm is announced, THEN the release runs, THEN the
	// hold lands. It must be refused and leave nothing behind.
	token := ts.beginArm("i-1", "t-1", exec.WaitNode)
	ts.release("i-1", "t-1")

	require.False(t, ts.hold(h, token),
		"an arm whose wait was released mid-flight must be refused")

	ts.mu.Lock()
	defer ts.mu.Unlock()

	require.Empty(t, ts.holds, "a refused arm registers no deadline")
	require.Empty(t, ts.arming, "a refused arm leaves no in-flight marker")
}

// TestIncidentOpTakesTheWakeLatch is FIX-037 T-3: wakeForIncidentOp used to
// call rebuildAndContinue directly — the only rebuild path that never claimed.
//
// The repository CAS does not compensate: an engine may claim what it holds
// rather than failing (wake.go), so two concurrent rebuilds both succeed at
// successive incarnations. The in-process latch is the only thing preventing
// two live loops over one instance, so an operator's RetryIncident racing a
// timer wake started a second execution loop over the same state (§1.3).
func TestIncidentOpTakesTheWakeLatch(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-incident-latch")
	defer cancel()

	proc := noneStartProcess(t, "p-incident-latch")
	_, err := th.RegisterProcess(proc)
	require.NoError(t, err)

	h, err := th.StartLatest(proc.ID())
	require.NoError(t, err)

	_, claimed := th.claimWake(h.ID())
	require.True(t, claimed, "a wake is in flight for this instance")

	returned := make(chan error, 1)

	ctx, opCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer opCancel()

	go func() {
		returned <- th.wakeForIncidentOp(ctx, h, instance.IncidentRetry, "inc-1")
	}()

	// It must wait for the in-flight wake rather than rebuilding beside it.
	select {
	case <-returned:
		t.Fatal("the incident op rebuilt without taking the wake latch")
	case <-time.After(150 * time.Millisecond):
	}

	th.releaseWake(h.ID())

	select {
	case <-returned: // proceeds; the outcome depends on the instance state
	case <-time.After(3 * time.Second):
		t.Fatal("the incident op was not released")
	}
}

// TestHydrateForTaskPinsAfterWaiting is the half of T-2 that matters: a task
// action that lost the latch must come back holding a pin. residentForTask
// hands the instance to onTaskInstance, which unpins unconditionally, so a path
// that returns without pinning underflows the counter (FIX-037 §1.2).
func TestHydrateForTaskPinsAfterWaiting(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-task-pin")
	defer cancel()

	proc := noneStartProcess(t, "p-task-pin")
	_, err := th.RegisterProcess(proc)
	require.NoError(t, err)

	h, err := th.StartLatest(proc.ID())
	require.NoError(t, err)

	inst, err := th.instanceByID(h.ID())
	require.NoError(t, err)

	before := inst.ResidentPins()

	_, claimed := th.claimWake(h.ID())
	require.True(t, claimed)

	returned := make(chan error, 1)

	go func() { returned <- th.hydrateForTask(t.Context(), h.ID()) }()

	select {
	case <-returned:
		t.Fatal("returned without waiting for the in-flight wake")
	case <-time.After(150 * time.Millisecond):
	}

	th.releaseWake(h.ID())

	select {
	case err := <-returned:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("the task action was not released")
	}

	require.Equal(t, before+1, inst.ResidentPins(),
		"the waiter must take its OWN pin — the caller unpins unconditionally")
}

// TestAwaitWakeStopsWithTheEngine covers awaitWake's two refusals: before Run
// there is no engine lifetime to wait within, and a shutdown mid-wait releases
// the waiter rather than stranding it on a latch nobody will clear.
func TestAwaitWakeStopsWithTheEngine(t *testing.T) {
	t.Run("before Run", func(t *testing.T) {
		th, err := New("await-unrun", WithoutBanner(), WithoutStartupConfig())
		require.NoError(t, err)

		require.False(t, th.awaitWake(t.Context(), make(chan struct{})),
			"a wait with no engine lifetime is refused, not blocked forever")
	})

	t.Run("engine stops while waiting", func(t *testing.T) {
		th, cancel := armedWakeEngine(t, "await-stopped")

		done := make(chan struct{}) // never closed: only the engine releases it
		got := make(chan bool, 1)

		go func() { got <- th.awaitWake(t.Context(), done) }()

		time.Sleep(50 * time.Millisecond)
		cancel()

		select {
		case ok := <-got:
			require.False(t, ok, "a stopped engine releases the waiter as failed")
		case <-time.After(3 * time.Second):
			t.Fatal("awaitWake did not observe the engine stopping")
		}
	})
}

// TestWakeInstanceReportsWhenTheEngineStops pins the loud path: a trigger whose
// wait is broken by shutdown reports instead of returning nil. Silence on this
// path is what made the dropped-trigger defect invisible.
func TestWakeInstanceReportsWhenTheEngineStops(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-wake-stop")

	_, claimed := th.claimWake("i-stop")
	require.True(t, claimed)

	returned := make(chan error, 1)

	go func() {
		returned <- th.wakeInstance("i-stop", &instance.PendingTrigger{
			TrackID: "t-1", EDef: wakeSignalDef(t, "stop-sig")})
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-returned:
		require.Error(t, err, "a trigger stranded by shutdown is reported")
	case <-time.After(3 * time.Second):
		t.Fatal("the waiter was not released by the shutdown")
	}
}

// TestWakeDeliveryAttemptsAreBounded pins the loud exhaustion path directly:
// an instance that keeps being rebuilt by concurrent wakes must eventually
// REPORT that the trigger could not be delivered, never return nil. Driving the
// counter directly is deterministic where racing three successive latch losses
// is not.
func TestWakeDeliveryAttemptsAreBounded(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-exhaust")
	defer cancel()

	_, claimed := th.claimWake("i-x")
	require.True(t, claimed)

	// Release from ANOTHER goroutine: the call below WAITS for this latch, so
	// releasing it in a defer would deadlock the test against its own subject.
	go func() {
		time.Sleep(50 * time.Millisecond)
		th.releaseWake("i-x")
	}()

	err := th.wakeInstanceAttempt("i-x", &instance.PendingTrigger{
		TrackID: "t-1", EDef: wakeSignalDef(t, "exhaust-sig")},
		wakeDeliverAttempts-1)

	require.ErrorContains(t, err, "could not be delivered",
		"the last attempt reports rather than dropping the trigger")
}

// TestTaskHydrationReportsWhenTheEngineStops and its incident sibling cover the
// shutdown escape on the other two latch callers: a waiter must be released
// when the engine goes away, and must say so rather than proceeding as if the
// rebuild had happened.
func TestTaskHydrationReportsWhenTheEngineStops(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-task-stop")

	_, claimed := th.claimWake("i-ts")
	require.True(t, claimed)

	returned := make(chan error, 1)

	go func() { returned <- th.hydrateForTask(t.Context(), "i-ts") }()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-returned:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("the task waiter was not released by the shutdown")
	}
}

func TestIncidentOpReportsWhenTheEngineStops(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-inc-stop")

	proc := noneStartProcess(t, "p-inc-stop")
	_, err := th.RegisterProcess(proc)
	require.NoError(t, err)

	h, err := th.StartLatest(proc.ID())
	require.NoError(t, err)

	_, claimed := th.claimWake(h.ID())
	require.True(t, claimed)

	returned := make(chan error, 1)

	go func() {
		returned <- th.wakeForIncidentOp(context.Background(), h,
			instance.IncidentRetry, "inc-stop")
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-returned:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("the incident waiter was not released by the shutdown")
	}
}

// TestReportRefusedArm covers the refusal report itself. The branch that calls
// it needs a release to land inside HoldTimer's own arm — a window no test can
// schedule deterministically — so the reporting is pinned here and the
// interleaving it belongs to is pinned by T-5 at the service.
func TestReportRefusedArm(t *testing.T) {
	th, err := New("refused-arm", WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)

	require.NotPanics(t, func() { th.reportRefusedArm("i-1", "t-1") },
		"a refused arm is a Debug fact, never a failure")
}

// TestFailedRegisterRestoresThePreviousStarters is FIX-038 T-5. RegisterProcess
// withdraws the previous version's starters to make way for the new ones. When
// the second call failed it returned with NEITHER on the hub — nothing
// auto-started — and left the failed version sitting as `latest`, so every
// later RegisterProcess for that key tried to unregister starters that were
// never registered, got ObjectNotFound, and failed too. The key was dead.
//
// The retry is the assertion that matters: a failed registration must leave the
// key exactly as it was, not merely fail politely.
func TestFailedRegisterRestoresThePreviousStarters(t *testing.T) {
	th, hub, cancel := hookedWakeEngine(t, "engine-register-rollback")
	defer cancel()

	proc := msgStartProcess(t, "p-rollback", "order placed")

	v1, err := th.RegisterProcess(proc)
	require.NoError(t, err)

	armsAfterV1 := hub.arms()
	require.Positive(t, armsAfterV1, "v1's starter is on the hub")
	require.Len(t, hub.armedStarters(), armsAfterV1)

	// v2's arm fails: the supersede has already withdrawn v1's starters.
	hub.failArms(errors.New("hub refuses"), 1) // only v2's own arm

	_, err = th.RegisterProcess(proc)
	require.Error(t, err, "the failing registration is reported")

	// the failed version must be gone, leaving v1 as latest again
	th.m.Lock()
	regs := th.registrations[proc.ID()]
	th.m.Unlock()

	require.Len(t, regs, 1, "the failed version is removed from the registry")
	require.Equal(t, v1.Version(), regs[0].Version(), "v1 is latest again")

	// and V1'S starters are back on the hub — the identity matters, not the
	// count: re-arming the FAILED version's starters would raise the count
	// just the same, and leave the key serving a version that never landed.
	armed := hub.armedStarters()
	require.Greater(t, len(armed), armsAfterV1,
		"the rollback arms something")
	require.Equal(t, armed[:armsAfterV1], armed[len(armed)-armsAfterV1:],
		"the restored arms are the SAME starters v1 armed, not the failed"+
			" version's")

	// the key is not bricked: with the hub healthy again, a retry succeeds
	hub.failArms(nil, 0)

	v2, err := th.RegisterProcess(proc)
	require.NoError(t, err,
		"a retry after a failed registration must behave like a first attempt")
	require.Greater(t, v2.Version(), v1.Version())
}

// TestFirstRegistrationFailureLeavesNoTrace is the other half of T-5: when the
// FAILING registration is a key's first, there is no previous version to
// restore. The rollback must still undo its own bookkeeping and return the
// original cause unwrapped — a caller retrying the very first registration of a
// key must find it as untouched as if the call had never happened.
func TestFirstRegistrationFailureLeavesNoTrace(t *testing.T) {
	th, hub, cancel := hookedWakeEngine(t, "engine-first-register-fails")
	defer cancel()

	proc := msgStartProcess(t, "p-first-fails", "order placed")

	hub.failArms(errors.New("hub refuses"), 1)

	_, err := th.RegisterProcess(proc)
	require.Error(t, err, "the failing registration is reported")
	require.ErrorContains(t, err, "hub refuses",
		"with no previous version there is nothing to join to the cause")

	th.m.Lock()
	regs := th.registrations[proc.ID()]
	th.m.Unlock()

	require.Empty(t, regs, "the failed version leaves no registration behind")

	// the key is usable: a retry against a healthy hub is a first attempt
	hub.failArms(nil, 0)

	v1, err := th.RegisterProcess(proc)
	require.NoError(t, err)
	require.NotNil(t, v1)
}

// TestRollbackFailureJoinsTheCause is T-5's worst case: the registration fails
// AND restoring the previous version's starters fails too. The caller must
// learn both — that its registration did not land, and that the key is now
// without auto-start (ADR-022, §2.2). Reporting only one of the two leaves
// an operator repairing the wrong thing.
func TestRollbackFailureJoinsTheCause(t *testing.T) {
	th, hub, cancel := hookedWakeEngine(t, "engine-rollback-fails")
	defer cancel()

	proc := msgStartProcess(t, "p-rollback-fails", "order placed")

	_, err := th.RegisterProcess(proc)
	require.NoError(t, err)

	// two arms fail: v2's own, and the re-arm of v1's starters in the rollback
	hub.failArms(errors.New("hub refuses"), 2)

	_, err = th.RegisterProcess(proc)
	require.Error(t, err)
	require.ErrorContains(t, err, "hub refuses", "the original cause survives")
	require.ErrorContains(t, err, "no auto-start",
		"and the failed rollback is reported beside it")
}

// A live instance is not rebuilt: a wake that finds one under the latch leaves
// it, and a boundary's deadline, which carries no trigger, leaves it too — the
// instance fires the boundary from its own arm.
func TestAWakeLeavesALiveInstance(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-live")
	defer cancel()

	inst := residentInstance(t, th)

	require.False(t, th.awaitParked(inst.ID()))
	require.True(t, th.hydrateFromTimer(inst.ID(), &instance.PendingTrigger{
		TrackID: "t", EDef: wakeSignalDef(t, "s"),
	}))

	live, err := th.instanceByID(inst.ID())
	require.NoError(t, err)
	require.Same(t, inst, live)
}

// A retried activity goes on under a new track, and the holds of its boundaries go
// with it.
func TestMoveWaits(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-move")
	defer cancel()

	timer, sig := wakeTimerDef(t), wakeSignalDef(t, "again")

	require.NoError(t, th.HoldTimer("i-1", "old", timer,
		wakeEpoch.Add(time.Hour), 0, exec.WaitBoundary))
	require.NoError(t, th.HoldSubscription("i-1", "old", sig, nil,
		exec.WaitBoundary, nil))
	require.NoError(t, th.HoldTimer("i-1", "other", timer,
		wakeEpoch.Add(time.Hour), 0, exec.WaitNode))

	th.MoveWaits("i-1", "old", "new")
	th.MoveWaits("i-1", "nobody", "new")

	h := th.subs[subKey{"i-1", "new", sig.ID()}]
	require.NotNil(t, h)
	require.Len(t, th.subs, 1)

	came := wakeSignalDef(t, "again")
	p, _ := th.pendingOf(h, came)
	require.Equal(t, "new", p.TrackID)
	require.True(t, p.Boundary)
	require.Same(t, came, p.EDef)
	require.Same(t, sig, p.Armed, "the definition it was armed with")

	th.timerSvc.mu.Lock()
	require.Contains(t, th.timerSvc.holds, holdKey("i-1", "new", timer.ID()))
	require.Contains(t, th.timerSvc.holds, holdKey("i-1", "other", timer.ID()))
	require.Len(t, th.timerSvc.holds, 2)
	th.timerSvc.mu.Unlock()

	th.ReleaseWaits("i-1", "new")
	require.Empty(t, th.subs)
}

// T-7: a wait that is held again has one subscriber, and other keys replace the old
// ones.
func TestAWaitHeldAgainHasOneSubscriber(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-again")
	defer cancel()

	sig := wakeSignalDef(t, "again")
	key := subKey{"i-1", "t-1", sig.ID()}
	hold := func(keys ...string) *subHolder {
		require.NoError(t, th.HoldSubscription("i-1", "t-1", sig, keys,
			exec.WaitNode, nil))
		require.Len(t, th.subs, 1)

		return th.subs[key]
	}

	first := hold("a", "b")
	require.Same(t, first, hold("b", "a"))

	second := hold("a", "c")
	require.NotSame(t, first, second)
	require.Error(t, th.UnregisterEvent(first, sig.ID()),
		"the replaced one doesn't listen any more")
	require.NoError(t, th.UnregisterEvent(second, sig.ID()))

	// a holder that couldn't replace another leaves it in its place
	third := &subHolder{}
	th.subs[key] = third
	th.dropHold(key, third, second)
	require.Same(t, second, th.subs[key])

	th.dropHold(key, third, nil)
	require.Same(t, second, th.subs[key], "the record isn't of the third any more")
}

// The release after a wake takes the hold that fired, and not one that the instance
// has taken for the same wait since.
func TestAReleaseLeavesTheNewerHold(t *testing.T) {
	ts := newTimerService(clocktest.New(wakeEpoch), DefaultWakeRetryBackoff,
		func(string, *instance.PendingTrigger) bool { return true })
	h := timerHold{instanceID: "i", trackID: "t", deadline: wakeEpoch.Add(time.Hour)}

	require.True(t, ts.hold(h, ts.beginArm("i", "t", exec.WaitNode)))
	ts.releaseOne("i", "t", "")

	_, ok := ts.nearest()
	require.True(t, ok)

	h.firing = true
	require.True(t, ts.hold(h, ts.beginArm("i", "t", exec.WaitNode)))
	ts.releaseOne("i", "t", "")

	_, ok = ts.nearest()
	require.False(t, ok)
}
