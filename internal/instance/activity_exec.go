package instance

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// awaitKind classifies what an activity iteration is currently waiting on.
// The distinction is load-bearing twice over (ADR-025, §2.13): only an
// awaitEvent iteration holds a subscription the hub must know about, and only
// an awaitEvent iteration contributes to the instance's residency. An
// iteration awaiting a child scope's drain or a child instance is NOT doing
// work — treating it as if it were would pin its process instance resident
// for as long as the child waits, which for an iterated Sub-Process holding
// parked User Tasks is the week-long approval case ADR-007 exists for.
type awaitKind uint8

const (
	// awaitNothing — executing, or finished.
	awaitNothing awaitKind = iota
	// awaitEvent — parked on an event subscription.
	awaitEvent
	// awaitScope — parked for the drain of a child scope this iteration
	// opened (scopeExec). The body's tokens are doing the work.
	awaitScope
	// There is no kind for awaiting a child INSTANCE: no executor here holds
	// that wait (#336). A leaf iteration opens no scope and owns no child.
)

// iterationState reports one activity iteration in the iteration vocabulary
// (ADR-025, §2.9.1): the ordinal identifies it, and the rest says what it is
// doing. The durable record keeps an iteration's ordinal and whether it is
// running or completed; the token view and an incident don't report
// iterations (#339).
type iterationState struct {
	// ordinal is 0 for a non-iterated activity, which has exactly one
	// iteration, and the 0-based iteration number otherwise. It
	// identifies the iteration in the record.
	ordinal int
	await   awaitKind
	done    bool
}

// activityExec executes ONE iteration of an activity and owns whatever that
// iteration awaits (ADR-025, §2.13).
//
// It is deliberately NOT exec.NodeExecutor (pkg/exec), which is the
// interface a NODE implements to execute itself: that answers "how does this
// node do its work", while this answers "what is running one iteration of
// this activity, and what is it waiting for". A track drives one of these; a
// decorator holds N and implements the same interface, which closes the
// composition and is why a track cannot tell how many iterations are behind
// the activity it is executing.
// **Two goroutines call this interface, and an implementor has to know
// which.** `run` executes on the TOKEN's goroutine and is the only method
// that may mutate; `awaits` and `state` are called by the single-writer LOOP
// while run is still in flight — that is the whole point of them — so they
// must be safe to call concurrently with it and must not mutate. Anything
// one writes and the others read is fenced by the implementor (an atomic
// flag, an atomic pointer), never by luck of the call graph.
//
// `run`'s error is also a channel: a returned `errDehydrated` means the loop
// released this executor mid-flight and the run loop must unwind WITHOUT
// treating it as a discard or a failure. Any implementor or decorator that
// wraps errors opaquely breaks that — return it as it came.
type activityExec interface {
	// run executes this iteration and returns the flows to follow, or none
	// when the iteration parks or belongs to a set whose decorator follows
	// the activity's flows once on its behalf. TOKEN goroutine.
	run(ctx context.Context) ([]*flow.SequenceFlow, error)

	// awaits reports what this iteration is waiting on right now. Called
	// from the LOOP goroutine, concurrently with run.
	awaits() awaitKind

	// state reports the iteration in the iteration vocabulary. Called from
	// the LOOP goroutine, concurrently with run.
	state() iterationState

	// subscriber reports who registers with the hub for this activity's waits,
	// or nil to leave the existing per-trigger rule alone.
	//
	// The question is asked of the executor rather than answered by a test on
	// the node, which is the whole point here: a driver never learns that an
	// activity iterates, it learns who owns the wait. A leaf or a composite
	// iteration answers nil — it has one execution, which is its own subscriber
	// (ADR-006, §2.9.5 Scope) — and a decorator answers itself, holding one
	// subscription for the activity across every pass.
	subscriber() activitySubscriber
}

// nodeExec is the leaf realization: it runs an activity that is not a scope
// host, in its own execution frame.
//
// A plain activity has exactly one iteration per track. A decorator holds
// several iterations of one node (ADR-025, §2.13), and the ordinal carried
// here tells them apart.
type nodeExec struct {
	t    *track
	step *stepInfo

	// capture takes this iteration's declared output while it is still the
	// iteration's own — see activityIteration.capture.
	capture func(f *scope.Frame) error

	// delivery is what THIS iteration has received, taken here rather than on the
	// track for the same reason `local` is: the track's slot is one field
	// shared by N iterations delivered to on N goroutines (see track.deliver).
	//
	// Written and read by this iteration's own goroutine — the delivery it
	// woke on and the binding that follows — so it needs no lock.
	delivery flow.EventDefinition

	// local is this iteration's own data, bound frame-local so a concurrent
	// sibling cannot overwrite it (ADR-025, §2.2). nil for the single iteration
	// of a plain activity, which has nothing to distinguish.
	local []data.Data

	ord int

	// parked is what THIS execution awaits, owned here rather than read off the
	// track (ADR-025, §2.13: "a node executor … owns that node's wait"; ADR-025,
	// §2.13b.1e: "a track's state is what its executor awaits").
	//
	// Reading the track's state instead works only while a track and an
	// execution are one to one, which a parallel fan-out breaks: N iterations
	// share one track, so one iteration parking would read as all of them
	// parking, and the barrier would proceed on the first. Owned per
	// execution, the decorator's await becomes the conjunction over its
	// iterations, which is what makes it wait for every approval.
	//
	// Written by the executing goroutine before it blocks and read by the
	// decorator's, so it is atomic. A bool rather than an awaitKind because
	// an event wait is the only kind a leaf can hold — it opens no scope and
	// owns no child instance.
	parked atomic.Bool

	// iteration says that this is one execution of several, so the activity chooses the
	// outgoing flows and this execution doesn't.
	iteration bool

	// finished marks an iteration whose run has returned, however it ended.
	//
	// It is what separates the two ways of not being parked. An iteration
	// EXECUTING its node is doing work and its track must stay resident; an
	// iteration that has FINISHED is doing nothing, and treating the two alike
	// would pin the process instance for as long as its remaining approvals
	// take — the residency bug ADR-007 exists to prevent, reintroduced
	// one level down.
	finished atomic.Bool

	// concurrent marks an iteration of a PARALLEL fan-out — one of N running
	// at the same time on one track.
	//
	// It decides whether this execution may fall back to reading the track's
	// wait state. A SEQUENTIAL pass may: one iteration runs at a time, so the
	// track's state is that iteration's however high its ordinal. A concurrent
	// one may not: its siblings share the track, so the answer would be
	// theirs as much as its own.
	concurrent bool
}

// execFor builds the executor that runs this node: a decorator when the node
// carries loop characteristics, a single iteration otherwise. The caller does
// not care which — both satisfy activityExec, so a track drives one executor
// and cannot tell how many iterations are behind it (ADR-025, §2.13).
//
// Every kind routes through here: the leaf Standard Loop too is a decorator
// over node executors.
func execFor(t *track, step *stepInfo) activityExec {
	_, composite := step.node.(scopeHost)

	if sl := standardLoopOf(step.node); sl != nil {
		return newLoopDecorator(t, step, sl, composite)
	}

	if mi := multiInstanceOf(step.node); mi != nil {
		return newIterDecorator(t, step, mi, composite)
	}

	// A plain activity is iteration zero of one — the common case kept uniform
	// rather than special-cased, INCLUDING a plain composite. Parking one on
	// entry instead would leave its single iteration never executed from a step,
	// and make one decision two.
	//
	// Routing it here also keeps one rule: a plain composite host is not a wait,
	// its token forked into a child scope (ADR-025, §2.13b.1e), and asking the
	// NODE whether its wait can be externalized is a category error that pins
	// every Sub-Process in memory.
	if composite {
		return newPlainScopeExec(t, step)
	}

	return newNodeExec(t, step, 0)
}

// iterDecorator drives the instances of a Multi-Instance activity, holding
// one executor per iteration (ADR-025, §2.13). It implements activityExec
// itself, which is what closes the composition: to the track it is the thing
// that runs the activity, exactly as a single iteration would be.
//
// It is indifferent to WHAT an iteration is. A leaf activity's iteration is an
// execution of its node; a composite activity's iteration is a child scope
// (scopeExec). Everything the iteration itself decides — how many iterations,
// what each one is given, when the completionCondition stops the run, what
// the assembled output is — is the same question in both cases, which is why
// one decorator answers it and the two executors differ only in what they do
// when run.
//
// composite records which realization this activity's iterations take. It is
// the one difference that leaks past the executor boundary, in three places
// that are named where they occur: the step is re-armed per pass only for a
// leaf, the declared output is taken by the decorator only for a leaf (the
// loop takes a composite's before its scope closes, the last moment it
// exists), and the exit follows the flows differently.
type iterDecorator struct {
	// eventSubs makes the decorator the hub's subscriber for this activity's
	// waits (ADR-006, §2.9.5): one identity per iterated activity, one
	// subscription per definition, alive while any iteration awaits it.
	*eventSubs

	t    *track
	step *stepInfo
	mi   multiInstance

	// live is the iteration currently executing, or nil between passes and
	// after the last one. A sequential decorator holds at most one.
	//
	// Atomic because the decorator's own goroutine writes it while the LOOP
	// reads it to ask what this activity awaits. The handle on the track is
	// atomic too, but that only fences WHICH executor is current — this fences
	// the field it points at.
	live atomic.Pointer[execHandle]

	// seed is the restored executor set this activity resumes from, taken from
	// the track at the start of the run (ADR-025, §2.13).
	seed *checkpoint.IterationRecord

	// results assembles the iterations' results the way the model declared
	// they should be read (ADR-025, §2.6.1), nil for the last-wins default.
	results *resultAssembly

	// fanned are the iterations of a PARALLEL run that the barrier hasn't
	// counted yet. `live` names the ONE iteration a sequential pass is
	// running, which cannot describe N at once — and what the activity
	// awaits is the conjunction over all of them (ADR-025, §2.13b.1e).
	//
	// Guarded by its own mutex: the decorator's goroutine builds and clears
	// it while the loop reads it to ask what this activity awaits.
	fanned []activityExec

	// fannedMu guards fanned. Placed here rather than beside it so the
	// struct's pointer-bearing fields stay grouped (fieldalignment).
	fannedMu sync.Mutex

	composite bool
}

// newIterDecorator builds the decorator for an iterated activity.
func newIterDecorator(
	t *track, step *stepInfo, mi multiInstance, composite bool,
) *iterDecorator {
	return &iterDecorator{
		eventSubs: subsIDFor(t, step.node),
		t:         t,
		step:      step,
		mi:        mi,
		composite: composite,
	}
}

// buildIteration makes the executor for ordinal ord: a child scope for a
// composite activity, an execution of the node for a leaf.
func (d *iterDecorator) buildIteration(
	ctx context.Context, ord int,
) activityExec {
	if d.composite {
		e := newScopeExec(d.t, d.step, ord)
		e.iterKind = d.iterKind()
		// the loop stages the output collection of a sequential pass itself
		// (captureSequentialOutput), so the cell has only the declared result
		e.capture = newIterationCapture("", d.results, ord)

		return e
	}

	e := newNodeExec(d.t, d.step, ord)
	e.iteration = true

	// a SEQUENTIAL pass feeds the declared result too, from its own frame —
	// the fan-out wires this in iterationFor, and a pass that did not would
	// leave a declared strategy silently assembling nothing.
	if d.results != nil {
		e.capture = func(f *scope.Frame) error {
			return d.results.take(ctx, d.t.instance, f, ord)
		}
	}

	return e
}

// iterKind names the shape this decorator drives, for the loop's position
// mirror. The decorator states it rather than the loop deriving it from the
// node — see scopeRequest.iterKind.
func (d *iterDecorator) iterKind() string {
	if d.mi != nil && d.mi.IsSequential() {
		return iterKindMISequential
	}

	return iterKindMIParallel
}

// recordIteration reports this activity's account to the iteration's durable
// register (ADR-025, §2.9.2). The counts at the activity's own scope end with
// the activation; this is what answers "how many did we process?" from a later
// node, and what ADR-025, §2.6.1's map key has to key on.
//
// Keyed by the activity's id, so two iterated activities running at once —
// a parallel gateway with a Multi-Instance on each arm — stay distinguishable,
// which a flat runtime name could not manage.
func (d *iterDecorator) recordIteration(total, completed, terminated int) {
	if d.step == nil || d.step.node == nil || d.t == nil {
		return
	}

	d.t.instance.iterations.record(d.step.node.ID(), iterationFact{
		Kind:       d.iterKind(),
		Total:      total,
		Completed:  completed,
		Terminated: terminated,
	})
}

// exitFlows follows the activity's outgoing flow ONCE, on exit.
//
// A composite re-runs executeNode: its node execution is what selects the
// flow, and the body already ran in the child scopes. A leaf must NOT —
// executing the node IS the activity, and the iterations already did that N
// times (ADR-025, §2.2), so it only chooses among its flows (ADR-005, §2.13).
func (d *iterDecorator) exitFlows(
	ctx context.Context,
) ([]*flow.SequenceFlow, error) {
	if d.composite {
		return d.t.executeNode(ctx, d.step)
	}

	return d.t.chooseFlows(ctx, d.step.node)
}

// chooseFlows lets a leaf activity whose iterations are over choose among its outgoing
// flows. The conditions read the scope of the activity, with the results that it has
// published.
func (t *track) chooseFlows(
	ctx context.Context, node flow.Node,
) ([]*flow.SequenceFlow, error) {
	chooser, ok := node.(interface {
		SelectOutgoing(
			ctx context.Context, re renv.RuntimeEnvironment,
		) ([]*flow.SequenceFlow, error)
	})
	if !ok {
		return node.Outgoing(), nil
	}

	f, err := t.instance.sc.openFrameAt("exit", node.ID(), t.scopePath)
	if err != nil {
		return nil, err
	}
	defer f.Discard()

	return chooser.SelectOutgoing(ctx, newExecEnv(t.instance, f, nil))
}

// publishResults publishes the output collection and the declared result
// (ADR-025, §2.6 and §2.6.1).
func (d *iterDecorator) publishResults(it miIterator) error {
	if err := it.publishOutput(d.t); err != nil {
		return err
	}

	return d.results.publish(d.t)
}

// run drives every iteration and follows the activity's outgoing flow ONCE,
// on exit — the activity is one token's step regardless of how many times it
// executed.
func (d *iterDecorator) run(ctx context.Context) ([]*flow.SequenceFlow, error) {
	it := miIterator{mi: d.mi}

	defer d.endWaits(d.t, d)

	d.seed = d.t.takeIterSeed()

	n, start, err := d.t.prepareIteration(ctx, it, d.mi, d.step)
	if err != nil {
		return nil, err
	}

	d.results = d.t.openResults(d.mi.Result(), max(n, 0))

	// N <= 0 runs zero iterations — the activity itself does not execute,
	// and the token leaves via the activity's outgoing flow. What it assembles is
	// published all the same, empty (ADR-025, §2.6).
	if n <= 0 {
		if err := d.publishResults(it); err != nil {
			return nil, err
		}

		d.t.miState = nil

		return d.exitFlows(ctx)
	}

	if !d.mi.IsSequential() {
		return d.runParallel(ctx, it, n, start >= n)
	}

	// the activity is ONE step of its token, so it transitions and records once
	// here; TrackIterating then puts the passes below the state machine's
	// granularity (ADR-025, §2.13b.1e). A transition per pass would report N
	// step executions for one activity.
	d.t.updateState(TrackExecutingStep)
	d.t.record(TrackExecutingStep)
	d.t.updateState(TrackIterating)

	for i := start; i < n; i++ {
		stop, rerr := d.runIteration(ctx, it, i, n)
		if rerr != nil {
			return nil, rerr
		}

		if stop {
			break
		}
	}

	if err := d.publishResults(it); err != nil {
		return nil, err
	}

	d.t.miState = nil
	d.t.setLoopCounter(0)
	d.live.Store(nil)

	// The exit runs while the track is STILL iterating, and leaving the
	// state early is a real error rather than a tidiness question: a
	// composite's exit executes its node, so it would record a SECOND step
	// for an activity that is one step of its token.
	flows, ferr := d.exitFlows(ctx)
	if ferr != nil {
		return nil, ferr
	}

	d.t.updateState(TrackProcessStepResults)

	return flows, nil
}

// runIteration executes iteration i through its own executor, and refuses if
// that iteration is still PARKED when it returns.
//
// A sequential decorator drives its iterations one after another, which is
// only sound while an iteration runs to completion: one that returned parked
// would give no flows, the loop would advance to the next ordinal over the
// same step, and the activity would publish its output as though every
// iteration had finished. A waiting pass blocks inside its own run until its
// delivery arrives, so only a defect trips this guard, and it fails loudly
// rather than iterating past a waiting iteration in silence.
//
// Its DECISION is tested on its own (refuseIfParked).
func (d *iterDecorator) runIteration(
	ctx context.Context, it miIterator, i, n int,
) (stop bool, err error) {
	d.live.Store(&execHandle{e: d.buildIteration(ctx, i)})

	// cleared when this iteration is done, so the field means what it says:
	// nil between iterations (see loopDecorator.runPass).
	defer d.live.Store(nil)

	stop, err = d.runPass(ctx, it, i, n)
	if err != nil {
		return false, err
	}

	if perr := d.refuseIfParked(i); perr != nil {
		return false, perr
	}

	return stop, nil
}

// refuseIfParked is the guard's decision, separated from its call site so it
// can be tested: only a defect of the engine reaches it from runIteration, but
// WHAT it decides — a waiting iteration stops the activity, and the error
// names which one — is ordinary logic and is pinned as such.
func (d *iterDecorator) refuseIfParked(i int) error {
	h := d.live.Load()
	if h == nil || h.e.awaits() == awaitNothing {
		return nil
	}

	return errs.New(
		errs.M("instance %d of %q parked mid-iteration: a sequential "+
			"decorator cannot advance past a waiting instance",
			i, d.step.node.Name()),
		errs.C(errorClass, errs.InvalidState),
		errs.D(observability.AttrNodeID, d.step.node.ID()))
}

// delivered ends the work of one iteration. The others may only wait now, and no
// event says so to the loop.
func (d *iterDecorator) delivered() {
	d.eventSubs.delivered()
	d.t.instance.recheckIdle()
}

// awaits reports what the activity awaits (ADR-025, §2.13).
func (d *iterDecorator) awaits() awaitKind {
	d.fannedMu.Lock()
	fanned := d.fanned
	d.fannedMu.Unlock()

	// the iterations of a COMPOSITE run on their own, so the activity only waits if
	// each of them does. The rest of what they do is told by the tracks of their
	// bodies.
	if d.composite && len(fanned) > 0 {
		if d.waitsForScopes(nil) {
			return awaitScope
		}

		return awaitNothing
	}

	// the iterations of a leaf share its track: the activity awaits whatever ANY of
	// them still awaits. With N of them sharing a track, reporting only one would
	// let the activity read as finished while somebody still holds work (ADR-025,
	// §2.13b.1e).
	for _, e := range fanned {
		if k := e.awaits(); k != awaitNothing {
			return k
		}
	}

	if len(fanned) > 0 {
		return awaitNothing
	}

	// a SEQUENTIAL pass: one iteration at a time, so the live one IS the
	// conjunction.
	h := d.live.Load()
	if h == nil {
		return awaitNothing
	}

	return h.e.awaits()
}

// waitsForScopes says whether each iteration of a parallel composite waits: for the end of
// its scope, or for the place of it if its ordinal is among queued.
func (d *iterDecorator) waitsForScopes(queued map[int]struct{}) bool {
	d.fannedMu.Lock()
	fanned := d.fanned
	d.fannedMu.Unlock()

	for _, e := range fanned {
		if e.awaits() == awaitScope {
			continue
		}

		se, ok := e.(*scopeExec)
		if !ok {
			return false
		}

		if _, inQueue := queued[se.ord]; !inQueue {
			return false
		}
	}

	return len(fanned) > 0
}

// setFanned records the iteration set a parallel run is awaiting, so the
// activity can answer what it awaits as the conjunction over them. Cleared
// when the barrier is done with them.
func (d *iterDecorator) setFanned(ee []activityExec) {
	d.fannedMu.Lock()
	defer d.fannedMu.Unlock()

	d.fanned = ee
}

// dropFanned takes an iteration out of the set.
func (d *iterDecorator) dropFanned(e activityExec) {
	d.fannedMu.Lock()
	defer d.fannedMu.Unlock()

	// a new slice: the loop may be reading the old one
	left := make([]activityExec, 0, len(d.fanned))

	for _, o := range d.fanned {
		if o != e {
			left = append(left, o)
		}
	}

	d.fanned = left
}

// state reports the ACTIVITY's iteration state: the live iteration's ordinal
// and what it is doing. Its own ordinal is 0 — the activity is one iteration
// of itself from the track's point of view.
func (d *iterDecorator) state() iterationState {
	h := d.live.Load()
	if h == nil {
		return iterationState{ordinal: 0, await: awaitNothing}
	}

	return h.e.state()
}

// completeIteration routes a COMPLETION to the iteration whose work it is.
//
// Ungated, unlike deliverTo: an event may reach an iteration that is no longer
// waiting — a losing arm, a sibling that finished in flight — and dropping it
// is correct. A completion is work somebody has already performed, and the
// iteration it belongs to routinely has not parked yet: a restored fan-out
// registers its tasks before its decorator runs, so the first completion
// arrives ahead of the iterations. Dropping that marks the work done and waits
// forever for it to be done again.
func (d *iterDecorator) completeIteration(
	ord int, def flow.EventDefinition, owner string,
) {
	d.t.recordIterationOwner(d.step.node, ord, owner)

	// FROM HERE UNTIL THE ITERATION HAS TAKEN IT the activity is not idle, or
	// the loop's next release takes the track away with the completion still
	// in flight. The two shapes signal it differently and both are covered:
	//
	//   - a fan-out's queue IS the signal — busy() reads its length, and the
	//     decorator's own delivering/delivered pair covers the applying half;
	//   - a single parked pass has no queue, so the handover is counted
	//     explicitly and the pass drops it when it wakes (parkForDelivery).
	if d.fansOutLeaves() {
		d.deliver(ord, def)

		return
	}

	d.delivering()
	d.unpark()
	d.t.offerToPass(def)
}

// deliverTo routes an occurrence to the iteration it is for.
//
// THE DECORATOR DECIDES, because it is what executes the iterations (ADR-025,
// §2.15a). A parallel fan-out queues the delivery and applies it serially on
// its own goroutine — the iterations are state it owns, and the node they share
// is the token's. Every other shape runs ONE pass at a time, and that pass is
// parked on the track's own channel, which is where its delivery goes.
func (d *iterDecorator) deliverTo(ord int, eDef flow.EventDefinition) bool {
	if d.fansOutLeaves() {
		return d.eventSubs.deliverTo(ord, eDef)
	}

	return d.t.offerToPass(eDef)
}

// fansOutLeaves reports whether this run holds N iterations of one shared node
// at once — the only shape whose deliveries are applied serially.
func (d *iterDecorator) fansOutLeaves() bool {
	return !d.composite && d.mi != nil && !d.mi.IsSequential()
}

// subscriber returns the decorator itself: it holds ONE subscription per
// definition for the whole activity, across every pass (ADR-006, §2.9.5).
func (d *iterDecorator) subscriber() activitySubscriber { return d }

// runParallel drives every iteration of a parallel activity at once and
// awaits them all (ADR-025, §2.13). The N-of-N barrier is ordinary control
// flow on the decorator's own goroutine: no loop-owned group, no
// per-iteration scope for a leaf, and nothing spawns a track to iterate.
//
// The iterations are built BEFORE any of them starts, so a build failure —
// a collection element that will not read — faults with nothing running.
//
// over says that the recorded position of a restored activity already ends it: all
// iterations are complete, or the completionCondition holds. Then none starts.
func (d *iterDecorator) runParallel(
	ctx context.Context, it miIterator, n int, over bool,
) ([]*flow.SequenceFlow, error) {
	t, step := d.t, d.step

	// the activity is ONE step of its token however many iterations run it,
	// so the transitions are made here, once. TrackIterating then puts the
	// iterations below the state machine's granularity, so none of them can
	// report a step of its own (ADR-025, §2.13b.1e).
	t.updateState(TrackExecutingStep)
	t.record(TrackExecutingStep)
	t.updateState(TrackIterating)

	// a parallel iteration completes out of order, so its slot is addressed by
	// ordinal — SetAt replaces rather than appends, which needs the array
	// pre-sized to N (ADR-025, §2.6); a canceled slot keeps its nil (ADR-025,
	// §2.7).
	if st := t.miState; st.staging != nil {
		st.staging = presizedStaging(ctx, st.staging, n)
	}

	outs := newIterationOutputs(n)

	// a RESTORED position never re-runs a completed ordinal (ADR-025, §2.13).
	// The count alone cannot say which those are — a parallel iteration
	// completes out of order — so the recorded set is what decides, and its
	// outputs are already in the restored staging.
	states := restoredStates(d.seed, n)

	// a RESTORED iteration takes back the identity it was announced under,
	// before anything asks it for one. Without this each rebuilt iteration would
	// mint a fresh id and every reference a person or a UI is holding would name
	// nothing (ADR-020, §2.1 and §2.12).
	if d.seed != nil {
		for _, inst := range d.seed.Instances {
			d.adoptTaskID(inst.Ordinal, inst.TaskID)
		}
	}

	if over {
		return d.finishRestored(ctx, it, n, states)
	}

	insts, caps, err := d.buildFanOut(ctx, states, outs)
	if err != nil {
		return nil, err
	}

	// the set is posted BEFORE the first iteration starts, and the roundtrip is
	// what fences it. Until then the capture has only the position a restore
	// brought (track.iterRecord). There is none for a fresh activity, nor for one
	// restored from an old MIGroupRecord: a record without a set restores as "all N
	// still to run", and the second would re-run the iterations that the restore
	// had found complete (ADR-033, §2.10).
	if perr := d.postPosition(ctx, n-len(insts), 0, states); perr != nil {
		return nil, perr
	}

	runCtx, cancelRest := context.WithCancel(ctx)
	defer cancelRest()

	done := make(chan iterationDone, n)

	// the activity's await is the conjunction over these (ADR-025, §2.13b.1e),
	// so the set is posted before any of them starts: an iteration that parks
	// immediately must already be counted, or the activity would read as
	// awaiting nothing while somebody holds work.
	fanned := make([]activityExec, 0, len(insts))

	for _, e := range insts {
		if le, ok := e.(*nodeExec); ok {
			le.concurrent = true
		}

		fanned = append(fanned, e)
	}

	d.setFanned(fanned)
	defer d.setFanned(nil)

	run := parallelRun{
		n:          n,
		done:       done,
		outs:       outs,
		caps:       caps,
		execs:      insts,
		cancelRest: cancelRest,
		states:     states,
		launched:   len(insts),
	}

	// A COMPOSITE's iterations are child SCOPES with tracks of their own, so
	// they run concurrently and report — ADR-025, §2.15a's claim is about the
	// decorated NODE, which a composite iteration does not share.
	if d.composite {
		d.launchAll(runCtx, run)

		return d.awaitParallel(ctx, it, run, step)
	}

	// THE DECORATOR PARKS EVERY INSTANCE'S WAIT ITSELF, before any of them is
	// applied, so all N are outstanding at once — which is what "parallel"
	// means for a Multi-Instance holding work.
	parked, err := d.parkIterations(insts, step)
	if err != nil {
		return nil, err
	}

	run.parked = parked

	// A COMPLETION THAT ARRIVED BEFORE THIS RUN EXISTED belongs to one of the
	// iterations just parked, and is drained AFTER they park.
	//
	// Before them, `deliver` removed an ordinal from the parked set that
	// `parking` then added back — so the ordinal stayed marked as waiting
	// forever, `anyWaiting` never went false, and the track never left the
	// loop's waiting set.
	d.t.drainCompletions(d.deliver)

	// A FAN-OUT THAT HOLDS NO WAIT genuinely runs at once — a Script or Service
	// Task iteration does its work rather than waiting for somebody, and
	// ADR-025, §2.15a's rule is about the one that APPLIES a delivery.

	if len(parked) == 0 {
		d.launchAll(runCtx, run)

		return d.awaitParallel(ctx, it, run, step)
	}

	// A FAN-OUT THAT HOLDS N WAITS applies their completions SERIALLY, on
	// this goroutine (ADR-025, §2.15a).
	//
	// The concurrency it exists for is external — N people acting at the same
	// time, in the distributor's inbox. Inside, applying one completion is
	// small and bounded, and a goroutine per iteration made the node they
	// share mutable state with no natural owner: two approvers' outputs could
	// cross, because the node buffers the completion it was handed
	// (activities.UserTask.completedOutputs).
	return d.applyParallel(ctx, it, run, step)
}

// buildFanOut builds the iterations that aren't complete yet, by ordinal. A COMPOSITE
// iteration's output is read loop-side, into the cell the executor carries; the barrier
// collects it once the iteration reports.
func (d *iterDecorator) buildFanOut(
	ctx context.Context, states []string, outs *iterationOutputs,
) (map[int]activityExec, map[int]*iterationCapture, error) {
	insts := make(map[int]activityExec, len(states))
	caps := make(map[int]*iterationCapture, len(states))

	for ord, st := range states {
		if st == iterationCompleted {
			continue
		}

		e, icap, err := d.iterationFor(ctx, ord, outs)
		if err != nil {
			return nil, nil, err
		}

		insts[ord] = e

		if icap != nil {
			caps[ord] = icap
		}
	}

	return insts, caps, nil
}

// finishRestored ends a restored activity that is over by its recorded position: what the
// iterations left behind that did not complete is canceled, as it would have been
// without the restart (ADR-025, §2.7).
func (d *iterDecorator) finishRestored(
	ctx context.Context, it miIterator, n int, states []string,
) ([]*flow.SequenceFlow, error) {
	b := &parallelBarrier{d: d}

	for _, st := range states {
		if st == iterationCompleted {
			b.completed++
		}
	}

	b.terminated = n - b.completed

	if err := d.cancelIterations(ctx, true); err != nil {
		return nil, err
	}

	// a completion that has come meanwhile is for a canceled iteration
	d.t.drainCompletions(func(int, flow.EventDefinition) {})

	return d.finishParallel(ctx, it, parallelRun{n: n}, b, d.step)
}

// iterationDone is one parallel iteration reporting its ordinal and verdict.
type iterationDone struct {
	err error
	ord int
}

// parallelRun is the in-flight state of a parallel fan-out: the frozen
// iteration count, the completion channel, the per-ordinal captured outputs
// and the handle that stops the iterations still running.
type parallelRun struct {
	done chan iterationDone
	outs *iterationOutputs
	// parked names the iterations that HELD A WAIT when the decorator parked
	// them, decided there and carried here. The barrier waits for exactly
	// these: an iteration that holds no wait is never delivered to, so
	// counting it would leave the barrier waiting for a delivery nobody will
	// ever send.
	parked map[int]bool

	// execs is the iteration set, by ordinal. The decorator applies a
	// delivery by looking its iteration up here — the iterations are state it
	// owns, not goroutines with mailboxes of their own (ADR-025, §2.15a).
	execs map[int]activityExec
	// caps holds a COMPOSITE iteration's output cell, filled loop-side
	// before its scope closed and read here once it reports. Empty for a
	// leaf fan-out, whose iterations capture through their own frames.
	caps       map[int]*iterationCapture
	cancelRest context.CancelFunc
	states     []string
	n          int
	// launched counts the iterations this run actually started — N on a
	// fresh activation, fewer when a restore found some already complete.
	// The barrier awaits THAT many reports; awaiting N would hang forever
	// on a resumed activity.
	launched int
}

// stopRemaining stops the launched iterations when the completionCondition fires
// (ADR-025, §2.7) or the barrier fails: it cancels their shared context, then
// lets the loop end what that context cannot end for them. met says which of the two it is.
func (d *iterDecorator) stopRemaining(
	ctx context.Context, run parallelRun, met bool,
) error {
	run.cancelRest()

	return d.cancelIterations(ctx, met)
}

// cancelIterations asks the loop to end the iterations that this decorator has just
// stopped: it tears down the scope of a composite's iteration, and withdraws the task or
// the message wait of a leaf's (ADR-025, §2.15a).
//
// The iterations cannot do it themselves: each wakes from awaitDrain on the
// context stopRemaining just canceled, and a scope request honors ctx, so the
// request would fail and leak the very scope it meant to close. The teardown
// belongs to whoever canceled.
//
// met tells the loop that the completionCondition holds. It is recorded in the same step,
// because a restart must not offer the withdrawn work again (ADR-025, §2.7).
func (d *iterDecorator) cancelIterations(ctx context.Context, met bool) error {
	_, err := d.t.instance.scopeExchange(ctx, scopeRequest{
		op: scopeCancelInstances, host: d.t, node: d.step.node,
		leaf: !d.composite, conditionMet: met,
	})

	return err
}

// collectOutput moves a COMPOSITE iteration's output into its positional
// slot. The value was read loop-side from a child scope that has since
// closed; the iteration's drain returning is what makes the cell safe to read
// here. A no-op for a leaf fan-out, whose iterations capture through their
// own frames, and for one that produced nothing.
func (run *parallelRun) collectOutput(ord int) {
	if c := run.caps[ord]; c != nil && c.filled {
		run.outs.set(ord, c.value)
	}
}

// restoredStates rebuilds the per-ordinal state of a parallel iteration from
// its recorded set, defaulting to a fresh run of every iteration when there
// is nothing recorded (ADR-025, §2.13).
func restoredStates(seed *checkpoint.IterationRecord, n int) []string {
	states := make([]string, n)
	for i := range states {
		states[i] = iterationRunning
	}

	if seed == nil {
		return states
	}

	for _, inst := range seed.Instances {
		if inst.Ordinal < 0 || inst.Ordinal >= n {
			continue
		}

		states[inst.Ordinal] = inst.State
	}

	return states
}

// The states one iteration of an iterated activity reports to the record.
// There is no `waiting` value here: an unfinished iteration is recorded as
// running, also while it waits (#442).
const (
	iterationRunning   = "running"
	iterationCompleted = "completed"
)

// postPosition tells the loop's iteration mirror which iterations are live.
// A leaf opens no scope and spawns no track, so neither the drain protocol
// nor the track table can show the capture anything — this post is the only
// source, and its roundtrip is the fence that makes the read loop-safe. counted
// says how many iterations the post adds to the completed ones.
func (d *iterDecorator) postPosition(
	ctx context.Context, completed int, counted int32, states []string,
) error {
	insts := make([]checkpoint.IterationEntry, 0, len(states))

	for ord, st := range states {
		insts = append(insts,
			checkpoint.IterationEntry{Ordinal: ord, State: st})
	}

	// a composite iteration runs in tracks of its own, and its host writes nothing
	if d.composite {
		counted = 0
	}

	_, err := d.t.instance.scopeExchange(ctx, scopeRequest{
		op:        scopeIterPost,
		counted:   counted,
		host:      d.t,
		node:      d.step.node,
		iterKind:  d.iterKind(),
		completed: completed,
		insts:     insts,
	})

	return err
}

// parallelBarrier is the N-of-N barrier's running state: how many iterations
// have completed or been terminated, and the first failure if one happened.
//
// A struct rather than locals so the per-report handling can be its own
// method — the loop that drives it decides only whether a report is a
// failure, which keeps both readable.
type parallelBarrier struct {
	d   *iterDecorator
	err error
	run parallelRun

	completed  int
	terminated int
	stopping   bool
}

// fail records a mid-barrier failure the way a fired completionCondition is
// recorded, and for the reason the stop path already states: the barrier must
// take all launched reports whatever happens. Returning early would leave the
// still-running iterations' scopes open — an iteration cannot close its own
// scope on the way out, since what wakes it IS the canceled context, so the
// teardown belongs to whoever canceled.
//
// The first failure wins; later ones are already downstream of it.
func (b *parallelBarrier) fail(ctx context.Context, err error) {
	if b.err != nil {
		return
	}

	b.err = err
	b.stopping = true

	if terr := b.d.stopRemaining(ctx, b.run, false); terr != nil {
		b.err = terr
	}
}

// took applies ONE completed iteration's report: its output is staged, the
// position posted, and the completionCondition consulted. Any failure becomes
// the run's, through fail, rather than abandoning the barrier.
func (b *parallelBarrier) took(
	ctx context.Context, it miIterator, ord int,
) {
	b.completed++
	b.run.states[ord] = iterationCompleted

	// ACCOUNTED FOR, so the identity can go: this ordinal now records as
	// completed, and a later pass of the same activity mints its own. Held
	// until here so the two never disagree in a checkpoint (deliverCompletion
	// says the same from the other side).
	b.d.dropTaskID(ord)
	b.d.t.forgetTaskID(ord)

	b.run.collectOutput(ord)

	if err := b.run.outs.stage(ctx, b.d.t.miState, ord); err != nil {
		b.fail(ctx, err)

		return
	}

	// a completed iteration IS the observable transition (ADR-033, §2.2): the
	// whole N-iteration run is one step execution emitting no track events, so
	// without this post the position never persists.
	if err := b.d.postPosition(ctx, b.completed, 1, b.run.states); err != nil {
		b.fail(ctx, err)

		return
	}

	if b.err != nil || b.stopping {
		return
	}

	stop, err := b.d.parallelStep(ctx, it, b.run.n, b.completed, b.terminated)
	if err != nil {
		b.fail(ctx, err)

		return
	}

	if stop {
		b.stopping = true

		// a teardown failure becomes the RUN's error rather than an early
		// return, for the same reason fail exists.
		b.err = b.d.stopRemaining(ctx, b.run, true)
	}
}

// counted says that the result of an iteration has been recorded. Until then the
// iteration neither works nor waits, so the activity isn't released and the result can't
// get lost. The one that stops the others stays in the set: they still seem to wait until
// each has noticed, and the activity must not be released meanwhile.
func (b *parallelBarrier) counted(ord int) {
	if !b.stopping {
		b.d.dropFanned(b.run.execs[ord])
	}
}

// parkIterations parks every iteration's wait, one at a time on the decorator's
// own goroutine, and reports which of them ended up holding one.
//
// All N are parked BEFORE any is applied, because that is what "parallel"
// means for a Multi-Instance holding work: every iteration is outstanding at
// once — N tasks in the distributor's inbox, N people able to act.
func (d *iterDecorator) parkIterations(
	insts map[int]activityExec, step *stepInfo,
) (map[int]bool, error) {
	parked := map[int]bool{}

	for _, ord := range sortedOrdinals(insts) {
		le, leaf := insts[ord].(*nodeExec)
		if !leaf {
			continue
		}

		if err := d.parkIteration(le, step); err != nil {
			return nil, err
		}

		// asked of the EXECUTION, which owns its own wait (ADR-025, §2.13),
		// and of the subscription set for an event wait — never of anything
		// a delivery can clear underneath us.
		if le.parked.Load() || d.waitingFor(ord) {
			parked[ord] = true
		}
	}

	return parked, d.armFanOut(step)
}

// parkIteration parks one iteration of a fan-out. The wait for an event is only declared:
// armFanOut arms it.
func (d *iterDecorator) parkIteration(e *nodeExec, step *stepInfo) error {
	if done, err := d.t.checkActivityWaitKind(e, step.node, false); done {
		return err
	}

	en, err := d.t.declareWait(e, step.node, false)
	if err != nil || en == nil {
		return err
	}

	for _, def := range en.Definitions() {
		d.awaiting(def, e.ord)
	}

	return nil
}

// armFanOut registers the activity for the events that its iterations wait for. The
// decorator does it once and only after every iteration has declared its wait: the
// subscription brings all their keys to the broker, and a message that came earlier
// would find nobody (ADR-006, §2.4 and §2.9.5). The engine doesn't hold these waits, so
// the instance stays in memory (#412).
func (d *iterDecorator) armFanOut(step *stepInfo) error {
	en, ok := step.node.(flow.EventNode)
	if !ok {
		return nil
	}

	for _, def := range en.Definitions() {
		if !d.awaited(def) {
			continue
		}

		if err := d.t.instance.RegisterEvent(d, def); err != nil {
			return registrationErr(en, def, err)
		}
	}

	return nil
}

// launchAll runs every iteration on a goroutine of its own — the shape for
// iterations that hold no wait, and for a composite's child scopes.
func (d *iterDecorator) launchAll(ctx context.Context, run parallelRun) {
	for ord, e := range run.execs {
		go func(ord int, e activityExec) {
			_, err := e.run(ctx)

			// the report is outstanding until the barrier has ACCOUNTED for
			// it, not merely received it: the activity's recorded position
			// advances in took, and a release between the two would persist a
			// checkpoint that has not heard about this iteration.
			d.delivering()

			run.done <- iterationDone{ord: ord, err: err}
		}(ord, e)
	}
}

// classifyPass classifies the node for the execution running THIS pass, so a
// waiting node parks as that pass rather than as the activity — see runPass.
//
// A composite iteration is not a node execution and answers through its scope,
// so only a leaf's executor is named.
func (d *iterDecorator) classifyPass(e activityExec, step *stepInfo) error {
	if le, leaf := e.(*nodeExec); leaf {
		return d.t.checkNodeTypeFor(le, step.node, false)
	}

	return d.t.checkNodeType(step.node, false)
}

// sortedOrdinals returns the iteration set's ordinals in ascending order, so a
// fan-out parks and announces its tasks in a reproducible order — two runs of
// one model must not disagree about which iteration was offered first.
func sortedOrdinals(insts map[int]activityExec) []int {
	ords := make([]int, 0, len(insts))
	for ord := range insts {
		ords = append(ords, ord)
	}

	sort.Ints(ords)

	return ords
}

// applyParallel is the leaf fan-out's N-of-N barrier, run as SERIAL
// APPLICATION on the decorator's goroutine (ADR-025, §2.15a).
//
// It waits for deliveries, and applies each one where it arrives: bind the
// payload into that iteration's frame, run its node, record its output. One at
// a time, so the node — which is the token's, shared by every iteration — is
// only ever touched by one execution.
//
// A RELEASE is not a failure: the loop taking the track away leaves every
// outstanding approval where it is, in the distributor's inbox, and the
// activity resumes from its recorded position when the iteration comes back.
func (d *iterDecorator) applyParallel(
	ctx context.Context, it miIterator, run parallelRun, step *stepInfo,
) ([]*flow.SequenceFlow, error) {
	t := d.t
	b := &parallelBarrier{d: d, run: run, completed: run.n - run.launched}

	if err := d.applyUnparked(ctx, it, b, step); err != nil {
		return nil, err
	}

	outstanding := len(run.parked)

	for outstanding > 0 && !b.stopping {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()

		case <-t.dehydrateCh:
			t.updateState(TrackDehydrated)

			return nil, errStopped

		case <-d.deliveries():
			for _, dlv := range d.takeDeliveries() {
				applied, err := d.applyDelivery(ctx, it, b, step, run, dlv)
				if err != nil {
					return nil, err
				}

				if applied {
					outstanding--
				}
			}
		}

		if b.err != nil {
			return nil, b.err
		}
	}

	// the completionCondition has canceled the rest
	b.terminated = run.n - b.completed

	return d.finishParallel(ctx, it, run, b, step)
}

// applyUnparked runs each iteration that holds no wait, in its turn: it has nothing to be
// delivered, so waiting for one would hang the activity. A single node parks all its
// iterations or none of them today, but the barrier must not depend on that — the shapes
// are decided per iteration, in its own data.
func (d *iterDecorator) applyUnparked(
	ctx context.Context, it miIterator, b *parallelBarrier, step *stepInfo,
) error {
	for _, ord := range sortedOrdinals(b.run.execs) {
		e, leaf := b.run.execs[ord].(*nodeExec)
		if !leaf || b.run.parked[ord] {
			continue
		}

		err := d.applyOne(ctx, it, b, step, e, iterationDelivery{ord: ord})
		if err != nil {
			return err
		}

		// a failure or the completionCondition has stopped the rest
		if b.stopping {
			return b.err
		}
	}

	return nil
}

// applyDelivery applies one delivery of a batch and reports whether it ended an
// iteration's wait. Either way the delivery is no longer in flight afterwards
// (see eventSubs.takeDeliveries).
func (d *iterDecorator) applyDelivery(
	ctx context.Context,
	it miIterator,
	b *parallelBarrier,
	step *stepInfo,
	run parallelRun,
	dlv iterationDelivery,
) (bool, error) {
	defer d.delivered()

	// the iteration before it in the batch has ended the activity, and this one with it
	if b.stopping {
		return false, nil
	}

	e, leaf := run.execs[dlv.ord].(*nodeExec)
	if !leaf {
		return false, nil // an ordinal nothing is running — a late drop
	}

	// APPLIED ONCE PER ORDINAL. A second delivery for an iteration already
	// applied is dropped rather than counted: decrementing twice would end the
	// barrier one approval early, and the iteration whose delivery never came
	// would be abandoned holding a task somebody is still looking at.
	if e.finished.Load() {
		return false, nil
	}

	if err := d.applyOne(ctx, it, b, step, e, dlv); err != nil {
		return false, err
	}

	// the track ran this iteration's node, and now it waits for the others again
	if b.err == nil && d.anyWaiting() {
		d.t.updateState(TrackWaitForEvent)
	}

	return true, nil
}

// applyOne applies ONE iteration's completion, start to finish, before any
// other is looked at.
func (d *iterDecorator) applyOne(
	ctx context.Context,
	it miIterator,
	b *parallelBarrier,
	step *stepInfo,
	e *nodeExec,
	dlv iterationDelivery,
) error {
	t := d.t

	// the node is handed the delivery and then run for THIS iteration, with
	// nothing in between. What was delivered is kept by the iteration and never by
	// the node (ADR-006, §2.9.1).
	d.delivering()
	defer d.delivered()

	// AN ITERATION THAT HELD NO WAIT has nothing to be handed: it is simply
	// run, in its turn. Only a delivery carries a definition.
	if dlv.def != nil {
		if err := t.deliver(ctx, dlv.def, e); err != nil {
			b.fail(ctx, err)

			return nil
		}
	}

	_, err := t.executeNodeAs(ctx, step, activityIteration{
		exec:     e,
		local:    e.local,
		capture:  e.capture,
		delivery: e.delivery,
	})

	e.delivery = nil

	// its wait is over and its node has run: the iteration is neither parked
	// nor executing from here (see track.iterationsBusy).
	e.parked.Store(false)
	e.finished.Store(true)

	if err != nil {
		if errors.Is(err, errStopped) || errors.Is(err, errDehydrated) {
			return err
		}

		b.fail(ctx, err)

		return nil
	}

	b.took(ctx, it, dlv.ord)

	return nil
}

// awaitParallel runs the N-of-N barrier: it takes each completion in arrival
// order, advances the counts, throws the behavior event and tests the
// completionCondition — canceling the iterations still running when it fires
// (ADR-025, §2.7). It drains every launched report whatever happens, so no
// iteration goroutine is left writing into a run nobody is reading.
func (d *iterDecorator) awaitParallel(
	ctx context.Context, it miIterator, run parallelRun, step *stepInfo,
) ([]*flow.SequenceFlow, error) {
	t := d.t

	// the iterations a restore found already complete count as completed from
	// the start: their outputs are in the restored staging, and the ADR-025,
	// §2.9 attributes must not report them as still to come.
	b := &parallelBarrier{d: d, run: run, completed: run.n - run.launched}

	released := false

	for range run.launched {
		res := <-run.done

		if res.err != nil {
			// THE LOOP RELEASED THE ACTIVITY (ADR-007, §2.4). Every iteration is being
			// taken away, not failing: the release already set TrackDehydrated, each
			// wait is externalized to its holder, and the parked work stays in the
			// distributor's inbox.
			//
			// Failing here instead would cancel the iterations that had not
			// woken yet, and a canceled iteration takes awaitTrigger's
			// ctx.Done() branch — which sets TrackCanceled OVER the
			// TrackDehydrated the first one set. The track then ends as
			// evEnded rather than evDehydrated, and cleanupTask withdraws
			// every task the fan-out had announced: N people lose the work
			// in their inbox because the engine put the iteration to sleep.
			//
			// The state is what distinguishes a release from a cancellation
			// — errStopped alone cannot, since it covers both.
			if (errors.Is(res.err, errStopped) ||
				errors.Is(res.err, errDehydrated)) &&
				t.inState(TrackDehydrated) {
				released = true

				d.delivered()

				continue
			}

			// an iteration WE stopped is terminated, not failed: it reports
			// the cancellation of the context this decorator closed. A
			// cancellation from above is the caller's, and faults like any
			// other error.
			if b.stopping && ctx.Err() == nil {
				b.terminated++

				d.delivered()

				continue
			}

			b.fail(ctx, res.err)

			continue
		}

		b.took(ctx, it, res.ord)
		b.counted(res.ord)
		d.delivered()
	}

	if b.err != nil {
		return nil, b.err
	}

	// a released activity publishes nothing and settles no counts: it is
	// mid-flight and stays that way durably. run() unwinds on errStopped
	// without faulting the track.
	if released {
		return nil, errStopped
	}

	return d.finishParallel(ctx, it, run, b, step)
}

// finishParallel settles the activity once every iteration is accounted for:
// the ADR-025, §2.9 counts, the durable account, the assembled output, and
// the one traversal of the activity's outgoing flow.
func (d *iterDecorator) finishParallel(
	ctx context.Context, it miIterator, run parallelRun, b *parallelBarrier,
	step *stepInfo,
) ([]*flow.SequenceFlow, error) {
	t := d.t

	// the terminated count is only whole once every iteration has reported, so
	// the ADR-025, §2.9 attributes settle here. PARALLEL: every iteration exists
	// from activation, so outstanding IS running and the derivation satisfies
	// the sum.
	if err := t.bindMICounters(
		run.n, run.n-b.completed-b.terminated,
		b.completed, b.terminated); err != nil {
		return nil, err
	}

	// and the durable account, which outlives the activity the counts end
	// with (ADR-025, §2.9.2).
	d.recordIteration(run.n, b.completed, b.terminated)

	if err := d.publishResults(it); err != nil {
		return nil, err
	}

	t.miState = nil
	t.setLoopCounter(0)

	flows, err := t.chooseFlows(ctx, step.node)
	if err != nil {
		return nil, err
	}

	t.updateState(TrackProcessStepResults)

	return flows, nil
}

// sequentialStep publishes the post-drain counts, throws the behavior event
// and evaluates the completionCondition — the sequential twin of
// parallelStep, in the same order: bind, throw, evaluate.
//
// The ORDER is the point: the rebind comes BEFORE the evaluation, so the
// condition sees the iteration that just completed (ADR-025, §2.7).
// Evaluating first would read what bindIteration published at the START of
// the pass, one completion behind, and `numberOfCompletedInstances >= 2`
// would stop a five-iteration activity after THREE.
//
// active is 0 throughout: the pass has drained and the next one binds its
// own 1 (ADR-025, §2.9 — a sequential activity honors the cap).
func (d *iterDecorator) sequentialStep(
	ctx context.Context, it miIterator, n int,
) (bool, error) {
	t, mi, step := d.t, d.mi, d.step

	if err := t.bindMICounters(n, 0, t.miState.completed, 0); err != nil {
		return false, err
	}

	d.recordIteration(n, t.miState.completed, 0)

	if err := t.throwMIBehavior(
		ctx, mi, step.node, t.miState.completed); err != nil {
		return false, err
	}

	if t.miState.completed >= n || mi.CompletionCondition() == nil {
		return false, nil
	}

	met, err := it.evalCompletion(ctx, t, step.node)
	if err != nil || !met {
		return false, err
	}

	// a fired completionCondition CANCELS the iterations that will now never
	// run, and they count as terminated (ADR-025, §2.9); publishing 0 would
	// leave a terminal state whose counts don't add up to n.
	if err := t.bindMICounters(
		n, 0, t.miState.completed, n-t.miState.completed); err != nil {
		return false, err
	}

	d.recordIteration(n, t.miState.completed, n-t.miState.completed)

	return true, nil
}

// parallelStep is the barrier's per-completion work: publish the running
// ADR-025, §2.9 counts, throw this completion's behavior event, then test the
// completionCondition. It reports whether the condition fired.
func (d *iterDecorator) parallelStep(
	ctx context.Context, it miIterator, n, completed, terminated int,
) (bool, error) {
	t, mi := d.t, d.mi

	// PARALLEL, as above: outstanding is running.
	if err := t.bindMICounters(
		n, n-completed-terminated, completed, terminated); err != nil {
		return false, err
	}

	if err := t.throwMIBehavior(ctx, mi, d.step.node, completed); err != nil {
		return false, err
	}

	if completed >= n || mi.CompletionCondition() == nil {
		return false, nil
	}

	return it.evalCompletion(ctx, t, d.step.node)
}

// iterationFor builds iteration ord: its OWN step (siblings must not race on
// one step's state), its own frame-local data (ADR-025, §2.2), and — when the
// activity assembles output — the capture that takes its result before the
// commit makes the output's name a shared one.
//
// A COMPOSITE iteration's capture is returned alongside the executor rather
// than read back off it: the fan-out has to collect those loop-side, and the
// builder is the one place that knows whether this iteration has one. Asking
// the executor instead would mean asking what KIND of executor it is, which
// is the one question the composition exists to make unanswerable (ADR-025,
// §2.13a). A leaf iteration captures through its own frame and returns nil.
func (d *iterDecorator) iterationFor(
	ctx context.Context, ord int, outs *iterationOutputs,
) (activityExec, *iterationCapture, error) {
	st := d.t.miState

	if d.composite {
		return d.compositeIterationFor(ctx, ord)
	}

	local, err := iterationLocals(ctx, st, ord,
		d.t.scopePath.String(), d.iterKind(), d.step.node)
	if err != nil {
		return nil, nil, err
	}

	e := &nodeExec{
		t:     d.t,
		step:  &stepInfo{node: d.step.node, inFlow: d.step.inFlow},
		ord:   ord,
		local: local,

		iteration: true,
	}

	if st.staging != nil || d.results != nil {
		e.capture = func(f *scope.Frame) error {
			if st.staging != nil {
				outs.take(ctx, ord, f, st.outputItem)
			}

			// the DECLARED result is taken from the same frame, before the commit
			// makes the name a shared one — and for a map, the key is evaluated here
			// too, which is what lets it use something this iteration produced
			// (ADR-025, §2.6.1).
			return d.results.take(ctx, d.t.instance, f, ord)
		}
	}

	return e, nil, nil
}

// compositeIterationFor builds iteration ord of a PARALLEL composite: its own
// child scope, the per-iteration data published there, and the cell its
// output is read into before that scope closes.
//
// The three fields are what separate a fanned-out iteration from a sequential
// pass, which opens the node's own scope with none of them. The loop applies
// them; the executor only carries them, because deriving the segment
// loop-side would move the sequential path's data paths.
func (d *iterDecorator) compositeIterationFor(
	ctx context.Context, ord int,
) (activityExec, *iterationCapture, error) {
	st := d.t.miState

	e := newScopeExec(d.t, &stepInfo{
		node: d.step.node, inFlow: d.step.inFlow,
	}, ord)

	e.iterKind = d.iterKind()
	e.segment = scopeSegment(d.step.node) + "-" + strconv.Itoa(ord)

	// the 0-based loopCounter, the engine's own names, and the split input item
	// when the iteration is collection-driven — bound at the iteration's own scope, which is
	// what makes them concurrency-safe where the sequential slice's
	// host-scope binds are not.
	e.binds = append([]miBinding{{name: data.LoopCounterName, value: ord}},
		iterationBindings(
			d.t.scopePath.String(), d.iterKind(), d.step.node, ord)...)

	if st != nil && st.collection != nil {
		elem, err := st.collection.GetAt(ctx, ord)
		if err != nil {
			return nil, nil, err
		}

		e.binds = append(e.binds,
			miBinding{name: st.inputItem, value: elem})
	}

	item := ""
	if st != nil && st.staging != nil {
		item = st.outputItem
	}

	e.capture = newIterationCapture(item, d.results, ord)

	return e, e.capture, nil
}

// iterationLocals builds iteration ord's own data: the 0-based loopCounter
// and, for a collection-driven Multi-Instance, the element split off at that
// ordinal. They are bound frame-local, so the iterations of one activity
// cannot overwrite each other's (ADR-025, §2.2).
func iterationLocals(
	ctx context.Context, st *miState, ord int,
	scopePath, kind string, node flow.Node,
) ([]data.Data, error) {
	counter, err := data.ReadyValueParameter(
		data.LoopCounterName, values.NewVariable(ord))
	if err != nil {
		return nil, err
	}

	local := make([]data.Data, 0, 5)
	local = append(local, counter)

	// the engine's own names for the same execution, built by the one
	// builder every publication path shares (iterationvars.go).
	vars, err := iterationVars(scopePath, kind, node, ord)
	if err != nil {
		return nil, err
	}

	local = append(local, vars...)

	if st.collection == nil {
		return local, nil
	}

	elem, err := st.collection.GetAt(ctx, ord)
	if err != nil {
		return nil, err
	}

	item, err := data.ReadyValueParameter(
		st.inputItem, datumValue(elem))
	if err != nil {
		return nil, err
	}

	return append(local, item), nil
}

// iterationOutputs holds each parallel iteration's captured output until the
// decorator stages it. An iteration writes ONLY its own slot, from its own
// goroutine, and the decorator reads that slot only after the iteration's
// completion arrives over the channel — so the handoff is ordered without a
// lock, and the staging collection (which is not safe for concurrent use)
// is written on the decorator's goroutine alone.
type iterationOutputs struct {
	values []any
	filled []bool
}

func newIterationOutputs(n int) *iterationOutputs {
	return &iterationOutputs{values: make([]any, n), filled: make([]bool, n)}
}

// take records iteration ord's declared output, resolved through its own
// frame. Frame-first resolution is the point: the value a node produced is
// still the iteration's own there, whereas the same name in the shared
// container scope is whatever sibling committed last.
func (o *iterationOutputs) take(
	ctx context.Context, ord int, f *scope.Frame, name string,
) {
	d, err := f.GetData(name)
	if err != nil {
		// an iteration that produced no output leaves its slot nil, as a canceled
		// one does (ADR-025, §2.7) — an activity whose output is optional is not an
		// error here.
		return
	}

	o.set(ord, iterationResult(ctx, d.Value()))
}

// set records iteration ord's output directly. It is how a COMPOSITE
// iteration reports: its value was read loop-side from a child scope that
// has since closed, so there is no frame left to resolve it through.
func (o *iterationOutputs) set(ord int, v any) {
	o.values[ord] = v
	o.filled[ord] = true
}

// stage writes iteration ord's captured output into its positional slot. A
// no-op when the activity assembles no output, or when the iteration
// produced none — that slot keeps its nil, as a canceled one does.
func (o *iterationOutputs) stage(
	ctx context.Context, st *miState, ord int,
) error {
	if st == nil || st.staging == nil || !o.filled[ord] {
		return nil
	}

	return st.staging.SetAt(ctx, ord, o.values[ord])
}

// presizedStaging returns the staging collection pre-sized to n, carrying
// over whatever a restored position had already staged. SetAt replaces
// rather than appends, so an out-of-order parallel completion needs its
// slot to exist before it writes.
func presizedStaging(
	ctx context.Context, staged *values.Array[any], n int,
) *values.Array[any] {
	sized := values.NewArray[any](make([]any, n)...)

	for i, el := range staged.GetAll(ctx) {
		if i >= n || el == nil {
			continue
		}

		if err := sized.SetAt(ctx, i, el); err != nil {
			// a slot that will not take a value it already held is not
			// recoverable here; the pre-sized array stands and the slot
			// keeps its nil, which the publish reports as a hole.
			continue
		}
	}

	return sized
}

// newNodeExec builds the executor for one iteration of a leaf activity.
func newNodeExec(t *track, step *stepInfo, ordinal int) *nodeExec {
	return &nodeExec{t: t, step: step, ord: ordinal}
}

// forIteration reports whether e is one of several executions of its activity.
func (e *nodeExec) forIteration() bool { return e != nil && e.iteration }

// run executes the node once, as this iteration.
func (e *nodeExec) run(ctx context.Context) ([]*flow.SequenceFlow, error) {
	return e.t.executeNodeAs(ctx, e.step, activityIteration{
		exec:    e,
		local:   e.local,
		capture: e.capture,
	})
}

// awaits reports an event wait, which is the only kind a leaf can hold: a
// leaf opens no scope and owns no child instance.
//
// It answers from its own parked flag, and an execution that is alone on its
// track also from the track's state.
func (e *nodeExec) awaits() awaitKind {
	if e.parked.Load() {
		return awaitEvent
	}

	// An execution that is alone on its track still derives from it, because
	// a node parks through paths that mark the track and never reach an
	// executor — a born-parked waiter, a restored one. A plain activity and
	// a sequential pass are both alone in that sense, so the reading is
	// exact for them.
	if !e.concurrent && e.t.inState(TrackWaitForEvent) {
		return awaitEvent
	}

	return awaitNothing
}

// subscriber: a leaf execution is its own subscriber, so the per-trigger rule
// in armWaiters applies (ADR-006, §2.9.5).
func (e *nodeExec) subscriber() activitySubscriber { return nil }

// state reports this iteration in the iteration vocabulary.
func (e *nodeExec) state() iterationState {
	a := e.awaits()

	return iterationState{
		ordinal: e.ord,
		await:   a,
		done:    a == awaitNothing && e.step.state == StepEnded,
	}
}

// runPass executes ONE iteration of a sequential activity through the
// executor the decorator holds for it. It lives on the decorator because the
// decorator OWNS the iteration (ADR-025, §2.13) — leaving it on the track
// would split the driver across both types, the decorator delegating back to
// the track. The pass: bind, run the iteration, take its output, post the
// pass of a leaf to the loop's iteration mirror, publish the counts, throw the
// behavior event, and evaluate the completionCondition. stop reports a fired
// condition, posted to the mirror over the protocol.
//
// The pass is the same for a leaf and a composite except in what happens
// AROUND the iteration's run, and those three points are guarded here rather
// than duplicated into a second driver — see each guard for why it exists.
func (d *iterDecorator) runPass(
	ctx context.Context, it miIterator, i, n int,
) (bool, error) {
	t, step := d.t, d.step

	t.setLoopCounter(i)

	// bind loopCounter, the ADR-025, §2.9 counts and inputItem=collection[i] at
	// the host scope — the activity's frame resolves them by walk-up, exactly as
	// a seeded composite body does.
	if err := it.bindIteration(ctx, t, i); err != nil {
		return false, err
	}

	// re-arm the step for another execution (the same idiom a Standard Loop
	// pass uses):
	// finalizeNodeExecution ended the previous pass. A composite executes
	// its node ONCE, on exit, so its step is never re-armed — its
	// iterations open scopes rather than re-running it.
	// runIteration stores the iteration before calling this, and nothing else
	// calls it — so the handle is always set here, where the two other
	// Load sites guard because they answer the LOOP, which can ask between
	// iterations. Failing loudly beats a nil dereference three frames down
	// if a future caller breaks that.
	h := d.live.Load()
	if h == nil {
		return false, errs.Invariant(
			"no live instance for %q at ordinal %d", d.step.node.Name(), i)
	}

	if !d.composite {
		step.state = StepCreated

		// re-classify the node for THIS pass. Arming and parking are keyed to a
		// token arriving, and an in-place iteration arrives once — so without this
		// the pass runs a waiting node without waiting, which is #313's defect. The
		// decorator does it because the decorator is what re-runs the node; the
		// subscription bookkeeping underneath is idempotent for an ordinal already
		// recorded, so a node that does not wait pays nothing.
		//
		// FOR THIS PASS'S EXECUTION, not for the track. An iterated activity
		// is parked by its iterations rather than by the arrival that reaches
		// it — the arrival happens once however many passes run — so a
		// classification that named no execution would be skipped as that
		// arrival, and the pass would run its waiting node without waiting.
		// Naming the execution is also what gives each pass its own
		// parked-work identity: three passes over a User Task are three
		// offers, one at a time (ADR-020, §2.12).
		if err := d.classifyPass(h.e, step); err != nil {
			return false, err
		}
	}

	if _, err := h.e.run(ctx); err != nil {
		return false, err
	}

	if err := d.captureOutput(ctx, i); err != nil {
		return false, err
	}

	t.miState.completed++

	// a sequential decorator holds at most one iteration, so its live set
	// is the pass about to run — the completed count IS the position, and
	// restore resumes at it (seedSequentialStart).
	//
	// A COMPOSITE does not post: the loop already advanced the mirror from
	// the drain it delivered (markIterDrain), which is strictly earlier
	// than this point. Posting here as well would be harmless but would
	// widen the window in which a capture sees a drained iteration still
	// counted as running.
	if !d.composite {
		if err := d.postPosition(ctx, t.miState.completed, 1, nil); err != nil {
			return false, err
		}
	}

	stop, serr := d.sequentialStep(ctx, it, n)
	if serr != nil {
		return false, serr
	}

	if stop {
		if _, err := t.instance.scopeExchange(ctx,
			scopeRequest{op: scopeNote, host: t}); err != nil {
			return false, err
		}
	}

	return stop, nil
}

// captureOutput reads the iteration's declared output item from the host
// scope — where the leaf's UploadData just committed it — into the staging
// slot for ordinal i (ADR-025, §2.6); a no-op when the activity assembles no
// output.
//
// A COMPOSITE iteration's output is not here to be read: it lives in that
// iteration's child scope, which is already closed by the time this returns.
// The loop takes it from there before closing (captureSequentialOutput) — the
// only moment it exists.
func (d *iterDecorator) captureOutput(ctx context.Context, i int) error {
	if d.composite {
		return nil
	}

	t := d.t
	st := t.miState
	if st == nil || st.staging == nil {
		return nil
	}

	out, err := t.instance.sc.plane.GetData(t.scopePath, st.outputItem)
	if err != nil {
		return err
	}

	return st.staging.SetAt(ctx, i, iterationResult(ctx, out.Value()))
}
