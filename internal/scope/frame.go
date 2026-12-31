package scope

import (
	"context"
	"strings"

	"github.com/dr-dobermann/gobpm/pkg/datastore"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/expression"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// frameState tracks the frame lifecycle: open → committed | discarded.
type frameState uint8

const (
	frameOpen frameState = iota
	frameCommitted
	frameDiscarded
)

// Frame is the working set of one node execution by one track (ADR-010,
// §2.3): per-execution parameter and property instances, frame-first lookup
// with container walk-up, and an all-or-nothing commit.
//
// A frame is owned by exactly one execution — it is NOT safe for concurrent
// use; cross-track serialization happens in the Scope, never in frames.
type Frame struct {
	stores datastore.Registry
	// exprEngine evaluates an association's transformation or assignment
	// (ADR-011, §2.4); nil on a transient frame, where an expression-bearing
	// association fails fast.
	exprEngine expression.Engine
	plane      *Scope
	inputs     *group[*data.Parameter]
	outputs    *group[*data.Parameter]
	// props are the node's properties, and bound is what BindLocal has given. A property
	// comes before a bound datum of the same name or the same item definition.
	props *group[data.Data]
	bound *group[data.Data]
	puts  *group[data.Data]
	// received is THIS delivery's payload item, staged by the receiving
	// execution at delivery and bound by a catch node's UploadData (ADR-006,
	// §2.9.1) — per-frame, so concurrent deliveries can never observe each
	// other's payloads.
	received *data.ItemDefinition
	// delivery is what this execution has received, the item included.
	delivery  flow.EventDefinition
	at        DataPath
	trackID   string
	nodeID    string
	movements []DataMovement
	state     frameState
	// produced says that the node is over and its outputs can be read (ShowOutputs).
	produced bool
}

// ShowOutputs makes the filled outputs and the puts the first source of the frame. It is called when the
// node is over and its outputs are filled, before the commit: what reads the frame from then
// on, the result of an iteration and the key of that result, asks for what the node has
// produced (ADR-025, §2.6.1).
func (f *Frame) ShowOutputs() { f.produced = true }

// SetReceived stages the delivery's captured payload item on the frame
// (ADR-006, §2.9.1); nil clears.
func (f *Frame) SetReceived(item *data.ItemDefinition) { f.received = item }

// Received returns the delivery payload staged on the frame, nil when
// this execution carries none.
func (f *Frame) Received() *data.ItemDefinition { return f.received }

// SetDelivery stages the definition that was delivered to this execution
// (ADR-006, §2.9.1); nil clears.
func (f *Frame) SetDelivery(eDef flow.EventDefinition) { f.delivery = eDef }

// Delivery returns the definition staged on the frame, nil when nothing was
// delivered to this execution.
func (f *Frame) Delivery() flow.EventDefinition { return f.delivery }

// DataMovement records one value moving through a task's data associations for
// observability (ADR-013, §2.6): the reroute notes each Data Object or Data
// Store read/write on the frame, and the track reports them as KindDataObject /
// KindDataStore facts after the node's data phases. Names only — never the moved
// value (the masking rule).
type DataMovement struct {
	Name        string // item name: the Data Object scope name or Data Store key
	StoreRef    string // the resolved dataStoreRef (engine Data Store only)
	EngineStore bool   // engine Data Store (true) vs per-instance Data Object
	Write       bool   // value written out (true) vs value read in (false)
}

// RecordDataMovement notes a Data Object / Data Store read or write for
// observability. engineStore distinguishes the engine-global Data Store from a
// per-instance Data Object; write distinguishes an outbound (Node → data) from
// an inbound (data → Node) movement. storeRef is empty for a Data Object.
func (f *Frame) RecordDataMovement(engineStore, write bool, name, storeRef string) {
	f.movements = append(f.movements, DataMovement{
		Name:        name,
		StoreRef:    storeRef,
		EngineStore: engineStore,
		Write:       write,
	})
}

// DataMovements returns the Data Object / Data Store movements recorded on the
// frame during its data phases, in occurrence order.
func (f *Frame) DataMovements() []DataMovement {
	return f.movements
}

// SetDataStores wires the engine-global Data Store registry the frame's node
// reaches through a DataStoreReference association (ADR-030, §2.5). The
// instance sets it on every execution frame; a transient evaluation frame
// leaves it nil.
func (f *Frame) SetDataStores(stores datastore.Registry) {
	f.stores = stores
}

// DataStores returns the engine-global Data Store registry wired on the frame
// (nil for a transient evaluation frame).
func (f *Frame) DataStores() datastore.Registry {
	return f.stores
}

// SetExpressionEngine wires the engine an association's transformation or
// assignment evaluates through (ADR-011, §2.4). Wired beside the Data Store
// registry and for the same reason: both are engine-global seams the model
// layer reaches only through the frame.
func (f *Frame) SetExpressionEngine(ee expression.Engine) {
	f.exprEngine = ee
}

// ExpressionEngine returns the expression engine wired on the frame (nil for
// a transient evaluation frame).
func (f *Frame) ExpressionEngine() expression.Engine {
	return f.exprEngine
}

// NewFrame creates the execution frame of node nodeID executed by track
// trackID, attached to the open container scope at.
func NewFrame(
	trackID, nodeID string,
	at DataPath,
	p *Scope,
) (*Frame, error) {
	trackID = strings.TrimSpace(trackID)
	nodeID = strings.TrimSpace(nodeID)

	if trackID == "" || nodeID == "" {
		return nil,
			errs.New(
				errs.M("NewFrame: empty track id or node id isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if p == nil {
		return nil,
			errs.New(
				errs.M("NewFrame: a nil Scope isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if err := p.checkContained("NewFrame", at); err != nil {
		return nil, err
	}

	if !p.opened(at) {
		return nil,
			errs.New(
				errs.M("NewFrame: container scope %q isn't open", at),
				errs.C(errorClass, errs.ObjectNotFound))
	}

	return &Frame{
		plane:   p,
		inputs:  newGroup[*data.Parameter](),
		outputs: newGroup[*data.Parameter](),
		props:   newGroup[data.Data](),
		bound:   newGroup[data.Data](),
		puts:    newGroup[data.Data](),
		at:      at,
		trackID: trackID,
		nodeID:  nodeID,
	}, nil
}

// TrackID returns the id of the track owning the frame.
func (f *Frame) TrackID() string {
	return f.trackID
}

// NodeID returns the id of the node the frame belongs to.
func (f *Frame) NodeID() string {
	return f.nodeID
}

// InstantiateInputs builds the frame's input parameter instances from the
// node's immutable input definitions. The definitions stay untouched — the
// instance shares the definition's identity (ids) but carries its own value.
func (f *Frame) InstantiateInputs(defs []*data.Parameter) error {
	return f.instantiateParams("InstantiateInputs", defs, f.inputs)
}

// InstantiateOutputs builds the frame's output parameter instances from the
// node's immutable output definitions.
func (f *Frame) InstantiateOutputs(defs []*data.Parameter) error {
	return f.instantiateParams("InstantiateOutputs", defs, f.outputs)
}

// LoadProperties builds the frame's property instances from the node's
// property definitions. Properties are execution-local (ADR-010, §2.1): they
// are readable through the frame and die with it — they are never committed
// to the container scope.
func (f *Frame) LoadProperties(defs []*data.Property) error {
	if err := f.checkOpen("LoadProperties"); err != nil {
		return err
	}

	for i, def := range defs {
		if def == nil {
			return errs.New(
				errs.M("LoadProperties: a nil property isn't allowed "+
					"(index %d)", i),
				errs.C(errorClass, errs.EmptyNotAllowed))
		}

		inst, err := instantiate(def.Name(), &def.ItemAwareElement)
		if err != nil {
			return errs.New(
				errs.M("LoadProperties: couldn't instantiate property %q",
					def.Name()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		f.props.set(def.Name(), inst)
	}

	return nil
}

// BindLocal stores per-execution data in the frame. It resolves frame-first
// like a property and is NEVER committed — Commit flushes outputs and puts
// only — so what it binds dies with the execution.
//
// It is how ONE instance of an iterated activity carries its own data (the
// 0-based loopCounter, the split input item) when the instances share a
// container scope: binding those at the scope is safe only while one
// instance runs at a time, and N concurrent instances would overwrite each
// other's. The frame is the isolation (ADR-025, §2.2), and this is the
// door into it.
//
// A repeated name overwrites, as Put does within one execution. The node's
// own properties come first in a lookup, so a node declaring a property
// named for the iteration's own data shadows it — the same collision a
// scope-level bind has always had.
func (f *Frame) BindLocal(dd ...data.Data) error {
	if err := f.checkOpen("BindLocal"); err != nil {
		return err
	}

	names, err := batchNames("BindLocal", dd)
	if err != nil {
		return err
	}

	for i, d := range dd {
		f.bound.set(names[i], d)
	}

	return nil
}

// Inputs returns the frame's input parameter instances.
func (f *Frame) Inputs() []*data.Parameter {
	return f.inputs.list()
}

// Outputs returns the frame's output parameter instances.
func (f *Frame) Outputs() []*data.Parameter {
	return f.outputs.list()
}

// Put stores node-produced values in the frame. Puts are committed to the
// container scope together with the outputs. A repeated name overwrites the
// previous value (last write wins within one execution).
func (f *Frame) Put(dd ...data.Data) error {
	if err := f.checkOpen("Put"); err != nil {
		return err
	}

	names, err := batchNames("Put", dd)
	if err != nil {
		return err
	}

	for i, d := range dd {
		f.puts.set(names[i], d)
	}

	return nil
}

// GetData resolves name. A path-qualified name ("SOURCE/addr") is dispatched
// to the named source with no container traversal (ADR-010, §2.7). A plain
// name resolves frame-first — inputs, properties, puts (outputs are write
// targets, not sources — see lookup) — and then walks the container scopes
// from the frame's attachment point up to the plane's root.
func (f *Frame) GetData(name string) (data.Data, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil,
			errs.New(
				errs.M("GetData: an empty data name isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// A path-qualified name splits on the FIRST PathSeparator: the leading
	// segment selects a named source and the remainder is the provider's own
	// address (dispatched verbatim, no container traversal). A plain name (no
	// separator) resolves against the default scope below.
	if source, addr, ok := strings.Cut(name, PathSeparator); ok {
		return f.plane.GetSource(source, addr)
	}

	// A structural name ("order.items[0].price") resolves its head against the
	// default scope, then walks the remaining steps into that value (ADR-011,
	// §2.9.2). A plain name has no steps and resolveHead returns it as
	// today — the default-scope path is byte-identical to before.
	return data.ResolvePath(context.Background(), name, f.resolveHead)
}

// GetOwn resolves name as GetData does, but only among the data of the frame itself: the
// scopes around it aren't asked, because a value there may be the work of another
// execution (ADR-025, §2.6.1).
func (f *Frame) GetOwn(name string) (data.Data, error) {
	return data.ResolvePath(context.Background(), strings.TrimSpace(name),
		func(head string) (data.Data, error) {
			if d, ok := f.lookup(func(d data.Data) bool {
				return d.Name() == head
			}); ok {
				return d, nil
			}

			return nil, errs.New(
				errs.M("GetOwn: the frame of node %q has no data %q of its own",
					f.nodeID, head),
				errs.C(errorClass, errs.ObjectNotFound))
		})
}

// resolveHead resolves a plain data name against the default scope: frame-first
// (inputs, properties, puts), then the container scopes from the frame's
// attachment point up to the plane's root.
func (f *Frame) resolveHead(name string) (data.Data, error) {
	if d, ok := f.lookup(func(d data.Data) bool {
		return d.Name() == name
	}); ok {
		return d, nil
	}

	return f.plane.GetData(f.at, name)
}

// GetSources lists the data plane's named-source segments.
func (f *Frame) GetSources() []string {
	return f.plane.GetSources()
}

// List enumerates variable names. An empty path lists the default-scope names
// the execution sees (its attachment point parent-ward to the root); a source
// segment returns that provider's names.
func (f *Frame) List(path string) ([]string, error) {
	path = strings.TrimSpace(path)
	if path != "" {
		return f.plane.List(path)
	}

	return f.plane.namesFrom(f.at), nil
}

// GetDataByID resolves an ItemDefinition id frame-first and then through
// the container scopes from the frame's attachment point.
func (f *Frame) GetDataByID(id string) (data.Data, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil,
			errs.New(
				errs.M("GetDataByID: an empty ItemDefinition id isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if d, ok := f.lookup(func(d data.Data) bool {
		idef := d.ItemDefinition()

		return idef != nil && idef.ID() == id
	}); ok {
		return d, nil
	}

	return f.plane.GetDataByID(f.at, id)
}

// Commit flushes the frame's outputs and puts into the container scope as one
// atomic Scope batch and seals the frame. A frame commits at most once and
// never after Discard (ADR-010, §2.3). It returns the scope's committed
// changed-path set (ADR-011, §2.9.4) — the activity-boundary change signal
// its track caller turns into DataChange facts.
func (f *Frame) Commit() ([]data.Change, error) {
	if err := f.checkOpen("Commit"); err != nil {
		return nil, err
	}

	batch := make([]data.Data, 0, len(f.outputs.names)+len(f.puts.names))

	for _, o := range f.outputs.list() {
		batch = append(batch, o)
	}

	batch = append(batch, f.puts.list()...)

	changes, err := f.plane.Commit(f.at, batch...)
	if err != nil {
		return nil, errs.New(
			errs.M("Commit: frame of node %q on track %q failed to commit",
				f.nodeID, f.trackID),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	f.state = frameCommitted

	return changes, nil
}

// Discard seals the frame leaving the container scope untouched — the
// failure-path contract: a failed execution commits nothing (ADR-010, §2.3).
// Discard is idempotent and is a no-op on an already-sealed frame, so it is
// safe to defer unconditionally.
func (f *Frame) Discard() {
	if f.state == frameOpen {
		f.state = frameDiscarded
	}
}

// lookup searches the frame's own groups in resolution order: inputs,
// properties, what BindLocal has given, puts, and each group in the order of its
// declaration (ADR-010, §2.1). OUTPUTS are deliberately excluded — an output instance
// is a write target, and resolving it would let a not-yet-filled output
// shadow the data meant to fill it (the producer stage looks the fill value
// up by the output's own ItemDefinition id). After ShowOutputs that stage is over, and what the
// node has produced comes first: the filled outputs, then the puts.
func (f *Frame) lookup(finder dataFinder) (data.Data, bool) {
	own := func(d data.Data) bool { return finder(d) }

	if f.produced {
		ready := func(p *data.Parameter) bool {
			return p.State().Name() == data.ReadyDataState.Name() && finder(p)
		}

		if out, ok := f.outputs.find(ready); ok {
			return out, true
		}

		if pt, ok := f.puts.find(own); ok {
			return pt, true
		}
	}

	if in, ok := f.inputs.find(
		func(p *data.Parameter) bool { return finder(p) }); ok {
		return in, true
	}

	for _, g := range []*group[data.Data]{f.props, f.bound, f.puts} {
		if d, ok := g.find(own); ok {
			return d, true
		}
	}

	return nil, false
}

// checkOpen guards mutating operations on a sealed frame.
func (f *Frame) checkOpen(op string) error {
	if f.state != frameOpen {
		return errs.New(
			errs.M("%s: the frame of node %q on track %q is sealed",
				op, f.nodeID, f.trackID),
			errs.C(errorClass, errs.InvalidState))
	}

	return nil
}

// instantiateParams builds per-frame parameter instances from definitions
// into dst, rejecting nils and duplicate names.
func (f *Frame) instantiateParams(
	op string,
	defs []*data.Parameter,
	dst *group[*data.Parameter],
) error {
	if err := f.checkOpen(op); err != nil {
		return err
	}

	for i, def := range defs {
		if def == nil {
			return errs.New(
				errs.M("%s: a nil parameter isn't allowed (index %d)", op, i),
				errs.C(errorClass, errs.EmptyNotAllowed))
		}

		if dst.has(def.Name()) {
			return errs.New(
				errs.M("%s: duplicate parameter name %q", op, def.Name()),
				errs.C(errorClass, errs.DuplicateObject))
		}

		inst, err := instantiate(def.Name(), &def.ItemAwareElement)
		if err != nil {
			return errs.New(
				errs.M("%s: couldn't instantiate parameter %q",
					op, def.Name()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		dst.set(def.Name(), inst)
	}

	return nil
}

// instantiate builds a fresh per-frame instance of a definition: same
// identity (element and ItemDefinition ids), independent value (the clobber
// surface of shared in-place mutation ends here).
func instantiate(
	name string,
	src *data.ItemAwareElement,
) (*data.Parameter, error) {
	iae, err := src.Clone()
	if err != nil {
		return nil, err
	}

	return data.NewParameter(name, iae)
}
