package events_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/dr-dobermann/gobpm/generated/mockeventproc"
	"github.com/dr-dobermann/gobpm/generated/mockrenv"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestNewEndEvent(t *testing.T) {
	// create default DataSet
	require.NoError(t, data.CreateDefaultStates())

	msg := bpmncommon.MustMessage(
		"message",
		data.MustItemDefinition(
			values.NewVariable(23),
			foundation.WithID("message_item")))
	msgEd, err := events.NewMessageEventDefinition(msg, nil)
	require.NoError(t, err)

	sig, err := events.NewSignal("signal", nil)
	require.NoError(t, err)

	sigEd, err := events.NewSignalEventDefinition(sig)
	require.NoError(t, err)

	er, err := bpmncommon.NewError(
		"test_error",
		"test_error_code",
		data.MustItemDefinition(
			values.NewVariable(42),
			foundation.WithID("error_item")))
	require.NoError(t, err)

	eed, err := events.NewErrorEventDefinition(er)
	require.NoError(t, err)

	compEd, err := events.NewCompensationEventDefinition(nil, true)
	require.NoError(t, err)

	esc, err := events.NewEscalation(
		"test_escalaltion",
		"test_escalation_code",
		data.MustItemDefinition(
			values.NewVariable(100),
			foundation.WithID("escalation_item")))
	require.NoError(t, err)

	escEd, err := events.NewEscalationEventDefinition(esc)
	require.NoError(t, err)

	t.Run("empty trigger list end event",
		func(t *testing.T) {
			// invalid option
			_, err := events.NewEndEvent("ivalid_options",
				options.WithName("fake name"))
			require.Error(t, err)
			_, err = events.NewEndEvent("empty_eDef",
				events.WithTerminateTrigger(nil))
			require.Error(t, err)

			ee, err := events.NewEndEvent(
				"no triggers end_event",
				data.WithProperties(
					data.MustProperty(
						"end event property",
						data.MustItemDefinition(
							values.NewVariable(true)),
						data.ReadyDataState)),
				foundation.WithID("my empty end event"))

			require.NoError(t, err)
			require.NotEmpty(t, ee)

			require.NotEqual(t, "", ee.ID())
			require.Equal(t, "no triggers end_event", ee.Name())
			require.Equal(t, ee, ee.Node())
			require.Equal(t, flow.EndEventClass, ee.EventClass())
			require.Nil(t, ee.AcceptIncomingFlow(nil))
			require.Equal(t, flow.EventNodeType, ee.NodeType())
		})

	t.Run("all triggers end event",
		func(t *testing.T) {
			// Cancel and Terminate are excluded: each WINS over co-located
			// triggers (emit nothing, short-circuit Exec — ADR-028, §2.3,
			// SRD-030 FR-3), so they are covered by their own *Wins tests, not
			// this all-emitting kitchen sink.
			ee, err := events.NewEndEvent("all triggers end_event",
				events.WithCompensationTrigger(compEd),
				events.WithErrorTrigger(eed),
				events.WithEscalationTrigger(escEd),
				events.WithMessageTrigger(msgEd),
				events.WithSignalTrigger(sigEd),
			)

			require.NoError(t, err)
			require.NotEmpty(t, ee)

			t.Log(ee.ID())
			triggers := ee.Triggers()
			t.Log(triggers)

			require.True(t, ee.HasTrigger(flow.TriggerCompensation))
			require.True(t, ee.HasTrigger(flow.TriggerError))
			require.True(t, ee.HasTrigger(flow.TriggerEscalation))
			require.True(t, ee.HasTrigger(flow.TriggerMessage))
			require.True(t, ee.HasTrigger(flow.TriggerSignal))

			require.Equal(t, 5, len(triggers))
			require.Equal(t, 5, len(ee.Definitions()))

			mep := mockeventproc.NewMockEventProducer(t)
			mep.EXPECT().
				PropagateEvent(mock.Anything, mock.Anything).
				RunAndReturn(
					func(_ context.Context, ed flow.EventDefinition) error {
						t.Log("    >>> propagating event: ", ed.Type())
						return nil
					}).Maybe()

			mre := mockrenv.NewMockRuntimeEnvironment(t)
			mre.EXPECT().EventProducer().Return(mep)
			// the message trigger is now published to the broker (SRD-014),
			// not propagated through the event bus.
			mre.EXPECT().MessageBroker().Return(membroker.New()).Maybe()
			// the escalation trigger climbs the scope chain via the runtime, not
			// the event bus (SRD-058 FR-1): it calls Escalate with its code, so
			// it no longer resolves its item through GetDataByID.
			mre.EXPECT().Escalate("test_escalation_code").Return()
			mre.EXPECT().GetDataByID(mock.Anything).
				RunAndReturn(
					func(s string) (data.Data, error) {
						dd := map[string]data.Data{
							"error_item": data.MustParameter(
								"error",
								data.MustItemAwareElement(
									data.MustItemDefinition(values.NewVariable(42),
										foundation.WithID("error_item")),
									data.ReadyDataState)),
							"message_item": data.MustParameter(
								"message",
								data.MustItemAwareElement(
									data.MustItemDefinition(values.NewVariable(23),
										foundation.WithID("message_item")),
									data.ReadyDataState)),
							"escalation_item": data.MustParameter(
								"escalation",
								data.MustItemAwareElement(
									data.MustItemDefinition(values.NewVariable(100),
										foundation.WithID("escalation_item")),
									data.ReadyDataState)),
						}

						d, ok := dd[s]
						require.True(t, ok)

						return d, nil
					})

			// the Error trigger ends the process in error (SRD-029 FR-10): the
			// non-error definitions still emit, then Exec returns a typed BpmnError
			// carrying the errorCode.
			_, err = ee.Exec(context.Background(), mre)

			var be *events.BpmnError
			require.ErrorAs(t, err, &be)
			require.Equal(t, "test_error_code", be.Code)
		})
}

// TestEndEventTerminateWins covers the Terminate End Event branch of Exec (SRD-030
// T-5, FR-3/§4.4): Terminate is checked first, so it WINS over a co-located trigger —
// it calls renv.Terminate(), emits NOTHING (the strict mock fails on any
// EventProducer/PropagateEvent call), and returns no flows and no error (not a fault).
func TestEndEventTerminateWins(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	termEd, err := events.NewTerminateEventDefinition()
	require.NoError(t, err)

	// a co-located message trigger that must NOT be emitted
	msg := bpmncommon.MustMessage("m",
		data.MustItemDefinition(values.NewVariable(1),
			foundation.WithID("term_msg_item")))
	msgEd, err := events.NewMessageEventDefinition(msg, nil)
	require.NoError(t, err)

	ee, err := events.NewEndEvent("terminate end_event",
		events.WithMessageTrigger(msgEd),
		events.WithTerminateTrigger(termEd))
	require.NoError(t, err)

	mre := mockrenv.NewMockRuntimeEnvironment(t)
	mre.EXPECT().Terminate().Return()

	flows, err := ee.Exec(context.Background(), mre)
	require.NoError(t, err)
	require.Empty(t, flows)
}

// TestEndEventCancelWins covers the Cancel End Event branch of Exec (ADR-028,
// §2.3, SRD-061 FR-4): a Cancel trigger aborts the enclosing Transaction and
// performs NO other end-event behavior — it calls renv.Cancel(), emits NOTHING
// (the strict mock fails on any EventProducer/PropagateEvent call), and returns
// no flows and no error.
func TestEndEventCancelWins(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	cancEd, err := events.NewCancelEventDefinition()
	require.NoError(t, err)

	// a co-located message trigger that must NOT be emitted
	msg := bpmncommon.MustMessage("m",
		data.MustItemDefinition(values.NewVariable(1),
			foundation.WithID("cancel_msg_item")))
	msgEd, err := events.NewMessageEventDefinition(msg, nil)
	require.NoError(t, err)

	ee, err := events.NewEndEvent("cancel end_event",
		events.WithMessageTrigger(msgEd),
		events.WithCancelTrigger(cancEd))
	require.NoError(t, err)

	mre := mockrenv.NewMockRuntimeEnvironment(t)
	mre.EXPECT().Cancel().Return()

	flows, err := ee.Exec(context.Background(), mre)
	require.NoError(t, err)
	require.Empty(t, flows)
}

// TestEndEventMessageThrowWithoutPayload covers EndEvent.Exec when a message
// throw finds nothing to bind in scope: the message is sent with its own
// item value — "sent without payload data" (§10.4.1 p216, SRD-094 FR-2) —
// rather than the end failing.
func TestEndEventMessageThrowWithoutPayload(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	msg := bpmncommon.MustMessage("message",
		data.MustItemDefinition(values.NewVariable("static"),
			foundation.WithID("message_item")))
	msgEd, err := events.NewMessageEventDefinition(msg, nil)
	require.NoError(t, err)

	ee, err := events.NewEndEvent("end", events.WithMessageTrigger(msgEd))
	require.NoError(t, err)

	ctx := context.Background()

	broker := membroker.New()
	sub, err := broker.Subscribe(ctx, "message")
	require.NoError(t, err)

	re := mockrenv.NewMockRuntimeEnvironment(t)
	re.EXPECT().
		GetDataByID("message_item").
		Return(nil, fmt.Errorf("not in scope"))
	re.EXPECT().MessageBroker().Return(broker)

	_, err = ee.Exec(ctx, re)
	require.NoError(t, err)

	select {
	case env := <-sub.C():
		require.Equal(t, "static", env.Payload)
	default:
		t.Fatal("no envelope published to the broker")
	}
}

// TestEndEventRejectsCatchTriggers asserts that Conditional and Timer triggers —
// catch-only triggers that an End Event cannot throw (BPMN 2.0 §13.5.6) — are
// rejected at construction with a clear domain error, not a leaky type-cast one.
func TestEndEventRejectsCatchTriggers(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	t.Run("conditional trigger rejected", func(t *testing.T) {
		condEd := events.MustConditionalEventDefinition(getDummyCondition(t))

		_, err := events.NewEndEvent("bad end",
			events.WithConditionalTrigger(condEd))
		require.ErrorContains(t, err, "cannot carry a Conditional trigger")
	})

	t.Run("timer trigger rejected", func(t *testing.T) {
		timerEd := events.MustTimerEventDefinition(
			getTimerExpression(t, "time"), nil, nil)

		_, err := events.NewEndEvent("bad end",
			events.WithTimerTrigger(timerEd))
		require.ErrorContains(t, err, "cannot carry a Timer trigger")
	})
}
