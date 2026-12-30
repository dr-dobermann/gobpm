package instance

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// TestExecEnvReceivedItem: the environment answers the item of its own frame and
// nothing else: what still lies on the track belongs to an execution that hasn't
// taken it yet.
func TestExecEnvReceivedItem(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	item := data.MustItemDefinition(values.NewVariable("PAY-2"),
		foundation.WithID("pay"))

	sig, err := events.NewSignal("sig", item)
	require.NoError(t, err)

	eDef, err := events.NewSignalEventDefinition(sig)
	require.NoError(t, err)

	f, tr := &scope.Frame{}, &track{delivery: eDef}
	require.Nil(t, newExecEnv(nil, f, tr).ReceivedItem())

	f.SetReceived(item)
	require.Same(t, item, newExecEnv(nil, f, nil).ReceivedItem())

	require.Nil(t, newExecEnv(nil, nil, nil).ReceivedItem(),
		"no track, no frame — no payload")
}

// TestExecEnvDelivery: the environment answers the delivery of its own frame and
// nothing else: a frame without one, and no frame, carry none (FIX-050).
func TestExecEnvDelivery(t *testing.T) {
	co := exec.NewCallOutcome(nil, nil)

	f := &scope.Frame{}
	require.Nil(t, newExecEnv(nil, f, nil).Delivery())

	f.SetDelivery(co)
	require.Same(t, co, newExecEnv(nil, f, nil).Delivery())

	// what waits on the track belongs to an execution that hasn't taken it yet.
	tr := &track{delivery: co}
	require.Nil(t, newExecEnv(nil, &scope.Frame{}, tr).Delivery())
	require.Nil(t, newExecEnv(nil, nil, tr).Delivery())
}
