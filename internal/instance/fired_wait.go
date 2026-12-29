package instance

import (
	"context"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
)

// firedWait is a message that has brought an instance back, for an activity that repeats.
// It can't be put into the wait, as the trigger of any other node is: which iteration it is
// for is known only when the activity has come to its wait again (ADR-025, §2.15a).
type firedWait struct {
	// trackID is the track of the activity.
	trackID string
	message trackEvent
}

// takeFiredWait keeps such a message until the activity waits. It returns the trigger that
// a waiting node gets: none in that case.
func (inst *Instance) takeFiredWait(
	doc *checkpoint.Document, p *PendingTrigger,
) *PendingTrigger {
	if !WaitOfIterations(doc, inst.s, p) {
		return p
	}

	inst.firedWait = &firedWait{trackID: p.TrackID, message: trackEvent{
		kind: evDeliver, eDef: p.EDef, answer: answerFor(p.EDef),
	}}

	return nil
}

// AwaitTrigger waits until the instance has dealt with the message that it was brought back
// for. It returns eventproc.ErrNotTaken if nobody waits for the message any more, and nil at
// once if the instance has got its trigger with the record.
func (inst *Instance) AwaitTrigger() error {
	if inst.firedWait == nil {
		return nil
	}

	return inst.answerTo(inst.firedWait.message)
}

// settleFiredWait gives the message to its activity when that has armed its wait. If the
// activity goes on without a wait, the message is for nobody. Loop goroutine only.
func (ls *loopState) settleFiredWait(ctx context.Context, ev trackEvent) {
	f := ls.firedWait
	if f == nil || ev.track == nil || ev.track.ID() != f.trackID {
		return
	}

	armed := ev.kind == evWaitArmed
	if !armed && ev.kind != evMoved && !trackEnds.Has(ev.kind) {
		return
	}

	ls.firedWait = nil

	if armed && !ls.detached && !ls.stopping && ls.dispatchMessage(ctx, f.message.eDef) {
		f.message.taken()

		return
	}

	f.message.reply(eventproc.ErrNotTaken)
}
