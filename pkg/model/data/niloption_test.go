package data_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// TestNewParameterRefusesNilOption covers FIX-043 §3.2.12.
func TestNewParameterRefusesNilOption(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	iae := data.MustItemAwareElement(
		data.MustItemDefinition(values.NewVariable(1)), data.ReadyDataState)

	_, err := data.NewParameter("p", iae, nil)
	require.ErrorContains(t, err, "NewParameter: option #0 is nil")
}

// TestOptionIsNil pins that the data option types report a typed nil.
func TestOptionIsNil(t *testing.T) {
	require.True(t, data.PropertyOption(nil).IsNil())
	require.True(t, data.IOSpecOption(nil).IsNil())
	require.True(t, data.IAEAdderOption(nil).IsNil())
	require.False(t, data.WithProperties().IsNil())
	require.False(t, data.WithInputs().IsNil())
	require.False(t, data.WithIAE().IsNil())
}
