package activities

import (
	"context"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"reflect"
	"strings"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/interactor"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	hi "github.com/dr-dobermann/gobpm/pkg/model/hinteraction"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

const (
	unspecifiedImpl = "##unspecified"
)

// UserTask is a typical "workflow" Task where a human performer performs
// the Task with the assistance of a software application. The lifecycle of
// the Task is managed by a software component (called task manager) and is
// typically executed in the context of a Process.
//
// The User Task can be implemented using different technologies, specified
// by the implementation attribute. Besides the Web service technology, any
// technology can be used. A User Task for instance can be implemented using
// WSHumanTask by setting the implementation attribute to
// “http://docs.oasis-open.org/ns/bpel4people/ws-humantask/protocol/ 200803.”
//
// The User Task inherits the attributes and model associations of Activity
// (see Table 10.3). Table 10.13 presents the additional attributes and model
// associations of the User Task. If implementations extend these attributes
// (e.g., to introduce subjects or descriptions with presentation parameters),
// they SHOULD use attributes defined by the OASIS WSHumanTask specification.
type UserTask struct {
	outputs   *bpmncommon.Resource
	renderers []hi.Renderer

	// The authorization triad (ADR-020 §2.5): up to one Assignment per slot,
	// each either static identifiers or a FormalExpression. The single source of
	// truth for who may read/complete the task; coexists with the generic
	// activity Roles(). Read by Authorize (user_task_authz.go), never mutated
	// after construction, so shared by reference on Clone.
	assignee        *hi.Assignment
	candidateUsers  *hi.Assignment
	candidateGroups *hi.Assignment

	// completedOutputs holds the outputs a completion delivered (set by
	// ProcessEvent on the track goroutine, read by Exec on the same goroutine
	// right after). Runtime-only — nil until completion, not copied on Clone.
	completedOutputs []data.Data

	task

	// taskPriority is BPMN's Table 10.14 instance attribute. The standard gives
	// it no scale, direction or default and nothing in §13 reads it, so the
	// engine carries and reports it and acts on it nowhere (ADR-020 v.3 §2.11).
	// Immutable after construction, so copied by value on Clone. It trails every
	// pointer-bearing field, including the embedded task, so it falls outside
	// the prefix the GC must scan (fieldalignment).
	taskPriority int
}

// NewUserTask tries to create a new UserTask with name and options.
//
// It accepts the option FAMILIES below — that is what the constructor
// dispatches on, so an option added to one of these families is accepted here
// whether or not it is named. The members listed are today's; the family is the
// contract (FIX-034 §3.2.5). This block previously named only the first and
// last families, which is how the Camunda triad options went undocumented when
// SRD-034 added them.
//
//   - UsrTaskOption — WithRenderer, WithOutput, WithAssignee / WithAssigneeExpr,
//     WithCandidateUsers / WithCandidateUsersExpr,
//     WithCandidateGroups / WithCandidateGroupsExpr
//
//   - taskOption — WithMultyInstance
//
//   - ActivityOption — WithLoop, WithCompensation, WithStartQuantity,
//     WithCompletionQuantity, WithParameters, WithoutParams
//
//   - data.PropertyOption — the process-data property options
//
//   - RoleOption — WithRoles. A UserTask rejected this family until SRD-075,
//     which is why a declared HumanPerformer / PotentialOwner could not reach
//     the one task type whose eligibility they decide (ADR-020 v.3 §2.5.4).
//
//   - foundation.BaseOption — WithID, WithDoc
//
//     activity options:
//
//   - WithMultyInstance
//
//   - WithCompensation
//
//   - WithLoop
//
//   - WithStartQuantity
//
//   - WithCompletionQuantity
//
//   - WithParameters
//
//   - WithoutParams
//
//     data options:
//
//   - WithProperties
func NewUserTask(
	name string,
	userTaskOpts ...options.Option,
) (*UserTask, error) {
	if err := options.CheckNil("activities.NewUserTask", userTaskOpts...); err != nil {
		return nil, err
	}

	utc := usrTaskConfig{
		name:      strings.TrimSpace(name),
		renderers: []hi.Renderer{},
		taskOpts:  []options.Option{},
	}

	for _, o := range userTaskOpts {
		switch opt := o.(type) {
		case foundation.BaseOption, ActivityOption, taskOption,
			data.PropertyOption, RoleOption:
			utc.taskOpts = append(utc.taskOpts, opt)

		case UsrTaskOption:
			if err := opt(&utc); err != nil {
				return nil,
					errs.New(
						errs.M("UserTask option applying failed"),
						errs.C(errorClass, errs.BulidingFailed),
						errs.E(err))
			}

		default:
			return nil,
				errs.New(
					errs.M("invalid option type"),
					errs.C(errorClass, errs.TypeCastingError),
					errs.D("option_type", reflect.TypeOf(opt).String()))
		}
	}

	return utc.newUsrTask()
}

// Implementation returns the UserTask implementations.
func (ut *UserTask) Implementation() []string {
	if len(ut.renderers) == 0 {
		return []string{unspecifiedImpl}
	}

	imps := make([]string, len(ut.renderers))
	for i, r := range ut.renderers {
		imps[i] = r.Implementation()
	}

	return imps
}

// Renderers returns all renders registered for the UserTask.
func (ut *UserTask) Renderers() []hi.Renderer {
	return append([]hi.Renderer{}, ut.renderers...)
}

// TaskPriority returns the task's priority — BPMN's Table 10.14 instance
// attribute (§10.3.4.1), whose entire normative text is "Returns the priority of
// the User Task".
//
// The standard supplies no scale, no direction, no default and no behavior that
// reads it, so the engine supplies none either: the value is reported to the
// distributor on TaskInfo for an embedder to order its own inbox by, and drives
// no engine decision (ADR-020 v.3 §2.11). Zero when unset.
func (ut *UserTask) TaskPriority() int {
	return ut.taskPriority
}

// Outputs returns outputs expected from renderers. It returns nil for a task
// without an output resource, as a UserTask built without NewUserTask is.
func (ut *UserTask) Outputs() []*bpmncommon.ResourceParameter {
	if ut.outputs == nil {
		return nil
	}

	return ut.outputs.Parameters()
}

// ----------------------- flow.Node interface --------------------------------

// Node returns the UserTask as a flow node.
func (ut *UserTask) Node() flow.Node {
	return ut
}

// Clone returns a per-instance copy of the UserTask. The embedded task is cloned
// (config shared by reference, fresh activity shell); the outputs resource and
// renderers are shared by reference as immutable configuration.
func (ut *UserTask) Clone() (flow.Node, error) {
	t, err := ut.clone()
	if err != nil {
		return nil, err
	}

	return &UserTask{
		task:            t,
		outputs:         ut.outputs,
		renderers:       ut.renderers,
		assignee:        ut.assignee,
		candidateUsers:  ut.candidateUsers,
		candidateGroups: ut.candidateGroups,
		taskPriority:    ut.taskPriority,
	}, nil
}

// ------------------------ flow.Task interface -------------------------------

// TaskType returns the task type for UserTask.
func (ut *UserTask) TaskType() flow.TaskType {
	return flow.UserTask
}

// ----------------------exec.NodeExecutor interface --------------------------

// Exec binds the outputs a completed UserTask delivered — stored by ProcessEvent
// when the completion event reached the parked track — into the execution frame,
// then advances onto the outgoing flow(s). A UserTask is a wait node: it parked
// (checkNodeType marks it a human task), was announced to the TaskDistributor,
// and resumed only on an authorized, validated Complete (ADR-020 §2.1, §2.4). So
// Exec is reached exactly once, after acceptance; it never blocks.
func (ut *UserTask) Exec(
	ctx context.Context,
	re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	if len(ut.completedOutputs) > 0 {
		if err := re.Put(ut.completedOutputs...); err != nil {
			return nil,
				errs.New(
					errs.M("user task completion output binding failed"),
					errs.C(errorClass, errs.OperationFailed),
					errs.D(observability.AttrTaskID, ut.ID()),
					errs.E(err))
		}
	}

	return ut.selectOutgoing(ctx, re)
}

// ------------------ eventproc.EventProcessor interface ----------------------

// ProcessEvent receives the synthetic completion event the instance loop delivers
// to the parked track and stores its outputs for Exec to bind. It runs on the
// track goroutine (via deliver); the outputs were already authorized and
// validated by the loop (ADR-020 §2.4), so it only records them.
func (ut *UserTask) ProcessEvent(
	_ context.Context,
	eDef flow.EventDefinition,
) error {
	tc, ok := eDef.(*interactor.TaskCompletion)
	if !ok {
		return errs.New(
			errs.M("user task %q expects a task-completion event", ut.ID()),
			errs.C(errorClass, errs.TypeCastingError),
			errs.D(observability.AttrTaskID, ut.ID()),
			errs.D(observability.AttrEventDefinitionType, string(eDef.Type())))
	}

	ut.completedOutputs = tc.Outputs()

	return nil
}

// ----------------------------------------------------------------------------

// interfaces check
var (
	_ flow.Node                = (*UserTask)(nil)
	_ flow.Task                = (*UserTask)(nil)
	_ exec.NodeExecutor        = (*UserTask)(nil)
	_ interactor.HumanTask     = (*UserTask)(nil)
	_ eventproc.EventProcessor = (*UserTask)(nil)
)

// Dehydratable reports that a parked UserTask releases the instance's
// goroutines (ADR-007 v.2 §2.4): a human task is a passive wait, often for
// hours or days, and its holder (the task distributor) can wake the instance.
func (ut *UserTask) Dehydratable(context.Context, renv.RuntimeEnvironment) bool {
	return true
}
