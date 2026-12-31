package instance

import (
	"context"
	"slices"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/msgflow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// messageAddress says whose message a watch waits for: that of the conversation of its
// instance, and of one iteration if the event declares a key for it (ADR-006, §2.9.3).
// It is set before the watch is known to the hub and doesn't change after that.
type messageAddress struct {
	corr *correlator
	key  messageKey
	// ords are the ordinals of the iterations the watch stands in, the outer ones first.
	ords []int
}

// address gives the address itself, so that the kinds of watches look alike to the loop.
func (a *messageAddress) address() *messageAddress { return a }

// CorrelationKeys implements eventproc.KeyedProcessor: the broker brings only what is
// for this watch.
func (a *messageAddress) CorrelationKeys() []string {
	if a.corr == nil {
		return nil
	}

	keys := a.corr.conversation()
	if a.key.name != "" {
		keys = append(keys, a.key.value)
	}

	return keys
}

// iteration names the iteration for an engine-level holder, or gives nil if the event
// doesn't tell its iterations apart.
func (a *messageAddress) iteration() *exec.WaitIteration {
	if a.key.name == "" {
		return nil
	}

	return &exec.WaitIteration{
		Key:      a.corr.declaredKey(a.key.name),
		Value:    a.key.value,
		Ordinals: a.ords,
	}
}

// messageWatch is an armed boundary event or Event Sub-Process that waits for a message.
type messageWatch interface {
	address() *messageAddress
	definition() flow.EventDefinition
	// event is the event that waits.
	event() flow.Node
	// fire runs the event with the message that has come.
	fire(ctx context.Context, ls *loopState, eDef flow.EventDefinition)
}

func (w *boundaryWatch) definition() flow.EventDefinition { return w.def }

func (w *scopeHandlerWatch) definition() flow.EventDefinition { return w.def }

func (w *boundaryWatch) event() flow.Node { return w.boundary }

func (w *scopeHandlerWatch) event() flow.Node { return w.start }

func (w *boundaryWatch) fire(
	ctx context.Context, ls *loopState, eDef flow.EventDefinition,
) {
	ls.fireBoundary(ctx, trackEvent{track: w.host, node: w.boundary, eDef: eDef})
}

func (w *scopeHandlerWatch) fire(
	ctx context.Context, ls *loopState, eDef flow.EventDefinition,
) {
	ls.fireScopeHandler(ctx, trackEvent{handler: w, eDef: eDef})
}

// isMessage reports whether the definition is that of a message.
func isMessage(d flow.EventDefinition) bool {
	return d != nil && d.Type() == flow.TriggerMessage
}

// addressWatch gives a watch over the scope at path its address, before it is armed. A
// second watch of one event needs a key, as the first one does: without it nothing
// says whose message it is. Of two events with one definition either may get the message
// (ADR-006, §2.9.3). Loop goroutine only.
func (ls *loopState) addressWatch(
	w messageWatch, node flow.Node, path scope.DataPath,
) error {
	a := w.address()
	a.corr = &ls.inst.corr

	d := w.definition()
	if !isMessage(d) {
		return nil
	}

	name, value, err := ls.inst.iterationKeyAt(nil, nil, node, path)
	if err != nil {
		return err
	}

	a.key = messageKey{name: name, value: value}
	if name != "" {
		a.ords = ls.inst.iterationOrdinals(path)
	}

	for _, o := range ls.watchesFor(d.ID()) {
		if o != w && o.event().ID() == node.ID() && (name == "" || o.address().key.name == "") {
			return errs.New(
				errs.M("event %q waits for one message several times at once, and "+
					"no iteration correlation says for whom it is (declare "+
					"WithIterationCorrelation on the event)", node.Name()),
				errs.C(errorClass, errs.InvalidState),
				errs.D(observability.AttrNodeID, node.ID()))
		}
	}

	return nil
}

// watchesFor lists the armed watches of a definition. Loop goroutine only.
func (ls *loopState) watchesFor(defID string) []messageWatch {
	var found []messageWatch

	for _, ws := range ls.watchers {
		for _, w := range ws {
			if w.def != nil && w.def.ID() == defID {
				found = append(found, w)
			}
		}
	}

	for _, ws := range ls.scopeHandlers {
		for _, w := range ws {
			if w.def != nil && w.def.ID() == defID {
				found = append(found, w)
			}
		}
	}

	return found
}

// applyHandlerFire fires the Event Sub-Process whose watch the hub has called. Loop
// goroutine only.
func (ls *loopState) applyHandlerFire(ctx context.Context, ev trackEvent) {
	if isMessage(ev.eDef) {
		ls.fireMessage(ctx, ev.eDef)

		return
	}

	ls.fireScopeHandler(ctx, ev)
}

// fireMessage fires the one watch that a message is for (ADR-006, §2.9.2). The hub brings
// the message to each of them, so the copies after the first are dropped. A message of
// another conversation fires none (ADR-016, §2.4). Loop goroutine only.
func (ls *loopState) fireMessage(ctx context.Context, eDef flow.EventDefinition) {
	id := eDef.ID()
	if ls.stopping || ls.served[id] == eDef {
		return
	}

	// the broker has given the message away, so a wait that has come after it gets it too
	w := ls.addressee(ctx, eDef, ls.watchesFor(id))
	if w == nil {
		return
	}

	ls.served[id] = eDef

	if ls.inst.corr.validateAndAssociate(ctx, eDef) {
		return
	}

	w.fire(ctx, ls, eDef)
}

// addressee picks of the armed watches the one that a message is for: the only one without
// a key, or of those with the key of the message the one with the lowest ordinals
// (ADR-006, §2.9.3). Two events with one definition may have keys of their own. nil if no
// watch waits for it.
func (ls *loopState) addressee(
	ctx context.Context, eDef flow.EventDefinition, armed []messageWatch,
) messageWatch {
	if len(armed) == 0 {
		return nil
	}

	var first messageWatch

	values := map[string]string{}

	for _, w := range armed {
		a := w.address()
		if a.key.name == "" {
			return w
		}

		if _, known := values[a.key.name]; !known {
			// "" is the key of no iteration (iterationKeyAt)
			values[a.key.name], _ = ls.inst.corr.deriveNamed(ctx, eDef, a.key.name)
		}

		if a.key.value == values[a.key.name] && (first == nil ||
			slices.Compare(a.ords, first.address().ords) < 0) {
			first = w
		}
	}

	if first == nil {
		ls.inst.Logger().Debug("no iteration waits for the message",
			observability.AttrInstanceID, ls.inst.ID(),
			observability.AttrEventDefinitionID, eDef.ID())
	}

	return first
}

// bindBoundaryItem writes what the trigger of a boundary event carries into the scope of
// the activity it guards, through the outputs and the associations of the event, before
// a token leaves by the boundary (ADR-006, §2.9.1). It gives what has changed, for
// dataChanged. Loop goroutine only.
func (ls *loopState) bindBoundaryItem(
	ctx context.Context, host *track, node flow.Node, eDef flow.EventDefinition,
) ([]data.Change, error) {
	src, ok := node.(exec.NodeDataProducer)
	if !ok || eDef == nil {
		return nil, nil
	}

	item := msgflow.CaptureItem(eDef)
	if item == nil {
		return nil, nil
	}

	f, err := ls.inst.sc.openFrameAt(host.ID(), node.ID(), host.scopePath)
	if err != nil {
		return nil, err
	}

	f.SetReceived(item)

	if err = src.UploadData(ctx, f); err != nil {
		f.Discard()

		return nil, err
	}

	return f.Commit()
}

// iterationKeyAt evaluates the iteration correlation that node declares over the scope at
// path and the data that an iteration has of its own (ADR-006, §2.9.3). A node that
// declares none yields ("", ""). t is the track that waits, nil if none does.
func (inst *Instance) iterationKeyAt(
	t *track, local []data.Data, node flow.Node, path scope.DataPath,
) (string, string, error) {
	ic, ok := node.(interface {
		IterationCorrelation() (string, data.FormalExpression)
	})
	if !ok {
		return "", "", nil
	}

	keyName, expr := ic.IterationCorrelation()
	if expr == nil {
		return "", "", nil
	}

	frame, err := inst.sc.openFrameAt("iter-corr", node.ID(), path)
	if err != nil {
		return "", "", err
	}
	defer frame.Discard()

	err = bindIterationLocals(frame, local)
	if err != nil {
		return "", "", err
	}

	ctx := inst.waitContext(t)

	v, err := inst.ExpressionEngine().Evaluate(
		ctx, expr, newExecEnv(inst, frame, t))
	if err != nil {
		return "", "", errs.New(
			errs.M("iteration correlation of %q failed", node.Name()),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	// Printed, a missing key would be "<nil>" and an empty list "[]", and all
	// iterations without a key would correlate with each other.
	key, ok := msgflow.KeyPart(ctx, v)
	if !ok {
		return "", "", errs.New(
			errs.M("iteration correlation of %q gave no scalar key", node.Name()),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrNodeID, node.ID()))
	}

	return keyName, key, nil
}

// waitContext is the context that a cancellation of what waits ends: that of the track, or
// of the instance if a watch waits or the track doesn't run yet. An instance that is being
// made has none.
func (inst *Instance) waitContext(t *track) context.Context {
	switch {
	case t != nil && t.ctx != nil:
		return t.ctx

	case inst.ctx != nil:
		return inst.ctx
	}

	return context.Background()
}
