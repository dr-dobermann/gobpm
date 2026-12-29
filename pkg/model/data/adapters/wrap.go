package adapters

import (
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// Wrap wraps a live pointer-to-struct as a navigable data.Value satisfying
// data.Record (ADR-011, §2.9.5 — wrap, not convert): reads, writes, path
// walks, and diffs go through the LIVE value. A pointer to a string-keyed map wraps
// as a data.Map in the same way.
//
// A Register-ed factory of the type goes first. A ptr that is a data.Value already is
// wrapped only if its type has fields that a path can enter; otherwise Wrap returns
// ptr itself, whether it is a pointer or not. Any other argument is a classified
// error: a nil, not a pointer, a pointer to anything else.
func Wrap(ptr any) (data.Value, error) {
	if ptr == nil {
		return nil, errs.New(
			errs.M("Wrap: a nil value isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	rv := reflect.ValueOf(ptr)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return nil, errs.New(
			errs.M("Wrap: a nil %s isn't allowed", rv.Type().String()),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// the type asked for is that of the object, which a pointer leads to
	ti := infoOf(rv.Type())
	if rv.Kind() == reflect.Pointer {
		ti = ti.elem()
	}

	held, isValue := ptr.(data.Value)

	switch {
	case isValue && ti.closed():
		return held, nil

	case rv.Kind() != reflect.Pointer:
		return nil, errs.New(
			errs.M("Wrap: expects a pointer to struct, got %s",
				rv.Type().String()),
			errs.C(errorClass, errs.TypeCastingError))

	case ti.kind() == kindMap:
		return reflPart{v: rv.Elem(), of: ti}.view(&sync.Mutex{})
	}

	return ti.recordView(rv.Elem(), &sync.Mutex{}, false)
}

// closed reports whether nothing lets a path into a value of the type: it has no
// factory and no visible field. A struct whose fields can't be adapted isn't closed:
// that is an error to report.
func (ti *typeInfo) closed() bool {
	if ti.kind() == kindCustom {
		return false
	}

	if ti.goType.Kind() != reflect.Struct {
		return true
	}

	sa, err := ti.adapter()

	return err == nil && sa.size() == 0
}

// MustWrap is the panic-on-error twin of Wrap (the values.MustRecord idiom).
func MustWrap(ptr any) data.Value {
	v, err := Wrap(ptr)
	if err != nil {
		errs.Panic(err)

		return nil
	}

	return v
}
