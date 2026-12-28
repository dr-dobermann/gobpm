package service_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
)

// FIX-051 T-1: a message is shared by all executions of its node. What one of them has
// got from it doesn't change when another one binds it, and the message stays as it is.
func TestEachCallBindsAnItemOfItsOwn(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	ctx := context.Background()
	msg := bpmncommon.MustMessage("in", data.MustItemDefinition(
		values.NewVariable(0), foundation.WithID("x")))

	first, err := service.BindInput(ctx, stubReader{d: readyData(1)}, msg)
	require.NoError(t, err)

	second, err := service.BindInput(ctx, stubReader{d: readyData(2)}, msg)
	require.NoError(t, err)

	require.Equal(t, 1, first.Structure().Get(ctx))
	require.Equal(t, 2, second.Structure().Get(ctx))
	require.Equal(t, "x", first.ID())
	require.Equal(t, 0, msg.Item().Structure().Get(ctx))
}
