package instance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// raisedHook calls do on the goroutine of the loop when it reports an incident.
type raisedHook struct {
	observability.Logger
	do func()
}

func (h raisedHook) Error(msg string, args ...any) {
	h.Logger.Error(msg, args...)

	if msg == "incident raised" {
		h.do()
	}
}

// FIX-056 T-6: a cancel that comes between two events takes the only reason of the loop
// to wait, and no event is left that would end its select.
func TestACancelBetweenTwoEventsEndsTheLoop(t *testing.T) {
	for name, opts := range map[string][]activities.ActivityOption{
		"an operator is awaited": nil,
		"a retry is awaited": {activities.WithIncidentRetryPolicy(
			capPolicy{backoff: time.Hour, max: 9})},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			rt := enginert.Default()
			rt.WithLogger(raisedHook{Logger: rt.Logger(), do: cancel})

			inst, _ := lineInstance(t, rt,
				failingOp(t, errors.New("always")), opts...)
			require.NoError(t, inst.Run(ctx))

			select {
			case <-inst.Done():
			case <-time.After(3 * time.Second):
				t.Fatal("the loop hangs")
			}

			require.Equal(t, Terminated, inst.State())
		})
	}
}
