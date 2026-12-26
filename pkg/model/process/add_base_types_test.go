package process_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/stretchr/testify/require"
)

// container is what TestAddRefusesBaseTypes needs of a Process and of a
// Sub-Process.
type container interface {
	flow.Container
}

// TestAddRefusesBaseTypes pins FIX-043 T-14: both containers refuse the generic
// base types and a node bound elsewhere, and keep nothing of them.
func TestAddRefusesBaseTypes(t *testing.T) {
	containers := map[string]func(t *testing.T) container{
		"process": func(t *testing.T) container {
			p, err := process.New("p")
			require.NoError(t, err)

			return p
		},
		"sub-process": func(t *testing.T) container {
			sp, err := activities.NewSubProcess("sp")
			require.NoError(t, err)

			return sp
		},
	}

	for name, build := range containers {
		t.Run(name, func(t *testing.T) {
			c := build(t)

			bn, err := flow.NewBaseNode("bn")
			require.NoError(t, err)

			be, err := flow.NewBaseElement("be")
			require.NoError(t, err)

			require.ErrorContains(t, c.Add(bn), "node type")
			require.ErrorContains(t, c.Add(be), "invalid flow element type")
			require.Nil(t, bn.Container())
			require.Nil(t, be.Container())

			bound, err := events.NewEndEvent("bound")
			require.NoError(t, err)

			owner, err := process.New("owner")
			require.NoError(t, err)
			require.NoError(t, owner.Add(bound))

			require.Error(t, c.Add(bound))
			require.Empty(t, c.Elements(), "a refused node leaves nothing")
			require.Equal(t, owner.ID(), bound.Container().ID())
		})
	}
}
