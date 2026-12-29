package adapters

import (
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// valueIface is data.Value as a reflect type.
var valueIface = reflect.TypeFor[data.Value]()

// kind says how a Go value takes part in a process value.
type kind string

const (
	// kindCustom — a Register-ed factory builds the view.
	kindCustom kind = "custom"
	// kindValue — the type is a data.Value: it takes part as it is.
	kindValue kind = "value"
	// kindRecord — a struct.
	kindRecord kind = "record"
	// kindPointer — a pointer to a struct: the struct behind it takes part.
	kindPointer kind = "pointer"
	// kindList — a slice.
	kindList kind = "list"
	// kindMap — a map with a key of a string type. Any other key leaves the map a
	// scalar: a key isn't made a string (ADR-011, §2.8).
	kindMap kind = "map"
	// kindLeaf — anything else: a scalar that no path can enter.
	kindLeaf kind = "leaf"
)

// typeInfo is what the package knows of a Go type. There is one per type, made at
// the first use of the type and kept for good.
//
// The adapter of the type is chosen at every use and not once (ADR-011, §2.9.5), as
// a factory or a table may be registered at any time.
type typeInfo struct {
	goType  reflect.Type
	factory atomic.Pointer[factory]
	// table is what Describe has registered for a struct type.
	table atomic.Pointer[structAdapter]
	// elem is the info of what a pointer, a list or a map leads to.
	elem func() *typeInfo
	// walk returns the fields of a struct type, found by reflection once.
	walk func() (*structFields, error)
	name string
	own  kind // without a factory
}

// registry holds the typeInfo of every type met so far.
var registry = struct {
	types map[reflect.Type]*typeInfo
	mu    sync.RWMutex
}{types: map[reflect.Type]*typeInfo{}}

// infoOf returns the only typeInfo of t.
func infoOf(t reflect.Type) *typeInfo {
	registry.mu.RLock()
	ti, ok := registry.types[t]
	registry.mu.RUnlock()

	if ok {
		return ti
	}

	registry.mu.Lock()
	defer registry.mu.Unlock()

	if ti, ok = registry.types[t]; ok {
		return ti
	}

	ti = &typeInfo{goType: t, name: t.String(), own: ownKind(t)}
	ti.walk = sync.OnceValues(func() (*structFields, error) { return walk(ti) })
	ti.elem = sync.OnceValue(func() *typeInfo { return infoOf(t.Elem()) })
	registry.types[t] = ti

	return ti
}

// ownKind tells the kind of t without a factory.
func ownKind(t reflect.Type) kind {
	if t.Implements(valueIface) {
		return kindValue
	}

	switch t.Kind() {
	case reflect.Struct:
		return kindRecord

	case reflect.Pointer:
		if t.Elem().Kind() == reflect.Struct {
			return kindPointer
		}

	case reflect.Slice:
		return kindList

	case reflect.Map:
		if t.Key().Kind() == reflect.String {
			return kindMap
		}
	}

	return kindLeaf
}

// kind tells how a value of the type takes part now.
func (ti *typeInfo) kind() kind {
	if ti.factory.Load() != nil {
		return kindCustom
	}

	return ti.own
}

// structAdapter reaches the fields of a struct type. The struct el is addressable.
type structAdapter interface {
	// view builds the record over el.
	view(el reflect.Value, mu *sync.Mutex, handle bool) data.Value
	// detach detaches the fields of el, which is a shallow copy.
	detach(c cloner, el reflect.Value)
	// size is the number of the visible fields.
	size() int
	// plain reports whether detach does nothing for any struct of the type.
	plain() bool
}

// adapter returns the way to the fields of a struct type: its table, or reflection.
func (ti *typeInfo) adapter() (structAdapter, error) {
	if t := ti.table.Load(); t != nil {
		return *t, nil
	}

	fields, err := ti.walk()
	if err != nil {
		return nil, err
	}

	return fields, nil
}

// size returns the number of fields a path can enter. A type that can't be adapted,
// such as one with two fields of one name, has none.
func (ti *typeInfo) size() int {
	sa, err := ti.adapter()
	if err != nil {
		return 0
	}

	return sa.size()
}

// plain reports whether a value of the type has nothing to detach, so that the copy
// Go makes of it is a clone.
func (ti *typeInfo) plain() bool {
	if ti.kind() != kindRecord {
		return ti.kind() == kindLeaf
	}

	sa, err := ti.adapter()

	return err != nil || sa.plain()
}

// plainElems reports whether the elements of a list or a map have nothing to detach.
// All of them have one type, and one answer serves them. An element of type any may
// hold a data.Value.
func (ti *typeInfo) plainElems() bool {
	return ti.elem().goType.Kind() != reflect.Interface && ti.elem().plain()
}

// copyableTypes are the struct types without a visible field that Go allows to copy:
// behind a pointer they are data, not a handle.
var copyableTypes = map[reflect.Type]bool{
	reflect.TypeFor[time.Time](): true,
}

// handle reports whether a pointer to a struct of the type is a handle, such as
// *sql.DB or *sync.Mutex: no path goes inside it, and its copy would be broken. A
// type with a factory is none, nor is a data.Value: both say how to read and to clone
// them.
func (ti *typeInfo) handle() bool {
	return ti.kind() == kindRecord && !copyableTypes[ti.goType] && ti.size() == 0
}

// recordView builds the view of the struct el, which lies in its parent or behind a
// pointer. A type with a factory is viewed by it there too.
func (ti *typeInfo) recordView(
	el reflect.Value, mu *sync.Mutex, behindPtr bool,
) (data.Value, error) {
	if ti.kind() == kindCustom {
		return ti.customView(el.Addr())
	}

	sa, err := ti.adapter()
	if err != nil {
		return nil, err
	}

	return sa.view(el, mu, behindPtr && ti.handle()), nil
}

// behindPointer builds the view of a struct that a pointer leads to. One of a named
// type, such as type P *V, has no methods, so it isn't a data.Value though V is one.
func (ti *typeInfo) behindPointer(el reflect.Value, mu *sync.Mutex) (data.Value, error) {
	if ti.kind() == kindValue {
		return given[data.Value](el.Addr().Interface()), nil
	}

	return ti.recordView(el, mu, true)
}
