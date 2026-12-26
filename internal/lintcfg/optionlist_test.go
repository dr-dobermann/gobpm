package lintcfg

import (
	"go/ast"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOptionConstructorsAreListed makes sure that every exported function and
// method of pkg that takes options has a case in nilOptionCases, so that
// TestNilOptionNeverPanics calls it with a nil one (FIX-043 §5).
func TestOptionConstructorsAreListed(t *testing.T) {
	collected := optionTakers(t)

	listed := make([]string, 0, len(nilOptionCases(t)))
	for key := range nilOptionCases(t) {
		listed = append(listed, key)
	}

	sort.Strings(listed)

	require.Equal(t, collected, listed,
		"the functions of pkg with variadic options (left) and the cases of "+
			"TestNilOptionNeverPanics (right) differ")
}

// optionTakers returns the sorted keys of the exported functions and methods of
// pkg whose variadic parameter is of an option type. Must… twins and errs.New
// are left out.
func optionTakers(t *testing.T) []string {
	t.Helper()

	var out []string

	for _, src := range librarySources(t, "pkg") {
		for _, decl := range src.file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || !fd.Name.IsExported() ||
				strings.HasPrefix(fd.Name.Name, "Must") ||
				!takesOptions(fd) {
				continue
			}

			if key := funcKey(src.dir, fd); key != "pkg/errs.New" {
				out = append(out, key)
			}
		}
	}

	sort.Strings(out)

	return out
}

// takesOptions tells whether the function has a variadic parameter whose type
// is named Option or …Option.
func takesOptions(fd *ast.FuncDecl) bool {
	for _, field := range fd.Type.Params.List {
		variadic, ok := field.Type.(*ast.Ellipsis)
		if ok && strings.HasSuffix(typeName(variadic.Elt), "Option") {
			return true
		}
	}

	return false
}
