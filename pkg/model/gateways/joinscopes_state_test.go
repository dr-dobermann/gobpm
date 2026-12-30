package gateways_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A track that comes twice counts once, and it is merged once.
func TestATrackCountsOnce(t *testing.T) {
	for name, p := range joinProbes(t) {
		t.Run(name, func(t *testing.T) {
			p.come(t, "s", p.a, "t1")
			fired, _ := p.come(t, "s", p.a, "t1")
			require.False(t, fired)

			fired, merged := p.come(t, "s", p.b, "t2")
			require.True(t, fired)
			require.Equal(t, []string{"t1"}, merged)
		})
	}
}
