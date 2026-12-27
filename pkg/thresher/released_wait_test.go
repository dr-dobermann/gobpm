package thresher_test

// FIX-046 — what an instance that can leave memory waits for: its boundaries, the
// arms of its gateways and its event sub-processes.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// waitEngine starts an engine over the given store, clock and broker.
func waitEngine(
	t *testing.T, name string, repo repository.Repository, clk *clocktest.Clock,
	broker messaging.MessageBroker, dist *annCollector, procs ...*process.Process,
) (*thresher.Thresher, context.CancelFunc) {
	t.Helper()

	opts := []thresher.Option{
		thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
		thresher.WithClock(clk), thresher.WithTaskDistributor(dist),
		thresher.WithMessageBroker(broker), thresher.WithEngineGroup("waits"),
		thresher.WithLeaseTTL(time.Minute),
	}
	if repo != nil {
		opts = append(opts, thresher.WithRepository(repo))
	}

	th, err := thresher.New(name, opts...)
	require.NoError(t, err)

	for _, p := range procs {
		_, err = th.RegisterProcess(p)
		require.NoError(t, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, th.Run(ctx))

	return th, cancel
}

// countingTask runs do and counts its runs.
func countingTask(
	t *testing.T, id string, n *atomic.Int32, do func() error,
) flow.Element {
	t.Helper()

	op, err := gooper.New(id,
		func(context.Context, service.DataReader, *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			n.Add(1)

			if do == nil {
				return nil, nil
			}

			return nil, do()
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(id, op, activities.WithoutParams(),
		foundation.WithID(id))
	require.NoError(t, err)

	return st
}

// guarded builds start → host → end, a boundary over the host that leads to a lane,
// and, if beside isn't nil, a parallel branch into it.
func guarded(
	t *testing.T, key string, host flow.ActivityNode, def flow.EventDefinition,
	interrupting bool, lane *atomic.Int32, beside flow.Element,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	bnd, err := events.NewBoundaryEvent("bnd", host, def, interrupting,
		foundation.WithID(key+"-bnd"))
	require.NoError(t, err)

	end := func(n string) flow.Element {
		e, err := events.NewEndEvent(n, foundation.WithID(key+"-"+n))
		require.NoError(t, err)
		require.NoError(t, p.Add(e))

		return e
	}

	ln := countingTask(t, key+"-lane", lane, nil)

	for _, e := range []flow.Element{start, host, bnd, ln} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, host)
	link(t, host, end("end"))
	link(t, bnd, ln)
	link(t, ln, end("lane-end"))

	if beside != nil {
		require.NoError(t, p.Add(beside))
		link(t, start, beside)
		link(t, beside, end("beside-end"))
	}

	return p
}

func timerAt(t *testing.T, when time.Time) flow.EventDefinition {
	t.Helper()

	d, err := events.NewTimerEventDefinition(timeExpr(t, when), nil, nil)
	require.NoError(t, err)

	return d
}

func intExpr(t *testing.T, n int) data.FormalExpression {
	t.Helper()

	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(0)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(n), nil
		})
}

// every builds a timer that fires n times, step apart.
func every(t *testing.T, n int, step time.Duration) flow.EventDefinition {
	t.Helper()

	d, err := events.NewTimerEventDefinition(nil, intExpr(t, n),
		durExpr(t, fmt.Sprintf("every-%d-%s", n, step), step))
	require.NoError(t, err)

	return d
}

func msgDef(t *testing.T, name string) flow.EventDefinition {
	t.Helper()

	return events.MustMessageEventDefinition(bpmncommon.MustMessage(name,
		data.MustItemDefinition(values.NewVariable(""),
			foundation.WithID(name+"-in"))), nil)
}

// settledOut waits until the instance has left memory.
func settledOut(t *testing.T, h *thresher.InstanceHandle) {
	t.Helper()

	require.Eventually(t, func() bool {
		return h.State() == thresher.StateDehydrated && thresher.LoopEnded(h)
	}, 5*time.Second, 5*time.Millisecond, "the instance leaves memory")
}

// crash cuts the engine off its store and stops it: nothing it does later is
// recorded.
func crash(link *storeLink, stop context.CancelFunc) {
	link.cut.Store(true)
	stop()
}

func laneRuns(t *testing.T, lane *atomic.Int32, n int32) {
	t.Helper()

	require.Eventually(t, func() bool { return lane.Load() >= n },
		5*time.Second, 5*time.Millisecond)
	require.Never(t, func() bool { return lane.Load() > n },
		60*time.Millisecond, 10*time.Millisecond)
}

// T-1: an event of a boundary fires it, wherever the instance is.
func TestABoundaryOfAReleasableInstanceFires(t *testing.T) {
	type caught struct {
		def   func(t *testing.T) flow.EventDefinition
		raise func(t *testing.T, th *thresher.Thresher, b messaging.MessageBroker)
	}

	kinds := map[string]caught{
		"signal": {
			def: func(t *testing.T) flow.EventDefinition { return sigDef(t, "stop") },
			raise: func(t *testing.T, th *thresher.Thresher, _ messaging.MessageBroker) {
				require.NoError(t, th.PropagateEvent(context.Background(),
					sigDef(t, "stop")))
			},
		},
		"message": {
			def: func(t *testing.T) flow.EventDefinition { return msgDef(t, "stop") },
			raise: func(t *testing.T, _ *thresher.Thresher, b messaging.MessageBroker) {
				require.NoError(t, b.Publish(context.Background(),
					messaging.Envelope{Name: "stop", Payload: "now"}))
			},
		},
	}

	for name, k := range kinds {
		for _, interrupting := range []bool{true, false} {
			for _, busy := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/interrupting=%v/in memory=%v", name,
					interrupting, busy), func(t *testing.T) {
					var (
						lane, runs atomic.Int32
						beside     flow.Element
						gate       = make(chan struct{})
					)

					if busy {
						beside = countingTask(t, "wb-busy", &runs, func() error {
							<-gate

							return nil
						})
					}

					p := guarded(t, "wb", humanNode(t, "wb-task").(flow.ActivityNode),
						k.def(t), interrupting, &lane, beside)
					dist, broker := &annCollector{}, membroker.New()
					th, _ := waitEngine(t, "engine-wb", memrepo.New(),
						clocktest.New(dehydrationEpoch), broker, dist, p)

					h, err := th.StartLatest(p.ID())
					require.NoError(t, err)

					if busy {
						require.Eventually(t, func() bool {
							return runs.Load() == 1 && dist.count() == 1 &&
								thresher.HeldSubscriptions(th) == 1
						}, 5*time.Second, 5*time.Millisecond)
					} else {
						settledOut(t, h)
					}

					k.raise(t, th, broker)
					laneRuns(t, &lane, 1)

					if !interrupting {
						// it is armed still, and fires for the next one
						k.raise(t, th, broker)
						laneRuns(t, &lane, 2)
						completeTask(t, th, dist.taskIDs()[0])
					}

					close(gate)

					st, err := h.WaitCompletion(shortCtx(t))
					require.NoError(t, err)
					require.Equal(t, thresher.StateCompleted, st)
					require.Zero(t, thresher.HeldSubscriptions(th))

					if interrupting {
						require.True(t, dist.isWithdrawn(dist.taskIDs()[0]))
					}
				})
			}
		}
	}
}

// T-3: the deadline of a boundary passes while the instance is in memory.
func TestADeadlineFiresTheBoundaryOfALiveInstance(t *testing.T) {
	for _, interrupting := range []bool{true, false} {
		t.Run(fmt.Sprint(interrupting), func(t *testing.T) {
			var lane, runs atomic.Int32

			gate := make(chan struct{})
			beside := countingTask(t, "wd-busy", &runs, func() error {
				<-gate

				return nil
			})
			p := guarded(t, "wd", humanNode(t, "wd-task").(flow.ActivityNode),
				timerAt(t, dehydrationEpoch.Add(2*time.Hour)), interrupting, &lane,
				beside)
			clk, dist := clocktest.New(dehydrationEpoch), &annCollector{}
			th, _ := waitEngine(t, "engine-wd", memrepo.New(), clk, membroker.New(),
				dist, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return runs.Load() == 1 && dist.count() == 1
			}, 5*time.Second, 5*time.Millisecond)

			require.Eventually(t, func() bool {
				clk.Advance(time.Hour)

				return lane.Load() > 0
			}, 5*time.Second, 5*time.Millisecond)
			laneRuns(t, &lane, 1)

			if !interrupting {
				completeTask(t, th, dist.taskIDs()[0])
			}

			close(gate)

			st, err := h.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateCompleted, st)
		})
	}
}

// T-5: a boundary that has fired its last time is done, and a restart knows it.
func TestAFiredBoundaryStaysFiredAfterARestart(t *testing.T) {
	var lane atomic.Int32

	repo, clk, dist := memrepo.New(), clocktest.New(dehydrationEpoch), &annCollector{}
	p := guarded(t, "wf", humanNode(t, "wf-task").(flow.ActivityNode),
		timerAt(t, dehydrationEpoch.Add(2*time.Hour)), false, &lane, nil)
	cord := &storeLink{Repository: repo}
	th, stop := waitEngine(t, "engine-1", cord, clk, membroker.New(), dist, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	settledOut(t, h)

	clk.Advance(3 * time.Hour)
	laneRuns(t, &lane, 1)
	settledOut(t, h)
	crash(cord, stop)

	clk.Advance(time.Hour)

	dist2 := &annCollector{}
	th2, _ := waitEngine(t, "engine-2", repo, clk, membroker.New(), dist2, p)
	require.Eventually(t, func() bool { return dist2.count() == 1 },
		5*time.Second, 5*time.Millisecond)
	laneRuns(t, &lane, 1)

	h2, ok := th2.Instance(h.ID())
	require.True(t, ok)
	settledOut(t, h2)
	completeTask(t, th2, dist2.taskIDs()[0])

	st, err := h2.WaitCompletion(shortCtx(t))
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, st)
	require.EqualValues(t, 1, lane.Load())
}

// cyclesLeft reads the cycles of the only boundary in a record.
func cyclesLeft(t *testing.T, rec repository.InstanceRecord) int {
	t.Helper()

	doc, err := checkpoint.Unmarshal(rec.Payload)
	require.NoError(t, err)

	if len(doc.Boundaries) != 1 || doc.Boundaries[0].Timer == nil {
		return -1
	}

	return doc.Boundaries[0].Timer.CyclesLeft
}

// T-6: a repeating boundary fires all its cycles, over a restart too. The cycles that
// passed while the engine was down are one.
func TestARepeatingBoundaryFiresAllItsCycles(t *testing.T) {
	var lane atomic.Int32

	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	p := guarded(t, "wr", humanNode(t, "wr-task").(flow.ActivityNode),
		every(t, 4, 2*time.Hour), false, &lane, nil)
	cord := &storeLink{Repository: repo}
	th, stop := waitEngine(t, "engine-1", cord, clk, membroker.New(),
		&annCollector{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	for n := int32(1); n <= 2; n++ {
		require.Eventually(t, func() bool {
			clk.Advance(10 * time.Minute)

			return lane.Load() == n
		}, 5*time.Second, 2*time.Millisecond)
	}

	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok && cyclesLeft(t, rec) == 2
	}, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, thresher.StateActive, h.State(),
		"a hold fires once, so the instance stays")
	crash(cord, stop)

	clk.Advance(5 * time.Hour)

	dist := &annCollector{}
	th2, _ := waitEngine(t, "engine-2", repo, clk, membroker.New(), dist, p)
	laneRuns(t, &lane, 3)

	require.Eventually(t, func() bool {
		clk.Advance(10 * time.Minute)

		return lane.Load() == 4
	}, 5*time.Second, 2*time.Millisecond)

	h2, ok := th2.Instance(h.ID())
	require.True(t, ok)
	settledOut(t, h2)

	clk.Advance(24 * time.Hour)
	laneRuns(t, &lane, 4)
}

// T-8: an arm of an Event-Based Gateway is recognized after the instance has left
// memory, and the other one is withdrawn.
func TestAGatewayArmFiresAReleasedInstance(t *testing.T) {
	arms := map[string]func(*thresher.Thresher, *clocktest.Clock, messaging.MessageBroker){
		"timer": func(_ *thresher.Thresher, clk *clocktest.Clock, _ messaging.MessageBroker) {
			clk.Advance(5 * time.Hour)
		},
		"message": func(_ *thresher.Thresher, _ *clocktest.Clock, b messaging.MessageBroker) {
			_ = b.Publish(context.Background(),
				messaging.Envelope{Name: "wg-msg", Payload: "x"})
		},
	}

	for name, raise := range arms {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%v", name, restart), func(t *testing.T) {
				var timed, told atomic.Int32

				p := gatewayProc(t, "wg", map[string]gatewayArm{
					"timer":   {timerAt(t, dehydrationEpoch.Add(4*time.Hour)), &timed},
					"message": {msgDef(t, "wg-msg"), &told},
				})
				repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
				broker := membroker.New()
				cord := &storeLink{Repository: repo}
				th, stop := waitEngine(t, "engine-1", cord, clk, broker,
					&annCollector{}, p)

				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)
				settledOut(t, h)

				if restart {
					crash(cord, stop)
					clk.Advance(time.Hour)

					broker = membroker.New()
					th, _ = waitEngine(t, "engine-2", repo, clk, broker,
						&annCollector{}, p)

					var ok bool

					require.Eventually(t, func() bool {
						h, ok = th.Instance(h.ID())

						return ok
					}, 5*time.Second, 5*time.Millisecond)
					settledOut(t, h)
				}

				raise(th, clk, broker)

				st, err := h.WaitCompletion(shortCtx(t))
				require.NoError(t, err)
				require.Equal(t, thresher.StateCompleted, st)
				require.Zero(t, h.OpenIncidents())
				require.EqualValues(t, 1, timed.Load()+told.Load())
				require.Equal(t, name == "timer", timed.Load() == 1)
				require.Zero(t, thresher.HeldSubscriptions(th))
				require.Zero(t, thresher.HeldWaits(th))
			})
		}
	}
}

type gatewayArm struct {
	def  flow.EventDefinition
	lane *atomic.Int32
}

// gatewayProc builds start → an Event-Based Gateway → its arms → their lanes.
func gatewayProc(
	t *testing.T, key string, arms map[string]gatewayArm,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	gate, err := gateways.NewEventBasedGateway(
		gateways.WithDirection(gateways.Diverging), foundation.WithID(key+"-gate"))
	require.NoError(t, err)
	require.NoError(t, p.Add(start))
	require.NoError(t, p.Add(gate))
	link(t, start, gate)

	for n, a := range arms {
		c, err := events.NewIntermediateCatchEvent(n, a.def,
			foundation.WithID(key+"-"+n))
		require.NoError(t, err)

		ln := countingTask(t, key+"-"+n+"-lane", a.lane, nil)

		end, err := events.NewEndEvent("end", foundation.WithID(key+"-"+n+"-end"))
		require.NoError(t, err)

		for _, e := range []flow.Element{c, ln, end} {
			require.NoError(t, p.Add(e))
		}

		link(t, gate, c)
		link(t, c, ln)
		link(t, ln, end)
	}

	return p
}

// T-9: two timer arms, the earlier one wins, after a restart too.
func TestTheEarlierOfTwoTimerArmsWins(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint(restart), func(t *testing.T) {
			var early, late atomic.Int32

			p := gatewayProc(t, "wt", map[string]gatewayArm{
				"early": {timerAt(t, dehydrationEpoch.Add(4*time.Hour)), &early},
				"late":  {timerAt(t, dehydrationEpoch.Add(9*time.Hour)), &late},
			})
			repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
			cord := &storeLink{Repository: repo}
			th, stop := waitEngine(t, "engine-1", cord, clk, membroker.New(),
				&annCollector{}, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			settledOut(t, h)

			if restart {
				crash(cord, stop)
				clk.Advance(time.Hour)
				th, _ = waitEngine(t, "engine-2", repo, clk, membroker.New(),
					&annCollector{}, p)
				require.Eventually(t, func() bool {
					h2, ok := th.Instance(h.ID())
					if ok {
						h = h2
					}

					return ok
				}, 5*time.Second, 5*time.Millisecond)
				settledOut(t, h)
			}

			clk.Advance(5 * time.Hour)

			st, err := h.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateCompleted, st)
			require.EqualValues(t, 1, early.Load())
			require.Zero(t, late.Load())
		})
	}
}

// T-10: a boundary over a step whose failure is an open incident goes on guarding it,
// in memory, out of it and after a restart.
func TestABoundaryGuardsAnOpenIncident(t *testing.T) {
	for _, interrupting := range []bool{true, false} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("interrupting=%v/restart=%v", interrupting, restart),
				func(t *testing.T) {
					var (
						lane, runs atomic.Int32
						broken     atomic.Bool
					)

					broken.Store(true)

					host := countingTask(t, "wi-step", &runs, func() error {
						if broken.Load() {
							return errors.New("the step fails")
						}

						return nil
					})
					p := guarded(t, "wi", host.(flow.ActivityNode),
						timerAt(t, dehydrationEpoch.Add(3*time.Hour)), interrupting,
						&lane, nil)
					repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
					cord := &storeLink{Repository: repo}
					th, stop := waitEngine(t, "engine-1", cord, clk,
						membroker.New(), &annCollector{}, p)
					h := startParkedOnIncident(t, th, p)

					if restart {
						crash(cord, stop)
						clk.Advance(time.Hour)
						th, _ = waitEngine(t, "engine-2", repo, clk,
							membroker.New(), &annCollector{}, p)
						require.Eventually(t, func() bool {
							h2, ok := th.Instance(h.ID())
							if ok {
								h = h2
							}

							return ok && h.OpenIncidents() == 1 &&
								thresher.LoopEnded(h)
						}, 5*time.Second, 5*time.Millisecond)
					}

					clk.Advance(3 * time.Hour)
					laneRuns(t, &lane, 1)

					if !interrupting {
						require.Eventually(t, func() bool {
							return h.OpenIncidents() == 1 && thresher.LoopEnded(h)
						}, 5*time.Second, 5*time.Millisecond)
						broken.Store(false)
						require.NoError(t, h.RetryIncident(shortCtx(t),
							h.Incidents()[0].ID))
					}

					st, err := h.WaitCompletion(shortCtx(t))
					require.NoError(t, err)
					require.Equal(t, thresher.StateCompleted, st)
					require.Zero(t, h.OpenIncidents())
					require.EqualValues(t, 1, lane.Load())
				})
		}
	}
}

// T-11: a retry takes the boundaries of the failed step over, with their holds.
func TestARetryKeepsTheBoundary(t *testing.T) {
	for _, bySignal := range []bool{false, true} {
		t.Run(fmt.Sprintf("signal=%v", bySignal), func(t *testing.T) {
			var (
				lane, runs atomic.Int32
				broken     atomic.Bool
			)

			broken.Store(true)

			gate := make(chan struct{})
			host := countingTask(t, "wk-step", &runs, func() error {
				if broken.Load() {
					return errors.New("the step fails")
				}

				<-gate

				return nil
			})

			def := timerAt(t, dehydrationEpoch.Add(3*time.Hour))
			if bySignal {
				def = sigDef(t, "nudge")
			}

			p := guarded(t, "wk", host.(flow.ActivityNode), def, false, &lane, nil)
			clk := clocktest.New(dehydrationEpoch)
			th, _ := waitEngine(t, "engine-wk", memrepo.New(), clk,
				membroker.New(), &annCollector{}, p)
			h := startParkedOnIncident(t, th, p)

			broken.Store(false)
			require.NoError(t, h.RetryIncident(shortCtx(t), h.Incidents()[0].ID))
			require.Eventually(t, func() bool { return runs.Load() == 2 },
				5*time.Second, 5*time.Millisecond)

			clk.Advance(4 * time.Hour)

			if bySignal {
				require.NoError(t, th.PropagateEvent(context.Background(),
					sigDef(t, "nudge")))
			}

			laneRuns(t, &lane, 1)
			close(gate)

			st, err := h.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateCompleted, st)
			require.Zero(t, thresher.HeldSubscriptions(th),
				"the hold went with the boundary")
		})
	}
}

// T-12: nobody holds the start of an Event Sub-Process, so the instance stays in
// memory as long as one is armed.
func TestAnArmedEventSubProcessKeepsTheInstance(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("over an incident=%v", fails), func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var handled, runs atomic.Int32

			p, err := process.New("ws", foundation.WithID("ws"))
			require.NoError(t, err)

			start, err := events.NewStartEvent("start",
				foundation.WithID("ws-start"))
			require.NoError(t, err)

			step := humanNode(t, "ws-task")
			if fails {
				step = countingTask(t, "ws-task", &runs, func() error {
					return errors.New("the step fails")
				})
			}

			end, err := events.NewEndEvent("end", foundation.WithID("ws-end"))
			require.NoError(t, err)

			esp, err := activities.NewSubProcess("handler",
				activities.WithTriggeredByEvent(), foundation.WithID("ws-esp"))
			require.NoError(t, err)

			onSig, err := events.NewStartEvent("on-signal",
				events.WithSignalTrigger(
					sigDef(t, "abort")),
				events.WithInterrupting(), foundation.WithID("ws-on"))
			require.NoError(t, err)

			act := countingTask(t, "ws-act", &handled, nil)

			espEnd, err := events.NewEndEvent("esp-end",
				foundation.WithID("ws-esp-end"))
			require.NoError(t, err)

			for _, e := range []flow.Element{onSig, act, espEnd} {
				require.NoError(t, esp.Add(e))
			}

			link(t, onSig, act)
			link(t, act, espEnd)

			for _, e := range []flow.Element{start, step, end, esp} {
				require.NoError(t, p.Add(e))
			}

			link(t, start, step)
			link(t, step, end)

			dist := &annCollector{}
			th, _ := waitEngine(t, "engine-ws", memrepo.New(),
				clocktest.New(dehydrationEpoch), membroker.New(), dist, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return dist.count()+h.OpenIncidents() == 1
			}, 5*time.Second, 5*time.Millisecond)
			require.Never(t, func() bool { return thresher.LoopEnded(h) },
				60*time.Millisecond, 10*time.Millisecond)

			require.NoError(t, th.PropagateEvent(context.Background(),
				sigDef(t, "abort")))

			_, err = h.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.EqualValues(t, 1, handled.Load())
		})
	}
}

// T-4: the deadline passes while the instance leaves memory.
func TestADeadlineMeetsTheLastSave(t *testing.T) {
	var lane atomic.Int32

	repo := &slowLastSave{
		Repository: memrepo.New(),
		reached:    make(chan struct{}), goOn: make(chan struct{}),
	}
	p := guarded(t, "wl", humanNode(t, "wl-task").(flow.ActivityNode),
		timerAt(t, dehydrationEpoch.Add(2*time.Hour)), true, &lane, nil)
	clk := clocktest.New(dehydrationEpoch)
	th, _ := waitEngine(t, "engine-wl", repo, clk, membroker.New(),
		&annCollector{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	<-repo.reached
	clk.Advance(3 * time.Hour)
	require.Never(t, func() bool { return lane.Load() > 0 },
		60*time.Millisecond, 10*time.Millisecond)

	close(repo.goOn)
	completeByTime(t, h, clk)
	require.EqualValues(t, 1, lane.Load())
}

// T-13: an incident inside a Sub-Process is over when the Sub-Process is canceled,
// by its boundary or by a Terminate End Event of its own.
func TestACanceledSubProcessTakesItsIncidents(t *testing.T) {
	for _, terminate := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminate=%v", terminate), func(t *testing.T) {
			require.NoError(t, data.CreateDefaultStates())

			var lane, runs, beside atomic.Int32

			gate := make(chan struct{})

			sub, err := activities.NewSubProcess("sub", foundation.WithID("wc-sub"))
			require.NoError(t, err)

			inStart, err := events.NewStartEvent("in", foundation.WithID("wc-in"))
			require.NoError(t, err)

			bad := countingTask(t, "wc-bad", &runs, func() error {
				return errors.New("the step fails")
			})
			busy := countingTask(t, "wc-busy", &beside, func() error {
				<-gate

				return nil
			})

			badEnd, err := events.NewEndEvent("bad-end",
				foundation.WithID("wc-bad-end"))
			require.NoError(t, err)

			term, err := events.NewTerminateEventDefinition()
			require.NoError(t, err)

			stopEnd, err := events.NewEndEvent("stop",
				events.WithTerminateTrigger(term), foundation.WithID("wc-stop"))
			require.NoError(t, err)

			for _, e := range []flow.Element{inStart, bad, busy, badEnd, stopEnd} {
				require.NoError(t, sub.Add(e))
			}

			link(t, inStart, bad)
			link(t, inStart, busy)
			link(t, bad, badEnd)
			link(t, busy, stopEnd)

			p := guarded(t, "wc", sub, timerAt(t, dehydrationEpoch.Add(2*time.Hour)),
				true, &lane, nil)
			clk := clocktest.New(dehydrationEpoch)
			th, _ := waitEngine(t, "engine-wc", memrepo.New(), clk,
				membroker.New(), &annCollector{}, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return h.OpenIncidents() == 1 && beside.Load() == 1
			}, 5*time.Second, 5*time.Millisecond)

			if !terminate {
				clk.Advance(3 * time.Hour)
				laneRuns(t, &lane, 1)
			}

			close(gate)

			st, err := h.WaitCompletion(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateCompleted, st)
			require.Zero(t, h.OpenIncidents())
			require.Equal(t, terminate, lane.Load() == 0)
		})
	}
}

// T-14: a deadline is recorded for the wait it belongs to, and not for the next one.
func TestADeadlineEndsWithItsWait(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("we", foundation.WithID("we"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID("we-start"))
	require.NoError(t, err)

	soon, later := dehydrationEpoch.Add(10*time.Minute),
		dehydrationEpoch.Add(5*time.Hour)

	first, err := events.NewIntermediateCatchEvent("first", timerAt(t, soon),
		foundation.WithID("we-first"))
	require.NoError(t, err)

	second, err := events.NewIntermediateCatchEvent("second", timerAt(t, later),
		foundation.WithID("we-second"))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", foundation.WithID("we-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, first, second, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, first)
	link(t, first, second)
	link(t, second, end)

	repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
	th, _ := waitEngine(t, "engine-we", repo, clk, membroker.New(),
		&annCollector{}, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		if h.State() != thresher.StateDehydrated {
			clk.Advance(time.Minute)
		}

		return h.State() == thresher.StateDehydrated && thresher.LoopEnded(h)
	}, 5*time.Second, 5*time.Millisecond)

	rec, ok, err := repo.Load(context.Background(), h.ID())
	require.NoError(t, err)
	require.True(t, ok)

	doc, err := checkpoint.Unmarshal(rec.Payload)
	require.NoError(t, err)
	require.Len(t, doc.Tracks, 1)
	require.Empty(t, doc.Tracks[0].Timers)
	require.True(t, later.Equal(doc.Tracks[0].Timer.Deadline))
}

// T-15: whatever ends an instance with an open incident takes the holds of the
// boundary over it.
func TestTheEndTakesTheHoldsOfAnIncident(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			var lane, runs atomic.Int32

			host := countingTask(t, "te-step", &runs, func() error {
				return errors.New("the step fails")
			})
			p := guarded(t, "te", host.(flow.ActivityNode), sigDef(t, "te-sig"),
				true, &lane, nil)
			repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
			cord := &storeLink{Repository: repo}
			th, stop := waitEngine(t, "engine-1", cord, clk, membroker.New(),
				&annCollector{}, p)
			h := startParkedOnIncident(t, th, p)

			if restart {
				crash(cord, stop)
				clk.Advance(time.Hour)

				th, _ = waitEngine(t, "engine-2", repo, clk, membroker.New(),
					&annCollector{}, p)
				require.Eventually(t, func() bool {
					h2, ok := th.Instance(h.ID())
					if ok {
						h = h2
					}

					return ok && h.OpenIncidents() == 1 && thresher.LoopEnded(h)
				}, 5*time.Second, 5*time.Millisecond)
			}

			require.Equal(t, 1, thresher.HeldSubscriptions(th))

			st, err := h.Cancel(shortCtx(t))
			require.NoError(t, err)
			require.Equal(t, thresher.StateTerminated, st)
			require.Zero(t, thresher.HeldSubscriptions(th))
			require.Zero(t, lane.Load())
		})
	}
}
