package thresher

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// revival is what brings an instance back from its record.
type revival struct {
	// pending is the trigger that the instance goes on with, nil if there is none.
	pending *instance.PendingTrigger
	id      string
	opts    []instance.Option
	purpose claimPurpose
}

// rebuildAndContinue brings a dehydrated instance back, and its woken wait goes on with
// the trigger. The caller has the wake latch.
func (t *Thresher) rebuildAndContinue(
	instanceID string,
	pending *instance.PendingTrigger,
	extra ...instance.Option,
) error {
	return t.rebuild(revival{
		id: instanceID, purpose: claimToWake, pending: pending, opts: extra})
}

// rebuild is revive in the context of the engine.
func (t *Thresher) rebuild(r revival) error {
	// what isn't recorded can't be brought back, and it isn't gone either
	if !t.cfg.repoSet {
		return claimErr("the engine has no repository to rebuild instances from", nil)
	}

	ctx, running := t.engineContext()
	if !running {
		return t.errEngineNotRunning("rebuild")
	}

	return t.revive(ctx, r)
}

// callTree is an instance and the called instances that come back with it. They are
// claimed all before the first of them is rebuilt, and rebuilt all before the first of
// them runs, so a failure leaves nothing behind (ADR-033, §2.8).
type callTree struct {
	thr  *Thresher
	seen map[string]struct{}
	// claims has every caller before the instances that it calls.
	claims []*claim
	// latched are the called instances whose wake latch this tree has.
	latched []string
}

// revive claims an instance with its call tree and runs it. If the record is finished or
// gone, the instance is lost here. The caller has the wake latch of the instance.
//
// An engine that is being stopped brings nothing back: the instance would be terminated
// at once, and another engine can go on with it (ADR-033, §2.8).
func (t *Thresher) revive(ctx context.Context, r revival) error {
	tree := &callTree{thr: t, seen: map[string]struct{}{}}
	defer tree.releaseLatches()

	if err := tree.claim(ctx, r.id, r.purpose, r.pending); err != nil {
		tree.giveBack(ctx)

		if refusedFor(err) == finishedAlready {
			t.loseInstance(r.id, ownerOf(err))
		}

		return err
	}

	outdated := t.takeOutdatedHolds(tree.claims)

	insts, err := tree.build(r)
	if err != nil {
		tree.giveBack(ctx)
		t.holdAgain(outdated)

		return err
	}

	if err := ctx.Err(); err != nil {
		for _, built := range insts {
			built.Discard()
		}

		tree.giveBack(ctx)
		t.holdAgain(outdated)

		return claimErr("the engine has been stopped", err)
	}

	// called instances first, so that their callers find them
	for i, c := range slices.Backward(tree.claims) {
		part := r
		if i > 0 {
			part = revival{id: c.rec.ID, purpose: claimToRecover}
		}

		if err := t.resume(ctx, part, c, insts[i]); err != nil {
			return err
		}
	}

	return triggerTaken(tree.claims[0], insts[0], r.pending)
}

// triggerTaken refuses a message that the instance hasn't taken after all, so that it goes
// back to the broker. The record may be behind the wait that fired: the instance gets the
// message when it has come to that wait again.
func triggerTaken(
	c *claim, inst *instance.Instance, pending *instance.PendingTrigger,
) error {
	if errors.Is(inst.AwaitTrigger(), eventproc.ErrNotTaken) || c.behind &&
		pending.EDef != nil && pending.EDef.Type() == flow.TriggerMessage {
		return refuse(waitGone, c.rec.ID, "")
	}

	return nil
}

// claim takes an instance and what it has called.
func (ct *callTree) claim(
	ctx context.Context,
	id string,
	purpose claimPurpose,
	wait *instance.PendingTrigger,
) error {
	ct.seen[id] = struct{}{}

	c, err := ct.thr.claimInstance(ctx, id, purpose, wait)
	if err != nil {
		return err
	}

	ct.claims = append(ct.claims, c)

	for _, childID := range c.doc.Children() {
		// a broken record may name an instance that is above it
		if _, visited := ct.seen[childID]; visited {
			continue
		}

		if err := ct.claimChild(ctx, childID); err != nil {
			return err
		}
	}

	return nil
}

// claimChild takes a called instance that this engine doesn't have. A finished one needs
// no claim: its record is what the caller reads. The rest of the tree can't go on without
// one that another engine holds (ADR-033, §2.10).
func (ct *callTree) claimChild(ctx context.Context, id string) error {
	t := ct.thr

	if err := t.awaitClaim(ctx, id, "call tree"); err != nil {
		return err
	}

	ct.latched = append(ct.latched, id)

	if inst, err := t.instanceByID(id); err == nil && t.hasInstance(id) {
		outdated, err := t.checkHeldChild(ctx, inst)
		if err != nil || !outdated {
			return err
		}
	}

	err := ct.claim(ctx, id, claimToRecover, nil)

	switch refusedFor(err) {
	case finishedAlready:
		return nil

	case heldElsewhere:
		return splitTree(id, ownerOf(err))
	}

	if err != nil {
		return claimErr("the called instance "+strconv.Quote(id)+
			" doesn't come back", err)
	}

	return nil
}

// checkHeldChild refuses a called instance that this engine has and another one runs:
// this one hasn't noticed the loss yet. It reports whether the instance here is outdated:
// another engine has run it since and has left it, so it is to be claimed like one that
// this engine doesn't have. A finished one needs no check. The caller has the wake latch.
func (t *Thresher) checkHeldChild(
	ctx context.Context, inst *instance.Instance,
) (outdated bool, err error) {
	id := inst.ID()

	rec, err := t.claimableRecord(ctx, id, claimToWake)

	switch refusedFor(err) {
	case finishedAlready:
		return false, nil

	case heldElsewhere:
		return false, splitTree(id, ownerOf(err))
	}

	if err != nil || inst.Incarnation() >= rec.Lease.Incarnation {
		return false, err
	}

	return true, nil
}

// splitTree is the error for a called instance that runs on another engine.
func splitTree(childID, owner string) error {
	return claimErr("the called instance "+strconv.Quote(childID)+
		" is live on engine "+strconv.Quote(owner)+
		", and a call tree stays on one engine", nil)
}

// giveBack releases all the claims.
func (ct *callTree) giveBack(ctx context.Context) {
	for _, c := range ct.claims {
		ct.thr.giveBack(ctx, c)
	}
}

func (ct *callTree) releaseLatches() {
	for _, id := range ct.latched {
		ct.thr.releaseWake(id)
	}
}

// build restores the instances of the tree in the order of the claims. If one of them
// can't be restored, the others are discarded.
func (ct *callTree) build(r revival) ([]*instance.Instance, error) {
	insts := make([]*instance.Instance, 0, len(ct.claims))

	for i, c := range ct.claims {
		var (
			pending *instance.PendingTrigger
			extra   []instance.Option
		)

		if i == 0 {
			extra = r.opts

			if !c.behind {
				pending = r.pending
			}
		}

		inst, err := ct.thr.restoreClaimed(c, pending, extra)
		if err != nil {
			for _, built := range insts {
				built.Discard()
			}

			return nil, claimErr("the instance "+strconv.Quote(c.rec.ID)+
				" doesn't rebuild", err)
		}

		insts = append(insts, inst)
	}

	return insts, nil
}

// restoreClaimed builds the instance of a claim from its record.
func (t *Thresher) restoreClaimed(
	c *claim, pending *instance.PendingTrigger, extra []instance.Option,
) (*instance.Instance, error) {
	opts := append(t.instanceOptions(t.settledFor(c.rec.ID)),
		instance.WithCheckpointCursor(
			c.rec.RecVersion, c.rec.Lease.Incarnation, c.rec.Lease.Expiry))

	return instance.Restore(c.doc, c.s, scope.EmptyDataPath, &t.cfg, instanceSide{t},
		t.taskDist, pending, append(opts, extra...)...)
}

// resume registers a rebuilt instance and starts it.
func (t *Thresher) resume(
	ctx context.Context, r revival, c *claim, inst *instance.Instance,
) error {
	t.endWait(c, r.pending)

	// A conversation takes its correlation key again, or the next message with the key
	// would start a second instance beside this one.
	t.rebindKeysLocked(c.doc.ProcessID, c.rec.ID, c.doc.ConvKeys)

	runCtx, cancel := context.WithCancel(ctx)

	if _, err := t.launch(
		runCtx, inst, cancel, t.settledFor(c.rec.ID)); err != nil {
		return claimErr("the rebuilt instance doesn't run", err)
	}

	inst.Report(revivalFact(r, c, inst))

	return nil
}

// hasRunElsewhere reports whether another engine has claimed the instance since this one
// has had it. If this one never has, it holds nothing of it.
func (t *Thresher) hasRunElsewhere(c *claim) bool {
	inst, err := t.instanceByID(c.rec.ID)

	return err != nil || inst.Incarnation()+1 != c.rec.Lease.Incarnation
}

// endWait releases the holds of the track whose wait has ended with the trigger; for an
// Event-Based Gateway these are the arms that have lost as well. The track goes on under
// a new id. It comes after everything that can fail, because the holds are the only way
// back.
//
// Without a trigger the tracks wait again, and so does a track whose boundary has fired or
// whose activity repeats: nothing is released.
func (t *Thresher) endWait(c *claim, pending *instance.PendingTrigger) {
	switch {
	case pending == nil, c.iterated:

	case c.behind:
		t.endUnsavedWait(c, pending)

	case !pending.Boundary:
		t.ReleaseWaits(c.rec.ID, pending.TrackID)
	}
}

// endUnsavedWait releases the hold that fired for a wait that the record doesn't have.
// The track may stand at an earlier wait by the record, which has been armed again; a
// track that the record doesn't have takes all its holds along.
func (t *Thresher) endUnsavedWait(c *claim, pending *instance.PendingTrigger) {
	if !slices.ContainsFunc(c.doc.Tracks, func(r checkpoint.TrackRecord) bool {
		return r.ID == pending.TrackID
	}) {
		t.ReleaseWaits(c.rec.ID, pending.TrackID)

		return
	}

	if pending.Armed == nil {
		return // a timer: its service releases it
	}

	fired := subKey{c.rec.ID, pending.TrackID, pending.Armed.ID()}
	t.dropSubscriptions(func(k subKey, _ *subHolder) bool { return k == fired })
}

// revivalFact tells the operator that an instance is back, and from whom it was taken if
// another engine's lease had expired.
func revivalFact(
	r revival, c *claim, inst *instance.Instance,
) observability.Fact {
	f := observability.Fact{
		Kind:  observability.KindInstanceState,
		Phase: observability.PhaseHydrated,
		Details: map[string]string{
			observability.AttrProcessID: c.doc.ProcessID,
			observability.AttrVersion:   strconv.Itoa(c.doc.Version),
		},
	}

	if r.purpose == claimToRecover {
		f.Phase = observability.PhaseRecovered
		f.Details["live_tracks"] = strconv.Itoa(len(c.doc.Tracks))
	} else {
		f.Details["trigger"] = wakeTriggerLabel(r.pending)
		f.Details[observability.AttrTrackID] = wokenTrackID(r.pending)
		f.Details["outcome"] = wakeOutcome(inst)
	}

	if c.prevOwner != "" {
		f.Details[observability.AttrPrevOwnerEngineID] = c.prevOwner
	}

	return f
}

// releaseChild gives a called instance back to the group, because its caller can't be
// rebuilt here. The caller's loop doesn't wait for it.
func (t *Thresher) releaseChild(childID string, reason error) {
	go func() {
		reason = claimErr("its caller can't be rebuilt", reason)

		released := false
		for !released {
			released = t.childReleased(childID, reason)
		}
	}()
}

// childReleased makes a called instance leave this engine. One in memory ends its loop
// by itself; one that has left it has no loop to be told, so it is dropped here. False
// means that the instance has come back as another object meanwhile.
func (t *Thresher) childReleased(childID string, reason error) bool {
	inst, err := t.instanceByID(childID)
	if err != nil || gone(inst) {
		return true
	}

	inst.GiveUp(reason)
	<-inst.Done()

	ctx, running := t.engineContext()
	if !running {
		return true
	}

	if err := t.awaitClaim(ctx, childID, "release"); err != nil {
		return ctx.Err() != nil
	}

	defer t.releaseWake(childID)

	if now, err := t.instanceByID(childID); err == nil && now != inst {
		return false
	}

	if !gone(inst) {
		t.releaseInstanceHolds(childID)
		inst.Abandon(reason)
	}

	return true
}

// gone reports whether an instance has finished or is lost here.
func gone(inst *instance.Instance) bool {
	return instanceOver(inst.State()) || inst.State() == instance.Detached
}
