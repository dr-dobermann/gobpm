package events

import (
	"errors"
	"fmt"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

type (
	startOption func(*startConfig) error

	startConfig struct {
		props          []*data.Property
		correlationKey *bpmncommon.CorrelationKey
		name           string
		baseOpts       []options.Option
		defs           []flow.EventDefinition
		parallel       bool
		interrurpting  bool
	}
)

// correlationKeyOption gives a message event its CorrelationKey: a start event that takes
// a message, or an event that throws one.
type correlationKeyOption struct {
	key *bpmncommon.CorrelationKey
}

// Option marks correlationKeyOption as an options.Option.
func (correlationKeyOption) Option() {}

// IsNil says that the option itself is always there. A nil key is refused by declared.
func (correlationKeyOption) IsNil() bool {
	return false
}

// declared returns the key of the option, or an error if there is none.
func (o correlationKeyOption) declared() (*bpmncommon.CorrelationKey, error) {
	if o.key == nil {
		return nil, errs.New(
			errs.M("WithCorrelationKey: a nil CorrelationKey isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	return o.key, nil
}

// WithCorrelationKey declares the CorrelationKey of a message event (ADR-016, §2.2).
//
// For a message start event the engine derives the key of an incoming message by it, to
// decide whether an instance is created or already exists. An End Event or an
// Intermediate Throw Event stamps the key derived from the payload onto the message it
// sends, as a Send Task does, so that the message reaches the instance of its
// conversation. If the payload has no key, the message goes by its name only.
//
// A nil key is refused, and so is a key on an End Event or an Intermediate
// Throw Event that throws no message.
func WithCorrelationKey(key *bpmncommon.CorrelationKey) options.Option {
	return correlationKeyOption{key: key}
}

// eventType implements eventConfig interface
func (sc *startConfig) eventType() eventConfigType {
	return catchEventConfig
}

// ------------------- options.Option interface --------------------------------

// Option marks startOption as an options.Option; newStartEvent applies it by
// calling the func directly after its type-switch matches.
func (startOption) Option() {}

// IsNil reports whether the startOption is a nil function.
func (o startOption) IsNil() bool {
	return o == nil
}

// ------------------ data.PropertyConfigurator interface ----------------------

// AddProperty adds non-empty property in startConfig.
// if there aleready exists the property with same id it will be overwritten and
// keeps its place.
func (sc *startConfig) AddProperty(prop *data.Property) error {
	if prop == nil {
		return errs.New(
			errs.M("property couldn't be empty"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	sc.props = setProperty(sc.props, prop)

	return nil
}

// ------------------------ options.Configurator interface ---------------------

// validate checks if startConfig is consistent.
func (sc *startConfig) Validate() error {
	ers := []error{}

	// check event definitions to comply with StartEvent triggers.
	for _, d := range sc.defs {
		if !startTriggers.Has(d.Type()) {
			ers = append(ers,
				fmt.Errorf("%q trigger isn't allowed for StartEvent",
					d.Type()))
		}
	}

	if len(ers) > 0 {
		return errors.Join(ers...)
	}

	return nil
}

// -----------------------------------------------------------------------------

// startEvent creates a new StartEvent from startConfig.
func (sc *startConfig) startEvent() (*StartEvent, error) {
	ce, err := newCatchEvent(
		sc.name,
		sc.props,
		sc.defs,
		sc.parallel,
		sc.baseOpts...)
	if err != nil {
		return nil, err
	}

	return &StartEvent{
		catchEvent:     *ce,
		correlationKey: sc.correlationKey,
		interrupting:   sc.interrurpting,
	}, nil
}

// WithParallel sets parallel flag in startConfig.
func WithParallel() options.Option {
	f := func(cfg *startConfig) error {
		cfg.parallel = true

		return nil
	}

	return startOption(f)
}

// WithInterrupting marks an event sub-process Start Event as interrupting —
// the default (BPMN §13.5.4), so this option is explicit documentation; use
// WithNonInterrupting for the other variant.
func WithInterrupting() options.Option {
	f := func(cfg *startConfig) error {
		cfg.interrurpting = true

		return nil
	}

	return startOption(f)
}

// WithNonInterrupting marks an event sub-process Start Event as
// non-interrupting: the handler runs concurrently with the parent rather than
// canceling its scope (ADR-023, §2.10). Interrupting is the default; this
// flips it. (Error starts are always interrupting, so this must not be used
// with an Error trigger.)
func WithNonInterrupting() options.Option {
	f := func(cfg *startConfig) error {
		cfg.interrurpting = false

		return nil
	}

	return startOption(f)
}

// ----------------- eventOptions ----------------------------------------------

// setCompensation implements compensationAdder interface.
func (sc *startConfig) setCompensation(
	ced *CompensationEventDefinition,
) error {
	sc.defs = append(sc.defs, ced)

	return nil
}

// setCondition implements conditionAdder interface.
func (sc *startConfig) setCondition(ced *ConditionalEventDefinition) error {
	sc.defs = append(sc.defs, ced)

	return nil
}

// setError implements errorAdder interface.
func (sc *startConfig) setError(
	eed *ErrorEventDefinition,
) error {
	sc.defs = append(sc.defs, eed)

	return nil
}

// setEscalation implements escalationAdder interface.
func (sc *startConfig) setEscalation(
	eed *EscalationEventDefinition,
) error {
	sc.defs = append(sc.defs, eed)

	return nil
}

// setMessage implements messageAdder interface. The message payload's data
// output is declared by newCatchEvent from the definition, with every other
// item-bearing trigger's (BPMN §10.4.1).
func (sc *startConfig) setMessage(med *MessageEventDefinition) error {
	sc.defs = append(sc.defs, med)

	return nil
}

// setSignal implements signalAdder interface.
func (sc *startConfig) setSignal(sed *SignalEventDefinition) error {
	sc.defs = append(sc.defs, sed)

	return nil
}

// setTimer implements timerAdder interface.
func (sc *startConfig) setTimer(ted *TimerEventDefinition) error {
	sc.defs = append(sc.defs, ted)

	return nil
}

// setCancel implements cancelAdder solely to REJECT a Cancel trigger: Cancel is
// an End Event trigger (Transaction abort), never a Start Event trigger.
// Implementing the interface turns the attempt into a clear INVALID_PARAMETER
// error at configuration building instead of the leaky "cfg doesn't implement
// cancelAdder" type-cast error (mirrors endConfig's catch-trigger rejections).
func (sc *startConfig) setCancel(_ *CancelEventDefinition) error {
	return errs.New(
		errs.M("a Start Event cannot carry a Cancel trigger; "+
			"Cancel is an End Event trigger (Transaction abort)"),
		errs.C(errorClass, errs.InvalidParameter))
}
