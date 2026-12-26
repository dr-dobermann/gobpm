package activities

import (
	"context"
	"fmt"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/dataflow"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

// task is common parent of all Tasks.
type task struct {
	activity

	multyInstance bool
}

// newTask creates a new Task and returns its pointer on success or
// error on failure.
func newTask(
	name string,
	taskOpts ...options.Option,
) (*task, error) {
	if err := options.CheckNil("activities.newTask", taskOpts...); err != nil {
		return nil, err
	}

	var (
		actOpts = make([]options.Option, 0, len(taskOpts))
		mInst   = multyInstance(false)
	)

	for _, to := range taskOpts {
		switch o := to.(type) {
		case taskOption:
			err := o(&mInst)
			if err != nil {
				return nil, err
			}
		default:
			actOpts = append(actOpts, to)
		}
	}

	a, err := newActivity(name, actOpts...)
	if err != nil {
		return nil, err
	}

	return &task{
			activity:      *a,
			multyInstance: bool(mInst),
		},
		err
}

// clone returns a per-instance copy of the task: the embedded activity is cloned
// (config shared by reference, fresh shell, zero dataPath) and the
// multyInstance flag is copied as configuration.
func (t *task) clone() (task, error) {
	a, err := t.activity.clone()
	if err != nil {
		return task{}, err
	}

	return task{
		activity:      a,
		multyInstance: t.multyInstance,
	}, nil
}

// IsMultyinstance returns Task multyinstance settings.
func (t *task) IsMultyinstance() bool {
	return t.multyInstance
}

// --------------------- flow.ActivityNode interface ---------------------------

func (t *task) ActivityType() flow.ActivityType {
	return flow.TaskActivity
}

// ------------------ exec.NodeDataConsumer interface --------------------------

// LoadData instantiates the Task's inputs, outputs and properties in the
// execution frame and fills the input instances from the Task's incoming
// data associations. The IoSpec definitions on the node stay untouched —
// every execution works on its own instances (ADR-010 §2.3).
func (t *task) LoadData(ctx context.Context, f exec.Frame) error {
	if err := t.instantiateData(f); err != nil {
		return err
	}

	// an input gates the activity's start unless it is optional or
	// while-executing (ADR-011 v.2 §2.2). InputSet is the input parameter list.
	gating := data.RequiredItemIDs(t.IoSpec.InputSet())

	dii := f.Inputs()

	for _, ia := range t.dataAssociations[data.Input] {
		index := slices.IndexFunc(
			dii,
			func(i *data.Parameter) bool {
				return ia.TargetItemDefID() == i.ItemDefinition().ID()
			})
		if index == -1 {
			return errs.New(
				errs.M("couldn't find task input for association's %q target %q",
					ia.ID(), ia.TargetItemDefID()),
				errs.C(errorClass),
				errs.D(observability.AttrNodeName, t.Name()))
		}

		// the shared copy path (SRD-094 FR-3): a DataStoreReference source
		// reads the engine-global Data Store (SRD-068 FR-4), any other is
		// THIS instance's DataObject resolved from the frame's scope by name
		// (SRD-063 FR-5); a required input it cannot fill fails fast.
		if err := dataflow.FillInput(
			ctx, f, ia, dii[index], gating, t.owner()); err != nil {
			return err
		}
	}

	// the start-gate: every required input must now be available — this also
	// catches a required input with no association to fill it.
	for _, in := range dii {
		if !gating[in.ItemDefinition().ID()] {
			continue
		}

		if in.State().Name() != data.ReadyDataState.Name() {
			return errs.New(
				errs.M("required input %q of task %q is unavailable "+
					"(gobpm does not wait for data)",
					in.Name(), t.Name()),
				errs.C(errorClass, errs.ConditionFailed))
		}
	}

	return nil
}

// instantiateData builds the per-execution instances of the Task's data
// definitions in the frame: inputs, outputs, and properties.
func (t *task) instantiateData(f exec.Frame) error {
	// Parameters only rejects a Direction that is neither data.Input nor
	// data.Output, and both call sites here pass the constants — so this is an
	// invariant violation, not a runtime failure, and it reports as one
	// (FIX-034's errs.Invariant). Reporting rather than panicking keeps a
	// faulted instance from taking down an engine that is serving others.
	inputs, err := t.IoSpec.Parameters(data.Input)
	if err != nil {
		return errs.Invariant("task %q: Input rejected: %w", t.Name(), err)
	}

	if err = f.InstantiateInputs(inputs); err != nil {
		return errs.New(
			errs.M("couldn't instantiate task inputs"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrNodeName, t.Name()),
			errs.E(err))
	}

	outputs, err := t.IoSpec.Parameters(data.Output)
	if err != nil {
		return errs.Invariant("task %q: Output rejected: %w", t.Name(), err)
	}

	if err := f.InstantiateOutputs(outputs); err != nil {
		return errs.New(
			errs.M("couldn't instantiate task outputs"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrNodeName, t.Name()),
			errs.E(err))
	}

	props := make([]*data.Property, 0, len(t.properties))
	for _, p := range t.properties {
		props = append(props, p)
	}

	if err := f.LoadProperties(props); err != nil {
		return errs.New(
			errs.M("couldn't load task properties"),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrNodeName, t.Name()),
			errs.E(err))
	}

	return nil
}

// ------------------ exec.NodeDataProducer interface --------------------------

// UploadData fills the not-Ready output instances of the execution frame and
// pushes the Task's outgoing data associations from those instances.
func (t *task) UploadData(ctx context.Context, f exec.Frame) error {
	doo, err := t.updateOutputs(ctx, f)
	if err != nil {
		return errs.New(
			errs.M("couldn't get output parameters for task", t.Name(), t.ID()),
			errs.C(errorClass, errs.ObjectNotFound),
			errs.E(err))
	}

	for _, oa := range t.dataAssociations[data.Output] {
		index := slices.IndexFunc(doo,
			func(o *data.Parameter) bool {
				return oa.HasSourceID(o.Subject().ID())
			})

		if index == -1 {
			return errs.New(
				errs.M("couldn't find task's %q[%s] output for association %q",
					t.Name(), t.ID(), oa.ID()),
				errs.C(errorClass, errs.ObjectNotFound))
		}

		// the shared copy path (SRD-094 FR-3): a DataStoreReference target
		// writes the engine-global Data Store (SRD-068 FR-4), any other is
		// THIS instance's DataObject updated in place (SRD-063 FR-5); an
		// optional output that wasn't produced has no value to push.
		if err := dataflow.PushOutput(
			ctx, f, oa, doo[index], t.owner()); err != nil {
			return err
		}
	}

	return nil
}

// owner labels the task in the shared copy path's errors.
func (t *task) owner() string {
	return fmt.Sprintf("task %q[%s]", t.Name(), t.ID())
}

// updateOutputs checks the frame's output instances and fills every not-Ready
// one from the frame's resolution (puts, inputs, container walk). It is the
// completion-gate (ADR-011 v.2 §2.2): a required output that cannot be produced
// is an error — gobpm never silently produces nothing — while an optional output
// may be left Unavailable.
func (t *task) updateOutputs(
	ctx context.Context,
	f exec.Frame,
) ([]*data.Parameter, error) {
	oo := f.Outputs()
	required := data.RequiredItemIDs(t.IoSpec.OutputSet())

	for _, o := range oo {
		if o.State().Name() == data.ReadyDataState.Name() {
			continue
		}

		id := o.ItemDefinition().ID()

		d, err := f.GetDataByID(id)
		if err != nil || d.State().Name() != data.ReadyDataState.Name() {
			// the output wasn't produced: a required output is an error, an
			// optional one may be absent.
			if required[id] {
				return nil,
					fmt.Errorf("required output #%s of task %q was not produced",
						id, t.Name())
			}

			continue
		}

		if err := data.CopyValue(ctx, o.Value(), d.Value()); err != nil {
			return nil,
				fmt.Errorf("couldn't update task output #%s: %w", id, err)
		}

		if err := o.UpdateState(data.ReadyDataState); err != nil {
			return nil,
				fmt.Errorf("couldn't set task output #%s state to Ready: %w",
					id, err)
		}
	}

	return oo, nil
}

// --------------------- flow.AssociationSource --------------------------------

// Outputs returns a list of output parameters of the Task
func (t *task) Outputs() []*data.ItemAwareElement {
	return t.getParams(data.Output)
}

// BindOutgoing adds new outgoing data association.
func (t *task) BindOutgoing(oa *data.Association) error {
	return t.bindAssociation(oa, data.Output)
}

// getParams returns a list of the Task parameters input or output according to
// direction dir.
func (t *task) getParams(dir data.Direction) []*data.ItemAwareElement {
	params, err := t.IoSpec.Parameters(dir)
	if err != nil {
		// getParams is called only with the data.Input/data.Output constants
		// (Outputs/Inputs) — Parameters cannot fail here unless the Direction
		// constants are broken; fail loudly (FIX-028) instead of reporting a
		// parameterless task.
		errs.Panic(err)
	}
	pp := make([]*data.ItemAwareElement, 0, len(params))
	for _, p := range params {
		pp = append(pp, &p.ItemAwareElement)
	}

	return pp
}

// bindAssociation binds data association to the Task according to dir either
// input or output.
func (t *task) bindAssociation(a *data.Association, dir data.Direction) error {
	if a == nil {
		return fmt.Errorf("couldn't bind empty association")
	}

	if slices.ContainsFunc(
		t.dataAssociations[dir],
		func(da *data.Association) bool {
			return da.ID() == a.ID()
		}) {
		return fmt.Errorf("association #%s already binded", a.ID())
	}

	// TODO: Consider checking existence of parameter equal to
	// a source or target.

	t.dataAssociations[dir] = append(
		t.dataAssociations[dir], a)

	return nil
}

// --------------------- flow.AssociationTarget --------------------------------

// Inputs returns list of input parameters's ItemAwareElements.
func (t *task) Inputs() []*data.ItemAwareElement {
	return t.getParams(data.Input)
}

// BindIncoming adds new incoming data association to the Task.
func (t *task) BindIncoming(ia *data.Association) error {
	return t.bindAssociation(ia, data.Input)
}

// -----------------------------------------------------------------------------

// interfaces check
var (
	_ flow.ActivityNode      = (*task)(nil)
	_ exec.NodeDataConsumer  = (*task)(nil)
	_ exec.NodeDataProducer  = (*task)(nil)
	_ flow.AssociationSource = (*task)(nil)
	_ flow.AssociationTarget = (*task)(nil)
)
