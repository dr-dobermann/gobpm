package snapshot_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
)

// The definitions of a container's nodes are pinned with the others.
func TestPinDefinitionsReachesNestedNodes(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("p", foundation.WithID("p"))
	require.NoError(t, err)

	fill := func(add func(flow.Element) error, prefix string, more ...flow.Element) {
		start, err := events.NewStartEvent("s", foundation.WithID(prefix+"-s"))
		require.NoError(t, err)

		rcv, err := activities.NewReceiveTask("r", bpmncommon.MustMessage("m",
			data.MustItemDefinition(values.NewVariable(""))),
			activities.WithoutParams(), foundation.WithID(prefix+"-r"))
		require.NoError(t, err)

		end, err := events.NewEndEvent("e", foundation.WithID(prefix+"-e"))
		require.NoError(t, err)

		nodes := append([]flow.Element{start, rcv}, append(more, end)...)
		for _, n := range nodes {
			require.NoError(t, add(n))
		}

		for i := range len(nodes) - 1 {
			_, err = flow.Link(nodes[i].(flow.SequenceSource),
				nodes[i+1].(flow.SequenceTarget))
			require.NoError(t, err)
		}
	}

	sub, err := activities.NewSubProcess("sub", foundation.WithID("sub"))
	require.NoError(t, err)
	fill(sub.Add, "in")
	fill(p.Add, "out", sub)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	c, err := s.Clone()
	require.NoError(t, err)
	require.Error(t, c.PinDefinitions(""))
	require.NoError(t, c.PinDefinitions("i-1"))

	for _, id := range []string{"in-r", "out-r"} {
		n, ok := c.NodeByID(id)
		require.True(t, ok)
		require.Equal(t, events.PinnedDefinitionID("i-1", id, 0),
			n.(flow.EventNode).Definitions()[0].ID())
	}
}
