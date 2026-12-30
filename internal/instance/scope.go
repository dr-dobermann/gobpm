package instance

import (
	"fmt"

	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/datastore"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	"github.com/dr-dobermann/gobpm/pkg/model/expression"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// datumErr classifies a runtime datum build failure at path (a commit path
// fails with an error, never panics).
func datumErr(what, name string, path scope.DataPath, err error) error {
	return errs.New(
		errs.M("couldn't build %s datum", what),
		errs.C(errorClass, errs.OperationFailed),
		errs.E(err),
		errs.D(observability.AttrDataName, name),
		errs.D(observability.AttrDataPath, string(path)))
}

// instanceScope owns an instance's data-plane wiring: the scope tree rooted at
// the process scope (plane), the root container data path commits target (root),
// and the read-only observe reader host observation reads through (reader). It
// groups the Instance's data-plane role into one value (ADR-010, §2.2), so
// instance.go carries neither the data-plane fields nor their setup. The
// runtime-variable supplier stays the Instance itself (RuntimeVar /
// RuntimeVarNames), passed into load, so instanceScope holds no back-reference
// to the Instance.
type instanceScope struct {
	plane      *scope.Scope
	reader     service.DataReader
	dataStores datastore.Registry
	// exprEngine is wired onto every frame this scope opens, so an association's
	// transformation or assignment can evaluate.
	exprEngine expression.Engine
	root       scope.DataPath
}

// load builds the data plane rooted under parentRoot and commits the process
// properties into the root container scope. Reads under the reserved RUNTIME
// subtree delegate to supplier (the Instance); processName names the instance's
// root scope segment; props are the process's declared properties.
func (sc *instanceScope) load(
	parentRoot scope.DataPath,
	processName string,
	props []*data.Property,
	dobjs []*dataobjects.DataObject,
	stores datastore.Registry,
	ee expression.Engine,
	supplier scope.RuntimeVarsSupplier,
) error {
	sc.dataStores = stores
	sc.exprEngine = ee

	root := parentRoot
	if root == scope.EmptyDataPath {
		root = scope.RootDataPath
	}

	var err error

	sc.root, err = root.Append(processName)
	if err != nil {
		return fmt.Errorf("couldn't create instance's scope data path: %w", err)
	}

	sc.plane, err = scope.New(sc.root, supplier)
	if err != nil {
		return fmt.Errorf("couldn't create instance's data plane: %w", err)
	}

	// Build the read-only root data reader once (it backs host observation via
	// the InstanceHandle, ADR-013, §2.1): an empty frame at the open root scope
	// reads live, so it sees the properties committed just below plus runtime
	// vars.
	reader, ferr := sc.openFrame("observe", "observe")
	if ferr != nil {
		return fmt.Errorf("couldn't build instance data reader: %w", ferr)
	}

	sc.reader = reader

	// Seed the process Properties and the Process-level Data Objects into the
	// root scope: a DataObject is a scope-resident named container (ADR-030,
	// §2.2), resolvable by name via the walk-up exactly like a Property.
	dd := make([]data.Data, 0, len(props)+len(dobjs))
	for _, p := range props {
		dd = append(dd, p)
	}

	for _, do := range dobjs {
		dd = append(dd, do)
	}

	// A birth-init commit is initial state, not a change — its changed-path set
	// is dropped, no DataChange facts (ADR-013, §2.10).
	_, err = sc.plane.Commit(sc.root, dd...)

	return err
}

// openFrame opens a fresh execution frame at the data plane's open root scope for
// track trackID and node nodeID. A root frame reads live (it sees committed
// process data plus runtime vars) — it backs the observe reader, the Complex
// gateway guard and the seeding of a born start; a node executes in a frame of its
// track's scope (openFrameAt). A transient frame is Discarded by its caller; the
// observe frame is kept for the instance's lifetime.
func (sc *instanceScope) openFrame(
	trackID, nodeID string,
) (*scope.Frame, error) {
	return sc.openFrameAt(trackID, nodeID, sc.plane.Root())
}

// openFrameAt opens an execution frame at a specific container scope — a
// track executing inside a sub-process resolves and commits at ITS scope
// (ADR-010, §2.1): reads walk child → parent, Put-produced locals land in the
// child scope and die with it at close.
func (sc *instanceScope) openFrameAt(
	trackID, nodeID string,
	at scope.DataPath,
) (*scope.Frame, error) {
	f, err := scope.NewFrame(trackID, nodeID, at, sc.plane)
	if err != nil {
		return nil, err
	}

	// wire the engine-global Data Store registry so a DataStoreReference
	// association resolves its store at read/write (ADR-030, §2.6), and the
	// expression engine an association's transformation or assignment evaluates
	// through (ADR-011, §2.4).
	f.SetDataStores(sc.dataStores)
	f.SetExpressionEngine(sc.exprEngine)

	return f, nil
}

// bindEventPayload binds the payload carried by a born-from-event start into the
// instance root scope: each item the fired event definition carries is committed
// as a Ready datum keyed by its item id (the msgflow.Bind shape, at root), so a
// downstream node reading that item observes the message payload (ADR-014,
// §2.2).
func (sc *instanceScope) bindEventPayload(eDef flow.EventDefinition) error {
	return sc.bindEventPayloadAt(sc.root, eDef)
}

// bindEventPayloadAt binds a fired event's payload into the scope at path — the
// generalization behind bindEventPayload (root) and the Event Sub-Process fire
// (the handler's enclosing scope, ADR-023, §2.10): the handler's inner nodes
// read the trigger's data by walking up from their own scope. An event with no
// items binds nothing.
func (sc *instanceScope) bindEventPayloadAt(
	path scope.DataPath,
	eDef flow.EventDefinition,
) error {
	items := eDef.GetItemsList()
	if len(items) == 0 {
		return nil
	}

	dd := make([]data.Data, 0, len(items))

	for _, item := range items {
		datum, err := data.ReadyParameter(item.ID(), item)
		if err != nil {
			return datumErr("event payload", item.ID(), path, err)
		}

		dd = append(dd, datum)
	}

	// Commit returns a self-classifying errs error (container/writable/name
	// checks); pass it through rather than re-wrapping at this internal seam. A
	// birth-init commit is initial state, not a change — its changed-path set is
	// dropped, no DataChange facts (ADR-013, §2.10).
	_, err := sc.plane.Commit(path, dd...)

	return err
}

// bindDataItemAt publishes a named datum at path as a Ready parameter that the
// scope — and its descendants, by walk-up — resolve by name. It is the
// mechanism a looped or Multi-Instance host uses to publish its per-pass data:
// the loopCounter, a Multi-Instance per-instance item, and the numberOf*
// runtime attributes (ADR-025, §2.9.2). Like the loop counter these are
// engine-maintained values, not modeled data changes, so the changed-path set
// is dropped and no DataChange facts are raised.
func (sc *instanceScope) bindDataItemAt(
	path scope.DataPath, name string, value any, itemOpts ...options.Option,
) error {
	return sc.bindValueAt(path, name, datumValue(value), itemOpts...)
}

// datumValue is the data.Value a datum is bound with: a clone of a value that is
// one already — inside a Variable no path could enter it — and a Variable around
// anything else.
func datumValue(value any) data.Value {
	if v, ok := value.(data.Value); ok && !data.IsNil(v) {
		return v.Clone()
	}

	return values.NewVariable(value)
}

// bindValueAt commits a data.Value verbatim as a named Ready datum at path, and nowhere
// else — the counterpart of bindDataItemAt for a value that is already a data.Value.
func (sc *instanceScope) bindValueAt(
	path scope.DataPath, name string, value data.Value, itemOpts ...options.Option,
) error {
	datum, err := data.ReadyValueParameter(name, value, itemOpts...)
	if err != nil {
		return datumErr("value", name, path, err)
	}

	_, err = sc.plane.Commit(path, datum)

	return err
}

// bindResultAt commits a value that an iterated activity in the scope at path has put
// together. It is a result of a step, so it goes where the results of that scope go.
func (sc *instanceScope) bindResultAt(
	path scope.DataPath, name string, value data.Value,
) error {
	datum, err := data.ReadyValueParameter(name, value)
	if err != nil {
		return datumErr("value", name, path, err)
	}

	_, err = sc.plane.CommitResults(path, datum)

	return err
}

// bindLoopCounterAt publishes the current 0-based Standard-Loop iteration
// ordinal as a `loopCounter` datum at path (ADR-025, §2.3), so the loop
// condition and the inner activity resolve it by name via scope walk-up.
func (sc *instanceScope) bindLoopCounterAt(
	path scope.DataPath, counter int,
) error {
	return sc.bindDataItemAt(path, data.LoopCounterName, counter)
}

// bindRootData commits the caller-resolved Call Activity inputs into the
// instance root scope at construction (ADR-023, §2.7): each datum becomes a
// Ready root datum a child node reads by name, the call contract's inputs. Like
// bindEventPayload it is a birth-init commit (initial state, no DataChange
// facts). The data crossed the call boundary already cloned (the isolation
// contract — no live sharing with the caller's scope).
func (sc *instanceScope) bindRootData(dd []data.Data) error {
	if len(dd) == 0 {
		return nil
	}

	_, err := sc.plane.Commit(sc.root, dd...)

	return err
}
