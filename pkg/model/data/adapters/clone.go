package adapters

import (
	"context"
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// In this file is the clone of a host object (ADR-011, §2.9.1): it shares
// nothing with the original that a path can reach. The parts are told apart by
// their typeInfo, which also decides where a path can go. A view is cloned by the
// adapter it was built with, its parts by the adapters they have now.

// ownView is a view of this package. Every view into one host object has its lock, so
// one that is stored in the object itself can't be cloned by Clone while the object is.
type ownView interface {
	data.Value

	// rootLock returns the lock that the view shares with its root.
	rootLock() *sync.Mutex
	// cloneUnder clones the view, whose lock is held, as a part of the clone c.
	cloneUnder(c cloner) data.Value
}

// frozenView is a view that refuses to write (freeze).
type frozenView interface{ thawed() data.Value }

// cloner makes one clone of a host object. It remembers what it has cloned, so a ring
// stays a ring and an object that is shared inside the original stays shared inside the
// clone.
type cloner struct {
	seen map[visit]reflect.Value
	// from is the lock of the original, which is held, and to is that of the clone.
	from, to *sync.Mutex
}

// newCloner returns the cloner for an object with the lock from.
func newCloner(from *sync.Mutex) cloner {
	return cloner{seen: map[visit]reflect.Value{}, from: from, to: &sync.Mutex{}}
}

// rootOf returns the pointer that the clone of *ptr has, and whether it is new: an
// addressable shallow copy to detach. A pointer that leads back to the root meets it,
// also if the root is a data.Value, whose own Clone may be built on this very one.
func (c cloner) rootOf(ptr reflect.Value) (reflect.Value, bool) {
	key := visitOf(ptr, false)
	if fresh, ok := c.known(key, ptr.Type()); ok {
		return fresh, false
	}

	fresh := reflect.New(ptr.Type().Elem())
	fresh.Elem().Set(ptr.Elem())

	c.seen[key] = fresh
	c.seen[visitOf(ptr, true)] = fresh

	return fresh, true
}

// value returns the clone of a data.Value.
func (c cloner) value(v data.Value) data.Value {
	if f, ok := v.(frozenView); ok {
		return freeze(c.value(f.thawed()))
	}

	own, ok := v.(ownView)
	if !ok || own.rootLock() != c.from {
		return v.Clone()
	}

	return own.cloneUnder(c)
}

// remember notes fresh as the clone of the view old. It is called before the clone is
// filled, since a view may be stored in the very object that it shows.
func (c cloner) remember(old, fresh ownView) {
	c.seen[visitOf(reflect.ValueOf(old), true)] = reflect.ValueOf(fresh)
}

// held replaces the data.Value that el is or holds, if any, by its clone. It
// reports false if there is none, or if its clone doesn't fit el.
func (c cloner) held(el reflect.Value) bool {
	v, ok := el.Interface().(data.Value)
	if !ok || data.IsNil(v) {
		return false
	}

	fresh, ok := assigned(el.Type(), c.value(v))
	if ok {
		el.Set(reflect.ValueOf(fresh))
	}

	return ok
}

// holdsValues reports whether a value of the type may be or hold a data.Value,
// whatever adapter the type has.
func (ti *typeInfo) holdsValues() bool {
	return ti.own == kindValue || ti.goType.Kind() == reflect.Interface
}

// visit identifies a pointer, a slice or a map that has been cloned: part by part, or as
// a whole by its own Clone or a factory. The two ways may give different clones, so they
// don't meet. For the first the type of what it holds is a part of the identity, since a
// struct and its first field have one address, but not that of the reference itself:
// type P *T leads to the same object as *T. For the second it is the type itself, which
// decides how it is cloned, together with the factory if there is one: a field of an
// interface type may have it, while another field that holds the same value has none. The
// length tells two slices that start at one element.
type visit struct {
	typ reflect.Type
	// by is the type whose factory makes the clone.
	by    reflect.Type
	ptr   uintptr
	len   int
	kind  reflect.Kind
	whole bool
}

// visitOf returns the identity of a non-nil reference.
func visitOf(ref reflect.Value, whole bool) visit {
	v := visit{typ: ref.Type(), ptr: ref.Pointer(), kind: ref.Kind(), whole: whole}
	if !whole {
		v.typ = v.typ.Elem()
	}

	if v.kind == reflect.Slice {
		v.len = ref.Len()
	}

	return v
}

// known returns the clone of what key identifies as a value of the type target. It
// reports false if there is none yet, or if it doesn't fit: the Clone of a data.Value
// may return another type.
func (c cloner) known(key visit, target reflect.Type) (reflect.Value, bool) {
	fresh, ok := c.seen[key]
	if !ok || key.whole && !fresh.Type().AssignableTo(target) {
		return reflect.Value{}, false
	}

	return fresh.Convert(target), true
}

// detach replaces everything that dst, an addressable shallow copy, still shares
// with the original.
func (c cloner) detach(dst reflect.Value, ti *typeInfo) {
	switch ti.kind() {
	case kindValue:
		c.detachHeld(dst)

	case kindCustom:
		c.detachWhole(dst, ti.goType, func(el reflect.Value) bool {
			fresh, ok := ti.customClone(el.Addr())
			if ok {
				el.Set(reflect.ValueOf(fresh))
			}

			return ok
		})

	case kindRecord:
		// a type that can't be adapted has no field a path could enter
		if sa, err := ti.adapter(); err == nil {
			sa.detach(c, dst)
		}

	case kindPointer:
		c.detachPointer(dst, ti.elem())

	case kindList:
		c.detachList(dst, ti)

	case kindMap:
		c.detachMap(dst, ti)

	case kindLeaf:
		// opaque: no path goes inside, so it stays as Go assigns it
	}
}

// detachHeld replaces the data.Value that dst is or holds, if any, by its clone.
func (c cloner) detachHeld(dst reflect.Value) {
	if _, ok := dst.Interface().(data.Value); ok {
		c.detachWhole(dst, nil, c.held)
	}
}

// detachWhole replaces a value that clone makes a clone of as a whole; clone reports
// whether it could. If dst is or holds a pointer, the clone is remembered like that of
// any other pointer. If a factory makes the clone, by is its type.
func (c cloner) detachWhole(
	dst reflect.Value, by reflect.Type, clone func(el reflect.Value) bool,
) {
	ref := dst
	if ref.Kind() == reflect.Interface {
		ref = ref.Elem()
	}

	switch ref.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map:
	default:
		clone(dst)

		return
	}

	if ref.IsNil() {
		clone(dst)

		return
	}

	key := visitOf(ref, true)
	key.by = by

	if fresh, ok := c.known(key, dst.Type()); ok {
		dst.Set(fresh)

		return
	}

	if clone(dst) {
		c.seen[key] = reflect.ValueOf(dst.Interface())
	}
}

// detachPointer detaches a pointer to a struct of the type target. If a factory of
// the target can't clone the value, the pointer stays: a copy as Go makes it could
// be broken, like that of a mutex, or half shared.
func (c cloner) detachPointer(dst reflect.Value, target *typeInfo) {
	if target.handle() {
		return
	}

	custom := target.kind() == kindCustom

	c.once(dst, func() reflect.Value {
		if !custom {
			fresh := reflect.New(target.goType)
			fresh.Elem().Set(dst.Elem())

			return fresh.Convert(dst.Type())
		}

		val, ok := target.customClone(dst.Elem().Addr())
		if !ok {
			return reflect.ValueOf(dst.Interface())
		}

		fresh := reflect.New(target.goType)
		fresh.Elem().Set(reflect.ValueOf(val))

		return fresh.Convert(dst.Type())
	}, func(fresh reflect.Value) {
		if !custom {
			c.detach(fresh.Elem(), target)
		}
	})
}

// detachList detaches a slice of the type ti.
func (c cloner) detachList(dst reflect.Value, ti *typeInfo) {
	c.once(dst, func() reflect.Value {
		return reflect.MakeSlice(dst.Type(), dst.Len(), dst.Len())
	}, func(fresh reflect.Value) {
		reflect.Copy(fresh, dst)

		if ti.plainElems() {
			return
		}

		for i := range fresh.Len() {
			c.detachElem(fresh.Index(i), ti.elem())
		}
	})
}

// detachMap detaches a map of the type ti.
func (c cloner) detachMap(dst reflect.Value, ti *typeInfo) {
	c.once(dst, func() reflect.Value {
		return reflect.MakeMapWithSize(dst.Type(), dst.Len())
	}, func(fresh reflect.Value) {
		plain := ti.plainElems()

		iter := dst.MapRange()
		for iter.Next() {
			if plain {
				fresh.SetMapIndex(iter.Key(), iter.Value())

				continue
			}

			// a map value isn't addressable: detach a boxed copy of it
			box := shallowCopy(iter.Value())
			c.detachElem(box, ti.elem())

			fresh.SetMapIndex(iter.Key(), box)
		}
	})
}

// detachElem detaches an element of a slice or a map. One of type any may hold a
// data.Value, which a path enters there, unlike in a field of type any.
func (c cloner) detachElem(dst reflect.Value, ti *typeInfo) {
	if dst.Kind() == reflect.Interface && ti.kind() != kindCustom {
		c.detachHeld(dst)

		return
	}

	c.detach(dst, ti)
}

// once replaces a non-nil reference in dst by a clone, made and filled at the
// first visit. The clone is remembered before it is filled: a ring that comes
// back to it finds it.
func (c cloner) once(
	dst reflect.Value,
	create func() reflect.Value, fill func(fresh reflect.Value),
) {
	if dst.IsNil() {
		return
	}

	key := visitOf(dst, false)

	fresh, ok := c.known(key, dst.Type())
	if !ok {
		fresh = create()
		c.seen[key] = fresh
		fill(fresh)
	}

	dst.Set(fresh)
}

// once does the same as the method for a non-nil reference of the type R. Both share
// the memory, so an object that a described and an undescribed part lead to is cloned
// once.
func once[R any](
	c cloner, p *R, create func() R, fill func(fresh R),
) {
	key := visitOf(reflect.ValueOf(p).Elem(), false)

	if seen, ok := c.known(key, reflect.TypeFor[R]()); ok {
		*p = given[R](seen.Interface())

		return
	}

	fresh := create()
	c.seen[key] = reflect.ValueOf(fresh)
	fill(fresh)
	*p = fresh
}

// customClone clones *ptr, whose type has a factory, through the view the factory
// builds. It reports false if there is no view, or if neither the clone of the view
// nor its Get fits the Go type.
func (ti *typeInfo) customClone(ptr reflect.Value) (any, bool) {
	view, err := ti.customView(ptr)
	if err != nil {
		return nil, false
	}

	fresh, err := coerce(context.Background(), "Clone", ti.goType, view.Clone())

	return fresh, err == nil
}
