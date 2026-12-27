package snapshot_test

import (
	"context"
	"testing"

	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/stretchr/testify/require"
)

func TestSnapshot(t *testing.T) {
	// nil process
	_, err := snapshot.New(nil)
	require.Error(t, err)

	p, err := process.New("test")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	task, err := activities.NewServiceTask(
		"task1",
		service.MustOperation("test_op", nil, nil, nil),
		activities.WithoutParams())
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")

	require.NoError(t, p.Add(start))
	require.NoError(t, p.Add((task)))
	require.NoError(t, p.Add(end))

	_, err = flow.Link(start, task)
	require.NoError(t, err)

	_, err = flow.Link(task, end)
	require.NoError(t, err)

	_, err = snapshot.New(p)
	require.NoError(t, err)
}

// TestSnapshotNewRejectsMalformed covers the registration-time Process.Validate
// gate in snapshot.New: a process whose sequence flow connects nodes that are
// not in the process is rejected before a snapshot is built.
func TestSnapshotNewRejectsMalformed(t *testing.T) {
	p, err := process.New("malformed")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	// the flow's endpoints are never added to the process, so Validate must
	// reject it and snapshot.New must surface that error.
	f, err := flow.Link(start, end)
	require.NoError(t, err)
	require.NoError(t, p.Add(f))

	_, err = snapshot.New(p)
	require.Error(t, err)
}

// TestSnapshotRequiresInstantiationPoint covers the instantiation-point
// validation: a process with an EndEvent but neither a StartEvent nor a
// no-incoming instantiate ReceiveTask (here a plain task -> end) is rejected.
func TestSnapshotRequiresInstantiationPoint(t *testing.T) {
	p, err := process.New("no-start")
	require.NoError(t, err)

	task, err := activities.NewServiceTask("task",
		service.MustOperation("op", nil, nil, nil), activities.WithoutParams())
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	require.NoError(t, p.Add(task))
	require.NoError(t, p.Add(end))
	_, err = flow.Link(task, end)
	require.NoError(t, err)

	_, err = snapshot.New(p)
	require.Error(t, err)
}

func TestSnapshotClone(t *testing.T) {
	p, err := process.New("clone-src")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	gw, err := gateways.NewExclusiveGateway()
	require.NoError(t, err)

	end1, err := events.NewEndEvent("end1")
	require.NoError(t, err)

	end2, err := events.NewEndEvent("end2")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, gw, end1, end2} {
		require.NoError(t, p.Add(e))
	}

	_, err = flow.Link(start, gw)
	require.NoError(t, err)

	dflow, err := flow.Link(gw, end1)
	require.NoError(t, err)

	_, err = flow.Link(gw, end2)
	require.NoError(t, err)

	require.NoError(t, gw.UpdateDefaultFlow(dflow))

	s, err := snapshot.New(p)
	require.NoError(t, err)

	clone, err := s.Clone()
	require.NoError(t, err)

	// independent snapshot, shared immutable header.
	require.NotSame(t, s, clone)
	require.Equal(t, s.ProcessID, clone.ProcessID)
	require.Equal(t, s.ProcessName, clone.ProcessName)

	// every node is a distinct clone keyed by the same id.
	require.Len(t, clone.Nodes, len(s.Nodes))
	for id, orig := range s.Nodes {
		cn, ok := clone.Nodes[id]
		require.True(t, ok, "node %q present in clone", id)
		require.NotSame(t, orig, cn, "node %q must be cloned", id)
		require.Equal(t, orig.ID(), cn.ID())
	}

	// flows are relinked between the clones (same ids, endpoints are clones).
	require.Len(t, clone.Flows, len(s.Flows))
	for id, of := range s.Flows {
		cf, ok := clone.Flows[id]
		require.True(t, ok, "flow %q present in clone", id)
		require.NotSame(t, of, cf, "flow %q must be cloned", id)
		require.Same(t, clone.Nodes[of.Source().ID()], cf.Source(),
			"flow %q source rewired to the clone", id)
		require.Same(t, clone.Nodes[of.Target().ID()], cf.Target(),
			"flow %q target rewired to the clone", id)
	}

	// the gateway's default flow is remapped onto the cloned edge.
	cgw, ok := clone.Nodes[gw.ID()].(flow.DefaultFlowHolder)
	require.True(t, ok)
	require.NotNil(t, cgw.DefaultFlow())
	require.Equal(t, dflow.ID(), cgw.DefaultFlow().ID())
	require.NotSame(t, gw.DefaultFlow(), cgw.DefaultFlow())
	require.Same(t, clone.Flows[dflow.ID()], cgw.DefaultFlow())
}

// TestSnapshotCloneGatewayWithoutDefault covers the remap step when a gateway
// carries no default flow: cloning leaves its default flow nil.
func TestSnapshotCloneGatewayWithoutDefault(t *testing.T) {
	p, err := process.New("clone-nodefault")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	gw, err := gateways.NewExclusiveGateway()
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, gw, end} {
		require.NoError(t, p.Add(e))
	}

	_, err = flow.Link(start, gw)
	require.NoError(t, err)

	_, err = flow.Link(gw, end)
	require.NoError(t, err)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	clone, err := s.Clone()
	require.NoError(t, err)

	cgw, ok := clone.Nodes[gw.ID()].(flow.DefaultFlowHolder)
	require.True(t, ok)
	require.Nil(t, cgw.DefaultFlow())
}

// TestSnapshotCloneMalformed covers the two type-assertion guards in
// Snapshot.Clone: when a flow's source or target node is absent from the Nodes
// map, the lookup yields a nil node whose two-value assertion to
// SequenceSource/SequenceTarget reports ok=false and Clone returns an error.
func TestSnapshotCloneMalformed(t *testing.T) {
	build := func(t *testing.T) (s *snapshot.Snapshot, startID, endID string) {
		t.Helper()

		p, err := process.New("malformed-src")
		require.NoError(t, err)

		start, err := events.NewStartEvent("start")
		require.NoError(t, err)

		task, err := activities.NewServiceTask(
			"task1",
			service.MustOperation("test_op", nil, nil, nil),
			activities.WithoutParams())
		require.NoError(t, err)

		end, err := events.NewEndEvent("end")
		require.NoError(t, err)

		for _, e := range []flow.Element{start, task, end} {
			require.NoError(t, p.Add(e))
		}

		_, err = flow.Link(start, task)
		require.NoError(t, err)
		_, err = flow.Link(task, end)
		require.NoError(t, err)

		s, err = snapshot.New(p)
		require.NoError(t, err)

		return s, start.ID(), end.ID()
	}

	// nodesExcept returns a copy of s.Nodes with the node id omitted.
	nodesExcept := func(s *snapshot.Snapshot, id string) map[string]flow.Node {
		nodes := make(map[string]flow.Node, len(s.Nodes))
		for k, v := range s.Nodes {
			if k == id {
				continue
			}

			nodes[k] = v
		}

		return nodes
	}

	t.Run("missing target node hits the target guard",
		func(t *testing.T) {
			s, _, endID := build(t)

			// omit the end: the task->end flow's source (task) is still
			// present, so only its target lookup fails, hitting the trg guard.
			bad := &snapshot.Snapshot{
				ProcessID:   s.ProcessID,
				ProcessName: s.ProcessName,
				Nodes:       nodesExcept(s, endID),
				Flows:       s.Flows,
				Properties:  nil,
			}

			_, err := bad.Clone()
			require.Error(t, err)
		})

	t.Run("missing source node hits the source guard",
		func(t *testing.T) {
			s, startID, _ := build(t)

			// omit the start: the start->task flow's source is now absent.
			bad := &snapshot.Snapshot{
				ProcessID:   s.ProcessID,
				ProcessName: s.ProcessName,
				Nodes:       nodesExcept(s, startID),
				Flows:       s.Flows,
				Properties:  nil,
			}

			_, err := bad.Clone()
			require.Error(t, err)
		})
}

// TestSnapshotCorrelationKeys verifies the snapshot carries the process's
// declared correlation keys (the Key of each CorrelationSubscription, nil keys
// filtered) and that Clone shares them (SRD-017 §4.5).
func TestSnapshotCorrelationKeys(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("p-corr")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	require.NoError(t, p.Add(start))
	require.NoError(t, p.Add(end))

	_, err = flow.Link(start, end)
	require.NoError(t, err)

	mp := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(""), nil
		})

	re, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(mp,
		bpmncommon.MustMessage("m", data.MustItemDefinition(nil)))
	require.NoError(t, err)

	prop, err := bpmncommon.NewCorrelationProperty("p", "string",
		[]bpmncommon.CorrelationPropertyRetrievalExpression{*re})
	require.NoError(t, err)

	key, err := bpmncommon.NewCorrelationKey("orderKey",
		[]bpmncommon.CorrelationProperty{*prop})
	require.NoError(t, err)

	// one subscription carries a key, one is nil (filtered out).
	p.CorrelationSubscriptions = []*bpmncommon.CorrelationSubscription{
		{Key: key}, {Key: nil},
	}

	s, err := snapshot.New(p)
	require.NoError(t, err)
	require.Len(t, s.CorrelationKeys, 1)
	require.Equal(t, "orderKey", s.CorrelationKeys[0].Name)

	clone, err := s.Clone()
	require.NoError(t, err)
	require.Equal(t, s.CorrelationKeys, clone.CorrelationKeys)
}

// TestSnapshotNewIsolatesFromModel verifies that New takes its own copy of the
// definition's graph: editing the source process after registration — here,
// adding a node — does not reach the already-taken snapshot. This is the
// isolation that lets the process model stay mutable without a freeze (ADR-019,
// §2.3, SRD-031.A FR-1), and it closes the audit §3.3 leak where the snapshot
// shared the model's nodes by reference.
func TestSnapshotNewIsolatesFromModel(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("p-iso")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	require.NoError(t, p.Add(start))
	require.NoError(t, p.Add(end))

	_, err = flow.Link(start, end)
	require.NoError(t, err)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	before := len(s.Nodes)

	// mutate the source process after the snapshot was taken.
	extra, err := events.NewEndEvent("extra-end")
	require.NoError(t, err)
	require.NoError(t, p.Add(extra))

	// the snapshot is unchanged — the post-registration edit cannot reach it.
	require.Len(t, s.Nodes, before)

	_, inSnap := s.Nodes[extra.ID()]
	require.False(t, inSnap,
		"a node added to the process after New must not appear in the snapshot")
}

// TestSnapshotNewClonesGraph verifies that New stores clones of the definition's
// nodes (distinct pointers), not the model objects themselves, and that the
// resulting snapshot is fully wired so a per-instance Clone still produces a
// working graph (SRD-031.A FR-1, T-2).
func TestSnapshotNewClonesGraph(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New("p-clone")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	require.NoError(t, p.Add(start))
	require.NoError(t, p.Add(end))

	_, err = flow.Link(start, end)
	require.NoError(t, err)

	s, err := snapshot.New(p)
	require.NoError(t, err)

	// the snapshot's node is a clone, not the model object.
	require.NotSame(t, flow.Node(start), s.Nodes[start.ID()],
		"New must clone the node, not store the model object")
	require.Len(t, s.Flows, 1)

	// the isolated snapshot is fully wired, so a per-instance Clone still works.
	clone, err := s.Clone()
	require.NoError(t, err)
	require.Len(t, clone.Nodes, len(s.Nodes))
	require.Len(t, clone.Flows, len(s.Flows))
	require.NotSame(t, s.Nodes[start.ID()], clone.Nodes[start.ID()],
		"Clone must clone the snapshot's node, not share it")
}

// TestSnapshotHasConditionals — New precomputes the flag (SRD-048 FR-10) and
// Clone carries it (a Clone that drops it silently disables the commit
// signal — the 2026-07-15 regression).
func TestSnapshotHasConditionals(t *testing.T) {
	_ = data.CreateDefaultStates()

	p, err := process.New("cond-flag")
	require.NoError(t, err)

	start, err := events.NewStartEvent("start")
	require.NoError(t, err)

	cond := goexpr.Must(nil,
		data.MustItemDefinition(values.NewVariable(false)),
		func(context.Context, data.Source) (data.Value, error) {
			return values.NewVariable(true), nil
		})

	ced, err := events.NewConditionalEventDefinition(cond)
	require.NoError(t, err)

	catch, err := events.NewIntermediateCatchEvent("catch", ced)
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	for _, e := range []flow.Element{start, catch, end} {
		require.NoError(t, p.Add(e))
	}

	_, err = flow.Link(start, catch)
	require.NoError(t, err)
	_, err = flow.Link(catch, end)
	require.NoError(t, err)

	s, err := snapshot.New(p)
	require.NoError(t, err)
	require.True(t, s.HasConditionals)

	clone, err := s.Clone()
	require.NoError(t, err)
	require.True(t, clone.HasConditionals)
}

// TestOnlyTheAmbiguousIteratedWaitIsRefused (SRD-090.B FR-4, closes #313):
// the blanket refusal of any activity that both iterates and waits is gone.
//
// It existed because a wait was armed on ARRIVAL and an in-place iteration
// never re-arrives, so passes after the first ran without waiting. The
// decorator owning the subscription removes the arrival dependency entirely
// (FR-1/FR-2), so those shapes are correct now and only one refusal is left:
// a PARALLEL Multi-Instance over a Message catch with nothing to say which
// envelope belongs to which instance.
func TestOnlyTheAmbiguousIteratedWaitIsRefused(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	msg := func(t *testing.T) *bpmncommon.Message {
		t.Helper()

		return bpmncommon.MustMessage("m", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("m_in")))
	}

	type linkable interface {
		flow.Element
		flow.SequenceSource
		flow.SequenceTarget
	}

	build := func(t *testing.T, key string, recv linkable) error {
		t.Helper()

		p, err := process.New(key)
		require.NoError(t, err)

		start, err := events.NewStartEvent("start")
		require.NoError(t, err)

		end, err := events.NewEndEvent("end")
		require.NoError(t, err)

		for _, e := range []flow.Element{start, recv, end} {
			require.NoError(t, p.Add(e))
		}

		_, err = flow.Link(start, recv)
		require.NoError(t, err)
		_, err = flow.Link(recv, end)
		require.NoError(t, err)

		_, err = snapshot.New(p)

		return err
	}

	t.Run("a SEQUENTIAL MI ReceiveTask builds", func(t *testing.T) {
		mi, err := activities.NewMultiInstance(activities.WithSequential(),
			activities.WithInputCollection("items", "item"))
		require.NoError(t, err)

		recv, err := activities.NewReceiveTask("await", msg(t),
			activities.WithoutParams(), activities.WithLoop(mi))
		require.NoError(t, err)

		require.NoError(t, build(t, "wl-seq", recv),
			"one instance waits at a time, so each pass consumes one "+
				"message — this is #313's own acceptance shape")
	})

	t.Run("a PARALLEL MI ReceiveTask without correlation is refused",
		func(t *testing.T) {
			mi, err := activities.NewMultiInstance(
				activities.WithInputCollection("items", "item"))
			require.NoError(t, err)

			recv, err := activities.NewReceiveTask("await", msg(t),
				activities.WithoutParams(), activities.WithLoop(mi))
			require.NoError(t, err)

			err = build(t, "wl-par", recv)
			require.ErrorContains(t, err, "declares no iteration correlation")
			require.ErrorContains(t, err, "WithIterationCorrelation",
				"the refusal names what is missing, not just that "+
					"something is")
		})

	t.Run("a PARALLEL MI over a User Task builds", func(t *testing.T) {
		mi, err := activities.NewMultiInstance(
			activities.WithInputCollection("items", "item"))
		require.NoError(t, err)

		ut, err := activities.NewUserTask("approve",
			activities.WithCandidateUsers("alice"),
			activities.WithOutput("result", "string", true),
			activities.WithoutParams(), activities.WithLoop(mi))
		require.NoError(t, err)

		require.NoError(t, build(t, "wl-ut-par", ut),
			"a human fan-out builds: each instance classifies and parks its "+
				"own node, mints its own identity and is completed on it "+
				"(ADR-025, §2.15, ADR-020, §2.12). It was refused while the "+
				"instances shared ONE identity, because N of them then "+
				"announced a single task and the rest completed without "+
				"anyone doing the work")
	})

	t.Run("a PARALLEL MI over an external-worker task is refused",
		func(t *testing.T) {
			mi, err := activities.NewMultiInstance(
				activities.WithInputCollection("items", "item"))
			require.NoError(t, err)

			st, err := activities.NewServiceTask("dispatch",
				service.MustOperation("op", nil, nil, nil),
				activities.WithWorker("topic"),
				activities.WithoutParams(), activities.WithLoop(mi))
			require.NoError(t, err)

			err = build(t, "wl-sw-par", st)
			require.ErrorContains(t, err, "share one job identity",
				"a worker job is keyed to the TRACK, so N instances would "+
					"dispatch a single job and a single report would "+
					"complete work nobody performed")
			require.ErrorContains(t, err, "sequential",
				"and the refusal names the shape that does work")
		})

	t.Run("a SEQUENTIAL MI over a User Task builds", func(t *testing.T) {
		mi, err := activities.NewMultiInstance(activities.WithSequential(),
			activities.WithInputCollection("items", "item"))
		require.NoError(t, err)

		ut, err := activities.NewUserTask("approve",
			activities.WithCandidateUsers("alice"),
			activities.WithOutput("result", "string", true),
			activities.WithoutParams(), activities.WithLoop(mi))
		require.NoError(t, err)

		require.NoError(t, build(t, "wl-ut-seq", ut),
			"one instance parks at a time, and each pass is completed on "+
				"its own")
	})

	t.Run("a non-waiting leaf under MI is fine", func(t *testing.T) {
		mi, err := activities.NewMultiInstance(
			activities.WithInputCollection("items", "item"))
		require.NoError(t, err)

		op, err := gooper.New("op",
			func(_ context.Context, _ service.DataReader,
				_ *data.ItemDefinition) (*data.ItemDefinition, error) {
				return nil, nil
			})
		require.NoError(t, err)

		work, err := activities.NewServiceTask("work", op,
			activities.WithoutParams(), activities.WithLoop(mi))
		require.NoError(t, err)

		require.NoError(t, build(t, "wl-ok", work))
	})
}
