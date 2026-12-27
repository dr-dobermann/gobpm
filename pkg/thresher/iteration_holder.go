package thresher

import (
	"context"
	"slices"
	"sync"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// messageTurn makes the holders of one catch serve a message once. The hub gives it to
// each of them in turn, one message after another: the first one asked finds the
// iteration it is for, and the others repeat the answer (ADR-006, §2.9.3).
type messageTurn struct {
	last   flow.EventDefinition
	answer error
	mu     sync.Mutex
}

// once serves eDef unless that has been done, and returns the answer.
func (mt *messageTurn) once(eDef flow.EventDefinition, serve func() error) error {
	mt.mu.Lock()
	served, answer := mt.last == eDef, mt.answer
	mt.mu.Unlock()

	if served {
		return answer
	}

	// not under the lock: it wakes the instance
	answer = serve()

	mt.mu.Lock()
	defer mt.mu.Unlock()

	mt.last, mt.answer = eDef, answer

	return answer
}

// siblingOf reports whether both hold a wait of one catch in one instance that tells
// its iterations apart.
func (h *subHolder) siblingOf(o *subHolder) bool {
	return h.iteration != nil && o.iteration != nil &&
		h.instanceID == o.instanceID && h.eDef.ID() == o.eDef.ID()
}

// turnOf returns the turn that h shares with its siblings. The caller holds subMu.
func (t *Thresher) turnOf(h *subHolder) *messageTurn {
	for _, o := range t.subs {
		if h.siblingOf(o) {
			return o.turn
		}
	}

	return &messageTurn{}
}

// siblingsOf returns the holders of the same catch that are held now, h included if it
// is, each with its count of returns. A catch that doesn't tell its iterations apart
// has none.
func (t *Thresher) siblingsOf(h *subHolder) map[*subHolder]int {
	t.subMu.Lock()
	defer t.subMu.Unlock()

	held := map[*subHolder]int{}

	for _, o := range t.subs {
		if h.siblingOf(o) {
			held[o] = o.again
		}
	}

	return held
}

// wakeIteration wakes the instance for the iteration that the message is for. A message
// for none of them is dropped, as an instance in memory does it. If another engine has
// the instance by now, other iterations may wait there, and the message goes back to the
// broker.
func (t *Thresher) wakeIteration(
	ctx context.Context, h *subHolder, eDef flow.EventDefinition,
) error {
	value, ok, err := instance.MessageKey(
		ctx, t.cfg.ExpressionEngine(), h.iteration.Key, eDef)

	for {
		siblings := t.siblingsOf(h)
		if len(siblings) == 0 {
			// all were given up while the message came
			return eventproc.ErrNotTaken
		}

		if ok && err == nil {
			if first := firstWith(siblings, value); first != nil {
				return t.wakeFromSubscription(first, eDef)
			}
		}

		elsewhere, unknown := t.runsElsewhere(ctx, h.instanceID)
		if !elsewhere {
			t.reportForNoIteration(h, err, unknown)

			return nil
		}

		if t.giveUpHolds(siblings) {
			return eventproc.ErrNotTaken
		}

		// the instance has come back meanwhile
	}
}

// firstWith returns the holder with the lowest ordinals among those whose iteration
// waits for value, or nil.
func firstWith(held map[*subHolder]int, value string) *subHolder {
	var first *subHolder

	for h := range held {
		if h.iteration.Value == value && (first == nil || slices.Compare(
			h.iteration.Ordinals, first.iteration.Ordinals) < 0) {
			first = h
		}
	}

	return first
}

// runsElsewhere reports whether an instance that isn't in memory here has finished or
// belongs to another engine. The error says why that couldn't be found out.
func (t *Thresher) runsElsewhere(
	ctx context.Context, instanceID string,
) (bool, error) {
	if inst, err := t.instanceByID(instanceID); err == nil && !loopEnded(inst) {
		return false, nil
	}

	_, err := t.claimableRecord(ctx, instanceID, claimToWake)
	if refusedFor(err) != 0 {
		return true, nil
	}

	return false, err
}

// reportForNoIteration records a message that is for none of the iterations. keyErr says
// why its key couldn't be derived, and recErr why the record of the instance couldn't be
// read, if so.
func (t *Thresher) reportForNoIteration(h *subHolder, keyErr, recErr error) {
	attrs := []any{
		observability.AttrInstanceID, h.instanceID,
		observability.AttrEventDefinitionID, h.eDef.ID(),
	}

	if keyErr != nil {
		attrs = append(attrs, observability.AttrReason, keyErr.Error())
	}

	if recErr != nil {
		t.cfg.logger.Warn("a message is dropped: the record of its instance "+
			"can't be read", append(attrs, observability.AttrError, recErr.Error())...)

		return
	}

	t.cfg.logger.Debug("no iteration waits for the message", attrs...)
}

// sameIteration reports whether both name the same iteration, or none.
func sameIteration(a, b *exec.WaitIteration) bool {
	if a == nil || b == nil {
		return a == b
	}

	return a.Key == b.Key && a.Value == b.Value &&
		slices.Equal(a.Ordinals, b.Ordinals)
}

// checkIteration refuses an iteration that a message can't be compared with. Only the
// message catch of a node tells its iterations apart (ADR-006, §2.9.3).
func checkIteration(
	eDef flow.EventDefinition, kind exec.WaitKind, iteration *exec.WaitIteration,
) error {
	if iteration == nil {
		return nil
	}

	if iteration.Key == nil {
		return errNoHold("HoldSubscription: an iteration without a key isn't allowed")
	}

	if kind != exec.WaitNode || eDef.Type() != flow.TriggerMessage {
		return errNoHold("HoldSubscription: an iteration is allowed only for the " +
			"message catch of a node")
	}

	return nil
}

// ownIteration copies it, so that the caller can use its own again.
func ownIteration(it *exec.WaitIteration) *exec.WaitIteration {
	if it == nil {
		return nil
	}

	own := *it
	own.Ordinals = slices.Clone(it.Ordinals)

	return &own
}
