package adapters

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// In this file is the clone of a host object (ADR-011, §2.9.1): it shares
// nothing with the original that a path can reach. The parts are told apart by
// classifyType, the same classification that decides where a path can go.

// cloneNative returns an addressable clone of a host value.
func cloneNative(src reflect.Value) reflect.Value {
	dst := reflect.New(src.Type()).Elem()
	dst.Set(src)

	c := cloner{seen: map[visit]reflect.Value{}}

	// A struct that points back to its root meets the clone of the root.
	if src.CanAddr() {
		root := src.Addr()
		c.seen[visit{typ: root.Type(), ptr: root.Pointer()}] = dst.Addr()
	}

	c.detach(dst)

	return dst
}

// cloneHeld replaces the data.Value that el is or holds, if any, by its clone.
func cloneHeld(el reflect.Value) {
	v, ok := el.Interface().(data.Value)
	if !ok || data.IsNil(v) {
		return
	}

	if cv := reflect.ValueOf(v.Clone()); cv.IsValid() &&
		cv.Type().AssignableTo(el.Type()) {
		el.Set(cv)
	}
}

// holdsValues reports whether an element of type t may be or hold a data.Value.
func holdsValues(fi fieldInfo, t reflect.Type) bool {
	return fi.kind == kindPassthrough || t.Kind() == reflect.Interface
}

// visit identifies a pointer, a slice or a map that has been cloned. The type is
// a part of it, since a struct and its first field have one address, and so is
// the length, since two slices may start at one element.
type visit struct {
	typ reflect.Type
	ptr uintptr
	len int
}

// cloner remembers what it has cloned, so a ring stays a ring and an object that
// is shared inside the original stays shared inside the clone.
type cloner struct {
	seen map[visit]reflect.Value
}

// detach replaces everything that dst, an addressable shallow copy, still shares
// with the original.
func (c cloner) detach(dst reflect.Value) {
	fi := classifyType(dst.Type())

	switch fi.kind {
	case kindPassthrough:
		cloneHeld(dst)

	case kindCustom:
		if fresh, ok := registeredClone(dst.Addr()); ok {
			dst.Set(fresh)
		}

	case kindRecord:
		if !fi.isPtr {
			c.detachFields(dst)

			return
		}

		if _, ok := customFor(dst.Type().Elem()); ok {
			c.detachRegistered(dst)

			return
		}

		if isHandle(dst.Type().Elem()) {
			return
		}

		c.once(dst, 0, func() reflect.Value {
			return reflect.New(dst.Type().Elem())
		}, func(fresh reflect.Value) {
			fresh.Elem().Set(dst.Elem())
			c.detach(fresh.Elem())
		})

	case kindCollection:
		c.once(dst, dst.Len(), func() reflect.Value {
			return reflect.MakeSlice(dst.Type(), dst.Len(), dst.Len())
		}, func(fresh reflect.Value) {
			reflect.Copy(fresh, dst)

			if plainElem(dst.Type()) {
				return
			}

			for i := range fresh.Len() {
				c.detachElem(fresh.Index(i))
			}
		})

	case kindMap:
		c.once(dst, 0, func() reflect.Value {
			return reflect.MakeMapWithSize(dst.Type(), dst.Len())
		}, func(fresh reflect.Value) {
			plain := plainElem(dst.Type())

			iter := dst.MapRange()
			for iter.Next() {
				if plain {
					fresh.SetMapIndex(iter.Key(), iter.Value())

					continue
				}

				// a map value isn't addressable: detach a boxed copy of it
				box := reflect.New(dst.Type().Elem()).Elem()
				box.Set(iter.Value())
				c.detachElem(box)

				fresh.SetMapIndex(iter.Key(), box)
			}
		})

	case kindLeaf:
		// opaque: no path goes inside, so it stays as Go assigns it
	}
}

// plainElem reports whether the elements of a list or a map of the type t have
// nothing to detach, so that the copy Go makes of them is a clone. All elements have
// one type, and one answer serves them. An element of type any may hold a data.Value
// (detachElem).
func plainElem(t reflect.Type) bool {
	return t.Elem().Kind() != reflect.Interface && isPlain(t.Elem())
}

// isPlain reports whether detach does nothing for a value of type t.
func isPlain(t reflect.Type) bool {
	fi := classifyType(t)

	if fi.kind != kindRecord || fi.isPtr {
		return fi.kind == kindLeaf
	}

	return !slices.ContainsFunc(navigable(t), func(f fieldInfo) bool {
		return !isPlain(t.Field(f.index).Type)
	})
}

// copyableTypes are the struct types without a navigable field that Go allows to copy:
// behind a pointer they are data, not a handle.
var copyableTypes = map[reflect.Type]bool{
	reflect.TypeFor[time.Time](): true,
}

// isHandle reports whether a pointer to a struct of type t is a handle, such as
// *sql.DB or *sync.Mutex: no path goes inside it, and its copy would be broken. A
// Register-ed type is none: its factory says how to read and to clone it.
func isHandle(t reflect.Type) bool {
	if _, ok := customFor(t); ok || copyableTypes[t] {
		return false
	}

	return len(navigable(t)) == 0
}

// detachElem detaches an element of a slice or a map. One of type any may hold a
// data.Value, which a path enters there, unlike in a field of type any.
func (c cloner) detachElem(dst reflect.Value) {
	if dst.Kind() == reflect.Interface {
		cloneHeld(dst)

		return
	}

	c.detach(dst)
}

// once replaces a non-nil reference in dst by a clone, made and filled at the
// first visit. The clone is remembered before it is filled: a ring that comes
// back to it finds it.
func (c cloner) once(
	dst reflect.Value, length int,
	create func() reflect.Value, fill func(fresh reflect.Value),
) {
	if dst.IsNil() {
		return
	}

	key := visit{typ: dst.Type(), ptr: dst.Pointer(), len: length}

	fresh, ok := c.seen[key]
	if !ok {
		fresh = create()
		c.seen[key] = fresh
		fill(fresh)
	}

	dst.Set(fresh)
}

// detachFields detaches the fields of a struct a path can enter.
func (c cloner) detachFields(dst reflect.Value) {
	for _, fi := range navigable(dst.Type()) {
		c.detach(dst.Field(fi.index))
	}
}

// navigable returns the fields of a struct type a path can enter. A type the
// builder refuses (two fields of one name) has none.
func navigable(t reflect.Type) []fieldInfo {
	ta, err := adapterFor(t)
	if err != nil {
		return nil
	}

	return ta.fields
}

// detachRegistered replaces dst, a pointer to a value of a Register-ed type, by one
// to its clone. If the factory can't clone the value, the pointer stays: a copy as
// Go makes it could be broken, like that of a mutex, or half shared.
func (c cloner) detachRegistered(dst reflect.Value) {
	c.once(dst, 0, func() reflect.Value {
		val, ok := registeredClone(dst)
		if !ok {
			return reflect.ValueOf(dst.Interface())
		}

		fresh := reflect.New(dst.Type().Elem())
		fresh.Elem().Set(val)

		return fresh
	}, func(reflect.Value) {})
}

// registeredClone clones *ptr, whose type has a Register-ed factory, through the
// view the factory builds. It reports false if there is no view, or if neither the
// clone of the view nor its Get fits the Go type.
func registeredClone(ptr reflect.Value) (reflect.Value, bool) {
	t := ptr.Type().Elem()

	ta, ok := customFor(t)
	if !ok {
		return reflect.Value{}, false
	}

	view, err := ta.view(ptr)
	if err != nil {
		return reflect.Value{}, false
	}

	fresh, err := coerce(context.Background(), "Clone", t, view.Clone())

	return fresh, err == nil
}
