package events_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// The ids of the per-instance definitions follow from the instance alone: the same
// after a rebuild, different for another instance. A signal is broadcast, so its
// definition is shared and keeps its id.
func TestPinDefinitions(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	when := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(time.Time{})),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(time.Now()), nil
		})
	defs := map[string]struct {
		def    flow.EventDefinition
		pinned bool
	}{
		"timer": {events.MustTimerEventDefinition(when, nil, nil), true},
		"message": {events.MustMessageEventDefinition(
			bpmncommon.MustMessage("m", data.MustItemDefinition(
				values.NewVariable(""))), nil), true},
		"signal": {events.MustSignalEventDefinition(&events.Signal{
			BaseElement: *foundation.MustBaseElement()}), false},
	}

	for name, d := range defs {
		t.Run(name, func(t *testing.T) {
			c, err := events.NewIntermediateCatchEvent("c", d.def,
				foundation.WithID("node"))
			require.NoError(t, err)

			idIn := func(owner string) string {
				n, err := c.Clone()
				require.NoError(t, err)

				p := n.(*events.IntermediateCatchEvent)
				require.NoError(t, p.PinDefinitions(owner))
				require.Equal(t, d.def.Type(), p.Definitions()[0].Type())

				return p.Definitions()[0].ID()
			}

			if !d.pinned {
				require.Equal(t, d.def.ID(), idIn("i-1"))

				return
			}

			require.Equal(t, events.PinnedDefinitionID("i-1", "node", 0), idIn("i-1"))
			require.NotEqual(t, idIn("i-1"), idIn("i-2"))
			require.Error(t, c.PinDefinitions(""))
		})
	}
}
