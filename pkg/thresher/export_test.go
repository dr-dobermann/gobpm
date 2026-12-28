package thresher

import (
	"maps"

	"github.com/dr-dobermann/gobpm/internal/instance"
)

// SignalCatchers reports how many signal-catch processors the engine's hub
// currently holds for name — the deterministic readiness gate for black-box
// signal tests (FIX-021): a catcher's token parks before its hub registration
// runs, so neither a parked token nor a sleep proves a thrown signal has a
// catcher yet. Counts processors, not waiters — a second instance of the same
// shared-id catch joins the existing waiter. Compiled only into test binaries
// (export_test pattern); returns 0 when the hub is not the concrete eventhub
// (a mock).
func SignalCatchers(th *Thresher, name string) int {
	h, ok := th.eventHub.(interface{ SignalCatchers(string) int })
	if !ok {
		return 0
	}

	return h.SignalCatchers(name)
}

// SetCancelParkSeam installs the function Cancel runs between its state check
// and the direct cancel — the window an instance can park in. The dehydration
// harness that can produce a parked instance lives in thresher_test, and the
// window it aims at is here; this is the bridge. Set it before anything cancels.
func SetCancelParkSeam(th *Thresher, f func()) { th.cancelParkSeam = f }

// LoopEnded reports whether the instance has finished or left memory.
func LoopEnded(h *InstanceHandle) bool { return loopEnded(h.current()) }

// HoldWakeLatch takes the wake latch of an instance, so that every other
// request for it waits. It returns what wakes the instance under that latch and
// what lets the others go on.
func HoldWakeLatch(th *Thresher, id string) (wake func() error, release func()) {
	if _, claimed := th.claimWake(id); !claimed {
		panic("the wake latch of " + id + " is taken")
	}

	return func() error {
			return th.rebuildAndContinue(id, nil, instance.WithResidentPin())
		}, func() {
			th.releaseWake(id)
		}
}

// RetryUnderLatch wakes an instance for a retry of its incident. The caller holds
// the wake latch.
func RetryUnderLatch(th *Thresher, id, incidentID string) error {
	resp := make(chan error, 1)

	return th.rebuildAndContinue(id, nil, instance.WithPendingIncidentOp(
		instance.IncidentRetry, incidentID, resp))
}

// TerminateReattachedChild ends a called instance as the caller does that was
// restored before it.
func TerminateReattachedChild(th *Thresher, id string) {
	(&lazyChild{thr: th, id: id}).Terminate()
}

// HeldSubscriptions counts the subscriptions that the engine holds for instances.
func HeldSubscriptions(th *Thresher) int {
	th.subMu.Lock()
	defer th.subMu.Unlock()

	return len(th.subs)
}

// HoldAgain holds every subscription of the engine once more, as a rebuilt instance does.
func HoldAgain(th *Thresher) error {
	th.subMu.Lock()
	held := maps.Clone(th.subs)
	th.subMu.Unlock()

	for k, h := range held {
		if err := th.HoldSubscription(
			k.instanceID, k.trackID, h.eDef, h.convKeys, h.kind, h.iteration); err != nil {
			return err
		}
	}

	return nil
}

// HeldWaits counts the deadlines and the subscriptions that the engine holds.
func HeldWaits(th *Thresher) int {
	th.timerSvc.mu.Lock()
	defer th.timerSvc.mu.Unlock()

	return len(th.timerSvc.holds) + HeldSubscriptions(th)
}
