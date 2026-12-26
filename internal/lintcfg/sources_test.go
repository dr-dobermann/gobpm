package lintcfg

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// sourceFile is one parsed, hand-written, non-test source file of the library.
type sourceFile struct {
	file *ast.File
	fset *token.FileSet
	dir  string // slash-separated, relative to the repository root
}

// librarySources parses every hand-written, non-test Go file below the roots,
// which are relative to the repository root. Generated files (the mocks) are
// left out.
func librarySources(t *testing.T, roots ...string) []sourceFile {
	t.Helper()

	var (
		repo = repoRoot(t)
		out  []sourceFile
	)

	for _, root := range roots {
		err := filepath.WalkDir(filepath.Join(repo, root),
			func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}

				if d.IsDir() || !strings.HasSuffix(path, ".go") ||
					strings.HasSuffix(path, "_test.go") {
					return nil
				}

				fset := token.NewFileSet()

				f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
				if err != nil {
					return err
				}

				if ast.IsGenerated(f) {
					return nil
				}

				rel, err := filepath.Rel(repo, filepath.Dir(path))
				if err != nil {
					return err
				}

				out = append(out, sourceFile{
					file: f,
					fset: fset,
					dir:  filepath.ToSlash(rel),
				})

				return nil
			})
		require.NoError(t, err)
	}

	require.NotEmpty(t, out)

	return out
}

// funcKey names a function as dir.Func, and a method as dir.Type.Method.
func funcKey(dir string, fd *ast.FuncDecl) string {
	name := fd.Name.Name

	if fd.Recv != nil && len(fd.Recv.List) != 0 {
		name = typeName(fd.Recv.List[0].Type) + "." + name
	}

	return dir + "." + name
}

// typeName returns the bare name of a type expression: without the package
// qualifier, the pointer star and the type parameters.
func typeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.StarExpr:
		return typeName(e.X)
	case *ast.IndexExpr:
		return typeName(e.X)
	case *ast.IndexListExpr:
		return typeName(e.X)
	}

	return ""
}
