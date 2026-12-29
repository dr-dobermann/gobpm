package lintcfg

import (
	"go/ast"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const errsImport = `"github.com/dr-dobermann/gobpm/pkg/errs"`

// sanctionedPanics lists every function outside a Must… one that may panic,
// with the reason. Each guards a state only a defect of the engine can produce
// (FIX-043 §3.2.13).
var sanctionedPanics = map[string]string{
	"pkg/model/activities.task.getParams": "a parameter the engine itself " +
		"declared is missing",
	"internal/scope.New": "the engine builds its own root scope",
	"internal/enginert.defaultExprRegistry": "the registry is filled with " +
		"the engine's own languages",
	"internal/enginert.emptyScriptRegistry": "an empty registry cannot " +
		"refuse anything",
	"pkg/model/data/adapters.Register": "the factory runs only for the type " +
		"it was registered under",
	"pkg/model/data/adapters.given": "every value is resolved to the type " +
		"of its place before it is stored",
	"internal/eventproc.EventWaiterState.String": "every state is set by the " +
		"engine",
	"pkg/errs.Panic": "the one door to the built-in panic",
}

// TestPanicsAreSanctioned keeps library code from panicking on anything a
// caller can cause: every call of errs.Panic or of the built-in panic outside a
// Must… function has to be in sanctionedPanics (FIX-043 §5).
func TestPanicsAreSanctioned(t *testing.T) {
	found := map[string]bool{}

	for _, src := range librarySources(t, "pkg", "internal", "adapters",
		"runtime") {
		errsName := errsLocalName(src.file)

		for _, decl := range src.file.Decls {
			key := src.dir + ".<package level>"

			if fd, ok := decl.(*ast.FuncDecl); ok {
				if strings.HasPrefix(fd.Name.Name, "Must") {
					continue
				}

				key = funcKey(src.dir, fd)
			}

			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !isPanicCall(call, src.dir, errsName) {
					return true
				}

				found[key] = true

				if _, ok := sanctionedPanics[key]; !ok {
					t.Errorf("unsanctioned panic in %s at %s: return an "+
						"error instead", key, position(src, call))
				}

				return true
			})
		}
	}

	for key := range sanctionedPanics {
		require.Truef(t, found[key],
			"sanctionedPanics entry %q matches nothing: remove it", key)
	}
}

// errsLocalName returns the name the file imports pkg/errs under, or "".
func errsLocalName(f *ast.File) string {
	for _, imp := range f.Imports {
		if imp.Path.Value != errsImport {
			continue
		}

		if imp.Name != nil {
			return imp.Name.Name
		}

		return "errs"
	}

	return ""
}

// isPanicCall tells a call of the built-in panic or of errs.Panic.
func isPanicCall(call *ast.CallExpr, dir, errsName string) bool {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name == "panic" || (dir == "pkg/errs" && fun.Name == "Panic")

	case *ast.SelectorExpr:
		pkg, ok := fun.X.(*ast.Ident)

		return ok && errsName != "" && pkg.Name == errsName &&
			fun.Sel.Name == "Panic"
	}

	return false
}

// position renders the file:line of a node.
func position(src sourceFile, n ast.Node) string {
	p := src.fset.Position(n.Pos())

	return p.Filename + ":" + strconv.Itoa(p.Line)
}
