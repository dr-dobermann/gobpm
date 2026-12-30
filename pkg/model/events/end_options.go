package events

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

type (
	endOption func(*endConfig) error

	endConfig struct {
		props    map[string]*data.Property
		name     string
		baseOpts []options.Option
		defs     []flow.EventDefinition
	}
)

// -------------- eventConfig interface ----------------------------------------

// eventType implements eventConfig interface.
func (ec *endConfig) eventType() eventConfigType {
	return throwEventConfig
}

// -------------------- options.Option interface -------------------------------

// Option marks endOption as an options.Option; newEndEvent applies it by
// calling the func directly after its type-switch matches.
func (endOption) Option() {}

// IsNil reports whether the endOption is a nil function.
func (o endOption) IsNil() bool {
	return o == nil
}

// ------------------------ options.Configurator interface ---------------------

// Validate checks if endConfig is consistent and implements
// options.Confugurator interface.
func (ec *endConfig) Validate() error {
	ers := []error{}

	// check event definitions to comply with StartEvent triggers.
	for _, d := range ec.defs {
		if !endTriggers.Has(d.Type()) {
			ers = append(ers,
				fmt.Errorf("%q trigger isn't allowed for EndEvent",
					d.Type()))
		}
	}

	if len(ers) > 0 {
		return errors.Join(ers...)
	}

	return nil
}

// ---------------- data.PropertyConfigurator interface ------------------------

// AddProperty adds non-empty property in startConfig.
// if there aleready exists the property with same id it will be overwritten.
func (ec *endConfig) AddProperty(prop *data.Property) error {
	if prop == nil {
		return errs.New(
			errs.M("property couldn't be empty"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	ec.props[prop.ID()] = prop

	return nil
}

// -----------------------------------------------------------------------------

// endEvent builds an EndEvent from the endConfig.
func (ec *endConfig) endEvent() (*EndEvent, error) {
	te, err := newThrowEvent(
		ec.name,
		map2slice(ec.props),
		ec.defs,
		ec.baseOpts...)
	if err != nil {
		return nil, err
	}

	return &EndEvent{
		throwEvent: *te,
	}, nil
}

// WithTerminateTrigger adds TerminateEventDefinition into the endConfig.
func WithTerminateTrigger(
	ted *TerminateEventDefinition,
) options.Option {
	f := func(cfg *endConfig) error {
		if ted == nil {
			return errs.New(
				errs.M("empty terminate definition isn't allowed"),
				errs.C(errorClass, errs.InvalidParameter))
		}

		cfg.defs = append(cfg.defs, ted)

		return nil
	}

	return endOption(f)
}

// --------------------- eventOptions ------------------------------------------

// setCancel implements cancelAdder interface.
func (ec *endConfig) setCancel(ced *CancelEventDefinition) error {
	ec.defs = append(ec.defs, ced)

	return nil
}

// setCompensation implements compensationAdder interface.
func (ec *endConfig) setCompensation(ced *CompensationEventDefinition) error {
	ec.defs = append(ec.defs, ced)

	return nil
}

// setError implements errorAdder interface.
//
// An End Event throws its error, so it needs a code (ADR-006, §2.6).
func (ec *endConfig) setError(eed *ErrorEventDefinition) error {
	if strings.TrimSpace(eed.ErrorCode()) == "" {
		return errs.New(
			errs.M("NewEndEvent: the error of end event %q has no code", ec.name),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	ec.defs = append(ec.defs, eed)

	return nil
}

// setEscalation implements escalationAdder interface.
func (ec *endConfig) setEscalation(eed *EscalationEventDefinition) error {
	ec.defs = append(ec.defs, eed)

	return nil
}

// setMessage implements messageAdder for the endConfig. The message
// payload's data input is declared by newThrowEvent from the definition,
// with every other item-bearing trigger's (BPMN §10.4.1).
func (ec *endConfig) setMessage(med *MessageEventDefinition) error {
	ec.defs = append(ec.defs, med)

	return nil
}

// setSignal implements signalAdder interface.
func (ec *endConfig) setSignal(sed *SignalEventDefinition) error {
	ec.defs = append(ec.defs, sed)

	return nil
}

// setCondition implements conditionAdder solely to REJECT a Conditional
// trigger: an End Event throws a result and cannot carry a catch-only
// Conditional trigger (ADR-006, §2.7). Implementing the interface turns the
// attempt into a clear, intentional rejection at configuration building instead
// of the leaky "cfg doesn't implement conditionAdder" type-cast error.
func (ec *endConfig) setCondition(_ *ConditionalEventDefinition) error {
	return errs.New(
		errs.M("an End Event cannot carry a Conditional trigger; "+
			"End Events throw only result definitions (BPMN §13.5.6)"),
		errs.C(errorClass, errs.InvalidParameter))
}

// setTimer implements timerAdder solely to REJECT a Timer trigger: a Timer is a
// catch-only trigger, never an End Event result (BPMN §13.5.6). See
// setCondition for why the rejection lives here.
func (ec *endConfig) setTimer(_ *TimerEventDefinition) error {
	return errs.New(
		errs.M("an End Event cannot carry a Timer trigger; "+
			"End Events throw only result definitions (BPMN §13.5.6)"),
		errs.C(errorClass, errs.InvalidParameter))
}
