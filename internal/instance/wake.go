package instance

import (
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// WakeParkedTrack routes a trigger from an engine-level holder into a RESIDENT
// instance's live loop (ADR-007, §2.4): the holder (e.g. the engine timer
// service) fired while the instance still holds its loop — it dehydrated only
// some of its tracks, or none yet — so the parked track resumes exactly as an
// in-hub waiter's ProcessEvent would, via evDeliver. For a signal or a timer the
// track is resolved by id from the lock-free snapshot; an unknown or already-moved
// track is a stale fire and a no-op (the wait moved on before the deadline). A
// message goes without a track to the loop's correlation gate, and the error is
// eventproc.ErrNotTaken if nobody waits for it any more. A DEHYDRATED
// instance never reaches here — the engine rebuilds it from its checkpoint
// instead (the wake fork, ADR-007, §2.3).
func (inst *Instance) WakeParkedTrack(
	trackID string, eDef flow.EventDefinition,
) (delivered bool, err error) {
	if eDef == nil {
		return false, errs.New(
			errs.M("WakeParkedTrack: a nil trigger isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// A MESSAGE keeps the track-less shape the loop's correlation gate keys on
	// (dispatchToParked gates exactly when ev.track == nil, resolving the target
	// through msgIdx): routing it with a track would silently SKIP correlation
	// and deliver a foreign conversation's message. Signal/timer carry their
	// track, as they always have.
	if eDef.Type() == flow.TriggerMessage {
		return inst.offer(trackEvent{kind: evDeliver, eDef: eDef})
	}

	snap := inst.tracksSnap.Load()
	if snap == nil {
		return true, nil // nothing spawned — a stale fire, benignly dropped
	}

	for _, t := range *snap {
		if t.ID() == trackID {
			return inst.offer(
				trackEvent{kind: evDeliver, track: t, eDef: eDef})
		}
	}

	return true, nil // the wait moved on — a stale fire, benignly dropped
}

// offer hands an engine-held trigger to the loop, reporting whether it was taken. The
// send blocks until the loop reads it or the loop is gone, and the loop reads
// only from inside its event body — which applies the event before it can
// evaluate dehydration. So a true return means the trigger is guaranteed to be
// applied to a live loop, and a false return means the instance released its
// goroutines underneath us and must be woken from its checkpoint instead (a
// trigger racing the cut is never lost). For a message it waits for the answer of the
// loop too.
func (inst *Instance) offer(ev trackEvent) (bool, error) {
	ev.answer = answerFor(ev.message())

	select {
	case inst.triggers <- ev:
		return true, inst.answerTo(ev)

	case <-inst.loopDone:
		return false, nil
	}
}

// askTaken hands the trigger of a subscription to the loop. For a message it waits until
// the loop has applied it, and returns eventproc.ErrNotTaken if nobody waits for it here
// any more (ADR-017, §2). The loop needs nothing from the goroutine that waits.
func (inst *Instance) askTaken(ev trackEvent) error {
	ev.answer = answerFor(ev.message())
	inst.emit(ev)

	return inst.answerTo(ev)
}

// answerFor makes the channel for the answer about a message.
func answerFor(eDef flow.EventDefinition) chan error {
	if !isMessage(eDef) {
		return nil
	}

	return make(chan error, 1)
}

// answerTo waits for the answer of the loop. One that has ended without reading the event
// hasn't taken it.
func (inst *Instance) answerTo(ev trackEvent) error {
	if ev.answer == nil {
		return nil
	}

	select {
	case err := <-ev.answer:
		return err

	case <-inst.loopDone:
	}

	// the loop may have answered with its last step
	select {
	case err := <-ev.answer:
		return err

	default:
		return eventproc.ErrNotTaken
	}
}
