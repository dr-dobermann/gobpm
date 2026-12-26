package activities_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/stretchr/testify/require"
)

// TestUserTaskZeroOutputs pins FIX-043 T-15: a task built without NewUserTask
// has no outputs rather than a panic.
func TestUserTaskZeroOutputs(t *testing.T) {
	require.Nil(t, (&activities.UserTask{}).Outputs())
}
