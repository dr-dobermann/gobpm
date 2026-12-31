package thresher

import (
	"context"
	"strconv"
	"time"

	gerrs "github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"

	"github.com/dr-dobermann/gobpm/internal/instance"
)

// HoldTimer implements exec.WaitHolders (ADR-007, §2.4): a dehydratable timer
// registers its absolute deadline with the engine timer service at arm time, so
// the timer fires — and wakes the instance — even after it releases its
// goroutines. Without a running service (checkpointing off), it declines, and
// the caller keeps the wait resident on an in-hub waiter.
func (t *Thresher) HoldTimer(
	instanceID, trackID string,
	eDef flow.EventDefinition,
	deadline time.Time,
	cycles int,
	kind exec.WaitKind,
) error {
	if t.timerSvc == nil {
		return gerrs.New(
			gerrs.M("HoldTimer: the engine timer service isn't running"),
			gerrs.C(errorClass, gerrs.InvalidState))
	}

	// Announce the arm BEFORE building it, so a ReleaseWaits landing between
	// here and the hold below can cancel it. Arming blind would let a release
	// that found nothing be followed by a hold that registered a deadline for
	// the wait it had just canceled.
	token := t.timerSvc.beginArm(instanceID, trackID)

	if !t.timerSvc.hold(timerHold{
		instanceID: instanceID,
		trackID:    trackID,
		eDef:       eDef,
		deadline:   deadline,
		armed:      deadline,
		cycles:     cycles,
		kind:       kind,
	}, token) {
		t.reportRefusedArm(instanceID, trackID)
	}

	return nil
}

// reportRefusedArm records an arm the timer service refused because a release
// withdrew the track's waits while it was in flight. It is NOT a failure: the
// release is authoritative and there is nothing left to hold, exactly as a
// withdrawn subscription hold reports success.
func (t *Thresher) reportRefusedArm(instanceID, trackID string) {
	t.cfg.logger.Debug("timer hold refused — the wait was released mid-arm",
		observability.AttrInstanceID, instanceID, observability.AttrTrackID, trackID)
}

// hydrateFromTimer is the callback of the timer service: a held deadline has come, and
// the instance goes on with the timer as its trigger. It reports whether the hold is
// done with. If it isn't, the service tries again later: another engine has the instance
// now, or the wake has failed (ADR-033, §2.8). A failure is loud and concerns the one
// instance.
func (t *Thresher) hydrateFromTimer(
	instanceID string, pending *instance.PendingTrigger,
) bool {
	err := t.wakeInstance(instanceID, pending)
	if err == nil {
		return true
	}

	switch refusedFor(err) {
	case finishedAlready, waitGone:
		t.reportRefusedWake(instanceID, pending, err)

		return true

	case heldElsewhere:
		t.reportRefusedWake(instanceID, pending, err)

		return false
	}

	t.reportWakeFailure(instanceID, err)

	return false
}

// reportRefusedWake records a wake that the record speaks against. The timer service
// tries again, or there is nothing left to wake, so that is no warning.
func (t *Thresher) reportRefusedWake(
	instanceID string, pending *instance.PendingTrigger, err error,
) {
	t.cfg.logger.Debug("a wake is refused",
		observability.AttrInstanceID, instanceID,
		observability.AttrTrackID, wokenTrackID(pending),
		observability.AttrError, err.Error())
}

// wakeInstance forks on residency (ADR-007, §2.4): a RESIDENT instance still
// has its loop, so the trigger delivers into the live parked track; a
// DEHYDRATED one is rebuilt from its checkpoint and its woken wait continues as
// a fork. Single-flight: the wake latch serializes concurrent triggers for one
// instance, so it hydrates exactly once.
func (t *Thresher) wakeInstance(
	instanceID string, pending *instance.PendingTrigger,
) error {
	return t.wakeInstanceAttempt(instanceID, pending, 0)
}

// wakeInstanceAttempt is wakeInstance's body, carrying the attempt count so a
// caller that lost the latch can wait for the in-flight wake and retry its own
// delivery a BOUNDED number of times.
func (t *Thresher) wakeInstanceAttempt(
	instanceID string, pending *instance.PendingTrigger, attempt int,
) error {
	// Still resident? Deliver into the live loop (the resident path, reached
	// through the holder instead of a hub waiter). The instance may release its
	// goroutines between this check and the delivery, so the delivery itself
	// reports whether the loop took it; if it did not, fall through and wake the
	// instance from its checkpoint — the trigger is never lost to that race.
	if inst, err := t.instanceByID(instanceID); err == nil {
		if instanceOver(inst.State()) {
			t.cfg.logger.Debug("a trigger came for an instance that is over",
				observability.AttrInstanceID, instanceID,
				"trigger", wakeTriggerLabel(pending))

			return refuse(finishedAlready, instanceID, "")
		}

		delivered, err := t.deliverResident(inst, pending)
		if delivered || err != nil {
			return err
		}
	}

	done, claimed := t.claimWake(instanceID)
	if claimed {
		if t.awaitParked(instanceID) {
			defer t.releaseWake(instanceID)

			return t.rebuildAndContinue(instanceID, pending)
		}

		// Resident again, or finished: a wake that ended between the delivery
		// above and the latch brought it back. The next attempt sees which.
		t.releaseWake(instanceID)

		return t.retryWake(instanceID, pending, attempt)
	}

	// Another wake is rebuilding the instance. It carries ITS OWN trigger and
	// cannot deliver this one, so returning here would drop the event and report
	// success to a caller that treats nil as delivered — the hub reports
	// nothing, the timer service surrenders the deadline. Wait for that wake,
	// then retry this trigger from the top: the instance is resident by then, so
	// the delivery above takes it.
	if !t.awaitWake(context.Background(), done) {
		return wakeErr("the engine stopped while awaiting an in-flight wake", nil)
	}

	return t.retryWake(instanceID, pending, attempt)
}

// deliverResident hands the trigger to the loop of an instance in memory, and
// reports whether the loop took it.
func (t *Thresher) deliverResident(
	inst *instance.Instance, pending *instance.PendingTrigger,
) (bool, error) {
	// Another wake has rebuilt the instance. It takes its holds while it is built, so
	// either it has a new one, or it has found the old one before that was lost. That holds
	// also if the instance has left memory again.
	if pending.Lost != nil &&
		t.holds(subKey{inst.ID(), pending.TrackID, pending.EDef.ID()}) {
		return true, nil
	}

	if inst.State() == instance.Dehydrated {
		return false, nil
	}

	if pending.Lost != nil {
		return inst.LoseWait(
			pending.TrackID, pending.Boundary, pending.EDef, pending.Lost)
	}

	if pending.Boundary {
		return inst.FireBoundary(
			pending.TrackID, pending.ArmedID(), pending.EDef)
	}

	return inst.WakeParkedTrack(pending.TrackID, pending.EDef)
}

// awaitParked reports whether the instance may be rebuilt: this engine doesn't
// have it, or its loop has ended before the instance has finished. A dehydrated instance announces its state
// before its last save, so the loop is awaited: a rebuild that came earlier
// would read the record from before the dehydration. The caller holds the latch.
func (t *Thresher) awaitParked(instanceID string) bool {
	inst, err := t.instanceByID(instanceID)
	if err != nil {
		return true
	}

	if loopEnded(inst) {
		return !instanceOver(inst.State())
	}

	if inst.State() != instance.Dehydrated {
		return false
	}

	// the last save may have found that another engine has the instance
	return t.awaitWake(context.Background(), inst.Done()) && !instanceOver(inst.State())
}

// retryWake delivers the trigger again from the top, a bounded number of times.
func (t *Thresher) retryWake(
	instanceID string, pending *instance.PendingTrigger, attempt int,
) error {
	// Bounded, so a storm of concurrent wakes cannot recurse without end.
	// Exhausting the attempts is LOUD: the trigger could not be delivered, and
	// silence is exactly what made the original defect invisible.
	if attempt+1 >= wakeDeliverAttempts {
		return wakeErr("the trigger could not be delivered after "+
			strconv.Itoa(wakeDeliverAttempts)+" attempts — the instance kept "+
			"being rebuilt by concurrent wakes", nil)
	}

	return t.wakeInstanceAttempt(instanceID, pending, attempt+1)
}

// wokenTrackID names the wait the trigger woke, or "all" for a trigger-absent
// hydration, which re-enters every recorded track rather than one.
func wokenTrackID(pending *instance.PendingTrigger) string {
	if pending == nil {
		return "all"
	}

	return pending.TrackID
}

// wakeOutcome reports whether the wake CONTINUED the flow or finished the
// instance outright (ADR-007, §2.7) — the difference between "this trigger
// moved it along" and "this trigger was the last thing it was waiting for",
// which is what an operator reading a residency trace wants to know.
//
// Sampled WITHOUT blocking: this runs on the waking goroutine — the engine's
// single timer service, in the common case — so waiting for the instance to
// settle would serialize every other pending wake behind it. An instance that
// finishes a moment after this reads "continued", and its own Completed fact
// lands immediately after; nothing is lost, and the fast path stays fast.
func wakeOutcome(inst *instance.Instance) string {
	switch inst.State() {
	case instance.Completed:
		return "completed"

	case instance.Terminated, instance.Terminating:
		return "terminated"

	default:
		return "continued"
	}
}

// wakeTriggerLabel names what woke the instance — the trigger's kind, or the
// trigger-absent hydration a human task action performs (ADR-007, §2.7).
func wakeTriggerLabel(pending *instance.PendingTrigger) string {
	if pending == nil || pending.EDef == nil {
		return "TaskAction"
	}

	return string(pending.EDef.Type())
}

// wakeDeliverAttempts bounds how many times a trigger that lost the wake latch
// waits for the in-flight rebuild and re-tries its own delivery. Each round
// costs one rebuild's wait, and a third failure means something is re-parking
// the instance as fast as it wakes — a condition to report, not to keep
// retrying.
const wakeDeliverAttempts = 3

// claimWake latches an instance's wake (single-flight).
//
// The winner gets ok=true and MUST releaseWake when it is done. A loser gets
// ok=false and a channel closed when the in-flight wake finishes — it waits on
// that and then retries its OWN path, because the latch only says the instance
// is being rebuilt by someone else. It says nothing about the caller's payload,
// and every caller has one: a pending trigger, a residency pin, an operator's
// incident operation. Treating a refusal as "my work is done too" would lose
// them.
func (t *Thresher) claimWake(instanceID string) (<-chan struct{}, bool) {
	t.wakeMu.Lock()
	defer t.wakeMu.Unlock()

	if done, inFlight := t.waking[instanceID]; inFlight {
		return done, false
	}

	t.waking[instanceID] = make(chan struct{})

	return nil, true
}

// awaitClaim takes the wake latch for instanceID, waiting while others have it. On a nil
// return the caller OWNS the latch and must releaseWake. A request of the host waits no
// longer than its ctx allows. The number of attempts isn't limited: when many people
// answer their tasks of one instance at once, each waits for its turn.
//
// It is the shared form of "I need to rebuild this instance, and someone else may be
// rebuilding it right now" — the shape every rebuild path needs.
func (t *Thresher) awaitClaim(
	ctx context.Context, instanceID, op string,
) error {
	for {
		done, claimed := t.claimWake(instanceID)
		if claimed {
			return nil
		}

		if t.awaitWake(ctx, done) {
			continue
		}

		engCtx, running := t.engineContext()
		if running && engCtx.Err() == nil && ctx.Err() != nil {
			return ctx.Err()
		}

		// the engine has stopped, even if it has been started again since
		return t.errEngineNotRunning(op)
	}
}

// awaitWake blocks until the in-flight wake signaled by done completes, ctx ends, or
// the engine stops. It reports whether the wake finished — a false means that nobody
// waits for it any more and the caller must not retry.
func (t *Thresher) awaitWake(ctx context.Context, done <-chan struct{}) bool {
	engCtx, running := t.engineContext()
	if !running {
		return false
	}

	select {
	case <-done:
		return true

	case <-ctx.Done():
		return false

	case <-engCtx.Done():
		return false
	}
}

// releaseWake clears an instance's wake latch.
func (t *Thresher) releaseWake(instanceID string) {
	t.wakeMu.Lock()
	done := t.waking[instanceID]
	delete(t.waking, instanceID)
	t.wakeMu.Unlock()

	// Closing releases every caller that lost the claim and is waiting to
	// retry its own path.
	if done != nil {
		close(done)
	}
}

// wakeErr builds one classified wake error.
func wakeErr(msg string, cause error) error {
	if cause == nil {
		return gerrs.New(
			gerrs.M("wake: "+msg),
			gerrs.C(errorClass, gerrs.OperationFailed))
	}

	return gerrs.New(
		gerrs.M("wake: "+msg),
		gerrs.C(errorClass, gerrs.OperationFailed),
		gerrs.E(cause))
}

// reportWakeFailure surfaces one instance's failed wake — the timer fired but
// the instance could not be continued (a decode/registration failure). Loud,
// never silent, never fatal to the service.
func (t *Thresher) reportWakeFailure(instanceID string, err error) {
	t.reportNotBack(instanceID, "wake", err)
}

// reportNotBack tells that an instance didn't come back. An attempt that the stop of the
// engine has interrupted is no failure of the instance, so it is only logged.
func (t *Thresher) reportNotBack(instanceID, reason string, err error) {
	t.cfg.logger.Warn(reason+" failed for instance",
		observability.AttrInstanceID, instanceID, observability.AttrError, err.Error())

	if t.stopping() {
		return
	}

	t.producer.Report(observability.Fact{
		Kind:  observability.KindInstanceState,
		Phase: observability.PhaseFailed,
		Details: map[string]string{
			observability.AttrInstanceID: instanceID,
			observability.AttrReason:     reason,
			observability.AttrError:      err.Error(),
		},
	})
}
