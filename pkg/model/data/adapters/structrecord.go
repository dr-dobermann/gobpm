package adapters

import (
	"context"
	"reflect"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// mergePlace says how deep in a merge an Update is. It goes with the context, since a
// data.Value of the host may stand between two records and pass the Update on. A map that
// contains itself would be merged into a ring of structs without end.
type mergePlace struct {
	path  string
	depth int
}

// mergeKey is the key of a mergePlace in a context.
type mergeKey struct{}

// structRecord is the live data.Record view over a wrapped struct: the
// place of the struct and the root-shared mutex every view into the same wrapped
// struct uses.
type structRecord[P structPlace[P]] struct {
	at P
	mu *sync.Mutex

	// handle marks the target of a pointer that a clone shares, such as
	// *sync.Mutex: writing through it would show in every clone.
	handle bool
}

// Keys returns the names of the fields that a process sees, in the order of the struct.
func (r *structRecord[P]) Keys() []string {
	return append([]string{}, r.at.names().list...)
}

// Field returns a LIVE view of the named field by the adapter its type has now: a
// sub-record for a struct, a collection for a slice, the held value itself
// for a passthrough (data.Value) field, the Register-ed view for a custom
// type, or a writable leaf for anything else.
func (r *structRecord[P]) Field(_ context.Context, name string) (data.Value, error) {
	i, err := r.place("Field", name)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.at.field(i, r.mu)
}

// SetField writes v through to the live struct field, type-checked: v (or its
// Get snapshot) must be assignable to the field's Go type. Unknown names and
// type clashes are classified errors — the typed-target rejection.
func (r *structRecord[P]) SetField(
	ctx context.Context, name string, v data.Value,
) error {
	i, err := r.place("SetField", name)
	if err != nil {
		return err
	}

	if v == nil {
		return errs.New(
			errs.M("SetField: a nil value for %q isn't allowed", name),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	fresh, err := r.at.resolveField(ctx, "SetField", i, v)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.at.storeField(i, fresh)
}

// Get returns the native Go object — a copy of the dereferenced struct value
// (the per-tier contract, ADR-011, §2.9.5).
func (r *structRecord[P]) Get(_ context.Context) any {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.at.load()
}

// Update replaces or merges the wrapped struct: the same struct type replaces it whole
// (through the pointer); a map[string]any merges matching fields via the typed setters
// (the values.Record contract — so cross-tier whole-value assignment lands, ADR-011,
// §2.9.7). Anything else is a classified error.
//
// The target of a handle isn't replaced: clones share it (ADR-011, §2.9.1). The
// field that holds the pointer can be set.
//
// A whole struct is stored as Go assigns it, so a view of this very object that it holds
// stays live; the next clone detaches it. Two objects that hold views of each other can't
// be cloned: each clone would wait for the lock of the other.
func (r *structRecord[P]) Update(ctx context.Context, value any) error {
	at, nested := ctx.Value(mergeKey{}).(mergePlace)
	if !nested {
		at.path = r.at.info().name
	}

	if err := data.CheckDepth(at.path, at.depth); err != nil {
		return err
	}

	if r.handle {
		return errs.New(
			errs.M("Update: a %s behind a pointer is shared by the clones "+
				"of its struct and can't be replaced; set the field that "+
				"holds the pointer", r.at.info().name),
			errs.C(errorClass, errs.InvalidParameter))
	}

	if fresh, ok := assigned(r.at.info().goType, value); ok {
		r.mu.Lock()
		defer r.mu.Unlock()

		r.at.store(fresh)

		return nil
	}

	m, ok := value.(map[string]any)
	if !ok {
		return errs.New(
			errs.M("Update: expects a %s or a map[string]any, got %s",
				r.at.info().name, typeName(value)),
			errs.C(errorClass, errs.TypeCastingError))
	}

	for name, fv := range m {
		if err := r.updateField(ctx, name, fv, at); err != nil {
			return err
		}
	}

	return nil
}

// updateField merges one map entry: a directly-assignable value sets the
// field; a map into a sub-record recurses through the field view's own
// Update (the values.Record merge shape).
func (r *structRecord[P]) updateField(
	ctx context.Context, name string, fv any, at mergePlace,
) error {
	i, err := r.place("Update", name)
	if err != nil {
		return err
	}

	ti := r.at.fieldInfo(i)

	fresh, ok := assigned(ti.goType, detachedValue(ti.goType, fv))
	if ok && !mayHoldViews(ti, fresh) {
		r.mu.Lock()
		defer r.mu.Unlock()

		return r.at.storeField(i, fresh)
	}

	view, err := r.Field(ctx, name)
	if err != nil {
		return err
	}

	return view.Update(context.WithValue(ctx, mergeKey{},
		mergePlace{path: at.path + "." + name, depth: at.depth + 1}), fv)
}

// mayHoldViews reports whether v is a list or a map: its elements may be views
// into the struct it is stored in, so the Update of the field's view stores it.
func mayHoldViews(ti *typeInfo, v any) bool {
	k := ti.kind()

	return (k == kindList || k == kindMap) && !reflect.ValueOf(v).IsNil()
}

// Lock locks the root mutex shared by every view into this wrapped struct.
func (r *structRecord[P]) Lock() { r.mu.Lock() }

// Unlock unlocks the shared root mutex.
func (r *structRecord[P]) Unlock() { r.mu.Unlock() }

func (r *structRecord[P]) viewName() string { return "*adapters.structRecord" }

// Type returns the Go type name.
func (r *structRecord[P]) Type() string { return r.at.info().name }

// Clone returns an independent wrapped copy: nothing a path can reach is shared
// with the live struct (ADR-011, §2.9.1). What no path can enter — an
// unexported or excluded field, an opaque leaf — is copied as Go assigns it.
func (r *structRecord[P]) Clone() data.Value {
	if r.handle {
		// the target can't be copied; the clone refuses to write it too
		return &structRecord[P]{at: r.at, mu: &sync.Mutex{}, handle: true}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.cloneUnder(newCloner(r.mu))
}

func (r *structRecord[P]) rootLock() *sync.Mutex { return r.mu }

func (r *structRecord[P]) cloneUnder(c cloner) data.Value {
	if r.handle {
		return &structRecord[P]{at: r.at, mu: c.to, handle: true}
	}

	fresh := &structRecord[P]{mu: c.to}
	c.remember(r, fresh)
	fresh.at = r.at.clone(c)

	return fresh
}

// place finds a participating field by its process name, or reports a classified
// unknown-name error for op.
func (r *structRecord[P]) place(op, name string) (int, error) {
	i, ok := r.at.names().places[name]
	if !ok {
		return 0, errs.New(
			errs.M("%s: %s has no field %q", op, r.at.info().name, name),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	return i, nil
}

// compile-time interface check.
var _ data.Record = (*structRecord[reflStruct])(nil)
