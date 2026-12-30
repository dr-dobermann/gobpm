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

// WaitMoved implements eventproc.InstanceWait, as messageWait does.
func (a *messageAddress) WaitMoved() {}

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
	// fire runs the event with the message that has come.
	fire(ctx context.Context, ls *loopState, eDef flow.EventDefinition)
	// spent says that the event can't run any more, because another one has interrupted
	// its scope (ADR-023, §2.10).
	spent(ls *loopState) bool
}

func (w *boundaryWatch) definition() flow.EventDefinition { return w.def }

func (w *scopeHandlerWatch) definition() flow.EventDefinition { return w.def }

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

func (w *boundaryWatch) spent(ls *loopState) bool {
	if !w.boundary.CancelActivity() {
		return false
	}

	child, composite := ls.hostChildScope(w.host)

	return composite && ls.scopeInterrupted[child]
}

func (w *scopeHandlerWatch) spent(ls *loopState) bool {
	return w.interrupting && ls.scopeInterrupted[w.path]
}

// isMessage reports whether the definition is that of a message.
func isMessage(d flow.EventDefinition) bool {
	return d != nil && d.Type() == flow.TriggerMessage
}

// addressWatch gives a watch over the scope at path its address, before it is armed. A
// second watch for one definition needs a key, as the first one does: without it nothing
// says whose message it is (ADR-006, §2.9.3). Loop goroutine only.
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
		if o != w && (name == "" || o.address().key.name == "") {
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
		if ls.fireMessage(ctx, ev.eDef) {
			ev.taken()
		}

		return
	}

	ls.fireScopeHandler(ctx, ev)
}

// fireMessage fires the one watch that a message is for (ADR-006, §2.9.2). The hub brings
// the message to each of them, so the copies after the first are dropped. A message of
// another conversation, or for no iteration that waits, fires none (ADR-016, §2.4). It
// reports false if no watch waits for the message at all, and then it goes back to the
// broker (ADR-006, §2.4). Loop goroutine only.
func (ls *loopState) fireMessage(ctx context.Context, eDef flow.EventDefinition) bool {
	id := eDef.ID()
	if ls.served[id] == eDef {
		return true
	}

	if ls.stopping {
		return false
	}

	armed := slices.DeleteFunc(ls.watchesFor(id), func(w messageWatch) bool {
		return w.spent(ls)
	})
	if len(armed) == 0 {
		return false
	}

	w := ls.addressee(ctx, armed, eDef)
	if w == nil {
		return true
	}

	ls.served[id] = eDef

	if ls.inst.corr.validateAndAssociate(ctx, eDef) {
		return true
	}

	w.fire(ctx, ls, eDef)

	return true
}

// addressee picks the watch that a message is for: the only one without a key, or of
// those with the key of the message the one with the lowest ordinals (ADR-006, §2.9.3).
// All watches of a definition stand at one event, so they have one key. nil if no watch
// waits for it.
func (ls *loopState) addressee(
	ctx context.Context, armed []messageWatch, eDef flow.EventDefinition,
) messageWatch {
	name := armed[0].address().key.name
	if name == "" {
		return armed[0]
	}

	value, ok := ls.inst.corr.deriveNamed(ctx, eDef, name)

	var first messageWatch

	for _, w := range armed {
		if ok && w.address().key.value == value && (first == nil ||
			slices.Compare(w.address().ords, first.address().ords) < 0) {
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
// a token leaves by the boundary (ADR-006, §2.9.1). Loop goroutine only.
func (ls *loopState) bindBoundaryItem(
	ctx context.Context, host *track, node flow.Node, eDef flow.EventDefinition,
) error {
	src, ok := node.(exec.NodeDataProducer)
	if !ok || eDef == nil {
		return nil
	}

	item := msgflow.CaptureItem(eDef)
	if item == nil {
		return nil
	}

	f, err := ls.inst.sc.openFrameAt(host.ID(), node.ID(), host.scopePath)
	if err != nil {
		return err
	}

	f.SetReceived(item)

	if err = src.UploadData(ctx, f); err != nil {
		f.Discard()

		return err
	}

	_, err = f.Commit()

	return err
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

	v, err := inst.ExpressionEngine().Evaluate(
		context.Background(), expr, newExecEnv(inst, frame, t))
	if err != nil {
		return "", "", errs.New(
			errs.M("iteration correlation of %q failed", node.Name()),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	// Printed, a missing key would be "<nil>" and an empty list "[]", and all
	// iterations without a key would correlate with each other.
	key, ok := msgflow.KeyPart(context.Background(), v)
	if !ok {
		return "", "", errs.New(
			errs.M("iteration correlation of %q gave no scalar key", node.Name()),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrNodeID, node.ID()))
	}

	return keyName, key, nil
}
