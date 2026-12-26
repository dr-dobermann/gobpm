package data_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/stretchr/testify/require"
)

// TestMustPropertyAppliesOptions pins FIX-043 T-20: the options reach the
// property instead of being dropped.
func TestMustPropertyAppliesOptions(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p := data.MustProperty(
		"prop",
		data.MustItemDefinition(values.NewVariable(1)),
		data.ReadyDataState,
		foundation.WithID("property-id"))

	require.Equal(t, "property-id", p.ID())
}
