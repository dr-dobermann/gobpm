package thresher

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
)

// FIX-074 T-9: what an instance begins is refused by an engine that is paused or stops.
func TestAnInstanceBeginsNothingInAPause(t *testing.T) {
	th, err := New("side", WithoutBanner(), WithoutStartupConfig())
	require.NoError(t, err)
	require.NoError(t, th.Run(t.Context()))
	require.NoError(t, th.UpdateState(Paused))

	side := instanceSide{th}
	sig, err := events.NewSignal("s", nil)
	require.NoError(t, err)

	def := events.MustSignalEventDefinition(sig)
	_, called := side.InvokeProcess(t.Context(), exec.ProcessCall{Key: "p", ParentInstanceID: "i", CallNodeID: "n"})

	for name, err := range map[string]error{
		"a throw": side.PropagateEvent(t.Context(), def),
		"a wait":  side.RegisterEvent(nil, def),
		"a call":  called,
	} {
		var e *errs.ApplicationError
		require.ErrorAs(t, err, &e, name)
		require.Contains(t, e.Classes, errs.InvalidState, name)
	}

	require.Error(t, side.UnregisterEvent(nil, def.ID()))
}
