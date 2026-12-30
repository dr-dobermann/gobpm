package waiters

import (
	"context"
	"slices"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// RefreshKeys implements eventproc.KeyedWaiter: a key that no processor names any more
// leaves the broker (ADR-006, §2.5).
//
// messaging.Subscription can't give up one key, so the waiter ends its subscription, returns
// what is left in the channel, and subscribes anew. In between the messages wait in the
// broker.
func (mw *messageWaiter) RefreshKeys() error {
	mw.m.Lock()
	mw.stale = true
	mw.m.Unlock()

	return mw.settle()
}

// settle compares the keys if that is due and nobody else has the turn. Whoever has it does
// the same when it gives the turn up.
func (mw *messageWaiter) settle() error {
	for mw.isStale() && mw.turn.TryLock() {
		err := mw.dropDeadKeys()
		mw.turn.Unlock()

		if err != nil {
			return err
		}
	}

	return nil
}

// tryAgain makes the keys due if the broker has kept a dead one. The next change of the keys
// calls it (ADR-006, §2.5).
func (mw *messageWaiter) tryAgain() {
	mw.m.Lock()
	defer mw.m.Unlock()

	mw.stale = mw.stale || mw.refused
	mw.refused = false
}

func (mw *messageWaiter) isStale() bool {
	mw.m.Lock()
	defer mw.m.Unlock()

	return mw.stale
}

// dropDeadKeys replaces the subscription if the broker has a dead key. The caller has the
// turn.
func (mw *messageWaiter) dropDeadKeys() error {
	mw.m.Lock()
	mw.stale = false
	ctx := mw.ctx
	mw.m.Unlock()

	live, all := mw.namedKeys()
	if all {
		return nil
	}

	old := mw.beginChange(live)
	if old == nil {
		return nil
	}

	if err := old.Unsubscribe(); err != nil {
		// it goes on with the dead key: that takes a message of others, but a second
		// subscription beside this one would take more
		mw.rt.Logger().Error("a dead correlation key stays at the broker",
			observability.AttrWaiterID, mw.id,
			observability.AttrMessageName, mw.name,
			observability.AttrError, err.Error())

		mw.endChange(old, nil)

		mw.m.Lock()
		mw.refused = true
		mw.m.Unlock()

		return nil
	}

	mw.giveBack(old, nil)

	next, err := mw.rt.MessageBroker().Subscribe(ctx, mw.name, live...)
	if err != nil {
		return mw.failChange(ctx, err)
	}

	if !mw.endChange(next, live) {
		// the waiter has ended meanwhile
		mw.endSubscription(next, nil)
	}

	return nil
}

// namedKeys returns the keys that the processors name now. all says that one of them names
// none: it takes whatever comes, so no key can be called dead.
func (mw *messageWaiter) namedKeys() (keys []string, all bool) {
	for _, ep := range mw.EventProcessors() {
		own := processorKeys(ep)
		if len(own) == 0 {
			return nil, true
		}

		keys = append(keys, own...)
	}

	slices.Sort(keys)

	return slices.Compact(keys), len(keys) == 0
}

// unnamed reports whether key is dead: the waiter has subscribed, and no processor names
// it.
func (mw *messageWaiter) unnamed(key string) bool {
	if mw.State() != eventproc.WSRunned {
		return false
	}

	keys, all := mw.namedKeys()

	_, named := slices.BinarySearch(keys, key)

	return !all && !named
}

// serves reports whether ep is registered with the waiter.
func (mw *messageWaiter) serves(ep eventproc.EventProcessor) bool {
	return slices.ContainsFunc(mw.EventProcessors(), sameProcessor(ep))
}

// beginChange returns the subscription to replace, or nil if the waiter doesn't run or the
// broker has no key that isn't in live, which is sorted.
func (mw *messageWaiter) beginChange(live []string) messaging.Subscription {
	mw.m.Lock()
	defer mw.m.Unlock()

	if mw.state != eventproc.WSRunned {
		return nil
	}

	for k := range mw.sent {
		if _, named := slices.BinarySearch(live, k); !named {
			mw.changing = true

			return mw.sub
		}
	}

	return nil
}

// endChange gives the service goroutine sub, which has the keys live, or nil keys if they
// are the same as before. It reports false if the waiter has ended meanwhile and doesn't
// take it.
func (mw *messageWaiter) endChange(sub messaging.Subscription, live []string) bool {
	mw.m.Lock()
	defer mw.m.Unlock()

	mw.changing = false

	defer mw.announceLocked()

	if mw.state != eventproc.WSRunned {
		return false
	}

	mw.sub = sub

	if live != nil {
		mw.sent = make(map[string]struct{}, len(live))
		for _, k := range live {
			mw.sent[k] = struct{}{}
		}
	}

	return true
}

// failChange fails the waiter because the broker has refused the new subscription. If the
// waiter or the engine has stopped meanwhile, nobody has lost anything.
func (mw *messageWaiter) failChange(ctx context.Context, cause error) error {
	mw.m.Lock()
	defer mw.m.Unlock()

	mw.changing = false
	mw.sub = nil

	defer mw.announceLocked()

	if mw.state != eventproc.WSRunned {
		return nil
	}

	if ctx.Err() != nil {
		mw.state = eventproc.WSStopped

		return nil
	}

	mw.state = eventproc.WSFailed
	mw.cause = cause

	return errs.New(
		errs.M("couldn't subscribe again without a dead correlation key"),
		errs.C(MessageWaiterError, errs.OperationFailed),
		errs.D(observability.AttrMessageName, mw.name),
		errs.D(observability.AttrWaiterID, mw.id),
		errs.E(cause))
}

// announceLocked wakes the service goroutine: the subscription isn't the one it listens to
// any more. The caller has mw.m.
func (mw *messageWaiter) announceLocked() {
	if mw.changed != nil {
		close(mw.changed)
	}

	mw.changed = make(chan struct{})
}

// next waits for the next message of the present subscription. It returns false if the
// waiter is over.
func (mw *messageWaiter) next(ctx context.Context) (messaging.Envelope, bool) {
	for {
		mw.m.Lock()
		sub, changed, stop := mw.sub, mw.changed, mw.stopCh
		_, over := terminalStates[mw.state]
		mw.m.Unlock()

		if over || sub == nil {
			return messaging.Envelope{}, false
		}

		select {
		case <-ctx.Done():
			mw.setStateUnlessFailed(eventproc.WSStopped)

			return messaging.Envelope{}, false

		case <-stop:
			mw.rt.Logger().Debug("message waiter stopping", observability.AttrWaiterID, mw.id)

			return messaging.Envelope{}, false

		case <-changed:

		case env, ok := <-sub.C():
			if ok && !mw.changedSince(changed) {
				return env, true
			}

			replaced := mw.awaitChange(ctx, changed, stop)

			if ok {
				// It was left in a subscription that has ended or is ending: nobody may
				// want it any more, and the broker gives it to whoever does.
				mw.giveBack(nil, []messaging.Envelope{env})
			}

			if !replaced {
				mw.setStateUnlessFailed(eventproc.WSStopped)

				return messaging.Envelope{}, false
			}
		}
	}
}

// changedSince reports whether the subscription is being replaced, or has been since changed
// was read.
func (mw *messageWaiter) changedSince(changed <-chan struct{}) bool {
	mw.m.Lock()
	defer mw.m.Unlock()

	return mw.changing || mw.changed != changed
}

// awaitChange waits until the subscription that was read together with changed has been
// replaced. It returns false if nobody replaces it, so the broker has closed it, or if the
// waiter ends first.
func (mw *messageWaiter) awaitChange(
	ctx context.Context, changed, stop <-chan struct{},
) bool {
	if !mw.changedSince(changed) {
		return false
	}

	select {
	case <-changed:
		return true

	case <-stop:
		return false

	case <-ctx.Done():
		return false
	}
}

// present returns the subscription that the waiter has, nil if there is none.
func (mw *messageWaiter) present() messaging.Subscription {
	mw.m.Lock()
	defer mw.m.Unlock()

	return mw.sub
}

// endSubscription ends sub and gives back what nobody has taken from it.
func (mw *messageWaiter) endSubscription(
	sub messaging.Subscription, notTaken []messaging.Envelope,
) {
	if sub != nil {
		if err := sub.Unsubscribe(); err != nil {
			mw.rt.Logger().Warn("message waiter unsubscribe failed",
				observability.AttrWaiterID, mw.id, observability.AttrError, err.Error())
		}
	}

	mw.giveBack(sub, notTaken)
}
