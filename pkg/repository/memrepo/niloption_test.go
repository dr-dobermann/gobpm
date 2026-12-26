package memrepo_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/stretchr/testify/require"
)

// TestNewSkipsNilOption covers FIX-043 §3.2.12: New has no error to
// return, so it skips a nil option.
func TestNewSkipsNilOption(t *testing.T) {
	require.NotPanics(t, func() { require.NotNil(t, memrepo.New(nil)) })
}
