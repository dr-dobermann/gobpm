package gateways_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/stretchr/testify/require"
)

// errStub is a sentinel error for the GuardEval / FlowChecker stubs.
var errStub = errors.New("stub error")

// guardTrue / guardFalse are exec.GuardEval stubs: they ignore the condition and
// report a fixed result, so the model tests exercise the activation logic without a
// real expression engine (the GuardEval seam is exactly this decoupling).
func guardTrue(_ data.FormalExpression) (bool, error)  { return true, nil }
func guardFalse(_ data.FormalExpression) (bool, error) { return false, nil }

// convergingComplex builds a ComplexGateway with the given activation rule and n
// incoming flows whose ids are inIDs (so WithRequired can reference them).
func convergingComplex(
	t *testing.T, act gateways.ComplexOption, inIDs ...string,
) (*gateways.ComplexGateway, []*flow.SequenceFlow) {
	t.Helper()

	cg, err := gateways.NewComplexGateway(act)
	require.NoError(t, err)

	srcs := getDummyNodes(len(inIDs))
	flows := make([]*flow.SequenceFlow, 0, len(inIDs))

	for i, id := range inIDs {
		f, err := flow.Link(srcs[i], cg, foundation.WithID(id))
		require.NoError(t, err)
		flows = append(flows, f)
	}

	return cg, flows
}

func TestNewTriple(t *testing.T) {
	cond := boolCond(t, func(x int) bool { return x == 10 })

	_, err := gateways.NewTriple(2)
	require.NoError(t, err)

	_, err = gateways.NewTriple(2,
		gateways.WithGuard(cond), gateways.WithRequired("a", "b"))
	require.NoError(t, err)

	_, err = gateways.NewTriple(0) // count < 1
	require.Error(t, err)

	_, err = gateways.NewTriple(1, gateways.WithRequired("a", "b")) // count < required
	require.Error(t, err)

	_, err = gateways.NewTriple(2, gateways.WithGuard(nil)) // nil guard
	require.Error(t, err)

	for _, id := range []string{"", " \t"} { // blank id
		_, err = gateways.NewTriple(2, gateways.WithRequired(id))
		require.ErrorContains(t, err, "an empty flow id")
	}

	for _, twice := range [][]gateways.TripleOption{ // one flow twice
		{gateways.WithRequired("a", "a")},
		{gateways.WithRequired("a"), gateways.WithRequired("a")},
	} {
		_, err = gateways.NewTriple(2, twice...)
		require.ErrorContains(t, err, `the flow "a" is named twice`)
	}

	_, err = gateways.NewTriple(2, gateways.WithRequired()) // no ids
	require.Error(t, err)
}

func TestNewComplexGateway(t *testing.T) {
	_, err := gateways.NewComplexGateway(gateways.WithActivationThreshold(2))
	require.NoError(t, err)

	tr, err := gateways.NewTriple(2)
	require.NoError(t, err)
	_, err = gateways.NewComplexGateway(gateways.WithActivation(tr))
	require.NoError(t, err)

	_, err = gateways.NewComplexGateway() // no activation
	require.Error(t, err)

	_, err = gateways.NewComplexGateway( // mutually exclusive
		gateways.WithActivationThreshold(2), gateways.WithActivation(tr))
	require.Error(t, err)

	_, err = gateways.NewComplexGateway(gateways.WithActivationThreshold(0))
	require.Error(t, err)

	_, err = gateways.NewComplexGateway(gateways.WithActivation()) // empty triples
	require.Error(t, err)

	// threshold after an activation rule is set → mutually-exclusive error.
	_, err = gateways.NewComplexGateway(
		gateways.WithActivation(tr), gateways.WithActivationThreshold(2))
	require.Error(t, err)

	// a failing base option (invalid direction) propagates from New().
	_, err = gateways.NewComplexGateway(
		gateways.WithActivationThreshold(2),
		gateways.WithDirection(gateways.GDirection("bogus")))
	require.Error(t, err)
}

func TestComplexIsActivationJoin(t *testing.T) {
	cg, err := gateways.NewComplexGateway(gateways.WithActivationThreshold(1))
	require.NoError(t, err)

	_, ok := any(cg).(exec.ActivationJoin)
	require.True(t, ok, "ComplexGateway must be a exec.ActivationJoin")
}

func TestComplexFiresAtThreshold(t *testing.T) {
	cg, flows := convergingComplex(t,
		gateways.WithActivationThreshold(2), "in0", "in1", "in2")

	record(t, cg, flows[0].ID(), "t1")
	d, err := cg.Recheck("s", guardTrue)
	require.NoError(t, err)
	require.Equal(t, exec.Decision{}, d) // 1 of 2 → wait

	record(t, cg, flows[1].ID(), "t2")
	d, err = cg.Recheck("s", guardTrue)
	require.NoError(t, err)
	require.True(t, d.Fired)
	require.Equal(t, "t2", d.Survivor) // last-in
	require.Equal(t, []string{"t1"}, d.Merged)

	require.Equal(t, []string{flows[0].ID(), flows[1].ID()}, d.Flows)

	// a further arrival belongs to the next round.
	record(t, cg, flows[2].ID(), "t3")
	d, err = cg.Recheck("s", guardTrue)
	require.NoError(t, err)
	require.Equal(t, exec.Decision{}, d)

	record(t, cg, flows[0].ID(), "t4")
	d, err = cg.Recheck("s", guardTrue)
	require.NoError(t, err)
	require.True(t, d.Fired)
	require.Equal(t, "t4", d.Survivor)
	require.Equal(t, []string{"t3"}, d.Merged)
}

func TestComplexGuardGatesFire(t *testing.T) {
	cond := boolCond(t, func(x int) bool { return true })
	tr, err := gateways.NewTriple(2, gateways.WithGuard(cond))
	require.NoError(t, err)

	cg, flows := convergingComplex(t, gateways.WithActivation(tr),
		"in0", "in1", "in2")

	record(t, cg, flows[0].ID(), "t1")
	record(t, cg, flows[1].ID(), "t2")

	// count met at 2 but guard false → wait.
	d, err := cg.Recheck("s", guardFalse)
	require.NoError(t, err)
	require.Equal(t, exec.Decision{}, d)

	// the guard turns true → fire.
	d, err = cg.Recheck("s", guardTrue)
	require.NoError(t, err)
	require.True(t, d.Fired)
	require.Equal(t, "t2", d.Survivor)
}

func TestComplexRequiredFires(t *testing.T) {
	tr, err := gateways.NewTriple(2, gateways.WithRequired("in0"))
	require.NoError(t, err)

	cg, _ := convergingComplex(t, gateways.WithActivation(tr),
		"in0", "in1", "in2")

	record(t, cg, "in1", "t1")
	record(t, cg, "in2", "t2")

	// in1 + in2 reach count 2 but the required in0 is absent → wait.
	d, err := cg.Recheck("s", guardTrue)
	require.NoError(t, err)
	require.Equal(t, exec.Decision{}, d)

	// in0 arrives → required satisfied, count met → fire.
	record(t, cg, "in0", "t3")
	d, err = cg.Recheck("s", guardTrue)
	require.NoError(t, err)
	require.True(t, d.Fired)
	require.Equal(t, "t3", d.Survivor)
}

// FIX-092 T-2: a join whose rule isn't satisfied waits, whatever can still come.
func TestComplexWaits(t *testing.T) {
	never := gateways.WithGuard(boolCond(t, func(int) bool { return false }))

	for name, tc := range map[string]struct {
		count int
		opts  []gateways.TripleOption
		come  []string
	}{
		"the count isn't reached": {3, nil, []string{"in0", "in1"}},
		"the required flow is empty": {
			2, []gateways.TripleOption{gateways.WithRequired("in0")}, []string{"in1", "in2"}},
		"the guard is false": {
			2, []gateways.TripleOption{never}, []string{"in0", "in1", "in2"}},
	} {
		t.Run(name, func(t *testing.T) {
			tr, err := gateways.NewTriple(tc.count, tc.opts...)
			require.NoError(t, err)

			cg, _ := convergingComplex(t, gateways.WithActivation(tr), "in0", "in1", "in2")

			for _, f := range tc.come {
				record(t, cg, f, "t-"+f)
			}

			d, err := cg.Recheck("s", guardFalse)
			require.NoError(t, err)
			require.Equal(t, exec.Decision{}, d)
		})
	}
}

func TestComplexGuardError(t *testing.T) {
	cond := boolCond(t, func(x int) bool { return true })
	tr, err := gateways.NewTriple(1, gateways.WithGuard(cond))
	require.NoError(t, err)

	cg, flows := convergingComplex(t, gateways.WithActivation(tr), "in0", "in1")

	record(t, cg, flows[0].ID(), "t1")

	// count met at 1, so the guard is evaluated — its error propagates.
	_, err = cg.Recheck("s", func(_ data.FormalExpression) (bool, error) { return false, errStub })
	require.Error(t, err)
}

func TestComplexRecheckNoArrivals(t *testing.T) {
	cg, _ := convergingComplex(t,
		gateways.WithActivationThreshold(2), "in0", "in1")

	// no arrival yet → Recheck is a no-op (neither fire nor abort).
	d, err := cg.Recheck("s", guardTrue)
	require.NoError(t, err)
	require.Equal(t, exec.Decision{}, d)
}

func TestComplexGatewayClone(t *testing.T) {
	cg, err := gateways.NewComplexGateway(gateways.WithActivationThreshold(2))
	require.NoError(t, err)

	c, err := cg.Clone()
	require.NoError(t, err)
	require.NotNil(t, c)
	require.IsType(t, &gateways.ComplexGateway{}, c)
	require.NotSame(t, cg, c)
	require.NotNil(t, cg.Node())
}

func TestComplexValidate(t *testing.T) {
	good, err := gateways.NewTriple(2, gateways.WithRequired("in0"))
	require.NoError(t, err)
	cg, _ := convergingComplex(t, gateways.WithActivation(good),
		"in0", "in1", "in2")
	require.NoError(t, cg.Validate())

	// count > M (incoming = 2).
	cgBig, _ := convergingComplex(t, gateways.WithActivationThreshold(5),
		"in0", "in1")
	require.Error(t, cgBig.Validate())

	// required id is not an incoming flow.
	bad, err := gateways.NewTriple(2, gateways.WithRequired("nope"))
	require.NoError(t, err)
	cgBad, _ := convergingComplex(t, gateways.WithActivation(bad),
		"in0", "in1", "in2")
	require.Error(t, cgBad.Validate())
}

func TestComplexSplitSubset(t *testing.T) {
	_ = data.CreateDefaultStates()

	re := inclusiveRe(t)
	xEq10 := boolCond(t, func(x int) bool { return x == 10 })
	xGt100 := boolCond(t, func(x int) bool { return x > 100 })

	cg, err := gateways.NewComplexGateway(gateways.WithActivationThreshold(1))
	require.NoError(t, err)

	nodes := getDummyNodes(4)
	_, err = flow.Link(nodes[0], cg)
	require.NoError(t, err)

	a, err := flow.Link(cg, nodes[1], flow.WithCondition(xEq10))
	require.NoError(t, err)
	_, err = flow.Link(cg, nodes[2], flow.WithCondition(xGt100))
	require.NoError(t, err)
	df, err := flow.Link(cg, nodes[3])
	require.NoError(t, err)
	require.NoError(t, cg.UpdateDefaultFlow(df))

	flows, err := cg.Exec(context.Background(), re)
	require.NoError(t, err)
	require.Equal(t, []*flow.SequenceFlow{a}, flows) // only the true subset
}

// FIX-061 T-15: a guard isn't asked while its triple lacks a token.
func TestAGuardIsAskedLast(t *testing.T) {
	cond := boolCond(t, func(int) bool { return true })
	two, err := gateways.NewTriple(2, gateways.WithGuard(cond))
	require.NoError(t, err)
	named, err := gateways.NewTriple(1,
		gateways.WithRequired("in1"), gateways.WithGuard(cond))
	require.NoError(t, err)
	one, err := gateways.NewTriple(1)
	require.NoError(t, err)

	broken := func(data.FormalExpression) (bool, error) { return false, errStub }

	cg, _ := convergingComplex(t,
		gateways.WithActivation(two, named), "in0", "in1")
	record(t, cg, "in0", "t1")

	d, err := cg.Recheck("s", broken)
	require.NoError(t, err)
	require.Equal(t, exec.Decision{}, d)

	record(t, cg, "in1", "t2")
	_, err = cg.Recheck("s", broken)
	require.ErrorIs(t, err, errStub)

	cg, _ = convergingComplex(t,
		gateways.WithActivation(two, one), "in0", "in1")
	record(t, cg, "in0", "t1")

	d, err = cg.Recheck("s", broken)
	require.NoError(t, err)
	require.True(t, d.Fired)
}
