package instance

import (
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// iterMirror is the loop-owned mirror of an off-loop iteration decorator's
// position (ADR-033, §2.10): the checkpoint capture runs on the loop, and the
// runner's own state (miState, its loop locals) is goroutine-owned — so the
// loop records what the decorator protocol already shows it. The runner stays
// authoritative at runtime; the mirror exists for capture only.
//
// n and staging are copied once, at the decorator's first request — the runner is
// parked in its roundtrip then, so the read is fenced. For a sequential composite
// the loop writes staging thereafter (captureSequentialOutput) and advances
// completed on each serial drain (completeScope, before the runner is resumed —
// the same fence scopeLoopCounter relies on). For a sequential leaf and for a
// fan-out the decorator's goroutine writes staging, so the array's own lock guards
// the capture's read, and completed comes with the decorator's post
// (scopeIterPost). conditionMet arrives over the protocol (scopeNote) when a
// sequential runner's completionCondition fires.
type iterMirror struct {
	staging *values.Array[any]
	// last is the parallel iteration that completed last, nil if none has.
	last *int
	// node is the activity whose position this is.
	node flow.Node
	// kind names the iteration shape for the record (ADR-025, §2.9.1). It comes
	// with the decorator's request (ensureIterMirror): the loop does not ask the
	// node what kind of iteration it drives.
	kind string
	// instances describe the activity's executor set (ADR-025, §2.13), posted
	// by the decorator (scopeIterPost). It is the decorator's to report for
	// every fanned-out shape: a leaf opens no scope and spawns no track, so
	// nothing else can see its iterations at all, and a composite fan-out is
	// invisible the same way in the window before its first scope opens. Empty
	// for a SERIAL composite, whose one live pass is its open scope and whose
	// position rides the drain protocol.
	instances    []checkpoint.IterationEntry
	n            int
	completed    int
	conditionMet bool
}

// The iteration shapes a record names. They describe the SHAPE, not the
// node: a sequential Multi-Instance reads the same whether its iterations
// are executions of a leaf or child scopes of a composite, which is the
// point of recording iterations rather than tracks.
const (
	iterKindStdLoop      = "std_loop"
	iterKindMISequential = "mi_sequential"
	iterKindMIParallel   = "mi_parallel"
)

// ensureIterMirror registers (or returns) the mirror for a host whose
// activity drives its own iteration. Runs on the loop goroutine, for a scope
// open, a re-attach or a position post — the runner is parked awaiting the
// reply, so the miState reads are fenced by the request channel.
//
// The kind comes from the REQUEST rather than from the node: deriving it here
// would make the loop ask what kind of iteration a node drives, which is the
// decorator's knowledge (ADR-025, §2.13a).
func (ls *loopState) ensureIterMirror(
	host *track, kind string,
) *iterMirror {
	if m, ok := ls.iter[host.ID()]; ok {
		return m
	}

	m := &iterMirror{kind: kind, node: host.currentStep().node}
	if st := host.miState; st != nil {
		m.n = st.numberOfInstances
		m.staging = st.staging
	}

	// a restored activity goes on from its recorded position, and may leave
	// memory again before it gets any further
	if r := host.iterRecord; r != nil {
		m.completed = r.Completed
		m.conditionMet = r.ConditionMet
		m.instances = r.Instances
		m.last = r.Last
	}

	ls.iter[host.ID()] = m

	return m
}

// markIterDrain records one completed serial pass (ADR-033, §2.10). Runs on
// the loop goroutine from completeScope, before the runner resumes.
//
// A FANNED-OUT iteration is not a serial pass and is skipped: the host's
// loopCounter stands still for the whole fan-out, so it cannot say how many
// iterations are done, and the decorator posts that set itself
// (postPosition). Deriving it here would overwrite the truth with a zero.
func (ls *loopState) markIterDrain(entry *scopeEntry) {
	if entry.instance || !entry.iterating {
		return
	}

	if m, ok := ls.iter[entry.host.ID()]; ok {
		m.completed = entry.host.loopCounterSnap() + 1
	}
}
