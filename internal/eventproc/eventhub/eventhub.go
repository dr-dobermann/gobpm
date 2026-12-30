/*
Package eventhub provides an event hub implementation for BPMN processes.

This package is part of GoBPM - Business Process Management Engine for Go.
See LICENSE file for license information.

Author: dr-dobermann (rgabitov@gmail.com)
Repository: https://github.com/dr-dobermann/gobpm
*/
package eventhub

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub/waiters"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

const errorClass = "EVENT_HUB_ERRORS"

// hubState is the EventHub lifecycle, a single source of truth (one field can't
// hold the invalid started-and-stopped combination two booleans allowed).
type hubState uint8

const (
	// hubNotStarted is a freshly created hub, before Start.
	hubNotStarted hubState = iota
	// hubStarted is a started hub accepting registration and propagation.
	hubStarted
	// hubStopped is a shut-down hub: it drained its waiters and rejects further
	// registration (terminal).
	hubStopped
)

type (
	// EventHub processes all registration requests from EventProcessors
	// for specific eventDefinition.
	// It keeps one eventWaiter per eventDefinition; the processors that are
	// registered for the definition share it. A timer is the exception: each processor
	// has a waiter of its own, because the waiter is its schedule (ADR-006, §2.9.2).
	EventHub struct {
		ctx context.Context
		rt  renv.EngineRuntime
		// waiters holds the registered waiters by waiterKey.
		waiters map[string]eventproc.EventWaiter
		// timerKeys gives the key of a timer in waiters by the id of its waiter, which is
		// all that a waiter tells when it fires. Maintained under m alongside waiters.
		timerKeys map[string]string
		// signalIdx groups the registered signal waiters by signal name, so a thrown
		// signal reaches its catchers by an O(1) name lookup instead of scanning every
		// waiter (ADR-017, §2). One entry per waiter (per catch eDef.ID()), not per
		// processor; maintained under m alongside waiters at the register/remove sites.
		signalIdx map[string][]eventproc.EventWaiter
		// starting counts, by definition, the waiters that serve already and aren't
		// registered yet. started says that one of them has been.
		starting map[string]int
		started  *sync.Cond
		events   []flow.EventDefinition
		m        sync.RWMutex
		// state is read lock-free by Run/PropagateEvent and written by
		// Start/Shutdown, so it lives in an atomic to stay race-free across those
		// unsynchronized readers (registration/shutdown still serialize the map
		// under m; the atomic just removes the state data race).
		state atomic.Uint32
	}
)

// New creates a new EventHub. rt is the engine's resolved runtime, passed to
// every waiter the hub builds so timer/expression waiters reach Clock /
// ExpressionEngine (ADR-002, §4.3).
func New(rt renv.EngineRuntime) (*EventHub, error) {
	if rt == nil {
		return nil, errs.New(
			errs.M("empty engine runtime"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	eh := &EventHub{
		rt:        rt,
		waiters:   map[string]eventproc.EventWaiter{},
		timerKeys: map[string]string{},
		signalIdx: map[string][]eventproc.EventWaiter{},
		starting:  map[string]int{},
		events:    []flow.EventDefinition{},
	}
	eh.started = sync.NewCond(&eh.m)

	return eh, nil
}

// getState reads the lock-free hub lifecycle state.
func (eh *EventHub) getState() hubState {
	// hubState is a 0..2 enum stored in the atomic; the narrowing never
	// overflows.
	//nolint:gosec // bounded enum, no overflow
	return hubState(eh.state.Load())
}

// setState writes the lock-free hub lifecycle state.
func (eh *EventHub) setState(s hubState) {
	eh.state.Store(uint32(s))
}

// reportEventFlow announces an event-definition's flow through the hub (EventFlow,
// ADR-013, §2.6): registration, delivery, fire, drop, or unregistration. The
// event_definition_id (for a signal broadcast, the signal name) and the waiter id,
// where the caller has it, travel in details; the hub's failure logs stay Logger()
// diagnostics.
func (eh *EventHub) reportEventFlow(
	phase observability.Phase,
	details map[string]string,
) {
	eh.rt.Reporter().Report(observability.Fact{
		Kind:    observability.KindEventFlow,
		Phase:   phase,
		Details: details,
	})
}

// Start performs synchronous initialization of the EventHub: records the
// context that subsequent Run / RegisterEvent / UnregisterEvent /
// PropagateEvent calls will observe, and flips the started flag.
//
// Start MUST be called exactly once before Run. Returning from Start
// establishes a happens-before edge — any caller that observes the successful
// return is guaranteed to see the hub in the started state and the stored
// ctx, without needing additional synchronization. This is the motivation for
// splitting Start from Run.
func (eh *EventHub) Start(ctx context.Context) error {
	if eh.getState() != hubNotStarted {
		return errs.New(
			errs.M("eventHub is already started or stopped"),
			errs.C(errorClass, errs.InvalidState))
	}

	// the context first: whoever sees the hub started uses it
	eh.ctx = ctx
	eh.setState(hubStarted)

	eh.rt.Reporter().Report(observability.Fact{
		Kind:  observability.KindHubState,
		Phase: observability.PhaseStarted,
	})

	return nil
}

// Run is the blocking event-processing loop. It MUST be invoked after
// Start has returned successfully; calling Run on a non-started hub
// returns an error.
//
// Run blocks until its context is canceled and then returns ctx.Err().
func (eh *EventHub) Run(ctx context.Context) error {
	if eh.getState() != hubStarted {
		return errs.New(
			errs.M("eventHub isn't started"),
			errs.C(errorClass, errs.InvalidState))
	}

	<-ctx.Done()

	return ctx.Err()
}

// --------------------------- eventproc.EventProducer ------------------------

// RegisterEvent registers the EventDefinitions from the single EventProcessor.
func (eh *EventHub) RegisterEvent(
	ep eventproc.EventProcessor,
	eDef flow.EventDefinition,
) error {
	if eh.getState() != hubStarted {
		return errs.New(
			errs.M("eventHub isn't started"),
			errs.C(errorClass, errs.InvalidState))
	}

	if err := checkProcessor(ep, "RegisterEvent"); err != nil {
		return err
	}

	if eDef == nil {
		return errs.New(
			errs.M("EventHub.RegisterEvent: a nil EventDefinition isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	return eh.registerWaiter(ep, eDef, waiters.CreateWaiter)
}

// RegisterPersistentEvent registers a persistent instance-starter subscription
// (ADR-015, §2.2): the waiter built by waiters.CreatePersistentWaiter fires for
// every matching message and is retained until UnregisterEvent/Stop, unlike the
// single-shot in-instance receiver RegisterEvent builds. Only message and
// signal triggers are accepted (CreatePersistentWaiter enforces it).
func (eh *EventHub) RegisterPersistentEvent(
	ep eventproc.EventProcessor,
	eDef flow.EventDefinition,
) error {
	if eh.getState() != hubStarted {
		return errs.New(
			errs.M("eventHub isn't started"),
			errs.C(errorClass, errs.InvalidState))
	}

	if err := checkProcessor(ep, "RegisterPersistentEvent"); err != nil {
		return err
	}

	if eDef == nil {
		return errs.New(
			errs.M("EventHub.RegisterPersistentEvent: a nil EventDefinition "+
				"isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	return eh.registerWaiter(ep, eDef, waiters.CreatePersistentWaiter)
}

// checkProcessor validates the processor a registration offers, at the one
// boundary a host reaches: EventProcessor is a PUBLIC contract (pkg/eventproc),
// so anything can implement it.
//
// A processor is known by its ID: a second registration under one ID is the same
// subscriber. Beyond the nil check the processor's dynamic type has to be COMPARABLE,
// because Go panics when two interface values of one uncomparable type are compared, and
// code that holds a processor may do that. A host that implements EventProcessor on a
// struct with a slice or map field is refused here, where the error can name the type
// and say what to do instead.
func checkProcessor(ep eventproc.EventProcessor, method string) error {
	if ep == nil {
		return errs.New(
			errs.M("empty event processor isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if t := reflect.TypeOf(ep); !t.Comparable() {
		return errs.New(
			errs.M("EventHub.%s: an EventProcessor of the uncomparable type "+
				"%s isn't allowed — two of them can't be "+
				"compared; register a pointer to it instead", method, t),
			errs.C(errorClass, errs.InvalidParameter))
	}

	return nil
}

// waiterBuilder builds the waiter a registration installs — either the
// single-shot waiters.CreateWaiter or the persistent
// waiters.CreatePersistentWaiter. Extracting it lets RegisterEvent and
// RegisterPersistentEvent share registerWaiter below.
type waiterBuilder func(
	eventproc.EventHub,
	eventproc.EventProcessor,
	flow.EventDefinition,
	renv.EngineRuntime,
) (eventproc.EventWaiter, error)

// registerWaiter is the shared lookup→build→start→insert path for both
// RegisterEvent and RegisterPersistentEvent.
//
// The lookup and the insert are two critical sections, because the waiter is built
// and started between them, unlocked. Two concurrent registrations of the same
// eDef.ID() may therefore both build one; publishWaiter installs the first, and
// the other registration joins it and stops its own, so that no waiter and no
// serving goroutine is orphaned.
//
// What may run under eh.m is decided by ONE property: whether the call is
// FOREIGN — whether it can reach the host (a broker, a processor, a logger the
// host supplied). Foreign work does not run under the engine's one lock, no
// matter how briefly it usually takes, because "usually" is a property of the
// host's network and not of this engine.
//
// Re-entrancy is a WEAKER test and answering it is not enough. AddEventProcessor
// never re-enters eh.m, but a call that never re-enters the lock can still reach
// the host's broker, and holding eh.m across that would stall every
// registration, lookup and unregistration in the engine behind one host call.
// So: before adding a call inside this lock, ask what it can reach, not what it
// can re-enter.
//
// Under the lock: the registry map, the signal index, AddEventProcessor.
// Outside it: build, Service, Stop, ApplyProcessorKeys.
func (eh *EventHub) registerWaiter(
	ep eventproc.EventProcessor,
	eDef flow.EventDefinition,
	build waiterBuilder,
) error {
	// FAST PATH — an existing waiter just gains a processor. The registry half
	// runs under the lock; the joining processor's correlation keys reach the
	// broker after it is released.
	key := waiterKey(eDef, ep)

	joined, was, w, err := eh.joinExistingWaiter(key, ep, eDef)
	if err != nil {
		return err
	}

	if joined {
		if aerr := eh.applyProcessorKeys(w, ep, was); aerr != nil {
			return aerr
		}

		eh.reportEventFlow(observability.PhaseRegistered, map[string]string{
			observability.AttrEventDefinitionID: eDef.ID(),
			observability.AttrWaiterID:          w.ID(),
		})

		return nil
	}

	defer eh.endStart(eDef.ID())

	// SLOW PATH — building and starting a waiter is FOREIGN work: a message
	// waiter's Service subscribes to the host's broker, which may be remote and
	// may block. Holding the hub's one lock across it would stall every
	// registration, unregistration and lookup in the engine behind one host
	// call. So it happens here, unlocked.
	w, err = build(eh, ep, eDef, eh.rt)
	if err != nil {
		return errs.New(
			errs.M("eventWaiter building failed"),
			errs.C(errorClass, errs.BulidingFailed),
			errs.D(observability.AttrEventProcessorID, ep.ID()),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()),
			errs.E(err))
	}

	// Start BEFORE inserting: a failed start never leaves a dead, non-serving
	// waiter in the map (no cleanup branch needed).
	if err = w.Service(eh.ctx); err != nil {
		return errs.New(
			errs.M("failed to start waiter service"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrWaiterID, w.ID()),
			errs.E(err))
	}

	served, err := eh.publishWaiter(key, ep, eDef, w)
	if err != nil {
		return err
	}

	// The keys may have changed since they were read, and nobody could find the waiter to
	// say so: a wait has ended, or the conversation has learned a key.
	if err := eh.applyProcessorKeys(served, ep, false); err != nil {
		return err
	}

	eh.refreshKeys(served)

	return nil
}

// endStart ends what joinExistingWaiter has begun by not finding a waiter: the new one is
// registered, or there is none.
func (eh *EventHub) endStart(eDefID string) {
	eh.m.Lock()
	defer eh.m.Unlock()

	eh.starting[eDefID]--
	if eh.starting[eDefID] == 0 {
		delete(eh.starting, eDefID)
	}

	eh.started.Broadcast()
}

// applyProcessorKeys is the foreign half of a join: it hands the joining
// processor's correlation keys to the waiter's broker subscription, with eh.m
// RELEASED. A waiter with no keyed subscription (signal, timer) does not
// implement KeyedWaiter and is a no-op.
//
// It runs AFTER the registration, and that order is deliberate. The window it
// leaves — processor listed, key not yet subscribed — drops nothing: the broker
// routes no envelope for a key it has not been given, and an unmatched envelope
// waits in its inbox until a subscription wants it (ADR-006, §2.4). It also
// means a concurrent UnregisterEvent SEES the processor, so it cannot tear the
// waiter down while this registration is still attaching to it. Applying keys
// before registering would let it do so and strand the registration.
//
// A failure undoes the registration: the caller reports a failed registration,
// and a processor listed against a waiter nobody registered it with would
// receive events the caller believes it is not subscribed to. was says that ep has been
// registered before, for another wait of it: that registration stays.
func (eh *EventHub) applyProcessorKeys(
	w eventproc.EventWaiter, ep eventproc.EventProcessor, was bool,
) error {
	kw, ok := w.(eventproc.KeyedWaiter)
	if !ok {
		return nil
	}

	err := kw.ApplyProcessorKeys(ep)
	if err == nil {
		return nil
	}

	eh.undoFailedJoin(w, ep, was, err)

	return errs.New(
		errs.M("couldn't apply the correlation keys of a joining processor"),
		errs.C(errorClass, errs.OperationFailed),
		errs.D(observability.AttrWaiterID, w.ID()),
		errs.D(observability.AttrEventProcessorID, ep.ID()),
		errs.E(err))
}

// undoFailedJoin unregisters ep, and buries the waiter only if the failed key
// actually killed it.
//
// Both outcomes are real. A key refused after an earlier one landed leaves a
// key-set the port cannot repair — there is no RemoveKey — so the waiter sheds
// the whole subscription and is DEAD (ADR-006, §2.5). Left mapped it would be
// joined by every later registration for the same definition and deliver to none
// of them, which strands those registrations; the processors already parked on
// it hear that their waits are lost.
//
// But a key refused as the FIRST of the join's set changes nothing: the
// subscription is exactly as it was, the waiter keeps serving everyone parked
// on it, and only this join is turned away. Unmapping it there would tear down
// a healthy waiter — and every other processor's subscription with it — to
// punish a registration that failed harmlessly.
//
// So the waiter's own state decides, not the fact that an error came back. A living one is
// left as by any other processor: ep may be the last one, if the others have gone meanwhile.
func (eh *EventHub) undoFailedJoin(
	w eventproc.EventWaiter, ep eventproc.EventProcessor, was bool, cause error,
) {
	var rerr error

	switch failed := w.State() == eventproc.WSFailed; {
	case !was && failed:
		rerr = w.RemoveEventProcessor(ep)

	case !was:
		rerr = eh.UnregisterEvent(ep, w.EventDefinition().ID())
	}

	if rerr != nil {
		eh.rt.Logger().Debug("couldn't unregister a processor whose keys failed",
			observability.AttrWaiterID, w.ID(),
			observability.AttrEventProcessorID, ep.ID(),
			observability.AttrError, rerr.Error())
	}

	if w.State() == eventproc.WSFailed {
		eh.buryFailed(w, cause)
	}
}

// refreshKeys lets the waiter give up the correlation keys that nobody names any more. It
// calls the broker, so the caller holds no lock of the hub.
func (eh *EventHub) refreshKeys(w eventproc.EventWaiter) {
	kw, ok := w.(eventproc.KeyedWaiter)
	if !ok {
		return
	}

	if err := kw.RefreshKeys(); err != nil {
		eh.buryFailed(w, err)
	}
}

// buryFailed takes a failed waiter out of the registry and tells its processors that their
// waits are lost (ADR-006, §2.5). They hear it on another goroutine: the hub may have been
// called by the loop of an instance, which has to take the news itself.
func (eh *EventHub) buryFailed(w eventproc.EventWaiter, cause error) {
	eDefID := w.EventDefinition().ID()

	eh.m.Lock()

	// Only if it is still THIS waiter under that id: a concurrent
	// registration may already have replaced it, and unmapping the
	// replacement would strand a live one to bury a dead one.
	if mapped, ok := eh.waiters[eDefID]; ok && mapped == w {
		eh.dropWaiterLocked(eDefID, w)
	}

	eh.m.Unlock()

	// whoever takes a processor out tells it, so nobody hears it twice: by then the second
	// message could hit a new wait
	orphaned := slices.DeleteFunc(w.EventProcessors(),
		func(ep eventproc.EventProcessor) bool { return w.RemoveEventProcessor(ep) != nil })

	eh.rt.Logger().Error("the broker has failed a message waiter",
		observability.AttrWaiterID, w.ID(),
		observability.AttrEventDefinitionID, eDefID,
		observability.AttrError, cause.Error(),
		"orphaned_processors", len(orphaned))

	for _, ep := range orphaned {
		if l, ok := ep.(eventproc.WaitLoser); ok {
			go l.WaitLost(w.EventDefinition(), cause)
		}
	}
}

// Listens reports whether the processor epID is registered for the message or signal eDefID.
func (eh *EventHub) Listens(eDefID, epID string) bool {
	eh.m.RLock()
	defer eh.m.RUnlock()

	w, ok := eh.waiters[eDefID]

	return ok && hasProcessor(w, epID)
}

// hasProcessor reports whether w serves the processor epID.
func hasProcessor(w eventproc.EventWaiter, epID string) bool {
	return slices.ContainsFunc(w.EventProcessors(),
		func(p eventproc.EventProcessor) bool { return p.ID() == epID })
}

// joinExistingWaiter adds ep to the waiter already serving eDef under key, if there is
// one. was says that the waiter has served ep before. Registry work only, so it runs under
// eh.m.
func (eh *EventHub) joinExistingWaiter(
	key string, ep eventproc.EventProcessor, eDef flow.EventDefinition,
) (joined, was bool, w eventproc.EventWaiter, err error) {
	eh.m.Lock()
	defer eh.m.Unlock()

	if eh.getState() == hubStopped {
		return false, false, nil, errs.New(
			errs.M("event hub is shut down; registration rejected"),
			errs.C(errorClass, errs.InvalidState),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()))
	}

	w, ok := eh.waiters[key]
	if !ok {
		eh.starting[eDef.ID()]++

		return false, false, nil, nil
	}

	was = hasProcessor(w, ep.ID())

	err = w.AddEventProcessor(ep)
	if errors.Is(err, eventproc.ErrWaiterOver) {
		// it has ended and is about to say so
		eh.dropWaiterLocked(key, w)
		eh.starting[eDef.ID()]++

		return false, false, nil, nil
	}

	if err != nil {
		return false, false, nil, errs.New(
			errs.M("couldn't add event processor to waiter"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrWaiterID, w.ID()),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()),
			errs.D(observability.AttrEventDefinitionType, string(eDef.Type())),
			errs.D(observability.AttrEventProcessorID, ep.ID()))
	}

	return true, was, w, nil
}

// publishWaiter installs a started waiter, or — if another registration won the
// race while this one was building outside the lock — joins that winner and
// stops the loser. Stopping happens AFTER the lock is released: a message
// waiter's Stop unsubscribes from the host broker, which is the same foreign
// call the build path must not hold the lock across. It returns the waiter that serves ep.
func (eh *EventHub) publishWaiter(
	key string, ep eventproc.EventProcessor, eDef flow.EventDefinition, w eventproc.EventWaiter,
) (eventproc.EventWaiter, error) {
	eh.m.Lock()

	stopped := eh.getState() == hubStopped
	winner, lost := eh.waiters[key]

	var (
		addErr error
		was    bool
	)

	if lost && !stopped {
		was = hasProcessor(winner, ep.ID())
		addErr = winner.AddEventProcessor(ep)
	}

	// the winner has ended already, so this one takes its place
	if errors.Is(addErr, eventproc.ErrWaiterOver) {
		eh.dropWaiterLocked(key, winner)

		lost, addErr = false, nil
	}

	if !stopped && !lost {
		eh.putWaiterLocked(key, w)
	}

	eh.m.Unlock()

	if stopped || lost {
		eh.stopUnusedWaiter(w)
	}

	switch {
	case stopped:
		return nil, errs.New(
			errs.M("event hub is shut down; registration rejected"),
			errs.C(errorClass, errs.InvalidState),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()))

	case addErr != nil:
		return nil, errs.New(
			errs.M("couldn't add event processor to waiter"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()),
			errs.D(observability.AttrEventProcessorID, ep.ID()),
			errs.E(addErr))
	}

	// The losing path joined the winner above, under the lock. Its foreign half
	// belongs here, for the same reason as the fast path's.
	if lost {
		if err := eh.applyProcessorKeys(winner, ep, was); err != nil {
			return nil, err
		}
	}

	// Name the waiter the processor actually landed on. On the losing path
	// that is the WINNER: w was stopped and discarded a few lines up, so
	// reporting it points an operator at a waiter that no longer exists.
	served := w
	if lost {
		served = winner
	}

	eh.reportEventFlow(observability.PhaseRegistered, map[string]string{
		observability.AttrEventDefinitionID: eDef.ID(),
		observability.AttrWaiterID:          served.ID(),
	})

	return served, nil
}

// stopUnusedWaiter tears down a waiter this registration built but did not
// install. A failure is a Debug fact: nothing references it, so there is
// nothing a caller could do.
func (eh *EventHub) stopUnusedWaiter(w eventproc.EventWaiter) {
	if err := w.Stop(); err != nil {
		eh.rt.Logger().Debug("stopping an uninstalled waiter",
			observability.AttrWaiterID, w.ID(),
			observability.AttrError, err.Error())
	}
}

// Shutdown stops every registered waiter and waits — bounded by ctx — for their
// service goroutines to exit, so none outlives the hub (ADR-006, §2.5). It marks
// the hub stopped (further registration is rejected) and removes every waiter
// from the registry even if its Stop returns an error, so a failed Stop never
// leaks the registry entry. Idempotent.
func (eh *EventHub) Shutdown(ctx context.Context) error {
	eh.m.Lock()
	if eh.getState() == hubStopped {
		eh.m.Unlock()

		return nil
	}

	eh.setState(hubStopped)

	ws := make([]eventproc.EventWaiter, 0, len(eh.waiters))
	for _, w := range eh.waiters {
		ws = append(ws, w)
	}
	// Remove all up front: the registry is clean regardless of any Stop error.
	eh.waiters = map[string]eventproc.EventWaiter{}
	eh.timerKeys = map[string]string{}
	eh.signalIdx = map[string][]eventproc.EventWaiter{}
	eh.m.Unlock()

	// Report AFTER the unlock: Reporter() is the engine's producer, which fans
	// the fact out to HOST observers and through the host's log redactor. Under
	// the hub lock it would be the shape the registration path avoids — an
	// embedder's code deciding how long the hub stays locked.
	eh.rt.Reporter().Report(observability.Fact{
		Kind:  observability.KindHubState,
		Phase: observability.PhaseStopped,
	})

	// Stop each waiter (logging — never aborting on — a failed Stop) and wait for
	// its service goroutine to exit via its Done channel, off the lock.
	var wg sync.WaitGroup

	for _, w := range ws {
		if err := w.Stop(); err != nil {
			eh.rt.Logger().Warn("event waiter Stop failed during shutdown",
				observability.AttrWaiterID, w.ID(), observability.AttrError, err.Error())
		}

		done := w.Done()
		if done == nil {
			continue // never serviced — no goroutine to drain
		}

		wg.Add(1)

		go func(d <-chan struct{}) {
			defer wg.Done()
			<-d
		}(done)
	}

	drained := make(chan struct{})

	go func() {
		wg.Wait()
		close(drained)
	}()

	select {
	case <-drained:
		return nil

	case <-ctx.Done():
		return errs.New(
			errs.M("event hub shutdown timed out before all waiters drained"),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(ctx.Err()))
	}
}

// UnregisterEvent removes the registered eventDefintions for single
// EventProcessor.
func (eh *EventHub) UnregisterEvent(
	ep eventproc.EventProcessor,
	eDefID string,
) error {
	if eh.getState() != hubStarted {
		return errs.New(
			errs.M("eventHub isn't started"),
			errs.C(errorClass, errs.InvalidState))
	}

	if ep == nil {
		return errs.New(
			errs.M("empty event processor isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// The emptiness check and the removal must be ONE critical section. Reading
	// under RLock, releasing, then check-and-removing would let a concurrent
	// registerWaiter find this waiter still mapped and attach a processor to it
	// — after which this call would stop and unmap it, and that registration's
	// events would never arrive, with no error anywhere.
	own := timerKey(eDefID, ep.ID())

	eh.m.Lock()

	key, w, ok := eh.waiterOfLocked(eDefID, own)
	if !ok {
		eh.m.Unlock()

		// ObjectNotFound (not InvalidParameter): a missing waiter is an "already
		// gone" condition the instance treats as idempotent — on the fired-timer
		// path the hub may have removed the waiter before the track unregisters.
		return errs.New(
			errs.M("couldn't find waiter for the event definition"),
			errs.C(errorClass, errs.ObjectNotFound),
			errs.D(observability.AttrEventDefinitionID, eDefID))
	}

	if err := w.RemoveEventProcessor(ep); err != nil {
		eh.m.Unlock()

		return errs.New(
			errs.M("couldn't remove event processor from waiter"),
			errs.C(errorClass, errs.ObjectNotFound),
			errs.D(observability.AttrWaiterID, w.ID()),
			errs.D(observability.AttrEventProcessorID, ep.ID()),
			errs.D(observability.AttrEventDefinitionID, eDefID),
			errs.E(err))
	}

	last := len(w.EventProcessors()) == 0
	if last {
		// Remove it here, under the same lock that observed it empty.
		eh.dropWaiterLocked(key, w)
	}

	eh.m.Unlock()

	if !last {
		// the others go on, without the keys that only ep has named
		eh.refreshKeys(w)

		return nil
	}

	// Stop OUTSIDE the lock: a message waiter's Stop unsubscribes from the host
	// broker, which must never run under the hub lock.
	if w.State() == eventproc.WSRunned {
		// A waiter may fire and end between the two: it refuses the stop, and
		// there is nothing left to stop.
		if err := w.Stop(); err != nil && !hasEnded(w) {
			// A waiter that will not stop is still serving its subscription,
			// so leaving it unmapped strands it: the next registration for
			// this definition builds a SECOND waiter and subscribes again.
			// Put it back — only if the key is still free, since a
			// registration may have installed its own by now — which makes
			// the failed unregistration atomic: nothing happened.
			eh.remapUnstopped(key, w)

			return errs.New(
				errs.M("waiter stop failed"),
				errs.C(errorClass, errs.OperationFailed),
				errs.D(observability.AttrWaiterID, w.ID()),
				errs.D(observability.AttrEventDefinitionID, w.EventDefinition().ID()),
				errs.D(observability.AttrEventDefinitionType, string(w.EventDefinition().Type())))
		}
	}

	eh.reportEventFlow(observability.PhaseUnregistered, map[string]string{
		observability.AttrEventDefinitionID: eDefID,
		observability.AttrWaiterID:          w.ID(),
	})

	return nil
}

// PropagateEvent sends a fired throw event's eventDefinition
// up to chain of EventProducers.
//
// Since the eventHub is the last event producer in the chain
// it puts the event into event queue for further processing by
// the appropriate waiter.
func (eh *EventHub) PropagateEvent(
	_ context.Context,
	eDef flow.EventDefinition,
) error {
	if eh.getState() != hubStarted {
		return errs.New(
			errs.M("eventHub isn't started"),
			errs.C(errorClass, errs.InvalidState))
	}

	if eDef == nil {
		return errs.New(
			errs.M("EventHub.PropagateEvent: a nil EventDefinition isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// A signal is a broadcast publication matched by NAME, not by the throw's
	// eDef.ID() (throw and catch are distinct nodes — ADR-006, §2.1): fan out to
	// every catcher of the same signal name.
	if eDef.Type() == flow.TriggerSignal {
		return eh.broadcastSignal(eDef)
	}

	eh.m.RLock()
	w, ok := eh.waiters[eDef.ID()]
	eh.m.RUnlock()

	if !ok {
		// ADR-006, §2.4: propagating to no registered waiter is a logged no-op, not
		// an error. A signal thrown with no live catcher is simply not caught; the
		// hub is a live dispatcher, not a store, so there is nothing to buffer and
		// nothing to fail.
		eh.reportEventFlow(observability.PhaseDropped, map[string]string{
			observability.AttrEventDefinitionID: eDef.ID(),
		})

		return nil
	}

	if err := w.Process(eDef); err != nil {
		return errs.New(
			errs.M("event definition processing failed"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrWaiterID, w.ID()),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()),
			errs.D(observability.AttrEventDefinitionType, string(eDef.Type())),
			errs.E(err))
	}

	// A message routed to its waiter is observed downstream as the receiving
	// instance's Correlation fact (match/mismatch) — not as a hub EventFlow, so
	// one delivery is not double-recorded. EventFlow/Delivered is reserved for a
	// signal broadcast (below), which has no single instance to correlate.

	if len(w.EventProcessors()) == 0 {
		return eh.RemoveWaiter(eDef.ID())
	}

	return nil
}

// broadcastSignal delivers a thrown signal to every registered catcher of the
// same signal name — the BPMN broadcast publication strategy (ADR-006, §2.1). It
// matches by name (not eDef.ID(): throw and catch are distinct nodes) via the
// O(1) signal-name index (ADR-017, §2) instead of scanning the waiter registry.
// No catcher in reach is a logged no-op, not an error (ADR-006, §2.4). Each
// catching track self-unregisters as it resumes (track.deliver), so the hub
// removes the emptied waiters (and their index entries); an instance-starter
// stays subscribed.
func (eh *EventHub) broadcastSignal(eDef flow.EventDefinition) error {
	name, ok := signalName(eDef)
	if !ok {
		return errs.New(
			errs.M("not a signal event definition"),
			errs.C(errorClass, errs.TypeCastingError),
			errs.D(observability.AttrEventDefinitionID, eDef.ID()))
	}

	eh.m.RLock()
	targets := append([]eventproc.EventWaiter(nil), eh.signalIdx[name]...)
	eh.m.RUnlock()

	if len(targets) == 0 {
		eh.reportEventFlow(observability.PhaseDropped, map[string]string{
			observability.AttrSignal: name,
		})

		return nil
	}

	eh.reportEventFlow(observability.PhaseDelivered, map[string]string{
		observability.AttrSignal: name,
	})

	// Fan out off the lock: each delivery resumes a catcher's track, which
	// self-unregisters (track.deliver) — that removal needs eh.m. Process
	// is best-effort and logs per catcher, so it returns nil today; the
	// defensive branch keeps a would-be future error visible instead of silent,
	// without stopping the broadcast (it must reach every catcher). ADR-022,
	// §2.3, item 2.
	for _, w := range targets {
		if err := w.Process(eDef); err != nil {
			eh.rt.Logger().Debug("signal waiter delivery returned an error",
				observability.AttrSignal, name, observability.AttrWaiterID, w.ID(), observability.AttrError, err.Error())
		}
	}

	return nil
}

// hasEnded reports whether a waiter has come to its end by itself.
func hasEnded(w eventproc.EventWaiter) bool {
	st := w.State()

	return st == eventproc.WSEnded || st == eventproc.WSFailed
}

// signalName returns the signal name of a SignalEventDefinition, or ("", false)
// for any other event definition.
func signalName(eDef flow.EventDefinition) (string, bool) {
	sig, ok := eDef.(*events.SignalEventDefinition)
	if !ok || sig.Signal() == nil {
		return "", false
	}

	return sig.Signal().Name(), true
}

// RemoveWaiter removes the waiter registered for eDefID from the
// EventHub waiter's list. A timer has no such waiter: it is removed with its processor
// or by its last firing.
func (eh *EventHub) RemoveWaiter(eDefID string) error {
	eDefID = strings.TrimSpace(eDefID)
	if eDefID == "" {
		return errs.New(
			errs.M("event definition id is empty"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	eh.m.Lock()
	defer eh.m.Unlock()

	w, ok := eh.waiters[eDefID]
	if !ok {
		return errs.New(
			errs.M("waiter isn't found"),
			errs.C(errorClass, errs.ObjectNotFound),
			errs.D(observability.AttrEventDefinitionID, eDefID))
	}

	eh.dropWaiterLocked(eDefID, w)

	return nil
}

// waiterKey is the key of the waiter that serves ep for eDef: the id of the definition,
// and for a timer also the processor, which has a schedule of its own (ADR-006, §2.9.2).
func waiterKey(eDef flow.EventDefinition, ep eventproc.EventProcessor) string {
	if eDef.Type() == flow.TriggerTimer {
		return timerKey(eDef.ID(), ep.ID())
	}

	return eDef.ID()
}

// timerKey is the key of the timer eDefID of one processor.
func timerKey(eDefID, epID string) string {
	return eDefID + "\x1f" + epID
}

// waiterOfLocked finds the waiter that serves a processor for eDefID, and its key: the
// shared one, or the timer under the key own. Caller holds eh.m.
func (eh *EventHub) waiterOfLocked(
	eDefID, own string,
) (string, eventproc.EventWaiter, bool) {
	if w, ok := eh.waiters[eDefID]; ok {
		return eDefID, w, true
	}

	w, ok := eh.waiters[own]

	return own, w, ok
}

// firedWaiterLocked finds the waiter waiterID of eDefID, and its key. For a definition
// that isn't a timer it is the waiter that serves it now. Caller holds eh.m.
func (eh *EventHub) firedWaiterLocked(
	eDefID, waiterID string,
) (string, eventproc.EventWaiter, bool) {
	key, ok := eh.timerKeys[waiterID]
	if !ok {
		key = eDefID
	}

	w, ok := eh.waiters[key]

	return key, w, ok
}

// putWaiterLocked installs a waiter under key, and in the index that finds it. Caller
// holds eh.m.
func (eh *EventHub) putWaiterLocked(key string, w eventproc.EventWaiter) {
	eh.waiters[key] = w

	eDef := w.EventDefinition()

	if name, ok := signalName(eDef); ok {
		eh.signalIdx[name] = append(eh.signalIdx[name], w)
	}

	if key != eDef.ID() {
		eh.timerKeys[w.ID()] = key
	}
}

// dropWaiterLocked takes a waiter the caller has ALREADY found under eh.m out
// of the registry and its indexes. It cannot fail, which is the point:
// UnregisterEvent's emptiness check and this removal must happen under ONE
// acquisition, or a concurrent registration slips between them and attaches a
// processor to a waiter this call is about to stop and unmap. Caller holds
// eh.m.
func (eh *EventHub) dropWaiterLocked(key string, w eventproc.EventWaiter) {
	eh.removeWaiterFromIndex(w)
	delete(eh.timerKeys, w.ID())
	delete(eh.waiters, key)
}

// remapUnstopped puts back a waiter whose Stop failed, so a failed
// unregistration leaves the registry as it found it rather than stranding a
// live subscription outside the map. It restores nothing if the key is taken:
// a registration that installed its own waiter in the meantime owns the
// definition now, and overwriting it would strand THAT one instead.
func (eh *EventHub) remapUnstopped(key string, w eventproc.EventWaiter) {
	eh.m.Lock()
	defer eh.m.Unlock()

	if _, taken := eh.waiters[key]; taken {
		return
	}

	eh.putWaiterLocked(key, w)
}

// removeWaiterFromIndex drops a signal waiter from signalIdx in step with its removal
// from the registry; a non-signal waiter is a no-op. Called under eh.m by every path
// that deletes from eh.waiters, so the name index never outlives the registry.
func (eh *EventHub) removeWaiterFromIndex(w eventproc.EventWaiter) {
	if name, ok := signalName(w.EventDefinition()); ok {
		eh.signalIdxRemove(name, w)
	}
}

// signalIdxRemove drops waiter w from signalIdx[name], removing the name key entirely when
// its last waiter goes so no empty slice lingers. Called under eh.m.
func (eh *EventHub) signalIdxRemove(name string, w eventproc.EventWaiter) {
	ws := eh.signalIdx[name]

	for i, x := range ws {
		if x == w {
			ws = append(ws[:i], ws[i+1:]...)

			break
		}
	}

	if len(ws) == 0 {
		delete(eh.signalIdx, name)

		return
	}

	eh.signalIdx[name] = ws
}

// SignalCatchers reports how many catch processors are currently subscribed
// for the signal name — a waiter carrying several processors (a second
// instance of the same shared-id catch joins the existing waiter rather than
// creating one) contributes each of them. It is a readiness probe for tests:
// a catcher's token parks BEFORE its hub registration runs, so an observed
// parked token alone does not mean a thrown signal already has a catcher.
// Deliberately NOT part of the eventproc.EventHub contract — callers reach it
// via a type assertion on the concrete hub.
func (eh *EventHub) SignalCatchers(name string) int {
	eh.m.RLock()
	defer eh.m.RUnlock()

	total := 0

	for _, w := range eh.signalIdx[name] {
		if pc, ok := w.(interface{ ProcessorCount() int }); ok {
			total += pc.ProcessorCount()

			continue
		}

		total++
	}

	return total
}

// WaiterFired reports that the waiter waiterID of eDefID has fired. The EventHub is the
// sole owner of waiter removal (ADR-006, §2.5): it removes the waiter iff it
// has reached a terminal state (Ended/Failed) and keeps a still-running one (a
// persistent message waiter, or a timer mid-cycle). A waiter never removes
// itself — it sets its own state and reports here. If another waiter has taken its
// place, the report says nothing about that one. An unknown one gets ObjectNotFound: its
// last processor may have left before the report, and it has fired all the same.
func (eh *EventHub) WaiterFired(eDefID, waiterID string) error {
	eDefID = strings.TrimSpace(eDefID)
	if eDefID == "" {
		return errs.New(
			errs.M("event definition id is empty"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	waiterID = strings.TrimSpace(waiterID)
	if waiterID == "" {
		return errs.New(
			errs.M("WaiterFired: the id of the waiter is empty"),
			errs.C(errorClass, errs.EmptyNotAllowed),
			errs.D(observability.AttrEventDefinitionID, eDefID))
	}

	err := eh.retireFired(eDefID, waiterID)

	// After the unlock: the fact goes through the redactor, the filter and the logger of
	// the host, and one of them may call the hub again.
	eh.reportEventFlow(observability.PhaseFired, map[string]string{
		observability.AttrEventDefinitionID: eDefID,
		observability.AttrWaiterID:          waiterID,
	})

	return err
}

// retireFired removes the waiter that has fired if it has ended. Another one that has
// taken its place stays.
func (eh *EventHub) retireFired(eDefID, waiterID string) error {
	eh.m.Lock()
	defer eh.m.Unlock()

	key, w, ok := eh.firedWaiterLocked(eDefID, waiterID)

	// A waiter serves before it is registered, and the broker may have kept a message
	// for it. It mustn't take its early event for a sign that it is unknown and stop.
	for !ok && eh.starting[eDefID] > 0 {
		eh.started.Wait()

		key, w, ok = eh.firedWaiterLocked(eDefID, waiterID)
	}

	if !ok {
		return errs.New(
			errs.M("waiter isn't found"),
			errs.C(errorClass, errs.ObjectNotFound),
			errs.D(observability.AttrEventDefinitionID, eDefID))
	}

	if w.ID() != waiterID {
		return nil
	}

	switch w.State() {
	case eventproc.WSEnded, eventproc.WSFailed:
		eh.dropWaiterLocked(key, w)
	}

	return nil
}

// AddEventKey extends the broker subscription of the waiter registered for
// eDefID with correlation key (lazy association, ADR-016, §2.4): a parked
// in-instance message receiver becomes reachable by a key its instance learned
// after it parked. A missing waiter (the receiver isn't parked) and a
// non-keyable waiter (a timer, with no keyed subscription) are benign no-ops.
func (eh *EventHub) AddEventKey(eDefID, key string) error {
	eDefID = strings.TrimSpace(eDefID)
	if eDefID == "" {
		return errs.New(
			errs.M("event definition id is empty"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	eh.m.RLock()
	w, ok := eh.waiters[eDefID]
	eh.m.RUnlock()

	if !ok {
		return nil
	}

	kw, ok := w.(eventproc.KeyedWaiter)
	if !ok {
		return nil
	}

	// Outside the lock, released above: AddKey reaches the host's broker.
	err := kw.AddKey(key)
	if err != nil && w.State() == eventproc.WSFailed {
		eh.buryFailed(w, err)
	}

	return err
}

// RefreshEventKeys is for a processor that stays registered for eDefID but doesn't name all
// the keys any more that it has named: one iteration of its activity has ended its wait
// (ADR-006, §2.9.5). No waiter, or one without keys, is a no-op, as in AddEventKey.
func (eh *EventHub) RefreshEventKeys(eDefID string) error {
	eDefID = strings.TrimSpace(eDefID)
	if eDefID == "" {
		return errs.New(
			errs.M("RefreshEventKeys: event definition id is empty"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	eh.m.RLock()
	w, ok := eh.waiters[eDefID]
	eh.m.RUnlock()

	if ok {
		eh.refreshKeys(w)
	}

	return nil
}

// ----------------------------------------------------------------------------

// interfaces check
var _ eventproc.EventProducer = (*EventHub)(nil)
