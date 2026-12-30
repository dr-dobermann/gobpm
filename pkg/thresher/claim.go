package thresher

import (
	"context"
	"errors"
	"strconv"

	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// claimPurpose is what an engine wants an instance for.
type claimPurpose int

const (
	// claimToWake: a trigger, a task action or an operation on an incident.
	claimToWake claimPurpose = iota
	// claimToCancel: the instance is to be ended.
	claimToCancel
	// claimToRecover: nobody runs the instance.
	claimToRecover
)

// refusalReason is why an instance isn't claimed.
type refusalReason int

const (
	// heldElsewhere: another engine has the instance or its caller.
	heldElsewhere refusalReason = iota + 1
	// finishedAlready: the instance has finished, or its record is gone.
	finishedAlready
	// waitGone: the wait that fired isn't in the record any more.
	waitGone
)

// refusal is the error of a claim that the record speaks against. That is no failure of
// the instance (ADR-033, §2.8).
type refusal struct {
	error
	owner  string
	reason refusalReason
}

// Unwrap gives the classified error to whoever looks for its class.
func (r *refusal) Unwrap() error { return r.error }

// refuse builds a refusal. Both of the first two reasons have the class errs.NotOwner:
// the instance isn't this engine's.
func refuse(reason refusalReason, instanceID, owner string) error {
	class, msg := errs.NotOwner, "instance %q belongs to another engine"

	switch reason {
	case finishedAlready:
		msg = "instance %q has finished, or its record is gone"
	case waitGone:
		class, msg = errs.InvalidState,
			"instance %q doesn't wait any more for what has come"
	}

	return &refusal{
		reason: reason,
		owner:  owner,
		error: errs.New(
			errs.M(msg, instanceID),
			errs.C(errorClass, class),
			errs.D(observability.AttrInstanceID, instanceID),
			errs.D(observability.AttrOwnerEngineID, owner)),
	}
}

// refusedFor returns why err refuses a claim, or 0 if it is another error.
func refusedFor(err error) refusalReason {
	var r *refusal
	if errors.As(err, &r) {
		return r.reason
	}

	return 0
}

// ownerOf returns the engine that a refusal names.
func ownerOf(err error) string {
	var r *refusal
	if errors.As(err, &r) {
		return r.owner
	}

	return ""
}

// claim is an instance that this engine has taken: the record as it is now, what it
// holds, and the process version that it names.
type claim struct {
	doc *checkpoint.Document
	s   *snapshot.Snapshot
	// prevOwner is the engine whose expired lease was taken.
	prevOwner string
	rec       repository.InstanceRecord
	// behind says that the last save of this engine's own instance has failed: the
	// record is older than the wait that fired.
	behind bool
	// iterated says that the wait belongs to an activity that repeats, which keeps its
	// holds: its other iterations wait on.
	iterated bool
}

// claimAttempts bounds how often a claim reads a record that keeps changing.
const claimAttempts = 3

// claimInstance takes an instance if its record allows that (ADR-033, §2.8). wait is
// the wait that fired, nil for a request that comes from no wait. Everything that can
// be checked is checked before the claim, so that an engine doesn't take what it can't
// run. A record that changes meanwhile is read again, and decides anew.
//
// Each claim raises the incarnation, the token that every later save carries.
//
// An instance whose loop still runs here isn't claimed, a lost one neither: its last step
// may go on after the loss, and there would be two of it on this engine.
func (t *Thresher) claimInstance(
	ctx context.Context,
	instanceID string,
	purpose claimPurpose,
	wait *instance.PendingTrigger,
) (*claim, error) {
	inst, err := t.instanceByID(instanceID)
	if err == nil && !loopEnded(inst) {
		return nil, claimErr("this engine still runs it", nil)
	}

	for range claimAttempts {
		var c *claim

		c, err = t.tryClaim(ctx, instanceID, purpose, wait)
		if !lostClaim(err) {
			return c, err
		}
	}

	return nil, claimErr("couldn't claim the record, it keeps changing", err)
}

// tryClaim is one attempt of claimInstance. If the record has changed since it was
// read, the error has the class errs.ConcurrentUpdate.
func (t *Thresher) tryClaim(
	ctx context.Context,
	instanceID string,
	purpose claimPurpose,
	wait *instance.PendingTrigger,
) (*claim, error) {
	rec, err := t.claimableRecord(ctx, instanceID, purpose)
	if err != nil {
		return nil, err
	}

	doc, err := checkpoint.Unmarshal(rec.Payload)
	if err != nil {
		return nil, claimErr("the checkpoint doesn't decode", err)
	}

	callerOver, err := t.checkCaller(ctx, doc)
	if err != nil {
		return nil, err
	}

	s := t.snapshotForVersionLocked(doc.ProcessID, doc.Version)
	if s == nil {
		return nil, claimErr("the pinned process version isn't registered (process "+
			doc.ProcessID+" v"+strconv.Itoa(doc.Version)+
			") — register it before Run", nil)
	}

	behind, err := t.checkWait(rec, doc, s, wait)
	if err != nil {
		return nil, err
	}

	// to cancel the instance is to finish the cascade
	if callerOver && purpose != claimToCancel {
		if err := t.endOrphan(ctx, rec, doc); err != nil {
			return nil, err
		}

		return nil, refuse(finishedAlready, instanceID, t.id)
	}

	c := &claim{
		doc: doc, s: s, behind: behind,
		iterated: !behind && instance.WaitOfIterations(doc, s, wait),
	}
	if rec.Lease.Owner != t.id {
		c.prevOwner = rec.Lease.Owner
	}

	rec.Lease = t.nextLease(rec)

	if err := t.cfg.Repository().Save(ctx, rec); err != nil {
		return nil, storeErr("couldn't claim the record", err)
	}

	rec.RecVersion++ // Save has advanced the stored version
	c.rec = rec

	return c, nil
}

// checkWait refuses a claim for a wait that the record doesn't have any more. If nobody
// has claimed the instance since this engine had it, the wait isn't gone: the last save
// has failed, and the record is behind. The instance goes on from there then.
func (t *Thresher) checkWait(
	rec repository.InstanceRecord,
	doc *checkpoint.Document,
	s *snapshot.Snapshot,
	wait *instance.PendingTrigger,
) (behind bool, err error) {
	if wait == nil {
		return false, nil
	}

	waits, err := instance.WaitRecorded(doc, s, wait)
	if err != nil {
		return false, claimErr("couldn't look for the wait in the record", err)
	}

	if waits {
		return false, nil
	}

	inst, err := t.instanceByID(rec.ID)
	if err == nil && inst.Incarnation() == rec.Lease.Incarnation {
		return true, nil
	}

	return false, refuse(waitGone, rec.ID, "")
}

// claimableRecord loads a record and refuses it if the instance has finished or another
// engine has it. A recovery takes no valid lease, its own neither: the instance belongs
// to the previous run of this engine then.
func (t *Thresher) claimableRecord(
	ctx context.Context, instanceID string, purpose claimPurpose,
) (repository.InstanceRecord, error) {
	rec, found, err := t.cfg.Repository().Load(ctx, instanceID)
	if err != nil {
		return rec, claimErr("the record isn't readable", err)
	}

	if !found {
		return rec, refuse(finishedAlready, instanceID, "")
	}

	// A record of another group is a mistake in the wiring and not a race, so it is
	// loud.
	if rec.Group != t.group {
		return rec, claimErr("the instance belongs to engine group "+
			strconv.Quote(rec.Group)+", this engine runs in "+
			strconv.Quote(t.group), nil)
	}

	if rec.Status.IsTerminal() {
		return rec, refuse(finishedAlready, instanceID, rec.Lease.Owner)
	}

	if !rec.Lease.Expired(t.cfg.Clock().Now()) &&
		(rec.Lease.Owner != t.id || purpose == claimToRecover) {
		return rec, refuse(heldElsewhere, instanceID, rec.Lease.Owner)
	}

	return rec, nil
}

// checkCaller looks at the caller of a called instance and reports whether it has
// finished. A call tree stays on one engine, so a child of an unfinished caller belongs
// to the engine that has the caller (ADR-033, §2.10).
func (t *Thresher) checkCaller(
	ctx context.Context, doc *checkpoint.Document,
) (finished bool, err error) {
	if doc.ParentID == "" {
		return false, nil
	}

	caller, err := t.callerRecord(ctx, doc.ParentID)
	if err != nil {
		return false, err
	}

	if caller.Status.IsTerminal() {
		return true, nil
	}

	if caller.Lease.Owner != t.id {
		return false, refuse(heldElsewhere, doc.InstanceID, caller.Lease.Owner)
	}

	return false, nil
}

// callerRecord loads the record of a caller. A child whose caller has no record is an
// error for the operator: it never runs orphaned (ADR-033, §2.10).
func (t *Thresher) callerRecord(
	ctx context.Context, callerID string,
) (repository.InstanceRecord, error) {
	rec, found, err := t.cfg.Repository().Load(ctx, callerID)
	if err != nil {
		return rec, claimErr("the caller record isn't readable", err)
	}

	if !found {
		return rec, claimErr("the caller record "+strconv.Quote(callerID)+
			" is gone — a child never runs orphaned", nil)
	}

	return rec, nil
}

// endOrphan ends a child whose caller has finished: the engine stopped in the middle of
// the cascade (ADR-033, §2.10). It is a claim as well, or the engine that ran the child
// would take the end for its own. What the child has called ends with it.
func (t *Thresher) endOrphan(
	ctx context.Context, rec repository.InstanceRecord, doc *checkpoint.Document,
) error {
	rec.Lease = t.nextLease(rec)
	rec.Status = repository.StatusTerminated

	if err := t.cfg.Repository().Save(ctx, rec); err != nil {
		return storeErr("couldn't finish the interrupted cancel cascade of caller "+
			strconv.Quote(doc.ParentID), err)
	}

	t.producer.Report(observability.Fact{
		Kind:  observability.KindInstanceState,
		Phase: observability.PhaseTerminated,
		Details: map[string]string{
			observability.AttrInstanceID:       rec.ID,
			observability.AttrReason:           "caller-terminal",
			observability.AttrParentInstanceID: doc.ParentID,
		},
	})

	// the end is in the store by now, so a broken record that names an instance above it
	// finds a finished one
	for _, id := range doc.Children() {
		if err := t.recoverListed(ctx, id); err != nil {
			t.reportRecoveryFailure(id, err)
		}
	}

	return nil
}

// nextLease is the lease of a claim.
func (t *Thresher) nextLease(rec repository.InstanceRecord) repository.Lease {
	return repository.Lease{
		Owner:       t.id,
		Incarnation: rec.Lease.Incarnation + 1,
		Expiry:      t.cfg.Clock().Now().Add(t.cfg.leaseTTL),
	}
}

// giveBack releases a claim that has come to nothing, so that another engine may try.
// If the store fails, the lease runs out by itself. The instance that this engine has out
// of memory takes the number of the claim over: nobody else has claimed it in between, and
// the next claim must see that. A lost one may still end its last step, and its number is
// nobody's concern any more.
func (t *Thresher) giveBack(ctx context.Context, c *claim) {
	rec := c.rec

	if inst, err := t.instanceByID(rec.ID); err == nil && loopEnded(inst) {
		inst.Reclaimed(rec.Lease.Incarnation)
	}

	rec.Lease = repository.Lease{Incarnation: rec.Lease.Incarnation}

	if err := t.cfg.Repository().Save(
		context.WithoutCancel(ctx), rec); err != nil {
		t.cfg.logger.Warn("couldn't give the instance back",
			observability.AttrInstanceID, rec.ID,
			observability.AttrError, err.Error())
	}
}

// loseInstance drops an instance that has left memory here and is over in the store:
// nothing may wake it any more. The caller has the wake latch.
func (t *Thresher) loseInstance(instanceID, owner string) {
	t.releaseInstanceHolds(instanceID)

	inst, err := t.instanceByID(instanceID)
	if err == nil && loopEnded(inst) && !instanceOver(inst.State()) {
		inst.Lose(owner)
	}
}

// lostClaim reports whether err is the compare-and-set conflict: the record has changed
// since it was read. It is the one failure of a save that is a normal outcome.
func lostClaim(err error) bool {
	return instance.HasClass(err, errs.ConcurrentUpdate)
}

// storeErr passes a compare-and-set conflict on as it is, for the caller to read the
// record again, and describes any other failure.
func storeErr(msg string, err error) error {
	if lostClaim(err) {
		return err
	}

	return claimErr(msg, err)
}

// claimErr builds one classified error of a claim.
func claimErr(msg string, cause error) error {
	opts := []errs.Option{errs.M(msg), errs.C(errorClass, errs.OperationFailed)}
	if cause != nil {
		opts = append(opts, errs.E(cause))
	}

	return errs.New(opts...)
}
