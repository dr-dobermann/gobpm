package events

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/dr-dobermann/gobpm/pkg/set"
)

var endTriggers = set.New(
	flow.TriggerCancel,
	flow.TriggerCompensation,
	flow.TriggerError,
	flow.TriggerEscalation,
	flow.TriggerMessage,
	flow.TriggerSignal,
	flow.TriggerTerminate,
)

// EndEvent represents a BPMN end event.
type EndEvent struct {
	throwEvent
}

// NewEndEvent creates a new EndEvent and returns its pointer on success
// or error on failure.
//
// Available options are:
//   - foundation.WithID
//   - foundation.WithDoc
//   - data.WithProperties
//   - events.WithTerminateTrigger
//   - events.WithCancelTrigger
//   - events.WithCompensationTrigger
//   - events.WithErrorTrigger
//   - events.WithEscalationTrigger
//   - events.WithMessageTrigger
//   - events.WithSignalTrigger
//   - events.WithDataInputs (the parameters the input associations fill, one
//     per item-bearing trigger, in trigger order — ADR-040, §2.7)
func NewEndEvent(
	name string,
	endEventOptions ...options.Option,
) (*EndEvent, error) {
	if err := options.CheckNil("events.NewEndEvent", endEventOptions...); err != nil {
		return nil, err
	}

	ec := endConfig{
		name:     name,
		props:    map[string]*data.Property{},
		baseOpts: []options.Option{},
		defs:     []flow.EventDefinition{},
	}

	ee := []error{}

	for _, opt := range endEventOptions {
		switch so := opt.(type) {
		case foundation.BaseOption, ThrowOption, correlationKeyOption:
			// a ThrowOption applies to the built throw event, after its
			// payload parameters exist — newThrowEvent's job
			ec.baseOpts = append(ec.baseOpts, opt)

		case endOption:
			if err := so(&ec); err != nil {
				ee = append(ee, err)
			}

		case EventOption: // *endConfig implements eventConfig
			if err := so(&ec); err != nil {
				ee = append(ee, err)
			}

		case data.PropertyOption: // *endConfig implements data.PropertyAdder
			if err := so(&ec); err != nil {
				ee = append(ee, err)
			}

		default:
			ee = append(ee, fmt.Errorf("inappropriate option type: %s",
				reflect.TypeOf(so).Name()))
		}
	}

	if err := ec.Validate(); err != nil {
		ee = append(ee, err)
	}

	if len(ee) > 0 {
		return nil, errors.Join(ee...)
	}

	return ec.endEvent()
}

// ------------------ flow.Node interface --------------------------------------

// Node returns the EndEvent as a flow node.
func (ee *EndEvent) Node() flow.Node {
	return ee
}

// Clone returns a per-instance copy of the EndEvent: the embedded throwEvent is
// cloned (config shared by reference, fresh Event shell, zero dataPath, empty
// flows, no container).
func (ee *EndEvent) Clone() (flow.Node, error) {
	te, err := ee.clone()
	if err != nil {
		return nil, err
	}

	return &EndEvent{
		throwEvent: te,
	}, nil
}

// ------------------ flow.EventNode interface ---------------------------------

// EventClass returns the event class for EndEvent.
func (ee *EndEvent) EventClass() flow.EventClass {
	return flow.EndEventClass
}

// ------------------ flow.SequenceTarget interface ----------------------------

// AcceptIncomingFlow checks if the EndEvent accepts incoming sequence flow sf.
func (ee *EndEvent) AcceptIncomingFlow(_ *flow.SequenceFlow) error {
	// EndEvent has no restrictions on incoming sequence flows
	return nil
}

// ----------------- exec.NodeExecutor interface -------------------------------

// Exec runs the EndEvent.
//
// All events defined for the EndEvent should be thrown out or EndEvent
// execution failed.
func (ee *EndEvent) Exec(
	ctx context.Context,
	re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	// A Terminate End Event abnormally terminates the whole instance and performs NO
	// other end-event behavior (ADR-006, §2.2): no definition is emitted, no error is
	// raised. Checked first, so Terminate wins over a co-located Error trigger.
	for _, ed := range ee.definitions {
		if _, ok := ed.(*TerminateEventDefinition); ok {
			re.Terminate()

			return []*flow.SequenceFlow{}, nil
		}
	}

	// A Cancel End Event aborts the enclosing Transaction Sub-Process
	// and performs NO other end-event behavior (ADR-028, §2.3): like
	// Terminate it is checked before the emit loop and emits no definition. Model
	// validation guarantees a Cancel End Event lies only inside a Transaction, so
	// re.Cancel always resolves to a Transaction to abort.
	for _, ed := range ee.definitions {
		if _, ok := ed.(*CancelEventDefinition); ok {
			re.Cancel()

			return []*flow.SequenceFlow{}, nil
		}
	}

	// An Error End Event throws its error (ADR-006, §2.6): the track fails with the
	// errorCode, an enclosing scope may catch it, and an uncaught one fails the
	// instance. The error definition itself is not propagated through the event bus;
	// any co-located non-error definitions still emit before the throw.
	var errCode string

	ers := []error{}

	for _, ed := range ee.definitions {
		if eed, ok := ed.(*ErrorEventDefinition); ok {
			errCode = eed.Error().ErrorCode()

			continue
		}

		if err := ee.emitDefinition(ctx, re, ed); err != nil {
			ers = append(ers, err)
		}
	}

	if len(ers) != 0 {
		return nil,
			errs.New(
				errs.M("event emitting failed for EndEvent %q[%s]",
					ee.Name(), ee.ID()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(errors.Join(ers...)))
	}

	// finding an error definition, throw the error: the track fails, and an
	// enclosing scope may catch it.
	if errCode != "" {
		return nil, &BpmnError{Code: errCode}
	}

	return []*flow.SequenceFlow{}, nil
}

// -----------------------------------------------------------------------------

// interfaces check
var (
	_ flow.Node             = (*EndEvent)(nil)
	_ flow.EventNode        = (*EndEvent)(nil)
	_ flow.SequenceTarget   = (*EndEvent)(nil)
	_ exec.NodeExecutor     = (*EndEvent)(nil)
	_ exec.NodeDataConsumer = (*EndEvent)(nil)
)
