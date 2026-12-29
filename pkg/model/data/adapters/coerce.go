package adapters

import (
	"context"
	"reflect"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// coerce resolves an incoming value to a Go value of the target type: the raw value
// directly, or — when it is a data.Value (the shape the SetPath/SetField seams hand
// over) — its Get snapshot. A shape that fits neither way is a classified type-clash
// error naming op and target.
//
// A data.Value that is stored as it is, is cloned first: it may be a view into the
// very struct it is stored in, and share its lock. If its clone is of a type that doesn't
// fit, the value itself is stored.
//
// It must be called before the lock of the struct is taken, for the same reason.
func coerce(
	ctx context.Context, op string, target reflect.Type, v any,
) (any, error) {
	if v != nil && reflect.TypeOf(v).AssignableTo(target) {
		fit, _ := assigned(target, detachedValue(target, v))

		return fit, nil
	}

	if dv, ok := v.(data.Value); ok && !data.IsNil(dv) {
		if fit, ok := assigned(target, dv.Get(ctx)); ok {
			return fit, nil
		}
	}

	return nil, errs.New(
		errs.M("%s: a value of type %s isn't assignable to %s",
			op, typeName(v), target.String()),
		errs.C(errorClass, errs.TypeCastingError))
}

// assigned returns v as a value of the target type, if Go lets it be assigned: a
// []string becomes the named slice type it is assigned to. For an interface it stays
// as it is. A nil v fits nothing.
func assigned(target reflect.Type, v any) (any, bool) {
	if v == nil {
		return nil, false
	}

	t := reflect.TypeOf(v)

	switch {
	case t == target:
		return v, true

	case !t.AssignableTo(target):
		return nil, false

	case target.Kind() == reflect.Interface:
		return v, true
	}

	return reflect.ValueOf(v).Convert(target).Interface(), true
}

// detachedValue returns the clone of a data.Value that fits the target, and any other
// value as it is. A value whose clone doesn't fit stays as it is too. It is asked
// before the value gets the target type, which may be no data.Value any more.
func detachedValue(target reflect.Type, v any) any {
	dv, ok := v.(data.Value)
	if !ok || data.IsNil(dv) || !reflect.TypeOf(v).AssignableTo(target) {
		return v
	}

	fresh := dv.Clone()
	if fresh == nil || !reflect.TypeOf(fresh).AssignableTo(target) {
		return v
	}

	return fresh
}

// typeName names the type of v in an error. The value itself isn't printed: a map
// that contains itself would never end. A view of this package is named without the
// place it is generic over.
func typeName(v any) string {
	if v == nil {
		return "nil"
	}

	if n, ok := v.(interface{ viewName() string }); ok {
		return n.viewName()
	}

	return reflect.TypeOf(v).String()
}
