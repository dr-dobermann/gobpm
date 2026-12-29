package adapters

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// In this file are the places of a described type: they reach the Go value through a
// pointer of its real type.

// given returns v, which resolve has made for a place of type V. Another type can
// only come from a defect of the package: every resolve checks its type.
func given[V any](v any) V {
	x, ok := v.(V)
	if !ok {
		errs.Panic(errs.New(
			errs.M("adapters: a place of %s got %s",
				reflect.TypeFor[V](), typeName(v)),
			errs.C(errorClass, errs.TypeCastingError)))
	}

	return x
}

// typedRoot is cloner.rootOf for a pointer of a type that is known.
func typedRoot[V any](c cloner, p *V) (*V, bool) {
	fresh, isNew := c.rootOf(reflect.ValueOf(p))

	return given[*V](fresh.Interface()), isNew
}

// resolveTo makes a V of an incoming value, as coerce does.
func resolveTo[V any](
	ctx context.Context, op string, ti *typeInfo, v any,
) (any, error) {
	_, fits := v.(V)
	if _, isValue := v.(data.Value); fits && !isValue {
		return v, nil
	}

	return coerce(ctx, op, ti.goType, v)
}

// typedPart is a Go value of the type V and its shape.
type typedPart[V any] struct {
	shape Shape[V]
	p     *V
}

func (t typedPart[V]) kind() kind       { return t.shape.info().kind() }
func (t typedPart[V]) load() any        { return *t.p }
func (t typedPart[V]) isNil() bool      { return reflect.ValueOf(t.p).Elem().IsNil() }
func (t typedPart[V]) typeName() string { return t.shape.info().name }
func (t typedPart[V]) store(v any)      { *t.p = given[V](v) }

func (t typedPart[V]) view(mu *sync.Mutex) (data.Value, error) {
	return t.shape.view(t.p, mu, false)
}

func (t typedPart[V]) resolve(ctx context.Context, op string, v any) (any, error) {
	return resolveTo[V](ctx, op, t.shape.info(), v)
}

func (t typedPart[V]) copied() typedPart[V] {
	fresh := *t.p

	return typedPart[V]{p: &fresh, shape: t.shape}
}

// ******************** struct ********************

// table is the description of the struct type T: its fields in the order of their
// places in T.
type table[T any] struct {
	names
	of      *typeInfo
	members []member[T]
}

// member is a field of T with the type of the field hidden.
type member[T any] interface {
	info() *typeInfo
	view(p *T, mu *sync.Mutex) (data.Value, error)
	resolve(ctx context.Context, op string, v any) (any, error)
	store(p *T, v any) error
	detach(c cloner, p *T)
	plain() bool

	fieldName() string
	// check refuses a wrong member; where names it.
	check(where string) error
	// address calls the function of the member and returns what it gave: a *V.
	address(p *T) any
}

// tableOf returns the table of T, if it has one.
func tableOf[T any](ti *typeInfo) (*table[T], bool) {
	sa := ti.table.Load()
	if sa == nil {
		return nil, false
	}

	t, ok := (*sa).(*table[T])

	return t, ok
}

func (t *table[T]) size() int { return len(t.members) }

func (t *table[T]) plain() bool {
	return !slices.ContainsFunc(t.members,
		func(m member[T]) bool { return !m.plain() })
}

func (t *table[T]) detachFields(c cloner, p *T) {
	for _, m := range t.members {
		m.detach(c, p)
	}
}

func (t *table[T]) record(p *T, mu *sync.Mutex, handle bool) data.Value {
	return &structRecord[tableStruct[T]]{
		at: tableStruct[T]{p: p, table: t}, mu: mu, handle: handle}
}

// view and detach serve the parts that are reached by reflection.
func (t *table[T]) view(
	el reflect.Value, mu *sync.Mutex, handle bool,
) data.Value {
	return t.record(given[*T](el.Addr().Interface()), mu, handle)
}

func (t *table[T]) detach(c cloner, el reflect.Value) {
	t.detachFields(c, given[*T](el.Addr().Interface()))
}

// tableStruct is a struct and its table.
type tableStruct[T any] struct {
	p     *T
	table *table[T]
}

func (s tableStruct[T]) info() *typeInfo           { return s.table.of }
func (s tableStruct[T]) names() *names             { return &s.table.names }
func (s tableStruct[T]) load() any                 { return *s.p }
func (s tableStruct[T]) store(v any)               { *s.p = given[T](v) }
func (s tableStruct[T]) fieldInfo(i int) *typeInfo { return s.table.members[i].info() }

func (s tableStruct[T]) clone(c cloner) tableStruct[T] {
	fresh, isNew := typedRoot(c, s.p)
	if isNew {
		s.table.detachFields(c, fresh)
	}

	return tableStruct[T]{p: fresh, table: s.table}
}

func (s tableStruct[T]) field(i int, mu *sync.Mutex) (data.Value, error) {
	return s.table.members[i].view(s.p, mu)
}

func (s tableStruct[T]) resolveField(
	ctx context.Context, op string, i int, v any,
) (any, error) {
	return s.table.members[i].resolve(ctx, op, v)
}

func (s tableStruct[T]) storeField(i int, v any) error {
	return s.table.members[i].store(s.p, v)
}

// fieldMember is a field of T that has the type V.
type fieldMember[T, V any] struct {
	shape Shape[V]
	at    func(*T) *V
	name  string
}

func (m fieldMember[T, V]) fieldName() string { return m.name }
func (m fieldMember[T, V]) info() *typeInfo   { return m.shape.info() }
func (m fieldMember[T, V]) plain() bool       { return m.shape.plain() }
func (m fieldMember[T, V]) address(p *T) any  { return m.at(p) }

func (m fieldMember[T, V]) view(p *T, mu *sync.Mutex) (data.Value, error) {
	v := m.at(p)
	if v == nil {
		return nil, m.nowhere("Field")
	}

	return fieldView(typedPart[V]{p: v, shape: m.shape}, m.name, mu)
}

func (m fieldMember[T, V]) resolve(
	ctx context.Context, op string, v any,
) (any, error) {
	return resolveTo[V](ctx, op, m.shape.info(), v)
}

func (m fieldMember[T, V]) store(p *T, v any) error {
	at := m.at(p)
	if at == nil {
		return m.nowhere("SetField")
	}

	*at = given[V](v)

	return nil
}

func (m fieldMember[T, V]) detach(c cloner, p *T) {
	if v := m.at(p); v != nil {
		m.shape.detach(c, v)
	}
}

// nowhere is the error for a function that returned nil, though it returned the
// address of a field when the table was registered.
func (m fieldMember[T, V]) nowhere(op string) error {
	return absent("%s: the function of %q in the table of %s returned nil",
		op, m.name, reflect.TypeFor[T]())
}

// ******************** list ********************

// typedList is a slice and its shape.
type typedList[S ~[]E, E any] struct {
	p     *S
	shape listShape[S, E]
}

func (l typedList[S, E]) typeName() string { return l.shape.ti.name }
func (l typedList[S, E]) size() int        { return len(*l.p) }
func (l typedList[S, E]) clear()           { *l.p = make(S, 0) }
func (l typedList[S, E]) store(v any)      { *l.p = S(given[[]E](v)) }

func (l typedList[S, E]) snapshot(mu *sync.Mutex) any { return l.unnamedCopy(*l.p, mu) }

// unnamedCopy copies src into an unnamed slice. An element that is a data.Value is
// cloned. The lock mu is held, if any.
func (l typedList[S, E]) unnamedCopy(src []E, mu *sync.Mutex) []E {
	out := make([]E, len(src))
	copy(out, src)

	if l.shape.of.info().holdsValues() {
		c := newCloner(mu)
		for i := range out {
			c.held(reflect.ValueOf(&out[i]).Elem())
		}
	}

	return out
}

func (l typedList[S, E]) resolve(v any) (any, error) {
	if list, ok := v.([]E); ok {
		return l.unnamedCopy(list, nil), nil
	}

	src, err := listOf(l.shape.of.info().goType, v)
	if err != nil {
		return nil, err
	}

	list := make([]E, src.Len())
	reflect.Copy(reflect.ValueOf(list), src)

	return l.unnamedCopy(list, nil), nil
}

func (l typedList[S, E]) clone(c cloner) typedList[S, E] {
	fresh, isNew := typedRoot(c, l.p)
	if isNew {
		l.shape.detachElems(c, fresh)
	}

	return typedList[S, E]{p: fresh, shape: l.shape}
}

func (l typedList[S, E]) loadElem(i int) any { return (*l.p)[i] }

func (l typedList[S, E]) elem(i int, mu *sync.Mutex) (any, error) {
	return elemView(typedPart[E]{p: &(*l.p)[i], shape: l.shape.of}, i, mu)
}

func (l typedList[S, E]) resolveElem(
	ctx context.Context, op string, v any,
) (any, error) {
	return resolveTo[E](ctx, op, l.shape.of.info(), v)
}

func (l typedList[S, E]) storeElem(i int, v any) { (*l.p)[i] = given[E](v) }
func (l typedList[S, E]) insert(i int, v any)    { *l.p = slices.Insert(*l.p, i, given[E](v)) }
func (l typedList[S, E]) remove(i int)           { *l.p = append((*l.p)[:i], (*l.p)[i+1:]...) }

// ******************** map ********************

// typedMap is a map and its shape.
type typedMap[M ~map[K]V, K ~string, V any] struct {
	p     *M
	shape mapShape[M, K, V]
}

func (m typedMap[M, K, V]) typeName() string { return m.shape.ti.name }
func (m typedMap[M, K, V]) store(v any)      { *m.p = given[M](v) }

func (m typedMap[M, K, V]) snapshot(mu *sync.Mutex) any { return m.copyOf(*m.p, mu) }

// copyOf copies src. An entry that is a data.Value is cloned. The lock mu is held, if
// any.
func (m typedMap[M, K, V]) copyOf(src M, mu *sync.Mutex) M {
	out := make(M, len(src))
	maps.Copy(out, src)

	if m.shape.of.info().holdsValues() {
		c := newCloner(mu)
		for k, v := range out {
			c.held(reflect.ValueOf(&v).Elem())
			out[k] = v
		}
	}

	return out
}

func (m typedMap[M, K, V]) resolve(
	ctx context.Context, op string, v any,
) (any, error) {
	src, err := resolveTo[M](ctx, op, m.shape.ti, v)
	if err != nil {
		return nil, err
	}

	return m.copyOf(given[M](src), nil), nil
}

func (m typedMap[M, K, V]) clone(c cloner) typedMap[M, K, V] {
	fresh, isNew := typedRoot(c, m.p)
	if isNew {
		m.shape.detachEntries(c, fresh)
	}

	return typedMap[M, K, V]{p: fresh, shape: m.shape}
}

func (m typedMap[M, K, V]) keys() []string {
	out := make([]string, 0, len(*m.p))
	for k := range *m.p {
		out = append(out, string(k))
	}

	return out
}

func (m typedMap[M, K, V]) has(key string) bool {
	_, ok := (*m.p)[K(key)]

	return ok
}

func (m typedMap[M, K, V]) entry(key string, mu *sync.Mutex) (any, bool, error) {
	v, ok := (*m.p)[K(key)]
	if !ok {
		return nil, false, nil
	}

	view, err := entryView(typedPart[V]{p: &v, shape: m.shape.of}, mu)

	return view, true, err
}

func (m typedMap[M, K, V]) resolveEntry(
	ctx context.Context, op string, v any,
) (any, error) {
	return resolveTo[V](ctx, op, m.shape.of.info(), v)
}

func (m typedMap[M, K, V]) storeEntry(key string, v any) {
	if *m.p == nil {
		*m.p = make(M)
	}

	(*m.p)[K(key)] = given[V](v)
}

func (m typedMap[M, K, V]) remove(key string) { delete(*m.p, K(key)) }
