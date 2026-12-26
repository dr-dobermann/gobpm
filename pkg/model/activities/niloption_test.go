package activities_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/expression/lite"
	"github.com/stretchr/testify/require"
)

// TestLoopsRefuseNilOption covers FIX-043 §3.2.12 for the loop options.
func TestLoopsRefuseNilOption(t *testing.T) {
	cond, err := lite.Cond("x == 1")
	require.NoError(t, err)

	_, err = activities.NewStandardLoop(cond, nil)
	require.ErrorContains(t, err, "NewStandardLoop: option #0 is nil")

	_, err = activities.NewMultiInstance(nil)
	require.ErrorContains(t, err, "NewMultiInstance: option #0 is nil")
}
