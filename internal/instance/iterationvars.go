package instance

import (
	"cmp"
	"context"
	"strconv"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// The engine's own iteration names, published beside BPMN's `loopCounter`
// (ADR-025, §2.9.2). They name what the standard has no word for, so they
// follow the engine's runtime-name convention rather than BPMN's spelling.
//
// All three are values of the EXECUTION: they differ per iteration of one
// activity, and N iterations can read them at the same moment. That is why
// they are bound to the execution (iterationValues) and never published at a flat
// RUNTIME name, which receives a name and nothing else and so could not say whose
// ordinal was asked for.
// The names themselves are declared in the model layer (pkg/model/data),
// which owns the data vocabulary and refuses a model that declares one of
// them. The runtime references those constants rather than repeating the
// strings, so the set that is PUBLISHED here and the set that is REFUSED
// there cannot drift apart.
const (
	// IterationNumber is the executing iteration's 0-based ordinal — the same
	// value as `loopCounter`, under the engine's own name.
	IterationNumber = data.IterationNumberName

	// IterationID is the executing iteration's derived identity (ADR-025,
	// §2.9.3): the enclosing scope path, the activity id and the ordinal.
	IterationID = data.IterationIDName

	// IterationMode is the shape being iterated — the record's own `kind`,
	// not a second vocabulary (iter_mirror.go).
	IterationMode = data.IterationModeName
)

// iterationIDOf derives an iteration's identity rather than minting one
// (ADR-025, §2.9.3). All three components already survive a checkpoint — the
// scope path is in the scope table, the activity id is in the graph, the
// ordinal is in the executor set — so the identity is stable across a
// restore with nothing stored for it, and a minted id would have added a
// field whose only job is to say what the other three already say.
func iterationIDOf(scopePath string, node flow.Node, ord int) string {
	id := ""
	if node != nil {
		id = node.ID()
	}

	return scopePath + "/" + id + "#" + strconv.Itoa(ord)
}

// iterationBindings are the engine-named values of iteration ord. An empty kind means that
// the caller does not iterate, and there are none.
func iterationBindings(
	scopePath, kind string, node flow.Node, ord int,
) []miBinding {
	if kind == "" {
		return nil
	}

	return []miBinding{
		{name: IterationNumber, value: ord},
		{name: IterationID, value: iterationIDOf(scopePath, node, ord)},
		{name: IterationMode, value: kind},
	}
}

// iterationCounts are the counts of a Multi-Instance (ADR-025, §2.9).
type iterationCounts struct {
	total      int
	active     int
	completed  int
	terminated int
}

// binds names the counts as BPMN does.
func (c iterationCounts) binds() []miBinding {
	return []miBinding{
		{name: data.NumberOfInstancesName, value: c.total},
		{name: data.NumberOfActiveInstancesName, value: c.active},
		{name: data.NumberOfCompletedInstancesName, value: c.completed},
		{name: data.NumberOfTerminatedInstancesName, value: c.terminated},
	}
}

// iterationValues are all values of iteration ord: its ordinal, the names of the engine,
// and for a Multi-Instance the counts and the element split off for it. st is nil for a
// Standard Loop, which has neither (ADR-025, §2.3).
//
// It is the only builder of them. The caller binds them to the iteration alone, into the
// frame of a leaf or the child scope of a composite, and never into the scope around the
// activity: whatever runs beside it reads there too (ADR-025, §2.9.2).
func iterationValues(
	ctx context.Context, st *miState, ord int,
	scopePath, kind string, node flow.Node,
) ([]miBinding, error) {
	binds := append(
		[]miBinding{{name: data.LoopCounterName, value: ord}},
		iterationBindings(scopePath, kind, node, ord)...)

	if st == nil {
		return binds, nil
	}

	binds = append(binds, st.counts.binds()...)

	if st.collection == nil {
		return binds, nil
	}

	elem, err := st.itemOf(ctx, ord)
	if err != nil {
		return nil, err
	}

	return append(binds, miBinding{
		name: st.inputItem, value: elem, itemID: st.inputItemID}), nil
}

// localData makes data out of binds. A message takes its value by the id of an item
// definition: the one that the model gives, or else the name (ADR-025, §2.9.2).
func localData(binds []miBinding) ([]data.Data, error) {
	out := make([]data.Data, 0, len(binds))

	for _, b := range binds {
		d, err := data.ReadyValueParameter(
			b.name, datumValue(b.value), foundation.WithID(cmp.Or(b.itemID, b.name)))
		if err != nil {
			return nil, err
		}

		out = append(out, d)
	}

	return out, nil
}

// iterationLocals are the values of iteration ord for the frame of a leaf.
func iterationLocals(
	ctx context.Context, st *miState, ord int,
	scopePath, kind string, node flow.Node,
) ([]data.Data, error) {
	binds, err := iterationValues(ctx, st, ord, scopePath, kind, node)
	if err != nil {
		return nil, err
	}

	return localData(binds)
}
