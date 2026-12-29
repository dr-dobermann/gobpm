package gateways_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/exec"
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

// A join that is told of its firing has nobody waiting: the token that came before is a
// late one too.
func TestRestoreFiredForgetsTheArrivals(t *testing.T) {
	for name, p := range joinProbes(t) {
		rj, ok := p.join.(exec.ReachabilityJoin)
		if !ok {
			continue
		}

		p.come(t, "s", p.a, "t1")
		require.NoError(t, rj.RestoreFired("s"), name)
		require.True(t, rj.IsTrailing("s", "t1"), name)
	}
}
