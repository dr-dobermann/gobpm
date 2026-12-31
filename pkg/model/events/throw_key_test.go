package events_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// FIX-065 T-2: the key of a thrown message is kept by a clone, and is refused where it has
// no use.
func TestAThrowEventHasACorrelationKey(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	type keyed interface {
		flow.Node
		CorrelationKey() *bpmncommon.CorrelationKey
	}

	key := &bpmncommon.CorrelationKey{Name: "orderKey"}
	msg := events.MustMessageEventDefinition(bpmncommon.MustMessage("paid",
		data.MustItemDefinition(values.NewVariable(""))), nil)
	sig, err := events.NewSignal("paid", nil)
	require.NoError(t, err)

	end, err := events.NewEndEvent("end", events.WithMessageTrigger(msg),
		events.WithCorrelationKey(key))
	require.NoError(t, err)

	throw, err := events.NewIntermediateThrowEvent("throw", msg,
		events.WithCorrelationKey(key))
	require.NoError(t, err)

	for _, n := range []keyed{end, throw} {
		require.Same(t, key, n.CorrelationKey())

		c, err := n.(interface{ Clone() (flow.Node, error) }).Clone()
		require.NoError(t, err)
		require.Same(t, key, c.(keyed).CorrelationKey())
	}

	for _, k := range []*bpmncommon.CorrelationKey{nil, key} {
		sigDef := events.MustSignalEventDefinition(sig)

		_, err = events.NewIntermediateThrowEvent("signal", sigDef, events.WithCorrelationKey(k))
		require.ErrorContains(t, err, "WithCorrelationKey")
		_, err = events.NewEndEvent("none", events.WithCorrelationKey(k))
		require.ErrorContains(t, err, "WithCorrelationKey")
	}

	// a nil key is refused also where a key has a use
	_, err = events.NewIntermediateThrowEvent("throw", msg, events.WithCorrelationKey(nil))
	require.ErrorContains(t, err, "nil CorrelationKey")
	_, err = events.NewEndEvent("end", events.WithMessageTrigger(msg),
		events.WithCorrelationKey(nil))
	require.ErrorContains(t, err, "nil CorrelationKey")
	_, err = events.NewStartEvent("start", events.WithMessageTrigger(msg),
		events.WithCorrelationKey(nil))
	require.ErrorContains(t, err, "nil CorrelationKey")

	start, err := events.NewStartEvent("start", events.WithMessageTrigger(msg),
		events.WithCorrelationKey(key))
	require.NoError(t, err)
	require.Same(t, key, start.CorrelationKey())

	_, err = events.NewIntermediateCatchEvent("catch", msg, events.WithCorrelationKey(key))
	require.Error(t, err, "a catch event has no use for a key")
}
