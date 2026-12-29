package adapters

import (
	"cmp"
	"reflect"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// Member is one field in the description of the struct type T, made by Field or Part.
type Member[T any] struct {
	of member[T]
}

// Field describes a scalar field: its name in a path, and a function that returns the
// address of the field. The function has to lead to the same field at every call.
func Field[T, V any](name string, at func(*T) *V) Member[T] {
	return Part(name, at, Scalar[V]())
}

// Part describes a field of any shape.
func Part[T, V any](name string, at func(*T) *V, shape Shape[V]) Member[T] {
	return Member[T]{of: fieldMember[T, V]{name: name, at: at, shape: shape}}
}

// Describe registers the table of the struct type T: the fields that a process sees
// (ADR-011, §2.9.5). A process gets the same answers as by reflection, but a renamed
// or removed field breaks the build and not a running process. The tags of T aren't
// read. A field without a member is invisible; without any member T is a scalar.
//
// A factory of T goes before the table, whichever was registered first. A wrong or a
// second table is an error and changes nothing. Call Describe at the start of the
// program: a table serves the views built from then on.
func Describe[T any](members ...Member[T]) error {
	ti := infoOf(reflect.TypeFor[T]())
	if ti.goType.Kind() != reflect.Struct {
		return refuse(errs.TypeCastingError, ti.name, "it isn't a struct")
	}

	placed := make([]placedMember[T], 0, len(members))
	taken := map[int]bool{}

	for i, m := range members {
		if m.of == nil {
			return refuse(errs.EmptyNotAllowed, ti.name,
				"member %d is made neither by Field nor by Part", i)
		}

		where := ti.name + "." + m.of.fieldName()

		if err := m.of.check(where); err != nil {
			return err
		}

		place, err := findField(m.of, where, taken)
		if err != nil {
			return err
		}

		taken[place] = true
		placed = append(placed, placedMember[T]{member: m.of, place: place})
	}

	// a process sees the fields in the order of the struct
	slices.SortFunc(placed, func(a, b placedMember[T]) int {
		return cmp.Compare(a.place, b.place)
	})

	t := &table[T]{of: ti}

	for _, p := range placed {
		if err := t.add("Describe: "+ti.name, p.member.fieldName()); err != nil {
			return err
		}

		t.members = append(t.members, p.member)
	}

	sa := structAdapter(t)
	if !ti.table.CompareAndSwap(nil, &sa) {
		return refuse(errs.DuplicateObject, ti.name, "it has a table already")
	}

	return nil
}

// MustDescribe is Describe that panics on an error, for an init function and for
// generated code.
func MustDescribe[T any](members ...Member[T]) {
	if err := Describe(members...); err != nil {
		errs.Panic(err)
	}
}

// placedMember is a member and the index of its field in T.
type placedMember[T any] struct {
	member member[T]
	place  int
}

// check refuses a member without a function or with a shape that doesn't suit V. A
// shape of another package can only embed one of this package, and may hold none.
func (m fieldMember[T, V]) check(where string) (err error) {
	if m.name == "" {
		return refuse(errs.EmptyNotAllowed, where, "a member has no name")
	}

	if err = data.CheckName(m.name, errorClass); err != nil {
		return refuse(errs.InvalidParameter, where, "a wrong name: %v", err)
	}

	if m.at == nil {
		return refuse(errs.EmptyNotAllowed, where, "it has no function")
	}

	if m.shape == nil {
		return refuse(errs.EmptyNotAllowed, where, "it has no shape")
	}

	defer func() {
		if r := recover(); r != nil {
			err = refuse(errs.InvalidParameter, where, "its shape panics: %v", r)
		}
	}()

	return m.shape.check(where)
}

// findField returns the index of the field of T that the function of m leads to. The
// field has the returned address and the type of the member. Only fields without a
// size can share both; members for them take these fields one after another.
func findField[T any](
	m member[T], where string, taken map[int]bool,
) (place int, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = refuse(errs.InvalidParameter, where, "its function panics: %v", r)
		}
	}()

	subject := new(T)
	got := reflect.ValueOf(m.address(subject))

	if got.IsNil() {
		return 0, refuse(errs.InvalidParameter, where, "its function returns nil")
	}

	found := false
	el := reflect.ValueOf(subject).Elem()

	for i := range el.NumField() {
		f := el.Field(i)
		if f.Type() != got.Type().Elem() || f.UnsafeAddr() != got.Pointer() {
			continue
		}

		if !taken[i] {
			return i, nil
		}

		found = true
	}

	if found {
		return 0, refuse(errs.DuplicateObject, where,
			"another member leads to the same field")
	}

	return 0, refuse(errs.InvalidParameter, where,
		"its function doesn't return the address of a field of the struct itself")
}
