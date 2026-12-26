package foundation

import (
	"reflect"
	"strings"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

const (
	defaultDocFormat = "text/plain"
)

type (
	// BaseObject interface combines Identifyer and Documentator interfaces.
	BaseObject interface {
		Identifyer
		Documentator
	}
	// Identifyer interface provides ID functionality for BPMN elements.
	Identifyer interface {
		ID() string
	}

	// Documentator interface provides documentation functionality for BPMN elements.
	Documentator interface {
		Docs() []*Documentation
	}

	// Namer interface provides naming functionality for BPMN elements.
	Namer interface {
		Name() string
	}
)

// *****************************************************************************

// Documentation represents BPMN element documentation.
// All BPMN elements that inherit from the BaseElement will have the capability,
// through the Documentation element, to have one (1) or more text descriptions
// of that element.
type Documentation struct {
	// This attribute is used to capture the text descriptions of a
	// BPMN element.
	text string

	// This attribute identifies the format of the text. It MUST follow
	// the mime-type format. The default is "text/plain".
	format string
}

// newDoc creates new Documentation item.
// First param is a Documentation text and the second is the format.
// If no format is given then text/plain is used.
func newDoc(text, format string) *Documentation {
	// set format
	format = strings.Trim(format, " ")
	if format == "" {
		format = defaultDocFormat
	}

	return &Documentation{
		text:   text,
		format: format,
	}
}

// Text returns Documentation text.
func (d Documentation) Text() string {
	return d.text
}

// Format returns Documentation format.
func (d Documentation) Format() string {
	return d.format
}

// *****************************************************************************

// BaseElement is the abstract super class for most BPMN elements.
// It provides the attributes id and docs, which other
// elements will inherit.
type BaseElement struct {
	// This attribute is used to uniquely identify BPMN elements. The id is
	// REQUIRED if this element is referenced or intended to be referenced by
	// something else. If the element is not currently referenced and is never
	// intended to be referenced, the id MAY be omitted.
	id string

	// This attribute is used to annotate the BPMN element, such as descriptions
	// and other documentation.
	docs []*Documentation
}

// NewBaseElement creates a new BaseElement with given id
// if id is empty, then new UUID is generated.
func NewBaseElement(opts ...options.Option) (*BaseElement, error) {
	if err := options.CheckNil("foundation.NewBaseElement", opts...); err != nil {
		return nil, err
	}

	bc := baseConfig{
		id:   GenerateID(),
		docs: []*Documentation{},
	}

	for _, opt := range opts {
		switch o := opt.(type) {
		case BaseOption:
			if err := o(&bc); err != nil {
				return nil, err
			}

		default:
			// Base-layer catch-all: an option that leaked past a
			// constructor without a category-(b) guard is rejected here
			// (replaces the type-assertion BaseOption.Apply used to make).
			return nil, errs.New(
				errs.M("invalid base option type"),
				errs.C(errorClass, errs.InvalidParameter, errs.TypeCastingError),
				errs.D("option_type", reflect.TypeOf(o).String()))
		}
	}

	return bc.baseElement(), nil
}

// EmptyBaseElement returns a BaseElement carrying a freshly generated ID and no
// documentation.
//
// It is total: NewBaseElement's only error source is the loop that applies its
// options, so the no-option path can never fail. Expressing that path as its own
// function lets production code build an anonymous BaseElement without a
// panicking constructor — MustBaseElement stays for tests and examples, which is
// what a Must* twin is for.
func EmptyBaseElement() BaseElement {
	bc := baseConfig{
		id:   GenerateID(),
		docs: []*Documentation{},
	}

	return *bc.baseElement()
}

// MustBaseElement tries to create a new BaseElement and returns its pointer
// on success or error on failure.
func MustBaseElement(opts ...options.Option) *BaseElement {
	be, err := NewBaseElement(opts...)
	if err != nil {
		errs.Panic(err)
	}

	return be
}

// ID returns the BaseElement ID.
func (be *BaseElement) ID() string {
	return be.id
}

// Docs returns the copy of BaseElement documentation.
func (be *BaseElement) Docs() []*Documentation {
	return append([]*Documentation{}, be.docs...)
}
