// Package snapshot provides process instance snapshot functionality.
package snapshot

import (
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/msgflow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/tasks"
)

const errorClass = "SNAPSHOT_ERRORS"

// Snapshot holds process'es snapshot ready to run.
type Snapshot struct {
	foundation.ID

	ProcessID   string
	ProcessName string
	Nodes       map[string]flow.Node
	Flows       map[string]*flow.SequenceFlow
	Properties  []*data.Property
	// DataObjects are the Process-level Data Objects, cloned per instance so no
	// two instances share DataObject state (ADR-030, §2.3). Seeded into the root
	// scope at instance start; a task's association resolves the Data Object
	// there by name.
	DataObjects []*dataobjects.DataObject
	// IOSpec is the process's declared I/O contract (ADR-040), nil for a
	// contract-less process. Shared by reference across clones: a
	// declaration whose parameters are per-execution templates
	// (ADR-010, §2.3), not per-instance state.
	IOSpec *data.InputOutputSpecification
	// CorrelationKeys are the process's declared correlation keys (the Key of
	// each CorrelationSubscription). An in-instance receiver derives them from
	// an incoming message's payload to grow the instance's conversation key-set
	// (lazy association — ADR-016, §2.4). Immutable config, shared by Clone.
	CorrelationKeys []*bpmncommon.CorrelationKey
	// IterationKeys names the correlation keys by which the catches of the process,
	// at any depth, tell their iterations apart (ADR-006, §2.9.3). They say nothing
	// about the conversation of an instance. Immutable, shared by Clone.
	IterationKeys []string
	// InstantiatingStarts are the process's instantiating start triggers
	// (message / signal StartEvents, instantiate ReceiveTasks and the arms of
	// instantiating Event-Based gateways), discovered once by New after the
	// graph is wired. The thresher wraps each into a persistent
	// instance-starter at registration instead of re-scanning the node graph.
	// Engine-agnostic descriptors only; immutable, shared by Clone.
	InstantiatingStarts []InstantiatingStart
	// Version is the registered process version this snapshot belongs to
	// (ADR-033, §2.1): the thresher stamps it at registration, clones carry it,
	// and a checkpoint pins (ProcessID, Version) so recovery re-clones exactly
	// the version the instance started from. Zero means "unregistered" (a
	// snapshot built outside the registry).
	Version int

	// HasConditionals reports whether any node carries a Conditional event
	// definition (catch, boundary, or event-based-gateway arm), precomputed once
	// by New: a track emits the commit-diff signal to the instance loop only
	// when true, so a conditional-free process never pays for it. Immutable,
	// shared by Clone.
	HasConditionals bool
}

// cloneProcessData deep-copies a process's properties and data objects for the
// snapshot template (ADR-019, §2.3), so the frozen snapshot owns private
// instances a later process edit can't reach.
func cloneProcessData(
	p *process.Process,
) ([]*data.Property, []*dataobjects.DataObject, error) {
	// CloneProperties / CloneDataObjects already wrap with per-element context,
	// so propagate as-is (these failures are defensive — a value-less element is
	// rejected at construction).
	props, err := data.CloneProperties(p.Properties())
	if err != nil {
		return nil, nil, err
	}

	dobjs, err := dataobjects.CloneDataObjects(p.DataObjects())
	if err != nil {
		return nil, nil, err
	}

	return props, dobjs, nil
}

// New creates a new snapshot from the Process p and returns its
// pointer on success or error on failure.
func New(
	p *process.Process,
	_ ...options.Option,
) (*Snapshot, error) {
	if p == nil {
		return nil,
			errs.New(
				errs.M("process is empty"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// validate the process graph before taking the snapshot, so a malformed
	// process (a sequence flow whose source or target is not in the process)
	// is rejected at registration rather than producing a broken snapshot.
	if err := p.Validate(); err != nil {
		return nil, err
	}

	// Clone the process properties and data objects into the snapshot so the
	// frozen template owns private instances — like the node graph cloned below
	// — and a process edit after registration can't reach the registered version
	// (ADR-019, §2.3).
	props, dobjs, err := cloneProcessData(p)
	if err != nil {
		return nil, err
	}

	s := Snapshot{
		ID:          *foundation.NewID(),
		ProcessID:   p.ID(),
		ProcessName: p.Name(),
		Nodes:       map[string]flow.Node{},
		Properties:  props,
		DataObjects: dobjs,
		IOSpec:      p.IOSpec(),
	}

	s.CorrelationKeys = correlationKeys(p)

	seExists := false
	eeExists := false
	instStartExists := false

	// srcNodes keeps the original process nodes for wireClonedGraph's boundary
	// rebind; s.Nodes gets their clones so the snapshot owns an isolated graph
	// (ADR-019, §2.3) — edits to the process after registration can't reach it.
	srcNodes := make(map[string]flow.Node, len(p.Nodes()))

	for _, n := range p.Nodes() {
		srcNodes[n.ID()] = n

		cn, cerr := cloneAfterCheck(n)
		if cerr != nil {
			return nil, cerr
		}

		s.Nodes[n.ID()] = cn

		// An instantiate ReceiveTask or an instantiating Event-Based gateway with
		// no incoming flow is a valid process instantiation point on its own
		// (ADR-015, §2.4; ADR-005, §2.12.4) — a peer of a message start event.
		if isInstantiatingTask(n) {
			instStartExists = true
		}

		// check events
		if n.NodeType() == flow.EventNodeType {
			en, ok := n.(flow.EventNode)
			if !ok {
				return nil,
					errs.New(
						errs.M("failed to convert to EventNode"),
						errs.C(errorClass, errs.TypeCastingError),
						errs.D(observability.AttrNodeID, n.ID()),
						errs.D(observability.AttrNodeName, n.Name()))
			}

			switch en.EventClass() {
			case flow.StartEventClass:
				seExists = true

			case flow.IntermediateEventClass:
				break

			case flow.EndEventClass:
				eeExists = true
			}
		}
	}

	// BPMN requires a StartEvent if there is an EndEvent (BPMN §10.5.2). A
	// no-incoming instantiate ReceiveTask or instantiating Event-Based gateway
	// counts as one here, because it instantiates the process too (ADR-015, §2.4;
	// ADR-005, §2.12.4).
	if !hasInstantiationPoint(seExists, eeExists, instStartExists) {
		return nil,
			errs.New(
				errs.M("no StartEvent or instantiating ReceiveTask in process " +
					"with an EndEvent"))
	}

	srcFlows := make(map[string]*flow.SequenceFlow, len(p.Flows()))
	for _, f := range p.Flows() {
		srcFlows[f.ID()] = f
	}

	// Wire the cloned graph the same way Clone does — relink flows between the
	// clones, remap default flows, rebind boundary events — so the snapshot is
	// born isolated in a single pass over the definition.
	flows, err := flow.WireClonedGraph(s.Nodes, srcNodes, srcFlows)
	if err != nil {
		return nil, err
	}

	s.Flows = flows

	// With the graph wired (each clone's Incoming() now populated), discover the
	// instantiating start triggers once and store them, so registration wraps the
	// descriptors into starters instead of re-walking the node graph.
	s.InstantiatingStarts = discoverInstantiatingStarts(s.Nodes)
	s.HasConditionals = hasConditionals(s.Nodes)
	s.IterationKeys = iterationKeys(s.Nodes)

	return &s, nil
}

// hasConditionals reports whether any event node — an intermediate catch, a
// boundary event, or an event-based-gateway arm — carries a Conditional
// definition at ANY nesting depth (an inner conditional must arm too). One
// walk at snapshot build; the flag gates the per-commit evDataCommit emit.
func hasConditionals(nodes map[string]flow.Node) bool {
	found := false

	walkNodesDeep(nodes, func(n flow.Node) bool {
		en, ok := n.(flow.EventNode)
		if !ok {
			return true
		}

		for _, d := range en.Definitions() {
			if d.Type() == flow.TriggerConditional {
				found = true

				return false
			}
		}

		return true
	})

	return found
}

// iterationKeys collects the names of the correlation keys that the nodes, those of
// nested containers included, declare for their iterations.
func iterationKeys(nodes map[string]flow.Node) []string {
	var keys []string

	walkNodesDeep(nodes, func(n flow.Node) bool {
		if name, ok := iterationKeyOf(n); ok {
			keys = append(keys, name)
		}

		return true
	})

	return keys
}

// nodeLister is the container capability the deep walk descends through —
// the ElementsContainer surface a composite node (a Sub-Process) embeds.
type nodeLister interface {
	Nodes() []flow.Node
}

// NodeByID resolves a node anywhere in the snapshot's graph — the top-level
// index first, then a deep walk into nested containers: a mid-composite
// checkpoint records INNER nodes, which the top-level index does not carry.
func (s *Snapshot) NodeByID(id string) (flow.Node, bool) {
	if n, ok := s.Nodes[id]; ok {
		return n, true
	}

	var found flow.Node

	walkNodesDeep(s.Nodes, func(n flow.Node) bool {
		if n.ID() == id {
			found = n

			return false
		}

		return true
	})

	return found, found != nil
}

// Walk visits every node of the snapshot's graph and, recursively, of every
// nested container, returning false if visit stopped the walk early.
//
// It is the exported face of the same deep traversal NodeByID uses, for
// callers that must inspect ALL nodes rather than find one — registration-time
// model validation, which has to reach a Script Task nested in a Sub-Process
// just as surely as one at the top level.
func (s *Snapshot) Walk(visit func(flow.Node) bool) bool {
	return walkNodesDeep(s.Nodes, visit)
}

// walkNodesDeep visits every node of the graph and, recursively, of every
// nested container. visit returning false stops the walk.
func walkNodesDeep(nodes map[string]flow.Node, visit func(flow.Node) bool) bool {
	for _, n := range nodes {
		if !visit(n) {
			return false
		}

		if nl, ok := n.(nodeLister); ok {
			inner := nl.Nodes()
			m := make(map[string]flow.Node, len(inner))

			for _, in := range inner {
				m[in.ID()] = in
			}

			if !walkNodesDeep(m, visit) {
				return false
			}
		}
	}

	return true
}

// correlationKeys extracts the process's declared correlation keys — the Key of
// each non-nil CorrelationSubscription — for the snapshot (ADR-016, §2.4). An
// in-instance receiver derives these from an incoming message to grow its
// conversation key-set.
func correlationKeys(p *process.Process) []*bpmncommon.CorrelationKey {
	keys := make([]*bpmncommon.CorrelationKey, 0, len(p.CorrelationSubscriptions))

	for _, cs := range p.CorrelationSubscriptions {
		if cs != nil && cs.Key != nil {
			keys = append(keys, cs.Key)
		}
	}

	return keys
}

// cloneAfterCheck validates the node for the snapshot and returns its
// clone. The only checks here are checkUncorrelatedParallelMessage and
// checkParallelBody; everything else the snapshot rejects is structural and
// belongs to the whole-process passes.
func cloneAfterCheck(n flow.Node) (flow.Node, error) {
	// A parallel Multi-Instance over an uncorrelated Message catch or an
	// external-worker task is refused: nothing would say which of its waiting
	// iterations a message or a report belongs to.
	if err := checkUncorrelatedParallelMessage(n); err != nil {
		return nil, err
	}

	if err := checkParallelBody(n, false); err != nil {
		return nil, err
	}

	return cloneNode(n)
}

// checkParallelBody refuses a wait for a message in the body of a parallel activity, at
// any depth, that declares no iteration correlation: a catch event, a Receive Task, a
// boundary event or the start of an Event Sub-Process (ADR-006, §2.9.3). parallel says
// that the container of n stands in such a body itself.
func checkParallelBody(container flow.Node, parallel bool) error {
	inner, ok := container.(nodeLister)
	if !ok {
		return nil
	}

	if _, fansOut := parallelMultiInstance(container); fansOut {
		parallel = true
	}

	for _, n := range inner.Nodes() {
		if err := checkUncorrelatedParallelMessage(n); err != nil {
			return err
		}

		if parallel && waitsWithoutKey(n) {
			return errs.New(
				errs.M("%q waits for a message in the body of a PARALLEL "+
					"Multi-Instance and declares no iteration correlation: nothing "+
					"says which iteration a message belongs to. Declare one with "+
					"WithIterationCorrelation; a message for all iterations belongs "+
					"to a boundary event of the Multi-Instance itself", n.Name()),
				errs.C(errorClass, errs.InvalidObject),
				errs.D(observability.AttrNodeID, n.ID()))
		}

		if err := checkParallelBody(n, parallel); err != nil {
			return err
		}
	}

	return nil
}

// waitsWithoutKey reports whether n waits for a message and doesn't tell its iterations
// apart. An Event-Based Gateway waits for its arms and has no place for a key, so
// neither it nor an arm is reported: the instance itself refuses two such waits at once.
func waitsWithoutKey(n flow.Node) bool {
	en, ok := n.(flow.EventNode)
	if !ok || !hasMessageTrigger(en) || declaresIterationCorrelation(n) {
		return false
	}

	if _, throws := n.(msgflow.MessageProducer); throws ||
		en.EventClass() == flow.EndEventClass || waitsForArms(n) {
		return false
	}

	return !slices.ContainsFunc(n.Incoming(), func(in *flow.SequenceFlow) bool {
		return waitsForArms(in.Source().Node())
	})
}

// waitsForArms reports whether n is an Event-Based Gateway.
func waitsForArms(n flow.Node) bool {
	_, waits := n.(flow.EventNode)

	return waits && n.NodeType() == flow.GatewayNodeType
}

// checkUncorrelatedParallelMessage refuses the ONE iterated waiting shape
// that is ambiguous in the model rather than merely unimplemented: a PARALLEL
// Multi-Instance over a Message catch that declares no iteration correlation
// (ADR-006, §2.9.5).
//
// A Message is point-to-point — one envelope reaches one receiver (ADR-006,
// §2.9.2) — so N iterations waiting at once need something that says which
// envelope belongs to which. A declared key is what says it; without one, any
// choice is arbitrary. "The first still
// waiting in ordinal order" is a defensible rule for a SEQUENTIAL activity, where exactly one
// iteration waits at a time and each pass consumes one envelope, and it is a
// coin toss where N wait together.
//
// Every other iterated waiting shape builds, except a parallel fan-out over
// an external-worker task, refused below (#355): a sequential Multi-Instance,
// a Standard Loop, and a parallel Multi-Instance over a Signal, Timer or
// Conditional — those fan out to every waiting iteration, which is their own
// semantics rather than a fallback.
//
// The decorator owns the subscription, so a wait does not depend on ARRIVAL:
// an in-place iteration never re-arrives, and a wait armed only on arrival
// lets the passes after the first run without waiting.
func checkUncorrelatedParallelMessage(n flow.Node) error {
	if _, ok := parallelMultiInstance(n); !ok {
		return nil
	}

	// A PARALLEL fan-out over EXTERNAL-WORKER work has one identity for N
	// iterations (see parksOnWorker), so N of them would dispatch a single
	// job and the rest would complete without anyone doing the work — the
	// silent wrong answer this guard exists to prevent. The error names the
	// sequential shape, which is correct: one iteration dispatches at a time
	// and each pass is reported on its own.
	if parksOnWorker(n) {
		return errs.New(
			errs.M("activity %q is a PARALLEL Multi-Instance over an "+
				"external-worker Service Task: its instances would share one "+
				"job identity, so a single report would complete work nobody "+
				"performed. Make the Multi-Instance sequential — one instance "+
				"dispatches at a time there, and each pass is reported on its "+
				"own", n.Name()),
			errs.C(errorClass, errs.InvalidObject),
			errs.D(observability.AttrNodeID, n.ID()))
	}

	en, isEvent := n.(flow.EventNode)
	if !isEvent {
		return nil
	}

	if !hasMessageTrigger(en) || declaresIterationCorrelation(n) {
		return nil
	}

	return errs.New(
		errs.M("activity %q is a PARALLEL Multi-Instance over a Message "+
			"catch and declares no iteration correlation: with several "+
			"instances waiting at once, nothing says which message belongs "+
			"to which. Declare one with "+
			"activities.WithIterationCorrelation, or make the "+
			"Multi-Instance sequential — one instance waits at a time "+
			"there, so each pass consumes one message", n.Name()),
		errs.C(errorClass, errs.InvalidObject),
		errs.D(observability.AttrNodeID, n.ID()))
}

// parallelMultiInstance reports the node's Multi-Instance characteristics
// when it carries them AND they are parallel.
func parallelMultiInstance(
	n flow.Node,
) (*activities.MultiInstanceLoopCharacteristics, bool) {
	lch, ok := n.(interface {
		LoopCharacteristics() activities.LoopCharacteristics
	})
	if !ok {
		return nil, false
	}

	mi, isMI := lch.LoopCharacteristics().(*activities.MultiInstanceLoopCharacteristics)
	if !isMI || mi.IsSequential() {
		return nil, false
	}

	return mi, true
}

// hasMessageTrigger reports whether any of the node's definitions is a
// Message — the one trigger whose delivery is point-to-point.
func hasMessageTrigger(en flow.EventNode) bool {
	for _, d := range en.Definitions() {
		if d.Type() == flow.TriggerMessage {
			return true
		}
	}

	return false
}

// parksOnWorker reports whether executing this node parks by dispatching a job
// to an EXTERNAL WORKER — a wait addressed by a job identity rather than an
// event definition.
//
// A human task is not one of them: its identity is held per iteration, so a
// fan-out over one announces a task per iteration and each is completed on its
// own. A worker job is keyed to the TRACK — `ls.jobs` maps a job id to a track,
// with no ordinal — so N iterations of one activity would share a single job and
// the rest would finish without anyone doing the work.
//
// A deferral, not a limit: an identity per iteration, as a human task has, is
// what this path needs. Tracked by #355.
func parksOnWorker(n flow.Node) bool {
	ew, ok := n.(tasks.ExternalWorker)
	if !ok {
		return false
	}

	_, isWorker := ew.WorkerTopic()

	return isWorker
}

// declaresIterationCorrelation reports whether the node says how a
// concurrently-waiting iteration of it is addressed by an arriving message
// (ADR-006, §2.9.3) — the declaration that makes a parallel fan-out over a
// Message unambiguous.
func declaresIterationCorrelation(n flow.Node) bool {
	_, ok := iterationKeyOf(n)

	return ok
}

// iterationKeyOf returns the name of the correlation key that the node declares for
// its iterations.
func iterationKeyOf(n flow.Node) (string, bool) {
	ic, ok := n.(interface {
		IterationCorrelation() (string, data.FormalExpression)
	})
	if !ok {
		return "", false
	}

	name, expr := ic.IterationCorrelation()

	return name, name != "" && expr != nil
}

// isInstantiatingTask reports whether n is a no-incoming instantiate ReceiveTask
// or instantiating Event-Based gateway — a valid process instantiation point on
// its own (ADR-015, §2.4; ADR-005, §2.12.4). Matched structurally: one check
// serves both, and the snapshot stays free of the gateways package.
func isInstantiatingTask(n flow.Node) bool {
	rt, ok := n.(interface{ Instantiate() bool })

	return ok && rt.Instantiate() && len(n.Incoming()) == 0
}

// hasInstantiationPoint reports whether a process with an EndEvent has an
// instantiation point: a StartEvent (BPMN §10.5.2), or a no-incoming instantiate
// ReceiveTask (ADR-015, §2.4) or instantiating Event-Based gateway (ADR-005,
// §2.12.4). A process without an EndEvent needs none.
func hasInstantiationPoint(seExists, eeExists, instStartExists bool) bool {
	return !eeExists || seExists || instStartExists
}

// cloneNode returns a clone of process node n, wrapping a clone failure with the
// node's identity. A node clone fails when a property is value-less and thus
// unclonable; a node without properties never errors.
func cloneNode(n flow.Node) (flow.Node, error) {
	cn, err := n.Clone()
	if err != nil {
		return nil, errs.New(
			errs.M("couldn't clone node %q", n.ID()),
			errs.C(errorClass, errs.BulidingFailed),
			errs.E(err))
	}

	return cn, nil
}

// Clone returns a per-instance copy of the Snapshot. Every node is cloned (its
// immutable configuration shared by reference, its runtime state fresh) and the
// flow graph is relinked between the clones, so an instance built from the clone
// mutates only its own nodes. Properties are cloned too — they carry per-instance
// mutable runtime state, so each instance owns its own. The genuinely immutable
// header — process id/name, correlation-key definitions and instantiating-start
// descriptors — is shared by reference. See ADR-009.
func (s *Snapshot) Clone() (*Snapshot, error) {
	props, err := data.CloneProperties(s.Properties)
	if err != nil {
		return nil, err
	}

	dobjs, err := dataobjects.CloneDataObjects(s.DataObjects)
	if err != nil {
		return nil, err
	}

	clone := Snapshot{
		ID:                  *foundation.NewID(),
		ProcessID:           s.ProcessID,
		ProcessName:         s.ProcessName,
		Nodes:               make(map[string]flow.Node, len(s.Nodes)),
		Properties:          props,
		DataObjects:         dobjs,
		IOSpec:              s.IOSpec,
		CorrelationKeys:     s.CorrelationKeys,
		InstantiatingStarts: s.InstantiatingStarts,
		HasConditionals:     s.HasConditionals,
		IterationKeys:       s.IterationKeys,
		Version:             s.Version,
	}

	// Clone every node (its immutable configuration shared by reference, its
	// runtime state fresh); the clone starts with empty flows and any default
	// flow still points at the original edge until wireClonedGraph remaps it.
	for id, n := range s.Nodes {
		cn, cerr := cloneNode(n)
		if cerr != nil {
			return nil, cerr
		}

		clone.Nodes[id] = cn
	}

	flows, err := flow.WireClonedGraph(clone.Nodes, s.Nodes, s.Flows)
	if err != nil {
		return nil, err
	}

	clone.Flows = flows

	return &clone, nil
}

// definitionPinner is a node whose event definitions differ between instances.
type definitionPinner interface {
	PinDefinitions(owner string) error
}

// PinDefinitions gives the event definitions of the whole graph, containers
// included, the ids of the process instance owner. Call it on a clone that belongs
// to the instance alone.
func (s *Snapshot) PinDefinitions(owner string) error {
	if owner == "" {
		return errs.New(
			errs.M("Snapshot.PinDefinitions: an empty owner isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	for _, n := range s.Nodes {
		if err := pinDefinitions(n, owner); err != nil {
			return err
		}
	}

	return nil
}

func pinDefinitions(n flow.Node, owner string) error {
	if p, ok := n.(definitionPinner); ok {
		if err := p.PinDefinitions(owner); err != nil {
			return err
		}
	}

	c, ok := n.(interface{ Nodes() []flow.Node })
	if !ok {
		return nil
	}

	for _, inner := range c.Nodes() {
		if err := pinDefinitions(inner, owner); err != nil {
			return err
		}
	}

	return nil
}
