package thresher_test

// FIX-045 §3.3.3–§3.3.5 — who may bring an instance back is decided by its record.

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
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

// readStore counts the readings of records, so that a test knows when an engine has
// looked at one.
type readStore struct {
	repository.Repository
	reads atomic.Int32
	// lists counts the listings that have been answered.
	lists atomic.Int32
	// broken makes every reading fail.
	broken atomic.Bool
	// onRead runs once after the next reading.
	onRead atomic.Pointer[func()]
}

func (s *readStore) Load(
	ctx context.Context, id string,
) (repository.InstanceRecord, bool, error) {
	defer s.reads.Add(1)

	if s.broken.Load() {
		return repository.InstanceRecord{}, false, errStoreDown
	}

	rec, found, err := s.Repository.Load(ctx, id)

	if f := s.onRead.Swap(nil); f != nil {
		(*f)()
	}

	return rec, found, err
}

func (s *readStore) ListInFlight(
	ctx context.Context, group string, now time.Time,
) ([]string, error) {
	defer s.lists.Add(1)

	return s.Repository.ListInFlight(ctx, group, now)
}

// countingBroker counts what is published.
type countingBroker struct {
	messaging.MessageBroker
	published atomic.Int32
}

func (b *countingBroker) Publish(ctx context.Context, e messaging.Envelope) error {
	b.published.Add(1)

	return b.MessageBroker.Publish(ctx, e)
}

// claimBed is an engine with one instance that has left memory.
type claimBed struct {
	repo   *readStore
	th     *thresher.Thresher
	h      *thresher.InstanceHandle
	clk    *clocktest.Clock
	broker messaging.MessageBroker
	dist   *annCollector
	fw     *factWatch
	lane   *atomic.Int32
}

// catchThenLane builds start → catch → lane → end.
func catchThenLane(
	t *testing.T, key string, def flow.EventDefinition, lane *atomic.Int32,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	c, err := events.NewIntermediateCatchEvent("wait", def,
		foundation.WithID(key+"-wait"))
	require.NoError(t, err)

	return rowProc(t, key, c, countingTask(t, key+"-lane", lane, nil))
}

// claimCase is a way to reach an instance that has left memory.
type claimCase struct {
	build func(*testing.T, *atomic.Int32) *process.Process
	raise func(*testing.T, *claimBed) error
	// answers is false for a trigger: nobody gets an answer.
	answers bool
	// retried is true for a timer.
	retried bool
	// returned is true for a message: it goes back to the broker.
	returned bool
}

func claimCases() map[string]claimCase {
	due := dehydrationEpoch.Add(2 * time.Hour)

	byTime := func(_ *testing.T, b *claimBed) error {
		b.clk.Advance(3 * time.Hour)

		return nil
	}

	timer := func(t *testing.T, lane *atomic.Int32) *process.Process {
		return catchThenLane(t, "cl-timer", timerAt(t, due), lane)
	}

	return map[string]claimCase{
		"timer": {build: timer, raise: byTime, retried: true},
		"boundary timer": {
			build: func(t *testing.T, lane *atomic.Int32) *process.Process {
				return guarded(t, "cl-bnd", humanNode(t, "cl-task").(flow.ActivityNode),
					timerAt(t, due), true, lane, nil)
			},
			raise: byTime, retried: true,
		},
		"message": {
			build: func(t *testing.T, lane *atomic.Int32) *process.Process {
				return catchThenLane(t, "cl-msg", msgDef(t, "cl-msg"), lane)
			},
			raise: func(_ *testing.T, b *claimBed) error {
				return b.broker.Publish(context.Background(),
					messaging.Envelope{Name: "cl-msg", Payload: "x"})
			},
			returned: true,
		},
		"signal": {
			build: func(t *testing.T, lane *atomic.Int32) *process.Process {
				return catchThenLane(t, "cl-sig", sigDef(t, "cl-sig"), lane)
			},
			raise: func(t *testing.T, b *claimBed) error {
				return b.th.PropagateEvent(context.Background(), sigDef(t, "cl-sig"))
			},
		},
		"task": {
			build: func(t *testing.T, lane *atomic.Int32) *process.Process {
				return rowProc(t, "cl-task", humanNode(t, "cl-human"),
					countingTask(t, "cl-task-lane", lane, nil))
			},
			raise: func(t *testing.T, b *claimBed) error {
				id, who := b.dist.taskIDs()[0], utActor{id: "operator"}
				if err := b.th.Claim(shortCtx(t), id, who); err != nil {
					return err
				}

				return b.th.Complete(shortCtx(t), id, who, taskResult(t))
			},
			answers: true,
		},
		"incident": {
			build: func(t *testing.T, lane *atomic.Int32) *process.Process {
				var tries atomic.Int32

				return rowProc(t, "cl-inc", countingTask(t, "cl-inc-step", &tries,
					func() error {
						if tries.Load() == 1 {
							return errors.New("the step fails")
						}

						return nil
					}), countingTask(t, "cl-inc-lane", lane, nil))
			},
			raise: func(t *testing.T, b *claimBed) error {
				return b.h.RetryIncident(shortCtx(t), b.h.Incidents()[0].ID)
			},
			answers: true,
		},
		"cancel": {
			build: timer,
			raise: func(t *testing.T, b *claimBed) error {
				_, err := b.h.Cancel(shortCtx(t))

				return err
			},
			answers: true,
		},
	}
}

// bed starts the engine and waits until its instance has left memory.
func (c claimCase) bed(t *testing.T) *claimBed {
	t.Helper()

	return c.bedAt(t, &countingBroker{MessageBroker: membroker.New()})
}

// bedAt is bed with a broker that others use too.
func (c claimCase) bedAt(t *testing.T, broker messaging.MessageBroker) *claimBed {
	t.Helper()

	b := &claimBed{
		repo: &readStore{Repository: memrepo.New()},
		clk:  clocktest.New(dehydrationEpoch), broker: broker,
		dist: &annCollector{}, fw: &factWatch{}, lane: &atomic.Int32{},
	}

	p := c.build(t, b.lane)
	b.th, _ = waitEngine(t, "engine-1", b.repo, b.clk, b.broker, b.dist, p)
	t.Cleanup(b.th.Observe(b.fw).Cancel)

	h, err := b.th.StartLatest(p.ID())
	require.NoError(t, err)

	b.h = h
	require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
		5*time.Second, 5*time.Millisecond)

	b.listedAgain(t)

	return b
}

func (b *claimBed) record(t *testing.T) repository.InstanceRecord {
	t.Helper()

	rec, found, err := b.repo.Repository.Load(context.Background(), b.h.ID())
	require.NoError(t, err)
	require.True(t, found)

	return rec
}

// change writes the record as another engine does.
func (b *claimBed) change(
	t *testing.T, edit func(*repository.InstanceRecord),
) {
	t.Helper()

	rec := b.record(t)
	rec.Lease.Incarnation++
	edit(&rec)
	require.NoError(t, b.repo.Repository.Save(context.Background(), rec))
}

// raised sends the event and waits until the engine has read the record.
func (b *claimBed) raised(t *testing.T, c claimCase) error {
	t.Helper()

	before := b.repo.reads.Load()
	err := c.raise(t, b)

	require.Eventually(t, func() bool { return b.repo.reads.Load() > before },
		5*time.Second, time.Millisecond)

	return err
}

// listedAgain lets the second listing of the engine pass, which would bring back an
// instance that another engine has left.
func (b *claimBed) listedAgain(t *testing.T) {
	t.Helper()

	before := b.repo.reads.Load()
	b.clk.Advance(leaseWindow)
	require.Eventually(t, func() bool { return b.repo.reads.Load() > before },
		5*time.Second, time.Millisecond)
}

func (b *claimBed) neverFails(t *testing.T) {
	t.Helper()

	require.Never(t, func() bool {
		return b.lane.Load() > 0 || b.fw.saw(
			observability.KindInstanceState, observability.PhaseFailed)
	}, 80*time.Millisecond, 5*time.Millisecond)
}

func owned(owner string) func(*repository.InstanceRecord) {
	return func(r *repository.InstanceRecord) {
		r.Lease.Owner = owner
		r.Lease.Expiry = dehydrationEpoch.Add(100 * time.Hour)
	}
}

// done waits for what the event leads to.
func (b *claimBed) done(t *testing.T, name string) {
	t.Helper()

	want := thresher.StateCompleted
	if name == "cancel" {
		want = thresher.StateTerminated
	}

	st, err := b.h.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, want, st)
	require.Zero(t, thresher.HeldWaits(b.th))

	if name != "cancel" {
		require.EqualValues(t, 1, b.lane.Load())
	}
}

// T-12: another engine has the instance. Nothing happens to it here, its waits stay, and
// the same event brings it back once it is free. A message is another matter: see
// TestAMessageReachesTheOwner.
func TestAnInstanceOfAnotherEngineIsLeftAlone(t *testing.T) {
	for name, c := range claimCases() {
		if c.returned {
			continue
		}

		t.Run(name, func(t *testing.T) {
			b := c.bed(t)
			holds, state := thresher.HeldWaits(b.th), b.h.State()

			b.change(t, owned("engine-9"))
			want := b.record(t)

			err := b.raised(t, c)
			if c.answers {
				requireNotOwner(t, err, "engine-9")
			} else {
				require.NoError(t, err)
			}

			b.neverFails(t)
			require.Zero(t, b.broker.(*countingBroker).published.Load(),
				"only a message goes to the broker")
			require.Equal(t, state, b.h.State())
			require.Equal(t, holds, thresher.HeldWaits(b.th))
			require.Equal(t, want, b.record(t))

			b.change(t, func(r *repository.InstanceRecord) {
				r.Lease = repository.Lease{Incarnation: r.Lease.Incarnation}
			})

			if c.retried {
				b.clk.Advance(time.Hour) // the service tries again by itself
			} else {
				require.NoError(t, c.raise(t, b))
			}

			b.done(t, name)
		})
	}
}

// T-3, T-12: the instance is finished, or its record is gone.
func TestAnInstanceThatIsOverElsewhereIsLost(t *testing.T) {
	ends := map[string]func(*testing.T, *claimBed){
		"finished": func(t *testing.T, b *claimBed) {
			b.change(t, func(r *repository.InstanceRecord) {
				owned("engine-9")(r)
				r.Status = repository.StatusCompleted
			})
		},
		"gone": func(t *testing.T, b *claimBed) {
			require.NoError(t,
				b.repo.Delete(context.Background(), b.h.ID()))
		},
	}

	for name, c := range claimCases() {
		for end, finish := range ends {
			t.Run(name+"/"+end, func(t *testing.T) {
				b := c.bed(t)
				finish(t, b)

				owner := map[string]string{"finished": "engine-9"}[end]

				err := b.raised(t, c)
				if c.answers {
					requireNotOwner(t, err, owner)
				}

				st, err := b.h.WaitCompletion(shortCtx(t))
				require.Equal(t, thresher.StateDetached, st)
				requireNotOwner(t, err, owner)
				require.Zero(t, thresher.HeldWaits(b.th))
				b.neverFails(t)

				if c.returned {
					b.keptByBroker(t) // another instance may wait for it
				}

				if end == "finished" {
					require.Equal(t, repository.StatusCompleted, b.record(t).Status)
				}
			})
		}
	}
}

// T-12: the instance has gone on elsewhere and left memory there. This engine gives up
// the wait that has fired, and nothing else.
func TestAWaitThatIsNotInTheRecordIsGivenUp(t *testing.T) {
	for name, c := range claimCases() {
		if c.answers {
			continue
		}

		t.Run(name, func(t *testing.T) {
			b := c.bed(t)

			b.change(t, func(r *repository.InstanceRecord) {
				doc, err := checkpoint.Unmarshal(r.Payload)
				require.NoError(t, err)
				require.Len(t, doc.Tracks, 1)

				// another token stands there now
				r.Payload = bytes.ReplaceAll(r.Payload,
					[]byte(doc.Tracks[0].ID), []byte("another-token"))
				r.Lease = repository.Lease{Incarnation: r.Lease.Incarnation}
			})

			want := b.record(t)
			require.NoError(t, b.raised(t, c))

			require.Eventually(t, func() bool {
				return thresher.HeldWaits(b.th) == 0
			}, 5*time.Second, 5*time.Millisecond)
			b.neverFails(t)
			require.Equal(t, thresher.StateDehydrated, b.h.State())
			require.Equal(t, want, b.record(t))

			if c.returned {
				b.keptByBroker(t)
			}
		})
	}
}

// T-12: the same track waits at the same node, but for another time.
func TestADeadlineThatHasMovedIsNotTheSameWait(t *testing.T) {
	c := claimCases()["timer"]
	b := c.bed(t)

	b.change(t, func(r *repository.InstanceRecord) {
		require.Contains(t, string(r.Payload), "T14:00:00Z")
		r.Payload = bytes.ReplaceAll(r.Payload,
			[]byte("T14:00:00Z"), []byte("T21:00:00Z"))
		r.Lease = repository.Lease{Incarnation: r.Lease.Incarnation}
	})

	require.NoError(t, b.raised(t, c))
	require.Eventually(t, func() bool { return thresher.HeldWaits(b.th) == 0 },
		5*time.Second, 5*time.Millisecond)
	b.neverFails(t)
}

// An expired lease of another engine is free, and the operator is told whose it was.
func TestAnExpiredLeaseIsTakenOver(t *testing.T) {
	c := claimCases()["timer"]
	b := c.bed(t)

	b.change(t, func(r *repository.InstanceRecord) {
		r.Lease.Owner, r.Lease.Expiry = "engine-9", dehydrationEpoch
	})

	before := b.record(t).Lease.Incarnation

	require.NoError(t, b.raised(t, c))
	b.done(t, "timer")
	require.Equal(t, before+1, b.record(t).Lease.Incarnation)

	require.Eventually(t, func() bool {
		f := b.fw.last(observability.KindInstanceState, observability.PhaseHydrated)

		return f.Details[observability.AttrPrevOwnerEngineID] == "engine-9"
	}, 5*time.Second, 5*time.Millisecond)
}

// twoEngines starts an instance on engine-1 and lets engine-2 take it over once, so that
// both hold its timer. Each engine has a clock of its own.
func twoEngines(t *testing.T, step func() error) (
	link *storeLink, repo *readStore, clk1, clk2 *clocktest.Clock,
	h1, h2 *thresher.InstanceHandle, th2 *thresher.Thresher,
	runs, after *atomic.Int32,
) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	runs, after = &atomic.Int32{}, &atomic.Int32{}

	c, err := events.NewIntermediateCatchEvent("wait",
		timerAt(t, dehydrationEpoch.Add(5*time.Hour)),
		foundation.WithID("two-wait"))
	require.NoError(t, err)

	p := rowProc(t, "two", c, countingTask(t, "two-lane", runs, step),
		countingTask(t, "two-after", after, nil))

	repo = &readStore{Repository: memrepo.New()}
	link = &storeLink{Repository: repo}
	clk1 = clocktest.New(dehydrationEpoch)
	clk2 = clocktest.New(dehydrationEpoch.Add(time.Hour))

	th1, _ := waitEngine(t, "engine-1", link, clk1, membroker.New(),
		&annCollector{}, p)
	h1, err = th1.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h1)

	th2, _ = waitEngine(t, "engine-2", repo, clk2, membroker.New(),
		&annCollector{}, p)
	h2, ok := th2.Instance(h1.ID())
	require.True(t, ok, "the lease of engine-1 has expired")
	settledOut(t, h2)
	require.Equal(t, 1, thresher.HeldWaits(th2))

	return link, repo, clk1, clk2, h1, h2, th2, runs, after
}

// T-1, T-3: both engines hold the timer, and engine-1 comes first.
func TestOneTimerWakesAnInstanceOnOneEngine(t *testing.T) {
	gate := make(chan struct{})
	_, repo, clk1, clk2, h1, h2, th2, runs, after := twoEngines(t,
		func() error {
			<-gate

			return nil
		})

	// the lease of engine-2 has expired by the clock of engine-1
	clk1.Advance(5*time.Hour + time.Second)
	running(t, runs, 1)

	seen := repo.reads.Load()

	clk2.Advance(4*time.Hour + 2*time.Second)
	require.Eventually(t, func() bool { return repo.reads.Load() > seen },
		5*time.Second, time.Millisecond)
	require.Never(t, func() bool { return runs.Load() > 1 },
		80*time.Millisecond, 5*time.Millisecond)
	require.Equal(t, 1, thresher.HeldWaits(th2), "engine-2 will try again")

	close(gate)

	st, err := h1.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
	requireStatus(t, repo, h1.ID(), repository.StatusCompleted)

	clk2.Advance(time.Hour)

	st, err = h2.WaitCompletion(shortCtx(t))
	require.Equal(t, thresher.StateDetached, st)
	requireNotOwner(t, err, "engine-1")
	require.Zero(t, thresher.HeldWaits(th2))
	require.EqualValues(t, 1, runs.Load())
	require.EqualValues(t, 1, after.Load())
}

// T-2: engine-1 loses the store right after its claim, and the timer of engine-2
// finishes the instance after the lease has run out.
func TestADeferredTimerTakesOver(t *testing.T) {
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })

	var first atomic.Bool

	link, repo, clk1, clk2, _, h2, th2, runs, after := twoEngines(t,
		func() error {
			if first.CompareAndSwap(false, true) {
				<-gate
			}

			return nil
		})

	link.last.Store(true)
	clk1.Advance(5*time.Hour + time.Second)
	running(t, runs, 1)
	require.True(t, link.cut.Load())

	seen := repo.reads.Load()

	clk2.Advance(4*time.Hour + 2*time.Second)
	require.Eventually(t, func() bool { return repo.reads.Load() > seen },
		5*time.Second, time.Millisecond)
	require.Never(t, func() bool { return runs.Load() > 1 },
		80*time.Millisecond, 5*time.Millisecond)

	completeByTime(t, h2, clk2)
	require.EqualValues(t, 2, runs.Load())
	require.EqualValues(t, 1, after.Load())
	require.Zero(t, thresher.HeldWaits(th2))
}

// calledBed starts a caller whose called instance waits for a timer outside memory.
func calledBed(t *testing.T, hit *atomic.Bool) (
	*readStore, *thresher.Thresher, *factWatch, *clocktest.Clock,
	*thresher.InstanceHandle, *thresher.InstanceHandle,
) {
	t.Helper()

	repo := &readStore{Repository: memrepo.New()}
	clk := clocktest.New(dehydrationEpoch)
	callee := longTimerProc(t, "cb-callee",
		dehydrationEpoch.Add(3*time.Hour), hit)
	caller := callerOf(t, "cb-caller", callee)

	th, fw, stop := armedEngine(t, "engine-1", repo, clk, time.Minute,
		callee, caller)
	t.Cleanup(stop)

	h, err := th.StartLatest(caller.ID())
	require.NoError(t, err)

	child := childOf(t, th, h.ID())

	// the caller has saved that it waits for the child
	require.Eventually(t, func() bool {
		rec, ok, err := repo.Repository.Load(context.Background(), h.ID())

		return err == nil && ok && bytes.Contains(rec.Payload, []byte(child.ID()))
	}, 5*time.Second, 5*time.Millisecond)

	return repo, th, fw, clk, h, child
}

// T-13: a called instance belongs to the engine that has its caller, also when the lease
// of the caller has expired.
func TestACalledInstanceStaysWithItsCaller(t *testing.T) {
	for name, ttl := range map[string]time.Duration{
		"valid lease": 100 * time.Hour, "expired lease": 2 * time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			var hit atomic.Bool

			repo, th, fw, clk, h, child := calledBed(t, &hit)

			// the caller has nothing to save, so it doesn't notice
			rec, _, err := repo.Repository.Load(context.Background(), h.ID())
			require.NoError(t, err)

			rec.Lease = repository.Lease{Owner: "engine-9",
				Incarnation: rec.Lease.Incarnation + 1,
				Expiry:      dehydrationEpoch.Add(ttl)}
			require.NoError(t, repo.Repository.Save(context.Background(), rec))

			// the second listing may claim a caller whose lease has expired, so it
			// comes while the lease is valid
			listed := repo.lists.Load()

			clk.Advance(time.Minute)
			require.Eventually(t, func() bool { return repo.lists.Load() > listed },
				5*time.Second, time.Millisecond)

			want, _, err := repo.Repository.Load(
				context.Background(), child.ID())
			require.NoError(t, err)

			seen := repo.reads.Load()

			clk.Advance(4 * time.Hour)
			require.Eventually(t, func() bool {
				return repo.reads.Load() >= seen+2 // the child's and the caller's
			}, 5*time.Second, time.Millisecond)

			require.Never(t, func() bool {
				return hit.Load() || fw.saw(observability.KindInstanceState,
					observability.PhaseFailed)
			}, 80*time.Millisecond, 5*time.Millisecond)
			require.Equal(t, thresher.StateDehydrated, child.State())
			require.Equal(t, 1, thresher.HeldWaits(th))

			got, _, err := repo.Repository.Load(
				context.Background(), child.ID())
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

// T-22: the caller has finished, and the cancel didn't reach the child.
func TestTheTimerOfAnOrphanFinishesTheCascade(t *testing.T) {
	var hit atomic.Bool

	repo, th, _, clk, h, child := calledBed(t, &hit)

	rec, _, err := repo.Repository.Load(context.Background(), h.ID())
	require.NoError(t, err)

	rec.Status = repository.StatusTerminated
	rec.Lease.Incarnation++
	require.NoError(t, repo.Repository.Save(context.Background(), rec))

	before, _, err := repo.Repository.Load(context.Background(), child.ID())
	require.NoError(t, err)

	clk.Advance(4 * time.Hour)

	st, err := child.WaitCompletion(shortCtx(t))
	require.Equal(t, thresher.StateDetached, st)
	requireNotOwner(t, err, "engine-1")
	require.False(t, hit.Load())
	require.Zero(t, thresher.HeldWaits(th))

	after, _, err := repo.Repository.Load(context.Background(), child.ID())
	require.NoError(t, err)
	require.Equal(t, repository.StatusTerminated, after.Status)
	require.Equal(t, before.Lease.Incarnation+1, after.Lease.Incarnation,
		"the end is a claim")
	require.Equal(t, "engine-1", after.Lease.Owner)
}

// The last save of an instance fails, so its record is older than its wait. The instance
// goes on from the record, and the steps since run again.
func TestAWaitThatWasNotSavedIsNotGone(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var runs, lane atomic.Int32

	gate := make(chan struct{})
	c, err := events.NewIntermediateCatchEvent("wait",
		durationDef(t, "behind-for", 2*time.Hour),
		foundation.WithID("behind-wait"))
	require.NoError(t, err)

	p := rowProc(t, "behind", heldStep(t, "behind-step", &runs, gate, nil), c,
		countingTask(t, "behind-lane", &lane, nil))

	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	cord := &storeLink{Repository: repo}
	th, _ := waitEngine(t, "engine-1", cord, clk, membroker.New(),
		&annCollector{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	running(t, &runs, 1)
	requireStatus(t, repo, h.ID(), repository.StatusActive)

	cord.cut.Store(true)
	close(gate)
	settledOut(t, h)
	cord.cut.Store(false)

	clk.Advance(3 * time.Hour)
	completeByTime(t, h, clk)
	require.EqualValues(t, 2, runs.Load())
	require.EqualValues(t, 1, lane.Load())
	require.Zero(t, thresher.HeldWaits(th))
}

// A called instance that has left memory comes back as another object, and the caller
// must learn how that one has ended.
func TestTheCallerSeesHowARebuiltChildEnded(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	bpErr, err := bpmncommon.NewError("sick", "SICK", nil)
	require.NoError(t, err)
	eed, err := events.NewErrorEventDefinition(bpErr)
	require.NoError(t, err)

	callee, err := process.New("ended", foundation.WithID("ended"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("ended-start"))
	require.NoError(t, err)
	wait, err := events.NewIntermediateCatchEvent("wait",
		timerAt(t, dehydrationEpoch.Add(3*time.Hour)),
		foundation.WithID("ended-wait"))
	require.NoError(t, err)
	end, err := events.NewEndEvent("end", foundation.WithID("ended-end"),
		events.WithErrorTrigger(eed))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, wait, end} {
		require.NoError(t, callee.Add(e))
	}

	link(t, start, wait)
	link(t, wait, end)

	clk := clocktest.New(dehydrationEpoch)
	caller := callerOf(t, "ended-caller", callee)
	th, _, stop := armedEngine(t, "engine-1", memrepo.New(), clk, time.Minute,
		callee, caller)
	t.Cleanup(stop)

	h, err := th.StartLatest(caller.ID())
	require.NoError(t, err)

	child := childOf(t, th, h.ID())

	clk.Advance(4 * time.Hour)

	st, err := child.WaitCompletion(shortCtx(t))
	require.Error(t, err)
	require.Equal(t, thresher.StateTerminated, st)

	require.Eventually(t, func() bool {
		return h.State() == thresher.StateTerminated || h.OpenIncidents() == 1
	}, 5*time.Second, 5*time.Millisecond, "the caller doesn't go on as if all was well")
}

// The record that is behind has the instance at an earlier wait. What came for the later
// one doesn't fire the earlier one. It waits for the later one.
func TestATriggerOfAnUnsavedWaitFiresNoOther(t *testing.T) {
	for name, inMemory := range map[string]bool{
		"the same track": true, "a track of a later wake": false,
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var first, second, busy atomic.Int32

			catch := func(id string, def flow.EventDefinition) flow.Element {
				c, err := events.NewIntermediateCatchEvent(id, def,
					foundation.WithID(id))
				require.NoError(t, err)

				return c
			}
			gate := make(chan struct{})
			p, err := process.New("un", foundation.WithID("un"))
			require.NoError(t, err)

			start, err := events.NewStartEvent("start", foundation.WithID("un-start"))
			require.NoError(t, err)
			require.NoError(t, p.Add(start))
			branch(t, p, "un", start, catch("un-sig", sigDef(t, "un-sig")),
				countingTask(t, "un-first", &first, nil),
				catch("un-msg", msgDef(t, "un-msg")),
				countingTask(t, "un-second", &second, nil))

			if inMemory {
				branch(t, p, "un", start, heldStep(t, "un-busy", &busy, gate, nil))
			}

			repo, broker := memrepo.New(), membroker.New()
			cord := &storeLink{Repository: repo}
			th, _ := waitEngine(t, "engine-1", cord,
				clocktest.New(dehydrationEpoch), broker, &annCollector{}, p)
			fw := &factWatch{}
			t.Cleanup(th.Observe(fw).Cancel)

			// out waits until the instance has left memory n times
			out := func(h *thresher.InstanceHandle, n int) {
				require.Eventually(t, func() bool {
					return thresher.LoopEnded(h) && fw.count(
						observability.KindInstanceState,
						observability.PhaseDehydrated) == n
				}, 5*time.Second, 5*time.Millisecond)
			}
			left := 0
			signal := func() {
				require.NoError(t,
					th.PropagateEvent(context.Background(), sigDef(t, "un-sig")))
			}
			tell := func() {
				require.NoError(t, broker.Publish(context.Background(),
					messaging.Envelope{Name: "un-msg", Payload: "x"}))
			}

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			if inMemory {
				running(t, &busy, 1)
				require.Eventually(t, func() bool {
					rec, ok, err := repo.Load(context.Background(), h.ID())

					return err == nil && ok &&
						bytes.Contains(rec.Payload, []byte("un-sig"))
				}, 5*time.Second, 5*time.Millisecond)
				cord.cut.Store(true)
			} else {
				left++
				out(h, left)
				cord.last.Store(true) // the claim is saved, and nothing after it
			}

			signal()
			running(t, &first, 1)
			close(gate)
			out(h, left+1)
			cord.cut.Store(false)

			tell()
			out(h, left+2)
			require.Equal(t, 1, thresher.HeldWaits(th), "only the signal is awaited")
			require.EqualValues(t, 1, first.Load())

			signal()
			running(t, &first, 2)

			// FIX-077 T-11: the message that came too early is still there
			st, err := h.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateCompleted, st)
			require.EqualValues(t, 1, second.Load())
			require.Zero(t, thresher.HeldWaits(th))
		})
	}
}
