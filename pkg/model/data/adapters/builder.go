package adapters

import (
	"reflect"
	"strings"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// structFields are the visible fields of a struct type in their order, found by
// reflection.
type structFields struct {
	names
	of     *typeInfo
	fields []structField
}

// structField is one visible field: where it is and what it is.
type structField struct {
	info  *typeInfo
	index int
}

// names are the process names of the visible fields of a struct type.
type names struct {
	places map[string]int
	list   []string
}

// add appends the name of the next field and refuses a wrong or a repeated one.
func (n *names) add(typeName, name string) error {
	if err := data.CheckName(name, errorClass); err != nil {
		return err
	}

	if _, dup := n.places[name]; dup {
		return errs.New(
			errs.M("adapters: %s maps two fields to the name %q", typeName, name),
			errs.C(errorClass, errs.DuplicateObject))
	}

	if n.places == nil {
		n.places = map[string]int{}
	}

	n.places[name] = len(n.list)
	n.list = append(n.list, name)

	return nil
}

// walk finds the visible fields of a struct type: exported and not excluded by their
// tag. It is the only place that reads the fields of a type; every access after it
// goes by the kept index (ADR-011, §2.9.5).
func walk(ti *typeInfo) (*structFields, error) {
	t := ti.goType
	if t.Kind() != reflect.Struct {
		return nil, errs.New(
			errs.M("adapters: %s is not a struct type", ti.name),
			errs.C(errorClass, errs.TypeCastingError))
	}

	sf := &structFields{of: ti}

	for i := range t.NumField() {
		f := t.Field(i)

		name, ok := fieldName(f)
		if !ok {
			continue
		}

		if err := sf.add(ti.name, name); err != nil {
			return nil, err
		}

		sf.fields = append(sf.fields, structField{index: i, info: infoOf(f.Type)})
	}

	return sf, nil
}

// fieldName resolves a field's process name from its gobpm tag: "-" excludes,
// empty means the Go name, anything else renames (the part before a comma —
// the standard tag convention; options after it are a recognized future). An
// unexported field has no name.
func fieldName(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("gobpm")
	if tag == "-" || !f.IsExported() {
		return "", false
	}

	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		name = f.Name
	}

	return name, true
}

// size returns the number of the visible fields.
func (sf *structFields) size() int { return len(sf.fields) }

// plain reports whether no field has anything to detach.
func (sf *structFields) plain() bool {
	for _, f := range sf.fields {
		if !f.info.plain() {
			return false
		}
	}

	return true
}

// detach detaches every visible field of el.
func (sf *structFields) detach(c cloner, el reflect.Value) {
	for _, f := range sf.fields {
		c.detach(el.Field(f.index), f.info)
	}
}

// view builds the record over el.
func (sf *structFields) view(
	el reflect.Value, mu *sync.Mutex, handle bool,
) data.Value {
	return &structRecord[reflStruct]{
		at: reflStruct{v: el, fields: sf}, mu: mu, handle: handle}
}
