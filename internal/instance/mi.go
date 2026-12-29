package instance

import (
	"context"
	"encoding/json"
	"math"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// multiInstance is the runtime capability a Multi-Instance marker exposes (ADR-025, §2.4, §2.5,
// §2.6, §2.7, §2.8 and §2.9). Recognizing it by capability — not by a concrete type — keeps the
// runtime model-agnostic and, because the method set differs from standardLoop, makes the two
// detectors mutually exclusive.
type multiInstance interface {
	IsSequential() bool
	LoopCardinality() data.FormalExpression
	CompletionCondition() data.FormalExpression
	LoopDataInputRef() string
	LoopDataOutputRef() string
	InputDataItem() string
	InputItemDefinition() *data.ItemDefinition
	OutputDataItem() string
	Behavior() activities.MultiInstanceBehavior
	NoneBehaviorEvent() flow.EventDefinition
	OneBehaviorEvent() flow.EventDefinition
	ComplexBehavior() []*activities.ComplexBehaviorDefinition

	// Result is the declared reading of the iterations' results, nil for the
	// last-wins default (ADR-025, §2.6.1).
	Result() *activities.ResultStrategy
}

// multiInstanceOf reports the node's Multi-Instance characteristics, or nil when
// the node is not a Multi-Instance activity.
func multiInstanceOf(node flow.Node) multiInstance {
	lch, ok := node.(interface {
		LoopCharacteristics() activities.LoopCharacteristics
	})
	if !ok {
		return nil
	}

	mi, ok := lch.LoopCharacteristics().(multiInstance)
	if !ok {
		return nil
	}

	return mi
}

// miState is a Multi-Instance host's iteration state: the iteration count fixed
// at activation (ADR-025, §2.4), the input collection (nil for a
// cardinality-driven Multi-Instance), the per-instance item name, the private
// output staging collection assembled across iterations (nil when the activity
// assembles no output), the output ref/item names, and the running count of
// completed iterations. Owned by the host RUNNER goroutine (the decorator drives
// it off the loop, ADR-025, §2.12), with ONE deliberate cross-goroutine field:
// `staging` receives a per-pass `SetAt` from the loop (captureSequentialOutput,
// which must read a sequential composite's child scope before it closes) —
// fenced by the close of the drain channel and safe because only one pass is in
// flight (the publish read after the last drain). nil for a non-MI host.
type miState struct {
	collection        data.Collection
	staging           *values.Array[any]
	inputItem         string
	inputItemID       string // "" if the model gives the item no definition
	outputRef         string
	outputItem        string
	numberOfInstances int
	completed         int
}

// miBinding is one named per-pass datum a Multi-Instance publishes at the host
// scope for the body to resolve by name, or by the id of its item definition if the
// model gives one.
type miBinding struct {
	value  any
	name   string
	itemID string
}

// itemIDOf is the option that gives a datum the item definition id of the model, and none
// if the model gives no id (ADR-025, §2.6).
func itemIDOf(id string) []options.Option {
	if id == "" {
		return nil
	}

	return []options.Option{foundation.WithID(id)}
}

// miIterator is the iteration strategy for a Multi-Instance activity: the count
// is fixed once, and it splits the data in per iteration, publishes the output
// and evaluates the completion condition (ADR-025, §2.4, §2.6 and §2.7).
type miIterator struct {
	mi multiInstance
}

// kind names the shape this iterator drives, in the record's own vocabulary
// (iter_mirror.go) — the same answer iterDecorator.iterKind gives, so the
// value a model reads as ITERATION_MODE does not depend on which publication
// path bound it.
func (it miIterator) kind() string {
	if it.mi != nil && it.mi.IsSequential() {
		return iterKindMISequential
	}

	return iterKindMIParallel
}

// captureSequentialOutput reads a draining sequential-MI iteration's output item
// from its child scope into the private staging collection (ADR-025, §2.6), keyed
// by the iteration ordinal — the one loop-side step of the off-loop decorator, run
// from completeScope before the child scope closes. A no-op for a non-MI scope or
// a Multi-Instance that assembles no output. Runs on the loop goroutine.
func (ls *loopState) captureSequentialOutput(
	ctx context.Context, entry *scopeEntry, childPath scope.DataPath, early bool,
) error {
	st := entry.host.miState
	if st == nil || st.staging == nil {
		return nil
	}

	// a FANNED-OUT iteration stages through its own cell (captureIterationOutput
	// → the decorator's positional slot), never through the host's pass counter:
	// that counter stands still for the whole fan-out, so every iteration would
	// write slot 0 and the last one to drain would win.
	if entry.instance {
		return nil
	}

	d, err := ls.inst.sc.plane.GetData(childPath, st.outputItem)
	if err != nil {
		if early {
			return st.staging.SetAtT(entry.host.loopCounterSnap(), nil)
		}

		return err
	}

	return st.staging.SetAt(ctx, entry.host.loopCounterSnap(), iterationResult(ctx, d.Value()))
}

// iterationResult is what an iteration's output is collected as: the payload of a
// scalar, and a clone of a record, a list or a map (ADR-011, §2.9.8). A
// composite value stays navigable that way, and the checkpoint can store it.
func iterationResult(ctx context.Context, v data.Value) any {
	if data.IsComposite(v) {
		return v.Clone()
	}

	return v.Get(ctx)
}

// evalCompletion evaluates the boolean completionCondition at the host scope
// (where the runtime attributes are published). A non-boolean result is a modeling
// error surfaced to the caller.
func (it miIterator) evalCompletion(
	ctx context.Context, host *track, node flow.Node,
) (bool, error) {
	return host.evalBoolAtHost(
		ctx, "completionCondition", node.ID(), it.mi.CompletionCondition())
}

// evalBoolAtHost evaluates a boolean expression against a transient frame at the
// host scope (where the attributes of ADR-025, §2.9 are published) — the shape
// shared by the completionCondition and a Complex behavior condition. `what` names
// the expression in a non-boolean error; a non-boolean result is a modeling error.
func (t *track) evalBoolAtHost(
	ctx context.Context, what, nodeID string, expr data.FormalExpression,
) (bool, error) {
	frame, err := t.instance.sc.openFrameAt(what, nodeID, t.scopePath)
	if err != nil {
		return false, err
	}
	defer frame.Discard()

	res, err := t.instance.ExpressionEngine().Evaluate(
		ctx, expr, newExecEnv(t.instance, frame, nil))
	if err != nil {
		return false, err
	}

	b, ok := res.Get(ctx).(bool)
	if !ok {
		return false, errs.New(
			errs.M("Multi-Instance %s evaluated to a non-boolean value", what),
			errs.C(errorClass, errs.TypeCastingError),
			errs.D(observability.AttrNodeID, nodeID))
	}

	return b, nil
}

// publishOutput commits the staged output collection at the host scope under the
// loopDataOutputRef name — the single visibility barrier that makes the assembled
// result readable only once every iteration has contributed. A no-op when the
// activity assembles no output.
func (it miIterator) publishOutput(host *track) error {
	st := host.miState
	if st.staging == nil {
		return nil
	}

	return host.instance.sc.bindValueAt(
		host.scopePath, st.outputRef, st.staging)
}

// cardinalityCount reads an iteration count from what an expression engine
// actually returns. A bare `.(int)` assertion isn't enough: the lite
// evaluator, the language every IMPORTED expression carries, unifies all
// numerics to float64 (ADR-032, §2.3), so a BPMN loopCardinality would never
// activate. An integral float64 is a count; a fractional one is not.
func cardinalityCount(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true

	case float64:
		// Bounds before the cast: ±Inf and any float64 beyond the int
		// range pass the Trunc identity, and Go leaves an out-of-range
		// float→int conversion implementation-dependent. Strict `<` on
		// the upper bound — the MaxInt constant rounds UP to 2^63 as a
		// float64, itself out of range; MinInt (-2^63) is exact.
		if n == math.Trunc(n) && n >= math.MinInt && n < math.MaxInt {
			return int(n), true
		}
	}

	return 0, false
}

// resolveActivation computes the iteration count once (ADR-025, §2.4): the integer
// loopCardinality expression when present, otherwise the size of the
// loopDataInputRef collection. The collection is returned (nil for a
// cardinality-driven Multi-Instance) so the per-instance item split reuses it
// without a second lookup.
func (it miIterator) resolveActivation(
	ctx context.Context, host *track, node flow.Node,
) (int, data.Collection, error) {
	if expr := it.mi.LoopCardinality(); expr != nil {
		frame, err := host.instance.sc.openFrameAt(
			"mi-card", node.ID(), host.scopePath)
		if err != nil {
			return 0, nil, err
		}
		defer frame.Discard()

		res, err := host.instance.ExpressionEngine().Evaluate(
			ctx, expr, newExecEnv(host.instance, frame, nil))
		if err != nil {
			return 0, nil, err
		}

		n, ok := cardinalityCount(res.Get(ctx))
		if !ok {
			return 0, nil, errs.New(
				errs.M("Multi-Instance cardinality evaluated to a "+
					"non-integer value"),
				errs.C(errorClass, errs.TypeCastingError),
				errs.D(observability.AttrNodeID, node.ID()))
		}

		return n, nil, nil
	}

	d, err := host.instance.sc.plane.GetData(
		host.scopePath, it.mi.LoopDataInputRef())
	if err != nil {
		return 0, nil, err
	}

	col, ok := d.Value().(data.Collection)
	if !ok {
		return 0, nil, errs.New(
			errs.M("Multi-Instance loopDataInputRef %q is not a collection",
				it.mi.LoopDataInputRef()),
			errs.C(errorClass, errs.TypeCastingError))
	}

	return col.Count(), col, nil
}

// bindIteration publishes iteration i's per-pass data at the host (enclosing)
// scope, where the body resolves it by name via walk-up: the 0-based
// loopCounter, the runtime attributes of ADR-025, §2.9, and — when the
// Multi-Instance is collection-driven — the per-iteration item split from
// element i (ADR-025, §2.6). Binding at the enclosing scope is safe for a
// sequential Multi-Instance (one instance runs at a time, each pass rebinds
// before opening) and mirrors the loopCounter and the Event-Sub-Process payload
// precedent.
func (it miIterator) bindIteration(
	ctx context.Context, host *track, i int,
) error {
	st := host.miState

	binds := []miBinding{
		{name: data.LoopCounterName, value: i},
		{name: data.NumberOfInstancesName, value: st.numberOfInstances},
		{name: data.NumberOfActiveInstancesName, value: 1},
		{name: data.NumberOfCompletedInstancesName, value: st.completed},
	}

	// the engine's own names for this execution, from the one builder every
	// publication path shares (iterationvars.go). Bound here rather than
	// frame-local because this path binds at the activity's own scope, where
	// a composite iteration's body reads them by walk-up.
	binds = append(binds, iterationBindings(
		host.scopePath.String(), it.kind(), host.currentStep().node, i)...)

	if st.collection != nil {
		elem, err := st.collection.GetAt(ctx, i)
		if err != nil {
			return err
		}

		binds = append(binds, miBinding{
			name: st.inputItem, value: elem, itemID: st.inputItemID,
		})
	}

	for _, b := range binds {
		if err := host.instance.sc.bindDataItemAt(
			host.scopePath, b.name, b.value, itemIDOf(b.itemID)...); err != nil {
			return err
		}
	}

	return nil
}

// prepareIteration resolves the activation, builds the host's miState
// (staging included) and applies a restored seed (ADR-033, §2.10): the
// recorded N is the frozen activation count (ADR-025, §2.4) — the cardinality
// expression must not re-resolve to a different bound after the restart — and
// the recorded staging returns the completed iterations' outputs. It returns
// the frozen iteration count and the first iteration to launch.
//
// It serves both kinds a leaf decorator drives: a sequential iteration
// resumes AT the returned ordinal, a parallel one reads it as the count
// already behind it and launches the rest.
func (t *track) prepareIteration(
	ctx context.Context, it miIterator, mi multiInstance, step *stepInfo,
) (int, int, error) {
	n, col, err := it.resolveActivation(ctx, t, step.node)
	if err != nil {
		return 0, 0, err
	}

	seed := t.miSeed
	t.miSeed = nil

	if seed != nil && seed.N > 0 {
		n = seed.N

		if col != nil && col.Count() < n {
			return 0, 0, errs.New(
				errs.M("restored Multi-Instance %q: the input collection "+
					"holds %d items, the recorded activation froze %d",
					step.node.ID(), col.Count(), n),
				errs.C(errorClass, errs.InvalidState))
		}
	}

	itemID := ""
	if def := mi.InputItemDefinition(); def != nil {
		itemID = def.ID()
	}

	t.miState = &miState{
		inputItemID:       itemID,
		collection:        col,
		inputItem:         mi.InputDataItem(),
		outputRef:         mi.LoopDataOutputRef(),
		outputItem:        mi.OutputDataItem(),
		numberOfInstances: n,
	}

	// an output-assembling Multi-Instance stages each instance's item privately and
	// publishes the collection once, at completion (the visibility barrier).
	if t.miState.outputRef != "" {
		t.miState.staging = values.NewArray[any]()

		if seed != nil && seed.Staging != nil {
			t.miState.staging, err = seedStaging(ctx, seed.Staging)
			if err != nil {
				return 0, 0, err
			}
		}
	}

	if seed == nil || n <= 0 {
		return n, 0, nil
	}

	start, err := t.seedSequentialStart(ctx, it, mi, step, seed, n)
	if err != nil {
		return 0, 0, err
	}

	return n, start, nil
}

// seedSequentialStart applies a restored position (ADR-033, §2.10): the
// completed count stands, and the iteration's stop verdict is the recorded
// one — or, when the capture predates the runner's note, the SAME predicate
// re-evaluated over the restored data and the recorded counters
// (deterministic, so never "backwards"). It returns the first pass to launch:
// n when the iteration already stopped.
func (t *track) seedSequentialStart(
	ctx context.Context, it miIterator, mi multiInstance,
	step *stepInfo, seed *checkpoint.MIRecord, n int,
) (int, error) {
	start := seed.Completed
	t.miState.completed = start

	if start <= 0 || start >= n {
		return start, nil
	}

	stop := seed.ConditionMet

	if !stop && mi.CompletionCondition() != nil {
		// nothing is running while the restored condition is evaluated —
		// this is between passes for a sequential activity and before the
		// fan-out for a parallel one.
		if err := t.bindMICounters(n, 0, start, 0); err != nil {
			return 0, err
		}

		met, err := it.evalCompletion(ctx, t, step.node)
		if err != nil {
			return 0, err
		}

		stop = met
	}

	if stop {
		return n, nil // completed passes stand; no further launches
	}

	return start, nil
}

// seedStaging decodes recorded results into a new collection, each at its
// recorded position. A parallel activity has recorded a place for each iteration, and
// one without a result stays empty; a sequential one appends behind the recorded.
func seedStaging(
	ctx context.Context, raw json.RawMessage,
) (*values.Array[any], error) {
	v, err := checkpoint.DecodeValue(ctx, raw)
	if err != nil {
		return nil, err
	}

	col, ok := v.(data.Collection)
	if !ok {
		return nil, errs.New(
			errs.M("restored Multi-Instance staging isn't a collection"),
			errs.C(errorClass, errs.InvalidState))
	}

	staging := values.NewArray[any](make([]any, col.Count())...)

	for i, el := range col.GetAll(ctx) {
		// a recorded hole (a parallel slot not yet filled, or canceled):
		// the pre-sized slot is already nil — skip, SetAt refuses nil.
		if el == nil {
			continue
		}

		// the codec wraps scalars in canonical values; the live staging
		// holds what iterationResult gives — unwrap the same way, so the
		// published output stays uniform.
		if v, ok := el.(data.Value); ok {
			el = iterationResult(ctx, v)
		}

		if err := staging.SetAt(ctx, i, el); err != nil {
			return nil, err
		}
	}

	return staging, nil
}

// fansOut reports whether a node runs its iterations CONCURRENTLY — a
// parallel Multi-Instance, the one shape whose iterations get scopes of
// their own (`sp-<id>-<ord>`) rather than one scope reused pass by pass.
func fansOut(node flow.Node) bool {
	mi := multiInstanceOf(node)

	return mi != nil && !mi.IsSequential()
}

// drivesOwnIteration reports whether an activity, leaf or composite, has an
// iteration decorator, which drives its iterations off the loop (ADR-025, §2.12):
// a loopDecorator for a Standard Loop, an iterDecorator for ANY Multi-Instance —
// sequential (await-each) or parallel (fan-out-then-await-all). A plain activity
// has none.
func drivesOwnIteration(node flow.Node) bool {
	if standardLoopOf(node) != nil {
		return true
	}

	return multiInstanceOf(node) != nil
}

// bindMICounters publishes the runtime attributes at the host scope off the
// loop: the frozen iteration count, and the running / completed / terminated
// counts. A mutex-safe plane write, like the sequential path's off-loop
// binds.
//
// active is STATED by the caller rather than derived here, because the two
// iteration kinds cannot share one derivation. The attribute is what is
// CURRENTLY ACTIVE, capped at 1 for a sequential activity, while the standard
// also requires the three counts to sum to n — clauses a sequential activity
// cannot satisfy at once, since its not-yet-started iterations belong to no
// category (ADR-025, §2.9).
//
// A PARALLEL caller passes `n − completed − terminated`: every iteration
// exists from activation, so what is outstanding is what is running and both
// clauses hold. A SEQUENTIAL caller passes what is actually running — 1
// during a pass (bindIteration), 0 between passes and at the end — which
// honors the cap and makes the sum exact at every terminal state. The one
// exception is seedSequentialStart, which passes 0 for both kinds, because
// nothing runs while the restored condition is evaluated.
//
// Deriving it here would publish BOTH readings within one pass: bindIteration
// sets 1, and this function would then set n − completed, so a behavior event
// thrown between the two would carry whichever came last.
func (t *track) bindMICounters(n, active, completed, terminated int) error {
	binds := []miBinding{
		{name: data.NumberOfInstancesName, value: n},
		{name: data.NumberOfActiveInstancesName, value: active},
		{name: data.NumberOfCompletedInstancesName, value: completed},
		{name: data.NumberOfTerminatedInstancesName, value: terminated},
	}

	for _, b := range binds {
		if err := t.instance.sc.bindDataItemAt(
			t.scopePath, b.name, b.value); err != nil {
			return err
		}
	}

	return nil
}
