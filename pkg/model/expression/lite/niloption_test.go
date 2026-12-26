package lite_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/expression/lite"
	"github.com/stretchr/testify/require"
)

// TestCondRefusesNilOption covers FIX-043 §3.2.12: Cond prepends its own
// option, so it checks the caller's ones first.
func TestCondRefusesNilOption(t *testing.T) {
	_, err := lite.Cond("x == 1", nil)
	require.ErrorContains(t, err, "lite.Cond: option #0 is nil")
}
