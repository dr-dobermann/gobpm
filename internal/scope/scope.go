// Package scope provides data scoping and path management for BPMN process execution.
package scope

import (
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	"github.com/dr-dobermann/gobpm/pkg/set"
)

// dataFinder reports whether a data.Data item matches a lookup criterion.
type dataFinder func(data.Data) bool

// Scope is the per-instance data plane: the container-scope tree and the
// single authority for persistent process data (ADR-010, §2.2). Every
// operation on the container tree runs atomically under the plane's own mutex —
// no compound operation spans lock acquisitions, so concurrent tracks cannot
// interleave inside one logical operation. Named sources and runtime variables are
// read without it.
//
// The name resolution (GetData / GetDataByID) walks parent-ward from the
// requested container scope up to the plane's root — the structural
// visibility (ADR-010, §2.1).
type Scope struct {
	scopes map[DataPath]map[string]data.Data
	// passing are the scopes that keep no results (PassResults), with the names of
	// their own.
	passing map[DataPath]*set.Set[string]
	sources map[string]data.SourceProvider
	rt      RuntimeVarsSupplier
	root    DataPath
	rtPath  DataPath
	m       sync.Mutex
}

// New creates a data plane rooted at root with the root container scope
// already open. rt serves the reserved read-only RUNTIME subtree (ADR-010,
// §2.7); a nil rt is allowed and disables the subtree — the reserved path
// stays write-protected either way.
func New(root DataPath, rt RuntimeVarsSupplier) (*Scope, error) {
	if err := root.Validate(); err != nil {
		return nil,
			errs.New(
				errs.M("New: invalid root path %q", root),
				errs.C(errorClass, errs.InvalidParameter),
				errs.E(err))
	}

	rtPath, err := root.Append(RuntimeVarsSegment)
	if err != nil {
		// unreachable: Append fails only on a blank tail, and the segment
		// is a non-blank constant — a failure here is a programming error.
		errs.Panic(err.Error())
	}

	sources := map[string]data.SourceProvider{}
	if rt != nil {
		sources[RuntimeVarsSegment] = runtimeSource{rt: rt}
	}

	return &Scope{
		scopes: map[DataPath]map[string]data.Data{
			root: {},
		},
		passing: map[DataPath]*set.Set[string]{},
		sources: sources,
		rt:      rt,
		root:    root,
		rtPath:  rtPath,
	}, nil
}

// Root returns the root container-scope path of the plane.
func (p *Scope) Root() DataPath {
	return p.root
}

// GetData returns the data named name, resolving from the container scope
// `from` parent-ward to the root. A read addressed exactly at the reserved
// RUNTIME path is served by the RuntimeVarsSupplier (if configured).
func (p *Scope) GetData(from DataPath, name string) (data.Data, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil,
			errs.New(
				errs.M("GetData: an empty data name isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if err := p.checkContained("GetData", from); err != nil {
		return nil, err
	}

	// A runtime variable is served by the SUPPLIER, not from the plane's maps,
	// so it is answered before the lock is taken. Holding p.m across RuntimeVar
	// would put a call out of this package inside the plane's critical section,
	// and it is gratuitous here: the branch reads nothing the lock protects.
	// p.rt and p.rtPath are set at construction and never reassigned.
	if p.rt != nil && from == p.rtPath {
		return p.rt.RuntimeVar(name)
	}

	p.m.Lock()
	defer p.m.Unlock()

	return p.getData(
		from, name,
		func(d data.Data) bool {
			return d.Name() == name
		})
}

// SnapshotAt returns value-copies of every scope datum visible from `from` (the
// walk-up surface), immune to subsequent scope mutation. The compensation
// completion ledger keeps them, so that a handler later reads the world as the
// completed activity saw it (ADR-026, §2.5); an incident keeps them, so that the
// operator sees what the failed attempt saw (ADR-036, §2.1). Runtime-source
// variables are not snapshotted — they are engine-owned, not scope state.
func (p *Scope) SnapshotAt(from DataPath) ([]data.Data, error) {
	if err := p.checkContained("SnapshotAt", from); err != nil {
		return nil, err
	}

	// ONE acquisition for the whole walk. Reading the names, releasing, then reading
	// each datum would let another goroutine mutate the plane in between — tracks
	// commit on their own goroutines, past the loop (instance/track.go). The result
	// would be a snapshot of a world that never existed at any instant, which is
	// exactly what it exists to prevent, or a spurious failure when a datum is removed
	// mid-walk.
	p.m.Lock()
	defer p.m.Unlock()

	names := p.namesFromLocked(from)
	snap := make([]data.Data, 0, len(names))

	for _, n := range names {
		d, err := p.getData(from, n, func(d data.Data) bool {
			return d.Name() == n
		})
		if err != nil {
			return nil, errs.New(
				errs.M("SnapshotAt: couldn't read %q at %q", n, string(from)),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		cp, err := cloneDatum("SnapshotAt", from, d)
		if err != nil {
			return nil, err
		}

		snap = append(snap, cp)
	}

	return snap, nil
}

// cloneDatum value-copies one scope datum as a named parameter — the
// shared body of SnapshotAt and OwnData.
func cloneDatum(op string, at DataPath, d data.Data) (data.Data, error) {
	// Three clonable shapes live in a scope: a Property, a DataObject, and a
	// plain ItemAwareElement-backed datum (a Parameter). Property and DataObject
	// declare their own concrete Clone, which SHADOWS the promoted
	// ItemAwareElement.Clone — a single-shape assertion misses them.
	switch c := d.(type) {
	case interface {
		Clone() (*data.Property, error)
	}:
		cp, err := c.Clone()
		if err != nil {
			return nil, cloneErr(op, at, d, err)
		}

		return cp, nil

	case interface {
		Clone() (*dataobjects.DataObject, error)
	}:
		cp, err := c.Clone()
		if err != nil {
			return nil, cloneErr(op, at, d, err)
		}

		return cp, nil

	case interface {
		Clone() (*data.ItemAwareElement, error)
	}:
		iae, err := c.Clone()
		if err != nil {
			return nil, cloneErr(op, at, d, err)
		}

		cp, err := data.NewParameter(d.Name(), iae)
		if err != nil {
			return nil, errs.New(
				errs.M("%s: couldn't wrap %q at %q", op, d.Name(), string(at)),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		return cp, nil

	default:
		return nil, errs.New(
			errs.M("%s: datum %q at %q isn't clonable",
				op, d.Name(), string(at)),
			errs.C(errorClass, errs.InvalidObject))
	}
}

// cloneErr wraps one datum's failed clone with its location.
func cloneErr(op string, at DataPath, d data.Data, err error) error {
	return errs.New(
		errs.M("%s: couldn't clone %q at %q", op, d.Name(), string(at)),
		errs.C(errorClass, errs.OperationFailed),
		errs.E(err))
}

// OpenPaths lists every open scope path in sorted order — the checkpoint
// capture's enumeration surface (ADR-033, §2.1, item 3): each scope records
// exactly once, with its OWN data (no walk-up duplication).
func (p *Scope) OpenPaths() []DataPath {
	p.m.Lock()
	defer p.m.Unlock()

	paths := make([]DataPath, 0, len(p.scopes))
	for dp := range p.scopes {
		paths = append(paths, dp)
	}

	sort.Slice(paths, func(i, j int) bool { return paths[i] < paths[j] })

	return paths
}

// OwnData value-copies the data committed DIRECTLY at path (never the
// walk-up view — SnapshotAt owns that), sorted by name for determinism.
func (p *Scope) OwnData(path DataPath) ([]data.Data, error) {
	p.m.Lock()
	defer p.m.Unlock()

	book, ok := p.scopes[path]
	if !ok {
		return nil, errs.New(
			errs.M("OwnData: scope %q isn't open", string(path)),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	names := make([]string, 0, len(book))
	for n := range book {
		names = append(names, n)
	}

	sort.Strings(names)

	out := make([]data.Data, 0, len(names))

	for _, n := range names {
		cp, err := cloneDatum("OwnData", path, book[n])
		if err != nil {
			return nil, err
		}

		out = append(out, cp)
	}

	return out, nil
}

// GetSource resolves addr at the named source, dispatching addr verbatim to
// the provider (its own address space). It never traverses the container tree
// — a source owns its names (ADR-010, §2.7). An unknown source is an error.
// The registry is built at New and never mutated, so no lock is taken.
func (p *Scope) GetSource(source, addr string) (data.Data, error) {
	prov, ok := p.sources[source]
	if !ok {
		return nil,
			errs.New(
				errs.M("GetSource: unknown data source %q", source),
				errs.C(errorClass, errs.ObjectNotFound))
	}

	return prov.Get(addr)
}

// GetSources lists the registered named-source segments (sorted). The default
// scope is not a named source and is not listed. Lock-free — the registry is
// immutable after New.
func (p *Scope) GetSources() []string {
	ss := make([]string, 0, len(p.sources))
	for s := range p.sources {
		ss = append(ss, s)
	}
	sort.Strings(ss)

	return ss
}

// List enumerates variable names. An empty path lists the default-scope names
// visible from the root (process-level data); a source segment returns that
// provider's Names(); an unknown source is an error.
func (p *Scope) List(path string) ([]string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return p.namesFrom(p.root), nil
	}

	prov, ok := p.sources[path]
	if !ok {
		return nil,
			errs.New(
				errs.M("List: unknown data source %q", path),
				errs.C(errorClass, errs.ObjectNotFound))
	}

	return prov.Names(), nil
}

// namesFrom collects the default-scope data names visible from `from` — the
// data in `from` itself and in every ancestor container scope up to the root
// — deduplicated and sorted.
func (p *Scope) namesFrom(from DataPath) []string {
	p.m.Lock()
	defer p.m.Unlock()

	return p.namesFromLocked(from)
}

// namesFromLocked is namesFrom's body for a caller already holding p.m —
// SnapshotAt needs the names and the data under ONE acquisition.
func (p *Scope) namesFromLocked(from DataPath) []string {
	seen := map[string]struct{}{}
	prefix := from.String() + PathSeparator

	for path, vv := range p.scopes {
		// `path` is visible from `from` when it is `from` itself, an ancestor of
		// `from` (its separator-terminated form prefixes `from`'s), or the root
		// container. The root is special-cased because its string already IS the
		// separator ("/"), so `path + sep` would be "//" and never prefix a child
		// path — without this, a root-keyed scope is dropped.
		if path == from || path.String() == PathSeparator ||
			strings.HasPrefix(prefix, path.String()+PathSeparator) {
			for n := range vv {
				seen[n] = struct{}{}
			}
		}
	}

	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)

	return names
}

// GetDataByID returns the data whose ItemDefinition id is id, resolving from
// the container scope `from` parent-ward to the root.
func (p *Scope) GetDataByID(from DataPath, id string) (data.Data, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil,
			errs.New(
				errs.M("GetDataByID: an empty ItemDefinition id isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if err := p.checkContained("GetDataByID", from); err != nil {
		return nil, err
	}

	p.m.Lock()
	defer p.m.Unlock()

	return p.dataByIDLocked(from, id)
}

// dataByIDLocked resolves by ItemDefinition id DETERMINISTICALLY.
//
// An ItemDefinition is a TYPE, so several variables can share its id — a
// send/receive flow does exactly that, binding a message's payload definition to
// both the message variable and the variable that receives it. Iterating a
// scope's map and returning the first match would answer differently on
// different runs, since Go randomizes that order (ADR-010, §2.1).
//
// Two rules make it total. The walk is parent-ward, so the NEAREST scope wins —
// that is meaningful, and it is what the by-name lookup already does. Within one
// scope the lowest name wins — that is arbitrary, and it is chosen because the
// alternative is worse: refusing an ambiguous id looks principled, but it would
// reject the send/receive pattern above, which is legitimate BPMN.
//
// An id that names several data in one scope is still a modeling smell; the
// engine answers it the same way every time instead of at random. Caller holds
// p.m.
func (p *Scope) dataByIDLocked(from DataPath, id string) (data.Data, error) {
	path := from

	for {
		var match data.Data

		for _, d := range p.scopes[path] {
			idef := d.ItemDefinition()
			if idef == nil || idef.ID() != id {
				continue
			}

			if match == nil || d.Name() < match.Name() {
				match = d
			}
		}

		if match != nil {
			return match, nil
		}

		if path.String() == PathSeparator {
			break
		}

		parent, err := path.DropTail()
		if err != nil {
			break
		}

		path = parent
	}

	return nil, errs.New(
		errs.M("GetDataByID: no data with ItemDefinition id %q visible from %q",
			id, string(from)),
		errs.C(errorClass, errs.ObjectNotFound))
}

// Commit atomically stores the batch dd into the open container scope at.
// The whole batch is validated before anything is applied, and the
// application happens under one critical section — other plane users observe
// either none or all of the batch (ADR-010, §2.3). An empty batch is a no-op.
//
// Commit returns the committed changed-path set (ADR-011, §2.9.4): per committed
// name, the prior committed value graph is diffed against the incoming one into
// (path, ChangeType) entries — a first commit of a name is one Value_Added at
// its root. An unchanged re-commit contributes nothing; the scope produces the
// set, its consumers decide what it means. A value that can't be compared — a
// part of it can't be read, or it contains itself — refuses the whole batch.
func (p *Scope) Commit(at DataPath, dd ...data.Data) ([]data.Change, error) {
	return p.commit("Commit", at, dd, func(string) []DataPath {
		return []DataPath{at}
	})
}

// CommitResults stores what a step in the scope at has put out, as Commit does, but a
// scope marked by PassResults passes it on to the scope around it.
//
// If such a scope holds the name itself, its datum is replaced too: the next step looks
// there first, and it must see what this one has written (ADR-026, §2.5). The changes are
// those of the scope that keeps the result.
func (p *Scope) CommitResults(
	at DataPath, dd ...data.Data,
) ([]data.Change, error) {
	return p.commit("CommitResults", at, dd, func(name string) []DataPath {
		return p.resultPlaces(at, name)
	})
}

// PassResults marks an open scope as one that keeps no results: what its steps put out
// goes to the scope around it (ADR-023, §2.10). Only the names in own stay. The mark ends
// with the scope.
func (p *Scope) PassResults(path DataPath, own ...string) error {
	if err := p.checkContained("PassResults", path); err != nil {
		return err
	}

	if path == p.root {
		return errs.New(
			errs.M("PassResults: there is no scope around the root %q", path),
			errs.C(errorClass, errs.InvalidParameter))
	}

	p.m.Lock()
	defer p.m.Unlock()

	if _, ok := p.scopes[path]; !ok {
		return errs.New(
			errs.M("PassResults: container scope %q isn't open", path),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	p.passing[path] = set.New(own...)

	return nil
}

// resultPlaces returns the scopes that store a result of a step in at: first the one that
// keeps it, then those on the way that hold the name. The caller holds the lock.
func (p *Scope) resultPlaces(at DataPath, name string) []DataPath {
	var holders []DataPath

	path := at

	for {
		own, passes := p.passing[path]
		if !passes || own.Has(name) {
			break
		}

		if _, ok := p.scopes[path][name]; ok {
			holders = append(holders, path)
		}

		// a marked scope isn't the root, so it has a scope around it
		outer, err := path.DropTail()
		if err != nil {
			break
		}

		path = outer
	}

	return append([]DataPath{path}, holders...)
}

// commit stores the batch. places names the scopes of a datum: the first one keeps it, the
// others get a copy. It is called under the lock.
func (p *Scope) commit(
	op string, at DataPath, dd []data.Data, places func(name string) []DataPath,
) ([]data.Change, error) {
	if err := p.checkContained(op, at); err != nil {
		return nil, err
	}

	if err := p.checkWritable(op, at); err != nil {
		return nil, err
	}

	names, err := batchNames(op, dd)
	if err != nil {
		return nil, err
	}

	if len(dd) == 0 {
		return nil, nil
	}

	p.m.Lock()
	defer p.m.Unlock()

	if _, ok := p.scopes[at]; !ok {
		return nil, errs.New(
			errs.M("%s: container scope %q isn't open", op, at),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	// The whole batch is compared before anything is stored: a value that can't
	// be read must leave the scope as it was. A name may occur twice in a batch;
	// its second value then replaces the first one, not the stored one.
	var changes []data.Change

	batch := map[DataPath]map[string]data.Data{}
	put := func(path DataPath, name string, d data.Data) {
		if batch[path] == nil {
			batch[path] = map[string]data.Data{}
		}

		batch[path][name] = d
	}

	for i, d := range dd {
		name := names[i]
		pp := places(name)

		prior, ok := batch[pp[0]][name]
		if !ok {
			prior = p.scopes[pp[0]][name]
		}

		diff, err := diffDatum(op, name, prior, d)
		if err != nil {
			return nil, err
		}

		changes = append(changes, diff...)
		put(pp[0], name, d)

		for _, path := range pp[1:] {
			cp, err := cloneDatum(op, path, d)
			if err != nil {
				return nil, err
			}

			put(path, name, cp)
		}
	}

	for path, vv := range batch {
		maps.Copy(p.scopes[path], vv)
	}

	return changes, nil
}

// diffDatum compares a datum with the stored one, nil if there is none.
func diffDatum(op, name string, prior, d data.Data) ([]data.Change, error) {
	var old data.Value
	if prior != nil {
		old = prior.Value()
	}

	diff, err := data.DiffValues(name, old, d.Value())
	if err != nil {
		return nil, errs.New(
			errs.M("%s: couldn't compare %q with its stored value", op, name),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	return diff, nil
}

// OpenScope opens a child container scope at path. The parent scope must
// already be open (container scopes form a tree rooted at Root).
func (p *Scope) OpenScope(path DataPath) error {
	if err := p.checkContained("OpenScope", path); err != nil {
		return err
	}

	if err := p.checkWritable("OpenScope", path); err != nil {
		return err
	}

	// DropTail cannot fail on a path checkContained has validated — but the
	// function already returns an error, so reporting it costs nothing and
	// beats relying on the empty parent failing the check below.
	parent, err := path.DropTail()
	if err != nil {
		return err
	}

	p.m.Lock()
	defer p.m.Unlock()

	if _, ok := p.scopes[path]; ok {
		return errs.New(
			errs.M("OpenScope: container scope %q is already open", path),
			errs.C(errorClass, errs.DuplicateObject))
	}

	if _, ok := p.scopes[parent]; !ok {
		return errs.New(
			errs.M("OpenScope: parent scope %q of %q isn't open",
				parent, path),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	p.scopes[path] = map[string]data.Data{}

	return nil
}

// CloseScope closes the container scope at path and drops its data. The
// root scope can't be closed, and a scope with open children must have them
// closed first.
func (p *Scope) CloseScope(path DataPath) error {
	if err := p.checkContained("CloseScope", path); err != nil {
		return err
	}

	if path == p.root {
		return errs.New(
			errs.M("CloseScope: the root scope %q can't be closed", path),
			errs.C(errorClass, errs.InvalidParameter))
	}

	p.m.Lock()
	defer p.m.Unlock()

	if _, ok := p.scopes[path]; !ok {
		return errs.New(
			errs.M("CloseScope: container scope %q isn't open", path),
			errs.C(errorClass, errs.ObjectNotFound))
	}

	prefix := path.String() + PathSeparator
	for open := range p.scopes {
		if strings.HasPrefix(open.String(), prefix) {
			return errs.New(
				errs.M("CloseScope: scope %q has an open child %q",
					path, open),
				errs.C(errorClass, errs.ConditionFailed))
		}
	}

	delete(p.scopes, path)
	delete(p.passing, path)

	return nil
}

// opened reports whether the container scope at path is open.
func (p *Scope) opened(path DataPath) bool {
	p.m.Lock()
	defer p.m.Unlock()

	_, ok := p.scopes[path]

	return ok
}

// getData walks from `from` parent-ward to the root, returning the first
// item the finder matches. The caller holds the plane's mutex.
func (p *Scope) getData(
	from DataPath,
	what string,
	finder dataFinder,
) (data.Data, error) {
	path := from

	for {
		if vv, ok := p.scopes[path]; ok {
			for _, d := range vv {
				if finder(d) {
					return d, nil
				}
			}
		}

		if path == p.root {
			break
		}

		var err error

		path, err = path.DropTail()
		if err != nil {
			return nil,
				errs.New(
					errs.M("couldn't walk up from scope %q", path),
					errs.C(errorClass, errs.OperationFailed),
					errs.E(err))
		}
	}

	return nil,
		errs.New(
			errs.M("data %q isn't found from scope %q up to root", what, from),
			errs.C(errorClass, errs.ObjectNotFound))
}

// checkContained validates the path and ensures it addresses the plane's
// container tree (the root itself or a descendant of it).
func (p *Scope) checkContained(op string, path DataPath) error {
	if err := path.Validate(); err != nil {
		return errs.New(
			errs.M("%s: invalid container-scope path %q", op, path),
			errs.C(errorClass, errs.InvalidParameter),
			errs.E(err))
	}

	if path == p.root ||
		strings.HasPrefix(path.String(), p.root.String()+PathSeparator) ||
		p.root == RootDataPath {
		return nil
	}

	return errs.New(
		errs.M("%s: path %q is outside the plane rooted at %q",
			op, path, p.root),
		errs.C(errorClass, errs.InvalidParameter))
}

// checkWritable rejects mutating operations addressed at or under the
// reserved read-only RUNTIME subtree. The namespace is reserved even when no
// RuntimeVarsSupplier is configured.
func (p *Scope) checkWritable(op string, path DataPath) error {
	if path == p.rtPath ||
		strings.HasPrefix(path.String(), p.rtPath.String()+PathSeparator) {
		return errs.New(
			errs.M("%s: %q is the reserved read-only runtime subtree",
				op, path),
			errs.C(errorClass, errs.ConditionFailed))
	}

	return nil
}

// batchNames validates a commit batch — no nil items, no unnamed items —
// and returns the trimmed names, index-aligned with the batch.
func batchNames(op string, dd []data.Data) ([]string, error) {
	names := make([]string, len(dd))

	for i, d := range dd {
		if d == nil {
			return nil,
				errs.New(
					errs.M("%s: a nil data item isn't allowed (index %d)",
						op, i),
					errs.C(errorClass, errs.EmptyNotAllowed))
		}

		name := strings.TrimSpace(d.Name())
		if name == "" {
			return nil,
				errs.New(
					errs.M("%s: a data item with an empty name isn't "+
						"allowed (index %d)", op, i),
					errs.C(errorClass, errs.EmptyNotAllowed))
		}

		names[i] = name
	}

	return names, nil
}
