package lintcfg

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/generated/mockflow"
	"github.com/dr-dobermann/gobpm/pkg/datastore/memstore"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/artifacts"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	datastores "github.com/dr-dobermann/gobpm/pkg/model/data_stores"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/expression/lite"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	hi "github.com/dr-dobermann/gobpm/pkg/model/hinteraction"
	"github.com/dr-dobermann/gobpm/pkg/model/hinteraction/consinp"
	"github.com/dr-dobermann/gobpm/pkg/model/lanes"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability/memmetrics"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/script/gofunc"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// nilRefusal matches the two ways a refusal of a nil option reads.
const nilRefusal = `option #\d+ is nil|a nil \w+Option isn't allowed`

// nilOptionCase calls one function that takes options. A function takes either
// options.Option (generic) or its own option type (own).
type nilOptionCase struct {
	// generic calls the function with the given options.
	generic func(opts ...options.Option) error

	// own calls the function with no option, or with one nil option of its
	// own type.
	own func(withNil bool) error

	// typed holds typed nils of the option kinds the function sorts out
	// itself, on top of the one every generic case is given.
	typed []options.Option

	// ignores marks a function without an error to return: it skips a nil
	// option.
	ignores bool
}

// TestNilOptionNeverPanics gives every function and method that takes options
// an untyped nil and a typed nil one (FIX-043 §3.2.12).
func TestNilOptionNeverPanics(t *testing.T) {
	for name, c := range nilOptionCases(t) {
		t.Run(name, func(t *testing.T) {
			if c.own != nil {
				require.NoError(t, c.own(false), "the call itself must work")
				checkNilOutcome(t, c.ignores, func() error { return c.own(true) })

				return
			}

			require.NoError(t, c.generic(), "the call itself must work")

			nils := append([]options.Option{
				nil,
				foundation.BaseOption(nil),
			}, c.typed...)

			for _, o := range nils {
				checkNilOutcome(t, c.ignores,
					func() error { return c.generic(o) })
			}
		})
	}
}

// checkNilOutcome asserts that a call given a nil option neither panics nor
// stays silent, unless the function has nothing to return it with.
func checkNilOutcome(t *testing.T, ignores bool, call func() error) {
	t.Helper()

	var err error

	require.NotPanics(t, func() { err = call() })

	if ignores {
		require.NoError(t, err)

		return
	}

	require.Error(t, err)
	require.Regexp(t, nilRefusal, err.Error())
}

// ownOptions returns no options, or a single nil one of type O.
func ownOptions[O any](withNil bool) []O {
	if !withNil {
		return nil
	}

	var zero O

	return []O{zero}
}

// second drops the value of a (value, error) pair.
func second[T any](_ T, err error) error {
	return err
}

// nilOptionCases maps every function and method of pkg that takes options to
// the way it is called. TestOptionConstructorsAreListed keeps it complete.
func nilOptionCases(t *testing.T) map[string]nilOptionCase {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	cases := map[string]nilOptionCase{}

	for _, group := range []map[string]nilOptionCase{
		activityCases(t),
		dataCases(t),
		eventCases(t),
		modelCases(t),
		runtimeCases(t),
	} {
		for name, c := range group {
			cases[name] = c
		}
	}

	return cases
}

// generic wraps a call that takes options.Option.
func generic(
	call func(opts ...options.Option) error, typed ...options.Option,
) nilOptionCase {
	return nilOptionCase{generic: call, typed: typed}
}

// fixtures are the valid arguments the calls need.
type fixtures struct {
	item      *data.ItemDefinition
	boolExpr  data.FormalExpression
	message   *bpmncommon.Message
	operation service.Operation
	signal    *events.Signal
}

func newFixtures(t *testing.T) fixtures {
	t.Helper()

	item := data.MustItemDefinition(values.NewVariable(42),
		foundation.WithID("item"))
	msg := bpmncommon.MustMessage("msg", item)

	op, err := gooper.New("op", noopOperation)
	require.NoError(t, err)

	boolExpr, err := lite.Cond("x == 1")
	require.NoError(t, err)

	signal, err := events.NewSignal("sig", item)
	require.NoError(t, err)

	return fixtures{
		item:      item,
		boolExpr:  boolExpr,
		message:   msg,
		operation: op,
		signal:    signal,
	}
}

func noopOperation(
	context.Context, service.DataReader, *data.ItemDefinition,
) (*data.ItemDefinition, error) {
	return nil, nil
}

func activityCases(t *testing.T) map[string]nilOptionCase {
	t.Helper()

	f := newFixtures(t)
	const p = "pkg/model/activities."

	// subProcess builds a Sub-Process from one SubProcessOption.
	subProcess := func(o options.Option) error {
		return second(activities.NewSubProcess("s", o))
	}

	return map[string]nilOptionCase{
		p + "NewBusinessRuleTask": generic(func(o ...options.Option) error {
			return second(activities.NewBusinessRuleTask("t", "decision", o...))
		}),
		p + "NewCallActivity": generic(func(o ...options.Option) error {
			return second(activities.NewCallActivity("c", "key", o...))
		}, activities.CallActivityOption(nil), activities.ActivityOption(nil)),
		p + "NewManualTask": generic(func(o ...options.Option) error {
			return second(activities.NewManualTask("t", o...))
		}, activities.ActivityOption(nil)),
		p + "NewReceiveTask": generic(func(o ...options.Option) error {
			return second(activities.NewReceiveTask("t", f.message, o...))
		}, activities.RcvTaskOption(nil)),
		p + "NewScriptTask": generic(func(o ...options.Option) error {
			return second(activities.NewScriptTask("t", "text/x-go", "b", o...))
		}, activities.ActivityOption(nil)),
		p + "NewSendTask": generic(func(o ...options.Option) error {
			return second(activities.NewSendTask("t", f.message, o...))
		}, activities.SndTaskOption(nil)),
		p + "NewServiceTask": generic(func(o ...options.Option) error {
			return second(activities.NewServiceTask("t", f.operation, o...))
		}, activities.SrvTaskOption(nil)),
		p + "NewSubProcess": generic(func(o ...options.Option) error {
			return second(activities.NewSubProcess("s", o...))
		}, activities.SubProcessOption(nil), lanes.LaneSetOption(nil)),
		p + "NewUserTask": generic(func(o ...options.Option) error {
			return second(activities.NewUserTask("t", append([]options.Option{
				activities.WithRenderer(consinpRenderer(t)),
				activities.WithOutput("out", "string", true),
			}, o...)...))
		}, activities.UsrTaskOption(nil)),

		p + "NewStandardLoop": {own: func(withNil bool) error {
			return second(activities.NewStandardLoop(f.boolExpr,
				ownOptions[activities.StandardLoopOption](withNil)...))
		}},
		p + "NewMultiInstance": {own: func(withNil bool) error {
			return second(activities.NewMultiInstance(append(
				[]activities.MultiInstanceOption{
					activities.WithInputCollection("list", "one"),
				},
				ownOptions[activities.MultiInstanceOption](withNil)...)...))
		}},
		p + "WithLoopResultMap": {own: func(withNil bool) error {
			return second(activities.NewStandardLoop(f.boolExpr,
				activities.WithLoopResultMap("all", "one", f.boolExpr,
					ownOptions[activities.MapOption](withNil)...)))
		}},
		p + "WithResultMap": {own: func(withNil bool) error {
			return second(activities.NewMultiInstance(
				activities.WithInputCollection("list", "one"),
				activities.WithResultMap("all", "res", f.boolExpr,
					ownOptions[activities.MapOption](withNil)...)))
		}},
		p + "WithTransaction": {own: func(withNil bool) error {
			return subProcess(activities.WithTransaction(
				ownOptions[activities.TransactionOption](withNil)...))
		}},
	}
}

func consinpRenderer(t *testing.T) hi.Renderer {
	t.Helper()

	r, err := consinp.NewRenderer(consinp.WithStringInput("out", "out"))
	require.NoError(t, err)

	return r
}

func dataCases(t *testing.T) map[string]nilOptionCase {
	t.Helper()

	f := newFixtures(t)
	const p = "pkg/model/data."

	iae := func() *data.ItemAwareElement {
		return data.MustItemAwareElement(f.item, data.ReadyDataState)
	}

	return map[string]nilOptionCase{
		p + "NewAssignment": generic(func(o ...options.Option) error {
			return second(data.NewAssignment(f.boolExpr, "to", o...))
		}),
		p + "NewAssociation": generic(func(o ...options.Option) error {
			return second(data.NewAssociation(iae(), append(
				[]options.Option{data.WithSource(iae())}, o...)...))
		}),
		p + "NewExpression": generic(func(o ...options.Option) error {
			return second(data.NewExpression(o...))
		}),
		p + "NewIAE": generic(func(o ...options.Option) error {
			return second(data.NewIAE(append(
				[]options.Option{data.WithIDefinition(values.NewVariable(1))},
				o...)...))
		}, data.IAEOption(nil)),
		p + "NewIOSpec": generic(func(o ...options.Option) error {
			return second(data.NewIOSpec(o...))
		}),
		p + "NewItemAwareElement": generic(func(o ...options.Option) error {
			return second(data.NewItemAwareElement(
				f.item, data.ReadyDataState, o...))
		}),
		p + "NewItemDefinition": generic(func(o ...options.Option) error {
			return second(data.NewItemDefinition(values.NewVariable(1), o...))
		}),
		p + "NewProperty": generic(func(o ...options.Option) error {
			return second(data.NewProperty(
				"prop", f.item, data.ReadyDataState, o...))
		}),
		p + "NewSrcState": generic(func(o ...options.Option) error {
			return second(data.NewSrcState("state", o...))
		}),
		p + "NewTextExpression": generic(func(o ...options.Option) error {
			return second(data.NewTextExpression("lang", "body", o...))
		}),
		p + "ReadyValueParameter": generic(func(o ...options.Option) error {
			return second(data.ReadyValueParameter(
				"param", values.NewVariable(1), o...))
		}),
		p + "NewParameter": {own: func(withNil bool) error {
			return second(data.NewParameter("param", iae(),
				ownOptions[data.ParameterOption](withNil)...))
		}},
		p + "WithIAE": generic(func(o ...options.Option) error {
			return second(data.NewProp("prop", data.WithIAE(append(
				[]options.Option{data.WithIDefinition(values.NewVariable(1))},
				o...)...)))
		}),
		p + "WithIDefinition": generic(func(o ...options.Option) error {
			return second(data.NewIAE(
				data.WithIDefinition(values.NewVariable(1), o...)))
		}),
		"pkg/model/data/goexpr.New": generic(func(o ...options.Option) error {
			return second(goexpr.New(nil, f.item,
				func(context.Context, data.Source) (data.Value, error) {
					return nil, nil
				}, o...))
		}, goexpr.GExpOption(nil)),
		"pkg/model/expression/lite.Expr": generic(
			func(o ...options.Option) error {
				return second(lite.Expr("x == 1", o...))
			}),
		"pkg/model/expression/lite.Cond": generic(
			func(o ...options.Option) error {
				return second(lite.Cond("x == 1", o...))
			}),
	}
}

func eventCases(t *testing.T) map[string]nilOptionCase {
	t.Helper()

	f := newFixtures(t)
	const p = "pkg/model/events."

	signalDef := func() flow.EventDefinition {
		d, err := events.NewSignalEventDefinition(f.signal)
		require.NoError(t, err)

		return d
	}

	task := func() flow.ActivityNode {
		tsk, err := activities.NewManualTask("host")
		require.NoError(t, err)

		return tsk
	}

	compensation := func() *events.CompensationEventDefinition {
		d, err := events.NewCompensationEventDefinition(nil, true)
		require.NoError(t, err)

		return d
	}

	handler := func() flow.ActivityNode {
		tsk, err := activities.NewManualTask("undo",
			activities.WithCompensation())
		require.NoError(t, err)

		return tsk
	}

	cErr, err := bpmncommon.NewError("err", "code", f.item)
	require.NoError(t, err)

	escalation, err := events.NewEscalation("esc", "code", f.item)
	require.NoError(t, err)

	return map[string]nilOptionCase{
		p + "NewStartEvent": generic(func(o ...options.Option) error {
			return second(events.NewStartEvent("e", o...))
		}, data.PropertyOption(nil), events.CatchOption(nil)),
		p + "NewEndEvent": generic(func(o ...options.Option) error {
			return second(events.NewEndEvent("e", o...))
		}, data.PropertyOption(nil), events.ThrowOption(nil)),
		p + "NewBoundaryEvent": generic(func(o ...options.Option) error {
			return second(events.NewBoundaryEvent(
				"e", task(), signalDef(), true, o...))
		}, events.CatchOption(nil)),
		p + "NewCompensationBoundaryEvent": generic(
			func(o ...options.Option) error {
				return second(events.NewCompensationBoundaryEvent(
					"e", task(), compensation(), handler(), o...))
			}, events.CatchOption(nil)),
		p + "NewIntermediateCatchEvent": generic(
			func(o ...options.Option) error {
				return second(events.NewIntermediateCatchEvent(
					"e", signalDef(), o...))
			}, events.CatchOption(nil)),
		p + "NewIntermediateThrowEvent": generic(
			func(o ...options.Option) error {
				return second(events.NewIntermediateThrowEvent(
					"e", signalDef(), o...))
			}, events.ThrowOption(nil)),
		p + "NewImplicitThrowEvent": generic(
			func(o ...options.Option) error {
				return second(events.NewImplicitThrowEvent(
					"e", signalDef(), o...))
			}, events.ThrowOption(nil)),
		p + "NewCancelEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewCancelEventDefinition(o...))
			}),
		p + "NewCompensationEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewCompensationEventDefinition(
					nil, true, o...))
			}),
		p + "NewConditionalEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewConditionalEventDefinition(
					f.boolExpr, o...))
			}),
		p + "NewAnyErrorEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewAnyErrorEventDefinition(o...))
			}),
		p + "NewErrorEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewErrorEventDefinition(cErr, o...))
			}),
		p + "NewEscalation": generic(func(o ...options.Option) error {
			return second(events.NewEscalation("esc", "code", f.item, o...))
		}),
		p + "NewEscalationEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewEscalationEventDefinition(
					escalation, o...))
			}),
		p + "NewLinkEventDefinition": generic(func(o ...options.Option) error {
			return second(events.NewLinkEventDefinition("link", o...))
		}),
		p + "NewMessageEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewMessageEventDefinition(
					f.message, nil, o...))
			}),
		p + "NewSignal": generic(func(o ...options.Option) error {
			return second(events.NewSignal("sig", f.item, o...))
		}),
		p + "NewSignalEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewSignalEventDefinition(f.signal, o...))
			}),
		p + "NewTerminateEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewTerminateEventDefinition(o...))
			}),
		p + "NewTimerEventDefinition": generic(
			func(o ...options.Option) error {
				return second(events.NewTimerEventDefinition(
					nil, nil, timerExpr(t), o...))
			}),
		p + "NewISO8601Timer": generic(func(o ...options.Option) error {
			return second(events.NewISO8601Timer("PT1S", o...))
		}),
		p + "NewISO8601TimerExpr": generic(func(o ...options.Option) error {
			return second(events.NewISO8601TimerExpr(
				events.Duration, f.boolExpr, o...))
		}),
	}
}

// timerExpr returns an expression fit for a timer's duration.
func timerExpr(t *testing.T) data.FormalExpression {
	t.Helper()

	e, err := goexpr.New(nil,
		data.MustItemDefinition(values.NewVariable(time.Second)),
		func(context.Context, data.Source) (data.Value, error) {
			return nil, nil
		})
	require.NoError(t, err)

	return e
}

func modelCases(t *testing.T) map[string]nilOptionCase {
	t.Helper()

	f := newFixtures(t)

	const (
		art = "pkg/model/artifacts."
		com = "pkg/model/bpmncommon."
		gw  = "pkg/model/gateways."
		hum = "pkg/model/hinteraction."
		do  = "pkg/model/data_objects."
		ds  = "pkg/model/data_stores."
	)

	id := foundation.MustBaseElement()

	param, err := bpmncommon.NewResourceParameter("p", "string", false)
	require.NoError(t, err)

	resource, err := bpmncommon.NewResource("res", param)
	require.NoError(t, err)

	lane := func() *lanes.Lane {
		l, err := lanes.NewLane("lane", nil, "", nil)
		require.NoError(t, err)

		return l
	}

	iae := func() []*data.ItemAwareElement {
		return []*data.ItemAwareElement{data.MustItemAwareElement(
			f.item, data.ReadyDataState)}
	}

	source := func() flow.AssociationSource {
		n := mockflow.NewMockAssociationSource(t)
		n.EXPECT().Outputs().Return(iae()).Maybe()
		n.EXPECT().BindOutgoing(mock.Anything).Return(nil).Maybe()

		return n
	}

	target := func() flow.AssociationTarget {
		n := mockflow.NewMockAssociationTarget(t)
		n.EXPECT().ID().Return("target").Maybe()
		n.EXPECT().Inputs().Return(iae()).Maybe()
		n.EXPECT().BindIncoming(mock.Anything).Return(nil).Maybe()

		return n
	}

	dataObject := func() *dataobjects.DataObject {
		o, err := dataobjects.New("obj", f.item, data.ReadyDataState)
		require.NoError(t, err)

		return o
	}

	storeRef := func() *datastores.DataStoreReference {
		r, err := datastores.New("ref", "store", f.item, data.ReadyDataState)
		require.NoError(t, err)

		return r
	}

	// inputID is the id of the input the target-input forms name.
	inputID := func(in []*data.ItemAwareElement) string { return in[0].ID() }

	// namedTarget is a target whose input keeps one id over the calls.
	namedTarget := func() (flow.AssociationTarget, string) {
		in := iae()
		n := mockflow.NewMockAssociationTarget(t)
		n.EXPECT().ID().Return("target").Maybe()
		n.EXPECT().Inputs().Return(in).Maybe()
		n.EXPECT().BindIncoming(mock.Anything).Return(nil).Maybe()

		return n, inputID(in)
	}

	return map[string]nilOptionCase{
		art + "NewGroup": generic(func(o ...options.Option) error {
			return second(artifacts.NewGroup("cat", o...))
		}),
		art + "NewAssociation": generic(func(o ...options.Option) error {
			return second(artifacts.NewAssociation(
				id, id, artifacts.DirectionNone, o...))
		}),
		art + "NewCategory": generic(func(o ...options.Option) error {
			return second(artifacts.NewCategory("cat", o...))
		}),
		art + "NewCategoryValue": generic(func(o ...options.Option) error {
			return second(artifacts.NewCategoryValue("v", o...))
		}),
		art + "NewTextAnnotation": generic(func(o ...options.Option) error {
			return second(artifacts.NewTextAnnotation("text", "", o...))
		}),
		com + "NewCallableElement": generic(func(o ...options.Option) error {
			return second(bpmncommon.NewCallableElement("c", o...))
		}),
		com + "NewCorrelationKey": generic(func(o ...options.Option) error {
			return second(bpmncommon.NewCorrelationKey("key",
				[]bpmncommon.CorrelationProperty{*correlationProperty(t, f)},
				o...))
		}),
		com + "NewCorrelationProperty": generic(
			func(o ...options.Option) error {
				return second(bpmncommon.NewCorrelationProperty(
					"prop", "string",
					[]bpmncommon.CorrelationPropertyRetrievalExpression{
						*correlationExpr(t, f),
					}, o...))
			}),
		com + "NewCorrelationPropertyRetrievalExpression": generic(
			func(o ...options.Option) error {
				return second(
					bpmncommon.NewCorrelationPropertyRetrievalExpression(
						f.boolExpr, f.message, o...))
			}),
		com + "NewError": generic(func(o ...options.Option) error {
			return second(bpmncommon.NewError("err", "code", f.item, o...))
		}),
		com + "NewMessage": generic(func(o ...options.Option) error {
			return second(bpmncommon.NewMessage("msg", f.item, o...))
		}),
		"pkg/model/flow.NewBaseElement": generic(
			func(o ...options.Option) error {
				return second(flow.NewBaseElement("e", o...))
			}),
		"pkg/model/flow.NewBaseNode": generic(func(o ...options.Option) error {
			return second(flow.NewBaseNode("n", o...))
		}),
		"pkg/model/flow.Link": generic(func(o ...options.Option) error {
			start, err := events.NewStartEvent("s")
			require.NoError(t, err)

			end, err := events.NewEndEvent("e")
			require.NoError(t, err)

			return second(flow.Link(start, end, o...))
		}, options.NameOption(nil)),
		"pkg/model/foundation.NewBaseElement": generic(
			func(o ...options.Option) error {
				return second(foundation.NewBaseElement(o...))
			}),
		gw + "New": generic(func(o ...options.Option) error {
			return second(gateways.New(o...))
		}, gateways.GatewayOption(nil), options.NameOption(nil)),
		gw + "NewComplexGateway": generic(func(o ...options.Option) error {
			return second(gateways.NewComplexGateway(append(
				[]options.Option{gateways.WithActivationThreshold(1)},
				o...)...))
		}, gateways.ComplexOption(nil)),
		gw + "NewEventBasedGateway": generic(func(o ...options.Option) error {
			return second(gateways.NewEventBasedGateway(o...))
		}, gateways.EventBasedOption(nil)),
		gw + "NewExclusiveGateway": generic(func(o ...options.Option) error {
			return second(gateways.NewExclusiveGateway(o...))
		}, gateways.GatewayOption(nil)),
		gw + "NewInclusiveGateway": generic(func(o ...options.Option) error {
			return second(gateways.NewInclusiveGateway(o...))
		}, gateways.GatewayOption(nil)),
		gw + "NewParallelGateway": generic(func(o ...options.Option) error {
			return second(gateways.NewParallelGateway(o...))
		}, gateways.GatewayOption(nil)),
		gw + "NewTriple": {own: func(withNil bool) error {
			return second(gateways.NewTriple(1,
				ownOptions[gateways.TripleOption](withNil)...))
		}},
		hum + "NewResourceRole": generic(func(o ...options.Option) error {
			return second(hi.NewResourceRole("r", resource, nil, nil, o...))
		}),
		hum + "NewPerformer": generic(func(o ...options.Option) error {
			return second(hi.NewPerformer("r", resource, nil, nil, o...))
		}),
		hum + "NewHumanPerformer": generic(func(o ...options.Option) error {
			return second(hi.NewHumanPerformer("r", resource, nil, nil, o...))
		}),
		hum + "NewPotentialOwner": generic(func(o ...options.Option) error {
			return second(hi.NewPotentialOwner("r", resource, nil, nil, o...))
		}),
		hum + "NewResourceAssignmentExpression": generic(
			func(o ...options.Option) error {
				return second(hi.NewResourceAssignmentExpression(
					f.boolExpr, o...))
			}),
		"pkg/model/hinteraction/consinp.NewRenderer": generic(
			func(o ...options.Option) error {
				return second(consinp.NewRenderer(append([]options.Option{
					consinp.WithStringInput("out", "out"),
				}, o...)...))
			}),
		"pkg/model/lanes.NewLane": generic(func(o ...options.Option) error {
			return second(lanes.NewLane("lane", nil, "", nil, o...))
		}),
		"pkg/model/lanes.NewLaneSet": generic(func(o ...options.Option) error {
			return second(lanes.NewLaneSet(
				"set", []*lanes.Lane{lane()}, o...))
		}),
		"pkg/model/options.CheckNil": generic(func(o ...options.Option) error {
			return options.CheckNil("fn", o...)
		}),
		"pkg/model/process.New": generic(func(o ...options.Option) error {
			return second(process.New("p", o...))
		}, data.PropertyOption(nil), activities.RoleOption(nil),
			lanes.LaneSetOption(nil), data.IOSpecOption(nil)),
		"pkg/model/service.NewOperation": generic(
			func(o ...options.Option) error {
				return second(service.NewOperation("op", nil, nil, nil, o...))
			}),
		"pkg/model/service/gooper.New": {own: func(withNil bool) error {
			return second(gooper.New("op", noopOperation,
				ownOptions[gooper.Option](withNil)...))
		}},

		do + "New": generic(func(o ...options.Option) error {
			return second(dataobjects.New(
				"obj", f.item, data.ReadyDataState, o...))
		}),
		do + "DataObject.AssociateSource": generic(
			func(o ...options.Option) error {
				return dataObject().AssociateSource(
					source(), []string{"item"}, nil, o...)
			}),
		do + "DataObject.AssociateTarget": generic(
			func(o ...options.Option) error {
				return dataObject().AssociateTarget(target(), nil, o...)
			}),
		do + "DataObject.AssociateTargetInput": generic(
			func(o ...options.Option) error {
				n, in := namedTarget()

				return dataObject().AssociateTargetInput(n, in, nil, o...)
			}),
		ds + "New": generic(func(o ...options.Option) error {
			return second(datastores.New(
				"ref", "store", f.item, data.ReadyDataState, o...))
		}),
		ds + "DataStoreReference.AssociateSource": generic(
			func(o ...options.Option) error {
				return storeRef().AssociateSource(
					source(), []string{"item"}, nil, o...)
			}),
		ds + "DataStoreReference.AssociateTarget": generic(
			func(o ...options.Option) error {
				return storeRef().AssociateTarget(target(), nil, o...)
			}),
		ds + "DataStoreReference.AssociateTargetInput": generic(
			func(o ...options.Option) error {
				n, in := namedTarget()

				return storeRef().AssociateTargetInput(n, in, nil, o...)
			}),
	}
}

func correlationProperty(
	t *testing.T, f fixtures,
) *bpmncommon.CorrelationProperty {
	t.Helper()

	p, err := bpmncommon.NewCorrelationProperty("prop", "string",
		[]bpmncommon.CorrelationPropertyRetrievalExpression{
			*correlationExpr(t, f),
		})
	require.NoError(t, err)

	return p
}

func correlationExpr(
	t *testing.T, f fixtures,
) *bpmncommon.CorrelationPropertyRetrievalExpression {
	t.Helper()

	e, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(
		f.boolExpr, f.message)
	require.NoError(t, err)

	return e
}

func runtimeCases(t *testing.T) map[string]nilOptionCase {
	t.Helper()

	engine := func() *thresher.Thresher {
		th, err := thresher.New("engine")
		require.NoError(t, err)

		return th
	}

	proc := func() *process.Process {
		p, err := process.New("p")
		require.NoError(t, err)

		start, err := events.NewStartEvent("s")
		require.NoError(t, err)

		end, err := events.NewEndEvent("e")
		require.NoError(t, err)

		require.NoError(t, p.Add(start))
		require.NoError(t, p.Add(end))

		_, err = flow.Link(start, end)
		require.NoError(t, err)

		return p
	}

	// started is a running engine with one registered process.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	th := engine()
	reg, err := th.RegisterProcess(proc())
	require.NoError(t, err)
	require.NoError(t, th.Run(ctx))

	return map[string]nilOptionCase{
		"pkg/datastore/memstore.New": {ignores: true,
			own: func(withNil bool) error {
				require.NotNil(t,
					memstore.New(ownOptions[memstore.Option](withNil)...))

				return nil
			}},
		"pkg/messaging/membroker.New": {ignores: true,
			own: func(withNil bool) error {
				require.NotNil(t,
					membroker.New(ownOptions[membroker.Option](withNil)...))

				return nil
			}},
		"pkg/repository/memrepo.New": {ignores: true,
			own: func(withNil bool) error {
				require.NotNil(t,
					memrepo.New(ownOptions[memrepo.Option](withNil)...))

				return nil
			}},
		"pkg/observability/memmetrics.New": {ignores: true,
			own: func(withNil bool) error {
				require.NotNil(t,
					memmetrics.New(ownOptions[memmetrics.Option](withNil)...))

				return nil
			}},
		"pkg/script/gofunc.New": {own: func(withNil bool) error {
			return second(gofunc.New(ownOptions[gofunc.Option](withNil)...))
		}},
		"pkg/thresher.New": {own: func(withNil bool) error {
			return second(thresher.New(
				"engine", ownOptions[thresher.Option](withNil)...))
		}},
		"pkg/thresher.Thresher.RegisterProcess": {own: func(withNil bool) error {
			return second(engine().RegisterProcess(
				proc(), ownOptions[thresher.RegisterOption](withNil)...))
		}},
		"pkg/thresher.Thresher.StartProcess": {own: func(withNil bool) error {
			return second(th.StartProcess(
				reg, ownOptions[thresher.StartOption](withNil)...))
		}},
		"pkg/thresher.Thresher.StartLatest": {own: func(withNil bool) error {
			return second(th.StartLatest(
				reg.Key(), ownOptions[thresher.StartOption](withNil)...))
		}},
		"pkg/thresher.Thresher.StartVersion": {own: func(withNil bool) error {
			return second(th.StartVersion(
				reg.Key(), 1, ownOptions[thresher.StartOption](withNil)...))
		}},
	}
}
