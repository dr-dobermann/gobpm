package instance

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

// An activity that repeats and has no outgoing flow runs as often as it says, and the
// instance completes.
func TestARepeatedActivityAtTheEnd(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	loops := map[string]func(t *testing.T) options.Option{
		"loop": func(t *testing.T) options.Option { return loopTimes(t, 3) },
		"sequential": func(t *testing.T) options.Option {
			return parallelMI(t, 3, activities.WithSequential())
		},
		"parallel": func(t *testing.T) options.Option { return parallelMI(t, 3) },
	}

	for name, loop := range loops {
		t.Run("task, "+name, func(t *testing.T) {
			calls := holdCalls()
			last, err := activities.NewServiceTask("last", calls.op(t, "last"),
				activities.WithoutParams(), loop(t), foundation.WithID("last"))
			require.NoError(t, err)

			inst, _, _, _ := recorded(t, joinProcess(t,
				[2]flow.Element{startEvent(t, "s"), last}))
			require.Equal(t, Completed, ended(t, inst))
			require.EqualValues(t, 3, calls.calls.Load())
		})

		t.Run("sub-process, "+name, func(t *testing.T) {
			calls := holdCalls()
			last, err := activities.NewSubProcess("last", loop(t))
			require.NoError(t, err)

			work := calls.task(t, "work")
			wire(t, last, [2]flow.Element{startEvent(t, "ls"), work},
				[2]flow.Element{work, endEvent(t, "le")})

			inst, _, _, _ := recorded(t, joinProcess(t,
				[2]flow.Element{startEvent(t, "s"), last}))
			require.Equal(t, Completed, ended(t, inst))
			require.EqualValues(t, 3, calls.calls.Load())
		})
	}
}
