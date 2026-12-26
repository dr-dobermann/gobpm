package lanes_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/lanes"
	"github.com/stretchr/testify/require"
)

// TestLaneSetOptionIsNil pins that a typed nil LaneSetOption reports itself.
func TestLaneSetOptionIsNil(t *testing.T) {
	require.True(t, lanes.LaneSetOption(nil).IsNil())
	require.False(t, lanes.WithLaneSets().IsNil())
}
