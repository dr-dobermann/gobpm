package instance

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
)

// oneSubscriber is a hub that remembers its subscriber.
type oneSubscriber struct {
	recordingProducer

	proc  eventproc.EventProcessor
	def   flow.EventDefinition
	count int
	mu    sync.Mutex
}

func (o *oneSubscriber) RegisterEvent(
	p eventproc.EventProcessor, d flow.EventDefinition,
) error {
	if err := o.recordingProducer.RegisterEvent(p, d); err != nil {
		return err
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	o.proc, o.def = p, d
	o.count++

	return nil
}

func (o *oneSubscriber) subscribed(t *testing.T) (
	*iterDecorator, flow.EventDefinition,
) {
	t.Helper()

	require.Eventually(t, func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()

		return o.proc != nil
	}, 3*time.Second, time.Millisecond)

	d, ok := o.proc.(*iterDecorator)
	require.True(t, ok, "the activity is the subscriber")

	return d, o.def
}

func (o *oneSubscriber) left() []string {
	o.recordingProducer.mu.Lock()
	defer o.recordingProducer.mu.Unlock()

	return slices.Clone(o.unregBy)
}

// receiveEachItem builds a parallel Receive Task over the items "a" and "b".
func receiveEachItem(
	t *testing.T, key string, opts ...activities.MultiInstanceOption,
) *snapshot.Snapshot {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(append(opts,
		activities.WithInputCollection("items", "item"))...)
	require.NoError(t, err)

	recv, err := activities.NewReceiveTask("await",
		bpmncommon.MustMessage("confirm", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("confirm_in"))),
		activities.WithoutParams(), activities.WithLoop(mi),
		activities.WithIterationCorrelation("iterKey", itemExpr()))
	require.NoError(t, err)

	p, err := process.New(key, foundation.WithID(key), data.WithProperties(
		data.MustProperty("items", data.MustItemDefinition(
			values.NewArray("a", "b"), foundation.WithID("items")), data.ReadyDataState)))
	require.NoError(t, err)

	p.CorrelationSubscriptions = []*bpmncommon.CorrelationSubscription{
		iterKeySubscription(t),
	}

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, recv, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, recv)
	link(t, recv, end)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	return s
}

func runReceiveEach(
	t *testing.T, hub *oneSubscriber, s *snapshot.Snapshot,
) (*Instance, context.Context) {
	t.Helper()

	inst, err := New(s, scope.EmptyDataPath, enginert.Default(), hub, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inst.Run(ctx))

	return inst, ctx
}

// TestAParallelReceiveSubscribesOnce (FIX-063 T-9): the activity is one subscriber with the
// keys of all iterations that wait, and with no key when it is over.
func TestAParallelReceiveSubscribesOnce(t *testing.T) {
	hub := &oneSubscriber{}
	inst, ctx := runReceiveEach(t, hub, receiveEachItem(t, "rs"))
	d, def := hub.subscribed(t)
	require.ElementsMatch(t, []string{"a", "b"}, d.CorrelationKeys())

	require.NoError(t, d.ProcessEvent(ctx, firedConfirm(t, def.ID(), "other")))
	require.NoError(t, d.ProcessEvent(ctx, firedConfirm(t, def.ID(), "b")))
	require.Eventually(t, func() bool {
		return slices.Equal([]string{"a"}, d.CorrelationKeys())
	}, 3*time.Second, time.Millisecond)
	require.Empty(t, hub.left(), "an iteration still waits")

	require.NoError(t, d.ProcessEvent(ctx, firedConfirm(t, def.ID(), "a")))
	require.Equal(t, Completed, ended(t, inst))
	require.Empty(t, d.CorrelationKeys())
	require.Equal(t, 1, hub.count)
	require.Equal(t, []string{d.ID()}, hub.left())
}

// TestTheConditionEndsTheSubscription (FIX-064 T-3): the other iteration doesn't wait any
// more, and a hub that can't unsubscribe doesn't stop the activity.
func TestTheConditionEndsTheSubscription(t *testing.T) {
	enough := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(false)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(true), nil
		})
	hub := &oneSubscriber{
		recordingProducer: recordingProducer{unregErr: errors.New("no way out")},
	}
	inst, ctx := runReceiveEach(t, hub,
		receiveEachItem(t, "rc", activities.WithCompletionCondition(enough)))
	d, def := hub.subscribed(t)

	require.NoError(t, d.ProcessEvent(ctx, firedConfirm(t, def.ID(), "b")))
	require.Equal(t, Completed, ended(t, inst))
	require.Empty(t, d.CorrelationKeys())
	require.Equal(t, []string{d.ID()}, hub.left())
}

// TestARefusedSubscriptionIsAnIncident (FIX-063 T-10): the activity can't wait, and says so.
func TestARefusedSubscriptionIsAnIncident(t *testing.T) {
	hub := &oneSubscriber{
		recordingProducer: recordingProducer{regErr: errors.New("no hub")},
	}
	inst, _ := runReceiveEach(t, hub, receiveEachItem(t, "rr"))

	require.Eventually(t, func() bool {
		for _, tk := range inst.GetTokens() {
			if tk.State == TokenIncident {
				return true
			}
		}

		return false
	}, 3*time.Second, time.Millisecond)
}
