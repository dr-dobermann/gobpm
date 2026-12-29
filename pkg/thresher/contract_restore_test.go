package thresher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// contractInput is a declared int input or output of the given name.
func contractInput(
	t *testing.T, name string, opts ...data.ParameterOption,
) *data.Parameter {
	t.Helper()

	return intInput(t, name, name, opts...)
}

// extraState says what the step after the timer has found under the optional input.
type extraState struct {
	value   atomic.Int64
	visited atomic.Bool
	found   atomic.Bool
}

// amountTask reads amount and leaves amount*by under the name out. With a non-nil extra
// it also notes whether the optional input is there.
func amountTask(
	t *testing.T, id, out string, by int, extra *extraState,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(id,
		func(ctx context.Context, ds service.DataReader,
			_ *data.ItemDefinition) (*data.ItemDefinition, error) {
			d, err := ds.GetData("amount")
			if err != nil {
				return nil, err
			}

			if extra != nil {
				if e, err := ds.GetData("extra"); err == nil {
					v, _ := e.Value().Get(ctx).(int)
					extra.value.Store(int64(v))
					extra.found.Store(true)
				}

				extra.visited.Store(true)
			}

			n, _ := d.Value().Get(ctx).(int)

			return data.MustItemDefinition(values.NewVariable(n*by),
				foundation.WithID(out)), nil
		})
	require.NoError(t, err)

	st, err := activities.NewServiceTask(id, op,
		activities.WithoutParams(), foundation.WithID(id))
	require.NoError(t, err)

	return st
}

// contractedWaitProc declares the required input amount, the optional input extra and
// the output result. It doubles amount before a timer and copies it into result after
// it, so the result tells whether the value of the scope has come back or the one of the
// launch.
func contractedWaitProc(
	t *testing.T, key string, deadline time.Time, extra *extraState,
) *process.Process {
	t.Helper()

	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(key, foundation.WithID(key),
		data.WithInputs(contractInput(t, "amount"),
			contractInput(t, "extra", data.Optional())),
		data.WithOutputs(contractInput(t, "result")))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", foundation.WithID(key+"-start"))
	require.NoError(t, err)

	double := amountTask(t, key+"-double", "amount", 2, nil)

	def, err := events.NewTimerEventDefinition(timeExpr(t, deadline), nil, nil)
	require.NoError(t, err)

	wait, err := events.NewIntermediateCatchEvent("wait", def,
		foundation.WithID(key+"-wait"))
	require.NoError(t, err)

	copyOut := amountTask(t, key+"-copy", "result", 1, extra)

	end, err := events.NewEndEvent("end", foundation.WithID(key+"-end"))
	require.NoError(t, err)

	for _, e := range []flow.Element{start, double, wait, copyOut, end} {
		require.NoError(t, p.Add(e))
	}

	link(t, start, double)
	link(t, double, wait)
	link(t, wait, copyOut)
	link(t, copyOut, end)

	return p
}

// of counts the facts InstanceState of one phase that name the instance id.
func (fw *factWatch) of(id string, p observability.Phase) int {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	n := 0

	for _, f := range fw.facts {
		if f.Kind == observability.KindInstanceState && f.Phase == p &&
			f.Details[observability.AttrInstanceID] == id {
			n++
		}
	}

	return n
}

// awaitPhase waits until fw has got the phase of the instance. The facts of an instance
// come in their order, so every earlier one is there too.
func (fw *factWatch) awaitPhase(
	t *testing.T, id string, p observability.Phase,
) {
	t.Helper()

	require.Eventually(t, func() bool { return fw.of(id, p) > 0 },
		3*time.Second, 5*time.Millisecond, "instance %s: no %s", id, p)
}

// requireResult checks the declared result of an instance that has completed.
func requireResult(
	t *testing.T, th *thresher.Thresher, id string, want int,
) {
	t.Helper()

	h, ok := th.Instance(id)
	require.True(t, ok)

	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()

	state, err := h.WaitCompletion(ctx)
	require.NoError(t, err)
	require.Equal(t, thresher.StateCompleted, state)

	outs := h.Outputs()
	require.Len(t, outs, 1)
	require.Equal(t, want, outs[0].Value().Get(ctx),
		"the value of the scope comes back, not the one of the launch")
}

// TestAContractedInstanceWakes (FIX-055 T-1, T-4): an instance with a required input that
// left memory goes on with the values of its scope (ADR-040, §2.9, item 3).
func TestAContractedInstanceWakes(t *testing.T) {
	for name, inputs := range map[string][]thresher.StartOption{
		"without the optional input": {thresher.WithStartInput("amount", 21)},
		"with the optional input": {thresher.WithStartInput("amount", 21),
			thresher.WithStartInput("extra", 5)},
	} {
		t.Run(name, func(t *testing.T) {
			var extra extraState

			p := contractedWaitProc(t, "contract-wake",
				dehydrationEpoch.Add(2*time.Hour), &extra)

			th, fw, clk, cancel := bootDehydrationEngine(t, "engine-W",
				memrepo.New(), p)
			defer cancel()

			h, err := th.StartLatest(p.ID(), inputs...)
			require.NoError(t, err)

			fw.awaitPhase(t, h.ID(), observability.PhaseDehydrated)
			clk.Advance(3 * time.Hour)
			fw.awaitPhase(t, h.ID(), observability.PhaseCompleted)

			requireResult(t, th, h.ID(), 42)
			require.Equal(t, 1, fw.of(h.ID(), observability.PhaseCreated))
			fw.awaitPhase(t, h.ID(), observability.PhaseHydrated)
			require.Equal(t, 1, fw.of(h.ID(), observability.PhaseHydrated))

			delivered := len(inputs) > 1

			require.True(t, extra.visited.Load())
			require.Equal(t, delivered, extra.found.Load())

			if delivered {
				require.Equal(t, int64(5), extra.value.Load())
			}
		})
	}
}

// TestAContractedInstanceRecovers (FIX-055 T-2): another engine takes the instance over.
func TestAContractedInstanceRecovers(t *testing.T) {
	repo := memrepo.New()
	deadline := dehydrationEpoch.Add(2 * time.Hour)

	p := contractedWaitProc(t, "contract-crash", deadline, nil)

	th1, fw1, err := bootShortLeaseEngine(t, "engine-1", repo,
		clocktest.New(dehydrationEpoch), p)
	require.NoError(t, err)

	h, err := th1.StartLatest(p.ID(), thresher.WithStartInput("amount", 21))
	require.NoError(t, err)

	fw1.awaitPhase(t, h.ID(), observability.PhaseDehydrated)

	th2, fw2, _, cancel := bootDehydrationEngineWithClock(t, "engine-2", repo,
		clocktest.New(deadline.Add(time.Minute)), p)
	defer cancel()

	fw2.awaitPhase(t, h.ID(), observability.PhaseCompleted)

	requireResult(t, th2, h.ID(), 42)
	fw2.awaitPhase(t, h.ID(), observability.PhaseRecovered)
	require.Equal(t, 1, fw2.of(h.ID(), observability.PhaseRecovered))
	require.Zero(t, fw2.of(h.ID(), observability.PhaseCreated))
}

// TestACalledContractedInstanceRecovers (FIX-055 T-3): a caller and the instance that it
// called come back together, and the caller gets the result.
func TestACalledContractedInstanceRecovers(t *testing.T) {
	repo := memrepo.New()
	deadline := dehydrationEpoch.Add(2 * time.Hour)
	cord := &storeLink{Repository: repo}

	var saw atomic.Int64

	callee := contractedWaitProc(t, "contract-callee", deadline, nil)
	caller := callerProcess(t, callee.ID(), 21, 0, &saw)

	th1, fw1, cancel1 := armedEngine(t, "engine-1", cord,
		clocktest.New(dehydrationEpoch), 80*time.Millisecond, callee, caller)
	defer cancel1()

	h, err := th1.StartLatest(caller.ID())
	require.NoError(t, err)

	var childID string

	require.Eventually(t, func() bool {
		rec, ok, _ := repo.Load(context.Background(), h.ID())
		if !ok {
			return false
		}

		doc, err := checkpoint.Unmarshal(rec.Payload)
		if err != nil || len(doc.Calls) != 1 {
			return false
		}

		childID = doc.Calls[0].ChildID

		return fw1.of(childID, observability.PhaseDehydrated) > 0
	}, 3*time.Second, 5*time.Millisecond)

	cord.cut.Store(true) // the crash: an engine that lives would renew the leases

	_, fw2, cancel2 := armedEngine(t, "engine-2", repo,
		clocktest.New(deadline.Add(time.Minute)), time.Minute, callee, caller)
	defer cancel2()

	fw2.awaitPhase(t, childID, observability.PhaseCompleted)
	fw2.awaitPhase(t, h.ID(), observability.PhaseCompleted)

	require.Equal(t, int64(42), saw.Load())

	for _, id := range []string{h.ID(), childID} {
		fw2.awaitPhase(t, id, observability.PhaseRecovered)
		require.Equal(t, 1, fw2.of(id, observability.PhaseRecovered))
		require.Zero(t, fw2.of(id, observability.PhaseCreated))
	}
}

// TestARestoredInstanceIsCreatedOnce (FIX-055 T-5): a return from the record is no second
// creation (ADR-013, §2.6), also without a contract.
func TestARestoredInstanceIsCreatedOnce(t *testing.T) {
	deadline := dehydrationEpoch.Add(2 * time.Hour)

	t.Run("woken by its timer", func(t *testing.T) {
		var hit atomic.Bool

		p := longTimerProc(t, "created-wake", deadline, &hit)

		th, fw, clk, cancel := bootDehydrationEngine(t, "engine-W",
			memrepo.New(), p)
		defer cancel()

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		fw.awaitPhase(t, h.ID(), observability.PhaseDehydrated)
		clk.Advance(3 * time.Hour)
		fw.awaitPhase(t, h.ID(), observability.PhaseCompleted)

		require.Equal(t, 1, fw.of(h.ID(), observability.PhaseCreated))
		fw.awaitPhase(t, h.ID(), observability.PhaseHydrated)
		require.Equal(t, 1, fw.of(h.ID(), observability.PhaseHydrated))
	})

	t.Run("taken over by another engine", func(t *testing.T) {
		var hit atomic.Bool

		repo := memrepo.New()
		p := longTimerProc(t, "created-crash", deadline, &hit)

		th1, fw1, err := bootShortLeaseEngine(t, "engine-1", repo,
			clocktest.New(dehydrationEpoch), p)
		require.NoError(t, err)

		h, err := th1.StartLatest(p.ID())
		require.NoError(t, err)

		fw1.awaitPhase(t, h.ID(), observability.PhaseDehydrated)

		_, fw2, _, cancel := bootDehydrationEngineWithClock(t, "engine-2", repo,
			clocktest.New(deadline.Add(time.Minute)), p)
		defer cancel()

		fw2.awaitPhase(t, h.ID(), observability.PhaseCompleted)

		fw2.awaitPhase(t, h.ID(), observability.PhaseRecovered)
		require.Equal(t, 1, fw2.of(h.ID(), observability.PhaseRecovered))
		require.Zero(t, fw2.of(h.ID(), observability.PhaseCreated))
	})
}
