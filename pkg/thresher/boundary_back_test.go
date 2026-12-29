package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// backCase is an activity that a boundary event leaves once, back to the activity itself.
type backCase struct {
	host flow.Element
	def  flow.EventDefinition
	// fire makes the event happen; nil if the activity does it itself.
	fire func()
	// finish ends the second pass; nil if it ends by itself.
	finish func()
}

// onceThen fails by err at its first call.
func onceThen(t *testing.T, name string, err error) *activities.ServiceTask {
	t.Helper()

	var calls atomic.Int32

	op, oErr := gooper.New(name, func(context.Context, service.DataReader,
		*data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		if calls.Add(1) == 1 {
			return nil, err
		}

		return nil, nil
	})
	require.NoError(t, oErr)

	st, oErr := activities.NewServiceTask(name, op, activities.WithoutParams())
	require.NoError(t, oErr)

	return st
}

// raisesOnce is a Sub-Process that ends by the escalation in its first run.
func raisesOnce(t *testing.T, def *events.EscalationEventDefinition) flow.Element {
	t.Helper()

	sp, err := activities.NewSubProcess("body")
	require.NoError(t, err)

	start, err := events.NewStartEvent("b-start")
	require.NoError(t, err)

	work := onceThen(t, "work", &events.BpmnError{Code: "again"})

	end, err := events.NewEndEvent("b-end")
	require.NoError(t, err)
	addChain(t, sp, start, work, end)

	raise, err := events.NewEndEvent("raise", events.WithEscalationTrigger(def))
	require.NoError(t, err)

	caught, err := events.NewBoundaryEvent("caught", work, errorDef(t, "again"), true)
	require.NoError(t, err)
	addChain(t, sp, caught, raise)

	return sp
}

func errorDef(t *testing.T, code string) *events.ErrorEventDefinition {
	t.Helper()

	e, err := bpmncommon.NewError(code, code, nil)
	require.NoError(t, err)

	def, err := events.NewErrorEventDefinition(e)
	require.NoError(t, err)

	return def
}

// FIX-066 T-8: the flow of an interrupting boundary event leads back to its activity, which
// waits for a message by another boundary event. The first token has left, so only the
// second one waits.
func TestABoundaryLeadsBackToItsActivity(t *testing.T) {
	for name, prepare := range map[string]func(
		t *testing.T, th func() *thresher.Thresher, send func(name string)) backCase{
		"message": func(t *testing.T, _ func() *thresher.Thresher, send func(string)) backCase {
			return backCase{
				host: receiveOf(t, "answer"), def: messageOf("again", "again_in"),
				fire: func() { send("again") }, finish: func() { send("answer") },
			}
		},
		"signal": func(t *testing.T, th func() *thresher.Thresher, send func(string)) backCase {
			return backCase{
				host: receiveOf(t, "answer"), def: sigDef(t, "again"),
				fire: func() {
					require.NoError(t, th().PropagateEvent(shortCtx(t), sigDef(t, "again")))
				},
				finish: func() { send("answer") },
			}
		},
		"error": func(t *testing.T, _ func() *thresher.Thresher, _ func(string)) backCase {
			return backCase{
				host: onceThen(t, "call", &events.BpmnError{Code: "E"}),
				def:  errorDef(t, "E"),
			}
		},
		"escalation": func(t *testing.T, _ func() *thresher.Thresher, _ func(string)) backCase {
			esc, err := events.NewEscalation("up", "up",
				data.MustItemDefinition(values.NewVariable(1)))
			require.NoError(t, err)

			def, err := events.NewEscalationEventDefinition(esc)
			require.NoError(t, err)

			return backCase{host: raisesOnce(t, def), def: def}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var th *thresher.Thresher

			broker := membroker.New()
			c := prepare(t, func() *thresher.Thresher { return th }, func(name string) {
				require.NoError(t, broker.Publish(shortCtx(t),
					messaging.Envelope{Name: name, Payload: "x"}))
			})

			p := iterCorrAround(t, "back", []string{"x"}, c.host)
			host := c.host.(flow.ActivityNode)

			back, err := events.NewBoundaryEvent("back", host, c.def, true)
			require.NoError(t, err)
			require.NoError(t, p.Add(back))
			link(t, back, c.host.(flow.SequenceTarget))

			stop, err := events.NewBoundaryEvent("stop", host,
				messageOf("cancel", "cancel_in"), true)
			require.NoError(t, err)

			away, err := events.NewEndEvent("away")
			require.NoError(t, err)
			addChain(t, p, stop, away)

			th = receiveEngine(t, broker, nil, p)
			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)

			if c.fire != nil {
				waitsAt(t, h)
				c.fire()
				time.Sleep(100 * time.Millisecond)
				waitsAt(t, h)
				c.finish()
			}

			completes(t, h)
		})
	}
}

func receiveOf(t *testing.T, name string) flow.Element {
	t.Helper()

	r, err := activities.NewReceiveTask(name,
		messageOf(name, name+"_in").Message(), activities.WithoutParams())
	require.NoError(t, err)

	return r
}
