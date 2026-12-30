package thresher_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// sendTo publishes a message with the key of its iteration, "key/order", or without one.
func sendTo(t *testing.T, broker messaging.MessageBroker, payload string) {
	t.Helper()

	key, _, keyed := strings.Cut(payload, "/")
	if !keyed {
		key = ""
	}

	confirm(t, broker, payload, key)
}

// FIX-078 T-1, T-2: an instance that waits in a Receive Task leaves memory, and each
// message brings it back, for one wait or for a wait of every iteration.
func TestAReceiveTaskLeavesMemory(t *testing.T) {
	keyless := func(t *testing.T, got chan<- string,
		loop ...activities.MultiInstanceOption,
	) *process.Process {
		t.Helper()
		require.NoError(t, data.CreateDefaultStates())

		opts := []activities.MultiInstanceOption{}
		opts = append(opts, loop...)

		mi, err := activities.NewMultiInstance(append(opts,
			activities.WithOutputCollection("results", "confirm_in"))...)
		require.NoError(t, err)

		recv, err := activities.NewReceiveTask("await",
			bpmncommon.MustMessage("confirm", data.MustItemDefinition(
				values.NewVariable(""), foundation.WithID("confirm_in"))),
			activities.WithoutParams(), activities.WithLoop(mi))
		require.NoError(t, err)

		return plain(t, "rm", recv, reportResults(t, "rm", got))
	}

	for name, tc := range map[string]struct {
		build    func(*testing.T, chan<- string) *process.Process
		messages []string
		want     string
	}{
		"one wait": {
			build: func(t *testing.T, got chan<- string) *process.Process {
				require.NoError(t, data.CreateDefaultStates())

				recv, err := activities.NewReceiveTask("await",
					bpmncommon.MustMessage("confirm", data.MustItemDefinition(
						values.NewVariable(""), foundation.WithID("confirm_in"))),
					activities.WithoutParams())
				require.NoError(t, err)

				return plain(t, "rm", recv, tell(t, "rm-tell", "items", "confirm_in", got))
			},
			messages: []string{"m"}, want: "[rm]=m",
		},
		"sequential": {
			build: func(t *testing.T, got chan<- string) *process.Process {
				return keyless(t, got, activities.WithSequential(),
					activities.WithCardinality(intExpr(t, 3)))
			},
			messages: []string{"1", "2", "3"}, want: "[1 2 3]",
		},
		"sequential with keys": {
			build: func(t *testing.T, got chan<- string) *process.Process {
				return receiveEach(t, "rm", got, []string{"a", "b"},
					activities.WithSequential())
			},
			messages: []string{"a/ORD-1", "b/ORD-1"}, want: "[a/ORD-1 b/ORD-1]",
		},
		"parallel": {
			build: func(t *testing.T, got chan<- string) *process.Process {
				return receiveEach(t, "rm", got, []string{"a", "b", "c"})
			},
			messages: []string{"c/ORD-1", "a/ORD-1", "b/ORD-1"},
			want:     "[a/ORD-1 b/ORD-1 c/ORD-1]",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, broker := make(chan string, 1), membroker.New()
			p := tc.build(t, got)
			th := receiveEngine(t, broker, memrepo.New(), p)
			fw := &factWatch{}
			t.Cleanup(th.Observe(fw).Cancel)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			for i, m := range tc.messages {
				require.Eventually(t, func() bool {
					return thresher.LoopEnded(h) && fw.count(
						observability.KindInstanceState,
						observability.PhaseDehydrated) == i+1
				}, 5*time.Second, 5*time.Millisecond, "it leaves memory before %q", m)

				sendTo(t, broker, m)
			}

			served(t, got, tc.want)
			completes(t, h)
			require.Zero(t, thresher.HeldWaits(th))
		})
	}
}

// FIX-078 T-3: all messages come at once, while the instance is out of memory.
func TestAReleasedReceiveTaskGetsAllMessagesAtOnce(t *testing.T) {
	for name, opts := range map[string][]activities.MultiInstanceOption{
		"parallel": nil, "sequential": {activities.WithSequential()},
	} {
		t.Run(name, func(t *testing.T) {
			got, broker := make(chan string, 1), membroker.New()
			p := receiveEach(t, "ra", got, []string{"a", "b", "c"}, opts...)
			th := receiveEngine(t, broker, memrepo.New(), p)

			for range 5 {
				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)
				require.Eventually(t, func() bool { return thresher.LoopEnded(h) },
					5*time.Second, 5*time.Millisecond)

				for _, m := range []string{"a/ORD-1", "b/ORD-1", "c/ORD-1"} {
					sendTo(t, broker, m)
				}

				served(t, got, "[a/ORD-1 b/ORD-1 c/ORD-1]")
				completes(t, h)
			}
		})
	}
}
