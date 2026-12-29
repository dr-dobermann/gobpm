package adapters

import (
	"context"
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// In this file are the places of a type without a table: they reach the Go value
// through reflect.

// reflPart is an addressable Go value and its type.
type reflPart struct {
	of *typeInfo
	v  reflect.Value
}

func (p reflPart) kind() kind       { return p.of.kind() }
func (p reflPart) load() any        { return p.v.Interface() }
func (p reflPart) isNil() bool      { return p.v.IsNil() }
func (p reflPart) typeName() string { return p.of.name }
func (p reflPart) store(v any)      { p.v.Set(reflect.ValueOf(v)) }

func (p reflPart) resolve(ctx context.Context, op string, v any) (any, error) {
	return coerce(ctx, op, p.of.goType, v)
}

func (p reflPart) copied() reflPart {
	return reflPart{of: p.of, v: shallowCopy(p.v)}
}

func (p reflPart) view(mu *sync.Mutex) (data.Value, error) {
	switch p.kind() {
	case kindCustom:
		return p.of.customView(p.v.Addr())

	case kindRecord:
		return p.of.recordView(p.v, mu, false)

	case kindPointer:
		return p.of.elem().behindPointer(p.v.Elem(), mu)

	case kindValue:
		return p.of.behindPointer(p.v, mu)

	case kindList:
		return &sliceCollection[reflList]{at: reflList{p}, mu: mu}, nil

	case kindMap:
		return &mapValue[reflMap]{at: reflMap{p}, mu: mu}, nil
	}

	return &fieldLeaf[reflPart]{at: p, mu: mu}, nil
}

// shallowCopy returns an addressable copy of src as Go assigns it.
func shallowCopy(src reflect.Value) reflect.Value {
	dst := reflect.New(src.Type()).Elem()
	dst.Set(src)

	return dst
}

// ******************** struct ********************

// reflStruct is an addressable struct and its fields.
type reflStruct struct {
	fields *structFields
	v      reflect.Value
}

func (s reflStruct) info() *typeInfo           { return s.fields.of }
func (s reflStruct) names() *names             { return &s.fields.names }
func (s reflStruct) load() any                 { return s.v.Interface() }
func (s reflStruct) store(v any)               { s.v.Set(reflect.ValueOf(v)) }
func (s reflStruct) fieldInfo(i int) *typeInfo { return s.fields.fields[i].info }

func (s reflStruct) clone(c cloner) reflStruct {
	fresh, isNew := c.rootOf(s.v.Addr())
	if isNew {
		s.fields.detach(c, fresh.Elem())
	}

	return reflStruct{v: fresh.Elem(), fields: s.fields}
}

// part returns the field at the place i of the names.
func (s reflStruct) part(i int) reflPart {
	f := s.fields.fields[i]

	return reflPart{v: s.v.Field(f.index), of: f.info}
}

func (s reflStruct) field(i int, mu *sync.Mutex) (data.Value, error) {
	return fieldView(s.part(i), s.fields.list[i], mu)
}

func (s reflStruct) resolveField(
	ctx context.Context, op string, i int, v any,
) (any, error) {
	return coerce(ctx, op, s.fieldInfo(i).goType, v)
}

func (s reflStruct) storeField(i int, v any) error {
	s.part(i).store(v)

	return nil
}

// ******************** list ********************

// reflList is an addressable slice.
type reflList struct{ reflPart }

func (l reflList) size() int { return l.v.Len() }

func (l reflList) snapshot(mu *sync.Mutex) any { return l.unnamedCopy(l.v, mu) }

// unnamedCopy copies src, a slice with the element type of the list, into an unnamed
// one: a values.Array of the same element type accepts it. The lock mu is held, if any.
func (l reflList) unnamedCopy(src reflect.Value, mu *sync.Mutex) any {
	elem := l.of.elem()
	out := reflect.MakeSlice(reflect.SliceOf(elem.goType), src.Len(), src.Len())
	reflect.Copy(out, src)

	if elem.holdsValues() {
		c := newCloner(mu)
		for i := range out.Len() {
			c.held(out.Index(i))
		}
	}

	return out.Interface()
}

func (l reflList) resolve(v any) (any, error) {
	list, err := listOf(l.of.elem().goType, v)
	if err != nil {
		return nil, err
	}

	return l.unnamedCopy(list, nil), nil
}

func (l reflList) clone(c cloner) reflList {
	fresh, isNew := c.rootOf(l.v.Addr())
	if isNew {
		c.detachList(fresh.Elem(), l.of)
	}

	return reflList{reflPart{v: fresh.Elem(), of: l.of}}
}

func (l reflList) clear() { l.v.Set(reflect.MakeSlice(l.v.Type(), 0, 0)) }

func (l reflList) loadElem(i int) any { return l.v.Index(i).Interface() }

func (l reflList) elem(i int, mu *sync.Mutex) (any, error) {
	return elemView(reflPart{v: l.v.Index(i), of: l.of.elem()}, i, mu)
}

func (l reflList) resolveElem(
	ctx context.Context, op string, v any,
) (any, error) {
	return coerce(ctx, op, l.of.elem().goType, v)
}

func (l reflList) storeElem(i int, v any) { l.v.Index(i).Set(reflect.ValueOf(v)) }

func (l reflList) insert(i int, v any) {
	rv := reflect.ValueOf(v)

	grown := reflect.Append(l.v, rv) // grow by one, then shift the tail
	reflect.Copy(grown.Slice(i+1, grown.Len()), grown.Slice(i, grown.Len()))
	grown.Index(i).Set(rv)
	l.v.Set(grown)
}

func (l reflList) remove(i int) {
	l.v.Set(reflect.AppendSlice(l.v.Slice(0, i), l.v.Slice(i+1, l.v.Len())))
}

// ******************** map ********************

// reflMap is an addressable map with a key of a string type.
type reflMap struct{ reflPart }

// key converts a string to the key type of the map, which may be a named one.
func (m reflMap) key(key string) reflect.Value {
	return reflect.ValueOf(key).Convert(m.v.Type().Key())
}

func (m reflMap) snapshot(mu *sync.Mutex) any { return m.copyOf(m.v, mu) }

// copyOf copies src, a map of the type of this one. The lock mu is held, if any.
func (m reflMap) copyOf(src reflect.Value, mu *sync.Mutex) any {
	var c cloner

	values := m.of.elem().holdsValues()
	if values {
		c = newCloner(mu)
	}

	out := reflect.MakeMapWithSize(src.Type(), src.Len())

	iter := src.MapRange()
	for iter.Next() {
		el := iter.Value()

		if values {
			// a map value isn't addressable: clone a boxed copy of it
			el = shallowCopy(el)
			c.held(el)
		}

		out.SetMapIndex(iter.Key(), el)
	}

	return out.Interface()
}

func (m reflMap) resolve(ctx context.Context, op string, v any) (any, error) {
	src, err := coerce(ctx, op, m.of.goType, v)
	if err != nil {
		return nil, err
	}

	return m.copyOf(reflect.ValueOf(src), nil), nil
}

func (m reflMap) clone(c cloner) reflMap {
	fresh, isNew := c.rootOf(m.v.Addr())
	if isNew {
		c.detachMap(fresh.Elem(), m.of)
	}

	return reflMap{reflPart{v: fresh.Elem(), of: m.of}}
}

func (m reflMap) keys() []string {
	out := make([]string, 0, m.v.Len())

	iter := m.v.MapRange()
	for iter.Next() {
		out = append(out, iter.Key().String())
	}

	return out
}

func (m reflMap) has(key string) bool { return m.v.MapIndex(m.key(key)).IsValid() }

func (m reflMap) entry(key string, mu *sync.Mutex) (any, bool, error) {
	el := m.v.MapIndex(m.key(key))
	if !el.IsValid() {
		return nil, false, nil
	}

	v, err := entryView(reflPart{v: shallowCopy(el), of: m.of.elem()}, mu)

	return v, true, err
}

func (m reflMap) resolveEntry(
	ctx context.Context, op string, v any,
) (any, error) {
	return coerce(ctx, op, m.of.elem().goType, v)
}

func (m reflMap) storeEntry(key string, v any) {
	if m.v.IsNil() {
		m.v.Set(reflect.MakeMap(m.v.Type()))
	}

	m.v.SetMapIndex(m.key(key), reflect.ValueOf(v))
}

func (m reflMap) remove(key string) { m.v.SetMapIndex(m.key(key), reflect.Value{}) }
