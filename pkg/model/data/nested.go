package data

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/errs"
)

// MaxDepth is the deepest nesting a walk over a value accepts. A view of a host
// object is created anew on every read, so a walk can't recognize a value it has
// already visited; a value nested deeper is refused, because it can't be told
// from one that contains itself (ADR-011 v.11 §2.9.1).
const MaxDepth = 1000

// maxPathInError bounds the path a depth error quotes: at MaxDepth the whole one
// is thousands of characters long.
const maxPathInError = 200

// CheckDepth refuses a depth over MaxDepth, naming the path that led there. The
// root of a value is at depth 0.
func CheckDepth(path string, depth int) error {
	if depth <= MaxDepth {
		return nil
	}

	if len(path) > maxPathInError {
		path = path[:maxPathInError] + "…"
	}

	return errs.New(
		errs.M("%q is nested deeper than %d levels or contains itself",
			path, MaxDepth),
		errs.C(errorClass, errs.InvalidParameter))
}

// Nillable is implemented by a Value whose nil pointer is a legal holder of "no
// value". A nil pointer stored as a Value isn't equal to nil, and any other
// method called on it would dereference it.
type Nillable interface {
	// IsNil reports whether the Value is a nil pointer.
	IsNil() bool
}

// IsNil reports whether v is nil or a nil pointer. A Value of the library says so
// itself; only a host type that isn't Nillable is looked at by reflection.
func IsNil(v Value) bool {
	if v == nil {
		return true
	}

	if n, ok := v.(Nillable); ok {
		return n.IsNil()
	}

	rv := reflect.ValueOf(v)

	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// IsComposite reports whether v is a record, a list or a map, and not a scalar.
func IsComposite(v Value) bool {
	return v != nil && kindOf(v) != kindScalar
}

// absentClasses are the error classes that say "there is no such part". The two
// of a list occur when the host shortens a live slice between Count and GetAt.
var absentClasses = []string{
	errs.EmptyNotAllowed, errs.ObjectNotFound,
	errs.OutOfRangeError, errs.EmptyCollectionError,
}

// IsAbsent reports whether an error of Field, Entry or GetAt says that there is
// no such part or that it is nil. Any other error means that the read failed.
func IsAbsent(err error) bool {
	var ae *errs.ApplicationError

	if !errors.As(err, &ae) {
		return false
	}

	return slices.ContainsFunc(absentClasses, ae.HasClass)
}

// CopyValue copies the whole value of src into dst; the two share nothing
// afterwards that a path can reach. Get alone isn't enough for that: for a
// wrapped struct it returns the struct with its pointers.
func CopyValue(ctx context.Context, dst, src Value) error {
	if IsNil(dst) {
		return errs.New(
			errs.M("CopyValue: a nil dst isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if IsNil(src) {
		return errs.New(
			errs.M("CopyValue: a nil src isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	return dst.Update(ctx, src.Clone().Get(ctx))
}
