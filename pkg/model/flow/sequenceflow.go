package flow

import (
	"errors"
	"reflect"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

type (
	// SequenceSource implemented by the Nodes which could be a source of the sequence
	// flow.
	SequenceSource interface {
		Node

		SupportOutgoingFlow(sf *SequenceFlow) error
	}

	// SequenceTarget impmemented by the Nodes which accepts incomng sequence flows.
	SequenceTarget interface {
		Node

		AcceptIncomingFlow(sf *SequenceFlow) error
	}

	// DefaultFlowHolder is implemented by the Nodes that carry a default
	// sequence flow (gateways). Per-instance snapshot cloning uses it to remap
	// the default flow onto the cloned edge once the graph has been relinked.
	DefaultFlowHolder interface {
		Node

		DefaultFlow() *SequenceFlow
		UpdateDefaultFlow(f *SequenceFlow) error
	}
)

// SequenceFlow is used to show the order of Flow Elements in a Process or
// a Choreography. Each Sequence Flow has only one source and only one target.
// The source and target MUST be from the set of the following Flow Elements:
// Events (Start, Intermediate, and End), Activities (Task and Sub-Process;
// for Processes), Choreography Activities (Choreography Task and
// Sub-Choreography; for Choreographies), and Gateways.
type SequenceFlow struct {
	source              SequenceSource
	target              SequenceTarget
	conditionExpression data.FormalExpression
	BaseElement
}

// Link creates a new sequence flow between two Nodes.
// if source node is in a Container, Link also adds created sequence flow
// inte the same Containier.
// Possible options are:
//   - foundation.WithID
//   - foundation.WithDoc
//   - options.WithName
//   - flow.WithCondition
func Link(
	src SequenceSource,
	trg SequenceTarget,
	flowOptions ...options.Option,
) (*SequenceFlow, error) {
	if src == nil {
		return nil,
			errs.New(
				errs.M("flow source couldn't be empty"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if trg == nil {
		return nil,
			errs.New(
				errs.M("flow target shouldn't be empty"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	return newSequenceFlow(src, trg, flowOptions...)
}

// newSequenceFlow creates a new SequenceFlow which connects src and trg
// BaseNodes. On success it returns the new SequenceFlow pointer.
// In case of failrue it returns an error.
func newSequenceFlow(
	src SequenceSource,
	trg SequenceTarget,
	opts ...options.Option,
) (*SequenceFlow, error) {
	if err := options.CheckNil("flow.newSequenceFlow", opts...); err != nil {
		return nil, err
	}

	fc := sflowConfig{
		src:               src,
		trg:               trg,
		putInSrcContainer: true,
		baseOpts:          []options.Option{},
	}

	ee := []error{}

	addErr := func(err error) {
		if err != nil {
			ee = append(ee, err)
		}
	}

	for _, opt := range opts {
		switch o := opt.(type) {
		case options.NameOption: // *sflowConfig implements options.NameConfigurator
			addErr(o(&fc))

		case sflowOption:
			addErr(o(&fc))

		case foundation.BaseOption:
			fc.baseOpts = append(fc.baseOpts, o)

		default:
			ee = append(ee,
				errs.New(
					errs.M("invalid option for SequenceFlow: %s",
						reflect.TypeOf(o).String()),
					errs.C(errorClass, errs.TypeCastingError)))
		}
	}

	if len(ee) != 0 {
		return nil, errors.Join(ee...)
	}

	sf, err := fc.newSequenceFlow()
	if err != nil {
		return nil, err
	}

	if err := connect(sf, src, trg); err != nil {
		return nil, err
	}

	if fc.putInSrcContainer {
		if fc.src.Container() != nil {
			if err := fc.src.Container().Add(sf); err != nil {
				return nil, err
			}
		}
	}

	return sf, nil
}

// CloneFlow rebuilds an edge between two cloned nodes for a per-instance node
// graph. It creates a SequenceFlow that preserves orig's id and condition, sets
// its source/target to the passed clones and wires it into both nodes' flow maps
// via AddFlow. Unlike newSequenceFlow it performs no container insertion: clones
// carry no shared container, so a Container().Add must not fire.
func CloneFlow(
	orig *SequenceFlow,
	src SequenceSource,
	trg SequenceTarget,
) (*SequenceFlow, error) {
	if orig == nil {
		return nil,
			errs.New(
				errs.M("CloneFlow: a nil original SequenceFlow isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if src == nil {
		return nil,
			errs.New(
				errs.M("CloneFlow: a nil flow source isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	if trg == nil {
		return nil,
			errs.New(
				errs.M("CloneFlow: a nil flow target isn't allowed"),
				errs.C(errorClass, errs.EmptyNotAllowed))
	}

	sf := SequenceFlow{
		BaseElement:         orig.cloneIdentity(),
		source:              src,
		target:              trg,
		conditionExpression: orig.conditionExpression,
	}

	// dir is a valid constant and sf is non-nil, so AddFlow is not expected to
	// fail — but pkg/model has no logger, so the error is propagated rather than
	// discarded: if the invariant ever breaks it surfaces instead of vanishing
	// (ADR-022 v.1 §2.3, logger-less carve-out).
	if err := src.AddFlow(&sf, data.Output); err != nil {
		return nil, err
	}

	if err := trg.AddFlow(&sf, data.Input); err != nil {
		return nil, err
	}

	return &sf, nil
}

// MustCloneFlow is the panicking form of CloneFlow for callers that have
// already validated their arguments (e.g. per-instance snapshot cloning over a
// consistent graph). It panics if CloneFlow returns an error.
func MustCloneFlow(orig *SequenceFlow, src SequenceSource, trg SequenceTarget) *SequenceFlow {
	sf, err := CloneFlow(orig, src, trg)
	if err != nil {
		errs.Panic(err)
	}

	return sf
}

// checkConnections tests if it possible to connect src with trg via sf.
func checkConnections(
	sf *SequenceFlow,
	src SequenceSource,
	trg SequenceTarget,
) error {
	if err := sf.Validate(); err != nil {
		return err
	}

	// check possibility to use sf as source of the flow
	if err := src.SupportOutgoingFlow(sf); err != nil {
		return err
	}

	// check possibility to use trg as target of the sf flow.
	if err := trg.AcceptIncomingFlow(sf); err != nil {
		return err
	}

	return nil
}

// connect check connection and, on succes, connects src with trg through sf.
func connect(sf *SequenceFlow, src SequenceSource, trg SequenceTarget) error {
	if err := checkConnections(sf, src, trg); err != nil {
		return err
	}

	// join source and targed with flow
	if err := src.AddFlow(sf, data.Output); err != nil {
		return err
	}

	if err := trg.AddFlow(sf, data.Input); err != nil {
		return err
	}

	return nil
}

// Validate checks if the sequence flow and its ends belongs to the same
// container.
func (f *SequenceFlow) Validate() error {
	// sequence, source and target should belong to the same container
	// or has no container for all of them.
	cntr := f.container

	// ignore empty flow container if its not set yet.
	if cntr == nil {
		cntr = f.source.Container()
	}

	if (cntr != nil &&
		(f.source.Container() != cntr ||
			f.target.Container() != cntr)) ||
		(cntr == nil &&
			(f.source.Container() != nil ||
				f.target.Container() != nil)) {
		return errs.New(
			errs.M("sequence flow, source and target should belong to the "+
				"same or nil container"),
			errs.C(errorClass, errs.BulidingFailed),
			errs.D("flow_container", getContainerID(cntr)),
			errs.D("source_container",
				getContainerID(f.source.Container())),
			errs.D("target_container",
				getContainerID(f.target.Container())))
	}

	return nil
}

// getContainerId returns the container id if its not nil.
func getContainerID(c Container) string {
	if c == nil {
		return "<nil>"
	}

	return c.ID()
}

// Source returns the Source of the SequenceFlow.
func (f *SequenceFlow) Source() SequenceSource {
	return f.source
}

// Target returns the Target of the SequenceFlow.
func (f *SequenceFlow) Target() SequenceTarget {
	return f.target
}

// Condition returns the condition expression  of the SequenceFlow.
func (f *SequenceFlow) Condition() data.FormalExpression {
	return f.conditionExpression
}

// ------------------------- Element interface ---------------------------------

// EType returns element type of the SequenceFlow.
func (f *SequenceFlow) EType() ElementType {
	return SequenceBaseElement
}

// -----------------------------------------------------------------------------

// interfaces check
var (
	_ Element = (*SequenceFlow)(nil)
)
