package waiters

import (
	"context"
	"errors"
	"fmt"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/clock"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// TimerWaiterError is the error class for timer waiter errors.
const TimerWaiterError = "TIMER_WAITER_ERROR"

// timeWaiter defines details of timer event described by
// eDef.
type timeWaiter struct {
	next       time.Time
	eDef       flow.EventDefinition
	hub        eventproc.EventHub
	rt         renv.EngineRuntime
	stopCh     chan struct{}
	done       chan struct{}
	id         string
	processors []eventproc.EventProcessor
	state      eventproc.EventWaiterState
	cyclesLeft int
	duration   time.Duration
	// interval is the period of the cycles that follow a recorded deadline; zero
	// if every wait of the timer is as long as the first.
	interval time.Duration
	// hinted marks a restored waiter: next/cyclesLeft came from the checkpoint's
	// recorded plan, not re-evaluation — an overdue deadline fires once,
	// immediately (ADR-033, §2.5).
	hinted bool
	m      sync.Mutex
}

// NewTimeWaiter creates a new timer event defined by eDef. rt is the engine
// runtime the waiter evaluates timer expressions and sources time through.
func NewTimeWaiter(
	eh eventproc.EventHub,
	ep eventproc.EventProcessor,
	eDefI flow.EventDefinition,
	id string,
	rt renv.EngineRuntime,
) (eventproc.EventWaiter, error) {
	if ep == nil || eDefI == nil || eh == nil || rt == nil {
		return nil,
			errs.New(
				errs.M("couldn't create a Waiter with empty EventProcessor, EventDefinition, EventHub or EngineRuntime"),
				errs.C(TimerWaiterError, errs.InvalidParameter, errs.EmptyNotAllowed))
	}

	eDef, ok := eDefI.(*events.TimerEventDefinition)
	if !ok {
		return nil,
			errs.New(
				errs.M("not an TimerEventDefinition"),
				errs.C(TimerWaiterError, errs.TypeCastingError),
				errs.D(observability.AttrEventDefinitionType, string(eDefI.Type())))
	}

	id = strings.TrimSpace(id)
	if id == "" {
		id = foundation.GenerateID()
	}

	tw := timeWaiter{
		id:         id,
		eDef:       eDef,
		hub:        eh,
		rt:         rt,
		processors: []eventproc.EventProcessor{ep},
	}

	// A restored track hints the RECORDED firing plan (ADR-033, §2.5): the
	// checkpoint's absolute deadline REPLACES expression parsing (only a cycle's
	// interval is evaluated again) — a re-evaluated Duration would restart, a
	// past absolute Time would be rejected by the parse validation, and an
	// overdue deadline must fire once, immediately.
	if h, isHinter := ep.(DeadlineHinter); isHinter {
		if deadline, cycles, hintOK := h.TimerDeadlineHint(eDef.ID()); hintOK {
			tw.next = deadline
			tw.cyclesLeft = cycles
			tw.hinted = true
		}
	}

	switch {
	case tw.hinted && tw.cyclesLeft > 1:
		// The time that is left to the recorded deadline is shorter than the
		// interval, which the cycles after it need.
		interval, err := TimerInterval(eDef, ep, rt)
		if err != nil {
			return nil, err
		}

		tw.interval = interval

	case !tw.hinted:
		if err := tw.parseEDef(eDef, ep); err != nil {
			return nil,
				errs.New(
					errs.M("TimerEventDefinition parsing failed"),
					errs.C(TimerWaiterError, errs.OperationFailed),
					errs.E(err))
		}
	}

	tw.state = eventproc.WSReady

	return &tw, nil
}

// parseEDef parsing TimerEventDefinition and fills timeWaiter structure
// with appropriate values.
func (tw *timeWaiter) parseEDef(
	eDef *events.TimerEventDefinition,
	ep eventproc.EventProcessor,
) error {
	// An event processor is not required to be a data source, and a start
	// event's is not one. The assertion's failure used to leave ds nil,
	// and the expression engine refuses a nil Source before it ever reads
	// the expression — so a timer carrying a perfectly literal date
	// failed with an error naming neither the timer nor the date.
	ds, ok := ep.(data.Source)
	if !ok {
		ds = noData{}
	}

	expressions := map[string]data.FormalExpression{
		"Time":     eDef.Time(),
		"Cycle":    eDef.Cycle(),
		"Duration": eDef.Duration(),
	}

	initialized := false
	for name, fe := range expressions {
		if fe == nil {
			continue
		}

		initialized = true
		if err := tw.processExpression(name, fe, ds); err != nil {
			return err
		}
	}

	if !initialized {
		return errs.New(
			errs.M("Timer should have Time, Cycle or Duration expresssion"))
	}

	return nil
}

// processExpression processes a single formal expression for the timer
func (tw *timeWaiter) processExpression(name string, fe data.FormalExpression, ds data.Source) error {
	tm, err := tw.rt.ExpressionEngine().Evaluate(context.Background(), fe, ds)
	if err != nil {
		return errs.New(
			errs.M(fmt.Sprintf("couldn't evaluate TimerEventDefintion %s value", name)),
			errs.E(err))
	}

	ctx := context.Background()
	var ok bool

	switch name {
	case "Time":
		tw.next, ok = tm.Get(ctx).(time.Time)
		if ok && tw.next.Before(tw.rt.Clock().Now()) {
			return errs.New(errs.M("couldn't use past time as a timer"))
		}

	case "Cycle":
		tw.cyclesLeft, ok = tm.Get(ctx).(int)
		if ok && tw.cyclesLeft <= 0 {
			return errs.New(errs.M("cycle isn't defined"))
		}

	case "Duration":
		tw.duration, ok = tm.Get(ctx).(time.Duration)
		if ok && tw.duration <= 0 {
			return errs.New(errs.M("duration isn't defined"))
		}
	}

	if !ok {
		return errs.New(
			errs.M(fmt.Sprintf("%s property casting error", name)))
	}

	return nil
}

// -------------------------- foundation.Identifyer interface -----------------

func (tw *timeWaiter) ID() string {
	return tw.id
}

// -------------------------- eventproc.EventWaiter interface -----------------
// EventDefinition returns underlaying event definition.
func (tw *timeWaiter) EventDefinition() flow.EventDefinition {
	return tw.eDef
}

// AddEventProcessor takes only the processor that the waiter was made for: the waiter is
// its schedule, and another one needs its own (ADR-006, §2.9.2). A waiter that has ended
// refuses with eventproc.ErrWaiterOver: nothing would serve ep.
func (tw *timeWaiter) AddEventProcessor(ep eventproc.EventProcessor) error {
	if ep == nil {
		return errs.New(
			errs.M("empty EventProcessor isn't allowed"),
			errs.C(TimerWaiterError, errs.EmptyNotAllowed))
	}

	tw.m.Lock()
	defer tw.m.Unlock()

	if _, over := terminalStates[tw.state]; over {
		return eventproc.ErrWaiterOver
	}

	if !slices.ContainsFunc(tw.processors, sameProcessor(ep)) {
		return errs.New(
			errs.M("the timer serves another event processor"),
			errs.C(TimerWaiterError, errs.InvalidParameter),
			errs.D(observability.AttrWaiterID, tw.id),
			errs.D(observability.AttrEventProcessorID, ep.ID()))
	}

	return nil
}

// RemoveEventProcessor removes the ep EventProcessor from the waiter's
// processors list — the mirror of AddEventProcessor (same value comparison).
// It returns ObjectNotFound if ep was never registered, so the EventHub can
// tell an idempotent "already gone" from a real failure; the hub stops and
// drops the waiter once its last processor leaves.
func (tw *timeWaiter) RemoveEventProcessor(ep eventproc.EventProcessor) error {
	if ep == nil {
		return errs.New(
			errs.M("empty EventProcessor isn't allowed"),
			errs.C(TimerWaiterError, errs.EmptyNotAllowed))
	}

	tw.m.Lock()
	defer tw.m.Unlock()

	idx := slices.IndexFunc(tw.processors, sameProcessor(ep))
	if idx == -1 {
		return errs.New(
			errs.M("event processor isn't registered with the waiter"),
			errs.C(TimerWaiterError, errs.ObjectNotFound),
			errs.D(observability.AttrWaiterID, tw.id),
			errs.D(observability.AttrEventProcessorID, ep.ID()))
	}

	tw.processors = slices.Delete(tw.processors, idx, idx+1)

	return nil
}

// EventProcessor returns the EventProcessor expecting the registered
// EventDefinition.
func (tw *timeWaiter) EventProcessors() []eventproc.EventProcessor {
	tw.m.Lock()
	defer tw.m.Unlock()

	return slices.Clone(tw.processors)
}

// Process processed single event given by EventHub through EventPropagate
// call.
func (tw *timeWaiter) Process(eDef flow.EventDefinition) error {
	return fmt.Errorf(
		"timeWaiter doesn't process any EventDefinition (got EventDefinition #%s of type %s)",
		eDef.ID(), eDef.Type())
}

// Service runs the waiting/handling routine of registered event defined.
func (tw *timeWaiter) Service(ctx context.Context) error {
	if tw.state != eventproc.WSReady {
		return errs.New(
			errs.M("waiter isn't ready to start"),
			errs.C(TimerWaiterError, errs.InvalidState),
			errs.D("current_state", tw.state.String()),
			errs.D("expected_state", eventproc.WSReady.String()))
	}

	tw.state = eventproc.WSRunned

	if !tw.next.IsZero() {
		// Measure the absolute-timer delay against the injected Clock (the same
		// source the validation at parseEDef used), not the wall clock, so a
		// substituted clock governs the wait — see runTimerService.
		tw.duration = tw.next.Sub(tw.rt.Clock().Now())

		// A hinted (restored) waiter keeps its recorded cycle count; an
		// overdue recorded deadline collapses to one immediate firing.
		if tw.hinted {
			if tw.duration <= 0 {
				tw.duration = time.Millisecond
			}
		} else {
			tw.cyclesLeft = 0
		}
	}

	if tw.duration <= 0 {
		return errs.New(
			errs.M("waiter duration is not positive"),
			errs.C(TimerWaiterError, errs.InvalidState),
			errs.D(observability.AttrWaiterID, tw.ID()),
			errs.D("next_time", tw.next.String()),
			errs.D("duration", tw.duration.String()),
			errs.D("cycles", strconv.Itoa(tw.cyclesLeft)))
	}

	tw.stopCh = make(chan struct{})
	tw.done = make(chan struct{})

	tw.rt.Logger().Debug("timer waiter serviced",
		observability.AttrWaiterID, tw.id, "duration", tw.duration)

	// The wait is set here and not in the goroutine: the clock may move before that one
	// runs.
	var first <-chan time.Time
	if tw.next.IsZero() {
		first = tw.rt.Clock().After(tw.duration)
	} else {
		first = clock.At(tw.rt.Clock(), tw.next)
	}

	go tw.runTimerService(ctx, first)

	return nil
}

// errTimerCompleted is the internal control-flow signal processTimerEvent returns
// when a one-shot or cycle-exhausted timer terminates normally — a package sentinel
// so runTimerService can errors.Is-discriminate it from a real delivery/hub fault
// (ADR-022, §2.3). It is never surfaced to callers.
var errTimerCompleted = errors.New("timer completed")

// runTimerService runs the timer waiter service in a background goroutine.
//
// tw.stopCh has exactly ONE closing owner — Stop() — whose close is atomic with the
// state check under tw.m. The ctx.Done branch here does NOT close the channel: this
// goroutine is its only reader and it returns immediately, so the close would signal
// nothing while racing Stop()'s close (panic: close of closed channel).
//
// The wait is driven by tw.rt.Clock().After, NOT time.NewTicker / time.After, and the
// channel is re-armed after every fire; first is the wait that Service has set. This
// exists for test determinism: the runtime Clock is an injectable abstraction (ADR-004
// — "tests inject fake"), and routing the wait through it lets a test substitute a
// clocktest.Clock and drive the timer with Advance() instead of really sleeping for
// tw.duration. With the default syscl Clock, After(d) is time.After(d), so in
// production the timer waits on the wall clock; the next interval of a cycle is counted
// from the end of the delivery. Re-arming per iteration covers both shapes uniformly: a
// one-shot timer (cyclesLeft == 0) exits after the first fire because processTimerEvent
// returns a completion error, while a cyclic timer re-arms the next interval.
//
// Do NOT "simplify" this to time.NewTicker / time.After: it would silently break
// every fake-clock timer test (the goroutine would sleep on real time while
// validation honors the injected clock).
func (tw *timeWaiter) runTimerService(ctx context.Context, first <-chan time.Time) {
	defer close(tw.done) // signal goroutine exit for EventHub.Shutdown drain

	for fire := first; ; fire = tw.rt.Clock().After(tw.duration) {
		select {
		case <-ctx.Done():
			tw.m.Lock()
			tw.state = eventproc.WSStopped
			tw.m.Unlock()

			return

		case <-tw.stopCh:
			tw.rt.Logger().Debug("timer waiter stopping",
				observability.AttrWaiterID, tw.id)

			return

		case <-fire:
			if err := tw.processTimerEvent(ctx); err != nil {
				// errTimerCompleted is the normal one-shot / exhausted
				// termination — silent. Any other error is a real delivery or
				// hub-report fault at this goroutine top; log it (ADR-022,
				// §2.3 and §2.4).
				if !errors.Is(err, errTimerCompleted) {
					tw.rt.Logger().Error("timer waiter delivery failed",
						observability.AttrWaiterID, tw.id, observability.AttrError, err.Error())
				}

				return
			}
		}
	}
}

// processTimerEvent handles timer event processing.
//
// External interface calls (ep.ProcessEvent, tw.hub.WaiterFired) are
// made WITHOUT holding tw.m. Holding a mutex across an interface call
// risks a callback re-entering the waiter and deadlocking, and makes
// the receiver's mutex memory observable to third-party reflect-based
// inspection (e.g. testify/mock's Arguments.Diff) racing with
// concurrent acquirers.
//
// The shape used here: snapshot tw.processors / tw.eDef under the
// lock; release; call external interfaces with the snapshot;
// re-acquire only to mutate state.
func (tw *timeWaiter) processTimerEvent(ctx context.Context) error {
	tw.m.Lock()

	// the select may have picked the event although the waiter is stopped
	if _, over := terminalStates[tw.state]; over {
		tw.m.Unlock()

		return errTimerCompleted
	}

	processors := append([]eventproc.EventProcessor(nil), tw.processors...)
	eDef := tw.eDef
	tw.m.Unlock()

	tw.rt.Logger().Debug("timer waiter delivering",
		observability.AttrWaiterID, tw.id, "processors", len(processors))

	for _, ep := range processors {
		if err := ep.ProcessEvent(ctx, eDef); err != nil {
			tw.m.Lock()
			tw.state = eventproc.WSFailed
			tw.m.Unlock()

			// nobody serves the timer any more, so the hub takes it away
			return errors.Join(err, tw.reportFired(eDef))
		}
	}

	// Decrement first, THEN test the terminal condition: a Cycle of N must
	// deliver exactly N events. Testing before the decrement would spend one
	// extra cycle (N+1 deliveries). A one-shot timer enters with cyclesLeft == 0
	// and ends here on its first fire (0 -> -1, which is <= 0).
	tw.m.Lock()
	tw.cyclesLeft--
	if tw.cyclesLeft <= 0 {
		tw.processors = []eventproc.EventProcessor{}
		tw.state = eventproc.WSEnded
		tw.m.Unlock()

		// Terminal: report the fire; the EventHub (sole remover, ADR-006,
		// §2.5) removes the waiter. An error is a real fault, and runTimerService
		// logs it (ADR-022, §2.3). On the normal path return the completion
		// sentinel, which runTimerService recognizes and drops silently.
		if err := tw.reportFired(eDef); err != nil {
			return err
		}

		return errTimerCompleted
	}

	tw.m.Unlock()

	if tw.interval > 0 {
		tw.duration = tw.interval
	}

	return nil
}

// reportFired tells the hub that the timer has ended. The hub doesn't know the waiter any
// more if the processor has unregistered itself on the event: then nothing is left to do.
func (tw *timeWaiter) reportFired(eDef flow.EventDefinition) error {
	err := tw.hub.WaiterFired(eDef.ID(), tw.id)

	var ae *errs.ApplicationError
	if errors.As(err, &ae) && ae.HasClass(errs.ObjectNotFound) {
		return nil
	}

	return err
}

// Stop terminates waiting cycle of the waiter.
//
// The state check is performed under the mutex together with the write,
// so the read-then-write sequence is atomic with respect to concurrent
// writers (runTimerService / processTimerEvent). Previously the check
// ran outside the lock, which both raced with those writers and made
// the check-then-write a TOCTOU window.
func (tw *timeWaiter) Stop() error {
	tw.m.Lock()
	defer tw.m.Unlock()

	if tw.state != eventproc.WSRunned {
		return errs.New(
			errs.M("couldn't stop not runned waiter"),
			errs.C(TimerWaiterError, errs.InvalidState),
			errs.D("current_state", tw.state.String()))
	}

	tw.state = eventproc.WSStopped

	close(tw.stopCh)

	return nil
}

// State returns current state of the EventWaiter.
//
// The read takes the mutex because writers (runTimerService,
// processTimerEvent, Stop) all mutate tw.state under it. Without the
// lock here, concurrent reads race with those writes — the race
// detector flags it under stress.
func (tw *timeWaiter) State() eventproc.EventWaiterState {
	tw.m.Lock()
	defer tw.m.Unlock()

	return tw.state
}

// Done returns a channel closed when the service goroutine has exited; nil until
// Service starts it (a registered waiter is always serviced first). EventHub.
// Shutdown waits on it to drain goroutines (ADR-006, §2.5).
func (tw *timeWaiter) Done() <-chan struct{} {
	return tw.done
}

var _ eventproc.EventWaiter = (*timeWaiter)(nil)

// TimerPlan computes a timer definition's firing plan without arming a waiter
// (ADR-033, §2.1, item 5): the absolute deadline the FIRST firing lands on
// and the remaining cycle count. The checkpoint records it at park time so a
// restored Duration timer re-arms at the ORIGINAL deadline instead of
// restarting.
func TimerPlan(
	eDefI flow.EventDefinition,
	ep eventproc.EventProcessor,
	rt renv.EngineRuntime,
) (time.Time, int, error) {
	if eDefI == nil || rt == nil {
		return time.Time{}, 0, errs.New(
			errs.M("TimerPlan: a nil EventDefinition or EngineRuntime "+
				"isn't allowed"),
			errs.C(TimerWaiterError, errs.EmptyNotAllowed))
	}

	eDef, ok := eDefI.(*events.TimerEventDefinition)
	if !ok {
		return time.Time{}, 0, errs.New(
			errs.M("TimerPlan: not a TimerEventDefinition"),
			errs.C(TimerWaiterError, errs.TypeCastingError))
	}

	tw := timeWaiter{rt: rt}
	if err := tw.parseEDef(eDef, ep); err != nil {
		return time.Time{}, 0, err
	}

	deadline := tw.next
	if deadline.IsZero() {
		deadline = rt.Clock().Now().Add(tw.duration)
	}

	return deadline, tw.cyclesLeft, nil
}

// DeadlineHinter is an optional EventProcessor capability (ADR-033, §2.1,
// item 5): a RESTORED track hints the checkpoint-recorded firing plan for its
// timer definition, and the waiter arms at that absolute deadline instead of
// re-evaluating the expressions (only the interval of a cycle is evaluated again).
// ok=false means "no hint — evaluate normally"
// (every non-restored processor).
type DeadlineHinter interface {
	TimerDeadlineHint(eDefID string) (deadline time.Time, cyclesLeft int, ok bool)
}

// noData is the data.Source a timer expression is evaluated against when
// its event processor is not one.
//
// It is an empty source rather than nil on purpose. A literal timer date
// reads no variable and evaluates fine against it, while an expression
// that does read one fails inside Find — naming the variable it wanted —
// instead of failing at the engine's nil-Source guard, which can name
// nothing at all.
type noData struct{}

// Find implements data.Source. It always fails, because there is nothing
// to find.
func (noData) Find(_ context.Context, name string) (data.Data, error) {
	return nil, errs.New(
		errs.M("the event processor is not a data source, so %q cannot be "+
			"resolved; a timer expression reading process data needs a "+
			"processor that carries the instance scope", name),
		errs.C(TimerWaiterError, errs.ObjectNotFound))
}

// TimerInterval reads the interval of a repeating timer: its duration.
func TimerInterval(
	eDefI flow.EventDefinition,
	ep eventproc.EventProcessor,
	rt renv.EngineRuntime,
) (time.Duration, error) {
	eDef, ok := eDefI.(*events.TimerEventDefinition)
	if !ok || rt == nil {
		return 0, errs.New(
			errs.M("TimerInterval: a TimerEventDefinition and an EngineRuntime "+
				"are required"),
			errs.C(TimerWaiterError, errs.InvalidParameter))
	}

	if eDef.Duration() == nil {
		return 0, errs.New(
			errs.M("TimerInterval: the timer has no duration"),
			errs.C(TimerWaiterError, errs.EmptyNotAllowed))
	}

	ds, ok := ep.(data.Source)
	if !ok {
		ds = noData{}
	}

	tw := timeWaiter{rt: rt}
	if err := tw.processExpression("Duration", eDef.Duration(), ds); err != nil {
		return 0, err
	}

	return tw.duration, nil
}
