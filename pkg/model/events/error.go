package events

import (
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

// ErrorEventDefinition represents an error event definition. One without an Error catches
// any BPMN error (ADR-006, §2.6).
type ErrorEventDefinition struct {
	err *bpmncommon.Error
	definition
}

// Compile-time conformance: CloneEventDefinition must match flow.EventDefCloner,
// else the throw-path clone-with-data step silently no-ops.
var (
	_ flow.EventDefinition = (*ErrorEventDefinition)(nil)
	_ flow.EventDefCloner  = (*ErrorEventDefinition)(nil)
)

// NewErrorEventDefinition creates a definition that names its Error. If the Error has no
// code, a catching event takes any BPMN error; NewAnyErrorEventDefinition says the same
// without an Error.
func NewErrorEventDefinition(
	cErr *bpmncommon.Error,
	baseOpts ...options.Option,
) (*ErrorEventDefinition, error) {
	if cErr == nil {
		return nil,
			errs.New(
				errs.M("empty error object isn't allowed"),
				errs.C(errorClass, errs.BulidingFailed))
	}

	d, err := newDefinition(baseOpts...)
	if err != nil {
		return nil, err
	}

	return &ErrorEventDefinition{
		definition: *d,
		err:        cErr,
	}, nil
}

// NewAnyErrorEventDefinition creates a definition for an event that catches any BPMN error,
// whatever its code (ADR-006, §2.6). An End Event can't throw it.
func NewAnyErrorEventDefinition(
	baseOpts ...options.Option,
) (*ErrorEventDefinition, error) {
	d, err := newDefinition(baseOpts...)
	if err != nil {
		return nil, err
	}

	return &ErrorEventDefinition{definition: *d}, nil
}

// Error returns the Error of the definition, or nil if it catches any error.
func (eed *ErrorEventDefinition) Error() *bpmncommon.Error {
	return eed.err
}

// ErrorCode returns the code of the Error, or an empty string if the definition catches any
// error.
func (eed *ErrorEventDefinition) ErrorCode() string {
	if eed.err == nil {
		return ""
	}

	return eed.err.ErrorCode()
}

// structure returns the item definition of the Error, or nil.
func (eed *ErrorEventDefinition) structure() *data.ItemDefinition {
	if eed.err == nil {
		return nil
	}

	return eed.err.Structure()
}

// ---------------- flow.EventDefinition interface -----------------------------

// Type implements the Definition interface.
func (*ErrorEventDefinition) Type() flow.EventTrigger {
	return flow.TriggerError
}

// CheckItemDefinition check if definition is related with
// data.ItemDefinition with iDefId Id.
func (eed *ErrorEventDefinition) CheckItemDefinition(iDefID string) bool {
	str := eed.structure()

	return str != nil && str.ID() == iDefID
}

// GetItemsList returns a list of data.ItemDefinition the EventDefinition
// is based on.
// If EventDefinition isn't based on any data.ItemDefinition, empty list
// will be returned.
func (eed *ErrorEventDefinition) GetItemsList() []*data.ItemDefinition {
	str := eed.structure()
	if str == nil {
		return []*data.ItemDefinition{}
	}

	return []*data.ItemDefinition{str}
}

// CloneEventDefinition clones EventDefinition with dedicated data.ItemDefinition
// list. It satisfies flow.EventDefCloner (a method of another name would not
// satisfy the interface).
func (eed *ErrorEventDefinition) CloneEventDefinition(
	evtData []data.Data,
) (flow.EventDefinition, error) {
	var iDef *data.ItemDefinition

	if len(evtData) != 0 {
		d := evtData[0]

		if id := d.ItemDefinition().ID(); !eed.CheckItemDefinition(id) {
			return nil,
				errs.New(
					errs.M("the error definition %q has no item definition %q",
						eed.ID(), id),
					errs.C(errorClass, errs.InvalidParameter))
		}

		iDef = d.ItemDefinition()
	}

	if eed.err == nil {
		return NewAnyErrorEventDefinition(foundation.WithID(eed.ID()))
	}

	e, err := bpmncommon.NewError(
		eed.err.Name(),
		eed.err.ErrorCode(),
		iDef,
		foundation.WithID(eed.err.ID()))
	if err != nil {
		return nil,
			errs.New(
				errs.M("couldn't clone Error %q[%s]",
					eed.err.Name(), eed.err.ID()),
				errs.C(errorClass, errs.BulidingFailed),
				errs.E(err))
	}

	need, err := NewErrorEventDefinition(
		e, foundation.WithID(eed.ID()))
	if err != nil {
		return nil,
			errs.New(
				errs.M("cloning failed for ErrorEventDefinition #%s",
					eed.ID()),
				errs.C(errorClass, errs.BulidingFailed),
				errs.E(err))
	}

	return need, nil
}

// -----------------------------------------------------------------------------
