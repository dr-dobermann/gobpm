package values

import (
	"context"
	"io"
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// Array is a implementation of the data.Collection and data.Value interfaces.
type Array[T any] struct {
	elements []T
	index    int
	lock     sync.Mutex
}

// NewArray creates a new Array of T type, fill it with values and
// returns its pointer
func NewArray[T any](values ...T) *Array[T] {
	a := Array[T]{
		elements: make([]T, len(values)),
		index:    -1,
	}

	if len(values) > 0 {
		copy(a.elements, values)
		a.index = 0
	}

	return &a
}

// Get returns value of the Value.
// For collection Get retrieves element with current index
// if collection is empty then panic will be fired.
func (a *Array[T]) Get(_ context.Context) any {
	a.lock.Lock()
	defer a.lock.Unlock()

	if a.index < 0 {
		errs.Panic("collection is empty")
	}

	return a.elements[a.index]
}

// Lock locks Value's internal mutex in case user need to update internal
// Value throug its pointer.
func (a *Array[T]) Lock() {
	a.lock.Lock()
}

// Unlock unlocks internal Value's mutex.
func (a *Array[T]) Unlock() {
	a.lock.Unlock()
}

// Update sets new value of the Value.
// For collection Update changes element with current index;
// on an empty collection it returns an EmptyCollectionError.
func (a *Array[T]) Update(_ context.Context, value any) error {
	a.lock.Lock()
	defer a.lock.Unlock()

	if a.index < 0 {
		return errs.New(
			errs.M("collection is empty"),
			errs.C(errorClass, errs.EmptyCollectionError))
	}

	v, err := checkValue[T](value)
	if err != nil {
		return err
	}

	a.elements[a.index] = v

	return nil
}

// Type returns string representation of the Value's type.
func (a *Array[T]) Type() string {
	return reflect.TypeFor[T]().Name()
}

// Clone creates a clone of the Array with copies of the Array's elemnts,
// preserving the iteration cursor so the clone resumes at the same position.
func (a *Array[T]) Clone() data.Value {
	a.lock.Lock()
	defer a.lock.Unlock()

	clone := NewArray[T](a.elements...)
	clone.index = a.index

	return clone
}

// ********************* Collection interface **********************************

// Count returns legth of the collection.
func (a *Array[T]) Count() int {
	a.lock.Lock()
	defer a.lock.Unlock()

	return len(a.elements)
}

// Rewind sets current index in collection to 0.
func (a *Array[T]) Rewind() {
	a.lock.Lock()
	defer a.lock.Unlock()

	if a.index < 0 {
		return
	}

	a.index = 0
}

// GoTo sets collection current index to desired position.
// first element has 0 index.
func (a *Array[T]) GoTo(index any) error {
	a.lock.Lock()
	defer a.lock.Unlock()

	idx, err := checkValue[int](index)
	if err != nil {
		return err
	}

	if idx < 0 {
		idx = len(a.elements) + idx
	}

	if err := checkIndex[T](idx, a); err != nil {
		return err
	}

	a.index = idx

	return nil
}

// Next shifts current index of the collection for given distance.
// if distance is negative then index shifted backwards.
func (a *Array[T]) Next(dir data.StepDirection) error {
	a.lock.Lock()
	defer a.lock.Unlock()

	idx := a.index

	if dir == data.StepForward {
		idx++
	} else {
		idx--
	}

	if idx == len(a.elements) {
		return io.EOF
	}

	if err := checkIndex[T](idx, a); err != nil {
		return err
	}

	a.index = idx

	return nil
}

// GetAll returns all values of the collection.
func (a *Array[T]) GetAll(_ context.Context) []any {
	a.lock.Lock()
	defer a.lock.Unlock()

	res := make([]any, len(a.elements))
	for i, e := range a.elements {
		res[i] = e
	}

	return res
}

// GetKeys returns a list of keys
func (a *Array[T]) GetKeys() []any {
	a.lock.Lock()
	defer a.lock.Unlock()

	res := make([]any, len(a.elements))
	for i := range a.elements {
		res[i] = i
	}

	return res
}

// Index returns current index in the collection.
// Index is -1 on empty collection.
func (a *Array[T]) Index() any {
	a.lock.Lock()
	defer a.lock.Unlock()

	return a.index
}

// Clear removes all elements in the collection and
// sets index to -1.
func (a *Array[T]) Clear() {
	a.lock.Lock()
	defer a.lock.Unlock()

	a.elements = []T{}
	a.index = -1
}

// Add adds new value into the end of the collection.
// If there is any problem occurred, then error returned.
func (a *Array[T]) Add(_ context.Context, value any) error {
	a.lock.Lock()
	defer a.lock.Unlock()

	v, err := checkValue[T](value)
	if err != nil {
		return err
	}

	a.elements = append(a.elements, v)

	if a.index < 0 {
		a.index = 0
	}

	return nil
}

// GetAt tries to retrieve a values at index and returns it on success
// or returns error on failure.
func (a *Array[T]) GetAt(_ context.Context, index any) (any, error) {
	a.lock.Lock()
	defer a.lock.Unlock()

	idx, err := checkValue[int](index)
	if err != nil {
		var v T

		return v, err
	}

	if err := checkIndex[T](idx, a); err != nil {
		var emptyValue T

		return emptyValue, err
	}

	return a.elements[idx], nil
}

// SetAt sets the element at index (data.Collection): an index in [0, len)
// replaces, index == len appends (seating the cursor if the collection was
// empty, as Add does), index > len (or negative) is an OutOfRangeError. It does
// not move the iteration cursor.
func (a *Array[T]) SetAt(_ context.Context, index, value any) error {
	v, err := checkValue[T](value)
	if err != nil {
		return err
	}

	idx, err := checkValue[int](index)
	if err != nil {
		return err
	}

	a.lock.Lock()
	defer a.lock.Unlock()

	return a.setAt(idx, v)
}

// setAt is the locked core shared by SetAt and SetAtT.
func (a *Array[T]) setAt(idx int, v T) error {
	switch {
	case idx >= 0 && idx < len(a.elements):
		a.elements[idx] = v

	case idx == len(a.elements):
		a.elements = append(a.elements, v)
		if a.index < 0 {
			a.index = 0
		}

	default:
		return errs.New(
			errs.M("set index %d is out of range (len: %d)",
				idx, len(a.elements)),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	return nil
}

// Insert adds new value at index.
func (a *Array[T]) Insert(_ context.Context, value, index any) error {
	a.lock.Lock()
	defer a.lock.Unlock()

	v, err := checkValue[T](value)
	if err != nil {
		return err
	}

	idx, err := checkValue[int](index)
	if err != nil {
		return err
	}

	// Insert accepts the append position too: a value may be placed at any index
	// in [0, len], including the end and into an empty collection — unlike
	// checkIndex's random-access bound [0, len), which would reject both.
	if idx < 0 || idx > len(a.elements) {
		return errs.New(
			errs.M("insert index %d is out of range (len: %d)",
				idx, len(a.elements)),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	wasEmpty := len(a.elements) == 0

	a.elements = append(a.elements[:idx],
		append([]T{v}, a.elements[idx:]...)...)

	// Inserting into an empty collection establishes the cursor so Get works,
	// mirroring NewArray/Add.
	if wasEmpty {
		a.index = 0
	}

	return nil
}

// Delete removes collection element on index position.
func (a *Array[T]) Delete(_ context.Context, index any) error {
	a.lock.Lock()
	defer a.lock.Unlock()

	idx, err := checkValue[int](index)
	if err != nil {
		return err
	}

	if err := checkIndex[T](idx, a); err != nil {
		return err
	}

	a.elements = append(a.elements[:idx], a.elements[idx+1:]...)

	// Re-seat the cursor on every successful delete — including the one that
	// empties the collection — so the collection stays usable (FIX-014 1.3).
	if len(a.elements) == 0 {
		a.index = -1
	} else if a.index >= len(a.elements) {
		a.index = len(a.elements) - 1
	}

	return nil
}

// checkIndex tests if collection is empty and is index is in elements range.
// on failure it returns error of EmptyCollectionError or OutOfRangeError class.
func checkIndex[T any](index int, a *Array[T]) error {
	if err := checkForEmpty[T](a); err != nil {
		return err
	}

	if index < 0 || index > len(a.elements)-1 {
		return errs.New(
			errs.M("index %d is out of range (max index: %d)",
				index, len(a.elements)-1),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	return nil
}

func checkForEmpty[T any](a *Array[T]) error {
	// check if collection is empty
	if a.index < 0 {
		return errs.New(
			errs.M("collection is empty"),
			errs.C(errorClass, errs.EmptyCollectionError))
	}

	return nil
}

// checkValue tries to cast value from any to T and returns casted value
// on success or error on failure.
// An untyped nil is refused for every T, an interface included: it doesn't show
// that the caller meant a value. A caller who does mean it has the typed twins.
func checkValue[T any](value any) (T, error) {
	var zero T

	if value == nil {
		return zero, errs.New(
			errs.M("a nil value isn't allowed for type %q",
				reflect.TypeFor[T]().String()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	v, ok := value.(T)
	if !ok {
		// The name is asked of the type T: the zero value of an interface T has
		// no type to ask.
		return zero, errs.New(
			errs.M("value (%v) isn't a value of type %q",
				value, reflect.TypeFor[T]().String()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	return v, nil
}

// *****************************************************************************
// check implementation of the data.Value and data.Collection interfaces.
var (
	arrayInterfaceChecker *Array[int]
	_                     data.Collection = arrayInterfaceChecker
	_                     data.Value      = arrayInterfaceChecker
)
