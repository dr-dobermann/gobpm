package thresher

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/msgflow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// instanceStarter is the definition-level collaborator that turns an
// event-triggered start (a message or signal StartEvent; an instantiate
// ReceiveTask) into a new process instance (ADR-015, §2.2). It is registered on
// the engine EventHub as a persistent EventProcessor — one per instantiating
// start trigger of a process — so it fires for every matching message or signal
// broadcast and is never removed after a single fire. It owns no Instance state;
// on a fired event it asks the Thresher to launch a new instance born from that
// event.
type instanceStarter struct {
	thr       *Thresher
	snapshot  *snapshot.Snapshot
	startNode flow.Node
	eDef      flow.EventDefinition // message (optionally correlated) or signal (never)
	corrKey   *bpmncommon.CorrelationKey
	id        string
	// live says that the starter has its subscription. An event may have waited while its
	// version was removed or superseded (ADR-019, §2.5).
	live atomic.Bool
}

// ID returns the starter id (a fresh foundation id, distinct from any node or
// instance id).
func (s *instanceStarter) ID() string {
	return s.id
}

// ProcessEvent is called for every matching message or signal. It starts an instance, or
// finds that one has the conversation already (ADR-016, §2.3). An event that can't start
// one is logged and dropped, so that the next one is served (ADR-015, §2.2).
//
// While the engine is starting, the event waits. A signal waits by itself, because the
// instance that has thrown it goes on. If the engine is paused or stops, or the version has
// lost its automatic start, eventproc.ErrNotTaken is returned, and a message goes back to
// the broker.
func (s *instanceStarter) ProcessEvent(
	ctx context.Context,
	eDef flow.EventDefinition,
) error {
	if _, signal := s.eDef.(*events.SignalEventDefinition); signal && !s.thr.isOpen() {
		go func() {
			// nobody keeps a signal
			if err := s.serve(context.WithoutCancel(ctx), eDef); err != nil {
				s.thr.cfg.logger.Warn("a signal has started no instance: the engine or the process doesn't start any now",
					observability.AttrProcessID, s.snapshot.ProcessID,
					observability.AttrStartNodeID, s.startNode.ID(),
					observability.AttrEventDefinitionID, eDef.ID())
			}
		}()

		return nil
	}

	return s.serve(ctx, eDef)
}

// serve starts the instance as soon as the engine has started.
func (s *instanceStarter) serve(
	ctx context.Context,
	eDef flow.EventDefinition,
) error {
	if !s.thr.awaitOpen() {
		return eventproc.ErrNotTaken
	}

	err := s.start(ctx, eDef)
	if err == nil || errors.Is(err, eventproc.ErrNotTaken) {
		return err
	}

	// it has been stopped in between
	if s.thr.stopping() {
		return eventproc.ErrNotTaken
	}

	s.thr.cfg.logger.Error("an event has started no instance and is dropped",
		observability.AttrProcessID, s.snapshot.ProcessID,
		observability.AttrStartNodeID, s.startNode.ID(),
		observability.AttrEventDefinitionID, eDef.ID(),
		observability.AttrMessageName, s.messageName(),
		observability.AttrError, err.Error())

	return nil
}

// start derives the correlation key of the event (ADR-016, §2.2) and asks the Thresher for
// an instance.
func (s *instanceStarter) start(
	ctx context.Context,
	eDef flow.EventDefinition,
) error {
	key, err := s.deriveKey(ctx, eDef)
	if err != nil {
		return err
	}

	// A Parallel-start gate's messages MUST share the gate's correlation
	// information (ADR-005, §2.12.4). The gate's key is validated present at
	// registration, so an empty key here means the payload couldn't populate it
	// — a non-conformant message. It must not instantiate (the empty-key branch
	// would spawn a stuck, uncorrelatable instance); consume it instead. No
	// payload values are logged.
	if key == "" && parallelStart(s.startNode) {
		// A non-conformant message that correctly does not instantiate is a
		// standard-mandated expected no-op, not a degradation — Debug with the
		// reason, not Warn (ADR-022, §2.4 corollary).
		s.thr.cfg.logger.Debug(
			"instance-starter: message can't populate the Parallel-start "+
				"gate's correlation key — not instantiating (BPMN §10.6.6)",
			observability.AttrProcessID, s.snapshot.ProcessID,
			observability.AttrStartNodeID, s.startNode.ID(),
			observability.AttrMessageName, s.messageName())

		return nil
	}

	keyName := ""
	if s.corrKey != nil {
		keyName = s.corrKey.Name
	}

	s.thr.cfg.logger.Debug("instance-starter fired",
		observability.AttrStartNodeID, s.startNode.ID(),
		observability.AttrEventDefinitionID, eDef.ID(),
		observability.AttrCorrelationKey, keyName,
		observability.AttrCorrelationValue, key)

	// the expression of the key is the host's code, and the engine may have been paused
	// while it ran
	if s.thr.State() != Started || !s.live.Load() {
		return eventproc.ErrNotTaken
	}

	return s.thr.resolveAndLaunch(
		ctx, s.snapshot, s.startNode, eDef, keyName, key)
}

// deriveKey computes the incoming message's composite correlation key from the
// fired event's payload, or "" when the starter declares no CorrelationKey (or
// the key can't be fully resolved — an underivable key correlates nothing, so
// the message instantiates without dedup, ADR-016, §2.2; a Parallel-start gate
// is the exception: ProcessEvent refuses to instantiate on an empty key).
func (s *instanceStarter) deriveKey(
	ctx context.Context,
	eDef flow.EventDefinition,
) (string, error) {
	if s.corrKey == nil {
		return "", nil
	}

	var payload any
	if items := eDef.GetItemsList(); len(items) != 0 {
		payload = items[0].Structure().Get(ctx)
	}

	// Reached only when corrKey != nil, i.e. a correlated message starter; a
	// signal starter has corrKey == nil and returned above. So eDef is a message
	// definition here — checked rather than assumed, because deriving a
	// correlation key from the wrong definition would route the message to the
	// wrong instance instead of failing.
	med, isMessage := s.eDef.(*events.MessageEventDefinition)
	if !isMessage {
		return "", errs.Invariant("a correlated starter carries a %T, not a message definition", s.eDef)
	}

	key, ok, err := msgflow.DeriveKey(ctx, s.thr.cfg.ExpressionEngine(),
		s.corrKey, med.Message(), payload)
	if err != nil {
		return "", err
	}

	if !ok {
		return "", nil
	}

	return key, nil
}

// parallelStart reports whether n is a Parallel-start event-based gateway (the
// same structural assertion the instance seeding uses).
func parallelStart(n flow.Node) bool {
	ps, ok := n.(interface{ ParallelStart() bool })

	return ok && ps.ParallelStart()
}

// messageName returns the name of the message the starter subscribes to, or ""
// for a non-message starter — safe log detail (never payload).
func (s *instanceStarter) messageName() string {
	if med, ok := s.eDef.(*events.MessageEventDefinition); ok {
		return med.Message().Name()
	}

	return ""
}

// scanInstantiatingStarts wraps each of the snapshot's precomputed instantiating
// start descriptors (snapshot.InstantiatingStarts, discovered once in
// snapshot.New) into an instanceStarter, binding the engine: the live Thresher and
// a fresh starter id. It builds the starters but does not register them — the
// Thresher decides when (auto mode, at the later of RegisterProcess/Run) and
// whether (manual mode registers none, ADR-015, §2.2).
//
// It is an unexported helper called only by RegisterProcess with a freshly built
// snapshot and the live Thresher, so it takes both as guaranteed non-nil.
func scanInstantiatingStarts(s *snapshot.Snapshot, thr *Thresher) []*instanceStarter {
	starters := make([]*instanceStarter, 0, len(s.InstantiatingStarts))

	for _, is := range s.InstantiatingStarts {
		starters = append(starters, &instanceStarter{
			thr:       thr,
			snapshot:  s,
			startNode: is.StartNode,
			eDef:      is.EventDef,
			corrKey:   is.CorrelationKey,
			id:        foundation.GenerateID(),
		})
	}

	return starters
}

// triggerName returns the human-readable trigger name of a starter's definition:
// the message name for a message starter, the signal name for a signal starter,
// or "" for any other kind.
func triggerName(eDef flow.EventDefinition) string {
	switch d := eDef.(type) {
	case *events.MessageEventDefinition:
		if m := d.Message(); m != nil {
			return m.Name()
		}

	case *events.SignalEventDefinition:
		if s := d.Signal(); s != nil {
			return s.Name()
		}
	}

	return ""
}

// interface check
var _ eventproc.EventProcessor = (*instanceStarter)(nil)
