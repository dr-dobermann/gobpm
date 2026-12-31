package instance

import (
	"context"
	"fmt"
	"maps"
	"sync"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// resultAssembly collects an iterated activity's results the way the model
// declared they should be read (ADR-025, §2.6.1).
//
// Nil for an undeclared activity, which keeps the last-wins default: each
// iteration's writes land in the enclosing scope and a later one replaces an
// earlier. That is a fold for a sequential shape and order-dependent for a
// parallel one — stated plainly rather than hidden, and exactly why a model
// that needs every iteration's result declares one of these.
//
// Guarded by its own mutex. A fan-out whose iterations HOLD WAITS is applied
// serially on the decorator's goroutine (ADR-025, §2.15a) and would need no
// lock — but one that holds none runs its iterations at once, each taking its
// result from its own goroutine, and a Go map written from two of them is a
// fatal race rather than a lost update.
type resultAssembly struct {
	strategy *activities.ResultStrategy

	// byOrdinal is the array strategy's slots, pre-sized to N so a parallel
	// iteration completing out of order writes its own rather than appending.
	byOrdinal *values.Array[any]

	// byKey is the map strategy's entries, and keyedBy the ordinal that put
	// each one there — kept so a duplicate can name BOTH ordinals rather
	// than only the one that lost.
	byKey   map[string]any
	keyedBy map[string]int

	// m guards the three collections above. Held only across the bookkeeping,
	// never across the key expression: evaluating one runs arbitrary model
	// code, and holding a lock through it would make an activity's own
	// expression able to stall its siblings.
	m sync.Mutex
}

// newResultAssembly builds the assembly a declared strategy needs, or nil when
// the activity declares none or declares reduce.
//
// Reduce assembles nothing by design: it IS the default, named so a model can
// state the intent it is relying on. Building a collection for it would create
// a second copy of a value that is already in the enclosing scope.
func newResultAssembly(r *activities.ResultStrategy, n int) *resultAssembly {
	if r == nil || r.Kind() == activities.ResultReduce {
		return nil
	}

	a := resultAssembly{strategy: r}

	switch r.Kind() {
	case activities.ResultArray:
		a.byOrdinal = values.NewArray[any](make([]any, n)...)

	case activities.ResultMap:
		a.byKey = map[string]any{}
		a.keyedBy = map[string]int{}
	}

	return &a
}

// take records iteration ord's result, read from what the iteration has itself, own,
// before the commit makes the name a shared one.
//
// The map's key is evaluated here, in that same frame, which is the point of
// the timing: it lets the key use something the iteration PRODUCED — the
// assignee of a User Task being the motivating case, since it is not known
// until the task is claimed.
func (a *resultAssembly) take(
	ctx context.Context, inst *Instance, f *scope.Frame, own resultSource, ord int,
) error {
	if a == nil {
		return nil
	}

	v := resultOf(ctx, own, a.strategy.Item())
	if v == nil {
		// an iteration that produced no result leaves its slot empty, as a
		// canceled one does: an activity whose output is optional is not an
		// error here. The slot is still there: the array of a loop grows by it.
		if a.byOrdinal != nil {
			return a.set(ord, nil)
		}

		a.forget(ord)

		return nil
	}

	if a.byOrdinal != nil {
		return a.set(ord, v)
	}

	return a.keyed(ctx, inst, f, ord, v)
}

// set puts one result into the slot of its iteration. The array of a loop grows by its
// passes, and a pass that a record of an earlier engine left out gets an empty slot.
func (a *resultAssembly) set(ord int, v any) error {
	a.m.Lock()
	defer a.m.Unlock()

	for n := a.byOrdinal.Count(); n < ord; n++ {
		if err := a.byOrdinal.SetAtT(n, nil); err != nil {
			return err
		}
	}

	return a.byOrdinal.SetAtT(ord, v)
}

// keyed places one result under the key its own iteration computed.
func (a *resultAssembly) keyed(
	ctx context.Context, inst *Instance, f *scope.Frame, ord int, v any,
) error {
	res, err := inst.ExpressionEngine().Evaluate(
		ctx, a.strategy.Key(), newExecEnv(inst, f, nil))
	if err != nil {
		return fmt.Errorf(
			"the result key of iteration %d didn't evaluate: %w", ord, err)
	}

	key, ok := res.Get(ctx).(string)
	if !ok || key == "" {
		// AN EMPTY OR MISSING KEY REFUSES (ADR-025, §2.6.1). There is no sensible
		// slot for a result with no key, and silently dropping one iteration's
		// output is the failure the declared strategies exist to make impossible.
		return errs.New(
			errs.M("iteration %d produced an empty result key: a keyed result "+
				"has nowhere to go without one", ord),
			errs.C(errorClass, errs.InvalidState),
			errs.D(observability.AttrDataName, a.strategy.Name()))
	}

	return a.put(ord, key, v)
}

// forget takes out what iteration ord has given.
func (a *resultAssembly) forget(ord int) {
	a.m.Lock()
	defer a.m.Unlock()

	a.forgetLocked(ord)
}

// forgetLocked is forget for one that has a.m. An iteration that a restart runs again
// replaces what it gave before, and that isn't a second iteration under the same key.
func (a *resultAssembly) forgetLocked(ord int) {
	maps.DeleteFunc(a.keyedBy, func(old string, by int) bool {
		if by != ord {
			return false
		}

		delete(a.byKey, old)

		return true
	})
}

// put files the result of iteration ord under key.
func (a *resultAssembly) put(ord int, key string, v any) error {
	a.m.Lock()
	defer a.m.Unlock()

	if had, taken := a.keyedBy[key]; taken && had != ord && a.strategy.ErrorOnKeyRewrite() {
		// declared as a modeling error — a fan-out over participants who must
		// each answer once — so it names BOTH ordinals and the key.
		return errs.New(
			errs.M("iterations %d and %d produced the same result key %q, and "+
				"the activity declares ErrorOnKeyRewrite", had, ord, key),
			errs.C(errorClass, errs.InvalidState),
			errs.D(observability.AttrDataName, a.strategy.Name()))
	}

	a.forgetLocked(ord)

	// otherwise the later iteration overwrites, consistent with the last-wins
	// default rather than an exception to it. The loss stays detectable:
	// RUNTIME/ITERATIONS publishes the iteration total, so a map holding fewer
	// entries than that says so.
	a.byKey[key] = v
	a.keyedBy[key] = ord

	return nil
}

// publish commits the assembled result at the host scope, ONCE, at activity
// completion (the visibility barrier, extended to a declared result: ADR-025,
// §2.6 and §2.6.1).
//
// Never incrementally: a concurrent activity must not be able to read a
// half-assembled collection. The default has no barrier by construction — it
// is the enclosing scope, written as the iterations go.
func (a *resultAssembly) publish(host *track) error {
	if a == nil {
		return nil
	}

	a.m.Lock()
	defer a.m.Unlock()

	if a.byOrdinal != nil {
		return host.instance.sc.bindValueAt(
			host.scopePath, a.strategy.Name(), a.byOrdinal)
	}

	m, err := values.NewMap(a.byKey)
	if err != nil {
		return fmt.Errorf("the %q result didn't assemble: %w",
			a.strategy.Name(), err)
	}

	return host.instance.sc.bindValueAt(
		host.scopePath, a.strategy.Name(), m)
}

// openResults gives the running activity the assembly of its declared result. A
// restored activity has one already, with the results of the iterations that were
// done.
func (t *track) openResults(
	r *activities.ResultStrategy, n int,
) *resultAssembly {
	if a := t.results.Load(); a != nil {
		return a
	}

	a := newResultAssembly(r, n)
	t.results.Store(a)

	return a
}

// record gives the assembled part of the result for the checkpoint.
func (a *resultAssembly) record(
	ctx context.Context, owner string,
) (*checkpoint.ResultRecord, error) {
	if a == nil {
		return nil, nil
	}

	a.m.Lock()
	defer a.m.Unlock()

	var (
		v   data.Value = a.byOrdinal
		err error
	)

	if a.byOrdinal == nil {
		if v, err = values.NewMap(a.byKey); err != nil {
			return nil, fmt.Errorf("the %q result didn't assemble: %w",
				a.strategy.Name(), err)
		}
	}

	raw, err := checkpoint.EncodeValue(ctx, "track "+owner, v)
	if err != nil {
		return nil, err
	}

	return &checkpoint.ResultRecord{
		Ordinals: maps.Clone(a.keyedBy),
		Values:   raw,
	}, nil
}

// restore takes the recorded part of the result back.
func (a *resultAssembly) restore(
	ctx context.Context, rec *checkpoint.ResultRecord,
) error {
	if a.byOrdinal != nil {
		restored, err := seedStaging(ctx, rec.Values)
		if err != nil {
			return err
		}

		a.byOrdinal = restored

		return nil
	}

	v, err := checkpoint.DecodeValue(ctx, rec.Values)
	if err != nil {
		return err
	}

	m, ok := v.(data.Map)
	if !ok {
		return errs.New(
			errs.M("the recorded result %q isn't a map", a.strategy.Name()),
			errs.C(errorClass, errs.InvalidState))
	}

	for _, key := range m.Keys() {
		el, err := m.Entry(ctx, key)
		if err != nil {
			return err
		}

		// the codec wraps scalars, as in seedStaging
		if v, ok := el.(data.Value); ok {
			el = iterationResult(ctx, v)
		}

		a.byKey[key] = el
	}

	maps.Copy(a.keyedBy, rec.Ordinals)

	return nil
}

// passesInTurn reports whether node is a task that is executed several times, one
// pass after another.
func passesInTurn(node flow.Node) bool {
	_, composite := node.(scopeHost)

	return !composite && drivesOwnIteration(node) && !fansOut(node)
}

// declaredResultOf returns the result that an iterated activity declares, if any.
func declaredResultOf(node flow.Node) *activities.ResultStrategy {
	if sl := standardLoopOf(node); sl != nil {
		return sl.Result()
	}

	if mi := multiInstanceOf(node); mi != nil {
		return mi.Result()
	}

	return nil
}

// restoreIteration gives a restored track the running pass of its task and the
// results of the iterations that are done.
func (t *track) restoreIteration(
	node flow.Node, rec *checkpoint.TrackRecord,
) error {
	t.iterRecord = rec.Iteration

	if passesInTurn(node) {
		t.loopCounter = 0

		// a record of an earlier engine names the task and not its pass, which is the
		// first one that isn't done
		switch {
		case rec.Pass != nil:

		case rec.Iteration != nil:
			t.loopCounter = rec.Iteration.Completed

		case rec.MI != nil:
			t.loopCounter = rec.MI.Completed
		}
	}

	// a pass that the position already counts as done isn't running
	if p := rec.Pass; p != nil &&
		(rec.Iteration == nil || p.Ordinal >= rec.Iteration.Completed) {
		t.passSeed = p
		t.loopCounter = p.Ordinal
		t.rememberTaskID(p.Ordinal, p.TaskID)
	}

	if rec.Results == nil {
		return nil
	}

	a := newResultAssembly(declaredResultOf(node), 0)
	if a == nil {
		return errs.New(
			errs.M("the record has a result of %q, which declares none",
				node.Name()),
			errs.C(errorClass, errs.InvalidState),
			errs.D(observability.AttrTrackID, rec.ID))
	}

	if err := a.restore(context.Background(), rec.Results); err != nil {
		return errs.New(
			errs.M("couldn't restore the result of %q", node.Name()),
			errs.C(errorClass, errs.OperationFailed),
			errs.D(observability.AttrTrackID, rec.ID),
			errs.E(err))
	}

	t.results.Store(a)

	return nil
}
