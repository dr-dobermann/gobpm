package adapters

import (
	"context"
	"reflect"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// In this file is the clone of a host object (ADR-011 v.11 §2.9.1): it shares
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
		c.detachCustom(dst)

	case kindRecord:
		if !fi.isPtr {
			c.detachFields(dst)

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

			for i := range fresh.Len() {
				c.detachElem(fresh.Index(i))
			}
		})

	case kindMap:
		c.once(dst, 0, func() reflect.Value {
			return reflect.MakeMapWithSize(dst.Type(), dst.Len())
		}, func(fresh reflect.Value) {
			iter := dst.MapRange()
			for iter.Next() {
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

// plainTypes are the struct types without a navigable field that Go allows to copy:
// behind a pointer they are data, not a handle.
var plainTypes = map[reflect.Type]bool{
	reflect.TypeFor[time.Time](): true,
}

// isHandle reports whether a pointer to a struct of type t is a handle, such as
// *sql.DB or *sync.Mutex: no path goes inside it, and its copy would be broken. A
// Register-ed type is none: its factory says how to read and to clone it.
func isHandle(t reflect.Type) bool {
	if _, ok := customFor(t); ok || plainTypes[t] {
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

// detachCustom clones a value whose type has a Register-ed factory through the
// view the factory builds. If neither the clone of the view nor its Get fits the
// Go type, the value stays as Go assigns it.
func (c cloner) detachCustom(dst reflect.Value) {
	ta, ok := customFor(dst.Type())
	if !ok {
		return
	}

	view := ta.custom(dst.Addr())
	if data.IsNil(view) {
		return
	}

	if fresh, err := coerce(
		context.Background(), "Clone", dst.Type(), view.Clone()); err == nil {
		dst.Set(fresh)
	}
}
