package instance

import (
	"slices"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// lostWait goes to a waiting execution instead of an event: its subscription is gone, and
// the execution fails as if the broker had refused it at once (ADR-006, §2.5).
type lostWait struct {
	flow.EventDefinition
	cause error
}

// WaitLost implements eventproc.WaitLoser for the messages that the instance has subscribed
// to for its tracks.
func (inst *Instance) WaitLost(eDef flow.EventDefinition, cause error) {
	inst.emit(trackEvent{kind: evWaitLost, eDef: eDef, err: cause})
}

// WaitLost — see Instance.WaitLost. The wait belongs to the iterations of one activity.
func (d *iterDecorator) WaitLost(eDef flow.EventDefinition, cause error) {
	d.t.instance.emit(trackEvent{
		kind: evWaitLost, track: d.t, eDef: eDef, err: cause})
}

// WaitLost — see iterDecorator.WaitLost.
func (d *loopDecorator) WaitLost(eDef flow.EventDefinition, cause error) {
	d.t.instance.emit(trackEvent{
		kind: evWaitLost, track: d.t, eDef: eDef, err: cause})
}

// WaitLost implements eventproc.WaitLoser for a boundary event.
func (w *boundaryWatch) WaitLost(eDef flow.EventDefinition, cause error) {
	w.host.instance.emit(trackEvent{
		kind: evWaitLost, watch: w, eDef: eDef, err: cause})
}

// WaitLost implements eventproc.WaitLoser for the start of an Event Sub-Process.
func (w *scopeHandlerWatch) WaitLost(eDef flow.EventDefinition, cause error) {
	w.inst.emit(trackEvent{
		kind: evWaitLost, handler: w, eDef: eDef, err: cause})
}

// LoseWait tells a resident instance that a wait which the engine holds for it is lost, and
// reports whether the loop has taken it. boundary says that a boundary event of the track
// waits, and not the track.
func (inst *Instance) LoseWait(
	trackID string, boundary bool, eDef flow.EventDefinition, cause error,
) (bool, error) {
	if trackID == "" || eDef == nil || cause == nil {
		return false, errs.New(
			errs.M("Instance.LoseWait: an empty track id, definition or cause "+
				"isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed),
			errs.D(observability.AttrTrackID, trackID))
	}

	ev := trackEvent{kind: evWaitLost, eDef: eDef, err: cause}

	if boundary {
		ev.arm = &heldArm{trackID: trackID, defID: eDef.ID()}

		return inst.offer(ev), nil
	}

	if snap := inst.tracksSnap.Load(); snap != nil {
		for _, t := range *snap {
			if t.ID() == trackID {
				ev.track = t

				return inst.offer(ev), nil
			}
		}
	}

	return true, nil // the wait is over
}

// applyWaitLost fails what can't wait any more: an activity by its own failure, and an
// instance whose boundary or Event Sub-Process is lost as when it couldn't be armed. A wait
// that has ended meanwhile has lost nothing. Loop goroutine only.
func (ls *loopState) applyWaitLost(ev trackEvent) {
	if ls.stopping {
		return
	}

	switch {
	case ev.watch != nil || ev.arm != nil:
		for id, ws := range ls.watchers {
			for _, w := range ws {
				if w == ev.watch || ev.arm != nil && w.stands(*ev.arm) {
					ls.failArm(w, ls.position[id], ev.err)

					return
				}
			}
		}

	case ev.handler != nil:
		if slices.Contains(ls.scopeHandlers[ev.handler.path], ev.handler) {
			ls.inst.fail(ev.err)
			ls.stopAll()
		}

	default:
		ls.loseWaits(ev)
	}
}

// loseWaits fails every track that waits for the message of ev: that of ev, or, if there is
// none, all that the instance has subscribed for.
func (ls *loopState) loseWaits(ev trackEvent) {
	id := ev.eDef.ID()
	lost := &lostWait{EventDefinition: ev.eDef, cause: ev.err}

	for _, sub := range slices.Clone(ls.msgIdx[id]) {
		if ev.track != nil && sub.track != ev.track ||
			ev.track == nil && sub.iterProc != nil {
			continue
		}

		if sub.iterProc != nil {
			ls.deliverToIteration(sub, id, lost)

			continue
		}

		ls.flipNotParked(sub.track)
		sub.track.evtCh <- lost
	}
}

// refreshKeys tells the hub that an execution which has waited for eDefID names its key no
// longer, while its subscriber stays (ADR-006, §2.9.5). It reaches the hub structurally, as
// extendReceivers does.
func (inst *Instance) refreshKeys(eDefID string) {
	r, ok := inst.parentEventProducer.(interface {
		RefreshEventKeys(eDefID string) error
	})
	if !ok {
		return
	}

	if err := r.RefreshEventKeys(eDefID); err != nil {
		inst.Logger().Warn("couldn't ask for a comparison of the correlation keys",
			observability.AttrInstanceID, inst.ID(),
			observability.AttrEventDefinitionID, eDefID,
			observability.AttrError, err.Error())
	}
}

var (
	_ eventproc.WaitLoser = (*Instance)(nil)
	_ eventproc.WaitLoser = (*iterDecorator)(nil)
	_ eventproc.WaitLoser = (*loopDecorator)(nil)
	_ eventproc.WaitLoser = (*boundaryWatch)(nil)
	_ eventproc.WaitLoser = (*scopeHandlerWatch)(nil)
)
