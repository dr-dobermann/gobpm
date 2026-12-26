package activities

import (
	"context"
	"errors"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/artifacts"
	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	datastores "github.com/dr-dobermann/gobpm/pkg/model/data_stores"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/lanes"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// SubProcess is the embedded Sub-Process (ADR-023 §2.2): an activity in
// its parent's graph AND the container of its own inner graph. Its inner
// flow is seeded when the host token arrives (the §2.3 validated shapes:
// a unique None Start Event, or every flow-less inner activity/gateway);
// it completes when its scope drains (BPMN §13.3.4). Inner elements are
// added exactly like a process's (Add + flow.Link — the same-container
// rule confines inner flows to this container).
type SubProcess struct {
	flow.ElementsContainer
	// dataObjects are the SubProcess-level Data Objects (§10.4.1, SRD-063
	// FR-4): scope-resident named containers seeded into the SubProcess's child
	// scope when it opens and disposed when it closes. Kept out of the
	// ElementsContainer (which holds only nodes and flows) and name-keyed, like a
	// Process's Data Objects.
	dataObjects map[string]*dataobjects.DataObject

	// laneSets are the Sub-Process-level lane sets — carried, never executed
	// (SRD-076). Ordered, since lane names are optional and order is visible.
	laneSets []*lanes.LaneSet
	// artifacts are the Sub-Process-level artifacts — carried, never executed
	// (ADR-039). Ordered: artifacts have no name, and declaration order is
	// what a round-trip reproduces.
	artifacts []artifacts.Artifact
	// dataStoreRefs are the SubProcess-level Data Store References (SRD-068
	// FR-3): flow-scope handles to engine-global stores. Not seeded into scope
	// (their data lives in the engine registry) — kept for containment only.
	dataStoreRefs map[string]*datastores.DataStoreReference
	// adHoc marks an Ad-Hoc Sub-Process (BPMN §13.3.5, ADR-035 v.1) and holds
	// its routing configuration: nil on every other variant. Its inner
	// activities carry no fixed order — the Router replaces sequence-flow
	// succession inside the container. Mutually exclusive with triggered and
	// tx.
	adHoc *adHocSpec
	// tx holds the transaction characteristics (BPMN §10.7, ADR-028 §2.1):
	// plain Sub-Process semantics plus the Cancel abort, with the abort method
	// and coordination protocol the document stated. nil on every other
	// variant. Immutable configuration shared by clones, like adHoc.
	tx *TransactionCharacteristics
	activity
	// triggered marks an Event Sub-Process (triggeredByEvent, BPMN §13.5.4):
	// a scope-armed handler entered by its triggered start, not a token
	// (ADR-023 v.2 §2.10, SRD-052). A plain (embedded) Sub-Process leaves it
	// false and keeps the §2.3 None-start / flow-less shape.
	triggered bool
}

// NewSubProcess creates an empty embedded Sub-Process. Inner elements are
// added afterwards via Add; the shape rules are enforced by Validate at
// process validation (registration), not at construction — a container is
// legitimately built element by element. WithTriggeredByEvent makes it an
// Event Sub-Process instead.
func NewSubProcess(
	name string,
	opts ...options.Option,
) (*SubProcess, error) {
	if err := options.CheckNil("activities.NewSubProcess", opts...); err != nil {
		return nil, err
	}

	cfg := subProcessConfig{}
	actOpts := make([]options.Option, 0, len(opts))

	for _, o := range opts {
		switch opt := o.(type) {
		case SubProcessOption:
			if err := opt(&cfg); err != nil {
				return nil, err
			}

		case lanes.LaneSetOption: // *subProcessConfig implements lanes.LaneSetAdder
			if err := opt(&cfg); err != nil {
				return nil, err
			}

		default:
			actOpts = append(actOpts, o)
		}
	}

	if cfg.triggered && cfg.tx != nil {
		return nil, errs.New(
			errs.M("NewSubProcess: WithTransaction and WithTriggeredByEvent are "+
				"mutually exclusive — an Event Sub-Process handler is not a "+
				"Transaction (ADR-028 §2.6)"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	// The three variants name three different entry contracts — a token, a
	// trigger, and a Router — so no Sub-Process can be two of them at once
	// (ADR-035 v.1 §2.1).
	if cfg.adHoc != nil && (cfg.triggered || cfg.tx != nil) {
		return nil, errs.New(
			errs.M("NewSubProcess: WithAdHoc is mutually exclusive with "+
				"WithTriggeredByEvent and WithTransaction — an ad-hoc container "+
				"is entered by routing, not by a trigger or a token"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	a, err := newActivity(name, actOpts...)
	if err != nil {
		return nil, err
	}

	return &SubProcess{
		ElementsContainer: flow.NewElementsContainer(),
		activity:          *a,
		triggered:         cfg.triggered,
		tx:                cfg.tx,
		adHoc:             cfg.adHoc,
		dataObjects:       map[string]*dataobjects.DataObject{},
		dataStoreRefs:     map[string]*datastores.DataStoreReference{},
		laneSets:          cfg.laneSets,
	}, nil
}

// LaneSets returns a copy of the Sub-Process's lane sets, in declaration order.
// Lanes are carried and never executed (SRD-076).
func (sp *SubProcess) LaneSets() []*lanes.LaneSet {
	return slices.Clone(sp.laneSets)
}

// AddArtifacts attaches artifacts to the Sub-Process. Artifacts are
// model-only carriers (ADR-039): held for BPMN loading, never executed,
// never cloned into an instance. A nil artifact and a duplicate id are
// refused.
func (sp *SubProcess) AddArtifacts(arts ...artifacts.Artifact) error {
	aa, err := artifacts.Append(sp.artifacts, arts...)
	if err != nil {
		return errs.New(
			errs.M("SubProcess %q: adding artifacts failed", sp.Name()),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err))
	}

	sp.artifacts = aa

	return nil
}

// Artifacts returns a copy of the Sub-Process's artifact collection, in the
// order the artifacts were added.
func (sp *SubProcess) Artifacts() []artifacts.Artifact {
	return slices.Clone(sp.artifacts)
}

// IsEventSubProcess reports whether this Sub-Process is an Event Sub-Process
// (triggeredByEvent) — a scope-armed handler, not a flow-reached activity
// (ADR-023 v.2 §2.10). The runtime uses it to skip the handler from entry
// seeding and arm it instead (SRD-052).
func (sp *SubProcess) IsEventSubProcess() bool {
	return sp.triggered
}

// IsAdHoc reports whether this Sub-Process is an Ad-Hoc Sub-Process (BPMN
// §13.3.5, ADR-035 v.1) — a container whose inner activities are ordered by a
// Router rather than by sequence flows. The runtime uses it to route succession
// through the Router; validation uses it to apply the ad-hoc containment rules.
func (sp *SubProcess) IsAdHoc() bool {
	return sp.adHoc != nil
}

// AdHoc returns the container's routing configuration, or nil when this
// Sub-Process is not ad-hoc. It is how the runtime reaches the Router and the
// ordering rules without the model exposing its internals.
func (sp *SubProcess) AdHoc() AdHocSpec {
	if sp.adHoc == nil {
		// A typed nil inside a non-nil interface would defeat every == nil
		// check at the call site, so an absent spec is returned as a true nil.
		return nil
	}

	return sp.adHoc
}

// Transaction returns the transaction characteristics (ADR-028 §2.1) — the
// abort method and the stated protocol — or nil when this Sub-Process is not
// a Transaction. The runtime binds a Transaction scope to its coordinator by
// them; execution never reads the protocol.
func (sp *SubProcess) Transaction() *TransactionCharacteristics {
	return sp.tx
}

// IsTransaction reports whether this Sub-Process is a Transaction Sub-Process
// (BPMN §10.7, ADR-028 §2.1), i.e. whether it carries transaction
// characteristics. The runtime uses it to resolve a Cancel abort to this
// scope; the model uses it to gate Cancel End/boundary placement (§2.6).
func (sp *SubProcess) IsTransaction() bool {
	return sp.tx != nil
}

// ActivityType returns the SubProcess activity type.
func (sp *SubProcess) ActivityType() flow.ActivityType {
	return flow.SubProcessActivity
}

// Node returns the SubProcess itself — the concrete-type override every
// node provides (the embedded activity base would otherwise surface,
// stripping the container and executor capabilities from flow targets).
func (sp *SubProcess) Node() flow.Node {
	return sp
}

// Add adds a flow element into the Sub-Process's inner graph, binding it
// to the Sub-Process as its container (flow.Container). A Data Object is
// stored off-graph as a SubProcess-level named container (SRD-063 FR-4);
// everything else (nodes, sequence flows) goes into the ElementsContainer.
func (sp *SubProcess) Add(e flow.Element) error {
	if e == nil {
		return errs.New(
			errs.M("flow element couldn't be empty"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if e.EType() == flow.DataObjectElement {
		do, ok := e.(*dataobjects.DataObject)
		if !ok {
			return errs.New(
				errs.M("element %q reports DataObjectElement type but is not "+
					"a *dataobjects.DataObject", e.ID()),
				errs.C(errorClass, errs.TypeCastingError))
		}

		return sp.addDataObject(do)
	}

	if e.EType() == flow.DataStoreReferenceElement {
		r, ok := e.(*datastores.DataStoreReference)
		if !ok {
			return errs.New(
				errs.M("element %q reports DataStoreReferenceElement type but "+
					"is not a *datastores.DataStoreReference", e.ID()),
				errs.C(errorClass, errs.TypeCastingError))
		}

		return sp.addDataStoreRef(r)
	}

	return sp.AddElement(sp, e)
}

// addDataStoreRef registers a Data Store Reference on the Sub-Process (SRD-068
// FR-3). A reference is a flow-scope handle to an engine-global store — NOT
// seeded into scope — so its name need only be unique among the Sub-Process's
// references.
func (sp *SubProcess) addDataStoreRef(r *datastores.DataStoreReference) error {
	name := r.Name()
	if _, ok := sp.dataStoreRefs[name]; ok {
		return errs.New(
			errs.M("data store reference %q(%s) already registered in "+
				"sub-process %q", name, r.ID(), sp.Name()),
			errs.C(errorClass, errs.DuplicateObject))
	}

	sp.dataStoreRefs[name] = r

	return r.BindTo(sp)
}

// DataStoreReferences returns the Sub-Process-level Data Store References
// (SRD-068 FR-3).
func (sp *SubProcess) DataStoreReferences() []*datastores.DataStoreReference {
	dd := make([]*datastores.DataStoreReference, 0, len(sp.dataStoreRefs))
	for _, r := range sp.dataStoreRefs {
		dd = append(dd, r)
	}

	return dd
}

// addDataObject registers a Data Object on the Sub-Process (SRD-063 FR-4). A
// DataObject is a scope-resident named container (ADR-030 §2.1), so its name
// must be unique among the Sub-Process's Data Objects (one scope name-space).
func (sp *SubProcess) addDataObject(do *dataobjects.DataObject) error {
	name := do.Name()
	if _, ok := sp.dataObjects[name]; ok {
		return errs.New(
			errs.M("data object %q(%s) already registered in sub-process %q",
				name, do.ID(), sp.Name()),
			errs.C(errorClass, errs.DuplicateObject))
	}

	sp.dataObjects[name] = do

	return do.BindTo(sp)
}

// DataObjects returns the Sub-Process-level Data Objects (SRD-063 FR-4).
func (sp *SubProcess) DataObjects() []*dataobjects.DataObject {
	dd := make([]*dataobjects.DataObject, 0, len(sp.dataObjects))
	for _, do := range sp.dataObjects {
		dd = append(dd, do)
	}

	return dd
}

// Remove removes a flow element from the Sub-Process's inner graph
// (flow.Container).
func (sp *SubProcess) Remove(e flow.Element) error {
	return sp.RemoveElement(e)
}

// Validate checks the Sub-Process's inner graph — the ADR-023 §2.3 shape
// rules realized at the process-validation seam (the per-node hook of
// Process.Validate calls it; an enclosing SubProcess recurses into it the
// same way):
//
//   - every inner flow's endpoints are inner nodes;
//   - exactly one None Start Event, XOR no start event with at least one
//     flow-less inner activity/gateway (the two normative §13.3.4 shapes);
//   - a triggered start, multiple starts, a mixed shape, or an empty
//     container are classified errors;
//   - an inner boundary event's host is an inner node;
//   - inner nodes' own Validate hooks run (a nested SubProcess validates
//     its body — recursion).
func (sp *SubProcess) Validate() error {
	ee := []error{}

	if err := sp.ValidateFlows(); err != nil {
		ee = append(ee, err)
	}

	noneStarts, triggeredStarts, flowless, nonIntrErr := sp.classifyEntries(&ee)

	switch {
	case sp.triggered:
		sp.validateEventSubShape(&ee, noneStarts, triggeredStarts, nonIntrErr)

	case sp.adHoc != nil:
		// An ad-hoc container has no entry shape to check: its activities are
		// deliberately flow-less and there is no start event to reach them
		// (ADR-035 v.1 §2.8). What it does have is a containment rule.
		sp.validateAdHocShape(&ee)

	default:
		sp.validateEmbeddedShape(&ee, noneStarts, triggeredStarts, flowless)
	}

	// Link pairing (ADR-006 v.4 §2.8, SRD-057 §3.3): this Sub-Process level has
	// its own Link namespace — validated over its own nodes only, so a Link
	// never pairs across the parent/sub-process boundary.
	if err := events.ValidateLinkPairing(sp.Nodes()); err != nil {
		ee = append(ee, err)
	}

	// A compensation handler lives outside the normal flow (SRD-059 FR-2).
	if err := ValidateCompensationPlacement(sp.Nodes()); err != nil {
		ee = append(ee, err)
	}

	// An authorizing role cannot name its people through a directory the engine
	// doesn't have (ADR-020 v.3 §2.5.4, SRD-075 FR-5). Own roles are passed as
	// nil: this Sub-Process is a node of its parent, which checks them there —
	// passing them again would report the same role twice.
	if err := ValidateResourceRoles(sp.Nodes(), nil); err != nil {
		ee = append(ee, err)
	}

	// A lane may only place nodes of its own container (SRD-076 FR-8).
	if err := lanes.ValidateLaneSets(sp.laneSets, sp.Nodes()); err != nil {
		ee = append(ee, err)
	}

	// Transaction shape rules (ADR-028 §2.6/§2.8): a Cancel End Event is legal
	// only directly inside a Transaction (the shared, container-agnostic rule);
	// a nested Transaction is out of scope.
	if err := events.ValidateCancelEndPlacement(
		sp.Nodes(), sp.tx != nil); err != nil {
		ee = append(ee, err)
	}

	sp.validateTransactionRules(&ee)

	if len(ee) > 0 {
		return errors.Join(ee...)
	}

	return nil
}

// validateTransactionRules enforces the no-nested-Transaction rule (ADR-028 §2.8):
// a Transaction directly inside a Transaction is out of scope. Checked against
// this container's DIRECT children; a Transaction inside a plain Sub-Process (or
// at the top level) is legal.
func (sp *SubProcess) validateTransactionRules(ee *[]error) {
	if sp.tx == nil {
		return
	}

	for _, n := range sp.Nodes() {
		if t, ok := n.(interface{ IsTransaction() bool }); ok && t.IsTransaction() {
			*ee = append(*ee, sp.shapeErr(
				"a nested Transaction Sub-Process isn't supported (ADR-028 §2.8)"))
		}
	}
}

// validateEmbeddedShape enforces the embedded Sub-Process entry shape (ADR-023
// §2.3, BPMN §13.3.4): a unique None Start Event XOR at least one flow-less
// inner node; a triggered start is not allowed (it belongs to an event
// sub-process or a top-level process).
func (sp *SubProcess) validateEmbeddedShape(
	ee *[]error, noneStarts, triggeredStarts, flowless int,
) {
	switch {
	case triggeredStarts > 0:
		*ee = append(*ee, sp.shapeErr(
			"a triggered Start Event isn't allowed in an embedded "+
				"Sub-Process (BPMN §13.3.4; event sub-processes and "+
				"top-level processes own triggered starts)"))

	case noneStarts > 1:
		*ee = append(*ee, sp.shapeErr(
			"an embedded Sub-Process has at most a unique None Start "+
				"Event (BPMN §13.3.4)"))

	case noneStarts == 1 && flowless > 0:
		*ee = append(*ee, sp.shapeErr(
			"a None Start Event and flow-less inner nodes can't be "+
				"mixed — the §13.3.4 shapes are exclusive alternatives"))

	case noneStarts == 0 && flowless == 0:
		*ee = append(*ee, sp.shapeErr(
			"an embedded Sub-Process needs an entry: one None Start "+
				"Event or at least one flow-less activity/gateway"))
	}
}

// validateEventSubShape enforces the Event Sub-Process entry shape (ADR-023
// v.2 §2.10, BPMN §13.5.4/§10.5.2): exactly one triggered Start Event, no None
// start. Both interrupting and non-interrupting triggered starts are accepted
// (SRD-052 interrupting + SRD-053 non-interrupting); the only trigger-mode
// restriction is that an Error start must be interrupting (BPMN §10.5.6).
func (sp *SubProcess) validateEventSubShape(
	ee *[]error, noneStarts, triggeredStarts, nonIntrError int,
) {
	switch {
	case triggeredStarts != 1:
		*ee = append(*ee, sp.shapeErr(
			"an event sub-process needs exactly one triggered Start Event "+
				"(BPMN §10.5.2), got %d", triggeredStarts))

	case noneStarts > 0:
		*ee = append(*ee, sp.shapeErr(
			"an event sub-process has no None Start Event — it is entered "+
				"by its triggered start (BPMN §13.5.4)"))

	case nonIntrError > 0:
		*ee = append(*ee, sp.shapeErr(
			"an Error event sub-process start must be interrupting "+
				"(BPMN §10.5.6); a non-interrupting Error start is invalid"))
	}

	// SRD-054 FR-3a: an Event Sub-Process is instantiated by its event trigger,
	// not reached by a control-flow token, so it has no token-driven activation
	// to iterate — loop/multi-instance characteristics are meaningless on it. Its
	// multiplicity already comes from the trigger (a non-interrupting start fires
	// repeatedly). Rejected as a well-formedness rule (ADR-025 §2.2; the spec
	// object model places loopCharacteristics on Activity but the event-sub
	// semantics make it inapplicable).
	if sp.loopCharacteristics != nil {
		*ee = append(*ee, sp.shapeErr(
			"an event sub-process must not carry loop or multi-instance "+
				"characteristics — it is instantiated by its event trigger, "+
				"not iterated (ADR-025 §2.2)"))
	}
}

// classifyEntries scans the inner nodes, counting the entry-shape
// participants, checking inner boundary hosting, and running the inner
// per-node Validate hooks; violations append to ee.
func (sp *SubProcess) classifyEntries(
	ee *[]error,
) (noneStarts, triggeredStarts, flowless, nonInterruptingError int) {
	for _, n := range sp.Nodes() {
		// Bind the two shapes once: the predicates below assert anyway, and
		// binding here keeps the value that was proven instead of asserting a
		// second time on the branch that already knows the answer.
		be, isBoundary := n.(flow.BoundaryEvent)
		en, isEvent := n.(flow.EventNode)

		switch {
		case isEventSubProcess(n):
			// An inner Event Sub-Process is a scope-armed handler, not an
			// entry (ADR-023 v.2 §2.10): it is skipped from the entry shape
			// (so it never counts as a flow-less seed and breaks the parent's
			// §13.3.4 shape) and armed at runtime instead. Its own inner
			// graph is still validated by the per-node hook below.

		case isBoundary:
			// A boundary event has no incoming flow by nature — it is not
			// an entry. Its host must be an inner node.
			if !sp.contains(be.AttachedTo()) {
				*ee = append(*ee, sp.shapeErr(
					"boundary event %q is attached to a node outside the "+
						"Sub-Process", n.ID()))
			}

		case isEvent && en.EventClass() == flow.StartEventClass:
			none, triggered, badErrStart := classifyStart(n, en)
			noneStarts += none
			triggeredStarts += triggered
			nonInterruptingError += badErrStart

		case isCompensationHandler(n):
			// A compensation handler lives outside the normal flow (SRD-059
			// FR-2): flow-less by design, it is neither an entry seed nor a
			// shape participant — it runs only when compensation is thrown.

		case len(n.Incoming()) == 0 && n.NodeType() != flow.EventNodeType:
			// activities and gateways without incoming flows are the
			// no-start entry shape (§13.3.4); events are not.
			flowless++
		}

		if v, ok := n.(interface{ Validate() error }); ok {
			if err := v.Validate(); err != nil {
				*ee = append(*ee, err)
			}
		}
	}

	return noneStarts, triggeredStarts, flowless, nonInterruptingError
}

// classifyStart counts one inner Start Event for the entry shape: whether it is
// a None start, a triggered one, and whether it is the one triggered shape the
// standard forbids — a non-interrupting Error start (BPMN §10.5.6). Split out
// of classifyEntries to keep that switch under the complexity gate.
func classifyStart(
	n flow.Node, en flow.EventNode,
) (none, triggered, nonInterruptingError int) {
	defs := en.Definitions()
	if len(defs) == 0 {
		return 1, 0, 0
	}

	// A non-interrupting triggered start is allowed (SRD-053) EXCEPT an Error
	// start, which is always interrupting — only that case is rejected.
	if si, ok := n.(interface{ IsInterrupting() bool }); ok &&
		!si.IsInterrupting() && defs[0].Type() == flow.TriggerError {
		return 0, 1, 1
	}

	return 0, 1, 0
}

// isEventSubProcess reports whether n is an Event Sub-Process (a scope-armed
// handler, skipped from entry seeding — ADR-023 v.2 §2.10).
func isEventSubProcess(n flow.Node) bool {
	h, ok := n.(interface{ IsEventSubProcess() bool })

	return ok && h.IsEventSubProcess()
}

// isCompensationHandler reports whether n is an isForCompensation activity —
// a compensation handler outside the normal flow (SRD-059 FR-2).
func isCompensationHandler(n flow.Node) bool {
	c, ok := n.(interface{ ForCompensation() bool })

	return ok && c.ForCompensation()
}

// contains reports whether node is one of the Sub-Process's inner nodes.
func (sp *SubProcess) contains(node flow.Node) bool {
	if node == nil {
		return false
	}

	for _, n := range sp.Nodes() {
		if n.ID() == node.ID() {
			return true
		}
	}

	return false
}

// shapeErr builds one classified shape-validation error naming the
// Sub-Process.
func (sp *SubProcess) shapeErr(format string, args ...any) error {
	return errs.New(
		errs.M(format, args...),
		errs.C(errorClass, errs.InvalidObject),
		errs.D(observability.AttrNodeID, sp.ID()),
		errs.D(observability.AttrNodeName, sp.Name()))
}

// Clone implements flow.Node: the activity base clones per the shared
// contract (config by reference, per-instance state fresh, the host's own
// boundary events left for the enclosing graph's rebind), and the inner
// graph deep-clones through the container core — every inner node via its
// own Clone (a nested Sub-Process recurses), inner flows relinked, inner
// defaults remapped and inner boundaries rebound between the clones
// (flow.WireClonedGraph, one wiring implementation for every level).
func (sp *SubProcess) Clone() (flow.Node, error) {
	a, err := sp.clone()
	if err != nil {
		return nil, errs.New(
			errs.M("couldn't clone sub-process %q", sp.ID()),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err))
	}

	inner, err := sp.CloneGraph()
	if err != nil {
		return nil, errs.New(
			errs.M("couldn't clone the inner graph of sub-process %q",
				sp.ID()),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err))
	}

	// deep-clone the SubProcess-level Data Objects so each instance owns its
	// own copy (SRD-063 FR-4, the per-instance isolation Properties/Process
	// Data Objects already have). Like the Process-level snapshot clone, the
	// container back-pointer is left as the clone carries it (immaterial to
	// by-name scope resolution — the runtime resolves a DataObject by its scope
	// name, not through its container).
	dobjs, err := dataobjects.CloneDataObjects(sp.DataObjects())
	if err != nil {
		return nil, errs.New(
			errs.M("couldn't clone the data objects of sub-process %q",
				sp.ID()),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err))
	}

	clone := &SubProcess{
		ElementsContainer: inner,
		activity:          a,
		triggered:         sp.triggered,
		tx:                sp.tx,
		// The Ad-Hoc spec is immutable configuration (the Router and its
		// rules), so every instance shares the one the modeler built — like
		// the Data Store References below, and unlike the Data Objects, which
		// hold per-instance state and are deep-cloned.
		adHoc:       sp.adHoc,
		dataObjects: make(map[string]*dataobjects.DataObject, len(dobjs)),
		dataStoreRefs: make(
			map[string]*datastores.DataStoreReference, len(sp.dataStoreRefs)),
	}

	for _, do := range dobjs {
		clone.dataObjects[do.Name()] = do
	}

	// Data Store References are engine-global (shared across instances), so the
	// clone carries the SAME references, not copies (SRD-068 FR-3).
	for name, r := range sp.dataStoreRefs {
		clone.dataStoreRefs[name] = r
	}

	return clone, nil
}

// ProcessEvent accepts the scope-completion delivery that resumes the
// parked host track (SRD-049 FR-9): the engine loop is the only producer
// for a composite — the delivery itself IS the completion signal, so
// nothing binds here. Implements eventproc's EventProcessor surface the
// track's deliver dispatches to.
func (sp *SubProcess) ProcessEvent(
	_ context.Context,
	eDef flow.EventDefinition,
) error {
	if eDef == nil {
		return errs.New(
			errs.M("a nil event definition isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed),
			errs.D(observability.AttrNodeID, sp.ID()))
	}

	return nil
}

// Exec runs after the scope drained and the host resumed (SRD-049 FR-9):
// the inner work is done, so the composite's execution is exactly the
// standard activity completion — select the outgoing flows (conditional /
// default rules included).
func (sp *SubProcess) Exec(
	ctx context.Context,
	re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	return sp.selectOutgoing(ctx, re)
}

// interface checks
var (
	_ flow.Container    = (*SubProcess)(nil)
	_ flow.ActivityNode = (*SubProcess)(nil)
)
