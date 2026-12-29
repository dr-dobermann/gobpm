package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// scopeTask is a task that runs f.
func scopeTask(
	t *testing.T, name string,
	f func(ctx context.Context, r service.DataReader) error,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(name, func(ctx context.Context, r service.DataReader,
		_ *data.ItemDefinition) (*data.ItemDefinition, error) {
		return nil, f(ctx, r)
	})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(name, op, activities.WithoutParams())
	require.NoError(t, err)

	return st
}

type container interface{ Add(flow.Element) error }

// inARow adds start → node → end to the container.
func inARow(t *testing.T, c container, node flow.Element, start ...options.Option) {
	t.Helper()

	s, err := events.NewStartEvent("start", start...)
	require.NoError(t, err)
	e, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, el := range []flow.Element{s, node, e} {
		require.NoError(t, c.Add(el))
	}

	link(t, s, node)
	link(t, node, e)
}

// A signal starts the Event Sub-Process of every iteration and of every instance that
// waits for it, and the end of one of them leaves the others armed.
func TestASignalReachesTheHandlerOfEveryScope(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	const iterations, instances = 3, 2

	for name, start := range map[string][]options.Option{
		"interrupting":     nil,
		"non-interrupting": {events.WithNonInterrupting()},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				working, handled, canceled atomic.Int32
				byIteration                [iterations]atomic.Int32
			)

			sig, err := events.NewSignal("handle", nil)
			require.NoError(t, err)
			def, err := events.NewSignalEventDefinition(sig)
			require.NoError(t, err)

			handler, err := activities.NewSubProcess("handler",
				activities.WithTriggeredByEvent())
			require.NoError(t, err)
			inARow(t, handler, scopeTask(t, "handle", func(ctx context.Context, r service.DataReader) error {
				d, err := r.GetData("loopCounter")
				if err != nil {
					return err
				}

				byIteration[d.Value().Get(ctx).(int)].Add(1)
				handled.Add(1)

				return nil
			}), append(start, events.WithSignalTrigger(def))...)

			mi, err := activities.NewMultiInstance(
				activities.WithCardinality(mixCard(t, iterations)))
			require.NoError(t, err)
			body, err := activities.NewSubProcess("body", activities.WithLoop(mi))
			require.NoError(t, err)

			done := make(chan struct{})

			inARow(t, body, scopeTask(t, "work", func(ctx context.Context, _ service.DataReader) error {
				working.Add(1)

				select {
				case <-done:
					return nil
				case <-ctx.Done():
					canceled.Add(1)

					return ctx.Err()
				}
			}))
			require.NoError(t, body.Add(handler))

			p, err := process.New("handlers", foundation.WithID("handlers"))
			require.NoError(t, err)
			inARow(t, p, body)

			th, cancel := runEngine(t, p)
			defer cancel()

			run := func(n int) []*thresher.InstanceHandle {
				hh := make([]*thresher.InstanceHandle, n)
				before := working.Load()

				for i := range hh {
					hh[i], err = th.StartLatest(p.ID())
					require.NoError(t, err)
				}

				require.Eventually(t, func() bool {
					return working.Load() == before+int32(n*iterations)
				}, 3*time.Second, time.Millisecond)

				return hh
			}

			hh := run(instances + 1)
			_, err = hh[instances].Cancel(t.Context())
			require.NoError(t, err)
			awaitEnd(t, hh[instances], thresher.StateTerminated)

			require.NoError(t, th.PropagateEvent(context.Background(), def))
			require.Eventually(t, func() bool {
				return handled.Load() == instances*iterations
			}, 3*time.Second, time.Millisecond, "every scope that is open has its handler")

			for i := range byIteration {
				require.EqualValues(t, instances, byIteration[i].Load(), "iteration %d", i)
			}

			stopped := iterations // those of the canceled instance
			if start == nil {
				stopped += instances * iterations
			}

			require.Eventually(t, func() bool {
				return int(canceled.Load()) == stopped
			}, 3*time.Second, time.Millisecond, "an interrupting handler stops its scope")

			close(done)

			for _, h := range hh[:instances] {
				awaitEnd(t, h, thresher.StateCompleted)
			}

			require.EqualValues(t, instances*iterations, handled.Load())
		})
	}
}

func awaitEnd(t *testing.T, h *thresher.InstanceHandle, want thresher.InstanceState) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	st, err := h.WaitCompletion(ctx)
	require.NoError(t, err)
	require.Equal(t, want, st)
}
