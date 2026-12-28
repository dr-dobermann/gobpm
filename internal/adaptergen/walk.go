package adaptergen

import "go/types"

// walk calls onName for every named type that stands in the type t, and onBasic for
// every basic one. A named type of the package that isn't a struct is entered. A nil
// function isn't called.
func (p *source) walk(
	t types.Type,
	onName func(*types.TypeName), onBasic func(*types.Basic),
) {
	w := walker{source: p, onName: onName, onBasic: onBasic,
		met: map[*types.TypeName]bool{}}

	w.visit(t)
}

type walker struct {
	*source
	onName  func(*types.TypeName)
	onBasic func(*types.Basic)
	met     map[*types.TypeName]bool
}

func (w *walker) visit(t types.Type) {
	switch t := t.(type) {
	case *types.Basic:
		if w.onBasic != nil {
			w.onBasic(t)
		}

	case *types.Alias:
		w.name(t.Obj(), t.TypeArgs())
		w.visit(t.Rhs())

	case *types.Named:
		w.named(t)

	case *types.Signature:
		w.visit(t.Params())
		w.visit(t.Results())

	case *types.Tuple:
		for v := range t.Variables() {
			w.visit(v.Type())
		}

	case *types.Struct:
		for f := range t.Fields() {
			w.visit(f.Type())
		}

	case *types.Interface:
		for m := range t.ExplicitMethods() {
			w.visit(m.Type())
		}

		for e := range t.EmbeddedTypes() {
			w.visit(e)
		}

	case *types.Map:
		w.visit(t.Key())
		w.visit(t.Elem())

	case interface{ Elem() types.Type }: // a pointer, a slice, an array, a channel
		w.visit(t.Elem())
	}
}

// name reports a named type and visits its arguments.
func (w *walker) name(obj *types.TypeName, args *types.TypeList) {
	if w.onName != nil {
		w.onName(obj)
	}

	for a := range args.Types() {
		w.visit(a)
	}
}

func (w *walker) named(t *types.Named) {
	w.name(t.Obj(), t.TypeArgs())

	if _, ok := t.Underlying().(*types.Struct); ok ||
		t.Obj().Pkg() != w.types || w.met[t.Obj()] {
		return
	}

	w.met[t.Obj()] = true

	w.visit(t.Underlying())
}
