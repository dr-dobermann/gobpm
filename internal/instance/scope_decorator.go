package instance

import (
	"context"
	"errors"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// scopeOp is the operation a scopeRequest asks the single-writer loop to
// perform for an off-loop iteration decorator (ADR-025, §2.13). scopeOpen
// serves EVERY iteration that is a child scope — a serial pass and one of N
// fanned out alike: a decorator that holds its iterations as executors counts
// its own completions, and each iteration waits on its own drain instead of
// queueing onto the host's single park.
type scopeOp int

const (
	// scopeOpen opens one child scope — for a plain composite, a serial pass or
	// a fanned-out iteration — and records the host as parked for its drain.
	scopeOpen scopeOp = iota
	// scopeNote informs the loop's iteration mirror that the runner's
	// completionCondition fired — the one decorator decision the loop cannot
	// observe from the open/drain protocol.
	scopeNote
	// scopeIterPost advances the loop's iteration mirror with the decorator's
	// own executor set (ADR-025, §2.13): n carries the completed count, insts
	// the per-ordinal states. The roundtrip is the fence that makes the miState
	// reads safe.
	//
	// It serves a parallel Multi-Instance, leaf and composite, and a sequential
	// leaf one. A sequential composite's position rides the drain
	// (markIterDrain), and a Standard Loop asks by scopeSave: its position is
	// the pass number that the track has. A leaf has no choice —
	// it opens no scope, so its mirror cannot ride the open/drain protocol at
	// all. A parallel COMPOSITE could in principle be derived from
	// its open scopes, but only between its first open and its last drain: the
	// window before the fan-out has opened anything is indistinguishable from a
	// finished activity, and it is exactly where a restore would lose the set.
	// One authority for both parallel realizations is the simpler contract.
	scopeIterPost
	// scopeSave asks for a record after a pass of a Standard Loop over a leaf
	// (ADR-033, §2.2).
	scopeSave
	// scopeCancelInstances tears down the still-open iteration scopes of one
	// host and reports how many, or withdraws the waits of a leaf's iterations. It is
	// asked by whoever CANCELED rather than by the iterations themselves: an iteration wakes from awaitDrain on a
	// canceled context, and scopeRoundtrip honors ctx, so a request sent on the
	// way out would fail and leak the scope it meant to close.
	scopeCancelInstances
)

// scopeRequest is a looped composite's off-loop iteration decorator asking the
// single-writer loop to perform a scope operation (op) for one iteration step
// (ADR-025, §2.12): host is the composite host track, node is the composite
// node, and reply carries the loop's verdict back to the decorator's runner
// goroutine. For a serial open the pass ordinal is bound as loopCounter by the
// decorator itself, off the loop — a plane write, mutex-safe like the leaf
// loop's bind — so it is set before the continuation test reads it and before
// the scope opens.
type scopeRequest struct {
	host  *track
	node  flow.Node
	reply chan scopeReply
	// canceled is closed when the requester no longer needs the answer: the Done
	// of the context it asks under. scopeExchange sets it.
	canceled <-chan struct{}
	// drain is the channel the requesting INSTANCE waits on for its scope's
	// completion. Recorded on the entry, closed when the scope drains.
	drain chan struct{}
	// capture is the cell this iteration's output is read into, before its
	// scope closes. nil when the activity assembles no output.
	capture *iterationCapture
	// segment overrides the child scope's path segment. Empty means the node's
	// own `sp-<id>`, which is what a sequential pass and a plain composite use;
	// a FANNED-OUT iteration passes `sp-<id>-<ordinal>` so its N siblings get
	// distinct scopes (ADR-025, §2.9.3a). The executor decides, because deriving
	// it here would move the sequential path's data paths and observability
	// facts.
	segment string
	// iterKind names the iteration shape, for the mirror the loop keeps
	// (ADR-025, §2.13a). Declared by the REQUESTER for the same reason iterating
	// is: a loop that derived it from the node would be a driver asking what
	// kind of iteration a node drives. Empty when iterating is false.
	iterKind string
	// insts carries the decorator's executor set to the loop's iteration mirror
	// on a scopeIterPost (ADR-025, §2.13) — the per-ordinal states the record
	// persists, from the one component that knows them all.
	insts []checkpoint.IterationEntry
	// last is the parallel iteration that completed last, with insts.
	last *int
	// binds are the per-iteration data items published at the CHILD scope
	// before its body is seeded — the 0-based loopCounter, and the split
	// input item when the iteration is collection-driven. Each iteration, one of a
	// sequential activity too, has a scope of its own.
	binds []miBinding
	op    scopeOp
	// completed is the completed-iteration count a scopeIterPost carries.
	completed int
	// factOrdinal is the ordinal this scope's lifecycle facts carry, or -1
	// to omit the attribute. A fanned-out iteration reports its own; a
	// serial pass reports the host's pass counter; a plain composite has
	// none. Supplied rather than derived, for the same reason as iterating.
	factOrdinal int
	// ordinal is the iteration's own 0-based index, reported as its Opened fact
	// (ADR-025, §2.13b.1f) rather than the host's shared loopCounter. Read only
	// when segment is set, since that is what marks a per-iteration open.
	ordinal int
	// iterating says this open belongs to an activity that runs its node more
	// than once, so the loop keeps a position mirror for the capture (ADR-033,
	// §2.10) and reports the pass ordinal on the scope's facts.
	//
	// The REQUESTER declares it: a loop that asked the node whether it iterates
	// would be a driver knowing something the decorator owns (ADR-025, §2.13a).
	// Answering from the executor costs one bool and puts the knowledge where it
	// already lives.
	iterating bool
	// persist marks this open as an observable lifecycle transition, so the
	// loop takes a checkpoint once the scope is up (ADR-033, §2.2).
	//
	// Only the WHOLE activity's open is one: a plain composite entering its body
	// is a token's step, while a decorator's per-pass open is interior to one
	// step and persists through the position post instead. The requester
	// decides, because the loop must not ask whether the node iterates (ADR-025,
	// §2.13a).
	//
	// Checkpointing every open would re-run a restored sequential pass, because
	// a document captured mid-pass records the position that pass has not
	// reached yet.
	persist bool
	// leaf says that the iterations a scopeCancelInstances ends have no scopes, only
	// waits.
	leaf bool
	// conditionMet says that a scopeCancelInstances comes from the completionCondition.
	conditionMet bool
	// counted is how many executions of the track a scopeIterPost adds to the
	// completed ones: they are no longer ahead of the record (track.ahead).
	counted int32
}

// iterationCapture is one fanned-out composite iteration's output slot.
//
// A composite's output lives in a child scope that is about to close, so
// unlike a leaf's frame capture it cannot be read off the loop. It does not
// need a lock either: the loop fills this cell before closing the entry's
// drain, and the iteration reads it only after that drain returns, so the
// close is the happens-before edge.
type iterationCapture struct {
	// value stays nil when the iteration produced no output: its slot is empty then
	// (ADR-025, §2.6).
	value any
	// err says why the result wasn't taken. The executor returns it, so it fails the
	// activity, as it does for a task, and not the instance.
	err error
	// results is the declared result of the activity (ADR-025, §2.6.1), nil when it
	// declares none, and ord is the iteration that adds to it.
	results *resultAssembly
	// item is the output data item's name in the child scope.
	item string
	ord  int
}

// newIterationCapture makes the cell of iteration ord, or nil when there is nothing
// to read out of its scope. item is empty when the activity has no output collection.
func newIterationCapture(
	item string, results *resultAssembly, ord int,
) *iterationCapture {
	if item == "" && results == nil {
		return nil
	}

	return &iterationCapture{item: item, results: results, ord: ord}
}

// failed returns the error of a capture. A cell that nobody needed has none.
func (c *iterationCapture) failed() error {
	if c == nil {
		return nil
	}

	return c.err
}

// scopeReply is the loop's answer to a scopeRequest: the opened child path, or an
// error the decorator faults on.
type scopeReply struct {
	err       error
	scopePath scope.DataPath
}

// scopeRoundtrip hands req to the loop and blocks for the reply, honoring ctx and
// iteration shutdown — the runner-goroutine side of the scope protocol, cloned from
// taskRoundtrip. The decorator never touches loop-owned state directly; it waits
// only on channels the loop writes (scopeReq accept, then reply), so the wait graph
// is a DAG (decorator → loop), never a cycle.
func (inst *Instance) scopeRoundtrip(
	ctx context.Context,
	req scopeRequest,
) (scope.DataPath, error) {
	r, err := inst.scopeExchange(ctx, req)

	return r.scopePath, err
}

// scopeExchange is scopeRoundtrip's full-reply form: it hands req to the loop and
// returns the whole scopeReply.
// scopeRoundtrip is the thin path-only wrapper.
func (inst *Instance) scopeExchange(
	ctx context.Context,
	req scopeRequest,
) (scopeReply, error) {
	req.reply = make(chan scopeReply, 1)
	req.canceled = ctx.Done()

	select {
	case inst.scopeReq <- req:
	case <-inst.loopDone:
		return scopeReply{}, errs.New(
			errs.M("instance %q is not running", inst.ID()),
			errs.C(errorClass, errs.InvalidState))
	case <-ctx.Done():
		return scopeReply{}, ctx.Err()
	}

	r, stopped, err := awaitReply(ctx, req.reply, inst.loopDone)
	switch {
	case err != nil:
		return scopeReply{}, err
	case stopped:
		return scopeReply{}, errs.New(
			errs.M("instance %q stopped before scope reply", inst.ID()),
			errs.C(errorClass, errs.InvalidState))
	}

	return r, r.err
}

// counts says whether the position that a scopeIterPost brings has iteration ord as
// completed. Passes that run in turn have no set of iterations.
func (r *scopeRequest) counts(ord int) bool {
	if len(r.insts) == 0 {
		return ord < r.completed
	}

	return ord < len(r.insts) && r.insts[ord].State == iterationCompleted
}

// handleScopeRequest is the loop-side half of the scope protocol (mirroring
// handleTaskRequest): it runs on the loop goroutine and dispatches the decorator's
// request to the single-writer mutation it names: scopeNote and scopeIterPost
// advance the iteration mirror, scopeCancelInstances tears down the open iteration
// scopes, and scopeOpen opens the scope of a serial pass and of a fanned-out
// iteration alike.
func (ls *loopState) handleScopeRequest(ctx context.Context, req scopeRequest) {
	switch req.op {
	case scopeNote:
		if m, ok := ls.iter[req.host.ID()]; ok {
			m.conditionMet = true
		}

		req.reply <- scopeReply{}
	case scopeIterPost:
		m := ls.ensureIterMirror(req.host, req.iterKind)
		m.completed = req.completed
		m.instances = req.insts
		m.last = req.last
		// before the answer: the host may begin the next one after it
		req.host.ahead.Add(-req.counted)
		ls.settleCalls(req.host, req.counts)

		req.reply <- scopeReply{}

		// the post IS the observable transition (ADR-033, §2.2): a whole iteration
		// is ONE step execution emitting no track events, so without this the
		// position never persists. That covers the activation post too — a fan-out
		// that has decided which iterations to run has changed the iteration's
		// durable position, whether or not any of them has finished.
		ls.checkpointNow(ctx)
	case scopeSave:
		pass := req.host.loopCounterSnap()
		ls.settleCalls(req.host, func(ord int) bool { return ord < pass })

		req.reply <- scopeReply{}

		ls.checkpointNow(ctx)
	case scopeCancelInstances:
		ls.handleCancelIterations(ctx, req)
	default:
		ls.handleScopeOpen(ctx, req)
	}
}

// reattachScope re-binds a RESTORED scope to the fresh executor now asking for it
// (ADR-033, §2.10): the scope was rebuilt at loop start and its inner tracks
// respawned, so there is nothing to open or seed — only to hand the iteration the
// channel and the cell it will read its result from.
func (ls *loopState) reattachScope(
	ctx context.Context,
	req scopeRequest,
	child scope.DataPath,
	entry *scopeEntry,
) {
	ls.waiting[req.host.ID()] = struct{}{}

	if req.iterating {
		ls.ensureIterMirror(req.host, req.iterKind)
	}

	// A RESTORED entry does not know it belongs to an iteration: restore
	// rebuilds it from the scope table, which records the path and its host but
	// not who drives it. The re-attaching executor declares that here, the same
	// way a fresh open does — and it has to, because markIterDrain ignores a
	// non-iterating entry: without this the mirror's completed count never
	// advances after a restore, the position record stays at zero, and a
	// sequential composite re-runs its first pass on every wake, forever.
	entry.iterating = req.iterating

	entry.awaitAttach = false

	// the re-attaching iteration is a NEW executor over an old scope, so the
	// entry adopts its channel AND its output cell: the restored scope was
	// rebuilt by the loop and has neither of its own. Without the cell a resumed
	// iteration's output would be read from nowhere and its slot would stay nil,
	// which reads downstream as an iteration that produced nothing.
	entry.drain = req.drain
	entry.capture = req.capture

	req.reply <- scopeReply{scopePath: child}

	// a drain or an end that arrived before the re-attach completes now — the roundtrip
	// above is the fence that makes the host state loop-readable.
	switch {
	case entry.endPending != "":
		ls.endScopeEarly(ctx, child, entry, entry.endPending)

	case entry.drainPending:
		entry.drainPending = false
		ls.completeScope(ctx, child, entry)
	}
}

// seedOpenedScope publishes into a freshly-opened child scope everything the
// body must resolve by name before it is seeded:
//
//   - a compensation event-sub handler's ledger snapshot. Reads inside the
//     handler resolve child-first, so the snapshot shadows the live parent
//     data and the handler's own writes die with the scope (#435). It rides
//     the HOST, which is why the executor-driven open reaches it without the
//     request naming it.
//   - the composite's SubProcess-level Data Objects (ADR-030, §2.2).
//   - this iteration's per-pass data, published at its OWN scope so a
//     fanned-out sibling cannot overwrite it.
func (ls *loopState) seedOpenedScope(
	req scopeRequest, child scope.DataPath,
) error {
	if req.host.compScopeSeed != nil {
		if _, err := ls.inst.sc.plane.Commit(
			child, req.host.compScopeSeed...); err != nil {
			return errs.New(
				errs.M("couldn't seed compensation snapshot into %q",
					string(child)),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}
	}

	if err := seedDataObjects(ls.inst.sc.plane, req.node, child); err != nil {
		return err
	}

	return ls.bindValues(child, req.binds)
}

// bindValues commits the values of an iteration into its child scope. They are the engine's
// and no modeled change, so no DataChange facts are raised.
func (ls *loopState) bindValues(child scope.DataPath, binds []miBinding) error {
	if len(binds) == 0 {
		return nil
	}

	dd, err := localData(binds)
	if err != nil {
		return err
	}

	_, err = ls.inst.sc.plane.Commit(child, dd...)

	return err
}

// handleScopeOpen opens one child scope — of a plain composite, a serial pass or a
// fanned-out iteration — on the loop goroutine and replies to its executor (ADR-025,
// §2.12). It performs the single-writer mutations the off-loop executor must not do —
// open the data-plane child scope, register the entry, mark the host
// parked-for-drain, seed the inner tracks, and arm the scope handlers. Scope close
// stays on the drain path (completeScope), so no close request is needed here.
//
// The values of an iteration come in req.binds and are bound at the child scope here.
func (ls *loopState) handleScopeOpen(ctx context.Context, req scopeRequest) {
	// a terminating instance opens nothing. The requester is REFUSED rather
	// than dropped: it is parked in its roundtrip, and while loopDone would
	// eventually free it, an answer names the reason instead of leaving it to a
	// race between two shutdown signals.
	if ls.stopping {
		req.reply <- scopeReply{err: errs.New(
			errs.M("instance %q is terminating — scope open refused for %q",
				ls.inst.ID(), req.node.ID()),
			errs.C(errorClass, errs.InvalidState))}

		return
	}

	// A canceled requester opens nothing either: its activity is over. A body
	// that aborts its Transaction before the restored host has re-attached takes
	// the scope away, and the late request would open it anew and run the body a
	// second time.
	select {
	case <-req.canceled:
		req.reply <- scopeReply{err: errs.New(
			errs.M("the track of %q is canceled — scope open refused",
				req.node.ID()),
			errs.C(errorClass, errs.InvalidState))}

		return
	default:
	}

	sh, ok := req.node.(scopeHost)
	if !ok {
		// execFor builds a scope executor only for a scopeHost node; a mismatch
		// is a corrupt graph.
		req.reply <- scopeReply{err: errs.New(
			errs.M("scope open requested for a non-composite node %q",
				req.node.ID()),
			errs.C(errorClass, errs.TypeCastingError))}

		return
	}

	seg := scopeSegmentFor(req.host, req.node, req.segment)

	child, err := req.host.scopePath.Append(seg)
	if err != nil {
		req.reply <- scopeReply{err: err}

		return
	}

	// a RESTORED pass (ADR-033, §2.10): the scope is already open — its entry
	// was derived at loop start, its inner tracks respawned as initial tracks —
	// so the runner RE-ATTACHES: no reopen, no reseed, just park for the drain.
	if entry, open := ls.scopes[child]; open && entry.host == req.host {
		ls.reattachScope(ctx, req, child, entry)

		return
	}

	// a DIFFERENT host already holds this path: two tokens reached one composite
	// — a gateway forked into it — and one DataPath holds one scope, so the
	// second waits. The request is queued and its reply DEFERRED; completeScope
	// serves it when the scope frees. The requester is parked in its roundtrip,
	// which already honors ctx and loopDone, so a deferred reply cannot strand
	// it.
	//
	// Recording the scope's owner (Schema 7) does not remove this: the
	// collision is between two LIVE scopes, not two readings of one name
	// (ADR-025, §2.9.3a).
	if entry, open := ls.scopes[child]; open {
		entry.queue = append(entry.queue, req)

		return
	}

	if err := ls.inst.sc.plane.OpenScope(child); err != nil {
		req.reply <- scopeReply{err: errs.New(
			errs.M("couldn't open scope %q for composite %q",
				string(child), req.node.ID()),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))}

		return
	}

	if err := ls.seedOpenedScope(req, child); err != nil {
		// a retry opens the scope again, so nothing of it may stay
		if cErr := ls.inst.sc.plane.CloseScope(child); cErr != nil {
			err = errors.Join(err, cErr)
		}

		req.reply <- scopeReply{err: err}

		return
	}

	// the host is recorded parked-and-undelivered — a scope this host
	// opened is outstanding, which is what
	// keeps the loop from treating it as idle. The DRAIN itself goes to the
	// iteration that opened the scope, over the channel on the entry.
	ls.waiting[req.host.ID()] = struct{}{}
	ls.openScope(child, &scopeEntry{
		host:      req.host,
		node:      req.node,
		tx:        bindTransaction(req.node),
		parent:    req.host.scopePath,
		drain:     req.drain,
		capture:   req.capture,
		instance:  req.segment != "",
		ordinal:   req.ordinal,
		iterating: req.iterating,
	})

	// mirror the decorator's position for the capture; the runner is parked in
	// its roundtrip, so the reads are fenced.
	if req.iterating {
		ls.ensureIterMirror(req.host, req.iterKind)
	}

	ls.reportScope(
		observability.PhaseOpened, req.node, child, req.factOrdinal)
	ls.seedScope(ctx, sh, child)
	ls.armScopeHandlers(ctx, sh.Nodes(), child)

	// the persist point the requester asked for (req.persist): taken BEFORE
	// the reply, while the requester is still parked in its roundtrip —
	// that park is the fence which makes its state readable here, the same
	// reason the position mirror is written above.
	if req.persist {
		ls.checkpointNow(ctx)
	}

	req.reply <- scopeReply{scopePath: child}
}
