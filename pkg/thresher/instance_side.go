package thresher

import (
	"context"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// instanceSide is the engine as its instances see it. While the engine is starting, the
// recovered instances work already: they wait for events, throw them and call processes.
// The host, which has the Thresher itself, is refused until then (ADR-002, §4.8).
type instanceSide struct {
	*Thresher
}

// RegisterEvent implements eventproc.EventProducer.
func (s instanceSide) RegisterEvent(
	ep eventproc.EventProcessor, eDef flow.EventDefinition,
) error {
	if err := s.mayWork(); err != nil {
		return err
	}

	return s.eventHub.RegisterEvent(ep, eDef)
}

// UnregisterEvent implements eventproc.EventProducer. A wait can be given up on a paused
// engine too (ADR-013, §2.5).
func (s instanceSide) UnregisterEvent(
	ep eventproc.EventProcessor, eDefID string,
) error {
	if s.hubWorks() {
		return s.eventHub.UnregisterEvent(ep, eDefID)
	}

	return s.Thresher.UnregisterEvent(ep, eDefID)
}

// PropagateEvent implements eventproc.EventProducer.
func (s instanceSide) PropagateEvent(
	ctx context.Context, eDef flow.EventDefinition,
) error {
	if err := s.mayWork(); err != nil {
		return err
	}

	return s.propagate(ctx, eDef)
}

// InvokeProcess implements exec.ProcessInvoker.
func (s instanceSide) InvokeProcess(
	ctx context.Context, call exec.ProcessCall,
) (exec.ChildProcess, error) {
	if err := checkCall(ctx, call); err != nil {
		return nil, err
	}

	if err := s.mayWork(); err != nil {
		return nil, err
	}

	return s.invoke(ctx, call)
}

// mayWork refuses what an instance begins on an engine that is paused or stops.
func (s instanceSide) mayWork() error {
	if s.hubWorks() {
		return nil
	}

	return errs.New(
		errs.M("thresher is not started"),
		errs.C(errorClass, errs.InvalidState),
		errs.D("current_state", s.State().String()))
}

var (
	_ eventproc.EventProducer = instanceSide{}
	_ exec.ProcessInvoker     = instanceSide{}
)
