package thresher

import (
	"context"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/observability"

	"github.com/dr-dobermann/gobpm/pkg/exec"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// subHolder is the engine-owned hub subscriber standing in for ONE
// message/signal wait of one track (ADR-007, §2.4). The hub points at it from
// the moment the wait is armed, so it outlives the instance's goroutines: a
// trigger arriving after the instance released them reaches the holder, never
// a vanished loop. On fire it drives the shared wake path, which forks on
// residency (resident → deliver into the live loop; dehydrated →
// rebuild from the checkpoint, which applies the correlation rule, and continue).
type subHolder struct {
	th   *Thresher
	eDef flow.EventDefinition
	// iteration names the iteration that waits, nil if the catch doesn't tell them
	// apart. The holders of one catch in one instance share a turn.
	iteration *exec.WaitIteration
	turn      *messageTurn
	foundation.BaseElement
	instanceID string
	// trackID changes when the wait moves to another track. Guarded by the
	// engine's subMu.
	trackID string
	// convKeys are the held instance's conversation key values, captured at
	// arm time. The message waiter reads them through CorrelationKeys to build
	// its broker subscription, so the holder listens to exactly the
	// conversation the instance's own registration would have (ADR-016).
	convKeys []string
	// kind says whether the wait is the track's own or a boundary's.
	kind exec.WaitKind
	// again counts how often a rebuilt instance has found this hold and kept it.
	// Guarded by the engine's subMu.
	again int
}

// CorrelationKeys implements the message waiter's declared-filter capability
// (ADR-007, §2.4): the holder stands in for the instance, so it contributes the
// same conversation keys — a foreign conversation is filtered at the broker and
// never reaches a released instance.
func (h *subHolder) CorrelationKeys() []string { return h.convKeys }

// WaitMoved implements eventproc.InstanceWait: another engine has the instance and holds
// this wait now, so this one forgets it.
func (h *subHolder) WaitMoved() {
	h.th.dropSubscriptions(func(_ subKey, held *subHolder) bool { return held == h })
}

// ProcessEvent is the hub's delivery point: hand the trigger to the wake path.
// An error here would be reported by the hub against the holder, so failures
// are surfaced through the engine's own reporting instead (never fatal to the
// subscription). The one answer is eventproc.ErrNotTaken: the message goes back to the
// broker (ADR-033, §2.8).
func (h *subHolder) ProcessEvent(
	ctx context.Context, eDef flow.EventDefinition,
) error {
	if h.iteration == nil {
		return h.th.wakeFromSubscription(h, eDef)
	}

	return h.turn.once(eDef, func() error {
		return h.th.wakeIteration(ctx, h, eDef)
	})
}

// subKey identifies one held subscription — a track may hold several (the
// Event-Based Gateway arms a set, ADR-007, §2.4).
type subKey struct {
	instanceID string
	trackID    string
	eDefID     string
}

// key is where h is recorded. The caller holds the engine's subMu.
func (h *subHolder) key() subKey {
	return subKey{h.instanceID, h.trackID, h.eDef.ID()}
}

// HoldSubscription implements exec.WaitHolders (ADR-007, §2.4): register the
// engine's own subscriber for a message/signal wait so the subscription
// survives the instance's release. The instance then registers nothing itself.
func (t *Thresher) HoldSubscription(
	instanceID, trackID string,
	eDef flow.EventDefinition,
	convKeys []string,
	kind exec.WaitKind,
	iteration *exec.WaitIteration,
) error {
	if eDef == nil {
		return errNoHold("HoldSubscription: a nil EventDefinition isn't allowed")
	}

	if err := checkIteration(eDef, iteration); err != nil {
		return err
	}

	// Without a repository there is no checkpoint to wake from, so holding a
	// subscription would strand the wait — decline and let the instance keep it.
	if !t.cfg.repoSet {
		return errNoHold("HoldSubscription: the engine holds no checkpoints")
	}

	be, err := foundation.NewBaseElement()
	if err != nil {
		return errNoHold("HoldSubscription: couldn't mint the holder identity")
	}

	h := &subHolder{
		BaseElement: *be,
		th:          t,
		instanceID:  instanceID,
		trackID:     trackID,
		eDef:        eDef,
		kind:        kind,
		iteration:   ownIteration(iteration),
		convKeys:    append([]string{}, convKeys...),
	}

	// The arm is not atomic, so a ReleaseWaits for this track — an interrupting
	// boundary, an Event-Based gateway's losing arm — can land in the middle of
	// it. Recording first makes the hold VISIBLE to that release; confirming
	// afterwards makes it EFFECTIVE. Neither half suffices alone:
	// arm-then-record leaves a release scanning an empty map while the holder is
	// already live on the hub, and record-then-arm alone leaves the release
	// unregistering a holder the hub does not know yet — both end with a
	// subscription registered forever, able to wake an instance for a wait
	// nobody is waiting on.
	key := subKey{instanceID, trackID, eDef.ID()}

	t.subMu.Lock()

	prev := t.subs[key]
	if prev != nil && prev.sameAs(h) {
		// A rebuilt instance holds its waits again, and this one has never
		// been given up.
		prev.again++
		t.subMu.Unlock()

		return nil
	}

	h.turn = t.turnOf(h)
	t.subs[key] = h
	t.subMu.Unlock()

	if err := (instanceSide{t}).RegisterEvent(h, eDef); err != nil {
		t.dropHold(key, h, prev)

		return err
	}

	// The new subscriber listens already, so nothing is missed in between.
	if prev != nil {
		t.withdraw(instanceID, trackID, prev)
	}

	// The confirm: if the record is no longer ours, a release took it while the
	// arm ran and its own withdrawal could not reach the hub. Withdraw here —
	// the release is authoritative, so this is a success, not a failed hold.
	if !t.holdStillRecorded(key, h) {
		t.withdraw(instanceID, trackID, h)
	}

	return nil
}

// holdStillRecorded reports whether key still names h — false once a
// ReleaseWaits has withdrawn the track's holds.
func (t *Thresher) holdStillRecorded(key subKey, h *subHolder) bool {
	t.subMu.Lock()
	defer t.subMu.Unlock()

	cur, ok := t.subs[key]

	return ok && cur == h
}

// dropHold undoes the record of h iff key still names it, so a rollback never
// clobbers a record some other arm has since put there. The holder that h was to
// replace goes on listening, so its record comes back.
func (t *Thresher) dropHold(key subKey, h, prev *subHolder) {
	t.subMu.Lock()
	defer t.subMu.Unlock()

	if cur, ok := t.subs[key]; !ok || cur != h {
		return
	}

	if prev != nil {
		t.subs[key] = prev

		return
	}

	delete(t.subs, key)
}

// sameAs reports whether two holders of one key listen to the same thing.
func (h *subHolder) sameAs(o *subHolder) bool {
	return h.kind == o.kind && sameIteration(h.iteration, o.iteration) &&
		slices.Equal(
			slices.Sorted(slices.Values(h.convKeys)),
			slices.Sorted(slices.Values(o.convKeys)))
}

// MoveWaits implements exec.WaitHolders.
func (t *Thresher) MoveWaits(instanceID, fromTrackID, toTrackID string) {
	if t.timerSvc != nil {
		t.timerSvc.move(instanceID, fromTrackID, toTrackID)
	}

	t.subMu.Lock()
	defer t.subMu.Unlock()

	for k, h := range t.subs {
		if k.instanceID != instanceID || k.trackID != fromTrackID {
			continue
		}

		delete(t.subs, k)

		h.trackID = toTrackID
		k.trackID = toTrackID
		t.subs[k] = h
	}
}

// pendingOf builds what the holder's wake carries. The definition that the wait was armed
// with names it: a signal arrives with the definition of its sender.
// The second result is h.again at this moment.
func (t *Thresher) pendingOf(
	h *subHolder, eDef flow.EventDefinition,
) (*instance.PendingTrigger, int) {
	t.subMu.Lock()
	defer t.subMu.Unlock()

	return &instance.PendingTrigger{
		TrackID: h.trackID, EDef: eDef, Armed: h.eDef,
		Boundary: h.kind == exec.WaitBoundary,
	}, h.again
}

// EndWait implements exec.WaitHolders: the wait of the node is over, and what guards the
// activity stays.
func (t *Thresher) EndWait(instanceID, trackID string) {
	if t.timerSvc != nil {
		t.timerSvc.endWait(instanceID, trackID)
	}

	t.dropSubscriptions(func(k subKey, h *subHolder) bool {
		return k.instanceID == instanceID && k.trackID == trackID &&
			h.kind == exec.WaitNode
	})
}

// ReleaseWaits implements exec.WaitHolders: withdraw EVERY hold taken for a
// track — its timer deadline and all its subscriptions (the whole set an
// Event-Based Gateway armed). Idempotent.
func (t *Thresher) ReleaseWaits(instanceID, trackID string) {
	if t.timerSvc != nil {
		t.timerSvc.release(instanceID, trackID)
	}

	t.dropSubscriptions(func(k subKey, _ *subHolder) bool {
		return k.instanceID == instanceID && k.trackID == trackID
	})
}

// releaseInstanceHolds withdraws every hold of an instance.
func (t *Thresher) releaseInstanceHolds(instanceID string) {
	if t.timerSvc != nil {
		t.timerSvc.releaseInstance(instanceID)
	}

	t.dropSubscriptions(func(k subKey, _ *subHolder) bool {
		return k.instanceID == instanceID
	})
}

// takeOutdatedHolds withdraws the subscriptions of the claimed instances that another
// engine has had meanwhile. Such a subscription may have moved to that engine (ADR-033,
// §2.8), so the instance subscribes anew when it is rebuilt.
func (t *Thresher) takeOutdatedHolds(claims []*claim) map[subKey]*subHolder {
	outdated := map[string]bool{}
	for _, c := range claims {
		outdated[c.rec.ID] = t.hasRunElsewhere(c)
	}

	return t.dropSubscriptions(func(k subKey, _ *subHolder) bool {
		return outdated[k.instanceID]
	})
}

// holdAgain takes back what takeOutdatedHolds has withdrawn, because the instance couldn't
// be rebuilt: these subscriptions may be the only ones that can still wake it. The caller
// still has the claims, or another engine could subscribe first and lose its subscription.
func (t *Thresher) holdAgain(taken map[subKey]*subHolder) {
	for key, h := range taken {
		t.subMu.Lock()
		t.subs[key] = h
		t.subMu.Unlock()

		if err := (instanceSide{t}).RegisterEvent(h, h.eDef); err != nil {
			t.dropHold(key, h, nil)

			t.cfg.logger.Error("a wait of an instance can't be held any more",
				observability.AttrInstanceID, key.instanceID,
				observability.AttrTrackID, key.trackID,
				observability.AttrEventDefinitionID, key.eDefID,
				observability.AttrError, err.Error())
		}
	}
}

// dropSubscriptions gives up the subscriptions that match, and returns them.
func (t *Thresher) dropSubscriptions(
	match func(subKey, *subHolder) bool,
) map[subKey]*subHolder {
	dropped := map[subKey]*subHolder{}

	t.subMu.Lock()

	for k, h := range t.subs {
		if match(k, h) {
			dropped[k] = h

			delete(t.subs, k)
		}
	}

	t.subMu.Unlock()

	// unregister outside the lock: the hub is an independent subsystem and must
	// never be touched under an engine lock.
	for k, h := range dropped {
		t.withdraw(k.instanceID, k.trackID, h)
	}

	return dropped
}

// withdraw takes one holder off the hub. A failure is a Debug fact, never an
// error: the waiter may already be gone (a fired timer self-removes), and there
// is nothing a caller could do with it.
func (t *Thresher) withdraw(instanceID, trackID string, h *subHolder) {
	if err := (instanceSide{t}).UnregisterEvent(h, h.eDef.ID()); err != nil {
		t.cfg.logger.Debug("releasing a held subscription",
			observability.AttrInstanceID, instanceID, observability.AttrTrackID, trackID,
			observability.AttrEventDefinitionID, h.eDef.ID(), observability.AttrError, err.Error())
	}
}

// wakeFromSubscription drives a fired message/signal into the wake path (ADR-007,
// §2.4). Correlation is already settled by the time a message arrives here — the holder
// subscribes keyed to the instance's conversation, so the broker filters foreign ones
// exactly as it does for a resident instance. The rebuilt instance still applies the
// authoritative rule (it also ASSOCIATES the derived keys), and a message that fails it
// there is a benign drop, not an engine failure.
//
// A message that is refused because the instance or the wait isn't this engine's any
// more is not dropped: the hold is given up, and the answer eventproc.ErrNotTaken makes
// the waiter return the message to the broker (ADR-033, §2.8). If the wake fails, the
// message is kept and the wake is tried again until it succeeds, the hold is given up or
// the engine stops; then the message is returned too.
func (t *Thresher) wakeFromSubscription(
	h *subHolder, eDef flow.EventDefinition,
) error {
	for {
		refused := t.siblingsOf(h)
		pending, again := t.pendingOf(h, eDef)
		err := t.wakeInstance(h.instanceID, pending)

		if h.eDef.Type() != flow.TriggerMessage || err == nil || correlationDrop(err) {
			t.reportDropOrFailure(h, pending, eDef, again, err)

			return nil
		}

		if refusedFor(err) == 0 {
			if t.failedWakeMayBeRepeated(h, err) {
				continue
			}

			t.reportReturned(h, pending, err)

			return eventproc.ErrNotTaken
		}

		refused[h] = again

		if t.giveUpHolds(refused) {
			t.reportReturned(h, pending, err)

			return eventproc.ErrNotTaken
		}

		// the instance has come back meanwhile, and the message is for it
	}
}

// failedWakeMayBeRepeated reports the failed wake and waits for the time of the next one.
// It returns false if the engine stops, because another one may take the message then, or
// if h isn't held any more.
func (t *Thresher) failedWakeMayBeRepeated(h *subHolder, err error) bool {
	engCtx, running := t.engineContext()
	if !running || engCtx.Err() != nil {
		return false
	}

	t.reportWakeFailure(h.instanceID, err)

	select {
	case <-t.cfg.Clock().After(t.cfg.wakeBackoff):
	case <-engCtx.Done():
		return false
	}

	t.subMu.Lock()
	defer t.subMu.Unlock()

	return t.subs[h.key()] == h
}

// stopping reports whether the engine doesn't run any more.
func (t *Thresher) stopping() bool {
	engCtx, running := t.engineContext()

	return !running || engCtx.Err() != nil
}

// correlationDrop reports whether the trigger belongs to another conversation.
func correlationDrop(err error) bool {
	return instance.HasClass(err, correlationDropClass)
}

// reportReturned records a message that goes back to the broker. Nothing is lost, so
// that is no warning.
func (t *Thresher) reportReturned(
	h *subHolder, pending *instance.PendingTrigger, err error,
) {
	t.cfg.logger.Debug("a message goes back to the broker",
		observability.AttrInstanceID, h.instanceID,
		observability.AttrTrackID, pending.TrackID,
		observability.AttrEventDefinitionID, h.eDef.ID(),
		observability.AttrError, err.Error())
}

// giveUpHold gives up one held subscription because of an answer about the instance that
// was asked for when h.again was again. It reports false if the instance has come back
// since and has kept the hold: then the answer is out of date, and the hold stays.
func (t *Thresher) giveUpHold(h *subHolder, again int) bool {
	return t.giveUpHolds(map[*subHolder]int{h: again})
}

// giveUpHolds gives up several holds by the same rule, all of them or none.
func (t *Thresher) giveUpHolds(refused map[*subHolder]int) bool {
	t.subMu.Lock()

	dropped := map[subKey]*subHolder{}

	for h, again := range refused {
		if t.subs[h.key()] != h {
			continue // given up already
		}

		if h.again != again {
			t.subMu.Unlock()

			return false
		}

		dropped[h.key()] = h
	}

	for k := range dropped {
		delete(t.subs, k)
	}

	t.subMu.Unlock()

	for k, h := range dropped {
		t.withdraw(k.instanceID, k.trackID, h)
	}

	return true
}

// reportDropOrFailure classifies a wake's outcome: nothing to say on success, a
// Debug line when the trigger simply belonged to ANOTHER conversation (a benign
// drop — the instance stays dehydrated, exactly as a resident one would drop
// the message and stay parked), a line for a claim that the record refuses
// (ADR-033, §2.8), and the loud operator fact for everything else.
func (t *Thresher) reportDropOrFailure(
	h *subHolder,
	pending *instance.PendingTrigger,
	eDef flow.EventDefinition,
	again int,
	err error,
) {
	if err == nil {
		return
	}

	if correlationDrop(err) {
		t.cfg.logger.Debug("a wake trigger belongs to another conversation",
			observability.AttrInstanceID, h.instanceID,
			observability.AttrTrackID, pending.TrackID,
			observability.AttrEventDefinitionID, eDef.ID())

		return
	}

	switch refusedFor(err) {
	case finishedAlready:
		t.reportRefusedWake(h.instanceID, pending, err)

	case waitGone:
		t.reportRefusedWake(h.instanceID, pending, err)
		t.giveUpHold(h, again)

	case heldElsewhere:
		// a signal: the engine that has the instance gets its own, and nobody
		// else tells that this one was dropped
		t.cfg.logger.Warn("a trigger is dropped: another engine has the instance",
			observability.AttrInstanceID, h.instanceID,
			observability.AttrTrackID, pending.TrackID,
			observability.AttrEventDefinitionID, eDef.ID(),
			observability.AttrError, err.Error())

	default:
		t.reportWakeFailure(h.instanceID, err)
	}
}
