// Package events provides BPMN event implementations.
package events

import (
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

const errorClass = "EVENTS_ERRORS"

// setProperty puts p behind the others, or in the place of the one with the same id. The
// order counts for a lookup by an item definition (ADR-010, §2.1).
func setProperty(props []*data.Property, p *data.Property) []*data.Property {
	i := slices.IndexFunc(props,
		func(o *data.Property) bool { return o.ID() == p.ID() })
	if i < 0 {
		return append(props, p)
	}

	props[i] = p

	return props
}

// interfaces check
var (
	_ flow.Node = (*StartEvent)(nil)
	_ flow.Node = (*EndEvent)(nil)

	_ flow.SequenceSource = (*StartEvent)(nil)
	_ flow.SequenceTarget = (*EndEvent)(nil)
)
