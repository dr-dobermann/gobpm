package data

import (
	"fmt"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

// ============================================================================
//                              propConfig
// ============================================================================

type (
	// propConfig is used to create a single Property
	propConfig struct {
		iae  *ItemAwareElement
		name string
	}
)

// newProperty creates a new property from propertyConfiguration.
func (cfg *propConfig) newProperty() (*Property, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("property configuration validation failed: %w", err)
	}

	p := Property{
		ItemAwareElement: *cfg.iae,
		name:             cfg.name,
	}

	if err := rejectValueless(&p); err != nil {
		return nil, err
	}

	return &p, nil
}

// --------------------- options.Configurator interface -----------------------

// Validate checks property configuration consistency.
func (cfg *propConfig) Validate() error {
	if cfg.name == "" {
		return fmt.Errorf("property should have a name")
	}

	if cfg.iae == nil {
		return fmt.Errorf("ItemAwarElement isn't set")
	}

	return nil
}

// --------------------- IAEAdder interface -----------------------------------

func (cfg *propConfig) AddIAE(iae *ItemAwareElement) error {
	if iae == nil {
		return fmt.Errorf("no ItemAwareElement")
	}

	cfg.iae = iae

	return nil
}

// ----------------------------------------------------------------------------

// ============================================================================
//                               asscConfig
// ============================================================================

type (
	asscConfig struct {
		trans FormalExpression
		trg   *ItemAwareElement
		src   []*ItemAwareElement
		// assigns are the association's from→to mappings (ADR-011, §2.4
		// rule 2); mutually exclusive with trans.
		assigns []*Assignment

		dataStoreRef string
		baseOptions  []options.Option
	}

	asscOption func(cfg *asscConfig) error
)

// newAssociation creates a new Association from asscConfig.
func (aCfg *asscConfig) newAssociation() (*Association, error) {
	if err := aCfg.Validate(); err != nil {
		return nil,
			fmt.Errorf("association configuration validation failed: %w", err)
	}

	be, err := foundation.NewBaseElement(aCfg.baseOptions...)
	if err != nil {
		return nil,
			fmt.Errorf("baseElement building failed: %w", err)
	}

	a := Association{
		BaseElement:    *be,
		transformation: aCfg.trans,
		assignments:    aCfg.assigns,
		sources:        map[string]*ItemAwareElement{},
		target:         aCfg.trg,
		dataStoreRef:   aCfg.dataStoreRef,
	}

	for _, iae := range aCfg.src {
		a.sources[iae.ItemDefinition().ID()] = iae
	}

	return &a, nil
}

// WithAssignments adds from→to mappings to the Association (BPMN §10.4.2
// rule 2, ADR-011, §2.4). Mutually exclusive with WithTransformation, which
// the association's validation enforces.
func WithAssignments(assigns ...*Assignment) options.Option {
	f := func(cfg *asscConfig) error {
		for i, a := range assigns {
			if a == nil {
				return fmt.Errorf(
					"WithAssignments: a nil Assignment isn't allowed (#%d)", i)
			}

			cfg.assigns = append(cfg.assigns, a)
		}

		return nil
	}

	return asscOption(f)
}

// WithTransformation set transformation for the Association.
func WithTransformation(fe FormalExpression) options.Option {
	f := func(cfg *asscConfig) error {
		if fe == nil {
			return fmt.Errorf("no formal expression for transformation")
		}

		if cfg.trans != nil {
			return fmt.Errorf("transformation is already set")
		}

		cfg.trans = fe

		return nil
	}

	return asscOption(f)
}

// WithDataStoreRef marks the Association as engine-store-backed (SRD-068 FR-4):
// a DataStoreReference sets its dataStoreRef so the task reroute resolves that
// store from the engine registry and reads/writes it (by the association's item
// name) instead of per-instance scope. It is empty on an ordinary (DataObject /
// activity-I/O) association.
func WithDataStoreRef(ref string) options.Option {
	f := func(cfg *asscConfig) error {
		cfg.dataStoreRef = ref

		return nil
	}

	return asscOption(f)
}

// WithSource adds new source to Association.
// Source should be an ItemAwareElement.
// WithSource checks for ItemDefintion duplication.
func WithSource(iae *ItemAwareElement) options.Option {
	f := func(cfg *asscConfig) error {
		if iae == nil {
			return fmt.Errorf("no ItemAwareElemnt for source")
		}

		if slices.ContainsFunc(
			cfg.src,
			func(src *ItemAwareElement) bool {
				return src.ItemDefinition().ID() == iae.ItemDefinition().ID()
			}) {
			return fmt.Errorf("duplicate source ItemDefinition id: %q",
				iae.ItemDefinition().ID())
		}

		cfg.src = append(cfg.src, iae)

		return nil
	}

	return asscOption(f)
}

// -------------------- options.Option interface ------------------------------

// Option marks asscOption as an options.Option; NewAssociation applies it by
// calling the func directly after its type-switch matches.
func (asscOption) Option() {}

// IsNil reports whether the asscOption is a nil function.
func (o asscOption) IsNil() bool {
	return o == nil
}

// --------------------- options.Configurator interface -----------------------

func (aCfg *asscConfig) Validate() error {
	// §10.4.2 rule 3: with NEITHER expression shape exactly one source is
	// legal — several sources are meaningful only when something combines
	// them, which is what a transformation (or an assignment's own
	// expression) does.
	if aCfg.trans == nil && len(aCfg.assigns) == 0 && len(aCfg.src) != 1 {
		return fmt.Errorf("association could have only 1 source " +
			"without transformation or assignments")
	}

	// ADR-011, §2.4's engine choice: one shape at a time. The standard
	// numbers the cases without forbidding the combination, but fixes no
	// order for it, so a mapping whose two halves fight over one target is
	// refused where it is built.
	if aCfg.trans != nil && len(aCfg.assigns) != 0 {
		return fmt.Errorf("association carries a transformation AND " +
			"assignments; one shape at a time (ADR-011, §2.4)")
	}

	if aCfg.trg == nil {
		return fmt.Errorf("association target isn't defined")
	}

	return nil
}

// ----------------------------------------------------------------------------
