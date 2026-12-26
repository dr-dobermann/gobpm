package thresher_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
	"github.com/stretchr/testify/require"
)

// TestRefusesNilOwnOption covers FIX-043 §3.2.12 for the engine's own option
// types.
func TestRefusesNilOwnOption(t *testing.T) {
	_, err := thresher.New("engine", nil)
	require.ErrorContains(t, err, "New: option #0 is nil")

	th, err := thresher.New("engine")
	require.NoError(t, err)

	p, err := process.New("p")
	require.NoError(t, err)

	_, err = th.RegisterProcess(p, thresher.WithManualStart(), nil)
	require.ErrorContains(t, err, "RegisterProcess: option #1 is nil")
}
