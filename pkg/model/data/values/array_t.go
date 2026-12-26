package values

import (
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/errs"
)

// In this file is a collection of typed methods of Array[T]

// GetT is a typed version of Get: a snapshot of the whole list.
func (a *Array[T]) GetT() []T {
	a.lock.Lock()
	defer a.lock.Unlock()

	return cloneList(a.elements)
}

// UpdateT is a typed version of Update: it replaces all elements of the list.
func (a *Array[T]) UpdateT(list []T) error {
	for _, el := range list {
		if err := refuseSelf("Array.Update", a, el); err != nil {
			return err
		}
	}

	fresh := cloneList(list)

	a.lock.Lock()
	defer a.lock.Unlock()

	a.elements = fresh

	return nil
}

// GetKeysT is a typed version of GetKeys.
func (a *Array[T]) GetKeysT() []int {
	a.lock.Lock()
	defer a.lock.Unlock()

	res := make([]int, len(a.elements))
	for i := range a.elements {
		res[i] = i
	}

	return res
}

// AddT is a typed version of Add.
func (a *Array[T]) AddT(value T) error {
	if err := refuseSelf("Array.Add", a, value); err != nil {
		return err
	}

	a.lock.Lock()
	defer a.lock.Unlock()

	a.elements = append(a.elements, value)

	return nil
}

// GetAtT is typed version of GetAt.
func (a *Array[T]) GetAtT(index int) (T, error) {
	a.lock.Lock()
	defer a.lock.Unlock()

	if err := checkIndex(index, a); err != nil {
		var emptyValue T

		return emptyValue, err
	}

	return a.elements[index], nil
}

// SetAtT is a typed version of SetAt.
func (a *Array[T]) SetAtT(index int, value T) error {
	if err := refuseSelf("Array.SetAt", a, value); err != nil {
		return err
	}

	a.lock.Lock()
	defer a.lock.Unlock()

	if err := checkPosition("set", index, len(a.elements)); err != nil {
		return err
	}

	if index == len(a.elements) {
		a.elements = append(a.elements, value)

		return nil
	}

	a.elements[index] = value

	return nil
}

// InsertT is a typed version of Insert.
func (a *Array[T]) InsertT(value T, index int) error {
	if err := refuseSelf("Array.Insert", a, value); err != nil {
		return err
	}

	a.lock.Lock()
	defer a.lock.Unlock()

	if err := checkPosition("insert", index, len(a.elements)); err != nil {
		return err
	}

	a.elements = slices.Insert(a.elements, index, value)

	return nil
}

// DeleteT is a typed version of Delete.
func (a *Array[T]) DeleteT(index int) error {
	a.lock.Lock()
	defer a.lock.Unlock()

	if err := checkIndex(index, a); err != nil {
		return err
	}

	a.elements = slices.Delete(a.elements, index, index+1)

	return nil
}

// checkPosition checks a position a value may be placed at: any index of the
// list and its end — unlike checkIndex, which admits only existing elements.
func checkPosition(op string, index, length int) error {
	if index < 0 || index > length {
		return errs.New(
			errs.M("%s index %d is out of range (len: %d)", op, index, length),
			errs.C(errorClass, errs.OutOfRangeError))
	}

	return nil
}
