package instance

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
)

// Two spellings of a catcher that takes any error: without an Error, and with an Error that
// has no code.
const (
	noError = "<none>"
	noCode  = ""
)

func catching(t *testing.T, code string) *events.ErrorEventDefinition {
	t.Helper()

	if code == noError {
		d, err := events.NewAnyErrorEventDefinition()
		require.NoError(t, err)

		return d
	}

	e, err := bpmncommon.NewError("named", code, nil)
	require.NoError(t, err)

	d, err := events.NewErrorEventDefinition(e)
	require.NoError(t, err)

	return d
}

// failing is a task that fails with the code, or with an error of no code.
func failing(t *testing.T, code string) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New("fail", func(_ context.Context, _ service.DataReader,
		_ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		if code == noError {
			return nil, errors.New("a defect")
		}

		return nil, &events.BpmnError{Code: code}
	})
	require.NoError(t, err)

	st, err := activities.NewServiceTask("fail", op, activities.WithoutParams())
	require.NoError(t, err)

	return st
}

// guardErrors puts a boundary for each code on the host. A caught error leads to a task
// that counts in the map under the name of the boundary.
func guardErrors(
	t *testing.T, p *process.Process, host flow.ActivityNode,
	hits map[string]*atomic.Int32, codes ...string,
) {
	t.Helper()

	for _, code := range codes {
		name := host.Name() + ":" + code
		hits[name] = &atomic.Int32{}

		b, err := events.NewBoundaryEvent(name, host, catching(t, code), true)
		require.NoError(t, err)
		task := hitTask(t, "after "+name, hits[name], "", 0)
		end, err := events.NewEndEvent("end of " + name)
		require.NoError(t, err)

		for _, e := range []flow.Element{b, task, end} {
			require.NoError(t, p.Add(e))
		}
		linkAll(t, [2]flow.Element{b, task}, [2]flow.Element{task, end})
	}
}

func hitNames(hits map[string]*atomic.Int32) string {
	var names []string

	for n, h := range hits {
		if h.Load() > 0 {
			names = append(names, n)
		}
	}

	return strings.Join(names, ",")
}

// FIX-070 T-1: what a boundary without a code catches at its own activity.
func TestABoundaryWithoutACodeCatchesAnyError(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for name, tc := range map[string]struct {
		raised string
		codes  []string
		want   string
	}{
		"no error object":               {"E1", []string{noError}, "fail:" + noError},
		"an error without a code":       {"E1", []string{noCode}, "fail:" + noCode},
		"the matching code wins":        {"E1", []string{noError, "E1"}, "fail:E1"},
		"the matching code wins, first": {"E1", []string{"E1", noError}, "fail:E1"},
		"another code leaves it to any": {"E2", []string{"E1", noError}, "fail:" + noError},
		"a technical failure":           {noError, []string{noError, noCode}, ""},
		"an error with an empty code":   {"", []string{noError, noCode}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			hits := map[string]*atomic.Int32{}

			p, err := process.New("any-error")
			require.NoError(t, err)
			start, err := events.NewStartEvent("start")
			require.NoError(t, err)
			task := failing(t, tc.raised)

			require.NoError(t, p.Add(start))
			require.NoError(t, p.Add(task))
			linkAll(t, [2]flow.Element{start, task})
			guardErrors(t, p, task, hits, tc.codes...)

			inst := runInstance(t, p)
			require.Equal(t, tc.want, hitNames(hits))

			if tc.want == "" {
				require.Equal(t, 1, inst.OpenIncidents(), "a defect isn't swallowed")
			} else {
				require.Equal(t, Completed, inst.State())
			}
		})
	}
}

// FIX-070 T-2: the same up the scopes. The level comes before the code.
func TestAnyErrorUpTheScopes(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for name, tc := range map[string]struct {
		handler []string // the Error Event Sub-Processes in the Sub-Process
		outer   []string // the boundaries on it
		want    string
	}{
		"a boundary of the Sub-Process": {nil, []string{noError}, "body:" + noError},
		"a handler inside it":           {[]string{noError}, nil, "handler " + noError},
		"the handler with the code":     {[]string{noError, "E1"}, nil, "handler E1"},
		"the inner level wins":          {[]string{noCode}, []string{"E1"}, "handler " + noCode},
	} {
		t.Run(name, func(t *testing.T) {
			hits := map[string]*atomic.Int32{}

			sp, err := activities.NewSubProcess("body")
			require.NoError(t, err)
			sStart, err := events.NewStartEvent("s-start")
			require.NoError(t, err)
			task := failing(t, "E1")

			require.NoError(t, sp.Add(sStart))
			require.NoError(t, sp.Add(task))
			linkAll(t, [2]flow.Element{sStart, task})

			for _, code := range tc.handler {
				hits["handler "+code] = &atomic.Int32{}
				require.NoError(t, sp.Add(
					errorHandler(t, catching(t, code), hits["handler "+code])))
			}

			p, err := process.New("any-error-scopes")
			require.NoError(t, err)
			start, err := events.NewStartEvent("start")
			require.NoError(t, err)
			require.NoError(t, p.Add(start))
			require.NoError(t, p.Add(sp))
			linkAll(t, [2]flow.Element{start, sp})
			guardErrors(t, p, sp, hits, tc.outer...)

			inst := runInstance(t, p)
			require.Equal(t, tc.want, hitNames(hits))
			require.Equal(t, Completed, inst.State())
		})
	}
}

// errorHandler is an Event Sub-Process that the definition starts.
func errorHandler(
	t *testing.T, def *events.ErrorEventDefinition, hits *atomic.Int32,
) *activities.SubProcess {
	t.Helper()

	es, err := activities.NewSubProcess("on-error", activities.WithTriggeredByEvent())
	require.NoError(t, err)
	start, err := events.NewStartEvent("on-error-start", events.WithErrorTrigger(def))
	require.NoError(t, err)
	task := hitTask(t, "on-error-task", hits, "", 0)
	end, err := events.NewEndEvent("on-error-end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, task, end} {
		require.NoError(t, es.Add(e))
	}
	linkAll(t, [2]flow.Element{start, task}, [2]flow.Element{task, end})

	return es
}

// FIX-070 T-3: an Event Sub-Process of the Process itself catches an Error and an
// Escalation. The code of the thrower is looked for up to the last level.
func TestAHandlerOfTheProcessCatches(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	for name, nested := range map[string]bool{
		"thrown in the Process": false, "thrown in a Sub-Process": true,
	} {
		t.Run("an error "+name, func(t *testing.T) {
			var hits atomic.Int32

			inst := runInstance(t, rootHandlerProcess(t, nested, failing(t, "E1"),
				errorHandler(t, catching(t, "E1"), &hits)))
			require.Equal(t, Completed, inst.State())
			require.Zero(t, inst.OpenIncidents())
			require.EqualValues(t, 1, hits.Load())
		})

		t.Run("an escalation "+name, func(t *testing.T) {
			var hits, other atomic.Int32

			inst := runInstance(t, rootHandlerProcess(t, nested, escalateEnd(t, "S1"),
				escalationHandler(t, "", &other), escalationHandler(t, "S1", &hits)))
			require.Equal(t, Completed, inst.State())
			require.EqualValues(t, 1, hits.Load(), "the matching code wins")
			require.Zero(t, other.Load())
		})
	}
}

// rootHandlerProcess runs last in the Process, or in a Sub-Process of it. The handlers
// belong to the Process.
func rootHandlerProcess(
	t *testing.T, nested bool, last flow.Element, handlers ...*activities.SubProcess,
) *process.Process {
	t.Helper()

	p, err := process.New("root-handler")
	require.NoError(t, err)
	start, err := events.NewStartEvent("start")
	require.NoError(t, err)
	require.NoError(t, p.Add(start))

	for _, h := range handlers {
		require.NoError(t, p.Add(h))
	}

	if !nested {
		require.NoError(t, p.Add(last))
		linkAll(t, [2]flow.Element{start, last})

		return p
	}

	sp, err := activities.NewSubProcess("body")
	require.NoError(t, err)
	sStart, err := events.NewStartEvent("s-start")
	require.NoError(t, err)
	require.NoError(t, sp.Add(sStart))
	require.NoError(t, sp.Add(last))
	linkAll(t, [2]flow.Element{sStart, last})
	require.NoError(t, p.Add(sp))
	linkAll(t, [2]flow.Element{start, sp})

	return p
}

func escalationDef(t *testing.T, code string) *events.EscalationEventDefinition {
	t.Helper()

	e, err := events.NewEscalation("esc", code,
		data.MustItemDefinition(values.NewVariable(0)))
	require.NoError(t, err)
	d, err := events.NewEscalationEventDefinition(e)
	require.NoError(t, err)

	return d
}

func escalateEnd(t *testing.T, code string) *events.EndEvent {
	t.Helper()

	e, err := events.NewEndEvent("escalate",
		events.WithEscalationTrigger(escalationDef(t, code)))
	require.NoError(t, err)

	return e
}

func escalationHandler(
	t *testing.T, code string, hits *atomic.Int32,
) *activities.SubProcess {
	t.Helper()

	es, err := activities.NewSubProcess("on-esc-"+code, activities.WithTriggeredByEvent())
	require.NoError(t, err)
	start, err := events.NewStartEvent("on-esc-start",
		events.WithEscalationTrigger(escalationDef(t, code)))
	require.NoError(t, err)
	task := hitTask(t, "on-esc-task", hits, "", 0)
	end, err := events.NewEndEvent("on-esc-end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, task, end} {
		require.NoError(t, es.Add(e))
	}
	linkAll(t, [2]flow.Element{start, task}, [2]flow.Element{task, end})

	return es
}
