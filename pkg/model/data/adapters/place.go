package adapters

import (
	"context"
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// A view (fieldLeaf, structRecord, sliceCollection, mapValue) keeps the rules: the
// lock, the bounds of an index, the refusals. It reaches the Go value through a
// place, one of the interfaces below, and doesn't know how. The views are generic
// over the place, so a place needs no allocation of its own.
//
// Every method that reads or writes the value is called under the lock of the view.
// Those that resolve an incoming value are called before it: the value may be a view
// that shares the lock.

// part is a Go value that a path reaches: a field, an element or an entry.
type part interface {
	kind() kind
	// load returns the value as Go copies it.
	load() any
	// isNil reports whether a pointer is nil.
	isNil() bool
	typeName() string
	// view builds the view of the part, whatever its kind; a pointer isn't nil.
	view(mu *sync.Mutex) (data.Value, error)
}

// leafPlace holds a scalar.
type leafPlace[P any] interface {
	part
	// resolve makes a Go value to store of an incoming one.
	resolve(ctx context.Context, op string, v any) (any, error)
	// store writes what resolve gave.
	store(v any)
	// copied returns a place with a copy of the value, as Go makes it.
	copied() P
}

// structPlace holds a struct.
type structPlace[P any] interface {
	// info is that of the struct type.
	info() *typeInfo
	names() *names
	load() any
	store(v any)
	// clone returns a place with a clone, made by the adapter of this place.
	clone(c cloner) P
	// fieldInfo and the methods after it take a place in the list of names.
	fieldInfo(i int) *typeInfo
	field(i int, mu *sync.Mutex) (data.Value, error)
	resolveField(ctx context.Context, op string, i int, v any) (any, error)
	storeField(i int, v any) error
}

// listPlace holds a slice.
type listPlace[P any] interface {
	typeName() string
	// snapshot returns a new unnamed slice; an element that is a data.Value is
	// cloned; mu is the lock that is held.
	snapshot(mu *sync.Mutex) any
	// resolve makes such a slice of an incoming list.
	resolve(v any) (any, error)
	// store replaces the slice by what resolve gave.
	store(v any)
	clone(c cloner) P
	size() int
	clear()
	loadElem(i int) any
	elem(i int, mu *sync.Mutex) (any, error)
	resolveElem(ctx context.Context, op string, v any) (any, error)
	storeElem(i int, v any)
	insert(i int, v any)
	remove(i int)
}

// mapPlace holds a map with a key of a string type; it may be a nil map.
type mapPlace[P any] interface {
	typeName() string
	// snapshot returns a new map; an entry that is a data.Value is cloned.
	snapshot(mu *sync.Mutex) any
	resolve(ctx context.Context, op string, v any) (any, error)
	store(v any)
	clone(c cloner) P
	// keys returns the keys in no order.
	keys() []string
	has(key string) bool
	// entry returns the view of an entry; false if the map has none.
	entry(key string, mu *sync.Mutex) (any, bool, error)
	resolveEntry(ctx context.Context, op string, v any) (any, error)
	// storeEntry makes the map if it is nil.
	storeEntry(key string, v any)
	remove(key string)
}

// fieldView builds the view of a field: the held value itself for a data.Value, a
// live view for anything else. A field of the type data.Value that
// holds none, and a nil pointer to a struct or in a data.Value, are absent.
func fieldView[P part](p P, name string, mu *sync.Mutex) (data.Value, error) {
	switch p.kind() {
	case kindValue:
		v, ok := p.load().(data.Value)
		if !ok || data.IsNil(v) {
			return nil, absent("Field: %q holds no value", name)
		}

		return v, nil

	case kindPointer:
		if p.isNil() {
			return nil, absent("Field: %q is a nil %s", name, p.typeName())
		}
	}

	return p.view(mu)
}

// elemView builds the view of an element of a list. Only a struct, a pointer to one and a
// type with a factory get one: any other element is given as Go copies it.
func elemView[P part](p P, i int, mu *sync.Mutex) (any, error) {
	switch p.kind() {
	case kindCustom, kindRecord:
		return p.view(mu)

	case kindPointer:
		if p.isNil() {
			return nil, absent("element %d is a nil %s", i, p.typeName())
		}

		return p.view(mu)
	}

	el := p.load()
	if v, ok := el.(data.Value); ok && data.IsNil(v) {
		return nil, absent("element %d holds no value", i)
	}

	return el, nil
}

// entryView builds the view of an entry of a map. Go gives no address of a map
// value, so p holds a copy of it, and the view of a composite can be read but not
// written (freeze). The copy of a pointer leads to the same struct: the view of such
// an entry shows what is changed there later, and so shares the lock of the map. The
// same holds for the elements of a list and of a map in the entry. An entry that is a
// data.Value is given as it is.
func entryView[P part](p P, mu *sync.Mutex) (any, error) {
	switch p.kind() {
	case kindLeaf:
		return p.load(), nil

	case kindValue:
		v, ok := p.load().(data.Value)
		if !ok || data.IsNil(v) {
			return nil, absent("a map entry holds no value")
		}

		return v, nil

	case kindPointer:
		if p.isNil() {
			return nil, absent("a map entry is a nil %s", p.typeName())
		}
	}

	view, err := p.view(mu)
	if err != nil {
		return nil, err
	}

	return freeze(view), nil
}

// absent is the error for a part that isn't there.
func absent(format string, args ...any) error {
	return errs.New(
		errs.M(format, args...), errs.C(errorClass, errs.EmptyNotAllowed))
}

// listOf resolves an incoming list to a slice with elements of type elem: a slice of
// that type, or a []any whose every element is assignable to it.
func listOf(elem reflect.Type, value any) (reflect.Value, error) {
	if value == nil {
		return reflect.Value{}, errs.New(
			errs.M("Update: a nil value isn't allowed for a list of %s",
				elem.String()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	rv := reflect.ValueOf(value)
	if rv.Kind() == reflect.Slice && rv.Type().Elem() == elem {
		return rv, nil
	}

	raw, ok := value.([]any)
	if !ok {
		return reflect.Value{}, errs.New(
			errs.M("Update: a value of type %s isn't a list of %s",
				typeName(value), elem.String()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	list := reflect.MakeSlice(reflect.SliceOf(elem), len(raw), len(raw))

	for i, el := range raw {
		if el == nil {
			if elem.Kind() == reflect.Interface {
				continue // a recorded gap, as in values.Array
			}

			return reflect.Value{}, errs.New(
				errs.M("Update: element %d is nil, not a %s", i, elem.String()),
				errs.C(errorClass, errs.TypeCastingError))
		}

		ev := reflect.ValueOf(el)
		if !ev.Type().AssignableTo(elem) {
			return reflect.Value{}, errs.New(
				errs.M("Update: element %d of type %s isn't assignable to %s",
					i, typeName(el), elem.String()),
				errs.C(errorClass, errs.TypeCastingError))
		}

		list.Index(i).Set(ev)
	}

	return list, nil
}
