package adapters

import (
	"context"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// fieldLeaf is the writable scalar-leaf view of a non-navigable field
// (ADR-011, §2.9.1 — the opaque default): whole-value reads and type-checked
// writes through the live field, no structural navigation. Unlike the
// read-only scalarLeaf, a fieldLeaf is a live, writable window.
type fieldLeaf[P leafPlace[P]] struct {
	at P
	mu *sync.Mutex
}

// Get returns a copy of the field's value.
func (l *fieldLeaf[P]) Get(_ context.Context) any {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.at.load()
}

// Update writes value through to the live field (type-checked).
func (l *fieldLeaf[P]) Update(ctx context.Context, value any) error {
	fresh, err := l.at.resolve(ctx, "Update", value)
	if err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.at.store(fresh)

	return nil
}

// Lock locks the root mutex shared with every view into the wrapped struct.
func (l *fieldLeaf[P]) Lock() { l.mu.Lock() }

// Unlock unlocks the shared root mutex.
func (l *fieldLeaf[P]) Unlock() { l.mu.Unlock() }

func (l *fieldLeaf[P]) viewName() string { return "*adapters.fieldLeaf" }

// Type returns the name of the field's type.
func (l *fieldLeaf[P]) Type() string { return l.at.typeName() }

// Clone returns a detached leaf holding a copy of the field's value, with
// its own mutex — independent of the live struct.
func (l *fieldLeaf[P]) Clone() data.Value {
	l.mu.Lock()
	defer l.mu.Unlock()

	return &fieldLeaf[P]{at: l.at.copied(), mu: &sync.Mutex{}}
}

func (l *fieldLeaf[P]) rootLock() *sync.Mutex { return l.mu }

func (l *fieldLeaf[P]) cloneUnder(c cloner) data.Value {
	return &fieldLeaf[P]{at: l.at.copied(), mu: c.to}
}

// compile-time interface check.
var _ data.Value = (*fieldLeaf[reflPart])(nil)
