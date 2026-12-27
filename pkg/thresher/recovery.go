package thresher

import (
	"context"
	"time"

	gerrs "github.com/dr-dobermann/gobpm/pkg/errs"

	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// recoverInstances brings back the instances of the group that nobody runs (ADR-033,
// §2.8). A failure concerns one instance and is reported; it stops neither the others
// nor the start of the engine.
func (t *Thresher) recoverInstances(ctx context.Context) {
	ids, err := t.cfg.Repository().ListInFlight(
		ctx, t.group, t.cfg.Clock().Now())
	if err != nil {
		t.cfg.logger.Warn("recovery: couldn't list in-flight instances",
			observability.AttrError, err.Error())

		return
	}

	for _, id := range ids {
		if ctx.Err() != nil {
			return // a stopping engine takes nothing over
		}

		if err := t.recoverListed(ctx, id); err != nil {
			t.reportRecoveryFailure(id, err)
		}
	}
}

// recoverLater lists once more after one lease window: by then the leases have expired
// that an engine left behind when it crashed, this one included, just before the start
// (ADR-033, §2.8).
func (t *Thresher) recoverLater(ctx context.Context, due <-chan time.Time) {
	select {
	case <-due:
		t.recoverInstances(ctx)

	case <-ctx.Done():
	}
}

// recoverListed deals with one listed instance. A called one never comes back by itself:
// its caller's recovery brings it, so that two engines can't split a call tree (ADR-033,
// §2.10). It is ended here if its caller has finished.
func (t *Thresher) recoverListed(ctx context.Context, id string) error {
	if t.hasInstance(id) {
		return t.recoverOutdated(ctx, id)
	}

	rec, err := t.claimableRecord(ctx, id, claimToRecover)
	if err != nil {
		return t.unlessRefused(id, err)
	}

	doc, err := checkpoint.Unmarshal(rec.Payload)
	if err != nil {
		return claimErr("the checkpoint doesn't decode", err)
	}

	if doc.ParentID == "" {
		return t.recoverTree(ctx, id)
	}

	return t.finishOrphanedChild(ctx, rec, doc)
}

// recoverOutdated brings an instance back that this engine has out of memory, if another
// engine has run it since: the waits that this one holds may be over, and then nothing
// here would ever wake it.
func (t *Thresher) recoverOutdated(ctx context.Context, id string) error {
	inst, err := t.instanceByID(id)
	if err != nil || inst.ParentID() != "" || !loopEnded(inst) {
		return nil //nolint:nilerr // an instance that has just been dropped is no failure
	}

	return t.recoverTree(ctx, id)
}

// outdated reports whether another engine has claimed the instance since this one ran it.
// The caller has the wake latch.
func (t *Thresher) outdated(ctx context.Context, inst *instance.Instance) bool {
	if !loopEnded(inst) {
		return false
	}

	rec, found, err := t.cfg.Repository().Load(ctx, inst.ID())

	return err == nil && found && inst.Incarnation() < rec.Lease.Incarnation
}

// finishOrphanedChild ends a child whose caller has finished. A child of an unfinished
// caller is left alone: its engine, or the recovery of the caller, takes care of it.
func (t *Thresher) finishOrphanedChild(
	ctx context.Context, rec repository.InstanceRecord, doc *checkpoint.Document,
) error {
	caller, err := t.callerRecord(ctx, doc.ParentID)
	if err != nil {
		return err
	}

	if !caller.Status.IsTerminal() {
		t.cfg.logger.Debug("a called instance is left to its caller",
			observability.AttrInstanceID, rec.ID,
			observability.AttrParentInstanceID, doc.ParentID,
			observability.AttrOwnerEngineID, caller.Lease.Owner)

		return nil
	}

	err = t.endOrphan(ctx, rec, doc)
	if lostClaim(err) {
		return nil // another engine has been faster
	}

	return err
}

// recoverTree brings back an instance with everything that it has called.
func (t *Thresher) recoverTree(ctx context.Context, id string) error {
	if err := t.awaitClaim(ctx, id, "recovery"); err != nil {
		return err
	}

	defer t.releaseWake(id)

	// a request may have brought it back meanwhile
	if inst, err := t.instanceByID(id); err == nil &&
		t.hasInstance(id) && !t.outdated(ctx, inst) {
		return nil
	}

	return t.unlessRefused(id,
		t.revive(ctx, revival{id: id, purpose: claimToRecover}))
}

// unlessRefused passes a failure on. That another engine has been faster is none.
func (t *Thresher) unlessRefused(id string, err error) error {
	if refusedFor(err) == 0 {
		return err
	}

	t.cfg.logger.Debug("recovery: nothing to recover",
		observability.AttrInstanceID, id,
		observability.AttrError, err.Error())

	return nil
}

// hasInstance reports whether this engine has the instance and hasn't lost it.
func (t *Thresher) hasInstance(id string) bool {
	inst, err := t.instanceByID(id)

	return err == nil && inst.State() != instance.Detached
}

// ensureGroup establishes — or, under WithExistingEngineGroup, asserts
// — the engine's group in the repository's registry at startup
// (SRD-078 FR-2, ADR-033, §2.8).
func (t *Thresher) ensureGroup(ctx context.Context) error {
	repo := t.cfg.Repository()

	if !t.cfg.groupJoinOnly {
		if err := repo.RegisterGroup(ctx, t.group); err != nil {
			return gerrs.New(
				gerrs.M("couldn't register engine group %q", t.group),
				gerrs.C(errorClass, gerrs.OperationFailed),
				gerrs.E(err))
		}

		return nil
	}

	ok, err := repo.GroupExists(ctx, t.group)
	if err != nil {
		return gerrs.New(
			gerrs.M("couldn't check engine group %q", t.group),
			gerrs.C(errorClass, gerrs.OperationFailed),
			gerrs.E(err))
	}

	if !ok {
		return gerrs.New(
			gerrs.M("engine group %q isn't established in the repository"+
				" (WithExistingEngineGroup joins existing groups only)", t.group),
			gerrs.C(errorClass, gerrs.ObjectNotFound))
	}

	return nil
}

// reportRecoveryFailure surfaces one instance's failed recovery — the
// instance stays unclaimed/failed, the rest recover (SRD-070 FR-7).
func (t *Thresher) reportRecoveryFailure(id string, err error) {
	t.cfg.logger.Warn("recovery failed for instance",
		observability.AttrInstanceID, id, observability.AttrError, err.Error())

	t.producer.Report(observability.Fact{
		Kind:  observability.KindInstanceState,
		Phase: observability.PhaseFailed,
		Details: map[string]string{
			observability.AttrInstanceID: id,
			observability.AttrReason:     "recovery",
			observability.AttrError:      err.Error(),
		},
	})
}
