package gofunc_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/script/gofunc"
	"github.com/stretchr/testify/require"
)

// TestNewRefusesNilOption covers FIX-043 §3.2.12.
func TestNewRefusesNilOption(t *testing.T) {
	_, err := gofunc.New(nil)
	require.ErrorContains(t, err, "gofunc.New: option #0 is nil")
}
