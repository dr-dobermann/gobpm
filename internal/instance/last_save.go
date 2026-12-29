package instance

import (
	"context"
	"time"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// firstPausePerLease is the part of the lease window that passes before the last save is
// repeated for the first time. Every next pause is twice as long, up to the pause of the
// renewal, so that a short failure of the store delays the end of an instance only a
// little (ADR-033, §2.8).
const firstPausePerLease = 30

// WithEngineStop gives the instance the signal that the engine is being stopped. The
// context of the instance doesn't tell it from a cancel of the instance alone.
func WithEngineStop(stop <-chan struct{}) Option {
	return func(cfg *newConfig) {
		cfg.engineStop = stop
	}
}

// saveEnd writes the last record of the instance, and repeats it while the store fails
// and the lease is valid: until then no other engine can claim the instance and run its
// last steps again (ADR-033, §2.8).
func (ls *loopState) saveEnd(ctx context.Context, final State) saveResult {
	inst := ls.inst
	if inst.cpOwner == "" {
		return saveDone // nothing is saved of an instance without checkpointing
	}

	// a new instance whose saves have all failed has no lease that could run out
	until := inst.cpExpiry
	if until.IsZero() {
		until = inst.now().Add(inst.cpTTL)
	}

	pause := inst.cpTTL / firstPausePerLease

	for {
		res := ls.writeCheckpoint(ctx, final)

		left := until.Sub(inst.now())
		if res != saveUndecided || left <= 0 || !ls.waitToSave(min(pause, left)) {
			return res
		}

		pause = min(2*pause, inst.cpTTL/renewalsPerLease)
	}
}

// waitToSave waits before the last save is repeated, and reports false if the engine is
// being stopped. What comes meanwhile is dropped, as it is after the end: whoever sends
// it must not wait, because the timer service is one for all instances.
func (ls *loopState) waitToSave(pause time.Duration) bool {
	inst := ls.inst
	over := inst.Clock().After(pause)

	for {
		select {
		case <-over:
			return true

		case <-inst.engineStop:
			return false

		case ev := <-inst.triggers:
			ls.dropLate(ev)

		case ev := <-inst.events:
			ls.dropLate(ev)
		}
	}
}

// dropLate records an event that came after the last step of the instance.
func (ls *loopState) dropLate(ev trackEvent) {
	ls.inst.Logger().Debug("an event came after the end of the instance",
		observability.AttrInstanceID, ls.inst.ID(),
		"kind", ev.kind.String(),
		observability.AttrTrackID, eventTrackID(ev))

	ev.reply(eventproc.ErrNotTaken)
}

// EndErr returns the error of an instance that has reached its end here: the one that
// stopped it, if any. If the end isn't saved, the error has the class errs.NotSaved, and
// the one that stopped the instance is its cause.
func (inst *Instance) EndErr() error {
	err := inst.LastErr()
	if !inst.unsavedEnd.Load() {
		return err
	}

	opts := []errs.Option{
		errs.M("the end of instance %q isn't saved: another engine may repeat "+
			"its last steps", inst.ID()),
		errs.C(errorClass, errs.NotSaved),
		errs.D(observability.AttrInstanceID, inst.ID()),
	}

	if err != nil {
		opts = append(opts, errs.E(err))
	}

	return errs.New(opts...)
}
