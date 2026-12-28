package adaptergen

import (
	"errors"
	"fmt"
	"go/types"
	"reflect"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
)

// maxVariants limits the sets of type arguments of one generic type, and the depth of
// lists and maps in each other. A type that leads to itself with ever longer arguments
// doesn't compile, but would never end here.
const maxVariants = 100

// table is a struct type to describe.
type table struct {
	typ    types.Type
	fields *types.Struct
	// members are the visible fields.
	members []member
}

// member is a visible field with its process name and its shape.
type member struct {
	field *types.Var
	name  string
	shape shape
}

// shape says how a type is described: by a function of the package adapters, for a
// composite with the shape of its parts.
type shape struct {
	typ   types.Type
	inner *shape
	fn    string
}

// The functions of the package adapters that make a shape.
const (
	fnScalar  = "Scalar"
	fnOf      = "Of"
	fnPointer = "Pointer"
	fnList    = "List"
	fnMap     = "Map"
)

// collector finds the types that get a table.
type collector struct {
	*source
	tables []*table
	// passed are the structs without a table whose fields have been followed.
	passed []types.Type
	// around are the lists, maps and pointers around the type that is looked at.
	around []types.Type
}

// collect returns the tables of the named types and of those that their visible fields
// lead to, in the order in which they are reached.
func collect(p *source, names []string) ([]*table, error) {
	c := &collector{source: p}

	for _, name := range names {
		t, err := c.named(name)
		if err != nil {
			return nil, err
		}

		if err := c.checkFile(name, t); err != nil {
			return nil, err
		}

		if _, err := c.shapeOf(name, t); err != nil {
			return nil, err
		}
	}

	return c.tables, nil
}

// named finds a type that the user has named and refuses one that can't have a table.
func (c *collector) named(name string) (types.Type, error) {
	obj, ok := c.types.Scope().Lookup(name).(*types.TypeName)
	if !ok {
		return nil, fmt.Errorf("there is no type %s in the package %s", name, c.path)
	}

	t := obj.Type()

	if c.isInvalid(t) {
		return nil, c.unresolved(name)
	}

	n, ok := types.Unalias(t).(*types.Named)
	if ok && n.Obj().Pkg() != c.types {
		return nil, fmt.Errorf("%s is a type of the package %s: describe it there",
			name, n.Obj().Pkg().Path())
	}

	if a, isAlias := t.(*types.Alias); isAlias && a.TypeParams().Len() > 0 {
		return nil, fmt.Errorf("%s has type parameters: name a type that uses it", name)
	}

	if _, isStruct := t.Underlying().(*types.Struct); !ok || !isStruct {
		return nil, fmt.Errorf("%s isn't a defined struct type", name)
	}

	if n.TypeParams().Len() > n.TypeArgs().Len() {
		return nil, fmt.Errorf("%s has type parameters: name a type that uses it", name)
	}

	if types.Implements(t, c.value) {
		return nil, fmt.Errorf("%s is a data.Value: it needs no table", name)
	}

	return t, nil
}

// describe adds the table of the struct type t if it isn't there yet.
func (c *collector) describe(t types.Type, n *types.Named, st *types.Struct) error {
	if slices.ContainsFunc(c.tables, func(o *table) bool {
		return types.Identical(o.typ, t)
	}) {
		return nil
	}

	if n.TypeArgs().Len() > 0 && c.variants(n) >= maxVariants {
		return fmt.Errorf("%s is reached with more than %d sets of type arguments",
			n.Obj().Name(), maxVariants)
	}

	tb := &table{typ: t, fields: st}
	c.tables = append(c.tables, tb)

	// what is around the type says nothing about its fields
	around := c.around
	c.around = nil

	members, err := c.follow(types.TypeString(t, types.RelativeTo(c.types)), st)
	tb.members = members
	c.around = around

	return err
}

// variants counts the tables of the generic type that n is made of.
func (c *collector) variants(n *types.Named) int {
	count := 0

	for _, tb := range c.tables {
		if o, ok := types.Unalias(tb.typ).(*types.Named); ok && o.Origin() == n.Origin() {
			count++
		}
	}

	return count
}

// follow finds the visible fields of the struct with the given name and their shapes.
func (c *collector) follow(name string, st *types.Struct) ([]member, error) {
	var members []member

	taken := map[string]bool{}

	for i := range st.NumFields() {
		f := st.Field(i)
		where := name + "." + f.Name()

		as, ok := visible(st, i)

		if c.isInvalid(f.Type()) {
			return nil, c.unresolved(where)
		}

		if !ok {
			continue
		}

		if err := data.CheckName(as, "ADAPTERS"); err != nil {
			return nil, fmt.Errorf("%s: the name %q holds a character that paths need", where, as)
		}

		if taken[as] {
			return nil, fmt.Errorf("%s: another field has the name %q too", where, as)
		}

		taken[as] = true

		if err := c.checkFile(where, f.Type()); err != nil {
			return nil, err
		}

		sh, err := c.shapeOf(where, f.Type())
		if err != nil {
			return nil, err
		}

		members = append(members, member{field: f, name: as, shape: sh})
	}

	return members, nil
}

// visible returns the process name of the field i of a struct if a process sees it.
func visible(st *types.Struct, i int) (string, bool) {
	if f := st.Field(i); f.Exported() {
		return adapters.FieldName(f.Name(), reflect.StructTag(st.Tag(i)))
	}

	return "", false
}

// shapeOf says how a type is described and adds the tables of the structs it leads to.
func (c *collector) shapeOf(where string, t types.Type) (shape, error) {
	if types.Implements(t, c.value) {
		return shape{fn: fnOf, typ: t}, nil
	}

	switch u := t.Underlying().(type) {
	case *types.Struct:
		return c.structShape(where, t, u)

	case *types.Pointer:
		if _, ok := u.Elem().Underlying().(*types.Struct); ok {
			return c.composite(where, fnPointer, t, u.Elem())
		}

	case *types.Slice:
		return c.composite(where, fnList, t, u.Elem())

	case *types.Map:
		if k, ok := u.Key().Underlying().(*types.Basic); ok && k.Kind() == types.String {
			return c.composite(where, fnMap, t, u.Elem())
		}
	}

	return shape{fn: fnScalar, typ: t}, nil
}

// composite is the shape of a pointer, a list or a map with parts of the type elem. One
// that contains itself, such as type Tree []Tree, has no end; Of stands for it inside.
func (c *collector) composite(
	where, fn string, t, elem types.Type,
) (shape, error) {
	if contains(c.around, t) {
		return shape{fn: fnOf, typ: t}, nil
	}

	if len(c.around) >= maxVariants {
		return shape{}, fmt.Errorf("%s: more than %d lists and maps in each other",
			where, maxVariants)
	}

	c.around = append(c.around, t)
	inner, err := c.shapeOf(where, elem)
	c.around = c.around[:len(c.around)-1]

	return shape{fn: fn, typ: t, inner: &inner}, err
}

// structShape is the shape of a struct type. One of the package gets a table; another
// one may still lead to a type of the package.
func (c *collector) structShape(
	where string, t types.Type, st *types.Struct,
) (shape, error) {
	of := shape{fn: fnOf, typ: t}

	if n, ok := types.Unalias(t).(*types.Named); ok && n.Obj().Pkg() == c.types {
		return of, c.describe(t, n, st)
	}

	entered := false

	for i := range st.NumFields() {
		if _, ok := visible(st, i); ok {
			entered = true
		}
	}

	if !entered {
		return shape{fn: fnScalar, typ: t}, nil
	}

	if contains(c.passed, t) {
		return of, nil
	}

	c.passed = append(c.passed, t)

	_, err := c.follow(where, st)

	return of, err
}

// contains reports whether t is among the types.
func contains(list []types.Type, t types.Type) bool {
	return slices.ContainsFunc(list, func(o types.Type) bool {
		return types.Identical(o, t)
	})
}

// isInvalid reports whether a part of the name or of the definition of the type couldn't
// be resolved.
func (c *collector) isInvalid(t types.Type) bool {
	invalid := false

	c.walk(t, nil, func(b *types.Basic) {
		invalid = invalid || b.Kind() == types.Invalid
	})

	return invalid
}

// unresolved is the error for a type that isn't known, with what may explain it.
func (c *collector) unresolved(where string) error {
	return fmt.Errorf("%s: its type can't be resolved: %w", where, errors.Join(c.faults...))
}
