package activities_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/generated/mockrenv"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/renv"
	"github.com/dr-dobermann/gobpm/pkg/tasks"
	"github.com/stretchr/testify/mock"
)

// receiver is a node that takes a delivery and then runs.
type receiver interface {
	exec.NodeExecutor
	ProcessEvent(context.Context, flow.EventDefinition) error
}

// FIX-050 T-6: what each kind of node does with its own delivery, without one, with a
// foreign one, with a nil pointer, and in an environment that can't carry one. Where it
// succeeds, the token goes on.
func TestWhatANodeDoesWithItsDelivery(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	boom := errors.New("the called process fails")
	result := data.MustParameter("result", data.MustItemAwareElement(
		data.MustItemDefinition(values.NewVariable("own"),
			foundation.WithID("result")), data.ReadyDataState))

	type cell struct {
		is    error
		class string
		text  string
		binds bool
	}

	ut, err := activities.NewUserTask("ut",
		activities.WithOutput("result", "string", true),
		activities.WithoutParams())
	require.NoError(t, err)

	ca, err := activities.NewCallActivity("ca", "called")
	require.NoError(t, err)

	st := workerTask(t)

	for _, n := range []flow.SequenceSource{ut, st, ca} {
		end, err := events.NewEndEvent("end")
		require.NoError(t, err)

		_, err = flow.Link(n, end)
		require.NoError(t, err)
	}

	for name, tc := range map[string]struct {
		node    receiver
		own     flow.EventDefinition
		foreign flow.EventDefinition
		void    flow.EventDefinition
		cells   map[string]cell
	}{
		"human task": {
			node: ut, own: interactor.NewTaskCompletion([]data.Data{result}),
			void:    (*interactor.TaskCompletion)(nil),
			foreign: exec.NewCallOutcome(nil, nil),
			cells: map[string]cell{
				"own": {binds: true}, "none": {},
				"foreign": {class: errs.TypeCastingError, text: "task-completion"},
				"void":    {class: errs.EmptyNotAllowed, text: "a nil one"},
				"blind":   {class: errs.InvalidObject, text: "carries no delivery"},
			},
		},
		"worker": {
			node: st, own: tasks.NewWorkerComplete("j", []data.Data{result}),
			void:    (*tasks.WorkerOutcome)(nil),
			foreign: exec.NewCallOutcome(nil, nil),
			cells: map[string]cell{
				"own":     {binds: true},
				"none":    {class: errs.InvalidState, text: "without the outcome"},
				"foreign": {class: errs.TypeCastingError, text: "worker-outcome"},
				"void":    {class: errs.EmptyNotAllowed, text: "a nil one"},
				"blind":   {class: errs.InvalidObject, text: "carries no delivery"},
			},
		},
		"call": {
			node: ca, own: exec.NewCallOutcome(nil, boom),
			void:    (*exec.CallOutcome)(nil),
			foreign: interactor.NewTaskCompletion(nil),
			cells: map[string]cell{
				"own": {is: boom}, "none": {},
				"foreign": {class: errs.TypeCastingError, text: "call-outcome"},
				"void":    {class: errs.EmptyNotAllowed, text: "a nil one"},
				"blind":   {class: errs.InvalidObject, text: "carries no delivery"},
			},
		},
	} {
		for what, want := range tc.cells {
			t.Run(name+", "+what, func(t *testing.T) {
				re := mockrenv.NewMockRuntimeEnvironment(t)

				var bound data.Data

				if want.binds {
					re.EXPECT().Put(mock.Anything).RunAndReturn(
						func(dd ...data.Data) error {
							require.Len(t, dd, 1)
							bound = dd[0]

							return nil
						}).Once()
				}

				env := map[string]renv.RuntimeEnvironment{
					"own":     withDelivery(re, tc.own),
					"none":    withDelivery(re, nil),
					"foreign": withDelivery(re, tc.foreign),
					"void":    withDelivery(re, tc.void),
					"blind":   re,
				}[what]

				next, err := tc.node.Exec(context.Background(), env)

				switch {
				case want.is != nil:
					require.ErrorIs(t, err, want.is)
				case want.class != "":
					var ae *errs.ApplicationError

					require.ErrorAs(t, err, &ae)
					require.True(t, ae.HasClass(want.class), "%v", err)
					require.ErrorContains(t, err, want.text)
				default:
					require.NoError(t, err)
					require.Len(t, next, 1, "the token goes on")
				}

				if what == "void" {
					require.Error(t,
						tc.node.ProcessEvent(context.Background(), tc.void))
				}

				if want.binds {
					require.Equal(t, "own", bound.Value().Get(context.Background()))
				}
			})
		}
	}
}
