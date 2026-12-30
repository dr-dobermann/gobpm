package instance

import (
	"context"
	"maps"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

const (
	joinWait = 3 * time.Second
	joinTick = time.Millisecond
)

// joinKinds builds a converging gateway of every kind; the number of a complex one is its
// threshold.
var joinKinds = map[string]func(opts ...options.Option) (flow.Element, error){
	"parallel": func(opts ...options.Option) (flow.Element, error) {
		return gateways.NewParallelGateway(opts...)
	},
	"inclusive": func(opts ...options.Option) (flow.Element, error) {
		return gateways.NewInclusiveGateway(opts...)
	},
	"complex 1": func(opts ...options.Option) (flow.Element, error) {
		return gateways.NewComplexGateway(
			append(opts, gateways.WithActivationThreshold(1))...)
	},
	"complex 2": func(opts ...options.Option) (flow.Element, error) {
		return gateways.NewComplexGateway(
			append(opts, gateways.WithActivationThreshold(2))...)
	},
}

// bothBranches are the joins that need a token on each of two flows.
var bothBranches = []string{"parallel", "inclusive", "complex 2"}

func newJoin(t *testing.T, kind string) flow.Element {
	t.Helper()

	j, err := joinKinds[kind](
		foundation.WithID("join"), gateways.WithDirection(gateways.Converging))
	require.NoError(t, err)

	return j
}

// elementAdder is a process or a Sub-Process.
type elementAdder interface{ Add(flow.Element) error }

// wire adds the elements of the flows to the container and links them.
func wire(t *testing.T, c elementAdder, flows ...[2]flow.Element) {
	t.Helper()

	added := map[string]bool{}

	for _, f := range flows {
		for _, e := range f {
			if !added[e.ID()] {
				added[e.ID()] = true
				require.NoError(t, c.Add(e))
			}
		}
	}

	linkAll(t, flows...)
}

// heldCalls counts the calls of a task and holds some of them, by their number from 1,
// until the test closes the channel.
type heldCalls struct {
	hold  map[int32]chan struct{}
	calls atomic.Int32
	mu    sync.Mutex
	iters map[int]int // calls by loopCounter, noIteration for a call outside
}

func holdCalls(nn ...int32) *heldCalls {
	h := &heldCalls{hold: map[int32]chan struct{}{}}
	for _, n := range nn {
		h.hold[n] = make(chan struct{})
	}

	return h
}

func (h *heldCalls) release(n int32) { close(h.hold[n]) }

const noIteration = -1

func (h *heldCalls) count(ctx context.Context, r service.DataReader) {
	iter := noIteration

	if d, err := r.GetData("loopCounter"); err == nil {
		if n, ok := d.Value().Get(ctx).(int); ok {
			iter = n
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.iters == nil {
		h.iters = map[int]int{}
	}

	h.iters[iter]++
}

// perIteration tells how many calls every iteration has made.
func (h *heldCalls) perIteration() map[int]int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return maps.Clone(h.iters)
}

// oncePerIteration is one call of each of n iterations.
func oncePerIteration(n int) map[int]int {
	m := map[int]int{}
	for i := range n {
		m[i] = 1
	}

	return m
}

func (h *heldCalls) op(t *testing.T, name string) service.Operation {
	t.Helper()

	op, err := gooper.New(name,
		func(ctx context.Context, r service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			h.count(ctx, r)

			if ch, held := h.hold[h.calls.Add(1)]; held {
				select {
				case <-ch:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			return nil, nil
		})
	require.NoError(t, err)

	return op
}

func (h *heldCalls) task(t *testing.T, name string) *activities.ServiceTask {
	t.Helper()

	st, err := activities.NewServiceTask(name, h.op(t, name),
		activities.WithoutParams(), foundation.WithID(name))
	require.NoError(t, err)

	return st
}

func startEvent(t *testing.T, name string) flow.Element {
	t.Helper()

	e, err := events.NewStartEvent(name)
	require.NoError(t, err)

	return e
}

func endEvent(t *testing.T, name string, opts ...options.Option) flow.Element {
	t.Helper()

	e, err := events.NewEndEvent(name, opts...)
	require.NoError(t, err)

	return e
}

func fork(t *testing.T) flow.Element {
	t.Helper()

	g, err := gateways.NewParallelGateway()
	require.NoError(t, err)

	return g
}

// joinCond is a condition over what the test decides.
func joinCond(f func(ctx context.Context, ds data.Source) bool) data.FormalExpression {
	return goexpr.Must(nil,
		data.MustItemDefinition(values.NewVariable(false)),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			return values.NewVariable(f(ctx, ds)), nil
		})
}

// linkIf links two nodes by a conditional flow.
func linkIf(
	t *testing.T, src, trg flow.Element, cond data.FormalExpression,
) {
	t.Helper()

	_, err := flow.Link(src.(flow.SequenceSource), trg.(flow.SequenceTarget),
		flow.WithCondition(cond))
	require.NoError(t, err)
}

// iterationOf reads the loopCounter that is visible in ds, -1 if there is none.
func iterationOf(ctx context.Context, ds data.Source) int {
	d, err := ds.Find(ctx, "loopCounter")
	if err != nil {
		return -1
	}

	n, ok := d.Value().Get(ctx).(int)
	if !ok {
		return -1
	}

	return n
}

func parallelMI(
	t *testing.T, n int, opts ...activities.MultiInstanceOption,
) options.Option {
	t.Helper()

	mi, err := activities.NewMultiInstance(
		append(opts, activities.WithCardinality(cardExpr(t, n)))...)
	require.NoError(t, err)

	return activities.WithLoop(mi)
}

func loopTimes(t *testing.T, n int) options.Option {
	t.Helper()

	sl, err := activities.NewStandardLoop(loopCondLt(t, n))
	require.NoError(t, err)

	return activities.WithLoop(sl)
}

// inProcess wraps a node into a process start → node → end.
func inProcess(t *testing.T, node flow.Element) *process.Process {
	t.Helper()

	p, err := process.New("joins")
	require.NoError(t, err)

	wire(t, p,
		[2]flow.Element{startEvent(t, "p-start"), node},
		[2]flow.Element{node, endEvent(t, "p-end")})

	return p
}

// startJoins runs an instance of the process and returns it with the producer that has
// its event handlers.
func startJoins(
	t *testing.T, p *process.Process, opts ...Option,
) (*Instance, *capturingProducer) {
	t.Helper()

	s, err := snapshot.New(p)
	require.NoError(t, err)

	cp := &capturingProducer{procs: map[string]eventproc.EventProcessor{}}
	inst, err := New(s, scope.EmptyDataPath, cpRuntime(t), cp, nil, opts...)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst, cp
}

func requireJoinsCompleted(t *testing.T, inst *Instance) {
	t.Helper()

	select {
	case <-inst.Done():
	case <-time.After(joinWait):
		t.Fatal("the instance hangs")
	}

	require.NoError(t, inst.LastErr())
	require.Equal(t, Completed, inst.State())
}

// atJoin counts the tokens that wait at the node "join".
func atJoin(inst *Instance) int {
	snap := inst.tracksSnap.Load()
	if snap == nil {
		return 0
	}

	n := 0

	for _, t := range *snap {
		if t.inState(TrackAwaitingMerge, TrackAwaitSync) &&
			t.currentStep().node.ID() == "join" {
			n++
		}
	}

	return n
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, joinWait, joinTick, what)
}

// stays checks that a counter keeps its value for a while.
func stays(t *testing.T, what string, n int32, h *heldCalls) {
	t.Helper()
	require.Never(t, func() bool { return h.calls.Load() != n },
		30*time.Millisecond, joinTick, what)
}

// FIX-059 T-1: every iteration passes the join of its body.
func TestEveryIterationPassesItsJoin(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for kind := range joinKinds {
		for iter, loop := range map[string]func() options.Option{
			"standard loop": func() options.Option {
				return loopTimes(t, 3)
			},
			"sequential": func() options.Option {
				return parallelMI(t, 3, activities.WithSequential())
			},
			"parallel": func() options.Option {
				return parallelMI(t, 3)
			},
		} {
			t.Run(kind+", "+iter, func(t *testing.T) {
				after := holdCalls()
				inst, _ := startJoins(t,
					inProcess(t, forkAndJoin(t, kind, loop(),
						holdCalls(), holdCalls(), after)))

				requireJoinsCompleted(t, inst)
				require.Equal(t, oncePerIteration(3), after.perIteration())
			})
		}
	}
}

// forkAndJoin is a Sub-Process: start → fork → a, b → join → after → end.
func forkAndJoin(
	t *testing.T, kind string, loop options.Option,
	a, b, after *heldCalls,
) flow.Element {
	t.Helper()

	sub, err := activities.NewSubProcess("body", loop)
	require.NoError(t, err)

	split, join := fork(t), newJoin(t, kind)
	ta, tb, tAfter := a.task(t, "a"), b.task(t, "b"), after.task(t, "after")

	wire(t, sub,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, ta},
		[2]flow.Element{split, tb},
		[2]flow.Element{ta, join},
		[2]flow.Element{tb, join},
		[2]flow.Element{join, tAfter},
		[2]flow.Element{tAfter, endEvent(t, "e")})

	return sub
}

// FIX-059 T-2: an iteration doesn't wait for a branch of its neighbour.
func TestAJoinWaitsForItsOwnIteration(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	sub, err := activities.NewSubProcess("body", parallelMI(t, 2))
	require.NoError(t, err)

	split, err := gateways.NewInclusiveGateway()
	require.NoError(t, err)

	a, b, after := holdCalls(), holdCalls(1), holdCalls()
	join := newJoin(t, "inclusive")
	ta, tb, tAfter := a.task(t, "a"), b.task(t, "b"), after.task(t, "after")

	wire(t, sub,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{ta, join},
		[2]flow.Element{tb, join},
		[2]flow.Element{join, tAfter},
		[2]flow.Element{tAfter, endEvent(t, "e")})
	linkIf(t, split, ta, joinCond(
		func(context.Context, data.Source) bool { return true }))
	linkIf(t, split, tb, joinCond(func(ctx context.Context, ds data.Source) bool {
		return iterationOf(ctx, ds) == 1
	}))

	inst, _ := startJoins(t, inProcess(t, sub))

	eventually(t, "iteration 0 has passed its join, 1 waits in b", func() bool {
		return after.calls.Load() == 1 && b.calls.Load() == 1 && atJoin(inst) == 1
	})
	stays(t, "iteration 1 waits for its own branch", 1, after)
	require.Equal(t, map[int]int{0: 1}, after.perIteration())

	b.release(1)
	requireJoinsCompleted(t, inst)
	require.Equal(t, oncePerIteration(2), after.perIteration())
}

// FIX-059 T-3: a pass that has ended early leaves nothing at the join. In the next pass
// the other branch comes first, so an arrival left behind would fire the join.
func TestAnEndedPassLeavesNothingAtTheJoin(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for _, kind := range bothBranches {
		t.Run(kind+", terminate", func(t *testing.T) {
			sub, err := activities.NewSubProcess("body", loopTimes(t, 2))
			require.NoError(t, err)

			ted, err := events.NewTerminateEventDefinition()
			require.NoError(t, err)

			// a of pass 0 arrives, then b terminates the pass; in pass 1 b
			// arrives and a is held
			a, b, after := holdCalls(2), holdCalls(1), holdCalls()
			ta, tb, tAfter := a.task(t, "a"), b.task(t, "b"), after.task(t, "after")
			split, join := fork(t), newJoin(t, kind)
			term := endEvent(t, "term", events.WithTerminateTrigger(ted))

			xor, err := gateways.NewExclusiveGateway()
			require.NoError(t, err)

			wire(t, sub,
				[2]flow.Element{startEvent(t, "s"), split},
				[2]flow.Element{split, ta},
				[2]flow.Element{split, tb},
				[2]flow.Element{ta, join},
				[2]flow.Element{tb, xor},
				[2]flow.Element{join, tAfter},
				[2]flow.Element{tAfter, endEvent(t, "e")})
			require.NoError(t, sub.Add(term))

			inPass := func(n int) data.FormalExpression {
				return joinCond(func(ctx context.Context, ds data.Source) bool {
					return iterationOf(ctx, ds) == n
				})
			}
			linkIf(t, xor, term, inPass(0))
			linkIf(t, xor, join, inPass(1))

			inst, _ := startJoins(t, inProcess(t, sub))

			eventually(t, "a of pass 0 waits at the join",
				func() bool { return atJoin(inst) == 1 && b.calls.Load() == 1 })
			b.release(1)

			eventually(t, "both branches of pass 1 run",
				func() bool { return a.calls.Load() == 2 && b.calls.Load() == 2 })
			stays(t, "pass 1 waits for its own a", 0, after)

			a.release(2)
			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 1, after.calls.Load())
		})

		t.Run(kind+", completion condition", func(t *testing.T) {
			// two passes of an outer loop, each with two parallel iterations. In
			// pass 0 the first iteration that ends cancels the other one, which has
			// its a at the join.
			var pass atomic.Int32

			inner, err := activities.NewSubProcess("body", parallelMI(t, 2,
				activities.WithCompletionCondition(joinCond(
					func(context.Context, data.Source) bool {
						return pass.Load() == 0
					}))))
			require.NoError(t, err)

			// the branches are told apart by iteration and pass
			held := map[string]chan struct{}{
				"b, pass 0, iteration 0": make(chan struct{}),
				"b, pass 0, iteration 1": make(chan struct{}),
				"a, pass 1, iteration 1": make(chan struct{}),
			}
			branch := func(name string) flow.Element {
				op, err := gooper.New(name, func(ctx context.Context,
					r service.DataReader, _ *data.ItemDefinition,
				) (*data.ItemDefinition, error) {
					d, err := r.GetData("loopCounter")
					if err != nil {
						return nil, err
					}

					n, _ := d.Value().Get(ctx).(int)
					key := name + ", pass " + strconv.Itoa(int(pass.Load())) +
						", iteration " + strconv.Itoa(n)

					if ch, ok := held[key]; ok {
						select {
						case <-ch:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}

					return nil, nil
				})
				require.NoError(t, err)

				st, err := activities.NewServiceTask(name, op,
					activities.WithoutParams())
				require.NoError(t, err)

				return st
			}

			after, next := holdCalls(), holdCalls(1)
			ta, tb, tAfter := branch("a"), branch("b"), after.task(t, "after")
			split, join := fork(t), newJoin(t, kind)

			wire(t, inner,
				[2]flow.Element{startEvent(t, "s"), split},
				[2]flow.Element{split, ta},
				[2]flow.Element{split, tb},
				[2]flow.Element{ta, join},
				[2]flow.Element{tb, join},
				[2]flow.Element{join, tAfter},
				[2]flow.Element{tAfter, endEvent(t, "e")})

			outer, err := activities.NewSubProcess("outer", loopTimes(t, 2))
			require.NoError(t, err)

			tNext := next.task(t, "next")
			wire(t, outer,
				[2]flow.Element{startEvent(t, "os"), inner},
				[2]flow.Element{inner, tNext},
				[2]flow.Element{tNext, endEvent(t, "oe")})

			inst, _ := startJoins(t, inProcess(t, outer))

			eventually(t, "a of both iterations waits at the join",
				func() bool { return atJoin(inst) == 2 })
			close(held["b, pass 0, iteration 0"])

			eventually(t, "iteration 0 has ended pass 0",
				func() bool { return next.calls.Load() == 1 })
			require.EqualValues(t, 1, after.calls.Load())
			pass.Store(1)
			next.release(1)

			eventually(t, "iteration 0 of pass 1 has passed its join",
				func() bool { return after.calls.Load() >= 2 })
			stays(t, "iteration 1 waits for its own a", 2, after)

			close(held["a, pass 1, iteration 1"])
			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 3, after.calls.Load())
		})
	}
}

// joinLoop is a loop state over an instance whose Sub-Process "body" has a join, and the
// two flows that lead to it.
func joinLoop(
	t *testing.T, kind string,
) (ls *loopState, join flow.Node, flows []*flow.SequenceFlow) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p := inProcess(t, forkAndJoin(t, kind, loopTimes(t, 2),
		holdCalls(), holdCalls(), holdCalls()))
	inst := newDiamondInstance(t, p)

	join, ok := inst.nodeByID("join")
	require.True(t, ok)

	return newLoopState(inst), join, join.Incoming()
}

// arriveAt records the arrival of a track as its goroutine does, and reports whether the
// join has both of its branches.
func arriveAt(
	t *testing.T, ls *loopState, join flow.Node, f *flow.SequenceFlow, tr *track,
) bool {
	t.Helper()

	switch j := join.(type) {
	case exec.SynchronizingJoin:
		complete, _, err := j.Arrive(tr.scopeID, f.ID(), tr.ID())
		require.NoError(t, err)

		return complete

	case exec.ActivationJoin:
		_, err := j.Record(tr.scopeID, f.ID(), tr.ID())
		require.NoError(t, err)

		dec, err := j.Recheck(tr.scopeID,
			ls.inst.guardEval(t.Context(), ls.inst.sc.root),
			fixedFlowChecker{occupied: map[string]bool{
				join.Incoming()[0].Source().ID(): true,
				join.Incoming()[1].Source().ID(): true,
			}})
		require.NoError(t, err)

		return dec.Fired
	}

	t.Fatal("not a join")

	return false
}

// runningAt puts a track that runs at node into the scope at path.
func runningAt(
	t *testing.T, ls *loopState, node flow.Node, path scope.DataPath,
) *track {
	t.Helper()

	tr, err := newTrack(node, ls.inst, nil)
	require.NoError(t, err)

	tr.scopePath = path
	tr.scopeID = ls.runIDOf(path)
	tr.running = true
	ls.inst.tracks[tr.ID()] = tr
	ls.position[tr.ID()] = node
	ls.active++

	return tr
}

// lateArrival lets a canceled track go on to the join, as its goroutine does if it has not
// seen the cancel yet.
func lateArrival(t *testing.T, tr *track, f *flow.SequenceFlow) {
	t.Helper()

	step := tr.currentStep()
	step.inFlow = f

	goesOn, err := tr.synchronize(step)
	require.NoError(t, err)
	require.False(t, goesOn)
	require.True(t, tr.inState(TrackCanceled))
}

// FIX-059 T-4: a token that reaches the join after its scope was canceled leaves nothing
// there, for the next pass on the same path or for its own.
func TestALateArrivalOfACanceledScope(t *testing.T) {
	for _, kind := range bothBranches {
		t.Run(kind, func(t *testing.T) {
			ls, join, ff := joinLoop(t, kind)

			path, err := ls.inst.sc.root.Append("sp-body")
			require.NoError(t, err)

			host := runningAt(t, ls, join, ls.inst.sc.root)
			open := func() {
				require.NoError(t, ls.inst.sc.plane.OpenScope(path))
				ls.openScope(path, &scopeEntry{host: host, node: join, active: 1})
			}

			open()
			late := runningAt(t, ls, join, path)
			ls.cancelScope(t.Context(), path, observability.PhaseCanceled)
			open()
			lateArrival(t, late, ff[0])

			next := runningAt(t, ls, join, path)
			require.NotEqual(t, late.scopeID, next.scopeID)

			same := &track{
				BaseElement: *foundation.MustBaseElement(), scopeID: late.scopeID,
			}
			for _, tr := range []*track{next, same} {
				require.False(t, arriveAt(t, ls, join, ff[1], tr),
					"the late token isn't a branch")
			}
		})
	}
}

// FIX-059 T-4: a canceled token of a scope that goes on is taken back from the join, or
// doesn't get there, and it doesn't stay in the positions.
func TestAnInterruptedTokenIsTakenBack(t *testing.T) {
	for _, kind := range bothBranches {
		for name, cancel := range map[string]func(t *testing.T, ls *loopState,
			join flow.Node, f *flow.SequenceFlow, tr *track){
			"it waits": func(t *testing.T, ls *loopState,
				join flow.Node, f *flow.SequenceFlow, tr *track) {
				require.False(t, arriveAt(t, ls, join, f, tr))
				tr.updateState(TrackAwaitingMerge)
				tr.running = false
				ls.parked[tr.ID()] = join
				ls.interrupt(tr)
				require.Empty(t, ls.parked)
			},
			"it has arrived, and the loop hears of it later": func(
				t *testing.T, ls *loopState,
				join flow.Node, f *flow.SequenceFlow, tr *track) {
				require.False(t, arriveAt(t, ls, join, f, tr))
				tr.updateState(TrackAwaitingMerge)
				ls.interrupt(tr)
				ls.apply(t.Context(), trackEvent{kind: evAwaiting, track: tr})
			},
			"it arrives after the cancel": func(t *testing.T, ls *loopState,
				_ flow.Node, f *flow.SequenceFlow, tr *track) {
				ls.interrupt(tr)
				lateArrival(t, tr, f)
				ls.apply(t.Context(), trackEvent{kind: evEnded, track: tr})
			},
		} {
			t.Run(kind+", "+name, func(t *testing.T) {
				ls, join, ff := joinLoop(t, kind)
				root := ls.inst.sc.root
				tr := runningAt(t, ls, join, root)
				cancel(t, ls, join, ff[0], tr)

				require.Empty(t, ls.position)
				require.True(t, tr.inState(TrackCanceled))

				next := runningAt(t, ls, join, root)
				require.False(t, arriveAt(t, ls, join, ff[1], next),
					"the canceled token isn't a branch")
			})
		}
	}
}

// FIX-059 T-13: a scope that completes ends only its own leftovers, and an interrupted
// token without a goroutine leaves the positions at once.
func TestOnlyTheLeftoversOfTheScopeEnd(t *testing.T) {
	ls, join, _ := joinLoop(t, "parallel")
	host := runningAt(t, ls, join, ls.inst.sc.root)
	left := map[string]*track{}

	for _, seg := range []string{"one", "two"} {
		path, err := ls.inst.sc.root.Append(seg)
		require.NoError(t, err)
		require.NoError(t, ls.inst.sc.plane.OpenScope(path))

		ls.openScope(path, &scopeEntry{host: host, node: join})
		left[seg] = runningAt(t, ls, join, path)
		left[seg].updateState(TrackAwaitingMerge)
		left[seg].running = false
	}

	one := left["one"].scopePath
	ls.completeScope(t.Context(), one, ls.scopes[one])

	require.True(t, left["one"].inState(TrackCanceled))
	require.NotContains(t, ls.position, left["one"].ID())
	require.True(t, left["two"].inState(TrackAwaitingMerge))
	require.Contains(t, ls.position, left["two"].ID())

	ls.interrupt(left["two"])
	require.NotContains(t, ls.position, left["two"].ID())
}

// FIX-059 T-4: a join forgets a run of a scope, however the scope ends. Otherwise the
// states of all passes would stay until the end of the instance.
func TestAJoinForgetsAnEndedScope(t *testing.T) {
	for name, end := range map[string]func(
		ls *loopState, path scope.DataPath, entry *scopeEntry){
		"completed": func(ls *loopState, path scope.DataPath, entry *scopeEntry) {
			ls.completeScope(context.Background(), path, entry)
		},
		"canceled": func(ls *loopState, path scope.DataPath, _ *scopeEntry) {
			ls.cancelScope(context.Background(), path, observability.PhaseCanceled)
		},
		"interrupted": func(ls *loopState, _ scope.DataPath, _ *scopeEntry) {
			ls.interruptScopeSiblings(context.Background(),
				ls.inst.sc.root, "handler", "/handler")
		},
		"instance over": func(ls *loopState, _ scope.DataPath, _ *scopeEntry) {
			ls.forget()
		},
	} {
		t.Run(name, func(t *testing.T) {
			ls, join, ff := joinLoop(t, "inclusive")
			host := runningAt(t, ls, join, ls.inst.sc.root)

			path, err := ls.inst.sc.root.Append("sp-body")
			require.NoError(t, err)
			require.NoError(t, ls.inst.sc.plane.OpenScope(path))

			entry := &scopeEntry{host: host, node: join}
			ls.openScope(path, entry)

			a := &track{BaseElement: *foundation.MustBaseElement(), scopeID: entry.runID}
			b := &track{BaseElement: *foundation.MustBaseElement(), scopeID: entry.runID}

			require.False(t, arriveAt(t, ls, join, ff[0], a))
			require.True(t, arriveAt(t, ls, join, ff[1], b))
			end(ls, path, entry)
			require.NotContains(t, ls.scopes, path)

			// a join that had kept the run would know that it has fired
			require.False(t, arriveAt(t, ls, join, ff[0], a))
			require.True(t, arriveAt(t, ls, join, ff[1], b))
		})
	}
}

// A restored failed token holds its place in its own scope, so a join there sees it.
func TestARestoredIncidentIsInItsScope(t *testing.T) {
	ls, join, _ := joinLoop(t, "inclusive")
	host := runningAt(t, ls, join, ls.inst.sc.root)

	path, err := ls.inst.sc.root.Append("sp-body")
	require.NoError(t, err)
	require.NoError(t, ls.inst.sc.plane.OpenScope(path))
	ls.openScope(path, &scopeEntry{host: host, node: join})

	ls.inst.incidents = map[string]*incident{"i": {
		id: "i", nodeID: "a", trackID: "failed",
		state: incidentOpen, scopePath: path,
	}}
	require.NoError(t, ls.adoptRestoredIncidents(t.Context()))

	pos := ls.scopePositions(ls.runIDOf(path))
	require.Len(t, pos, 1)
	require.Equal(t, "a", pos["failed"].ID())
}

// joinHandler is an Event Sub-Process that a signal starts; build wires its body.
func joinHandler(
	t *testing.T, build func(es *activities.SubProcess, start flow.Element),
	opts ...options.Option,
) *activities.SubProcess {
	t.Helper()

	es, err := activities.NewSubProcess("handler", activities.WithTriggeredByEvent())
	require.NoError(t, err)

	sig, err := events.NewSignal("sig",
		data.MustItemDefinition(values.NewVariable(1)))
	require.NoError(t, err)

	start, err := events.NewStartEvent("h-start", append(opts,
		events.WithSignalTrigger(events.MustSignalEventDefinition(sig)))...)
	require.NoError(t, err)

	build(es, start)

	return es
}

// fire starts the handler of the instance n times.
func fire(t *testing.T, cp *capturingProducer, n int) {
	t.Helper()

	var w *scopeHandlerWatch

	eventually(t, "the handler is armed", func() bool {
		w = cp.scopeWatch()

		return w != nil
	})

	for range n {
		require.NoError(t, w.ProcessEvent(t.Context(), w.def))
	}
}

// FIX-059 T-5: an interrupting Event Sub-Process cancels a token that waits at a join, and
// the instance goes on to its end. TestAnInterruptedTokenIsTakenBack proves that the join
// has forgotten the token.
func TestAnInterruptionLeavesTheJoinEmpty(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for _, kind := range bothBranches {
		t.Run(kind, func(t *testing.T) {
			b, after, handled := holdCalls(1), holdCalls(), holdCalls()
			h := joinHandler(t, func(es *activities.SubProcess, start flow.Element) {
				th := handled.task(t, "handle")
				wire(t, es,
					[2]flow.Element{start, th},
					[2]flow.Element{th, endEvent(t, "h-end")})
			})

			once := parallelMI(t, 1, activities.WithSequential())
			body, ok := forkAndJoin(t, kind, once,
				holdCalls(), b, after).(*activities.SubProcess)
			require.True(t, ok)
			require.NoError(t, body.Add(h))

			inst, cp := startJoins(t, inProcess(t, body))

			eventually(t, "a waits at the join", func() bool {
				return atJoin(inst) == 1 && b.calls.Load() == 1
			})
			fire(t, cp, 1)

			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 1, handled.calls.Load())
			require.Zero(t, after.calls.Load())
		})
	}
}

// FIX-059 T-6: two runs of a non-interrupting Event Sub-Process at once have a join each.
func TestRunsOfAHandlerHaveTheirOwnJoins(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for kind := range joinKinds {
		t.Run(kind, func(t *testing.T) {
			b, after, main := holdCalls(1, 2), holdCalls(), holdCalls(1)
			h := joinHandler(t, func(es *activities.SubProcess, start flow.Element) {
				split, join := fork(t), newJoin(t, kind)
				ta, tb := holdCalls().task(t, "a"), b.task(t, "b")
				tAfter := after.task(t, "after")

				wire(t, es,
					[2]flow.Element{start, split},
					[2]flow.Element{split, ta},
					[2]flow.Element{split, tb},
					[2]flow.Element{ta, join},
					[2]flow.Element{tb, join},
					[2]flow.Element{join, tAfter},
					[2]flow.Element{tAfter, endEvent(t, "h-end")})
			}, events.WithNonInterrupting())

			p := inProcess(t, main.task(t, "main"))
			require.NoError(t, p.Add(h))

			inst, cp := startJoins(t, p)
			fire(t, cp, 2)

			eventually(t, "both runs are in b",
				func() bool { return b.calls.Load() == 2 })

			if kind != "complex 1" {
				eventually(t, "a of both runs waits",
					func() bool { return atJoin(inst) == 2 })
				require.Zero(t, after.calls.Load())
			} else {
				eventually(t, "each run has passed its join by a",
					func() bool { return after.calls.Load() == 2 })
			}

			b.release(1)
			b.release(2)
			main.release(1)

			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 2, after.calls.Load())
		})
	}
}

// FIX-059 T-7: a join waits for a branch whose token is inside a nested Sub-Process.
func TestAJoinWaitsForANestedScope(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for _, kind := range []string{"inclusive", "complex 2"} {
		t.Run(kind, func(t *testing.T) {
			inner, after := holdCalls(1), holdCalls()

			nested, err := activities.NewSubProcess("nested")
			require.NoError(t, err)

			ti := inner.task(t, "inner")
			wire(t, nested,
				[2]flow.Element{startEvent(t, "ns"), ti},
				[2]flow.Element{ti, endEvent(t, "ne")})

			p, err := process.New("nested-join")
			require.NoError(t, err)

			split, join := fork(t), newJoin(t, kind)
			ta, tAfter := holdCalls().task(t, "a"), after.task(t, "after")

			wire(t, p,
				[2]flow.Element{startEvent(t, "s"), split},
				[2]flow.Element{split, ta},
				[2]flow.Element{split, nested},
				[2]flow.Element{ta, join},
				[2]flow.Element{nested, join},
				[2]flow.Element{join, tAfter},
				[2]flow.Element{tAfter, endEvent(t, "e")})

			inst, _ := startJoins(t, p)

			eventually(t, "a waits, the nested scope runs", func() bool {
				return atJoin(inst) == 1 && inner.calls.Load() == 1
			})
			stays(t, "the join waits for the nested scope", 0, after)

			inner.release(1)
			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 1, after.calls.Load())
		})
	}
}

// FIX-059 T-11: a guard reads the data of its own iteration.
func TestAGuardReadsItsIteration(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	var seen [2]atomic.Int32

	triple, err := gateways.NewTriple(2, gateways.WithGuard(joinCond(
		func(ctx context.Context, ds data.Source) bool {
			n := iterationOf(ctx, ds)
			if n < 0 {
				return false
			}

			seen[n].Add(1)

			return true
		})))
	require.NoError(t, err)

	join, err := gateways.NewComplexGateway(
		gateways.WithDirection(gateways.Converging), gateways.WithActivation(triple))
	require.NoError(t, err)

	sub, err := activities.NewSubProcess("body", parallelMI(t, 2))
	require.NoError(t, err)

	after := holdCalls()
	split := fork(t)
	ta, tb, tAfter := holdCalls().task(t, "a"), holdCalls().task(t, "b"),
		after.task(t, "after")

	wire(t, sub,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, ta},
		[2]flow.Element{split, tb},
		[2]flow.Element{ta, join},
		[2]flow.Element{tb, join},
		[2]flow.Element{join, tAfter},
		[2]flow.Element{tAfter, endEvent(t, "e")})

	inst, _ := startJoins(t, inProcess(t, sub))

	requireJoinsCompleted(t, inst)
	require.Equal(t, oncePerIteration(2), after.perIteration())
	require.Positive(t, seen[0].Load())
	require.Positive(t, seen[1].Load())
}

// FIX-059 T-12: many iterations execute one join node at the same time. The race detector
// is the judge.
func TestIterationsShareAJoinNode(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for kind := range joinKinds {
		t.Run(kind, func(t *testing.T) {
			const n = 24

			after := holdCalls()
			inst, _ := startJoins(t, inProcess(t, forkAndJoin(t, kind,
				parallelMI(t, n), holdCalls(), holdCalls(), after)))

			requireJoinsCompleted(t, inst)
			require.Equal(t, oncePerIteration(n), after.perIteration())
		})
	}
}

// FIX-059 T-13: a token that is left at a Parallel join when its scope completes is over:
// the next pass doesn't count it, and no record of that pass has it.
func TestALeftoverOfAParallelJoin(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	sub, err := activities.NewSubProcess("body", loopTimes(t, 2))
	require.NoError(t, err)

	xor, err := gateways.NewExclusiveGateway()
	require.NoError(t, err)

	a, b, after := holdCalls(2), holdCalls(1), holdCalls()
	ta, tb, tAfter := a.task(t, "a"), b.task(t, "b"), after.task(t, "after")
	split, join, aside := fork(t), newJoin(t, "parallel"), endEvent(t, "aside")

	wire(t, sub,
		[2]flow.Element{startEvent(t, "s"), split},
		[2]flow.Element{split, ta},
		[2]flow.Element{split, tb},
		[2]flow.Element{ta, join},
		[2]flow.Element{tb, xor},
		[2]flow.Element{join, tAfter},
		[2]flow.Element{tAfter, endEvent(t, "e")})
	require.NoError(t, sub.Add(aside))

	inPass := func(n int) data.FormalExpression {
		return joinCond(func(ctx context.Context, ds data.Source) bool {
			return iterationOf(ctx, ds) == n
		})
	}
	linkIf(t, xor, aside, inPass(0))
	linkIf(t, xor, join, inPass(1))

	s, err := snapshot.New(inProcess(t, sub))
	require.NoError(t, err)

	rt := cpRuntime(t)
	saved := &savedRecords{Repository: rt.Repository()}
	inst, err := New(s, scope.EmptyDataPath, scriptedRuntime{rt, saved}, laxEP(t), nil,
		WithCheckpointing("engine-A", "engine-A", time.Minute))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	eventually(t, "a of pass 0 waits at the join",
		func() bool { return atJoin(inst) == 1 && b.calls.Load() == 1 })

	var old string

	for _, tr := range *inst.tracksSnap.Load() {
		if tr.inState(TrackAwaitingMerge) {
			old = tr.ID()
		}
	}

	require.NotEmpty(t, old)
	b.release(1)

	eventually(t, "b of pass 1 waits at the join", func() bool {
		return a.calls.Load() == 2 && b.calls.Load() == 2 && atJoin(inst) == 1
	})
	stays(t, "pass 1 waits for its own a", 0, after)

	a.release(2)
	requireJoinsCompleted(t, inst)
	require.EqualValues(t, 1, after.calls.Load())

	saved.mu.Lock()
	defer saved.mu.Unlock()

	inPass1 := false

	for _, payload := range saved.payloads {
		doc, err := checkpoint.Unmarshal(payload)
		require.NoError(t, err)

		hasOld, second := false, false

		for _, tr := range doc.Tracks {
			hasOld = hasOld || tr.ID == old
			second = second || tr.Iteration != nil && tr.Iteration.Completed == 1
		}

		inPass1 = inPass1 || second

		require.False(t, second && hasOld, "a record of pass 1 has the old token")
	}

	require.True(t, inPass1, "there is a record of pass 1")
}

// FIX-059 T-14: an activity has completed, and the loop interrupts its track before it
// hears of the move: the activity can still be compensated.
func TestAnInterruptionKeepsTheCompensation(t *testing.T) {
	_, tr, ls := userTaskArmed(t)

	done := compHandler(t, "done", new(atomic.Int32))
	guard(t, done, "undo", new(atomic.Int32))

	tr.running = true
	ls.position[tr.ID()] = done
	ls.interrupt(tr)

	require.Empty(t, ls.scopePositions(tr.scopeID),
		"no join waits for the canceled track")

	ls.apply(t.Context(), trackEvent{
		kind: evMoved, track: tr, node: tr.currentStep().node,
	})

	entries := ls.ledgers[tr.scopePath]
	require.Len(t, entries, 1)
	require.Equal(t, done.ID(), entries[0].activityID)
}

// FIX-059 T-15: the start event of an Event Sub-Process leads to a join by two flows and
// through an activity. The join tells the two flows apart.
func TestAHandlerStartLeadsToAJoin(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for _, kind := range []string{"parallel", "inclusive"} {
		t.Run(kind, func(t *testing.T) {
			a, after, main := holdCalls(1), holdCalls(), holdCalls(1)
			h := joinHandler(t, func(es *activities.SubProcess, start flow.Element) {
				join, ta := newJoin(t, kind), a.task(t, "a")
				tAfter := after.task(t, "after")

				wire(t, es,
					[2]flow.Element{start, join},
					[2]flow.Element{start, join},
					[2]flow.Element{start, ta},
					[2]flow.Element{ta, join},
					[2]flow.Element{join, tAfter},
					[2]flow.Element{tAfter, endEvent(t, "h-end")})
			})

			p := inProcess(t, main.task(t, "main"))
			require.NoError(t, p.Add(h))

			inst, cp := startJoins(t, p)
			fire(t, cp, 1)

			eventually(t, "both direct tokens wait", func() bool {
				return atJoin(inst) == 2 && a.calls.Load() == 1
			})
			stays(t, "the join waits for a", 0, after)

			a.release(1)
			requireJoinsCompleted(t, inst)
			require.EqualValues(t, 1, after.calls.Load())
		})
	}
}

// A join that refuses an arrival has got wrong parameters from the engine: the track
// fails with an invariant failure.
func TestARefusedArrivalIsAnInvariantFailure(t *testing.T) {
	for _, kind := range bothBranches {
		t.Run(kind, func(t *testing.T) {
			ls, join, _ := joinLoop(t, kind)

			tr, err := newTrack(join, ls.inst, nil)
			require.NoError(t, err)

			tr.run(t.Context())

			require.True(t, tr.inState(TrackFailed))
			require.True(t, isInvariantFailure(tr.lastErr))
			require.ErrorContains(t, tr.lastErr, `join "join" has refused an arrival`)
			require.ErrorContains(t, tr.lastErr, "scopeID is empty")
		})
	}
}
