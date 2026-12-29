package adapters

import (
	"context"
	"slices"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// mapValue is the live data.Map view over a string-keyed Go map field: reads
// and whole-entry writes go through the addressable field, so the host's map
// IS the dictionary (SRD-047 §4.8, FR-8). Scalar/leaf and passthrough entries
// are served live; a composite entry (struct/slice/nested map) is a
// read-navigable frozen snapshot, since a Go map value is not addressable and
// so cannot carry a deep write-through (freeze, frozen.go). The mutex is the
// root wrapper's, shared by every view into the same wrapped struct.
type mapValue[P mapPlace[P]] struct {
	at P
	mu *sync.Mutex
}

// ******************** data.Value ********************

// Get returns a snapshot copy of the live map (the values.Map.Get contract). An
// entry that is a data.Value is cloned, any other one is copied as Go assigns it.
func (mv *mapValue[P]) Get(_ context.Context) any {
	mv.mu.Lock()
	defer mv.mu.Unlock()

	return mv.at.snapshot(mv.mu)
}

// Update replaces the whole map with a value assignable to the map's Go type
// (the ADR-011, §2.9.7 replace contract). Anything else is a classified
// error.
func (mv *mapValue[P]) Update(ctx context.Context, value any) error {
	// before the lock: an entry may be a view into the same struct
	fresh, err := mv.at.resolve(ctx, "Update", value)
	if err != nil {
		return err
	}

	mv.mu.Lock()
	defer mv.mu.Unlock()

	mv.at.store(fresh)

	return nil
}

// Lock locks the root mutex shared with every view into the wrapped struct.
func (mv *mapValue[P]) Lock() { mv.mu.Lock() }

// Unlock unlocks the shared root mutex.
func (mv *mapValue[P]) Unlock() { mv.mu.Unlock() }

func (mv *mapValue[P]) viewName() string { return "*adapters.mapValue" }

// Type returns the map type name.
func (mv *mapValue[P]) Type() string { return mv.at.typeName() }

// Clone returns a DETACHED copy over its own storage and mutex: nothing a path
// can reach is shared with the live map (ADR-011, §2.9.1).
func (mv *mapValue[P]) Clone() data.Value {
	mv.mu.Lock()
	defer mv.mu.Unlock()

	return mv.cloneUnder(newCloner(mv.mu))
}

func (mv *mapValue[P]) rootLock() *sync.Mutex { return mv.mu }

func (mv *mapValue[P]) cloneUnder(c cloner) data.Value {
	fresh := &mapValue[P]{mu: c.to}
	c.remember(mv, fresh)
	fresh.at = mv.at.clone(c)

	return fresh
}

// ******************** data.Map ********************

// Keys returns the entry keys in ascending (sorted) order — deterministic over
// Go's randomized map iteration (SRD-047 NFR-1).
func (mv *mapValue[P]) Keys() []string {
	mv.mu.Lock()
	defer mv.mu.Unlock()

	out := mv.at.keys()
	slices.Sort(out)

	return out
}

// Entry returns the value stored under key, or a classified ObjectNotFound
// error when the entry is absent.
func (mv *mapValue[P]) Entry(_ context.Context, key string) (any, error) {
	mv.mu.Lock()
	defer mv.mu.Unlock()

	v, ok, err := mv.at.entry(key, mv.mu)
	if !ok {
		return nil, noEntry(key)
	}

	return v, err
}

// SetEntry upserts the whole value under key — live for every element kind (a
// composite value is replaced wholesale, the idiomatic Go copy-modify-restore).
// An empty key is a classified error; a nil map is allocated on first write.
func (mv *mapValue[P]) SetEntry(ctx context.Context, key string, value any) error {
	if key == "" {
		return errs.New(
			errs.M("SetEntry: an empty map key isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	fresh, err := mv.at.resolveEntry(ctx, "SetEntry", value)
	if err != nil {
		return err
	}

	mv.mu.Lock()
	defer mv.mu.Unlock()

	mv.at.storeEntry(key, fresh)

	return nil
}

// DeleteEntry removes the entry under key, or returns a classified
// ObjectNotFound error when it is absent (fail-loud, like Entry).
func (mv *mapValue[P]) DeleteEntry(_ context.Context, key string) error {
	mv.mu.Lock()
	defer mv.mu.Unlock()

	if !mv.at.has(key) {
		return noEntry(key)
	}

	mv.at.remove(key)

	return nil
}

// noEntry builds the classified absent-entry error.
func noEntry(key string) error {
	return errs.New(
		errs.M("map has no entry %q", key),
		errs.C(errorClass, errs.ObjectNotFound))
}

// compile-time interface check.
var _ data.Map = (*mapValue[reflMap])(nil)
