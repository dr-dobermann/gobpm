package adapters

import (
	"context"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// sliceCollection is the live data.Collection view over a slice field: reads
// and mutations go through the field, so the host's slice IS the
// collection. The mutex is the root wrapper's. Struct elements come back as live
// sub-record views, scalars raw (the values.Array precedent).
type sliceCollection[P listPlace[P]] struct {
	at P
	mu *sync.Mutex
}

// ******************** data.Value ********************

// Get returns a snapshot of the whole list: a new slice of the element type,
// empty for a nil slice. It is unnamed even if the field has a named slice type,
// so that a values.Array of the same element type accepts it. An element that is
// a data.Value is cloned, any other one is copied as Go assigns it.
func (s *sliceCollection[P]) Get(_ context.Context) any {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.at.snapshot(s.mu)
}

// Update replaces all elements of the live slice. It accepts a slice of the
// element type, or a []any whose every element is assignable to it; nothing is
// converted. Any other value is refused and the slice stays as it was.
func (s *sliceCollection[P]) Update(_ context.Context, value any) error {
	// before the lock: an element may be a view into the same struct
	fresh, err := s.at.resolve(value)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.at.store(fresh)

	return nil
}

// Lock locks the root mutex shared with every view into the wrapped struct.
func (s *sliceCollection[P]) Lock() { s.mu.Lock() }

// Unlock unlocks the shared root mutex.
func (s *sliceCollection[P]) Unlock() { s.mu.Unlock() }

func (s *sliceCollection[P]) viewName() string { return "*adapters.sliceCollection" }

// Type returns the slice type name.
func (s *sliceCollection[P]) Type() string { return s.at.typeName() }

// Clone returns a DETACHED copy of the collection over its own storage and mutex:
// nothing a path can reach is shared with the live struct (ADR-011, §2.9.1).
func (s *sliceCollection[P]) Clone() data.Value {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.cloneUnder(newCloner(s.mu))
}

func (s *sliceCollection[P]) rootLock() *sync.Mutex { return s.mu }

func (s *sliceCollection[P]) cloneUnder(c cloner) data.Value {
	fresh := &sliceCollection[P]{mu: c.to}
	c.remember(s, fresh)
	fresh.at = s.at.clone(c)

	return fresh
}

// ******************** data.Collection ********************

// Count returns the live slice's length.
func (s *sliceCollection[P]) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.at.size()
}

// GetAll returns every element, struct elements as live sub-record views.
func (s *sliceCollection[P]) GetAll(_ context.Context) []any {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]any, s.at.size())
	for i := range out {
		v, err := s.at.elem(i, s.mu)
		if err != nil {
			v = s.at.loadElem(i)
		}

		out[i] = v
	}

	return out
}

// GetKeys returns the element indexes.
func (s *sliceCollection[P]) GetKeys() []any {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]any, s.at.size())
	for i := range out {
		out[i] = i
	}

	return out
}

// Clear empties the live slice.
func (s *sliceCollection[P]) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.at.clear()
}

// Add appends value to the live slice (type-checked).
func (s *sliceCollection[P]) Add(ctx context.Context, value any) error {
	fresh, err := s.at.resolveElem(ctx, "Add", value)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.at.insert(s.at.size(), fresh)

	return nil
}

// GetAt returns the element at index — a live sub-record view for a struct
// element, the raw value for a scalar.
func (s *sliceCollection[P]) GetAt(_ context.Context, index any) (any, error) {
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

	return s.at.elem(idx, s.mu)
}

// SetAt sets the element at index with the S2 bounds: [0, len) replaces,
// index == len appends, past-len errors.
func (s *sliceCollection[P]) SetAt(ctx context.Context, index, value any) error {
	idx, ok := index.(int)
	if !ok {
		return errs.New(
			errs.M("SetAt: index (%v) isn't an int", index),
			errs.C(errorClass, errs.TypeCastingError))
	}

	fresh, err := s.at.resolveElem(ctx, "SetAt", value)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case idx >= 0 && idx < s.at.size():
		s.at.storeElem(idx, fresh)

	case idx == s.at.size():
		s.at.insert(idx, fresh)

	default:
		return errs.New(
			errs.M("SetAt: index %d is out of range (len: %d)",
				idx, s.at.size()),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	return nil
}

// Insert places value at index in [0, len] (type-checked).
func (s *sliceCollection[P]) Insert(
	ctx context.Context, value, index any,
) error {
	idx, ok := index.(int)
	if !ok {
		return errs.New(
			errs.M("Insert: index (%v) isn't an int", index),
			errs.C(errorClass, errs.TypeCastingError))
	}

	fresh, err := s.at.resolveElem(ctx, "Insert", value)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if idx < 0 || idx > s.at.size() {
		return errs.New(
			errs.M("Insert: index %d is out of range (len: %d)",
				idx, s.at.size()),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	s.at.insert(idx, fresh)

	return nil
}

// Delete removes the element at index.
func (s *sliceCollection[P]) Delete(_ context.Context, index any) error {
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

	s.at.remove(idx)

	return nil
}

// checkIndex validates a random-access index against the live length.
func (s *sliceCollection[P]) checkIndex(idx int) error {
	if s.at.size() == 0 {
		return errs.New(
			errs.M("collection is empty"),
			errs.C(errorClass, errs.EmptyCollectionError))
	}

	if idx < 0 || idx >= s.at.size() {
		return errs.New(
			errs.M("index %d is out of range (max index: %d)",
				idx, s.at.size()-1),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	return nil
}

// compile-time interface check.
var _ data.Collection = (*sliceCollection[reflList])(nil)
