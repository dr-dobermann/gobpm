package model_test

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/tasks"
)

// A node is shared by all executions of its instance, so a delivery to one of them must
// not leave a trace in it (ADR-006, §2.9.1). The two tests here hold that for every node
// that takes deliveries: the first delivers to each and looks at the node, the second
// keeps the list of the first complete (FIX-050 T-8).

type delivered struct {
	node eventproc.EventProcessor
	eDef flow.EventDefinition
}

func receivers(t *testing.T) map[string]delivered {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	item := data.MustItemDefinition(values.NewVariable("payload"),
		foundation.WithID("item"))
	result := []data.Data{data.MustParameter("result",
		data.MustItemAwareElement(item, data.ReadyDataState))}
	msg := bpmncommon.MustMessage("msg", item)

	catch, err := events.NewMessageEventDefinition(msg, nil)
	require.NoError(t, err)

	fired, err := events.NewMessageEventDefinition(
		bpmncommon.MustMessage("msg", data.MustItemDefinition(
			values.NewVariable("arrived"), foundation.WithID("item"))),
		nil, foundation.WithID(catch.ID()))
	require.NoError(t, err)

	must := func(n eventproc.EventProcessor, err error) eventproc.EventProcessor {
		require.NoError(t, err)

		return n
	}
	of := func(eDef flow.EventDefinition) func(
		eventproc.EventProcessor, error,
	) delivered {
		return func(n eventproc.EventProcessor, err error) delivered {
			return delivered{node: must(n, err), eDef: eDef}
		}
	}

	host, err := activities.NewUserTask("host",
		activities.WithOutput("result", "string", true),
		activities.WithoutParams())
	require.NoError(t, err)

	arm, err := events.NewIntermediateCatchEvent("arm", catch)
	require.NoError(t, err)

	gate, err := gateways.NewEventBasedGateway()
	require.NoError(t, err)

	_, err = flow.Link(gate, arm)
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", events.WithMessageTrigger(catch))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	fromCatch, fromScope := of(fired), of(fired)

	ut, utErr := activities.NewUserTask("ut",
		activities.WithOutput("result", "string", true),
		activities.WithoutParams())
	st, stErr := activities.NewServiceTask("st",
		service.MustOperation("op", nil, nil, nil),
		activities.WithWorker("w"), activities.WithoutParams())
	ca, caErr := activities.NewCallActivity("ca", "called")
	rt, rtErr := activities.NewReceiveTask("rt", msg, activities.WithoutParams())
	sp, spErr := activities.NewSubProcess("sp")
	ic, icErr := events.NewIntermediateCatchEvent("ic", catch)
	be, beErr := events.NewBoundaryEvent("be", host, catch, true)
	it, itErr := events.NewIntermediateThrowEvent("it", catch)
	ie, ieErr := events.NewImplicitThrowEvent("ie", catch)

	return map[string]delivered{
		"activities.UserTask":    of(interactor.NewTaskCompletion(result))(ut, utErr),
		"activities.ServiceTask": of(tasks.NewWorkerComplete("j", result))(st, stErr),
		"activities.CallActivity": of(
			exec.NewCallOutcome(nil, fmt.Errorf("the call fails")))(ca, caErr),
		"activities.ReceiveTask":        fromCatch(rt, rtErr),
		"activities.SubProcess":         fromScope(sp, spErr),
		"events.StartEvent":             fromCatch(start, nil),
		"events.IntermediateCatchEvent": fromCatch(ic, icErr),
		"events.BoundaryEvent":          fromCatch(be, beErr),
		"events.EndEvent":               fromScope(end, nil),
		"events.IntermediateThrowEvent": fromScope(it, itErr),
		"events.ImplicitThrowEvent":     fromScope(ie, ieErr),
		"gateways.EventBasedGateway":    fromCatch(gate, nil),
	}
}

func TestADeliveryLeavesNoTraceInTheNode(t *testing.T) {
	for name, d := range receivers(t) {
		t.Run(name, func(t *testing.T) {
			before := dump(d.node)

			require.NoError(t, d.node.ProcessEvent(context.Background(), d.eDef))
			require.Equal(t, before, dump(d.node))
		})
	}
}

// The dump sees what a node could keep: a value behind a pointer, in a slice, in a map
// and in an interface, and another pointer to an equal value.
func TestTheDumpSeesEveryChange(t *testing.T) {
	type node struct {
		p   *int
		any any
		m   map[string]*int
		s   []int
	}

	n := &node{p: new(int), m: map[string]*int{"k": new(int)}, s: []int{0}}

	for name, change := range map[string]func(){
		"pointer":   func() { *n.p++ },
		"an equal":  func() { n.p = new(*n.p) },
		"slice":     func() { n.s[0] = 1 },
		"map":       func() { *n.m["k"] = 1 },
		"interface": func() { n.any = exec.NewCallOutcome(nil, nil) },
	} {
		before := dump(n)
		change()
		require.NotEqual(t, before, dump(n), name)
	}
}

// dump writes all that v reaches, unexported fields included. Text shares nothing with
// what it describes.
func dump(v any) string {
	var b strings.Builder

	write(&b, reflect.ValueOf(v), map[uintptr]bool{})

	return b.String()
}

func write(b *strings.Builder, v reflect.Value, seen map[uintptr]bool) {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			b.WriteString("nil")

			return
		}

		// the address too: a node that keeps the delivered item in place of an
		// equal one of its own has changed.
		fmt.Fprintf(b, "&%#x", v.Pointer())

		if seen[v.Pointer()] {
			return
		}

		seen[v.Pointer()] = true

		write(b, v.Elem(), seen)

	case reflect.Interface:
		if v.IsNil() {
			b.WriteString("nil")

			return
		}

		b.WriteString(v.Elem().Type().String())
		write(b, v.Elem(), seen)

	case reflect.Struct:
		for i := range v.NumField() {
			fmt.Fprintf(b, "{%s:", v.Type().Field(i).Name)
			write(b, v.Field(i), seen)
			b.WriteString("}")
		}

	case reflect.Slice, reflect.Array:
		fmt.Fprintf(b, "[%d", v.Len())

		for i := range v.Len() {
			b.WriteString(" ")
			write(b, v.Index(i), seen)
		}

		b.WriteString("]")

	case reflect.Map:
		entries := make([]string, 0, v.Len())

		// a pointer in a map is written whole each time: the order of a map is random,
		// and with it which entry would come first.
		for it := v.MapRange(); it.Next(); {
			var e strings.Builder

			write(&e, it.Key(), maps.Clone(seen))
			e.WriteString("=")
			write(&e, it.Value(), maps.Clone(seen))

			entries = append(entries, e.String())
		}

		slices.Sort(entries)
		fmt.Fprintf(b, "map%v", entries)

	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		fmt.Fprintf(b, "%#x", v.Pointer())

	default:
		fmt.Fprintf(b, "%v", v)
	}
}

// TestEveryReceiverIsInTheList finds the exported types of the model that have
// ProcessEvent, their own or from a type they embed, also one of another package.
func TestEveryReceiverIsInTheList(t *testing.T) {
	takes, embeds := map[string]bool{}, map[string][]string{}

	require.NoError(t, filepath.WalkDir(".",
		func(path string, _ fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, ".go") ||
				strings.HasSuffix(path, "_test.go") {
				return err
			}

			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}

			noteReceivers(f, takes, embeds)

			return nil
		}))

	inherit(takes, embeds)

	var found []string

	for name := range takes {
		if _, typ, _ := strings.Cut(name, "."); ast.IsExported(typ) {
			found = append(found, name)
		}
	}

	require.ElementsMatch(t, found, slices.Collect(maps.Keys(receivers(t))))
}

// A type takes deliveries if a type that it embeds does, at any depth and in any package.
func TestAnEmbeddedReceiverIsFound(t *testing.T) {
	takes, embeds := map[string]bool{}, map[string][]string{}

	for _, src := range []string{
		"package activities; type Outer struct { *Middle }; " +
			"type Middle struct { events.Base }; type Other struct { b events.Base }",
		"package events; type Base struct{}; func (b *Base) ProcessEvent() {}",
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "", src, 0)
		require.NoError(t, err)

		noteReceivers(f, takes, embeds)
	}

	inherit(takes, embeds)

	require.Equal(t, map[string]bool{
		"events.Base": true, "activities.Middle": true, "activities.Outer": true,
	}, takes)
}

// noteReceivers notes the types of f that have ProcessEvent, and what its types embed.
func noteReceivers(f *ast.File, takes map[string]bool, embeds map[string][]string) {
	pkg := f.Name.Name

	ast.Inspect(f, func(n ast.Node) bool {
		switch d := n.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil && d.Name.Name == "ProcessEvent" {
				takes[typeName(pkg, d.Recv.List[0].Type)] = true
			}

		case *ast.TypeSpec:
			st, ok := d.Type.(*ast.StructType)
			if !ok {
				return true
			}

			for _, field := range st.Fields.List {
				if len(field.Names) == 0 {
					name := pkg + "." + d.Name.Name
					embeds[name] = append(embeds[name], typeName(pkg, field.Type))
				}
			}
		}

		return true
	})
}

// inherit adds to takes every type that embeds one of them.
func inherit(takes map[string]bool, embeds map[string][]string) {
	for changed := true; changed; {
		changed = false

		for name, ee := range embeds {
			if !takes[name] &&
				slices.ContainsFunc(ee, func(e string) bool { return takes[e] }) {
				takes[name], changed = true, true
			}
		}
	}
}

// typeName is the name of a type with its package; pkg is the one it is used in.
func typeName(pkg string, e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return typeName(pkg, x.X)
	case *ast.Ident:
		return pkg + "." + x.Name
	case *ast.SelectorExpr:
		if from, ok := x.X.(*ast.Ident); ok {
			return from.Name + "." + x.Sel.Name
		}
	}

	return ""
}
