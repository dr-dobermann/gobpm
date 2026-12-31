package thresher

import (
	"maps"
	"slices"

	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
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

// WakeAround wakes an instance and runs meanwhile when the instance is built, but not yet
// known to the engine.
func WakeAround(th *Thresher, id string, meanwhile func()) error {
	if _, claimed := th.claimWake(id); !claimed {
		panic("the wake latch of " + id + " is taken")
	}

	defer th.releaseWake(id)

	ctx, _ := th.engineContext()
	r := revival{id: id, purpose: claimToWake}
	tree := &callTree{thr: th, seen: map[string]struct{}{}}

	defer tree.releaseLatches()

	if err := tree.claim(ctx, id, r.purpose, nil); err != nil {
		return err
	}

	insts, err := tree.build(r)
	if err != nil {
		return err
	}

	meanwhile()

	return th.resume(ctx, r, tree.claims[0], insts[0])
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

// HoldAgain holds every subscription of the engine once more, as a rebuilt instance does. That
// may name a key twice: as one of the conversation and as one of the iteration.
func HoldAgain(th *Thresher) error {
	th.subMu.Lock()
	held := maps.Clone(th.subs)
	th.subMu.Unlock()

	for k, h := range held {
		if err := th.HoldSubscription(
			k.instanceID, k.trackID, h.eDef, slices.Repeat(h.convKeys, 2), h.kind, h.iteration); err != nil {
			return err
		}
	}

	return nil
}

// HoldFor holds the only subscription of the engine once more, for another key.
func HoldFor(th *Thresher, key string) error {
	h, _ := Holds(th)[0].(*subHolder)

	return th.HoldSubscription(
		h.instanceID, h.trackID, h.eDef, []string{key}, h.kind, h.iteration)
}

// HeldWaits counts the deadlines and the subscriptions that the engine holds.
func HeldWaits(th *Thresher) int {
	th.timerSvc.mu.Lock()
	defer th.timerSvc.mu.Unlock()

	return len(th.timerSvc.holds) + HeldSubscriptions(th)
}

// Rekey lets every hold wait for another key, as if its own had ended. It returns the
// definition that they wait for, and what gives the holds their keys back.
func Rekey(th *Thresher, key string) (id string, undo func()) {
	th.subMu.Lock()
	defer th.subMu.Unlock()

	keys := map[*subHolder][]string{}

	for k, h := range th.subs {
		keys[h] = h.convKeys
		h.convKeys = []string{key}
		id = k.eDefID
	}

	return id, func() {
		th.subMu.Lock()
		defer th.subMu.Unlock()

		for h, own := range keys {
			h.convKeys = own
		}
	}
}

// Deafen takes the holds out of the hub without telling them, as before the news of a lost
// wait reaches them.
func Deafen(th *Thresher) error {
	for _, h := range Holds(th) {
		sub, _ := h.(*subHolder)
		if err := th.eventHub.UnregisterEvent(sub, sub.eDef.ID()); err != nil {
			return err
		}
	}

	return nil
}

// TellLate brings the news that the wait of each hold was lost, which another wake has
// repaired since.
func TellLate(th *Thresher, id string, cause error) error {
	for _, h := range Holds(th) {
		sub, _ := h.(*subHolder)
		if err := th.wakeInstance(id, &instance.PendingTrigger{
			TrackID: sub.trackID, EDef: sub.eDef, Lost: cause}); err != nil {
			return err
		}
	}

	return nil
}

// Holds returns the holds of the engine as those who can lose their wait.
func Holds(th *Thresher) []LosesWait {
	th.subMu.Lock()
	defer th.subMu.Unlock()

	all := make([]LosesWait, 0, len(th.subs))
	for _, h := range th.subs {
		all = append(all, h)
	}

	return all
}

// LosesWait is what the hub tells of a lost wait.
type LosesWait interface {
	WaitLost(eDef flow.EventDefinition, cause error)
}

// HeldKeys returns the keys of each hold.
func HeldKeys(th *Thresher) [][]string {
	th.subMu.Lock()
	defer th.subMu.Unlock()

	all := make([][]string, 0, len(th.subs))
	for _, h := range th.subs {
		all = append(all, append([]string{}, h.convKeys...))
	}

	return all
}
