package adaptergen

import (
	"bytes"
	"fmt"
	"go/format"
	"go/types"
	"path"
	"slices"
	"strconv"
)

// writer writes the text of the generated file.
type writer struct {
	*source
	// imports are the names of the imported packages by their paths.
	imports map[string]string
	// declared are the names that these packages give themselves.
	declared map[string]string
	body     bytes.Buffer
}

// render returns the text of the file with the given tables.
func render(p *source, tables []*table) ([]byte, error) {
	w := &writer{
		source: p, imports: map[string]string{}, declared: map[string]string{}}
	pkg := w.importName(adaptersPath, path.Base(adaptersPath))

	w.printf("func init() {\n")

	for i, t := range tables {
		if i > 0 {
			w.printf("\n")
		}

		w.describe(pkg, t)
	}

	w.printf("}\n\n// Each struct below has to be equal to its type. If one isn't, " +
		"run the generator again.\n")

	for _, t := range tables {
		w.guard(t)
	}

	var out bytes.Buffer

	fmt.Fprintf(&out, "%s\n\npackage %s\n\nimport (\n", header, p.types.Name())

	paths := make([]string, 0, len(w.imports))
	for p := range w.imports {
		paths = append(paths, p)
	}

	slices.Sort(paths)

	for _, p := range paths {
		if name := w.imports[p]; name != path.Base(p) || name != w.declared[p] {
			fmt.Fprintf(&out, "%s ", name)
		}

		fmt.Fprintf(&out, "%q\n", p)
	}

	out.WriteString(")\n\n")
	out.Write(w.body.Bytes())

	// the second pass finds more to do after a type of several lines; without it gofmt
	// would change the file
	src, err := format.Source(out.Bytes())
	if err != nil {
		return nil, err
	}

	return format.Source(src)
}

func (w *writer) printf(text string, args ...any) {
	fmt.Fprintf(&w.body, text, args...)
}

// fnDescribe is the function that registers a table. An init has nobody to return an
// error to, so it is the one that panics.
const fnDescribe = "MustDescribe"

// describe writes the call that registers a table.
func (w *writer) describe(pkg string, t *table) {
	typ := w.spell(t.typ)

	if len(t.members) == 0 {
		w.printf("%s.%s[%s]()\n", pkg, fnDescribe, typ)

		return
	}

	w.printf("%s.%s(\n", pkg, fnDescribe)

	for _, m := range t.members {
		at := fmt.Sprintf("%q, func(v *%s) *%s { return &v.%s }",
			m.name, typ, w.spell(m.field.Type()), m.field.Name())

		if m.shape.fn == fnScalar {
			w.printf("%s.Field(%s),\n", pkg, at)

			continue
		}

		w.printf("%s.Part(%s,\n%s),\n", pkg, at, w.shape(pkg, m.shape))
	}

	w.printf(")\n")
}

// shape writes the call that makes a shape.
func (w *writer) shape(pkg string, s shape) string {
	inner := ""
	if s.inner != nil {
		inner = w.shape(pkg, *s.inner)
	}

	return fmt.Sprintf("%s.%s[%s](%s)", pkg, s.fn, w.spell(s.typ), inner)
}

// guard writes the declaration that doesn't compile when the struct has changed: Go
// assigns a struct to an unnamed type only if names, types, tags and order of all the
// fields are the same.
func (w *writer) guard(t *table) {
	w.printf("\nvar _ struct {\n")

	for i := range t.fields.NumFields() {
		f := t.fields.Field(i)

		if !f.Embedded() {
			w.printf("%s ", f.Name())
		}

		w.printf("%s", w.spell(f.Type()))

		if tag := t.fields.Tag(i); tag != "" {
			w.printf(" %s", quoteTag(tag))
		}

		w.printf("\n")
	}

	w.printf("} = %s{}\n", w.spell(t.typ))
}

// quoteTag writes a tag as people do, if Go allows.
func quoteTag(tag string) string {
	if strconv.CanBackquote(tag) {
		return "`" + tag + "`"
	}

	return strconv.Quote(tag)
}

// spell writes a type as the source does; an alias keeps its name.
func (w *writer) spell(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string {
		if p == w.types {
			return ""
		}

		return w.importName(p.Path(), p.Name())
	})
}

// importName returns the name of an imported package. It gets another one if its own is
// taken by a declaration of the package, by another import or by Go itself.
func (w *writer) importName(importPath, name string) string {
	if known, ok := w.imports[importPath]; ok {
		return known
	}

	free := name
	for n := 2; w.isTaken(free); n++ {
		free = name + strconv.Itoa(n)
	}

	w.imports[importPath] = free
	w.declared[importPath] = name

	return free
}

func (w *writer) isTaken(name string) bool {
	for _, n := range w.imports {
		if n == name {
			return true
		}
	}

	return w.types.Scope().Lookup(name) != nil || types.Universe.Lookup(name) != nil
}
