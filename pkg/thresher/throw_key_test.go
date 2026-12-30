package thresher_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// payer pays the order by a message event: the End Event, or one before it.
func payer(t *testing.T, order string, atEnd bool) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("pay-"+order, foundation.WithID("pay-"+order),
		data.WithProperties(data.MustProperty("order", data.MustItemDefinition(
			values.NewVariable(order), foundation.WithID("order_in")), data.ReadyDataState)))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	msg := events.MustMessageEventDefinition(
		bpmncommon.MustMessage("payment received", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("order_in"))), nil)
	key := events.WithCorrelationKey(orderKeyFor(t, "payment received"))
	chain := []flow.Element{start}

	if atEnd {
		end, err := events.NewEndEvent("pay", events.WithMessageTrigger(msg), key)
		require.NoError(t, err)

		chain = append(chain, end)
	} else {
		pay, err := events.NewIntermediateThrowEvent("pay", msg, key)
		require.NoError(t, err)

		end, err := events.NewEndEvent("end")
		require.NoError(t, err)

		chain = append(chain, pay, end)
	}

	for i, e := range chain {
		require.NoError(t, p.Add(e))

		if i > 0 {
			link(t, chain[i-1].(flow.SequenceSource), e.(flow.SequenceTarget))
		}
	}

	return p
}

// FIX-065 T-1: a message that an event throws reaches the instance of its conversation.
func TestAThrownMessageFindsItsConversation(t *testing.T) {
	broker, done := membroker.New(), make(chan string, 2)
	first, second := payer(t, "ORD-2", false), payer(t, "ORD-1", true)
	th := receiveEngine(t, broker, nil, orderConversationProcess(t, done), first, second)

	for _, order := range []string{"ORD-1", "ORD-2"} {
		require.NoError(t, broker.Publish(context.Background(), messaging.Envelope{
			Name: "order placed", Payload: order, CorrelationKey: order}))
	}

	require.Eventually(t, func() bool {
		ids, err := th.Instances(thresher.InstanceQuery{})

		return err == nil && len(ids) == 2
	}, 5*time.Second, 5*time.Millisecond)

	for _, p := range []*process.Process{first, second} {
		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)
		completes(t, h)
	}

	got := make([]string, 0, 2)

	for range 2 {
		select {
		case s := <-done:
			got = append(got, s)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %v have got their message", got)
		}
	}

	require.ElementsMatch(t, []string{"ORD-1/ORD-1", "ORD-2/ORD-2"}, got)
}
