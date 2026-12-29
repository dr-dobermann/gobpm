package instance

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/clock"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/set"
)

// saveResult is what an attempt to write the record of the instance has come to.
type saveResult int

const (
	// saveDone: the record holds what was to be written.
	saveDone saveResult = iota
	// saveUndecided: it doesn't, and the next save decides.
	saveUndecided
	// saveLost: the instance doesn't belong to this engine any more.
	saveLost
	// saveImpossible: the state can't be written, however often it is tried.
	saveImpossible
)

// saveRecord writes the record of the instance. If the store refuses it, somebody has
// changed the record, and what stands there now decides (ADR-033, §2.8). An earlier
// save of this engine may be the one who did: it arrived, and only its answer was
// lost. Then the version is taken over and the save repeated, once.
//
// Loop goroutine only: the loop is the only writer of the record on this engine.
func (inst *Instance) saveRecord(
	ctx context.Context, rec repository.InstanceRecord,
) saveResult {
	repo := inst.Repository()

	inst.cpTried = inst.now()
	rec.RecVersion = inst.cpRecVersion

	err := repo.Save(ctx, rec)
	if refused(err) {
		stored, found, loadErr := repo.Load(ctx, rec.ID)

		switch {
		case loadErr != nil:
			err = errors.Join(err, loadErr)

		case !found || stored.Lease.Incarnation != inst.cpIncarnation:
			inst.newOwner = stored.Lease.Owner

			return saveLost

		case stored.Status.IsTerminal():
			return saveDone

		default:
			inst.cpRecVersion = stored.RecVersion
			rec.RecVersion = stored.RecVersion
			err = repo.Save(ctx, rec)
		}
	}

	if err != nil {
		inst.reportCheckpointDeferred("save: " + err.Error())

		return saveUndecided
	}

	inst.cpRecVersion++
	inst.cpExpiry = rec.Lease.Expiry

	return saveDone
}

// refused reports whether the store has rejected a save because the record has
// changed.
func refused(err error) bool {
	return HasClass(err, errs.ConcurrentUpdate)
}

// renewalsPerLease is how often a lease is renewed within its window, so that one
// failure of the store doesn't lose the instance (ADR-033, §2.8).
const renewalsPerLease = 3

// armRenewal sets the time at which the lease is due if nothing is written until then.
func (ls *loopState) armRenewal() {
	inst := ls.inst
	if inst.cpOwner == "" || ls.detached {
		ls.renewC = nil

		return
	}

	due := inst.cpTried.Add(inst.cpTTL / renewalsPerLease)
	ls.renewC = clock.At(inst.Clock(), due)
}

// renewLease writes the lease alone, unless a checkpoint has done it since the timer was
// set. The document of the record stays as it is, because between two transitions there is
// nothing new to save, unless the store has failed to take the last one.
func (ls *loopState) renewLease(ctx context.Context) {
	inst := ls.inst
	defer ls.armRenewal()

	if ls.detached ||
		inst.now().Before(inst.cpTried.Add(inst.cpTTL/renewalsPerLease)) {
		return
	}

	inst.cpTried = inst.now()

	// a step may take long to notice that the instance is being stopped
	ctx = context.WithoutCancel(ctx)

	// an instance that only waits has no other occasion to write what the store missed
	if ls.unsaved {
		ls.checkpointNow(ctx)

		if !ls.unsaved || ls.detached {
			return
		}
	}

	ls.renewRecord(ctx)
}

// confirmOwner finds out for a request whether the instance still belongs to this engine,
// if the save that would have told it waits for another event.
func (ls *loopState) confirmOwner(ctx context.Context) {
	if ls.saveDue && ls.inst.cpOwner != "" && !ls.detached {
		ls.renewRecord(context.WithoutCancel(ctx))
	}
}

// renewRecord writes the record as it is in the store with a new lease, which fails if
// another engine has claimed it.
func (ls *loopState) renewRecord(ctx context.Context) {
	inst := ls.inst

	rec, found, err := inst.Repository().Load(ctx, inst.ID())

	switch {
	case err != nil:
		inst.reportCheckpointDeferred("renew: " + err.Error())

	case !found && inst.cpRecVersion == 0:
		ls.checkpointNow(ctx) // no save has arrived yet

	case !found:
		ls.detach()

	default:
		// if another engine has claimed the record, the save finds it out
		rec.Lease = ls.lease()

		if inst.saveRecord(ctx, rec) == saveLost {
			ls.detach()
		}
	}
}

// giveBack releases the lease of an instance that this engine has claimed and doesn't
// run, so that another one may. If the store fails, the lease runs out by itself.
func (inst *Instance) giveBack(ctx context.Context) {
	if inst.cpOwner == "" {
		return
	}

	repo := inst.Repository()

	rec, found, err := repo.Load(ctx, inst.ID())
	if err == nil && (!found || rec.Status.IsTerminal() ||
		rec.Lease.Incarnation != inst.cpIncarnation) {
		return
	}

	if err == nil {
		rec.Lease = repository.Lease{Incarnation: rec.Lease.Incarnation}
		err = repo.Save(ctx, rec)
	}

	if err != nil {
		inst.Logger().Warn("couldn't give the instance back",
			observability.AttrInstanceID, inst.ID(),
			observability.AttrError, err.Error())
	}
}

// Lost is closed when the instance stops belonging to this engine.
func (inst *Instance) Lost() <-chan struct{} {
	return inst.lost
}

// LossErr is the error for whoever deals with an instance that this engine has lost,
// and nil if it hasn't. It has the class errs.NotOwner and names the present owner, if
// there is one.
func (inst *Instance) LossErr() error {
	if inst.State() != Detached {
		return nil
	}

	opts := []errs.Option{
		errs.M("instance %q doesn't belong to this engine any more", inst.ID()),
		errs.C(errorClass, errs.NotOwner),
		errs.D(observability.AttrInstanceID, inst.ID()),
		errs.D(observability.AttrOwnerEngineID, inst.newOwner),
	}

	// what this engine couldn't take over, if it gave the instance back itself
	if err := inst.LastErr(); err != nil {
		opts = append(opts, errs.E(err))
	}

	return errs.New(opts...)
}

// markLost tells everybody who waits for the instance that it is over for this
// engine.
func (inst *Instance) markLost() {
	inst.setStateDetailed(Detached, map[string]string{
		observability.AttrEngineID:      inst.cpOwner,
		observability.AttrOwnerEngineID: inst.newOwner,
	})
	close(inst.lost)
}

// detach drops an instance that doesn't belong to this engine any more (ADR-033,
// §2.8). It is alive in the store, so its steps are canceled and its waits given up,
// and nothing else happens to it: its human tasks stay with the distributor, its
// called instances run on, no error is handled, and no result is reported. The loop
// goes on until the last step has ended.
func (ls *loopState) detach() {
	if ls.detached {
		return
	}

	ls.detached = true
	ls.inst.markLost()

	if !ls.stopping {
		ls.stopping = true
		ls.stopTracks()
	}

	ls.forget()

	for id := range ls.inst.tracks {
		ls.withdrawHolds(id)
	}
}

// withdrawHolds takes every hold of a track back, whatever else waits on it.
func (ls *loopState) withdrawHolds(trackID string) {
	if wh := ls.inst.waitHolders; wh != nil {
		wh.ReleaseWaits(ls.inst.ID(), trackID)
	}
}

// abandon drops an instance that can't take over what its record holds. The lease goes
// back when the last step has ended. The request that came with the rebuild gets the
// reason.
func (ls *loopState) abandon(err error) {
	inst := ls.inst

	ls.giveUp(err)

	if req := inst.pendingIncidentOp; req != nil {
		req.resp <- err
	}

	if req := inst.pendingCancel; req != nil && req.resp != nil {
		req.resp <- err
	}
}

// giveUp drops an instance that this engine has and doesn't run on, and everything that
// it has called: a call tree stays on one engine (ADR-033, §2.10).
func (ls *loopState) giveUp(err error) {
	inst := ls.inst

	// an instance that gives up at its start hasn't taken all its calls over yet
	called := set.New(slices.Collect(maps.Keys(ls.calls))...)
	for i := range inst.restoredCalls {
		called.Add(inst.restoredCalls[i].ChildID)
	}

	for i := range inst.restoredSweeps {
		called.Add(inst.restoredSweeps[i].Calls...)
	}

	inst.fail(err)

	ls.abandoned = true
	ls.detach()

	if inst.childRelease == nil {
		return
	}

	for _, id := range called.All() {
		inst.childRelease(id, err)
	}
}

// GiveUp makes a running instance leave this engine for the reason err. The record
// loses its owner when the last step has ended, and another engine may claim it.
func (inst *Instance) GiveUp(err error) {
	inst.emit(trackEvent{kind: evGiveUp, err: err})
}

// Lose marks an instance that has left memory as lost: its record is finished or gone
// (ADR-033, §2.8). owner is the engine that the record names. The caller sees to it that
// nobody rebuilds the instance meanwhile.
func (inst *Instance) Lose(owner string) {
	inst.newOwner = owner
	inst.markLost()
}

// Abandon is GiveUp for an instance that has left memory and has no loop to be told. The
// caller sees to it that nobody rebuilds the instance meanwhile.
func (inst *Instance) Abandon(err error) {
	inst.fail(err)
	inst.markLost()
	inst.giveBack(context.Background())
}

// Reclaimed tells an instance that has left memory of a claim of this engine that has
// come to nothing. It counts only if it follows the claim that the instance has: another
// engine had the instance in between otherwise.
func (inst *Instance) Reclaimed(incarnation int64) {
	if incarnation == inst.cpIncarnation+1 {
		inst.cpIncarnation = incarnation
	}
}

// Incarnation is the number of the claim by which this engine has the instance.
func (inst *Instance) Incarnation() int64 {
	return inst.cpIncarnation
}

// trackEnds are the events by which a track reports that its goroutine has returned.
var trackEnds = set.New(evEnded, evAwaiting, evFailed, evDehydrated)

// applyDetached counts the tracks of a detached instance out. Everything else that
// they report is dropped. A wait that a step took after the loss goes with it.
func (ls *loopState) applyDetached(ev trackEvent) {
	if trackEnds.Has(ev.kind) {
		ls.active--
		ls.withdrawHolds(ev.track.ID())
	}
}
