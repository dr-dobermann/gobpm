package activities

import (
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// What each kind of node expects to be delivered, for the text of an error.
const (
	userTaskDelivery = "a task-completion"
	workerDelivery   = "a worker-outcome"
	callDelivery     = "a call-outcome"
)

// deliveryOf returns what was delivered to the execution that runs n, false if nothing
// was; expected names the kind of delivery in an error. An environment that can't carry
// a delivery is an error: the result would be lost without a word.
func deliveryOf[T eventPointer](
	n flow.Node, re renv.RuntimeEnvironment, expected string,
) (T, bool, error) {
	var none T

	dc, ok := re.(exec.DeliveryCarrier)
	if !ok {
		return none, false,
			errs.New(
				errs.M("the runtime environment of %q carries no delivery "+
					"(no Delivery), so its result would be lost", n.Name()),
				errs.C(errorClass, errs.InvalidObject),
				errs.D(observability.AttrNodeID, n.ID()))
	}

	eDef := dc.Delivery()
	if eDef == nil {
		return none, false, nil
	}

	d, err := deliveredAs[T](n, eDef, expected)
	if err != nil {
		return none, false, err
	}

	return d, true, nil
}

// eventPointer is a kind of delivery: a pointer type, so a nil one can be told.
type eventPointer interface {
	comparable
	flow.EventDefinition
}

// deliveredAs returns eDef as the kind of delivery that n takes; expected names it in
// the error. A nil pointer of that kind is an error too: it carries no outcome.
func deliveredAs[T eventPointer](
	n flow.Node, eDef flow.EventDefinition, expected string,
) (T, error) {
	var none T

	d, ok := eDef.(T)
	if ok && d != none {
		return d, nil
	}

	if ok {
		return none, errs.New(
			errs.M("%q expects %s event, a nil one isn't allowed", n.Name(), expected),
			errs.C(errorClass, errs.EmptyNotAllowed),
			errs.D(observability.AttrNodeID, n.ID()))
	}

	details := []errs.Option{
		errs.M("%q expects %s event", n.Name(), expected),
		errs.C(errorClass, errs.TypeCastingError),
		errs.D(observability.AttrNodeID, n.ID()),
	}

	if eDef != nil {
		details = append(details,
			errs.D(observability.AttrEventDefinitionType, string(eDef.Type())))
	}

	return none, errs.New(details...)
}
