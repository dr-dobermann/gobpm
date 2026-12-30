// Package eventproc provides event processing interfaces and implementations.
package eventproc

import (
	"context"
	"errors"
	"strconv"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	pubevent "github.com/dr-dobermann/gobpm/pkg/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// ErrRejected is returned by an EventProcessor that declines a fired event that
// isn't for it. The signal waiter takes it as a benign drop, not as a delivery
// failure.
var ErrRejected = errors.New("event rejected: not for this processor")

// ErrNotTaken is returned by an EventProcessor that hasn't taken the event and takes no
// other one for this wait: the instance belongs to another engine now, or the wait is
// over. The waiter of a message gives the message back to the broker then (ADR-033,
// §2.8).
var ErrNotTaken = errors.New("event not taken: the wait isn't this processor's any more")

// ErrWaiterOver is returned by an EventWaiter that takes no more processors, because it
// has ended. The EventHub builds another waiter then.
var ErrWaiterOver = errors.New("the event waiter has ended")

// EventProcessor and EventProducer are the public node-facing event contracts
// (ADR-012). They live in pkg/eventproc; the aliases here let the internal
// EventHub/EventWaiter and the internal consumers keep referring to them
// unqualified while the implementations stay in this package.
type (
	// EventProcessor handles a single fired event (pkg/eventproc.EventProcessor).
	EventProcessor = pubevent.EventProcessor
	// EventProducer registers processors and propagates events
	// (pkg/eventproc.EventProducer).
	EventProducer = pubevent.EventProducer
)

// EventHub represents a central event distribution hub.
// ============================================================================
// EventHub runs events processing engine and managing pack of EventWaiters.
type EventHub interface {
	EventProducer

	// Start performs synchronous initialization of the EventHub: stores the
	// context that the hub will run under, marks the hub as started, and
	// returns. Start MUST be called exactly once before Run; calling Start
	// twice returns an "already started" error.
	//
	// The synchronous nature of Start is load-bearing: it ensures that EventHub
	// state (started flag, ctx) is visible to any subsequent caller of
	// RegisterEvent / UnregisterEvent / PropagateEvent without requiring callers
	// to synchronize via timing hacks or atomic primitives. That is why Start is
	// split from Run.
	Start(context.Context) error

	// Run is the blocking event-processing loop. It MUST be called only
	// after Start. Run returns when its context is canceled.
	//
	// Typical usage is to call Start synchronously, then invoke Run from a
	// background goroutine:
	//
	//	if err := hub.Start(ctx); err != nil { return err }
	//	go func() { _ = hub.Run(ctx) }()
	Run(context.Context) error

	// RemoveWaiter removes the waiter registered for the given event
	// definition ID from the EventHub waiter's list. A timer isn't removed so: each of
	// its processors has a waiter (ADR-006, §2.9.2), which goes with the processor.
	//
	// The method takes the eventDefinition ID rather than the waiter
	// itself so callers (including a waiter calling cleanup on itself)
	// do not pass their own receiver across the interface boundary.
	// Passing a mutex-bearing receiver to a mock implementation whose
	// argument-matcher uses reflect.DeepEqual / fmt-via-reflect races
	// with concurrent calls that acquire that mutex — the race
	// detector flags the reflect read against the lock CAS.
	RemoveWaiter(eDefID string) error

	// WaiterFired is called by a waiter (from its own goroutine) to report it
	// has fired. The EventHub — the SOLE owner of waiter removal (ADR-006,
	// §2.5) — removes the waiter iff it has reached a terminal state, and keeps
	// a still-running one (a persistent message waiter, or a timer mid-cycle).
	// No waiter ever removes itself: it sets its own state and reports here.
	// Takes the IDs of the eventDefinition and of the waiter (not the waiter) for
	// the same reflect-race reason as RemoveWaiter. The waiter names itself, because
	// another one may serve the definition by now, and that one stays.
	WaiterFired(eDefID, waiterID string) error

	// RegisterPersistentEvent registers a persistent (never single-shot)
	// subscription for an event-triggered instance-starter (ADR-015, §2.2): the
	// waiter fires for every matching message and is retained until it is
	// unregistered (UnregisterEvent) or stopped, rather than being removed after
	// the first fire like the single-shot in-instance receiver RegisterEvent
	// builds. Only message and signal triggers are accepted.
	RegisterPersistentEvent(ep EventProcessor, eDef flow.EventDefinition) error

	// Shutdown stops every registered waiter and waits — bounded by ctx — for
	// their service goroutines to exit, removing each from the registry even if
	// its Stop returns an error, so no waiter goroutine outlives the hub
	// (ADR-006, §2.5). After Shutdown the hub rejects further registration.
	Shutdown(ctx context.Context) error
}

// EventWaiter represents an event waiter interface.
// ============================================================================
// EventWaiter gets on startup an eventDefinition and EventProcessor
// expected the event defined.
// Then it controls single event defined by eventDefinition and
// once event fired, send appropriata eventDefinition with actual data to
// the EventProcessor.
//
// Once eventDefinition is processed by all registered EventProcessors, the
// waiter unregister itself from eventHub and stop its working,
type EventWaiter interface {
	foundation.Identifyer

	// EventDefinition returns an event definition the eventWaiter is
	// waiting for.
	EventDefinition() flow.EventDefinition

	// AddEventProcessor adds single EventProcessor into waiter's list of
	// EventProcessors, waiting for the EventDefinition.
	// If the EventProcessor already exists in waiters queue, no errors returned.
	//
	// REGISTRY WORK ONLY, and only HALF of a join when the waiter is also a
	// KeyedWaiter: the processor's correlation keys reach the broker through
	// ApplyProcessorKeys, which the caller invokes with its own locks
	// RELEASED. Calling this alone against a keyed waiter registers a
	// processor whose keys the broker never learns — which is #320, the defect
	// the split exists to fix.
	//
	// The two are separate rather than one method because the second half is a
	// call into the host and the first is called under the EventHub's
	// engine-wide lock; merging them puts a host call back inside that lock.
	// EventHub.registerWaiter is the reference caller.
	AddEventProcessor(EventProcessor) error

	// RemoveEventProcessor removes the ep EventProcessor from waiter's event
	// processors list.
	RemoveEventProcessor(EventProcessor) error

	// EventProcessors returns the EventProcessor expecting the registered
	// EventDefinition.
	EventProcessors() []EventProcessor

	// Process processed single event given by EventHub through EventPropagate
	// call.
	Process(flow.EventDefinition) error

	// Service runs the waiting/handling routine of registered event defined.
	Service(ctx context.Context) error

	// Stop terminates waiting cycle of the waiter.
	Stop() error

	// State returns current state of the EventWaiter.
	State() EventWaiterState

	// Done returns a channel that is closed when the waiter's service goroutine
	// has exited (by Stop, ctx cancel, or a terminal fire). EventHub.Shutdown
	// waits on it to drain waiter goroutines without a leak (ADR-006, §2.5).
	Done() <-chan struct{}
}

// KeyedProcessor is an EventProcessor that answers to correlation keys.
//
// OPTIONAL, and deliberately not part of EventProcessor: a plain track answers
// to no key at all, while an instance carrying conversation or Multi-Instance
// iteration keys answers to several. Satisfied by *instance.Instance and by
// thresher's subscription holder; a waiter reads it through a type assertion
// and treats a processor that does not implement it as keyless.
//
// Declared rather than asserted anonymously so both implementors can be
// compile-checked against one contract and a third is written from it rather
// than by imitation.
type KeyedProcessor interface {
	EventProcessor

	// CorrelationKeys returns the keys this processor's messages are routed
	// by. An empty result is normal and means "route by message name alone".
	CorrelationKeys() []string
}

// KeyedWaiter is an EventWaiter whose broker delivery is filtered by
// correlation key, and whose key-set therefore keeps growing after the
// subscription exists.
//
// OPTIONAL, and deliberately not part of EventWaiter: only the message waiter
// holds a keyed broker subscription — signal and timer waiters hold none, and a
// mandatory method they would have to stub is worse than an optional one they
// simply do not implement.
//
// Both methods are FOREIGN — they reach the host's MessageBroker — and MUST be
// called with no EventHub lock held.
type KeyedWaiter interface {
	EventWaiter

	// AddKey extends the waiter's subscription with a single correlation key
	// learned after the waiter parked (lazy association, ADR-016, §2.4).
	AddKey(key string) error

	// ApplyProcessorKeys applies the correlation keys of a processor already
	// registered with the waiter. It is the second half of a join:
	// AddEventProcessor does the registry work under the hub lock, this does
	// the broker work after the lock is released. A processor that is not a
	// KeyedProcessor is a no-op.
	//
	// If the first new key is refused, the subscription is as it was and the waiter
	// goes on serving the others. If a later one is, the waiter has discarded its
	// subscription and is WSFailed: the port cannot un-apply a key, so a
	// partly-applied key-set can only be thrown away, never repaired (ADR-006,
	// §2.5). The caller tells the two apart by State. An error of RefreshKeys, done on the
	// way, is of the second kind; AddKey may return one too.
	ApplyProcessorKeys(ep EventProcessor) error

	// RefreshKeys compares the keys at the broker with those that the processors name
	// now. If one of them is named by nobody any more, the waiter subscribes anew with
	// the others, and a message that comes in between waits in the broker (ADR-006,
	// §2.4). If another change of the keys is under way, that one does it too, and
	// RefreshKeys doesn't wait: the call may come from inside that change, through a broker
	// that delivers at once. An error means that the broker has refused: the waiter is WSFailed, and its
	// processors have lost their waits.
	RefreshKeys() error
}

// WaitLoser is an EventProcessor that wants to know that its wait is lost: the broker has
// refused what the subscription needed after the processor had been registered (ADR-006,
// §2.5). It is called on a goroutine of its own, so it may block.
type WaitLoser interface {
	EventProcessor

	// WaitLost reports the definition that was waited for and the reason.
	WaitLost(eDef flow.EventDefinition, cause error)
}

// EventWaiterState represents the state of an event waiter.
type EventWaiterState int

const (
	// WSCreated represents a created event waiter state.
	WSCreated EventWaiterState = iota
	// WSReady represents a ready event waiter state.
	WSReady
	// WSRunned represents a running event waiter state.
	WSRunned
	// WSEnded represents an ended event waiter state.
	WSEnded
	// WSStopped represents a stopped event waiter state.
	WSStopped
	// WSFailed represents a failed event waiter state.
	WSFailed
)

// String implements Stringer interface for EventWaiterState.
// If there is an invalid value of the state it panics. No caller can cause
// that: the states are set by the engine's own waiters from the constants
// above, so a value out of range is a defect of the engine.
func (ws EventWaiterState) String() string {
	if ws < WSCreated || ws > WSFailed {
		errs.Panic("undefined EventWaiterState: " + strconv.Itoa(int(ws)))

		return ""
	}

	return []string{
		"Created",
		"Ready",
		"Runned",
		"Ended",
		"Stopped",
		"Failed",
	}[ws]
}
