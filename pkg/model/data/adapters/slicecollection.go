package adapters

import (
	"context"
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// sliceCollection is the live data.Collection view over a slice field: reads
// and mutations go through the addressable field, so the host's slice IS the
// collection. The mutex is the root wrapper's (SRD-045 §4.6). Element access follows the §4.10 resolution order, resolved once at construction —
// struct elements come back as live sub-record views, scalars raw (the
// values.Array precedent).
type sliceCollection struct {
	mu    *sync.Mutex
	slice reflect.Value
	typ   string
	elem  fieldInfo
}

// newSliceCollection builds the view over an addressable slice field.
func newSliceCollection(fld reflect.Value, mu *sync.Mutex) *sliceCollection {
	return &sliceCollection{
		slice: fld,
		elem:  classifyType(fld.Type().Elem()),
		mu:    mu,
		typ:   fld.Type().String(),
	}
}

// elemView materializes element i per the resolved element kind: a
// Register-ed custom view, the held data.Value itself (passthrough), a live
// sub-record for a struct, or the raw value for a scalar leaf.
func (s *sliceCollection) elemView(i int) (any, error) {
	el := s.slice.Index(i)

	switch s.elem.kind {
	case kindCustom:
		ta, _ := customFor(s.elem.goType)

		return ta.custom(el.Addr()), nil

	case kindRecord:
		if s.elem.isPtr {
			if el.IsNil() {
				return nil, errs.New(
					errs.M("element %d is a nil %s", i, el.Type().String()),
					errs.C(errorClass, errs.EmptyNotAllowed))
			}

			el = el.Elem()
		}

		ta, err := adapterFor(s.elem.goType)
		if err != nil {
			return nil, err
		}

		return &structRecord{ptr: el, ta: ta, mu: s.mu,
			handle: s.elem.isPtr && isHandle(s.elem.goType)}, nil

	default: // kindPassthrough and kindLeaf both surface the raw value
		return el.Interface(), nil
	}
}

// ******************** data.Value ********************

// Get returns a snapshot of the whole list: a new slice of the element type,
// empty for a nil slice. It is unnamed even if the field has a named slice type,
// so that a values.Array of the same element type accepts it. An element that is
// a data.Value is cloned, any other one is copied as Go assigns it.
func (s *sliceCollection) Get(_ context.Context) any {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.snapshot(s.slice).Interface()
}

// snapshot copies src, a slice with the element type of the list.
func (s *sliceCollection) snapshot(src reflect.Value) reflect.Value {
	out := reflect.MakeSlice(
		reflect.SliceOf(s.slice.Type().Elem()), src.Len(), src.Len())
	reflect.Copy(out, src)

	if holdsValues(s.elem, out.Type().Elem()) {
		for i := range out.Len() {
			cloneHeld(out.Index(i))
		}
	}

	return out
}

// Update replaces all elements of the live slice. It accepts a slice of the
// element type, or a []any whose every element is assignable to it; nothing is
// converted. Any other value is refused and the slice stays as it was.
func (s *sliceCollection) Update(_ context.Context, value any) error {
	list, err := s.listOf(value)
	if err != nil {
		return err
	}

	// before the lock: an element may be a view into the same struct
	fresh := s.snapshot(list)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.slice.Set(fresh)

	return nil
}

// listOf resolves the payload of a whole-list Update.
func (s *sliceCollection) listOf(value any) (reflect.Value, error) {
	elem := s.slice.Type().Elem()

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
				rv.Type().String(), elem.String()),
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
					i, ev.Type().String(), elem.String()),
				errs.C(errorClass, errs.TypeCastingError))
		}

		list.Index(i).Set(ev)
	}

	return list, nil
}

// Lock locks the root mutex shared with every view into the wrapped struct.
func (s *sliceCollection) Lock() { s.mu.Lock() }

// Unlock unlocks the shared root mutex.
func (s *sliceCollection) Unlock() { s.mu.Unlock() }

// Type returns the cached slice type name.
func (s *sliceCollection) Type() string { return s.typ }

// Clone returns a DETACHED copy of the collection over its own storage and mutex:
// nothing a path can reach is shared with the live struct (ADR-011 v.11 §2.9.1).
func (s *sliceCollection) Clone() data.Value {
	s.mu.Lock()
	defer s.mu.Unlock()

	return newSliceCollection(cloneNative(s.slice), &sync.Mutex{})
}

// ******************** data.Collection ********************

// Count returns the live slice's length.
func (s *sliceCollection) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.slice.Len()
}

// GetAll returns every element, struct elements as live sub-record views.
func (s *sliceCollection) GetAll(_ context.Context) []any {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]any, s.slice.Len())
	for i := range s.slice.Len() {
		v, err := s.elemView(i)
		if err != nil {
			v = s.slice.Index(i).Interface()
		}

		out[i] = v
	}

	return out
}

// GetKeys returns the element indexes.
func (s *sliceCollection) GetKeys() []any {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]any, s.slice.Len())
	for i := range s.slice.Len() {
		out[i] = i
	}

	return out
}

// Clear empties the live slice.
func (s *sliceCollection) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.slice.Set(reflect.MakeSlice(s.slice.Type(), 0, 0))
}

// Add appends value to the live slice (type-checked).
func (s *sliceCollection) Add(ctx context.Context, value any) error {
	rv, err := coerce(ctx, "Add", s.slice.Type().Elem(), value)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.slice.Set(reflect.Append(s.slice, rv))

	return nil
}

// GetAt returns the element at index — a live sub-record view for a struct
// element, the raw value for a scalar.
func (s *sliceCollection) GetAt(_ context.Context, index any) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx, ok := index.(int)
	if !ok {
		return nil, errs.New(
			errs.M("GetAt: index (%v) isn't an int", index),
			errs.C(errorClass, errs.TypeCastingError))
	}

	if err := s.checkIndex(idx); err != nil {
		return nil, err
	}

	return s.elemView(idx)
}

// SetAt sets the element at index with the S2 bounds: [0, len) replaces,
// index == len appends, past-len errors.
func (s *sliceCollection) SetAt(ctx context.Context, index, value any) error {
	idx, ok := index.(int)
	if !ok {
		return errs.New(
			errs.M("SetAt: index (%v) isn't an int", index),
			errs.C(errorClass, errs.TypeCastingError))
	}
	rv, err := coerce(ctx, "SetAt", s.slice.Type().Elem(), value)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case idx >= 0 && idx < s.slice.Len():
		s.slice.Index(idx).Set(rv)

	case idx == s.slice.Len():
		s.slice.Set(reflect.Append(s.slice, rv))

	default:
		return errs.New(
			errs.M("SetAt: index %d is out of range (len: %d)",
				idx, s.slice.Len()),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	return nil
}

// Insert places value at index in [0, len] (type-checked).
func (s *sliceCollection) Insert(
	ctx context.Context, value, index any,
) error {
	idx, ok := index.(int)
	if !ok {
		return errs.New(
			errs.M("Insert: index (%v) isn't an int", index),
			errs.C(errorClass, errs.TypeCastingError))
	}
	rv, err := coerce(ctx, "Insert", s.slice.Type().Elem(), value)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if idx < 0 || idx > s.slice.Len() {
		return errs.New(
			errs.M("Insert: index %d is out of range (len: %d)",
				idx, s.slice.Len()),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	grown := reflect.Append(s.slice, rv) // grow by one, then shift the tail
	reflect.Copy(grown.Slice(idx+1, grown.Len()), grown.Slice(idx, grown.Len()))
	grown.Index(idx).Set(rv)
	s.slice.Set(grown)

	return nil
}

// Delete removes the element at index.
func (s *sliceCollection) Delete(_ context.Context, index any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx, ok := index.(int)
	if !ok {
		return errs.New(
			errs.M("Delete: index (%v) isn't an int", index),
			errs.C(errorClass, errs.TypeCastingError))
	}

	if err := s.checkIndex(idx); err != nil {
		return err
	}

	head := s.slice.Slice(0, idx)
	tail := s.slice.Slice(idx+1, s.slice.Len())
	s.slice.Set(reflect.AppendSlice(head, tail))

	return nil
}

// checkIndex validates a random-access index against the live length.
func (s *sliceCollection) checkIndex(idx int) error {
	if s.slice.Len() == 0 {
		return errs.New(
			errs.M("collection is empty"),
			errs.C(errorClass, errs.EmptyCollectionError))
	}

	if idx < 0 || idx >= s.slice.Len() {
		return errs.New(
			errs.M("index %d is out of range (max index: %d)",
				idx, s.slice.Len()-1),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	return nil
}

// compile-time interface checks (the values-package idiom).
var (
	sliceCollectionChecker *sliceCollection
	_                      data.Value      = sliceCollectionChecker
	_                      data.Collection = sliceCollectionChecker
)
