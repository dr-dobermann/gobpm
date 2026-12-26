package gateways_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/stretchr/testify/require"
)

// TestNewTripleRefusesNilOption covers FIX-043 §3.2.12.
func TestNewTripleRefusesNilOption(t *testing.T) {
	_, err := gateways.NewTriple(1, nil)
	require.ErrorContains(t, err, "NewTriple: option #0 is nil")
}
