package exec

import (
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// WaitKind names WHAT a held wait belongs to. The set is closed by the BPMN
// object model — a trigger either belongs to the wait a token is parked on, or
// to a boundary event guarding the activity it sits in — so this is a named
// constant rather than a boolean flag: `WaitBoundary` says what it means at
// the call site, `true` does not, and no invalid combination can be expressed.
//
// It matters because the two wake DIFFERENTLY. A node wait's trigger fires
// through the parked node itself, so the wake carries it as a pending trigger
// and the woken track continues from there. A boundary's trigger belongs to
// the boundary, not to the guarded node: the wake NAMES the boundary, the
// guarded track waits again, and the fire
// is a fork at the boundary event with the guarded track as its parent
// — interrupting cancels that parent, non-interrupting leaves it running —
// which is precisely what the loop's fireBoundary produces.
type WaitKind uint8

const (
	// WaitNode is a wait the token is parked on. The zero value: an
	// unannotated hold behaves as it always did.
	WaitNode WaitKind = iota
	// WaitBoundary is a boundary event guarding the activity the token sits on
	// (ADR-007, §2.4).
	WaitBoundary
)

// WaitIteration names the iteration that waits at a catch with an iteration
// correlation (ADR-006, §2.9.3). It is data only: something that refers to the
// instance would keep a released one in memory.
type WaitIteration struct {
	// Key is the declared correlation key. The holder derives its value from an
	// arriving message.
	Key *bpmncommon.CorrelationKey
	// Value is the value of Key that the iteration waits for. It may be empty.
	Value string
	// Ordinals are those of the parallel iterations that the catch runs in, the
	// outermost first. Of several iterations with one Value, the one with the lowest
	// gets the message.
	Ordinals []int
}

// WaitHolders is the engine-level DURABLE holder registry a dehydratable wait
// registers with at ARM time (ADR-007, §2.4): the trigger source that outlives
// the instance's goroutines and wakes it on fire. It is implemented by the
// engine (the thresher) and consumed by the instance loop — a released
// instance never receives a trigger at its own (vanished) loop; the holder
// does, and it drives the wake.
//
// An Instance carries a nil WaitHolders for a library embedder without a
// thresher, or when checkpointing is off: every wait then stays resident (no
// wait releases without a holder that can wake it).
type WaitHolders interface {
	// HoldTimer registers a timer wait's ABSOLUTE deadline with the engine
	// timer service, keyed to (instanceID, trackID). At the deadline the
	// service wakes the instance, passing eDef as the trigger that fires the
	// woken timer node through. cycles carries a repeating timer's remaining
	// count. An error means the hold was NOT taken — the caller must keep the
	// wait resident (fall back to the in-hub waiter) rather than lose the timer.
	// kind says whether the deadline belongs to the parked node or to a
	// boundary guarding it, which decides how the wake delivers it (WaitKind).
	HoldTimer(
		instanceID, trackID string,
		eDef flow.EventDefinition,
		deadline time.Time,
		cycles int,
		kind WaitKind,
	) error

	// HoldSubscription registers a message/signal wait's hub subscription
	// against the ENGINE rather than the instance, keyed to
	// (instanceID, trackID): the subscription outlives the instance's
	// goroutines, so a trigger arriving at a released instance reaches the
	// holder and wakes it.
	//
	// convKeys are the instance's conversation key VALUES at arm time — what
	// the instance's own registration would have contributed, so the holder
	// subscribes to exactly the same conversation (ADR-016). A foreign
	// conversation is therefore filtered by the broker and never wakes the
	// instance; an empty slice subscribes wildcard, as an un-keyed wait does.
	//
	// iteration tells the iterations at one event apart: one message is for one of
	// them (ADR-006, §2.9.3). It is nil for an event without an iteration
	// correlation and for a signal.
	//
	// An error means the hold was NOT taken and the caller must keep the wait
	// resident (registering its own subscription) rather than lose the trigger. A
	// wait with an iteration fails instead: one message could go to two iterations
	// if a holder served one of them and the instance another.
	HoldSubscription(
		instanceID, trackID string,
		eDef flow.EventDefinition,
		convKeys []string,
		kind WaitKind,
		iteration *WaitIteration,
	) error

	// HoldTask registers a parked human task against the ENGINE, keyed to
	// (instanceID, trackID). Unlike a timer or a subscription there is nothing
	// to subscribe: the task already lives in the distributor's inbox
	// independent of the instance's residency (ADR-020). The hold only records
	// WHICH track the task belongs to, so a Take/Complete on it can wake a
	// released instance. An error means the hold was NOT taken and the caller
	// must keep the wait resident.
	HoldTask(instanceID, trackID, taskID string) error

	// EndWait withdraws the holds of the node that the track waits at (WaitNode): its
	// deadline, its subscriptions, or the whole set of an Event-Based Gateway. Called
	// when the wait is over and the track goes on. The boundaries of the activity
	// stay held: they guard it until it ends, and a repeating one waits again
	// (ADR-007, §2.4). Withdrawing unknown holds is a no-op.
	EndWait(instanceID, trackID string)

	// ReleaseWaits withdraws EVERY hold taken for a track, those of the boundaries
	// included. Called when the track leaves the activity and when the instance tears
	// down. Idempotent: withdrawing unknown holds is a no-op.
	ReleaseWaits(instanceID, trackID string)

	// MoveWaits gives the holds of one track to another: a retried activity goes
	// on under a new track, and its boundaries stay armed (ADR-036, §2.4). No
	// trigger is lost or doubled in between. Moving nothing is a no-op.
	MoveWaits(instanceID, fromTrackID, toTrackID string)
}
