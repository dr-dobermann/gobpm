package data

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

// ItemKind represents different kinds of BPMN items.
type ItemKind string

const (
	// PhysicalKind represents a physical item kind.
	PhysicalKind ItemKind = "Physical"
	// InformationKind represents an information item kind.
	InformationKind ItemKind = "Information"
)

// Validate checks ic value to comply with ItemKind restriction.
func (ic ItemKind) Validate() error {
	if ic != PhysicalKind && ic != InformationKind {
		return errs.New(
			errs.M("invalid ItemKind: %s", ic),
			errs.C(errorClass, errs.TypeCastingError))
	}

	return nil
}

// BPMN elements, such as DataObjects and Messages, represent items that are
// manipulated, transferred, transformed, or stored during Process flows.
// These items can be either physical items, such as the mechanical part of a
// vehicle, or information items such the catalog of the mechanical parts of a
// vehicle.
// An important characteristics of items in Process is their structure. BPMN
// does not require a particular format for this data structure, but it does
// designate XML Schema as its default. The structure attribute references the
// actual data structure.
// The default format of the data structure for all elements can be specified
// in the Definitions element using the typeLanguage attribute. For example, a
// typeLanguage value of http://www.w3.org/2001/XMLSchema” indicates that the
// data structures using by elements within that Definitions are in the form
// of XML Schema types. If unspecified, the default is XML schema. An Import is
// used to further identify the location of the data structure (if applicable).
// For example, in the case of data structures contributed by an XML schema,
// an Import would be used to specify the file location of that schema.

// ============================================================================
//                             ItemDefinition
// ============================================================================

// ItemDefinition represents a BPMN item definition.
type ItemDefinition struct {
	structure Value
	importRef *foundation.Import
	kind      ItemKind
	foundation.BaseElement
	isCollection bool
}

// NewItemDefinition creates a new ItemDefinition object and returns
// its pointer.
//
// Available options:
//   - data.WithKind - sets ItemDefinition kind. If not set InformationKind is used.
//   - data.WithImport
//   - foundation.WithID
//   - foundation.WithDoc
func NewItemDefinition(
	value Value,
	opts ...options.Option,
) (*ItemDefinition, error) {
	if err := options.CheckNil("data.NewItemDefinition", opts...); err != nil {
		return nil, err
	}

	cfg := itemConfig{
		baseOptions: []options.Option{},
		kind:        InformationKind,
		str:         value,
		collection:  false,
	}

	// check if value is a collection
	if value != nil {
		_, ok := value.(Collection)
		cfg.collection = ok
	}

	for _, opt := range opts {
		switch o := opt.(type) {
		case foundation.BaseOption:
			cfg.baseOptions = append(cfg.baseOptions, opt)

		case itemOption:
			if err := o(&cfg); err != nil {
				return nil, err
			}

		default:
			return nil,
				errs.New(
					errs.M("invalid option type: %s", reflect.TypeOf(o).String()),
					errs.C(errorClass, errs.InvalidObject))
		}
	}

	return cfg.itemDef()
}

// MustItemDefinition tries to create a new ItemDefinition and returns its
// pointer on success or fires panic on error.
func MustItemDefinition(value Value, opts ...options.Option) *ItemDefinition {
	iDef, err := NewItemDefinition(value, opts...)
	if err != nil {
		errs.Panic(err)
	}

	return iDef
}

// Kind returns kind of the ItemDefinition.
func (idef *ItemDefinition) Kind() ItemKind {
	return idef.kind
}

// Import returns import definition for the ItemDefinition.
func (idef *ItemDefinition) Import() *foundation.Import {
	return idef.importRef
}

// Structure returns the ItemDefinition value.
func (idef *ItemDefinition) Structure() Value {
	return idef.structure
}

// IsCollection returns if the ItemDefinition object is collection.
func (idef *ItemDefinition) IsCollection() bool {
	return idef.isCollection
}

func (idef *ItemDefinition) String() string {
	val := "<nil>"

	if idef.structure != nil {
		val = fmt.Sprint(idef.structure.Get(context.Background()))
	}

	return fmt.Sprintf("Id: %s\nValue: %s\nIsCollection: %t\nKind: %s\n",
		idef.ID(), val, idef.isCollection, idef.kind)
}

// ============================================================================
//                               ItemAwareElemnt
// ============================================================================

// ItemAwareElement is subject to store or convey items during process
// execution. These elements are referenced generally as “item-aware elements.”
// This is similar to the variable construct common to many languages. As with
// variables, these elements have an ItemDefinition.
//
// The data structure these elements hold is specified using an associated
// ItemDefinition. An ItemAwareElement MAY be underspecified, meaning that the
// structure attribute of its ItemDefinition is optional if the modeler does not
// wish to define the structure of the associated data.
//
// The elements in the specification defined as item-aware elements are:
// Data Objects, Data Object References, Data Stores, Properties, DataInputs
// and DataOutputs.
type ItemAwareElement struct {
	subject *ItemDefinition
	// name is an optional human/scope name for the element. When set (e.g. a
	// DataObject names its IAE after itself, SRD-063 FR-5) Name() returns it;
	// otherwise Name() falls back to the ItemDefinition id, as before.
	name      string
	dataState SrcState
	foundation.BaseElement
}

// NewItemAwareElement creates a new DataAwareItem and returns its pointer.
func NewItemAwareElement(
	item *ItemDefinition,
	state *SrcState,
	baseOpts ...options.Option,
) (*ItemAwareElement, error) {
	if item == nil {
		return nil,
			errs.New(
				errs.M("empty item isn't allowed"),
				errs.C(errorClass, errs.InvalidParameter))
	}

	if state == nil {
		if UnavailableDataState == nil {
			return nil,
				errs.New(
					errs.M("default SrcStates are not set.\n"+
						"if you need to use default SrcStates, "+
						"run data.CreateDefaultStates"),
					errs.C(errorClass, errs.BulidingFailed))
		}

		state = UnavailableDataState
	}

	be, err := foundation.NewBaseElement(baseOpts...)
	if err != nil {
		return nil, err
	}

	return &ItemAwareElement{
			BaseElement: *be,
			subject:     item,
			dataState:   *state,
		},
		nil
}

// MustItemAwareElement creates a new ItemAwareElement and returns its pointer
// or panics on failure.
func MustItemAwareElement(
	item *ItemDefinition,
	state *SrcState,
	baseOpts ...options.Option,
) *ItemAwareElement {
	iae, err := NewItemAwareElement(item, state, baseOpts...)
	if err != nil {
		errs.Panic(err.Error())
	}

	return iae
}

// NewIAE tries to create a new ItemAwareElement formed from options.
//
// Available options:
//   - data.WithIDef
//   - data.WithIDefinition
//   - data.WithState
//   - foundation.WithID
//   - foundation.WithDoc
func NewIAE(
	opts ...options.Option,
) (*ItemAwareElement, error) {
	if err := options.CheckNil("data.NewIAE", opts...); err != nil {
		return nil, err
	}

	iaeC := iaeConfig{
		state: UndefinedSrcState,
	}

	ee := []error{}

	for _, o := range opts {
		switch opt := o.(type) {
		case foundation.BaseOption:
			iaeC.baseOpts = append(iaeC.baseOpts, o)

		case IAEOption:
			if err := opt(&iaeC); err != nil {
				ee = append(ee, fmt.Errorf("IAE option applying error: %w", err))
			}

		default:
			return nil, fmt.Errorf("invalid option type: %q",
				reflect.TypeOf(o).String())
		}
	}

	if len(ee) != 0 {
		return nil, errors.Join(ee...)
	}

	return iaeC.newIAE()
}

// State returns a copy of the ItemAwareElement SrcState.
func (iae *ItemAwareElement) State() SrcState {
	return iae.dataState
}

// UpdateState sets new state for the ItemAwareElement.
func (iae *ItemAwareElement) UpdateState(newState *SrcState) error {
	if newState == nil {
		return errs.New(
			errs.M("empty data state"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if iae.subject.structure == nil && newState == ReadyDataState {
		return errs.New(
			errs.M("couldn't set ready state for empty ItemDefitnion structure"),
			errs.C(errorClass, errs.InvalidState))
	}

	iae.dataState = *newState

	return nil
}

// Subject returns internal representeation of the ItemAwareElement.
func (iae *ItemAwareElement) Subject() *ItemDefinition {
	return iae.subject
}

// IsCollection returns flag is the ItemAwareElement collection or not.
func (iae *ItemAwareElement) IsCollection() bool {
	if iae.subject == nil {
		return false
	}

	return iae.subject.isCollection
}

func (iae *ItemAwareElement) String() string {
	return fmt.Sprintf("Id: %s\nState: %s\nValue: %s\n",
		iae.ID(), iae.dataState.name, iae.subject.String())
}

// Clone creates an ItemAwareElement clone if it has non-empty
// ItemDefinition value.
// NOTE: Clone doesn't cloning documentation neither for ItemAwareElement
// nor its ItemDefintion.
func (iae *ItemAwareElement) Clone() (*ItemAwareElement, error) {
	if iae.Value() == nil {
		return nil,
			fmt.Errorf(
				"couldn't clone ItemAwareElement with nil ItemDefinition's value")
	}

	clone, err := NewIAE(
		WithIDefinition(
			iae.subject.structure.Clone(),
			foundation.WithID(iae.subject.ID())),
		WithState(&iae.dataState),
		foundation.WithID(iae.ID()))
	if err != nil {
		return nil, err
	}

	clone.name = iae.name

	return clone, nil
}

// ----------------- data.Data interface --------------------------------------

// Value returns underlaying structure value of the ItemAvareElement.
func (iae *ItemAwareElement) Value() Value {
	if iae.subject == nil {
		return nil
	}

	return iae.subject.structure
}

// ItemDefinition returns the Data's underlaying ItemDefinition.
func (iae *ItemAwareElement) ItemDefinition() *ItemDefinition {
	return iae.subject
}

// ------------------- foundation.Namer interface -----------------------------

// Name returns the name of the ItemAwareElement: its explicit name when set
// (SRD-063 FR-5), otherwise the ItemDefinition id (its historical value), or the
// element id if there is no subject.
func (iae *ItemAwareElement) Name() string {
	if iae.name != "" {
		return iae.name
	}

	if iae.subject != nil {
		return iae.subject.ID()
	}

	return iae.ID()
}

// SetName sets the ItemAwareElement's explicit name (SRD-063 FR-5): a DataObject
// names its IAE after itself so the runtime resolves the per-instance DataObject
// in scope by name, not by the ItemDefinition id it shares with its bound param.
func (iae *ItemAwareElement) SetName(name string) {
	iae.name = name
}

// ----------------------------------------------------------------------------
