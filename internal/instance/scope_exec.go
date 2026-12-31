package instance

import (
	"context"
	"errors"
	"sort"
	"sync/atomic"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// errDehydrated unwinds a track whose executor the loop released while it
// held something open (ADR-007, §2.1). It is NOT a failure and not a
// cancellation: the activity is mid-flight and stays that way, durably, and
// the run loop returns without touching the terminal state the release
// already set.
var errDehydrated = errors.New("the loop released this executor")

// scopeExec is the sub-process realization of activityExec: it runs ONE
// instance of a COMPOSITE activity, and an instance of a composite activity
// is a child scope (ADR-025, §2.13, ADR-023, §2.4).
//
// It executes no node. A composite's work IS its body, and the body's tokens
// are ordinary tracks the loop seeds into the opened scope — so this
// executor's whole job is that scope's lifetime: ask the single-writer loop
// to open it, park until the loop reports it drained, and say meanwhile that
// the instance awaits a scope rather than that it is working. That last part
// is why the mechanism becomes an executor at all: "parked for a child's
// drain" is otherwise indistinguishable, from outside the runner's own stack,
// from "executing".
type scopeExec struct {
	t    *track
	step *stepInfo

	// drain is closed by the loop when this instance's scope has drained. It
	// belongs to the INSTANCE rather than to the host track, which is what lets
	// N of them wait at once.
	drain chan struct{}

	// segment and capture are set only when this instance is one of N fanned out in
	// parallel, or its activity declares a result: its own scope path, and the cell its
	// output is read into. binds are the values of the iteration, which the loop binds in
	// the child scope; a plain composite has none.
	capture *iterationCapture
	segment string
	// iterKind names the iteration shape this instance belongs to, for the
	// loop's position mirror. Empty for a plain composite, which iterates not at
	// all.
	//
	// Supplied by the decorator, for the same reason as iterating: a loop that
	// derived it from the node would be a driver testing what kind of iteration
	// a node drives — the knowledge the decorator owns (ADR-025, §2.13a).
	iterKind string
	binds    []miBinding

	// parked is written by this instance's own goroutine and read by the
	// LOOP goroutine, so it is atomic. A reader wants the CURRENT answer
	// and never a consistent pair with anything else, which is what makes
	// a single word enough — and a composite instance awaits exactly one
	// thing, so a flag says all there is to say.
	parked atomic.Bool

	// exits marks this executor as the WHOLE activity rather than one of N: a
	// plain composite, which has no decorator above it to follow the outgoing
	// flow once the instances are done. It is the executor's own business, not a
	// caller's type test — which is what keeps executeStep at one decision
	// (ADR-025, §2.13a).
	exits bool

	ord int
}

// newScopeExec builds the executor for one instance of a composite activity,
// held by a decorator that follows the activity's exit flow itself.
func newScopeExec(t *track, step *stepInfo, ordinal int) *scopeExec {
	return &scopeExec{
		t:     t,
		step:  step,
		ord:   ordinal,
		drain: make(chan struct{}),
	}
}

// newPlainScopeExec builds the executor for a NON-iterated composite —
// instance zero of one, and the whole activity — so it follows the exit
// flow itself when its scope drains.
func newPlainScopeExec(t *track, step *stepInfo) *scopeExec {
	e := newScopeExec(t, step, 0)
	e.exits = true

	return e
}

// run opens the child scope of this execution and awaits its drain.
//
// One iteration of N returns NO flows. A composite activity is one token's step
// however many iterations it runs, and the decorator follows the flows once, on
// exit. The whole activity (exits) has no decorator, so it re-runs its node
// after the drain and returns the flows that the node selects.
func (e *scopeExec) run(ctx context.Context) ([]*flow.SequenceFlow, error) {
	if _, err := e.t.instance.scopeRoundtrip(ctx, scopeRequest{
		op: scopeOpen, host: e.t, node: e.step.node, drain: e.drain,
		segment: e.segment, binds: e.binds, capture: e.capture,
		ordinal: e.ord,
		// the whole activity's open is a lifecycle transition worth a
		// checkpoint; one pass of a decorated one is interior to a step
		// and persists through the decorator's position post instead.
		persist: e.exits,
		// an instance held by a decorator iterates; the whole activity, running
		// once, does not. The executor knows which it is without asking anything
		// about the node (ADR-025, §2.13a).
		iterating:   !e.exits,
		iterKind:    e.iterKind,
		factOrdinal: e.factOrdinal(),
	}); err != nil {
		return nil, err
	}

	// the scope is open from HERE, not from the request: the loop opens it
	// on its own goroutine and the roundtrip is what fences that against
	// this read. Cleared on the way out, including the error path — a
	// faulted instance awaits nothing.
	e.parked.Store(true)
	defer e.parked.Store(false)

	// the token says what it is doing (ADR-025, §2.13b.1e): this activity has
	// forked into a child scope and is waiting for the body to drain — not
	// executing, which is what it reported before, and not waiting for an
	// event either, since nothing external will wake it.
	//
	// Only the WHOLE activity says so. One instance of N is inside an
	// iterating track, and the state of a token is what its activity is
	// doing, not what one of its instances is.
	if e.exits {
		e.t.updateState(TrackHostingScope)
	}

	// The body may have parked before this instance said that it waits. The loop
	// then found the host at work and kept the process instance resident, and
	// no other event would make it look again.
	e.t.instance.emit(trackEvent{kind: evWaitArmed, track: e.t})

	if err := e.awaitDrain(ctx); err != nil {
		return nil, err
	}

	if err := e.capture.failed(); err != nil {
		return nil, err
	}

	// A composite's outgoing flow is selected by RE-RUNNING its node once
	// the body is done — the body ran in the child scope, and the node
	// execution is what picks the flow (the same rule a decorator's exit
	// follows for a composite). Only the whole activity does this: one
	// instance of N leaves it to the decorator, which does it once.
	if e.exits {
		return e.t.executeNode(ctx, e.step)
	}

	return nil, nil
}

// factOrdinal is the ordinal this instance's scope lifecycle facts carry, or
// -1 to omit the attribute (ADR-025, §2.13b.1f).
//
// A FANNED-OUT instance reports its OWN — the host's loopCounter is shared
// by all N and stands still for the whole fan-out, so it cannot name any of
// them. A serial pass has no ordinal of its own and the host's pass counter
// IS its position. The whole activity, running once, has no pass to report.
func (e *scopeExec) factOrdinal() int {
	switch {
	case e.exits:
		return -1

	case e.segment != "":
		return e.ord
	}

	return e.t.loopCounterSnap()
}

// awaitDrain parks this instance until the loop reports its scope drained,
// honoring cancellation and instance shutdown so a mid-pass interrupt or
// terminate unblocks it rather than hanging.
//
// It waits on the instance's OWN channel. A channel of the host track could
// serve only one waiter, so a second instance of the same activity would
// consume the first one's drain.
func (e *scopeExec) awaitDrain(ctx context.Context) error {
	select {
	case <-ctx.Done():
		// a fanned-out iteration that has drained is complete, and the loop has
		// taken its result: it isn't counted among the canceled ones
		if e.segment != "" && e.drained() {
			return nil
		}

		return ctx.Err()

	case <-e.t.instance.loopDone:
		// the loop stopped mid-pass; the scope will never drain. Reported
		// as a cancellation, which is how the evtCh close read before.
		return context.Canceled

	case <-e.t.dehydrateCh:
		// A DRAIN THAT ALREADY HAPPENED WINS. Both channels are closed by
		// the loop, and it can close them back to back: completeScope
		// closes the drain, and the loop tail then runs maybeDehydrate
		// while this goroutine has not yet been scheduled — so it still
		// reads as parked and gets released too. With both ready, select
		// picks at random, and picking the release would discard a
		// completion that will never be signaled again: the restored host
		// would re-attach to a scope the loop had already torn down.
		select {
		case <-e.drain:
			return nil
		default:
		}

		// the loop released this host (ADR-025, §2.13): every live track, this
		// instance's body included, is parked on a held wait, so the whole instance
		// is going away and the drain will not arrive in this process. The scope is
		// NOT closed and the body is NOT torn down — both are durable, and a
		// restore re-enters this decorator at its recorded position, re-attaching
		// to the scope it left.
		e.t.updateState(TrackDehydrated)

		return errDehydrated

	case <-e.drain:
		return nil
	}
}

// awaits reports the drain this iteration is parked for, which is the only
// kind a composite one can hold: the body's own waits belong to the body's
// tracks, and they answer for themselves. Once the scope has drained the wait
// is over, though the goroutine may not have gone on yet.
func (e *scopeExec) awaits() awaitKind {
	if !e.parked.Load() {
		return awaitNothing
	}

	select {
	case <-e.drain:
		return awaitNothing

	default:
		return awaitScope
	}
}

// subscriber: a composite instance opens a scope and registers nothing — the
// body's own tracks own their waits.
func (e *scopeExec) subscriber() activitySubscriber { return nil }

// iterationScopesOf returns the still-open INSTANCE scopes this host fanned
// out, in ordinal order — never its own serial pass's scope, which is one
// scope reused and answers to the host's own counter.
//
// It is the one lookup that answers both of the questions the retired
// loop-owned group barrier used to answer: which scopes a fired
// completionCondition must tear down, and which an interrupting boundary
// must. Keeping them one
// lookup is the point — two would drift, and the group existed partly
// because there was no way to ask this at all.
//
// The order matters for the same reason handleReAttach sorted its pending
// set: live completions of concurrent instances carry no defined order, but
// a teardown feeds the ledger the reverse-order compensation sweep reads,
// so it must be reproducible.
func (ls *loopState) iterationScopesOf(host *track) []scope.DataPath {
	paths := make([]scope.DataPath, 0, len(ls.scopes))

	for p, entry := range ls.scopes {
		if entry.instance && entry.host == host {
			paths = append(paths, p)
		}
	}

	sort.Slice(paths, func(i, j int) bool {
		return ls.scopes[paths[i]].ordinal < ls.scopes[paths[j]].ordinal
	})

	return paths
}

// handleCancelIterations tears down every still-open instance scope of the
// requesting host, or ends the waits of a leaf's iterations, which have no
// scope. The calls of a leaf end when its token leaves (cleanupCall): the record of the
// moment before names them, so a restart in between ends them too. Runs on the loop
// goroutine.
func (ls *loopState) handleCancelIterations(
	ctx context.Context, req scopeRequest,
) {
	for _, p := range ls.iterationScopesOf(req.host) {
		ls.vacateScope(ctx, p)
	}

	if m, ok := ls.iter[req.host.ID()]; ok && req.conditionMet {
		m.conditionMet = true
	}

	if req.leaf {
		ls.cleanupTask(ctx, req.host)
		ls.quitCalls(req.host)
		ls.flipNotParked(req.host)
	}

	req.reply <- scopeReply{}
}

// captureIterationOutput reads the opening instance's output item from its draining child
// scope into the cell that instance is waiting on. An item that the body has not produced
// leaves the slot empty, as it does for a leaf (ADR-025, §2.6.1).
//
// It runs on the loop goroutine from completeScope, before the scope closes
// — the last point the data is readable.
func (ls *loopState) captureIterationOutput(
	ctx context.Context, entry *scopeEntry, path scope.DataPath,
) {
	c := entry.capture
	if c == nil {
		return
	}

	c.err = ls.takeResult(ctx, c, entry.node, path)

	if c.item != "" {
		c.value = resultOf(ctx, ls.ownAt(path), c.item)
	}
}

// drained reports whether the scope of this execution has drained already.
func (e *scopeExec) drained() bool {
	select {
	case <-e.drain:
		return true

	default:
		return false
	}
}

// takeIteration takes what an iteration has produced before its scope closes: the last
// point where the data is readable, and a step that the decorator can't do off the loop.
// It reports whether the instance goes on.
//
// A scope that is ended from inside, by a Terminate End Event or by the completion
// condition of an Ad-Hoc Sub-Process, completes its iteration all the same (ADR-025,
// §2.6.1).
func (ls *loopState) takeIteration(
	ctx context.Context, entry *scopeEntry, path scope.DataPath,
) bool {
	if err := ls.captureSequentialOutput(ctx, entry, path); err != nil {
		ls.inst.fail(err)
		ls.stopAll()

		return false
	}

	ls.captureIterationOutput(ctx, entry, path)

	// One serial pass completed — advance the loop-owned iteration mirror before
	// the runner resumes. A pass whose result couldn't be taken hasn't completed.
	if entry.capture.failed() == nil {
		ls.markIterDrain(entry)
	}

	return true
}

// takeResult adds the iteration whose scope drains to the declared result of its
// activity. The frame stands at that scope, so the key of a map sees what the
// iteration produced (ADR-025, §2.6.1).
func (ls *loopState) takeResult(
	ctx context.Context, c *iterationCapture, node flow.Node, path scope.DataPath,
) error {
	if c.results == nil {
		return nil
	}

	f, err := ls.inst.sc.openFrameAt("iteration-result", node.ID(), path)
	if err != nil {
		return err
	}
	defer f.Discard()

	return c.results.take(ctx, ls.inst, f, ls.ownAt(path), c.ord)
}

// state reports this instance in the iteration vocabulary.
func (e *scopeExec) state() iterationState {
	a := e.awaits()

	return iterationState{
		ordinal: e.ord,
		await:   a,
		done:    a == awaitNothing && e.step.state == StepEnded,
	}
}
