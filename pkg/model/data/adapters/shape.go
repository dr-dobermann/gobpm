package adapters

import (
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// Shape says what a value of the type V is for a process: a scalar, a list, a map, a
// pointer to a struct, or a type with an adapter of its own. Scalar, List, Map,
// Pointer and Of make one.
type Shape[V any] interface {
	// info is that of V.
	info() *typeInfo
	// check refuses a shape that doesn't suit V; where names the field.
	check(where string) error
	// view builds the view of *p, which isn't nil if V is a pointer.
	view(p *V, mu *sync.Mutex, behindPtr bool) (data.Value, error)
	// detach detaches *p, a shallow copy.
	detach(c cloner, p *V)
	// plain reports whether detach does nothing for any V.
	plain() bool
}

// Scalar describes a value that no path can enter: a number, a string, a time.Time.
func Scalar[V any]() Shape[V] {
	return &ownShape[V]{ti: infoOf(reflect.TypeFor[V]()), scalar: true}
}

// Of describes a value by the adapter that its type V has of its own: a factory, V
// itself if it is a data.Value, a table, or reflection. The adapter is looked up at
// every access, so the table of V may be registered later, and V may contain itself.
func Of[V any]() Shape[V] {
	return &ownShape[V]{ti: infoOf(reflect.TypeFor[V]())}
}

// Pointer describes a pointer to a struct; to describes the struct.
func Pointer[P ~*V, V any](to Shape[V]) Shape[P] {
	return pointerShape[P, V]{
		to: to, ti: infoOf(reflect.TypeFor[P]()), target: infoOf(reflect.TypeFor[V]())}
}

// List describes a slice; of describes its element.
func List[S ~[]E, E any](of Shape[E]) Shape[S] {
	return listShape[S, E]{of: of, ti: infoOf(reflect.TypeFor[S]())}
}

// Map describes a map with a key of a string type; of describes the value of an entry.
func Map[M ~map[K]V, K ~string, V any](of Shape[V]) Shape[M] {
	return mapShape[M, K, V]{of: of, ti: infoOf(reflect.TypeFor[M]())}
}

// refuse is the error for a shape that doesn't suit its type.
func refuse(class, where, format string, args ...any) error {
	return errs.New(
		errs.M("Describe: %s: "+format, append([]any{where}, args...)...),
		errs.C(errorClass, class))
}

// checkComposite checks a pointer, a list or a map of the type ti, whose parts have
// the shape inner.
func checkComposite[V any](ti *typeInfo, inner Shape[V], where string) error {
	if inner == nil {
		return refuse(errs.EmptyNotAllowed, where, "%s has no inner shape", ti.name)
	}

	if ti.own == kindValue {
		return refuse(errs.InvalidParameter, where,
			"%s is a data.Value itself: describe it by Of", ti.name)
	}

	return inner.check(where)
}

// ******************** a scalar, or a type with an adapter of its own ****************

// ownShape is the shape of Scalar and Of. It is a pointer, so that a view that holds
// it costs no allocation for it.
type ownShape[V any] struct {
	ti     *typeInfo
	scalar bool
}

func (s *ownShape[V]) info() *typeInfo { return s.ti }
func (s *ownShape[V]) plain() bool     { return s.ti.plain() }

func (s *ownShape[V]) check(where string) error {
	if s.scalar && s.ti.enterable() {
		return refuse(errs.InvalidParameter, where,
			"%s isn't a scalar: a path can enter it", s.ti.name)
	}

	return nil
}

// enterable reports whether a path can enter a value of the type, or the type is a
// data.Value. The tags of a struct tell, since a table may be registered later.
func (ti *typeInfo) enterable() bool {
	if ti.own != kindRecord {
		return ti.own != kindLeaf
	}

	for i := range ti.goType.NumField() {
		if _, ok := fieldName(ti.goType.Field(i)); ok {
			return true
		}
	}

	return false
}

func (s *ownShape[V]) view(
	p *V, mu *sync.Mutex, behindPtr bool,
) (data.Value, error) {
	switch s.ti.kind() {
	case kindLeaf:
		return &fieldLeaf[typedPart[V]]{at: typedPart[V]{p: p, shape: s}, mu: mu}, nil

	case kindRecord:
		if t, ok := tableOf[V](s.ti); ok {
			return t.record(p, mu, behindPtr && s.ti.handle()), nil
		}

		return s.ti.recordView(reflect.ValueOf(p).Elem(), mu, behindPtr)
	}

	return reflPart{v: reflect.ValueOf(p).Elem(), of: s.ti}.view(mu)
}

func (s *ownShape[V]) detach(c cloner, p *V) {
	k := s.ti.kind()
	if k == kindLeaf {
		return // opaque: no path goes inside, so it stays as Go assigns it
	}

	if t, ok := tableOf[V](s.ti); ok && k == kindRecord {
		t.detachFields(c, p)

		return
	}

	c.detach(reflect.ValueOf(p).Elem(), s.ti)
}

// ******************** a pointer to a struct ********************

type pointerShape[P ~*V, V any] struct {
	to         Shape[V]
	ti, target *typeInfo
}

func (s pointerShape[P, V]) info() *typeInfo { return s.ti }
func (s pointerShape[P, V]) plain() bool     { return false }

func (s pointerShape[P, V]) check(where string) error {
	if s.target.goType.Kind() != reflect.Struct {
		return refuse(errs.InvalidParameter, where,
			"%s doesn't point to a struct", s.ti.name)
	}

	return checkComposite(s.ti, s.to, where)
}

func (s pointerShape[P, V]) view(
	p *P, mu *sync.Mutex, _ bool,
) (data.Value, error) {
	if s.ti.kind() == kindCustom {
		return s.ti.customView(reflect.ValueOf(p))
	}

	return s.to.view((*V)(*p), mu, true)
}

func (s pointerShape[P, V]) detach(c cloner, p *P) {
	if s.ti.kind() == kindCustom {
		c.detach(reflect.ValueOf(p).Elem(), s.ti)

		return
	}

	if *p == nil || s.target.handle() {
		return
	}

	custom := s.target.kind() == kindCustom

	once(c, p, func() P {
		fresh := new(V)

		if !custom {
			*fresh = *(*V)(*p)
		} else {
			val, ok := s.target.customClone(reflect.ValueOf((*V)(*p)))
			if !ok {
				return *p // as detachPointer does
			}

			*fresh = given[V](val)
		}

		return fresh
	}, func(fresh P) {
		if !custom {
			s.to.detach(c, (*V)(fresh))
		}
	})
}

// ******************** a slice ********************

type listShape[S ~[]E, E any] struct {
	of Shape[E]
	ti *typeInfo
}

func (s listShape[S, E]) info() *typeInfo { return s.ti }
func (s listShape[S, E]) plain() bool     { return false }

func (s listShape[S, E]) check(where string) error {
	return checkComposite(s.ti, s.of, where)
}

func (s listShape[S, E]) view(
	p *S, mu *sync.Mutex, _ bool,
) (data.Value, error) {
	if s.ti.kind() == kindCustom {
		return s.ti.customView(reflect.ValueOf(p))
	}

	return &sliceCollection[typedList[S, E]]{
		at: typedList[S, E]{p: p, shape: s}, mu: mu}, nil
}

func (s listShape[S, E]) detach(c cloner, p *S) {
	if s.ti.kind() == kindCustom {
		c.detach(reflect.ValueOf(p).Elem(), s.ti)

		return
	}

	s.detachElems(c, p)
}

// detachElems detaches the slice even if its type has got a factory since.
func (s listShape[S, E]) detachElems(c cloner, p *S) {
	if *p == nil {
		return
	}

	once(c, p, func() S { return make(S, len(*p)) }, func(fresh S) {
		copy(fresh, *p)

		if plainPart(s.of) {
			return
		}

		for i := range fresh {
			detachPart(c, &fresh[i], s.of)
		}
	})
}

// plainPart reports whether the elements or the entries of the shape of have nothing
// to detach. One of type any may hold a data.Value.
func plainPart[V any](of Shape[V]) bool {
	return of.info().goType.Kind() != reflect.Interface && of.plain()
}

// detachPart detaches an element or an entry. One of type any may hold a data.Value,
// which a path enters there, unlike in a field of type any.
func detachPart[V any](c cloner, p *V, of Shape[V]) {
	if of.info().goType.Kind() == reflect.Interface {
		c.detachElem(reflect.ValueOf(p).Elem(), of.info())

		return
	}

	of.detach(c, p)
}

// ******************** a map ********************

type mapShape[M ~map[K]V, K ~string, V any] struct {
	of Shape[V]
	ti *typeInfo
}

func (s mapShape[M, K, V]) info() *typeInfo { return s.ti }
func (s mapShape[M, K, V]) plain() bool     { return false }

func (s mapShape[M, K, V]) check(where string) error {
	return checkComposite(s.ti, s.of, where)
}

func (s mapShape[M, K, V]) view(
	p *M, mu *sync.Mutex, _ bool,
) (data.Value, error) {
	if s.ti.kind() == kindCustom {
		return s.ti.customView(reflect.ValueOf(p))
	}

	return &mapValue[typedMap[M, K, V]]{
		at: typedMap[M, K, V]{p: p, shape: s}, mu: mu}, nil
}

func (s mapShape[M, K, V]) detach(c cloner, p *M) {
	if s.ti.kind() == kindCustom {
		c.detach(reflect.ValueOf(p).Elem(), s.ti)

		return
	}

	s.detachEntries(c, p)
}

// detachEntries detaches the map even if its type has got a factory since.
func (s mapShape[M, K, V]) detachEntries(c cloner, p *M) {
	if *p == nil {
		return
	}

	once(c, p, func() M { return make(M, len(*p)) }, func(fresh M) {
		plain := plainPart(s.of)

		for k, v := range *p {
			if !plain {
				detachPart(c, &v, s.of)
			}

			fresh[k] = v
		}
	})
}
