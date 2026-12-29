package gateways

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// Triple is one disjunct of a ComplexGateway's activation rule (ADR-005, §2.11):
// the join fires when cond holds (nil = always true), count incoming flows have
// arrived, and every required incoming flow is among the arrived. The bare threshold
// "N of M" is a triple with no guard and no required flows.
type Triple struct {
	cond     data.FormalExpression
	required []string
	count    int
}

// TripleOption configures a Triple built by NewTriple.
type TripleOption func(*Triple) error

// NewTriple builds one activation disjunct requiring count arrivals, refined by
// WithGuard / WithRequired. It rejects count < 1 and count < len(requiredFlows) — a
// triple can't name more flows than it counts.
func NewTriple(count int, opts ...TripleOption) (Triple, error) {
	t := Triple{count: count}

	for i, o := range opts {
		if o == nil {
			return Triple{}, errs.New(
				errs.M("NewTriple: option #%d is nil", i),
				errs.C(errorClass, errs.InvalidParameter))
		}

		if err := o(&t); err != nil {
			return Triple{},
				errs.New(
					errs.M("NewTriple: option failed"),
					errs.C(errorClass, errs.BulidingFailed),
					errs.E(err))
		}
	}

	if t.count < 1 {
		return Triple{},
			errs.New(
				errs.M("NewTriple: count must be >= 1"),
				errs.C(errorClass, errs.InvalidParameter),
				errs.D("count", strconv.Itoa(t.count)))
	}

	if t.count < len(t.required) {
		return Triple{},
			errs.New(
				errs.M("NewTriple: count must be >= the number of required flows"),
				errs.C(errorClass, errs.InvalidParameter),
				errs.D("count", strconv.Itoa(t.count)),
				errs.D("required", strconv.Itoa(len(t.required))))
	}

	return t, nil
}

// WithGuard adds a process-data guard to a Triple; a nil condition is rejected (an
// unconditional triple simply omits the guard).
func WithGuard(cond data.FormalExpression) TripleOption {
	return func(t *Triple) error {
		if cond == nil {
			return errs.New(
				errs.M("WithGuard: a nil condition isn't allowed"),
				errs.C(errorClass, errs.InvalidParameter))
		}

		t.cond = cond

		return nil
	}
}

// WithRequired pins the incoming flows that must be among the arrived for the Triple
// to fire (gate-identity activation). A blank id and one that is named twice are
// rejected.
func WithRequired(incomingFlowIDs ...string) TripleOption {
	return func(t *Triple) error {
		if len(incomingFlowIDs) == 0 {
			return errs.New(
				errs.M("WithRequired: at least one incoming flow id expected"),
				errs.C(errorClass, errs.InvalidParameter))
		}

		for _, id := range incomingFlowIDs {
			if strings.TrimSpace(id) == "" {
				return errs.New(
					errs.M("WithRequired: an empty flow id isn't allowed"),
					errs.C(errorClass, errs.InvalidParameter))
			}

			if slices.Contains(t.required, id) {
				return errs.New(
					errs.M("WithRequired: the flow %q is named twice", id),
					errs.C(errorClass, errs.InvalidParameter))
			}

			t.required = append(t.required, id)
		}

		return nil
	}
}

// complexConfig collects the Complex-specific activation rule during construction.
type complexConfig struct {
	activation []Triple
	set        bool
}

// Validate requires that an activation rule was supplied.
func (cc *complexConfig) Validate() error {
	if !cc.set || len(cc.activation) == 0 {
		return errs.New(
			errs.M("complex gateway requires an activation rule "+
				"(WithActivationThreshold or WithActivation)"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	return nil
}

// ComplexOption configures a ComplexGateway's activation rule. It satisfies
// options.Option so it can be passed alongside the base/gateway options.
type ComplexOption func(*complexConfig) error

// Option marks ComplexOption as an options.Option; NewComplexGateway applies it
// by calling the func directly after its type-assertion matches.
func (ComplexOption) Option() {}

// IsNil reports whether the ComplexOption is a nil function.
func (o ComplexOption) IsNil() bool {
	return o == nil
}

// WithActivationThreshold sets a single guard-less threshold triple ("N of M").
// Mutually exclusive with WithActivation.
func WithActivationThreshold(n int) ComplexOption {
	return func(cc *complexConfig) error {
		if cc.set {
			return errs.New(
				errs.M("WithActivationThreshold: an activation rule is already set"),
				errs.C(errorClass, errs.InvalidParameter))
		}

		t, err := NewTriple(n)
		if err != nil {
			return err
		}

		cc.activation = []Triple{t}
		cc.set = true

		return nil
	}
}

// WithActivation sets explicit activation triples (a disjunction). Mutually exclusive
// with WithActivationThreshold.
func WithActivation(triples ...Triple) ComplexOption {
	return func(cc *complexConfig) error {
		if cc.set {
			return errs.New(
				errs.M("WithActivation: an activation rule is already set"),
				errs.C(errorClass, errs.InvalidParameter))
		}

		if len(triples) == 0 {
			return errs.New(
				errs.M("WithActivation: at least one triple expected"),
				errs.C(errorClass, errs.InvalidParameter))
		}

		cc.activation = append(cc.activation, triples...)
		cc.set = true

		return nil
	}
}

// ComplexGateway is a BPMN complex gateway (ADR-005, §2.11).
//
// Diverging, it is the inclusive split (ADR-005, §2.9) — it forks the conditionally-true
// outgoing subset. Converging, it is an activation-driven synchronizing join: it owns
// its arrival state, separate for each execution scope, under its own mutex (ADR-005,
// §2.4 and §2.4.1, ADR-009) and decides fire / park / abort against its activation rule
// — a disjunction of Triples — using a data-guard evaluator and reachability supplied by
// the instance loop. Unlike at the OR-join, a token that is lost never makes it fire. It
// aborts when no triple can be satisfied any more.
type ComplexGateway struct {
	joinScopes
	activation []Triple
	Gateway
}

// NewComplexGateway creates a ComplexGateway. Besides the base options
// (foundation.WithID/WithDoc, options.WithName, gateways.WithDirection) it requires
// exactly one activation source: WithActivationThreshold xor WithActivation.
func NewComplexGateway(opts ...options.Option) (*ComplexGateway, error) {
	if err := options.CheckNil("gateways.NewComplexGateway", opts...); err != nil {
		return nil, err
	}

	cc := complexConfig{}
	baseOpts := make([]options.Option, 0, len(opts))
	ee := []error{}

	for _, opt := range opts {
		if co, ok := opt.(ComplexOption); ok {
			if err := co(&cc); err != nil {
				ee = append(ee, err)
			}

			continue
		}

		baseOpts = append(baseOpts, opt)
	}

	if err := cc.Validate(); err != nil {
		ee = append(ee, err)
	}

	if len(ee) != 0 {
		return nil,
			errs.New(
				errs.M("complex gateway building failed"),
				errs.C(errorClass, errs.BulidingFailed),
				errs.E(errors.Join(ee...)))
	}

	g, err := New(baseOpts...)
	if err != nil {
		return nil,
			errs.New(
				errs.M("complex gateway building failed"),
				errs.C(errorClass, errs.BulidingFailed),
				errs.E(err))
	}

	return &ComplexGateway{
			Gateway:    *g,
			activation: cc.activation,
		},
		nil
}

// Clone returns a per-instance copy: the embedded Gateway is cloned and the
// synchronizing-join state starts fresh (ADR-009); the activation rule is shared by
// reference (immutable after construction).
func (cg *ComplexGateway) Clone() (flow.Node, error) {
	return &ComplexGateway{
		Gateway:    cg.clone(),
		activation: cg.activation,
	}, nil
}

// Node returns the gateway as its concrete flow node.
func (cg *ComplexGateway) Node() flow.Node {
	return cg
}

// Exec routes a diverging token through the inclusive split (ADR-005, §2.9); a
// converging / single-outgoing gateway is the survivor's post-merge continuation
// (pass-through). The join decision is Recheck, not Exec.
func (cg *ComplexGateway) Exec(
	ctx context.Context,
	re renv.RuntimeEnvironment,
) ([]*flow.SequenceFlow, error) {
	return cg.forkTrueSubset(ctx, re)
}

// Record notes that arrivingTrackID has come by incomingFlowID in the scope scopeID. It
// decides nothing (see Recheck). An empty scopeID or arrivingTrackID and a flow that
// doesn't come into the gateway are errors.
func (cg *ComplexGateway) Record(
	scopeID, incomingFlowID, arrivingTrackID string,
) error {
	if err := checkArrival(
		"ComplexGateway.Record", cg.Incoming(),
		scopeID, incomingFlowID, arrivingTrackID); err != nil {
		return err
	}

	cg.mu.Lock()
	defer cg.mu.Unlock()

	cg.of(scopeID).mark(incomingFlowID, arrivingTrackID)

	return nil
}

// RequiresFlows reports whether a triple names incoming flows that must be among the
// arrived ones.
func (cg *ComplexGateway) RequiresFlows() bool {
	return slices.ContainsFunc(cg.activation,
		func(t Triple) bool { return len(t.required) != 0 })
}

// Recheck is the loop's activation decision for the scope scopeID (ADR-005, §2.11): it
// fires when a triple is satisfied (the latest of the tokens that it takes is the
// survivor), aborts when the rule is unsatisfiable, or waits. It runs after an arrival
// parks and whenever a token of its scope leaves a node: that can make the rule
// unsatisfiable, and a guard may have become true since. Atomic under the gateway's own
// mutex.
func (cg *ComplexGateway) Recheck(
	scopeID string, eval exec.GuardEval, fc exec.FlowChecker,
) (exec.Decision, error) {
	cg.mu.Lock()
	defer cg.mu.Unlock()

	st := cg.states[scopeID]
	if st == nil || len(st.arrivals) == 0 {
		return exec.Decision{}, nil
	}

	return cg.decide(st, eval, fc)
}

// decide evaluates the activation rule against the arrivals of one scope and
// reachability. Fire when some triple is satisfied; abort when every triple is dead;
// otherwise wait. The caller holds cg.mu.
func (cg *ComplexGateway) decide(
	st *joinState, eval exec.GuardEval, fc exec.FlowChecker,
) (exec.Decision, error) {
	reachable, err := fc.CheckFlows(cg, st.unmarked(cg.Incoming()))
	if err != nil {
		// A reachability error is treated conservatively: wait (no fire, no abort).
		return exec.Decision{}, nil
	}

	reachableIDs := flowIDSet(reachable)
	anyAlive := false

	for _, t := range cg.activation {
		fireable, alive, err := evalTriple(st, t, eval, reachableIDs)
		if err != nil {
			return exec.Decision{}, err
		}

		if fireable {
			taken := st.firing()
			survivor := taken[len(taken)-1].trackID // the latest of them

			flows := make([]string, len(taken))
			for i, a := range taken {
				flows[i] = a.flowID
			}

			return exec.Decision{
				Fired:    true,
				Survivor: survivor,
				Merged:   absorbed(taken, survivor),
				Flows:    flows,
			}, nil
		}

		if alive {
			anyAlive = true
		}
	}

	if !anyAlive {
		// the arrivals stay: the loop fails the instance, and a later Recheck finds the
		// same abort
		return exec.Decision{Aborted: true}, nil
	}

	return exec.Decision{}, nil
}

// evalTriple reports whether a triple fires now, and whether it can still fire later
// (alive). While its count or a required flow is missing it doesn't fire, its guard isn't
// asked, and it is alive as long as the reachable flows can bring what is missing. When
// they are there, the guard decides, and a false one may still become true while a token
// can come by a flow that has none: then the join is asked again (ADR-005, §2.11).
func evalTriple(
	st *joinState, t Triple, eval exec.GuardEval, reachableIDs map[string]bool,
) (fireable, alive bool, err error) {
	marked := map[string]bool{}
	for _, a := range st.arrivals {
		marked[a.flowID] = true
	}

	missing := len(marked) < t.count
	alive = len(marked)+len(reachableIDs) >= t.count

	for _, req := range t.required {
		if !marked[req] {
			missing = true
			alive = alive && reachableIDs[req]
		}
	}

	if missing {
		return false, alive, nil
	}

	if t.cond != nil {
		if fireable, err = eval(t.cond); err != nil {
			return false, false, err
		}

		if !fireable {
			return false, len(reachableIDs) > 0, nil
		}
	}

	return true, true, nil
}

// Validate is the registration-time check (called by Process.Validate once the
// incoming flows are linked): per triple 1 <= count <= M, count >= len(required), and
// every required id is an actual incoming flow (M = the incoming-flow count).
func (cg *ComplexGateway) Validate() error {
	incoming := cg.Incoming()
	m := len(incoming)

	inIDs := make(map[string]bool, m)
	for _, f := range incoming {
		inIDs[f.ID()] = true
	}

	ee := []error{}

	for i, t := range cg.activation {
		if t.count < 1 || t.count > m {
			ee = append(ee,
				errs.New(
					errs.M("complex gateway triple count out of range [1, incoming]"),
					errs.C(errorClass, errs.InvalidObject),
					errs.D("triple", strconv.Itoa(i)),
					errs.D("count", strconv.Itoa(t.count)),
					errs.D("incoming", strconv.Itoa(m))))
		}

		// count >= len(required) is a build invariant (NewTriple), not re-checked here.
		for _, req := range t.required {
			if !inIDs[req] {
				ee = append(ee,
					errs.New(
						errs.M("complex gateway required flow is not an incoming flow"),
						errs.C(errorClass, errs.InvalidObject),
						errs.D("triple", strconv.Itoa(i)),
						errs.D(observability.AttrFlowID, req)))
			}
		}
	}

	if len(ee) != 0 {
		return errors.Join(ee...)
	}

	return nil
}

// flowIDSet returns the set of ids of the given flows.
func flowIDSet(flows []*flow.SequenceFlow) map[string]bool {
	s := make(map[string]bool, len(flows))

	for _, f := range flows {
		if f != nil {
			s[f.ID()] = true
		}
	}

	return s
}

// interface checks
var (
	_ exec.NodeExecutor   = (*ComplexGateway)(nil)
	_ exec.ActivationJoin = (*ComplexGateway)(nil)
)
