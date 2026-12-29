package adaptergen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	dataPath     = "github.com/dr-dobermann/gobpm/pkg/model/data"
	adaptersPath = dataPath + "/adapters"
)

// source is the package that the tables are written for.
type source struct {
	fset  *token.FileSet
	types *types.Package
	// value is the interface data.Value.
	value *types.Interface
	// constrained holds the names of the files with a build constraint.
	constrained map[string]bool
	// info and specs lead from a name to its declaration.
	info   types.Info
	specs  map[types.Object]ast.Spec
	config types.Config
	path   string
	files  []*ast.File
	// faults are what the type checker has found. Only one in a field that is needed
	// matters: another part of the package may be unfinished.
	faults []error
}

// listed is what `go list` tells about a package.
type listed struct {
	Error      *struct{ Err string }
	ImportPath string
	Export     string
	GoFiles    []string
}

// load reads the package in dir without the file that the generator wrote before: that
// one may not compile any more.
func load(dir string) (*source, error) {
	roots, err := goList(dir, "-json=ImportPath,GoFiles,Error", ".")
	if err != nil {
		return nil, err
	}

	if len(roots) != 1 {
		return nil, fmt.Errorf("%s holds %d packages, want one", dir, len(roots))
	}

	root := roots[0]
	names := slices.DeleteFunc(root.GoFiles, func(n string) bool { return n == fileName })

	if len(names) == 0 {
		return nil, fmt.Errorf("there is no package in %s%s", dir, root.fault())
	}

	p := &source{
		fset: token.NewFileSet(), path: root.ImportPath, constrained: map[string]bool{}}

	for _, name := range names {
		if err := p.parse(filepath.Join(dir, name)); err != nil {
			return nil, err
		}
	}

	if err := p.check(dir); err != nil {
		return nil, err
	}

	return p, nil
}

// fault returns what `go list` found wrong with the package, as the end of a message.
func (l listed) fault() string {
	if l.Error == nil {
		return ""
	}

	return ": " + strings.TrimSpace(l.Error.Err)
}

// goList runs `go list` in dir, so packages are found as in a build. With -e it reports
// what is wrong with a package in the answer.
func goList(dir string, args ...string) ([]listed, error) {
	var stdout, stderr bytes.Buffer

	//nolint:gosec // the arguments are flags of this package and import paths
	cmd := exec.Command("go", append([]string{"list", "-e"}, args...)...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, &stdout, &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go list: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}

	var out []listed

	for dec := json.NewDecoder(&stdout); ; {
		var l listed

		err := dec.Decode(&l)
		if errors.Is(err, io.EOF) {
			return out, nil
		}

		if err != nil {
			return nil, fmt.Errorf("go list: %w", err)
		}

		out = append(out, l)
	}
}

// parse reads one file and notes whether it has a build constraint.
func (p *source) parse(file string) error {
	f, err := parser.ParseFile(p.fset, file, nil,
		parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return err
	}

	p.files = append(p.files, f)

	limited, err := isConstrained(f, filepath.Base(file))
	p.constrained[file] = limited

	return err
}

// isConstrained reports whether a file belongs to some platforms only: by a //go:build
// line above its package clause, or by its name.
func isConstrained(f *ast.File, name string) (bool, error) {
	for _, group := range f.Comments {
		if group.Pos() > f.Package {
			break
		}

		for _, c := range group.List {
			if constraint.IsGoBuild(c.Text) {
				return true, nil
			}
		}
	}

	// a platform that doesn't exist refuses every name that asks for one
	nowhere := build.Context{
		GOOS: "none", GOARCH: "none", Compiler: "gc",
		OpenFile: func(string) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("package p\n")), nil
		},
	}

	fits, err := nowhere.MatchFile("", name)

	return !fits, err
}

// check resolves the types of the package.
func (p *source) check(dir string) error {
	exports, err := p.exports(dir)
	if err != nil {
		return err
	}

	p.config = types.Config{
		// what stands inside a function doesn't matter
		IgnoreFuncBodies: true,
		Error:            func(err error) { p.faults = append(p.faults, err) },
		Importer: importer.ForCompiler(p.fset, "gc",
			func(path string) (io.ReadCloser, error) {
				l, ok := exports[path]
				if !ok || l.Export == "" {
					return nil, fmt.Errorf("package %s isn't built%s", path, l.fault())
				}

				return os.Open(l.Export)
			}),
	}

	dataPkg, err := p.config.Importer.Import(dataPath)
	if err != nil {
		return err
	}

	value, ok := dataPkg.Scope().Lookup("Value").Type().Underlying().(*types.Interface)
	if !ok {
		return fmt.Errorf("%s.Value isn't an interface", dataPath)
	}

	p.value = value

	p.info = types.Info{
		Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	p.types = p.resolve(p.config, p.files, &p.info)
	p.findSpecs()

	return nil
}

// findSpecs notes the declarations of the types and constants of the package.
func (p *source) findSpecs() {
	p.specs = map[types.Object]ast.Spec{}

	for _, f := range p.files {
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}

			for _, spec := range gen.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					p.specs[p.info.Defs[s.Name]] = s

				case *ast.ValueSpec:
					for _, name := range s.Names {
						p.specs[p.info.Defs[name]] = s
					}
				}
			}
		}
	}
}

// resolve runs the type checker, which gives every error to config.Error.
func (p *source) resolve(
	config types.Config, files []*ast.File, info *types.Info,
) *types.Package {
	pkg, _ := config.Check(p.path, p.fset, files, info) //nolint:errcheck // config.Error has it

	return pkg
}

// exports finds the export data of the packages that the package and the generated file
// import.
func (p *source) exports(dir string) (map[string]listed, error) {
	paths := []string{dataPath, adaptersPath}

	for _, f := range p.files {
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return nil, err
			}

			paths = append(paths, path)
		}
	}

	slices.Sort(paths)

	list, err := goList(dir, append([]string{
		"-export", "-deps", "-json=ImportPath,Export,Error", "--"},
		slices.Compact(paths)...)...)
	if err != nil {
		return nil, err
	}

	exports := make(map[string]listed, len(list))
	for _, l := range list {
		exports[l.ImportPath] = l
	}

	return exports, nil
}

// compile checks the generated file together with the package. A type
// may have parts that only its own package can name.
func (p *source) compile(src []byte) error {
	f, err := parser.ParseFile(p.fset, fileName, src, parser.SkipObjectResolution)
	if err != nil {
		return fmt.Errorf("the generated file can't be parsed: %w", err)
	}

	config := p.config
	config.IgnoreFuncBodies = false // the calls stand in one

	var faults []error

	config.Error = func(err error) {
		var te types.Error
		if errors.As(err, &te) && p.fset.Position(te.Pos).Filename == fileName {
			faults = append(faults, err)
		}
	}

	p.resolve(config, append(slices.Clone(p.files), f), nil)

	if len(faults) > 0 {
		return fmt.Errorf("the generated file wouldn't compile: %w", errors.Join(faults...))
	}

	return nil
}
