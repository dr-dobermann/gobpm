package adapters

import (
	"reflect"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// factory builds the view of a value of a type; ptr is a pointer to the value.
type factory func(ptr reflect.Value) data.Value

// Register installs a custom adapter factory for T. It goes before any other adapter
// of the type, wherever a value of the type appears (ADR-011, §2.9.5), and lifts
// types the host cannot modify (third-party structs, time.Time, map types) into
// navigability. The factory receives a pointer to the live T and returns the
// data.Value view the engine navigates; for an entry of a map it is a pointer to a
// copy, since Go gives no address of an entry. A factory that returns nil makes the
// value unreadable: reading it is an error.
//
// For a part of a wrapped object the factory and the Clone of its view run under the
// lock of the root, so neither may read that root through its own view.
//
// Register at the start of the program. A later factory serves the views built from
// then on, those of the parts of an object wrapped before included; a view that is
// already held stays as it is. Of two factories the last one answers.
func Register[T any](build func(v *T) data.Value) error {
	if build == nil {
		return errs.New(
			errs.M("Register: a nil build factory isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	t := reflect.TypeFor[T]()

	f := factory(func(ptr reflect.Value) data.Value {
		// The factory is kept in the typeInfo of T, so only a *T reaches it. A
		// different type means that the package took the factory of another
		// type — a broken registry, not bad user input.
		v, ok := ptr.Interface().(*T)
		if !ok {
			errs.Panic(errs.New(
				errs.M("adapters: custom factory for %s got %s",
					t, ptr.Type()),
				errs.C(errorClass, errs.TypeCastingError)))
		}

		return build(v)
	})

	infoOf(t).factory.Store(&f)

	return nil
}

// customView builds the view of *ptr by the factory of the type. A nil view is an
// error here, once for all the places that would call its methods. It isn't an absent
// value: a diff would take that for a part that was added or removed.
func (ti *typeInfo) customView(ptr reflect.Value) (data.Value, error) {
	v := (*ti.factory.Load())(ptr)
	if data.IsNil(v) {
		return nil, errs.New(
			errs.M("the registered factory of %s gave no view", ti.name),
			errs.C(errorClass, errs.OperationFailed))
	}

	return v, nil
}
