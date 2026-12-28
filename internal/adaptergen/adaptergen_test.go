package adaptergen

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// shapesDir is the package whose generated file is kept, so that it is also the expected
// one. `go generate` there writes it again.
const shapesDir = "testdata/shapes"

// module writes a module of its own with the given files and returns its directory. It
// finds this repository by a replace.
func module(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()

	root, err := filepath.Abs("../..")
	require.NoError(t, err)

	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	require.NoError(t, err)

	write(t, dir, "go.sum", string(sum))
	write(t, dir, "go.mod", `module example.com/app

go 1.27

require (
	example.com/other v0.0.0
	github.com/dr-dobermann/gobpm v0.0.0
)

replace (
	example.com/other => ./other
	github.com/dr-dobermann/gobpm => `+root+`
)
`)
	write(t, dir, "other/go.mod", "module example.com/other\n\ngo 1.27\n")
	write(t, dir, "other/other.go", `package other

type Raw struct {
	N      int
	hidden int
}

type Page[T any] struct {
	Items []T
	Next  *Page[T]
}
`)

	for name, text := range files {
		write(t, dir, name, text)
	}

	return dir
}

func write(t *testing.T, dir, name, text string) {
	t.Helper()

	file := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
	require.NoError(t, os.WriteFile(file, []byte(text), 0o600))
}

// generated runs the generator and returns the file it has written.
func generated(t *testing.T, dir, names string) string {
	t.Helper()

	var stderr bytes.Buffer

	require.Equal(t, 0, Main(dir, []string{"-type", names}, &stderr), stderr.String())
	require.Empty(t, stderr.String())

	src, err := os.ReadFile(filepath.Join(dir, fileName))
	require.NoError(t, err)

	return string(src)
}

// TestExpectedFile (SRD-098 T-8, T-11): the kept files, that of the example among them, are
// what the generator writes now, and it writes the same bytes again.
func TestExpectedFile(t *testing.T) {
	for dir, name := range map[string]string{
		shapesDir: "Root", "../../examples/native-structs": "Order",
	} {
		want, err := os.ReadFile(filepath.Join(dir, fileName))
		require.NoError(t, err)

		for range 2 {
			got, err := generate(dir, []string{name})
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))
		}
	}
}

// TestModuleOfItsOwn (SRD-098 T-8): the generator finds a package of the same module and
// one behind a replace, gives an import whose name is taken another one, repairs a file
// that doesn't compile any more, and leaves nothing else behind.
func TestModuleOfItsOwn(t *testing.T) {
	t.Parallel()

	dir := module(t, map[string]string{
		"near/near.go":     "package near\n\ntype Size struct{ W int }\n",
		"far/near/near.go": "package near\n\ntype Weight struct{ G int }\n",
		"app/app.go": `package app

import (
	near2 "example.com/app/far/near"
	"example.com/app/near"
	"example.com/other"
)

type Order struct {
	Size   near.Size
	Weight near2.Weight
	Page   other.Page[Line]
}

type Line struct{ ID string }

type data struct{}

func adapters() {}
`,
		"app/" + fileName: header + "\n\npackage app\n\nvar _ = Order{}.Renamed\n",
	})

	src := generated(t, filepath.Join(dir, "app"), " Order ,Line,Order")

	require.Contains(t, src, `adapters2 "github.com/dr-dobermann/gobpm/pkg/model/data/adapters"`)
	require.Contains(t, src, "Size   near.Size\n")
	require.Contains(t, src, "Weight near2.Weight\n")
	require.Contains(t, src, `near2 "example.com/app/far/near"`)
	require.Less(t, strings.Index(src, "*Line"), strings.Index(src, "*Order"),
		"the named types are sorted")
	require.Equal(t, 1, strings.Count(src, "} = Line{}"))

	left, err := os.ReadDir(filepath.Join(dir, "app"))
	require.NoError(t, err)
	require.Len(t, left, 2)

	info, err := os.Stat(filepath.Join(dir, "app", fileName))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

// TestUnfinishedPackage: what the tables don't need may be missing or wrong, the old file
// itself too, which may hold the marks of a merge.
func TestUnfinishedPackage(t *testing.T) {
	t.Parallel()

	dir := module(t, map[string]string{
		"app.go": "package app\n\n//go:build nothing\n\ntype L []U\n\ntype M []int\n\ntype Ring []Ring\n\n" +
			"type Order struct {\n\tN int\n\tl M\n\tR Ring\n}\n\n" +
			"func f() int { return \"s\" }\n\nvar x = missing()\n",
		fileName: header + "\n\npackage app\n\n<<<<<<< HEAD\nvar x\n=======\n",
	})

	require.Contains(t, generated(t, dir, "Order"), "l M\n")
}

// TestImportNames: an import gets a name of its own if the one it has means something else,
// and the file says it if it isn't the one that the package declares.
func TestImportNames(t *testing.T) {
	t.Parallel()

	dir := module(t, map[string]string{
		"q2/q.go":         "package q\n\ntype T struct{ N int }\n",
		"string/s.go":     "package string\n\ntype T struct{ N int }\n",
		"dash-ed/dash.go": "package dashed\n\ntype T struct{ N int }\n",
		"app.go": `package app

import (
	d "example.com/app/dash-ed"
	dep "example.com/app/q2"
	s "example.com/app/string"
)

type q int

type Order struct {
	Q dep.T
	S s.T
	D d.T
	N string
}
`,
	})

	src := generated(t, dir, "Order")
	require.Contains(t, src, `q2 "example.com/app/q2"`)
	require.Contains(t, src, `string2 "example.com/app/string"`)
	require.Contains(t, src, `dashed "example.com/app/dash-ed"`)
	require.Contains(t, src, "N string\n")
}

// TestLongChain: structs that lead to each other aren't lists in each other, however many.
func TestLongChain(t *testing.T) {
	t.Parallel()

	const n = maxVariants + 10

	var text strings.Builder

	text.WriteString("package app\n")

	for i := range n {
		fmt.Fprintf(&text, "\ntype N%d struct{ Next []*N%d }\n", i, i+1)
	}

	fmt.Fprintf(&text, "\ntype N%d struct{}\n", n)

	src := generated(t, module(t, map[string]string{"app.go": text.String()}), "N0")
	require.Equal(t, n, strings.Count(src, "adapters.Pointer["))
}

// TestOtherMethodOfPlatform: a method that has nothing to do with data.Value may differ
// between platforms.
func TestOtherMethodOfPlatform(t *testing.T) {
	t.Parallel()

	src := generated(t, module(t, map[string]string{
		"app.go":  "package app\n\ntype T struct{ F U }\n\ntype U int\n",
		"part.go": "//go:build !nothing\n\npackage app\n\nfunc (U) Other() {}\n",
	}), "T")
	require.Contains(t, src, `adapters.Field("F"`)
}

// TestManyVariants: the limit of the variants is one for each generic type.
func TestManyVariants(t *testing.T) {
	t.Parallel()

	const n = maxVariants - 10

	var text strings.Builder

	text.WriteString("package app\n\ntype A[T any] struct{ F T }\n\n" +
		"type B[T any] struct{ F T }\n\ntype Order struct {\n")

	for i := range n {
		fmt.Fprintf(&text, "\tA%d A[[%d]int]\n\tB%d B[[%d]int]\n", i, i, i, i)
	}

	text.WriteString("}\n")

	src := generated(t, module(t, map[string]string{"app.go": text.String()}), "Order")
	require.Equal(t, 2*n+1, strings.Count(src, "MustDescribe("))
}

// TestPlatforms (SRD-098 T-8): a type that differs between platforms may stand in a
// hidden field, whose name is all that the file needs; the file fits another target too.
func TestPlatforms(t *testing.T) {
	t.Parallel()

	const unix, other = "//go:build unix\n\npackage app\n\n", "//go:build !unix\n\npackage app\n\n"

	dir := module(t, map[string]string{
		"app.go": "package app\n\ntype Order struct {\n\tN      int\n" +
			"\thandle handle\n\talias  alias\n}\n",
		"on.go":  unix + "type handle struct{ fd int }\n\ntype alias = int\n",
		"off.go": other + "type handle struct{ ref uintptr }\n\ntype alias = string\n",
	})

	src := generated(t, dir, "Order")
	require.Contains(t, src, "alias  alias\n")

	p, err := load(dir)
	require.NoError(t, err)

	for _, platform := range []string{"on.go", "off.go"} {
		p.files = p.files[:0]
		require.NoError(t, p.parse(filepath.Join(dir, "app.go")))
		require.NoError(t, p.parse(filepath.Join(dir, platform)))
		require.NoError(t, p.compile([]byte(src)), platform)
	}
}

// refusal is a run that has to stop.
type refusal struct {
	files map[string]string
	types string
	says  []string
}

// TestStops (SRD-098 T-9): every reason to stop gives the exit code 1 and a message, and
// leaves the old file as it was.
func TestStops(t *testing.T) {
	const pkg = "package app\n\n"

	app := func(text string) map[string]string {
		return map[string]string{"app.go": pkg + text}
	}

	limited := func(text, line, decl string) map[string]string {
		return map[string]string{"app.go": pkg + text, "part.go": line + pkg + decl}
	}

	const tagged = "//go:build !nothing\n\n"

	for name, tt := range map[string]refusal{
		"no types":     {app("type T struct{}"), "", []string{"-type"}},
		"empty name":   {app("type T struct{}"), "T,,", []string{"-type"}},
		"unknown type": {app("type T struct{}"), "U", []string{"no type U"}},
		"function":     {app("func T() {}"), "T", []string{"no type T"}},
		"no struct":    {app("type T int"), "T", []string{"T isn't a defined struct"}},
		"pointer":      {app("type T *struct{}"), "T", []string{"T isn't a defined struct"}},
		"unnamed":      {app("type T = struct{ N int }"), "T", []string{"T isn't a defined struct"}},
		"foreign": {app("import \"example.com/other\"\n\ntype T = other.Raw"), "T",
			[]string{"example.com/other", "describe it there"}},
		"parameters": {app("type T[V any] struct{ F V }"), "T",
			[]string{"T has type parameters"}},
		"value": {app("import \"github.com/dr-dobermann/gobpm/pkg/model/data\"\n\n" +
			"type T struct{ data.Value }"), "T", []string{"T is a data.Value"}},
		"unresolved type": {app("type T = missing.X"), "T",
			[]string{"T: its type can't be resolved", "missing"}},

		"constrained struct": {limited("", tagged, "type T struct{ N int }"), "T",
			[]string{"T is declared in part.go", "build constraint"}},
		"constrained by name": {map[string]string{
			"app.go": pkg, "part_" + runtime.GOOS + ".go": pkg + "type T struct{ N int }"},
			"T", []string{"T is declared in part_" + runtime.GOOS + ".go", "build constraint"}},
		"constrained field": {limited("type T struct{ F U }", tagged, "type U int"), "T",
			[]string{"T.F: the type U is declared in part.go"}},
		"constrained element": {limited("type T struct{ F map[string][]*U }", tagged,
			"type U struct{ N int }"), "T", []string{"T.F: the type U"}},
		"constrained alias": {limited("type T struct{ F []U }", tagged, "type U = int"), "T",
			[]string{"T.F: the type U"}},
		"constrained argument": {limited("import \"example.com/other\"\n\n"+
			"type T struct{ F other.Page[U] }", tagged, "type U int"), "T",
			[]string{"T.F: the type U"}},
		"constrained definition": {limited("type T struct{ F L }\n\ntype L []U", tagged,
			"type U int"), "T", []string{"T.F: the type U"}},
		"constrained signature": {limited(
			"type T struct{ F func(chan U) interface{ M() [2]int } }", tagged, "type U int"),
			"T", []string{"T.F: the type U"}},
		"constrained in a method": {limited(
			"type T struct{ F interface{ error; M(struct{ X U }) } }", tagged, "type U int"),
			"T", []string{"T.F: the type U"}},
		"constrained result": {limited("type T struct{ F func() U }", tagged, "type U int"),
			"T", []string{"T.F: the type U"}},
		"constrained embedded": {limited("type T struct{ F interface{ U } }", tagged,
			"type U interface{ M() }"), "T", []string{"T.F: the type U"}},
		"constrained key": {limited("type T struct{ F map[U]int }", tagged, "type U string"),
			"T", []string{"T.F: the type U"}},
		"constrained reached": {limited("type T struct{ F V }\n\ntype V struct{ G U }",
			tagged, "type U int"), "T", []string{"V.G: the type U"}},

		"constrained by a moved line": {limited("type T struct{ F U }", tagged,
			"//line app.go:1\ntype U int"), "T",
			[]string{"T.F: the type U is declared in part.go"}},
		"constrained origin": {limited("type T U", tagged, "type U struct{ N int }"), "T",
			[]string{"T: the type U"}},
		"constrained origin in parentheses": {limited("type T (U)", tagged,
			"type U struct{ N int }"), "T", []string{"T: the type U"}},
		"constrained generic origin": {limited("type T U[int]", tagged,
			"type U[V any] struct{ N V }"), "T", []string{"T: the type U"}},
		"constrained generic origin of two": {limited("type T U[int, int]", tagged,
			"type U[V, W any] struct{ N V }"), "T", []string{"T: the type U"}},
		"constrained origin of an alias": {limited("type T struct{ F A }\n\ntype A = (B)\n\n"+
			"type B = U", tagged, "type U int"), "T", []string{"T.F: the type"}},
		"constrained length": {limited("type T struct{ F [2 * n]int }", tagged,
			"const n = 4"), "T", []string{"T: the constant n is declared in part.go"}},
		"constrained hidden length": {limited("type T struct{ f []*[n]int }\n\nconst n = m + 1",
			tagged, "const m = 4"), "T", []string{"T: the constant m"}},
		"constrained method": {limited("type T struct{ F U }\n\n"+
			"type U int\n\nfunc (U) Other() {}", tagged,
			"func (U) Lock() {}"), "T",
			[]string{"T.F: the method Lock is declared in part.go"}},

		"alias with parameters": {app("type T[V any] = U[V]\n\ntype U[V any] struct{ F V }"),
			"T", []string{"T has type parameters"}},
		"wrong name": {app("type T struct{ F int `gobpm:\"a.b\"` }"), "T",
			[]string{"T.F", "a.b"}},
		"name twice": {app("type T struct{ F int; G int `gobpm:\"F\"` }"), "T",
			[]string{"T.G", `"F"`}},
		"unresolved field": {app("type T struct{ F []U }"), "T",
			[]string{"T.F: its type can't be resolved", "undefined: U"}},
		"unresolved hidden": {app("type T struct{ f U }"), "T",
			[]string{"T.f: its type can't be resolved", "undefined: U"}},
		"unresolved definition": {app("type T struct{ F L }\n\ntype L []U"), "T",
			[]string{"T.F: its type can't be resolved", "undefined: U"}},
		"unresolved struct": {app("type T U"), "T",
			[]string{"T: its type can't be resolved", "undefined: U"}},
		"broken dependency": {map[string]string{
			"app.go":     pkg + "import \"example.com/app/bad\"\n\ntype T struct{ F bad.X }",
			"bad/bad.go": "package bad\n\ntype X struct{}\n\nvar n int = \"s\"\n"}, "T",
			[]string{"T.F: its type can't be resolved", "example.com/app/bad isn't built",
				"cannot use"}},
		"missing dependency": {app("import \"example.com/none\"\n\ntype T struct{ F none.X }"),
			"T", []string{"T.F: its type can't be resolved", "example.com/none"}},
		"foreign hidden": {app("import \"example.com/other\"\n\ntype T other.Raw"), "T",
			[]string{"wouldn't compile"}},
		"endless": {app("type T struct{ F N[int] }\n\ntype N[V any] struct{ Next *N[[]V] }"),
			"T", []string{"N is reached with more than 100"}},
		"endless list": {app("type T struct{ F L[int] }\n\ntype L[V any] []L[[]V]"),
			"T", []string{"T.F: more than 100 lists"}},
		"no syntax":  {app("type T struct{"), "T", []string{"app.go"}},
		"no package": {map[string]string{"sub/sub.go": pkg}, "T", []string{"no package"}},
		"only an old file": {map[string]string{"sub/sub.go": pkg}, "T",
			[]string{"no package"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			const old = header + "\n\npackage app\n\nvar _ = Order{}.Renamed\n"

			dir := module(t, tt.files)
			if name != "no package" {
				write(t, dir, fileName, old)
			}

			var stderr bytes.Buffer
			require.Equal(t, 1, Main(dir, []string{"-type", tt.types}, &stderr))
			require.True(t, strings.HasPrefix(stderr.String(), "gobpm-adapters: "))

			for _, s := range tt.says {
				require.Contains(t, stderr.String(), s)
			}

			got, err := os.ReadFile(filepath.Join(dir, fileName))
			if name == "no package" {
				require.ErrorIs(t, err, os.ErrNotExist)

				return
			}

			require.NoError(t, err)
			require.Equal(t, old, string(got))

			left, err := filepath.Glob(filepath.Join(dir, ".gobpm*"))
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}

// TestNotOurFile (SRD-098 T-9): a file of the same name that the generator hasn't written
// stays.
func TestNotOurFile(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"", "package app\n", "\n" + header + "\n",
		"\t" + header + "\n"} {
		dir := module(t, map[string]string{
			"app.go": "package app\n\ntype T struct{ N int }\n", fileName: text})

		var stderr bytes.Buffer
		require.Equal(t, 1, Main(dir, []string{"-type=T"}, &stderr))
		require.Contains(t, stderr.String(), "isn't a file of the generator")

		got, err := os.ReadFile(filepath.Join(dir, fileName))
		require.NoError(t, err)
		require.Equal(t, text, string(got))
	}
}

// TestCommandLine covers what isn't a list of types.
func TestCommandLine(t *testing.T) {
	var stderr bytes.Buffer

	require.Equal(t, 0, Main(".", []string{"-h"}, &stderr))
	require.Contains(t, stderr.String(), "-type")

	require.Equal(t, 1, Main(".", []string{"-type", "T", "Order"}, &stderr))
	require.Contains(t, stderr.String(), `unexpected argument "Order"`)

	require.Equal(t, 1, Main(".", []string{"-out", "x"}, &stderr))
	require.Equal(t, 1, Main(filepath.Join(t.TempDir(), "none"), []string{"-type", "T"}, &stderr))
	require.Contains(t, stderr.String(), "go list")
}

// TestReplaceFails: a file that can't be written leaves nothing beside it.
func TestReplaceFails(t *testing.T) {
	dir := t.TempDir()
	require.Error(t, replace(filepath.Join(dir, "none", fileName), nil))

	// a directory can't be replaced by a file
	file := filepath.Join(dir, fileName)
	require.NoError(t, os.Mkdir(file, 0o750))
	require.Error(t, checkOld(file))
	require.Error(t, replace(file, []byte("x")))

	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, left, 1)
}

// TestGuard (SRD-098 T-10): the kept file doesn't compile together with a struct that has
// changed.
func TestGuard(t *testing.T) {
	const file = shapesDir + "/shapes.go"

	src, err := os.ReadFile(file)
	require.NoError(t, err)

	want, err := os.ReadFile(filepath.Join(shapesDir, fileName))
	require.NoError(t, err)

	for name, change := range map[string][2]string{
		"nothing":       {"", ""},
		"add":           {"SKU   string `gobpm:\"sku\"`\n", "SKU   string `gobpm:\"sku\"`\nNew int\n"},
		"add hidden":    {"SKU   string `gobpm:\"sku\"`\n", "SKU   string `gobpm:\"sku\"`\nnew int\n"},
		"remove":        {"	Num    *int                  `gobpm:\"num\"`\n", ""},
		"remove hidden": {"Empty struct{ n int }", "Empty struct{}"},
		"rename":        {"Far  struct{ F int }", "Far  struct{ G int }"},
		"rename hidden": {"Empty struct{ n int }", "Empty struct{ m int }"},
		"move":          {"	Ptr     ItemPtr\n	List    ItemList\n", "	List    ItemList\n	Ptr     ItemPtr\n"},
		"move hidden":   {"	hidden Unreached\n	_      int\n", "	_      int\n	hidden Unreached\n"},
		"type":          {"Item struct{ N int }", "Item struct{ N int8 }"},
		"type hidden":   {"Empty struct{ n int }", "Empty struct{ n int8 }"},
		"type unseen":   {"	Secret string ", "	Secret []string "},
		"tag":           {"`json:\"v\" gobpm:\"v,later\"`", "`json:\"v\" gobpm:\"w\"`"},
		"tag hidden":    {"	hidden Unreached\n", "	hidden Unreached `x:\"y\"`\n"},
		"tag unseen":    {"`gobpm:\"-\"`", "`gobpm:\"secret\"`"},
		"embedded":      {"	*Near\n", "	Near *Near\n"},
	} {
		t.Run(name, func(t *testing.T) {
			text := string(src)
			if change[0] != "" {
				i := strings.Index(text, change[0])
				require.GreaterOrEqual(t, i, 0)
				text = text[:i] + change[1] + text[i+len(change[0]):]
			}

			p, err := load(shapesDir)
			require.NoError(t, err)

			f, err := parser.ParseFile(p.fset, file, text, parser.SkipObjectResolution)
			require.NoError(t, err)

			p.files = []*ast.File{f}

			err = p.compile(want)
			if name == "nothing" {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, "cannot use")
		})
	}
}

// TestLinkIsKept: a link in place of the file, also one that leads nowhere, belongs to the
// user.
func TestLinkIsKept(t *testing.T) {
	dir := module(t, map[string]string{"app.go": "package app\n\ntype T struct{ N int }\n"})
	file := filepath.Join(dir, fileName)

	require.NoError(t, os.Symlink("nowhere", file))

	var stderr bytes.Buffer

	require.Equal(t, 1, Main(dir, []string{"-type", "T"}, &stderr))
	require.Contains(t, stderr.String(), "isn't a regular file")

	to, err := os.Readlink(file)
	require.NoError(t, err)
	require.Equal(t, "nowhere", to)
}

// TestCompileRefusesNonsense: a text that is no Go is refused before it is written.
func TestCompileRefusesNonsense(t *testing.T) {
	p, err := load(shapesDir)
	require.NoError(t, err)
	require.ErrorContains(t, p.compile([]byte("nonsense")), "can't be parsed")
	require.ErrorContains(t, p.compile([]byte(
		"package shapes\n\nfunc init() { var _ int = \"bad\" }")), "wouldn't compile")
}
