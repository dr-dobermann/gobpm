package events_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// FIX-098 T-13: the properties of a node keep the order of their declaration, in a clone
// too, and one that is given again keeps its place.
func TestPropertiesKeepTheirOrder(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	names := []string{"n7", "n3", "n5", "n1", "n6", "n2", "n4"}
	prop := func(name, value string) *data.Property {
		return data.MustProperty(name, data.MustItemDefinition(values.NewVariable(value),
			foundation.WithID("shared")), data.ReadyDataState, foundation.WithID(name))
	}

	props := make([]*data.Property, 0, len(names)+1)
	for _, n := range names {
		props = append(props, prop(n, "first"))
	}

	props = append(props, prop("n7", "again"))

	opt := data.WithProperties(props...)

	start, err := events.NewStartEvent("start", opt)
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", opt)
	require.NoError(t, err)

	task, err := activities.NewManualTask("task", opt)
	require.NoError(t, err)

	for _, n := range []flow.Node{start, end, task} {
		c, err := n.(interface{ Clone() (flow.Node, error) }).Clone()
		require.NoError(t, err)

		for _, o := range []flow.Node{n, c} {
			got := make([]string, 0, len(names))
			for _, p := range o.(interface{ Properties() []*data.Property }).Properties() {
				got = append(got, p.Name())
			}

			require.Equal(t, names, got, o.Name())
			require.Equal(t, "again", o.(interface {
				Properties() []*data.Property
			}).Properties()[0].Value().Get(t.Context()))
		}
	}
}
