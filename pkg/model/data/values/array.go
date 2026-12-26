package values

import (
	"context"
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// Array is an implementation of the data.Collection and data.Value interfaces.
type Array[T any] struct {
	elements []T
	lock     sync.Mutex
}

// NewArray creates a new Array of T type, fill it with values and
// returns its pointer
func NewArray[T any](values ...T) *Array[T] {
	return &Array[T]{elements: append([]T{}, values...)}
}

// Get returns a snapshot of the whole list: a new []T, empty for an empty list.
// Changing it doesn't change the list. An element that is a data.Value is cloned.
func (a *Array[T]) Get(_ context.Context) any {
	return a.GetT()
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

// Update replaces all elements of the list. It accepts a []T, or a []any whose
// every element is assignable to T; nothing is converted. Any other value is
// refused and the list stays as it was. An element that is a data.Value is
// cloned.
func (a *Array[T]) Update(_ context.Context, value any) error {
	elements, err := listOf[T](value)
	if err != nil {
		return err
	}

	return a.UpdateT(elements)
}

// Type returns string representation of the Value's type.
func (a *Array[T]) Type() string {
	return reflect.TypeFor[T]().Name()
}

// Clone creates an independent copy of the Array: an element that is a data.Value
// is cloned, any other one is copied as Go assigns it.
func (a *Array[T]) Clone() data.Value {
	if a == nil {
		return (*Array[T])(nil)
	}

	return &Array[T]{elements: a.GetT()}
}

// ********************* Collection interface **********************************

// Count returns legth of the collection.
func (a *Array[T]) Count() int {
	a.lock.Lock()
	defer a.lock.Unlock()

	return len(a.elements)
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

// Clear removes all elements in the collection.
func (a *Array[T]) Clear() {
	a.lock.Lock()
	defer a.lock.Unlock()

	a.elements = []T{}
}

// Add adds new value into the end of the collection.
// If there is any problem occurred, then error returned.
func (a *Array[T]) Add(_ context.Context, value any) error {
	v, err := checkValue[T](value)
	if err != nil {
		return err
	}

	return a.AddT(v)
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
// replaces, index == len appends, index > len (or negative) is an
// OutOfRangeError.
func (a *Array[T]) SetAt(_ context.Context, index, value any) error {
	v, err := checkValue[T](value)
	if err != nil {
		return err
	}

	idx, err := checkValue[int](index)
	if err != nil {
		return err
	}

	return a.SetAtT(idx, v)
}

// Insert places a new value at index in [0, len], the end position and an empty
// collection included.
func (a *Array[T]) Insert(_ context.Context, value, index any) error {
	v, err := checkValue[T](value)
	if err != nil {
		return err
	}

	idx, err := checkValue[int](index)
	if err != nil {
		return err
	}

	return a.InsertT(v, idx)
}

// Delete removes collection element on index position.
func (a *Array[T]) Delete(_ context.Context, index any) error {
	idx, err := checkValue[int](index)
	if err != nil {
		return err
	}

	return a.DeleteT(idx)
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
	if len(a.elements) == 0 {
		return errs.New(
			errs.M("collection is empty"),
			errs.C(errorClass, errs.EmptyCollectionError))
	}

	return nil
}

// listOf resolves the payload of a whole-list Update to a []T: the slice itself,
// or a []any whose elements all are T. A nil element is a recorded gap and is
// legal only where T is an interface.
func listOf[T any](value any) ([]T, error) {
	if value == nil {
		return nil, errs.New(
			errs.M("a nil value isn't allowed for a list of %q",
				reflect.TypeFor[T]().String()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	if list, ok := value.([]T); ok {
		return list, nil
	}

	raw, ok := value.([]any)
	if !ok {
		return nil, errs.New(
			errs.M("a value of type %q isn't a list of %q",
				reflect.TypeOf(value).String(), reflect.TypeFor[T]().String()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	list := make([]T, len(raw))

	for i, el := range raw {
		// The zero T of an interface type is the nil itself.
		if el == nil && any(list[i]) == nil {
			continue
		}

		v, err := checkValue[T](el)
		if err != nil {
			return nil, errs.New(
				errs.M("element %d doesn't fit the list", i),
				errs.C(errorClass, errs.TypeCastingError),
				errs.E(err))
		}

		list[i] = v
	}

	return list, nil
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
			errs.M("a value of type %q isn't a value of type %q",
				reflect.TypeOf(value).String(), reflect.TypeFor[T]().String()),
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
