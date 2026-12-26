package values

import (
	"context"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// In this file is what a list, a record and a map share about the data.Values
// they hold (ADR-011 v.11 §2.9.1): a clone shares nothing with its original, and
// a value does not contain itself.

// IsNil reports whether the Array is a nil pointer.
func (a *Array[T]) IsNil() bool { return a == nil }

// IsNil reports whether the Map is a nil pointer.
func (m *Map[T]) IsNil() bool { return m == nil }

// IsNil reports whether the Record is a nil pointer.
func (r *Record) IsNil() bool { return r == nil }

// IsNil reports whether the Variable is a nil pointer.
func (v *Variable[T]) IsNil() bool { return v == nil }

// heldValue returns el as a data.Value if it is one, a nil one excepted.
func heldValue(el any) (data.Value, bool) {
	v, ok := el.(data.Value)
	if !ok || data.IsNil(v) {
		return nil, false
	}

	return v, true
}

// cloneHeld returns the clone of an element that is a data.Value, and any other
// element as Go assigns it.
func cloneHeld[T any](el T) T {
	v, ok := heldValue(el)
	if !ok {
		return el
	}

	c, ok := v.Clone().(T)
	if !ok {
		// A host type whose Clone answers with another type can't be stored
		// under T.
		return el
	}

	return c
}

// cloneList copies a list, never into nil.
func cloneList[T any](list []T) []T {
	out := make([]T, len(list))
	for i, el := range list {
		out[i] = cloneHeld(el)
	}

	return out
}

// refuseSelf refuses to store el into self if el is self or holds it at any
// depth: every walk over such a value, a Clone included, would never end.
//
// It must be called before self is locked, since it reads the values el holds. The
// check and the write that follows are two steps: two goroutines that store two
// values into each other at one moment aren't noticed. One lock for all values would
// close this, but unrelated instances would wait for each other, and a host that
// holds the Lock of a value could block them for ever.
func refuseSelf(op string, self data.Value, el any) error {
	found, err := holds(context.Background(), el, self, "", 0)
	if err != nil {
		return errs.New(
			errs.M("%s: couldn't check the value to store", op),
			errs.C(errorClass, errs.InvalidParameter),
			errs.E(err))
	}

	if found {
		return errs.New(
			errs.M("%s: a value can't contain itself", op),
			errs.C(errorClass, errs.InvalidParameter))
	}

	return nil
}

// holds reports whether el, found at path, is target or has it inside.
func holds(
	ctx context.Context, el any, target data.Value, path string, depth int,
) (bool, error) {
	v, ok := heldValue(el)
	if !ok {
		return false, nil
	}

	if v == target {
		return true, nil
	}

	if err := data.CheckDepth(path, depth); err != nil {
		return false, err
	}

	return anyPart(ctx, v,
		func(child any, err error, step func() string) (bool, error) {
			if err != nil {
				if data.IsAbsent(err) {
					return false, nil
				}

				return false, err
			}

			if _, ok := heldValue(child); !ok {
				return false, nil // a list of scalars costs no path strings
			}

			return holds(ctx, child, target, path+step(), depth+1)
		})
}

// anyPart reads the parts of a composite value one by one until found answers
// true or an error. A scalar has no parts.
func anyPart(
	ctx context.Context, v data.Value,
	found func(child any, err error, step func() string) (bool, error),
) (bool, error) {
	switch n := v.(type) {
	case data.Record:
		for _, k := range n.Keys() {
			child, err := n.Field(ctx, k)

			ok, err := found(child, err, func() string { return "." + k })
			if ok || err != nil {
				return ok, err
			}
		}

	case data.Collection:
		for i := range n.Count() {
			child, err := n.GetAt(ctx, i)

			ok, err := found(child, err, func() string { return indexLabel(i) })
			if ok || err != nil {
				return ok, err
			}
		}

	case data.Map:
		for _, k := range n.Keys() {
			child, err := n.Entry(ctx, k)

			ok, err := found(child, err,
				func() string { return data.KeyLabel(k) })
			if ok || err != nil {
				return ok, err
			}
		}
	}

	return false, nil
}
