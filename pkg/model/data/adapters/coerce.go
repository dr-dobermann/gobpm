package adapters

import (
	"context"
	"reflect"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// coerce resolves an incoming value to something assignable to the target Go
// type: the raw value directly, or — when it is a data.Value (the shape the
// SetPath/SetField seams hand over) — its Get snapshot. A shape that fits
// neither way is a classified type-clash error naming op and target.
//
// A data.Value that is stored as it is, is cloned first: it may be a view into the
// very struct it is stored in, and share its lock.
//
// It must be called before the lock of the struct is taken, for the same reason.
func coerce(
	ctx context.Context, op string, target reflect.Type, v any,
) (reflect.Value, error) {
	if v != nil {
		rv := reflect.ValueOf(v)
		if rv.Type().AssignableTo(target) {
			return detachedValue(target, rv), nil
		}

		if dv, ok := v.(data.Value); ok {
			raw := dv.Get(ctx)
			if raw != nil {
				rv = reflect.ValueOf(raw)
				if rv.Type().AssignableTo(target) {
					return rv, nil
				}
			}
		}
	}

	return reflect.Value{}, errs.New(
		errs.M("%s: a value of type %s isn't assignable to %s",
			op, typeName(v), target.String()),
		errs.C(errorClass, errs.TypeCastingError))
}

// detachedValue returns the clone of a data.Value, and any other value as it is. A
// value whose clone doesn't fit the target stays as it is too.
func detachedValue(target reflect.Type, rv reflect.Value) reflect.Value {
	v, ok := rv.Interface().(data.Value)
	if !ok || data.IsNil(v) {
		return rv
	}

	if cv := reflect.ValueOf(v.Clone()); cv.IsValid() &&
		cv.Type().AssignableTo(target) {
		return cv
	}

	return rv
}

// typeName names the type of v in an error. The value itself isn't printed: a map
// that contains itself would never end.
func typeName(v any) string {
	if v == nil {
		return "nil"
	}

	return reflect.TypeOf(v).String()
}
