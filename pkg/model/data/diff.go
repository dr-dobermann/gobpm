package data

import (
	"context"
	"reflect"
	"strconv"

	"github.com/dr-dobermann/gobpm/pkg/errs"
)

// Change is one entry of a commit-diff: a data path and how it changed
// (ADR-011, §2.9.4). Path is rooted at the committed name and uses the
// structural grammar ("order", "order.items[0].price", `order.rates["EUR"]`);
// Type is the retargeted ChangeType vocabulary the observability DataChange
// phases mirror.
type Change struct {
	Path string
	Type ChangeType
}

// DiffValues compares the old and new value graphs rooted at root and returns
// one Change per changed path (ADR-011, §2.9.4, the commit-diff seam). A nil
// old (or new) means the whole (sub)value was added (or deleted) — one Change
// at its root, no per-leaf explosion; only within-shape differences descend.
// Returns nil when nothing changed.
//
// A part that can't be read, and a value nested deeper than MaxDepth, stop the
// comparison: no changes are returned, and the error names the path.
//
// The walk runs over committed values under the scope's commit lock — it uses
// no cancellable I/O, so the value-accessor contexts are background ones.
func DiffValues(root string, oldV, newV Value) ([]Change, error) {
	d := differ{ctx: context.Background(), root: root}

	if err := d.diff(nil, 0, oldV, newV); err != nil {
		return nil, err
	}

	return d.changes, nil
}

// pathRoom is the size in bytes of the buffer that the paths of one comparison
// share. A longer path moves to a buffer of its own.
const pathRoom = 256

// differ collects the changes of one comparison.
//
// A path goes down the walk as bytes and becomes a string only for a change or
// an error, since most parts of a committed value are unchanged. The parts of one
// value write their steps to the same place of the buffer, one after another, so
// a path is valid only until its part has been compared. It holds the steps after
// the root: a scalar root needs no buffer.
type differ struct {
	ctx     context.Context
	root    string
	changes []Change
}

// at names the place that the steps of path lead to.
func (d *differ) at(path []byte) string {
	return d.root + string(path)
}

// add records one change.
func (d *differ) add(path []byte, t ChangeType) {
	d.changes = append(d.changes, Change{Path: d.at(path), Type: t})
}

// isAbsent reports whether one side of a comparison has no value: nil, or a nil
// pointer stored as a Value.
func isAbsent(v any) bool {
	if v == nil {
		return true
	}

	val, ok := v.(Value)

	return ok && IsNil(val)
}

// diff appends the changes between old and new at path. Elements arrive as
// any because a Collection may hold raw scalars (not data.Value) — mirroring
// WalkSteps' scalarLeaf handling: a raw element is compared by value, a Value
// element is compared per its kind.
func (d *differ) diff(path []byte, depth int, oldV, newV any) error {
	switch noOld, noNew := isAbsent(oldV), isAbsent(newV); {
	case noOld && noNew:
		return nil

	case noOld:
		d.add(path, ValueAdded)

		return nil

	case noNew:
		d.add(path, ValueDeleted)

		return nil
	}

	if depth > MaxDepth {
		return CheckDepth(d.at(path), depth)
	}

	return d.present(path, depth, oldV, newV)
}

// present compares two values that both exist.
func (d *differ) present(path []byte, depth int, oldV, newV any) error {
	if !hasParts(oldV) && !hasParts(newV) {
		if !scalarEqual(oldV, newV) {
			d.add(path, ValueUpdated)
		}

		return nil
	}

	if path == nil {
		path = make([]byte, 0, pathRoom)
	}

	oldRec, oldIsRec := oldV.(Record)
	newRec, newIsRec := newV.(Record)

	if oldIsRec && newIsRec {
		return d.records(path, depth, oldRec, newRec)
	}

	oldCol, oldIsCol := oldV.(Collection)
	newCol, newIsCol := newV.(Collection)

	if oldIsCol && newIsCol {
		return d.collections(path, depth, oldCol, newCol)
	}

	oldMap, oldIsMap := oldV.(Map)
	newMap, newIsMap := newV.(Map)

	if oldIsMap && newIsMap {
		return d.maps(path, depth, oldMap, newMap)
	}

	// A kind change (scalar↔record↔list↔map) is one Updated at this node — the
	// shapes aren't comparable, so there is no descent.
	d.add(path, ValueUpdated)

	return nil
}

// hasParts reports whether v is a composite Value.
func hasParts(v any) bool {
	val, ok := v.(Value)

	return ok && IsComposite(val)
}

// records descends into two records over the union of their keys, in the
// new record's order first (stable output), then old-only keys (deletions).
func (d *differ) records(path []byte, depth int, oldV, newV Record) error {
	return d.keyed(path, depth, oldV.Keys(), newV.Keys(),
		fieldStep,
		func(k string) (any, error) { return oldV.Field(d.ctx, k) },
		func(k string) (any, error) { return newV.Field(d.ctx, k) })
}

// maps descends into two maps over the union of their keys — new-side keys
// first, then old-only keys (deletions) — each in sorted key order, so the
// output is deterministic over Go's randomized map iteration (Keys() sorts).
// A map entry may be a raw Go value (not a data.Value), so entries flow into
// diff as any, mirroring collections.
func (d *differ) maps(path []byte, depth int, oldV, newV Map) error {
	return d.keyed(path, depth, oldV.Keys(), newV.Keys(),
		entryStep,
		func(k string) (any, error) { return oldV.Entry(d.ctx, k) },
		func(k string) (any, error) { return newV.Entry(d.ctx, k) })
}

// keyed compares two keyed values part by part. A side is asked only for a key
// it has.
func (d *differ) keyed(
	path []byte, depth int,
	oldKeys, newKeys []string,
	step func(path []byte, key string) []byte,
	readOld, readNew func(string) (any, error),
) error {
	has := make(map[string]bool, len(oldKeys))
	for _, k := range oldKeys {
		has[k] = true
	}

	for _, k := range newKeys {
		var old partReader
		if has[k] {
			old = func() (any, error) { return readOld(k) }
		}

		if err := d.part(step(path, k), depth+1, old,
			func() (any, error) { return readNew(k) }); err != nil {
			return err
		}

		delete(has, k)
	}

	// old-only keys, in the old value's order: deletions.
	for _, k := range oldKeys {
		if !has[k] {
			continue
		}

		if err := d.part(step(path, k), depth+1,
			func() (any, error) { return readOld(k) }, nil); err != nil {
			return err
		}
	}

	return nil
}

// collections descends into two collections positionally over
// [0, max(len)); an index past one side's length is absent there (an append is
// Added, a truncation Deleted).
func (d *differ) collections(
	path []byte, depth int, oldV, newV Collection,
) error {
	oldN, newN := oldV.Count(), newV.Count()

	for i := range max(oldN, newN) {
		var old, fresh partReader

		if i < oldN {
			old = func() (any, error) { return oldV.GetAt(d.ctx, i) }
		}

		if i < newN {
			fresh = func() (any, error) { return newV.GetAt(d.ctx, i) }
		}

		if err := d.part(
			elemStep(path, i), depth+1, old, fresh); err != nil {
			return err
		}
	}

	return nil
}

// fieldStep appends the step into a field of a record.
func fieldStep(path []byte, name string) []byte {
	return append(append(path, '.'), name...)
}

// elemStep appends the step into an element of a list.
func elemStep(path []byte, i int) []byte {
	return append(strconv.AppendInt(append(path, '['), int64(i), 10), ']')
}

// partReader reads one part of a value; a nil one means that this side of the
// comparison doesn't have the part.
type partReader func() (any, error)

// part reads one part on both sides and compares them.
func (d *differ) part(path []byte, depth int, old, fresh partReader) error {
	ov, err := d.readPart(path, old)
	if err != nil {
		return err
	}

	nv, err := d.readPart(path, fresh)
	if err != nil {
		return err
	}

	return d.diff(path, depth, ov, nv)
}

// readPart reads a part; an absent one is nil. A failed read is never taken for
// an absent part (ADR-011, §2.9.4): it is an error that names the path.
func (d *differ) readPart(path []byte, read partReader) (any, error) {
	if read == nil {
		return nil, nil
	}

	v, err := read()
	if err == nil {
		return v, nil
	}

	if IsAbsent(err) {
		return nil, nil
	}

	return nil, errs.New(
		errs.M("DiffValues: couldn't read %q", d.at(path)),
		errs.C(errorClass, errs.OperationFailed),
		errs.E(err))
}

// scalarEqual compares two leaf values: a data.Value leaf by its Get snapshot,
// a raw collection element by itself.
func scalarEqual(oldV, newV any) bool {
	ctx := context.Background()

	if ov, ok := oldV.(Value); ok {
		oldV = ov.Get(ctx)
	}

	if nv, ok := newV.(Value); ok {
		newV = nv.Get(ctx)
	}

	return reflect.DeepEqual(oldV, newV)
}
