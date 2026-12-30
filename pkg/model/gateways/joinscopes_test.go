package gateways_test

import (
	"slices"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/stretchr/testify/require"
)

// arrive brings a track to the join in the scope "s".
func arrive(
	t *testing.T, j exec.SynchronizingJoin, flowID, trackID string,
) (complete bool, merged []string) {
	t.Helper()

	complete, merged, err := j.Arrive("s", flowID, trackID)
	require.NoError(t, err)

	return complete, merged
}

// record brings a track to the join in the scope "s".
func record(
	t *testing.T, j exec.ActivationJoin, flowID, trackID string,
) (firedAlready bool) {
	t.Helper()

	firedAlready, err := j.Record("s", flowID, trackID)
	require.NoError(t, err)

	return firedAlready
}

// linkJoin gives the gateway two incoming flows and one outgoing one.
func linkJoin(t *testing.T, g any) (a, b string) {
	t.Helper()

	nodes := getDummyNodes(3)

	src, ok := g.(flow.SequenceSource)
	require.True(t, ok)
	trg, ok := g.(flow.SequenceTarget)
	require.True(t, ok)

	fa, err := flow.Link(nodes[0], trg)
	require.NoError(t, err)
	fb, err := flow.Link(nodes[1], trg)
	require.NoError(t, err)
	_, err = flow.Link(src, nodes[2])
	require.NoError(t, err)

	return fa.ID(), fb.ID()
}

// joinProbe drives the three kinds of join in one way: come reports the tracks that are
// merged if the join fires, nil if it waits.
type joinProbe struct {
	join exec.JoinScopes
	come func(t *testing.T, scopeID, flowID, trackID string) (fired bool, merged []string)
	a, b string
}

func joinProbes(t *testing.T) map[string]joinProbe {
	t.Helper()

	conv := gateways.WithDirection(gateways.Converging)

	pg, err := gateways.NewParallelGateway(conv)
	require.NoError(t, err)
	ig, err := gateways.NewInclusiveGateway(conv)
	require.NoError(t, err)
	cg, err := gateways.NewComplexGateway(conv, gateways.WithActivationThreshold(2))
	require.NoError(t, err)

	probes := map[string]joinProbe{}

	for name, j := range map[string]exec.SynchronizingJoin{
		"parallel": pg, "inclusive": ig,
	} {
		a, b := linkJoin(t, j)
		probes[name] = joinProbe{
			join: j, a: a, b: b,
			come: func(t *testing.T, scopeID, flowID, trackID string) (bool, []string) {
				t.Helper()

				fired, merged, err := j.Arrive(scopeID, flowID, trackID)
				require.NoError(t, err)

				return fired, merged
			},
		}
	}

	a, b := linkJoin(t, cg)
	probes["complex"] = joinProbe{
		join: cg, a: a, b: b,
		come: func(t *testing.T, scopeID, flowID, trackID string) (bool, []string) {
			t.Helper()

			already, err := cg.Record(scopeID, flowID, trackID)
			require.NoError(t, err)
			require.False(t, already)

			dec, err := cg.Recheck(scopeID, guardTrue, everyFlow{})
			require.NoError(t, err)
			require.False(t, dec.Aborted)

			return dec.Fired, dec.Merged
		},
	}

	return probes
}

// everyFlow answers that a token can still come by every flow.
type everyFlow struct{}

func (everyFlow) CheckFlows(
	_ flow.Node, flows []*flow.SequenceFlow,
) ([]*flow.SequenceFlow, error) {
	return flows, nil
}

// TestJoinScopes: the state of a join is separate for each scope (FIX-059 T-18).
func TestJoinScopes(t *testing.T) {
	for name, p := range joinProbes(t) {
		t.Run(name+": mixed arrivals", func(t *testing.T) {
			fired, _ := p.come(t, "s1", p.a, "t1a")
			require.False(t, fired)
			fired, _ = p.come(t, "s2", p.b, "t2b")
			require.False(t, fired, "the arrival of another scope doesn't count")

			fired, merged := p.come(t, "s2", p.a, "t2a")
			require.True(t, fired)
			require.Equal(t, []string{"t2b"}, merged)

			fired, merged = p.come(t, "s1", p.b, "t1b")
			require.True(t, fired, "a firing of another scope changes nothing")
			require.Equal(t, []string{"t1a"}, merged)
		})

		t.Run(name+": an ended scope starts empty", func(t *testing.T) {
			p.come(t, "e1", p.a, "t1")
			p.come(t, "e2", p.a, "t2")
			p.join.EndScope("e1")

			fired, _ := p.come(t, "e1", p.b, "t3")
			require.False(t, fired, "the arrival before the end is forgotten")

			fired, merged := p.come(t, "e2", p.b, "t4")
			require.True(t, fired, "the other scope keeps its arrival")
			require.Equal(t, []string{"t2"}, merged)

			p.join.EndScope("e2")
			fired, _ = p.come(t, "e2", p.a, "t5")
			require.False(t, fired)
			fired, merged = p.come(t, "e2", p.b, "t6")
			require.True(t, fired, "a scope that has fired and ended fires anew")
			require.Equal(t, []string{"t5"}, merged)
		})

		t.Run(name+": a withdrawn track", func(t *testing.T) {
			p.come(t, "w1", p.a, "t1")
			p.come(t, "w2", p.a, "t1")
			p.join.Withdraw("w1", "t1")

			fired, _ := p.come(t, "w1", p.b, "t2")
			require.False(t, fired, "the withdrawn arrival doesn't count")

			fired, merged := p.come(t, "w1", p.a, "t3")
			require.True(t, fired)
			require.Equal(t, []string{"t2"}, merged,
				"the withdrawn track isn't merged")

			fired, merged = p.come(t, "w2", p.b, "t4")
			require.True(t, fired, "another scope keeps the arrival")
			require.Equal(t, []string{"t1"}, merged)
		})
	}
}

// TestInclusiveRecheckScopes: a recheck decides for its own scope only (FIX-059 T-18).
func TestInclusiveRecheckScopes(t *testing.T) {
	ig, err := gateways.NewInclusiveGateway(
		gateways.WithDirection(gateways.Converging))
	require.NoError(t, err)

	a, _ := linkJoin(t, ig)

	for _, s := range []string{"s1", "s2"} {
		_, _, err = ig.Arrive(s, a, "t-"+s)
		require.NoError(t, err)
	}

	fired, survivor, merged := ig.Recheck("s1", stubChecker{})
	require.True(t, fired)
	require.Equal(t, "t-s1", survivor)
	require.Empty(t, merged)

	require.True(t, ig.IsTrailing("s1", "late"))
	require.False(t, ig.IsTrailing("s2", "late"), "that scope has not fired")

	fired, survivor, _ = ig.Recheck("s2", stubChecker{})
	require.True(t, fired)
	require.Equal(t, "t-s2", survivor)
}

// TestArrivalParameters: a wrong parameter is an error that names it (FIX-059 T-19).
func TestArrivalParameters(t *testing.T) {
	for name, p := range joinProbes(t) {
		method, call := arrivalOf(t, p.join)
		refused := func(t *testing.T, scopeID, flowID, trackID, msg string) {
			t.Helper()

			done, err := call(scopeID, flowID, trackID)
			require.ErrorContains(t, err, method+": "+msg)

			var ae *errs.ApplicationError
			require.ErrorAs(t, err, &ae)
			require.True(t, ae.HasClass(errs.InvalidParameter))
			require.False(t, done, "%s: nothing is recorded", method)
		}

		t.Run(name, func(t *testing.T) {
			refused(t, "", p.b, "t", "scopeID is empty")
			refused(t, " ", p.b, "t", "scopeID is empty")
			refused(t, "s", p.b, "", "arrivingTrackID is empty")
			refused(t, "s", p.b, " ", "arrivingTrackID is empty")
			refused(t, "s", "f", "t",
				`incomingFlowID "f" isn't an incoming flow`)

			fired, _ := p.come(t, "s", p.a, "t1")
			require.False(t, fired, "a refused arrival has left a mark")

			fired, merged := p.come(t, "s", p.b, "t2")
			require.True(t, fired)
			require.Equal(t, []string{"t1"}, merged)
		})
	}
}

// arrivalOf is the method by which a token arrives at the join, and its name.
func arrivalOf(
	t *testing.T, j exec.JoinScopes,
) (string, func(scopeID, flowID, trackID string) (bool, error)) {
	t.Helper()

	switch g := j.(type) {
	case *gateways.ParallelGateway:
		return "ParallelGateway.Arrive",
			func(s, f, id string) (bool, error) {
				done, _, err := g.Arrive(s, f, id)

				return done, err
			}

	case *gateways.InclusiveGateway:
		return "InclusiveGateway.Arrive",
			func(s, f, id string) (bool, error) {
				done, _, err := g.Arrive(s, f, id)

				return done, err
			}

	case *gateways.ComplexGateway:
		return "ComplexGateway.Record", g.Record
	}

	t.Fatal("not a join")

	return "", nil
}

func TestRestoreFired(t *testing.T) {
	for name, p := range joinProbes(t) {
		fj, ok := p.join.(exec.FiringJoin)
		require.Equal(t, name != "parallel", ok, name)

		if !ok {
			continue
		}

		t.Run(name, func(t *testing.T) {
			var ae *errs.ApplicationError

			err := fj.RestoreFired(" ")
			require.ErrorContains(t, err, "RestoreFired: scopeID is empty")
			require.ErrorAs(t, err, &ae)
			require.True(t, ae.HasClass(errs.InvalidParameter))

			p.come(t, "waits", p.a, "t1")
			require.False(t, fj.HasFired("waits"))
			require.False(t, fj.HasFired("none"))

			p.come(t, "waits", p.b, "t2")
			require.True(t, fj.HasFired("waits"))

			require.NoError(t, fj.RestoreFired("s"))
			require.True(t, fj.HasFired("s"))
			require.False(t, fj.HasFired("other"))

			switch j := p.join.(type) {
			case exec.ReachabilityJoin:
				require.True(t, j.IsTrailing("s", "late"))

			case exec.ActivationJoin:
				already, err := j.Record("s", p.a, "late")
				require.NoError(t, err)
				require.True(t, already)
			}

			p.join.EndScope("s")
			require.False(t, fj.HasFired("s"))
		})
	}
}

func TestRequiresFlows(t *testing.T) {
	plain, err := gateways.NewTriple(1)
	require.NoError(t, err)
	named, err := gateways.NewTriple(1, gateways.WithRequired("f"))
	require.NoError(t, err)

	for _, tc := range []struct {
		triples []gateways.Triple
		want    bool
	}{
		{[]gateways.Triple{plain}, false},
		{[]gateways.Triple{plain, named}, true},
	} {
		cg, err := gateways.NewComplexGateway(gateways.WithActivation(tc.triples...))
		require.NoError(t, err)
		require.Equal(t, tc.want, cg.RequiresFlows())
	}
}

// TestUnknownScope: a late call for a scope or a track that the join doesn't know has no
// effect (FIX-059 T-20).
func TestUnknownScope(t *testing.T) {
	for name, p := range joinProbes(t) {
		t.Run(name, func(t *testing.T) {
			require.NotPanics(t, func() {
				p.join.EndScope("none")
				p.join.Withdraw("none", "t1")
			})

			p.come(t, "s", p.a, "t1")
			p.join.Withdraw("s", "stranger")
			p.join.EndScope("none")

			fired, merged := p.come(t, "s", p.b, "t2")
			require.True(t, fired)
			require.Equal(t, []string{"t1"}, merged)

			switch j := p.join.(type) {
			case exec.ReachabilityJoin:
				fired, survivor, merged := j.Recheck("none", stubChecker{})
				require.False(t, fired)
				require.Empty(t, survivor)
				require.Empty(t, merged)
				require.False(t, j.IsTrailing("none", "t1"))

			case exec.ActivationJoin:
				dec, err := j.Recheck("none", guardTrue, stubChecker{})
				require.NoError(t, err)
				require.Equal(t, exec.Decision{}, dec)
			}
		})
	}
}

// A flow by which two tokens have come counts once, and the firing absorbs both. One of
// them that is canceled leaves the flow to the other (FIX-059 T-22).
func TestTwoTokensOfOneFlow(t *testing.T) {
	for _, kind := range []string{"inclusive", "complex"} {
		for _, canceled := range []string{"", "t1", "t2"} {
			t.Run(kind+" "+canceled, func(t *testing.T) {
				p := joinProbes(t)[kind]
				want := []string{"t1", "t2"}

				for _, id := range want {
					fired, _ := p.come(t, "s", p.a, id)
					require.False(t, fired)
				}

				if canceled != "" {
					p.join.Withdraw("s", canceled)

					want = slices.DeleteFunc(want,
						func(id string) bool { return id == canceled })
				}

				fired, merged := p.come(t, "s", p.b, "t3")
				require.True(t, fired)
				require.Equal(t, want, merged)
			})
		}
	}
}
