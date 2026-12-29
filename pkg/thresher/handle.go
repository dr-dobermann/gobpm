package thresher

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// ErrNotImplemented marks a control operation that is part of the stable handle
// contract but not yet implemented — Suspend/Resume await the Paused subsystem
// (ADR-013, §2.3).
var ErrNotImplemented = errs.New(
	errs.M("operation reserved, not yet implemented"),
	errs.C(errorClass, errs.OperationFailed))

// residence is one stay of an instance in memory. moved is closed when the instance
// comes back as another object.
type residence struct {
	inst  *instance.Instance
	moved chan struct{}
}

// InstanceHandle is the host's window onto one process instance (ADR-013, §2.1).
// It is returned by StartProcess and found by Thresher.Instance. It wraps the
// engine's internal instance by reference and never exposes it: a host observes
// the instance, and controls it only by requests that the engine carries out
// (Cancel, the incident operations, the selection in an Ad-Hoc Sub-Process).
type InstanceHandle struct {
	// at is the instance object the handle currently speaks for. It is SWAPPED
	// when the engine rebuilds a dehydrated instance (ADR-013, §2.1): an
	// instance's identity outlives its object, so a handle that captured the
	// first object would answer "Dehydrated" forever while the real instance ran
	// on and finished.
	at atomic.Pointer[residence]
	// settled is the terminal signal, owned per instance ID and shared with
	// every rebuild — closed only when the instance genuinely finishes, never
	// when it merely releases its goroutines.
	settled chan struct{}
	// th is the owning engine — the incident operations route through it so an
	// op on a PARKED instance (its loop exited on an incident park or a
	// dehydration) can rebuild it from its checkpoint first.
	th *Thresher
	// observers are the handle's own observer registrations. They live HERE, not
	// on the instance object, because the object is replaced on every rebuild:
	// registering on h.current() alone would stop a host observer receiving facts
	// after the first dehydration, silently, while its Subscription still reported
	// itself live. The handle owns identity across rebuilds, so it owns these too.
	observers map[uint64]*handleObserver
	// parentID/callNodeID cache the call linkage — immutable identity, captured
	// at adopt so a handle answers correctly even before or after the instance
	// object itself is reachable.
	parentID   string
	callNodeID string
	// processID answers ProcessID() without reaching the instance object, the
	// same immutable-identity reason as the pair above.
	processID string
	nextObs   uint64
	obsMu     sync.Mutex
}

// opRouteAttempts bounds how often an operator's request looks for the
// instance. Each pass either reaches a live instance or routes the request
// through a rebuild; the bound only matters if other traffic keeps waking and
// parking the instance between the two, which it can cause but cannot sustain.
const opRouteAttempts = 3

// handleObserver is one registration the handle re-attaches after a rebuild:
// the fan-out closure is stable, the deregistration is not — it belongs to
// whichever instance object the closure is currently registered on.
type handleObserver struct {
	fanout func(observability.Fact)
	cancel func()
	// on is the instance object this registration currently sits on. Without
	// it a re-attach cannot tell "not yet moved" from "already moved": an
	// Observe landing between adopt and reattachObservers registers on the NEW
	// object, and re-registering it there delivered every fact twice while
	// overwriting the cancel of the first registration, which could then never
	// be removed.
	on *instance.Instance
}

// reattachObservers re-registers the handle's observers on the instance it now
// speaks for. Call it AFTER the engine lock is released: AddObserver takes the
// instance's own observer lock, and the engine does not hold t.m across another
// component's lock (the rule locked.go states).
//
// It is idempotent per instance object: a registration already sitting on this
// one is left alone, and one sitting on the previous object is canceled there
// before it moves.
func (h *InstanceHandle) reattachObservers() {
	inst := h.current()
	if inst == nil {
		return
	}

	h.obsMu.Lock()
	defer h.obsMu.Unlock()

	for _, ho := range h.observers {
		if ho.on == inst {
			continue
		}

		if ho.cancel != nil {
			ho.cancel()
		}

		ho.cancel = inst.AddObserver(ho.fanout)
		ho.on = inst
	}
}

// current returns the instance object the handle speaks for right now.
func (h *InstanceHandle) current() *instance.Instance {
	at := h.at.Load()
	if at == nil {
		return nil
	}

	return at.inst
}

// adopt points the handle at a rebuilt instance (the wake path), so callers
// holding it follow the instance across a dehydration cycle.
func (h *InstanceHandle) adopt(inst *instance.Instance) {
	before := h.at.Swap(&residence{inst: inst, moved: make(chan struct{})})
	if before != nil {
		close(before.moved)
	}

	h.parentID = inst.ParentID()
	h.callNodeID = inst.CallNodeID()
	h.processID = inst.ProcessID()
}

// ID returns the instance id.
func (h *InstanceHandle) ID() string {
	return h.current().ID()
}

// State returns the instance's current lifecycle state from the standard-named,
// open vocabulary (ADR-013, §2.4); read lock-free. Treat an unknown value
// gracefully — the set grows additively as deferred states land.
func (h *InstanceHandle) State() InstanceState {
	return InstanceState(h.current().State().String())
}

// Data returns a read-only reader over the instance's process properties and
// runtime variables. Read-only by interface (service.DataReader has no mutator).
func (h *InstanceHandle) Data() service.DataReader {
	return h.current().DataReader()
}

// Outputs returns the instance's declared result — the process's declared
// outputs, read at its normal completion (ADR-040, §2.3). Empty before
// completion, after an abnormal end, and for a process that declares no
// contract; read it after WaitCompletion reports Completed.
func (h *InstanceHandle) Outputs() []data.Data {
	return h.current().Outputs()
}

// Tokens returns a snapshot of where execution currently is — one TokenView per
// active track (Alive or WaitForEvent). Lock-free (copy-on-write snapshot).
func (h *InstanceHandle) Tokens() []TokenView {
	src := h.current().GetTokens()
	out := make([]TokenView, 0, len(src))

	for _, t := range src {
		out = append(out, TokenView{
			NodeID:   t.Node.ID(),
			NodeName: t.Node.Name(),
			State:    tokenState(t.State),
		})
	}

	return out
}

// History returns every track's recorded path — active and finished, the
// finished ones (ended, merged, canceled) projecting to a Consumed terminal —
// with fork lineage (ParentID) and per-step visit timings. This is the
// "including merged tokens" view; Tokens() stays the live-active snapshot.
// Lock-free (copy-on-write).
func (h *InstanceHandle) History() []TokenPath {
	src := h.current().TokenHistory()
	out := make([]TokenPath, 0, len(src))

	for _, p := range src {
		steps := make([]StepVisit, 0, len(p.Steps))
		for _, s := range p.Steps {
			steps = append(steps, StepVisit{
				NodeID:   s.Node.ID(),
				NodeName: s.Node.Name(),
				State:    tokenState(s.State),
				At:       s.At,
			})
		}

		out = append(out, TokenPath{
			TrackID:    p.TrackID,
			ParentID:   p.ParentID,
			MergedInto: p.MergedInto,
			Steps:      steps,
			Terminal:   tokenState(p.Terminal),
		})
	}

	return out
}

// OpenIncidents reports the number of open incidents on the instance — the
// failures waiting for a retry or an operator (ADR-036, §2.2). Lock-free.
// Incidents gives the full view; this count is the minimal "does it need me?"
// probe.
func (h *InstanceHandle) OpenIncidents() int {
	return h.current().OpenIncidents()
}

// IncidentView is one incident's read-only projection (ADR-036, §2.1): a
// failure the model did not handle, waiting for a retry or an operator — or
// closed (resolved / dead-lettered / overtaken), retained as the record.
type IncidentView struct {
	FirstAt    time.Time
	LastAt     time.Time
	RetryAt    time.Time // zero if no policy retry is scheduled
	ID         string
	NodeID     string
	NodeName   string
	Cause      string
	CauseClass string
	State      string
	// Data is the failure-time snapshot: the variables visible from the
	// failing node's scope at the last raise — what the attempt saw, immune
	// to later sibling writes (ADR-036, §2.1).
	Data     json.RawMessage
	Attempts int
}

// RetryIncident re-enters the incident's failed node now, regardless of the
// retry policy's remaining budget (ADR-036, §2.6). It replaces a retry that is
// scheduled for later. While a retry runs it returns an error of the class
// errs.InvalidState (ADR-036, §2.3), as ResolveIncident and DropIncident do.
func (h *InstanceHandle) RetryIncident(
	ctx context.Context, incidentID string,
) error {
	return h.submitIncidentOp(ctx, instance.IncidentRetry, incidentID)
}

// ResolveIncident closes the incident as handled outside the engine: the
// continuation proceeds from the node's outgoing flows with the scope's
// current data, without re-executing the node — the operator asserts the
// work's effect exists (ADR-036, §2.6). It is refused while a retry runs.
func (h *InstanceHandle) ResolveIncident(
	ctx context.Context, incidentID string,
) error {
	return h.submitIncidentOp(ctx, instance.IncidentResolve, incidentID)
}

// DropIncident closes the incident as dead-lettered: the record is retained
// durably as the dead letter, and the instance never completes normally past
// it — it waits for the operator's next act, a Cancel or a compensation
// (ADR-036, §2.5 and §2.6). It is refused while a retry runs.
func (h *InstanceHandle) DropIncident(
	ctx context.Context, incidentID string,
) error {
	return h.submitIncidentOp(ctx, instance.IncidentDrop, incidentID)
}

// submitIncidentOp delivers an operator incident operation. A parked instance
// (its loop exited on an incident park or a dehydration) is first rebuilt from
// its checkpoint through the engine — the op is never lost to that race, nor to
// another request that wakes the instance first.
func (h *InstanceHandle) submitIncidentOp(
	ctx context.Context, op instance.IncidentOp, incidentID string,
) error {
	var err error

	for range opRouteAttempts {
		var delivered bool

		inst := h.current()
		if lost := inst.LossErr(); lost != nil {
			return lost
		}

		if instanceOver(inst.State()) {
			return errs.New(
				errs.M("incident op: instance %q has finished", h.ID()),
				errs.C(errorClass, errs.InvalidState))
		}

		delivered, err = inst.SubmitIncidentOp(ctx, op, incidentID)
		if err != nil || delivered {
			return err
		}

		if h.th == nil {
			return errs.New(
				errs.M("incident op on a parked instance needs its engine"),
				errs.C(errorClass, errs.InvalidState))
		}

		err = h.th.wakeForIncidentOp(ctx, h, op, incidentID)
		if !errors.Is(err, errResident) {
			return err
		}
	}

	return routeErr("incident op", h.ID(), err)
}

// Incidents returns the instance's incidents, open and closed, ordered by
// first raise. Lock-free (copy-on-write snapshot).
func (h *InstanceHandle) Incidents() []IncidentView {
	src := h.current().IncidentViews()
	out := make([]IncidentView, 0, len(src))

	for i := range src {
		v := &src[i]
		out = append(out, IncidentView{
			FirstAt:    v.FirstAt,
			LastAt:     v.LastAt,
			RetryAt:    v.RetryAt,
			ID:         v.ID,
			NodeID:     v.NodeID,
			NodeName:   v.NodeName,
			Cause:      v.Cause,
			CauseClass: v.CauseClass,
			State:      v.State,
			Data:       v.Data,
			Attempts:   v.Attempts,
		})
	}

	return out
}

// WaitCompletion blocks until the instance reaches a terminal state (Completed
// or Terminated) or ctx is done, returning the state observed and the fatal
// error that stopped the instance (or ctx.Err() on timeout/cancel). It is
// backed by a terminal signal close — a guaranteed, never-dropped signal
// (ADR-013, §2.2), unlike the lossy observation stream.
//
// A DEHYDRATED instance does not unblock it: releasing the goroutines of an
// instance waiting on a two-day timer finishes nothing, so the wait continues
// across as many dehydration/hydration cycles as the instance goes through
// (ADR-007, §2.4).
//
// If the store doesn't take the end of the instance, the engine repeats the save while its
// lease is valid, and WaitCompletion returns only then: the state, and an error of the
// class errs.NotSaved whose cause is the error that stopped the instance, if there is
// one. The attempts end sooner if the engine is being stopped, or if a value of the
// instance can't be written at all. The instance has finished here, but another engine
// may repeat its last steps (ADR-033, §2.8).
//
// If another engine has the instance, WaitCompletion returns an error of the class
// errs.NotOwner, which names that engine (ADR-033, §2.8). The state tells the two cases
// apart:
//   - StateDetached: the instance is over for this engine. Another one has taken it over
//     or has finished it, or its record is gone.
//   - StateDehydrated, or whatever state it left memory in: another engine has woken it.
//     This one still holds its waits, and may bring it back later. The record is looked
//     at once in a lease window, because nobody tells this engine.
func (h *InstanceHandle) WaitCompletion(
	ctx context.Context,
) (InstanceState, error) {
	if ctx == nil {
		return h.State(), errs.New(
			errs.M("WaitCompletion: ctx is nil"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	for {
		at := h.at.Load()

		select {
		case <-h.settled:
			return h.State(), h.current().EndErr()

		case <-at.inst.Lost():
			// it may have come back as another object since
			if h.at.Load() == at {
				return StateDetached, at.inst.LossErr()
			}

		case <-at.moved:
			// the instance came back as another object, which may be lost too

		case <-h.nextLook():
			if err := h.lookForOwner(ctx); err != nil {
				return h.State(), err
			}

		case <-ctx.Done():
			return h.State(), ctx.Err()
		}
	}
}

// nextLook is when the record of an instance out of memory is to be looked at. Without
// a repository there is none.
func (h *InstanceHandle) nextLook() <-chan time.Time {
	if h.th == nil || !h.th.cfg.repoSet {
		return nil
	}

	return h.th.cfg.Clock().After(h.th.cfg.leaseTTL)
}

// lookForOwner returns an error if another engine has the instance now. An instance that
// is finished or gone becomes lost here, and whoever waits learns of it from there. A
// record that can't be read says nothing.
func (h *InstanceHandle) lookForOwner(ctx context.Context) error {
	inst := h.current()
	if !loopEnded(inst) || instanceOver(inst.State()) {
		return nil
	}

	t := h.th

	rec, found, err := t.cfg.Repository().Load(ctx, h.ID())
	if err != nil {
		return nil //nolint:nilerr // the next look decides
	}

	if found && !rec.Status.IsTerminal() {
		if rec.Lease.Owner == t.id || rec.Lease.Expired(t.cfg.Clock().Now()) {
			return nil
		}

		return refuse(heldElsewhere, h.ID(), rec.Lease.Owner)
	}

	// Whoever has the latch deals with the instance now, and finds out as well.
	if _, claimed := t.claimWake(h.ID()); claimed {
		defer t.releaseWake(h.ID())

		t.loseInstance(h.ID(), rec.Lease.Owner)
	}

	return nil
}

// Cancel requests termination of the instance and blocks until it reaches a
// terminal state (Completed/Terminated) or ctx is done, returning the observed
// state (+ ctx.Err() on timeout). Coarse, engine-mediated control (ADR-013, §2.3):
// it drives the instance's ctx-cancel cascade, never a back door. Idempotent — a
// second call, or Cancel of an already-terminal instance, returns the terminal
// state at once.
//
// An instance that has left memory has no loop to observe a cancellation, so the
// request rides a rebuild, like an incident operation. Without a repository no instance
// leaves memory. A step that doesn't look at its context runs to its end, and Cancel
// waits for it until ctx is done. An instance that
// another engine has is not canceled: the error has the class errs.NotOwner. If the end
// can't be saved, Cancel returns errs.NotSaved, as WaitCompletion does.
func (h *InstanceHandle) Cancel(ctx context.Context) (InstanceState, error) {
	if ctx == nil {
		return h.State(), errs.New(
			errs.M("Cancel: ctx is nil"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	var err error

	for range opRouteAttempts {
		inst := h.current()

		if h.th != nil && h.th.cancelParkSeam != nil {
			h.th.cancelParkSeam()
		}

		inst.Cancel()

		// The end of the loop is what tells a cancel that was observed from one
		// that nobody read: a state looked up before or after the call may
		// change in between.
		select {
		case <-inst.Done():
		case <-inst.Lost():
			// a step may run on after the loss, and nobody has to wait for it
		case <-ctx.Done():
			return h.State(), ctx.Err()
		}

		if instanceOver(inst.State()) || h.th == nil {
			err = nil // the cancel has landed, whatever an earlier pass met

			break
		}

		err = h.th.cancelParked(ctx, h)
		if err == nil {
			break
		}

		if !errors.Is(err, errResident) {
			return h.State(), err
		}
	}

	if err != nil {
		return h.State(), routeErr("Cancel", h.ID(), err)
	}

	return h.WaitCompletion(ctx)
}

// Suspend is reserved (ADR-013, §2.3): pausing token movement needs the deferred
// Paused subsystem. The method exists so the control contract is stable; it
// returns ErrNotImplemented until that subsystem lands.
func (h *InstanceHandle) Suspend(_ context.Context) error {
	return ErrNotImplemented
}

// Resume is reserved (ADR-013, §2.3) — the counterpart of Suspend; returns
// ErrNotImplemented until the Paused subsystem lands.
func (h *InstanceHandle) Resume(_ context.Context) error {
	return ErrNotImplemented
}

// InstanceState is the standard-named, OPEN instance lifecycle vocabulary
// (ADR-013, §2.4). Consumers must tolerate unknown values: the set grows
// additively (Failing/Paused/Compensating join as their subsystems land) with
// no breaking change.
type InstanceState string

// The instance lifecycle states the runtime exercises today (ADR-001, §4.2).
const (
	StateCreated     InstanceState = "Created"
	StateActive      InstanceState = "Active"
	StateCompleted   InstanceState = "Completed"
	StateTerminating InstanceState = "Terminating"
	StateTerminated  InstanceState = "Terminated"
	// StateDehydrated: the instance is waiting with NO goroutines — it released
	// them while every track was parked on a held, dehydratable wait, and its
	// checkpoint is the wake source (ADR-007, §2.2). It is IN-FLIGHT, not
	// terminal: a trigger rebuilds it and it returns to Active, so treat it
	// exactly as you would a running instance that happens to be idle.
	StateDehydrated InstanceState = "Dehydrated"
	// StateDetached: another engine of the group runs the instance or has finished
	// it, or its record is gone (ADR-033, §2.8). It is over for this engine only: it
	// may still be running elsewhere, and the store has its outcome.
	StateDetached InstanceState = "Detached"
)

// TokenState is the standard-named, OPEN projected token-position vocabulary.
// The engine collapses ended/merged/canceled/failed tracks to Consumed. (The
// Event-Based gateway routes without minting arm tokens, so there is no Withdrawn
// state — ADR-005, §2.12.1.)
type TokenState string

// The projected token states (token.go tokenStateFor).
const (
	TokenAlive        TokenState = "Alive"
	TokenWaitForEvent TokenState = "WaitForEvent"
	TokenConsumed     TokenState = "Consumed"
	// TokenIncident is a token preserved at a node whose failure opened an
	// incident (ADR-036, §2.2): visible, not consumed, until the incident
	// closes.
	TokenIncident TokenState = "Incident"
	TokenInvalid  TokenState = "Invalid"
)

// TokenView is a live token position: the node a token currently sits on and
// its state.
type TokenView struct {
	NodeID   string
	NodeName string
	State    TokenState
}

// TokenPath is one track's recorded path — including finished (Consumed)
// tracks — with its fork lineage and per-step timings.
type TokenPath struct {
	TrackID  string
	ParentID string
	// MergedInto is the survivor track this one was absorbed into at a
	// synchronizing join ("" if not merged) — a forward, acyclic merge edge.
	MergedInto string
	Terminal   TokenState
	Steps      []StepVisit
}

// StepVisit is one entry of a token's path: the node visited, the projected
// state there, and when.
type StepVisit struct {
	At       time.Time
	NodeID   string
	NodeName string
	State    TokenState
}

// tokenState maps the engine's internal projected token state onto the public
// vocabulary.
func tokenState(ts instance.TokenState) TokenState {
	switch ts {
	case instance.TokenAlive:
		return TokenAlive

	case instance.TokenWaitForEvent:
		return TokenWaitForEvent

	case instance.TokenConsumed:
		return TokenConsumed

	case instance.TokenIncident:
		return TokenIncident

	default:
		return TokenInvalid
	}
}

// ParentID returns the caller instance's id when this instance is a Call
// Activity child, "" for a root instance (the discovery separation: a host
// lists roots and reaches children through their parent).
func (h *InstanceHandle) ParentID() string { return h.parentID }

// CallNodeID returns the caller's Call Activity node id for a child,
// "" for a root instance.
func (h *InstanceHandle) CallNodeID() string { return h.callNodeID }

// ProcessID returns the key of the process this instance runs (cached at
// adopt: the key is immutable after birth).
func (h *InstanceHandle) ProcessID() string { return h.processID }
