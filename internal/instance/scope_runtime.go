package instance

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// scopeHost is the runtime view of a composite node — an activity that
// contains its own graph (the embedded Sub-Process, ADR-023, §2.2). The
// capability assert keeps the runtime free of model-package imports, the
// boundaryHoster idiom.
type scopeHost interface {
	flow.ActivityNode

	Nodes() []flow.Node
}

// dataObjectHost is the capability assert for a composite that carries
// SubProcess-level Data Objects (ADR-030, §2.2): they seed the child scope
// when it opens. Kept a local assert so the runtime stays free of the model
// package (the scopeHost idiom).
type dataObjectHost interface {
	DataObjects() []*dataobjects.DataObject
}

// seedDataObjects commits a composite host's SubProcess-level Data Objects into
// its freshly-opened child scope (ADR-030, §2.2): each becomes a scope-resident
// named container, resolvable by walk-up within the sub-process and disposed
// when the scope closes (completeScope/cancelScope drop the scope's data). A
// birth-init commit — initial state, no DataChange facts (ADR-013, §2.10). A
// node that carries no Data Objects (or is not a dataObjectHost) is a no-op.
func seedDataObjects(
	plane *scope.Scope, node flow.Node, child scope.DataPath,
) error {
	doHost, ok := node.(dataObjectHost)
	if !ok {
		return nil
	}

	dobjs := doHost.DataObjects()
	if len(dobjs) == 0 {
		return nil
	}

	dd := make([]data.Data, 0, len(dobjs))
	for _, do := range dobjs {
		dd = append(dd, do)
	}

	if _, err := plane.Commit(child, dd...); err != nil {
		return errs.New(
			errs.M("couldn't seed sub-process data objects into %q",
				string(child)),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	return nil
}

// scopeEntry is one open nested scope, loop-owned (ADR-023, §2.4): the parked
// host resumes when active drains to zero; a queued second host (a parallel
// sibling arrived while the scope is open, ADR-025, §2.9.3a) reopens the
// scope after the close.
type scopeEntry struct {
	host *track
	// drain is the activity instance waiting for this scope, signaled when it
	// closes. It is signaled DIRECTLY rather than by resuming the host: N
	// instances of one activity share one host track, and a track has one park.
	// nil for a restored scope until its executor re-attaches.
	drain chan struct{}
	// capture is the opening instance's output cell, filled from this scope just
	// before it closes and read by that instance after its drain. nil when the
	// activity assembles no output.
	capture *iterationCapture
	// adHoc is the routing state of an Ad-Hoc scope (ADR-035, §2.2), nil for
	// every other scope: the per-activity completed/running counts the Router
	// decides on, and whether routing has already stopped.
	adHoc *adHocProgress
	// tx is the transaction binding (ADR-028, §2.1): the characteristics the
	// executing unit bound this scope to when it opened, nil for every scope
	// that is not a Transaction's. cancelTransaction dispatches the abort on it.
	tx     *activities.TransactionCharacteristics
	node   flow.Node
	parent scope.DataPath
	// runID names this run of the scope for the joins in it (openScope).
	runID string
	// endPending is the phase of an end from inside (endScopeEarly) that came before
	// the re-attach, which completes it too; empty if there was none.
	endPending observability.Phase
	// queue holds the open requests waiting for this path to free — a second
	// host reached the same composite while this scope was open. Each carries
	// its own reply channel, deferred until completeScope serves it; the
	// requester is parked in its roundtrip meanwhile.
	queue   []scopeRequest
	active  int
	ordinal int
	// aborting marks a Transaction scope whose Cancel abort is in flight
	// (ADR-028, §2.3): a residual track draining to zero mid-sweep must NOT
	// resume the host normally — finalizeTransaction owns the teardown, driven
	// off the compensation sweep's own completion.
	aborting bool
	// awaitAttach marks a RESTORED scope whose executor has not re-attached yet:
	// its drain must wait for the re-attach roundtrip — the fence that makes the
	// host's state readable on the loop, and the moment the entry is handed the
	// drain channel it has to signal. drainPending records a drain that arrived
	// early; the re-attach completes it.
	//
	// EVERY restored scope is marked, not only an own-iteration one: a restored
	// entry has no channel until its executor brings one, so a drain spent
	// before then closes nothing and the re-attach that follows opens a second
	// scope over the same path.
	awaitAttach  bool
	drainPending bool
	// iterating records that this scope belongs to an activity running its node
	// more than once, as its OPENER declared (ADR-025, §2.13a). The drain
	// accounting reads it instead of asking the node whether it iterates — same
	// answer, from the party that owns the question.
	iterating bool
	// instance marks this scope as ONE of N fanned out from its host's activity
	// rather than the host's own pass. It is what ordinal means something on,
	// and it is why the drain must not advance the iteration mirror: a
	// fanned-out position is the decorator's to report (postPosition), never the
	// host's loopCounter, which stands still for the whole fan-out.
	instance bool
}

// scopeDoneTrigger is the internal trigger of scopeDone — not a BPMN trigger;
// it never leaves the engine.
const scopeDoneTrigger flow.EventTrigger = "gobpm:scope-done"

// scopeDone is a synthetic scope completion, a definition without a payload.
// Only the tests of the scope runtime use it: the loop tells an executor that
// its scope has drained by closing the drain channel of the entry.
type scopeDone struct {
	foundation.BaseElement
}

// newScopeDone mints one completion sentinel.
func newScopeDone() *scopeDone {
	return &scopeDone{BaseElement: foundation.EmptyBaseElement()}
}

// Type returns the internal scope-completion trigger.
func (sd *scopeDone) Type() flow.EventTrigger { return scopeDoneTrigger }

// GetItemsList returns no payload — the delivery itself is the signal.
func (sd *scopeDone) GetItemsList() []*data.ItemDefinition { return nil }

// scopeSegment derives the child path segment from the composite node — the
// node's ID is stable across clones and unique in the graph, unlike its name.
func scopeSegment(node flow.Node) string {
	return "sp-" + node.ID()
}

// scopeSegmentFor picks the child segment a host opens under, in the one
// order every opener agrees on: an EXECUTOR-named segment wins — it is one of
// N fanned-out instances, and only the executor knows its ordinal; then the
// HOST's own override, which a non-interrupting Event Sub-Process handler
// carries so concurrent fires of one handler open distinct scopes (ADR-023,
// §2.10) and a restored track carries from its record; then the node's own
// segment, which is every ordinary composite.
//
// It exists so that the segment is derived in one place: an opener that
// honors only the host override, or only the executor's name, gets a
// different path.
func scopeSegmentFor(host *track, node flow.Node, iterationSeg string) string {
	if iterationSeg != "" {
		return iterationSeg
	}

	if host.scopeSeg != "" {
		return host.scopeSeg
	}

	return scopeSegment(node)
}

// seedScope spawns the inner entry tracks per the ADR-023, §2.3 validated
// shape: the unique None Start Event when present, otherwise every
// flow-less inner activity/gateway. Runs on the loop goroutine — the
// spawn path records born-parked inner waiters and arms boundaries as for
// any track.
func (ls *loopState) seedScope(
	ctx context.Context,
	sh scopeHost,
	child scope.DataPath,
) {
	// An Event Sub-Process scope is entered by its FIRED triggered start, not
	// seeded normally: seed from the start's outgoing targets (the start treated
	// as fired), so the handler's inner flow runs (ADR-023, §2.10). An Ad-Hoc
	// scope has no entry shape: what runs first is its Router's first answer,
	// not a rule over flow-less nodes (ADR-035, §2.2).
	if spec := adHocOf(sh); spec != nil {
		ls.seedAdHoc(ctx, child, spec)

		return
	}

	var seeds []successor

	if isEventSubHandler(sh) {
		seeds = handlerSeeds(sh)
	} else {
		for _, n := range scopeSeeds(sh) {
			seeds = append(seeds, successor{node: n})
		}
	}

	for _, s := range seeds {
		nt, err := newTrack(s.node, ls.inst, nil)
		if err != nil {
			ls.inst.fail(errs.New(
				errs.M("couldn't seed sub-process scope %q", string(child)),
				errs.C(errorClass, errs.BulidingFailed),
				errs.E(err)))
			ls.stopAll()

			return
		}

		// the seed belongs to the child scope; set pre-spawn on the loop
		// goroutine, before the run goroutine exists (the position-seeding
		// discipline).
		nt.scopePath = child
		nt.steps[0].inFlow = s.inFlow

		ls.inst.trackCount.Add(1)
		ls.inst.tracks[nt.ID()] = nt
		ls.spawn(ctx, nt)

		if ls.stopping {
			nt.stop()
		}
	}
}

// scopeSeeds returns the inner entry nodes per the validated shape: the None
// start when present (validation guarantees uniqueness), else every flow-less
// inner activity/gateway (ADR-023, §2.3; boundary events are never entries).
func scopeSeeds(sh scopeHost) []flow.Node {
	var flowless []flow.Node

	for _, n := range sh.Nodes() {
		// an Event Sub-Process is a scope-armed handler, not an entry (ADR-023,
		// §2.10): it is armed when the scope opens, never seeded.
		if isEventSubHandler(n) {
			continue
		}

		if en, ok := n.(flow.EventNode); ok &&
			en.EventClass() == flow.StartEventClass {
			return []flow.Node{n}
		}

		if _, isBoundary := n.(flow.BoundaryEvent); isBoundary {
			continue
		}

		if len(n.Incoming()) == 0 && n.NodeType() != flow.EventNodeType {
			flowless = append(flowless, n)
		}
	}

	return flowless
}

// isEventSubHandler reports whether node is an Event Sub-Process — a
// scope-armed handler skipped by every entry-seeding path (the top-level
// createTracks and the scope-open scopeSeeds), armed instead (ADR-023,
// §2.10).
func isEventSubHandler(node flow.Node) bool {
	h, ok := node.(interface{ IsEventSubProcess() bool })

	return ok && h.IsEventSubProcess()
}

// adoptRestoredScopes derives the scope entries a checkpoint deliberately
// does not carry (ADR-033, §2.1 minimality): for every open non-root scope
// path the document restored, the host track, its composite node and the
// parent path all follow from the restored track table — only the entry
// object needs rebuilding, so a drained scope resumes its host exactly once
// instead of the host re-entering the composite from the top. active starts
// at the scope's incident pins (an open or dead-lettered incident holds its
// scope, ADR-036, §2.6); the spawn loop's incScope counts the live tracks in.
// The host is marked parked-for-drain up front: its runner re-attaches (the
// re-attach branch in handleScopeOpen), and a scope that drains before the
// re-attach must still deliver, not drop. Runs on the loop goroutine, BEFORE
// the initial spawns.
func (ls *loopState) adoptRestoredScopes(initial []*track) error {
	if ls.inst.sc.plane == nil {
		return nil // a bare test instance carries no scope plane
	}

	// a restored track that an incident names is the attempt of a retry: an
	// attempt that has failed isn't restored.
	for _, inc := range ls.inst.incidents {
		inc.attempting = slices.ContainsFunc(initial,
			func(t *track) bool { return t.ID() == inc.trackID })
	}

	// the parallel groups first: their instance scopes carry per-ordinal
	// segments the generic host derivation below cannot resolve — the group
	// record is what identifies them.
	if err := ls.adoptRestoredGroups(initial); err != nil {
		return err
	}

	for _, path := range ls.inst.sc.plane.OpenPaths() {
		if path == ls.inst.sc.root {
			continue
		}

		if _, ok := ls.scopes[path]; ok {
			continue // a group instance scope, adopted above
		}

		// an open non-root path always has a parent — a DropTail failure
		// is the wired-itself-wrong class, not an input error.
		parent, err := path.DropTail()
		if err != nil {
			return errs.Invariant(
				"restored scope %q has no parent path: %v", string(path), err)
		}

		host, node, ord := ls.recordedScopeHost(initial, path)
		if host == nil {
			host, node, ord = restoredScopeHost(initial, parent, path)
		}

		if host == nil {
			return errs.New(
				errs.M("restored scope %q has no host track — the "+
					"checkpoint's scope and track tables disagree",
					string(path)),
				errs.C(errorClass, errs.InvalidState))
		}

		// an instance whose scope is still open cannot also be recorded
		// finished: the drain closes the scope BEFORE the decorator reports
		// it, so the reverse window does not exist. If a document says both,
		// its scope table and its executor set describe different moments —
		// and nothing would ever re-attach to that scope, leaving it open for
		// the life of the instance.
		if ord >= 0 && iterationRecordedDone(host, ord) {
			return errs.New(
				errs.M("restored instance scope %q is recorded completed — "+
					"the checkpoint's scope table and executor set disagree",
					string(path)),
				errs.C(errorClass, errs.InvalidState))
		}

		// a FANNED-OUT instance's scope carries its ordinal in its own segment, so
		// the entry is rebuilt from the path alone — no open-set record, and no
		// group to belong to. Its drain waits for the re-attach exactly as a serial
		// pass's does: the instance that resumes it is a NEW executor, and until it
		// arrives there is nothing to signal. EVERY restored scope holds its drain
		// for the re-attach, not only the own-iteration ones.
		//
		// Every scope is executor-driven, so a restored entry has NO drain channel
		// until its runner re-attaches and hands one over. Completing it early
		// would close nothing, and the re-attach that followed would find the path
		// free and open a SECOND scope — running the body twice, which is the
		// failure a restore exists to prevent.
		ls.openScope(path, &scopeEntry{
			host:        host,
			node:        node,
			tx:          bindTransaction(node),
			parent:      parent,
			active:      ls.incidentPins(path),
			awaitAttach: true,
			instance:    ord >= 0,
			ordinal:     max(ord, 0),
			endPending:  ls.recordedEnding(path),
		})
		ls.waiting[host.ID()] = struct{}{}
		host.resumesPass = ord < 0 && standardLoopOf(node) != nil
	}

	return nil
}

// incidentPins counts the incidents that hold a scope open.
func (ls *loopState) incidentPins(path scope.DataPath) int {
	pins := 0

	for _, inc := range ls.inst.incidents {
		if inc.scopePath == path && incidentHoldsScope(inc) {
			pins++
		}
	}

	return pins
}

// recordedEnding is the phase of a scope that was ended from inside before the record was
// taken, and empty for every other one.
func (ls *loopState) recordedEnding(path scope.DataPath) observability.Phase {
	for i := range ls.inst.restoredScopes {
		if rec := &ls.inst.restoredScopes[i]; rec.Path == string(path) {
			return observability.Phase(rec.Ending)
		}
	}

	return ""
}

// drainRestoredScopes marks the restored scopes in which nothing is left. The record was
// taken when their work had ended and before they were closed: a drain or an end from
// inside that waited for the host, the canceled work of an Ad-Hoc container, a
// Transaction that has left through its parent. No event will come from such a scope, so
// the re-attach of its host completes it. An offer of an Ad-Hoc container waits for a
// person, and an abort has a teardown of its own. Runs on the loop goroutine, after the
// spawns have counted the tracks in.
func (ls *loopState) drainRestoredScopes() {
	for _, entry := range ls.scopes {
		offers := entry.adHoc != nil && len(entry.adHoc.offered) > 0

		if entry.active == 0 && !entry.aborting && !offers {
			entry.drainPending = entry.awaitAttach
		}
	}
}

// dropUnattached cancels the restored scopes of a host that leaves its activity without
// having attached to them: it has failed before that. Nobody would ever end them.
func (ls *loopState) dropUnattached(ctx context.Context, host *track) {
	for path, entry := range ls.scopes {
		if entry.host != host || !entry.awaitAttach {
			continue
		}

		delete(ls.waiting, host.ID())
		ls.vacateScope(ctx, path)
	}
}

// adoptLegacyLeafGroup resumes a SCHEMA-5 parallel LEAF fan-out. Its
// still-running instances were recorded as tracks, which restoreTracks
// discarded — a leaf instance is an execution now, not a track, and
// rebuilding one would re-decorate the activity and fan it out again —
// keeping only their ordinals, which is the executor set this rebuilds.
//
// An ordinal the document did not carry a track for had already completed
// before the capture and its output is in the staging, so it is marked
// completed and never re-runs.
func (ls *loopState) adoptLegacyLeafGroup(
	host *track, rec *checkpoint.MIGroupRecord,
) {
	running := ls.inst.restoredLeafOrdinals[rec.HostTrack]

	live := make([]checkpoint.IterationEntry, 0, len(running))
	for _, ord := range running {
		live = append(live, checkpoint.IterationEntry{
			Ordinal: ord, State: iterationRunning,
		})
	}

	host.iterSeed = &checkpoint.IterationRecord{
		Kind:      iterKindMIParallel,
		N:         rec.N,
		Completed: rec.N - len(running),
		Staging:   rec.Staging,
		Instances: completedOutside(live, rec.N),
	}
	host.miSeed = &checkpoint.MIRecord{
		N: rec.N, Completed: rec.N - len(running), Staging: rec.Staging,
	}
}

// adoptRestoredGroups translates a SCHEMA-5 parallel Multi-Instance group
// record into the executor-model state its own restore derives from the scope
// table.
//
// It is a migration, not a mechanism. Nothing writes an MIGroupRecord any
// more: a schema-6 capture records the executor set on the host's track and
// the instance ordinals in the scope paths themselves, which is why the
// generic derivation below needs no record at all. A document captured
// before that still has to restore, so its open set is read here and
// re-expressed as what the decorator now expects — one instance entry per
// open scope, and the executor set seeded on the host.
//
// It can go once schema-5 documents are out of support.
func (ls *loopState) adoptRestoredGroups(initial []*track) error {
	for i := range ls.inst.restoredGroups {
		rec := &ls.inst.restoredGroups[i]

		host := trackByID(initial, rec.HostTrack)
		if host == nil {
			return errs.New(
				errs.M("restored MI group names host track %q, which the "+
					"track table does not carry", rec.HostTrack),
				errs.C(errorClass, errs.InvalidState))
		}

		node := host.steps[len(host.steps)-1].node

		if multiInstanceOf(node) == nil {
			return errs.New(
				errs.M("restored MI group host %q is not a Multi-Instance "+
					"node", node.ID()),
				errs.C(errorClass, errs.InvalidState))
		}

		// a LEAF group carries no Open scopes — a leaf instance never had one, so
		// its running set was recorded as TRACKS and rides here as their ordinals.
		// Deriving Completed from len(rec.Open) would call every ordinal finished
		// and resume none.
		if _, composite := node.(scopeHost); !composite {
			ls.adoptLegacyLeafGroup(host, rec)

			continue
		}

		open := ls.inst.sc.plane.OpenPaths()
		live := make([]checkpoint.IterationEntry, 0, len(rec.Open))

		for _, o := range rec.Open {
			path := scope.DataPath(o.Path)

			if !slices.Contains(open, path) {
				return errs.New(
					errs.M("restored MI group open scope %q is not in the "+
						"document's scope table", o.Path),
					errs.C(errorClass, errs.InvalidState))
			}

			ls.openScope(path, &scopeEntry{
				host:        host,
				node:        node,
				tx:          bindTransaction(node),
				parent:      host.scopePath,
				ordinal:     o.Ordinal,
				instance:    true,
				awaitAttach: true,
			})

			live = append(live, checkpoint.IterationEntry{
				Ordinal: o.Ordinal, State: iterationRunning,
			})
		}

		ls.waiting[host.ID()] = struct{}{}

		// an ordinal the record does not list as open had already drained
		// before the capture, and its output is in the staging — so the
		// set names the open ones running and everything else completed,
		// which is exactly what restoredStates reads.
		host.iterSeed = &checkpoint.IterationRecord{
			Kind:      iterKindMIParallel,
			N:         rec.N,
			Completed: rec.N - len(rec.Open),
			Staging:   rec.Staging,
			Instances: completedOutside(live, rec.N),
		}
		host.miSeed = &checkpoint.MIRecord{
			N: rec.N, Completed: rec.N - len(rec.Open), Staging: rec.Staging,
		}
	}

	return nil
}

// completedOutside fills the ordinals live does not name, up to n, as
// completed instances — the half of a restored fan-out's executor set that
// a group record recorded only by omission.
func completedOutside(
	live []checkpoint.IterationEntry, n int,
) []checkpoint.IterationEntry {
	open := make(map[int]struct{}, len(live))
	for _, inst := range live {
		open[inst.Ordinal] = struct{}{}
	}

	set := make([]checkpoint.IterationEntry, 0, n)

	for ord := range n {
		state := iterationCompleted
		if _, ok := open[ord]; ok {
			state = iterationRunning
		}

		set = append(set, checkpoint.IterationEntry{
			Ordinal: ord, State: state,
		})
	}

	return set
}

// trackByID finds a restored track by its recorded id.
func trackByID(initial []*track, id string) *track {
	for _, t := range initial {
		if t.ID() == id {
			return t
		}
	}

	return nil
}

// recordedScopeHost resolves an open scope's host and ordinal by LOOKUP, from
// what the Schema-7 record says rather than from what the path looks like. It
// reports a nil host when the document predates Schema 7 or names a track the
// table does not carry, which sends the caller to the derivation below.
//
// A track id survives a restore unchanged (restoredTrack rebuilds the
// recorded identity), so this is exact where the derivation is inferential
// — and it needs no precedence rule, because it never has to decide what a
// path segment MEANT.
//
// A recorded host that is absent from the track table is NOT an error
// here: a Schema-7 document could name a track whose record was pruned,
// and falling through to the derivation is strictly better than refusing —
// the derivation either finds a host or reports the disagreement itself,
// with the message that already exists for it.
func (ls *loopState) recordedScopeHost(
	initial []*track, path scope.DataPath,
) (*track, flow.Node, int) {
	for i := range ls.inst.restoredScopes {
		rec := &ls.inst.restoredScopes[i]
		if rec.Path != string(path) || rec.HostTrack == "" {
			continue
		}

		for _, t := range initial {
			if t.ID() != rec.HostTrack {
				continue
			}

			n := t.steps[len(t.steps)-1].node
			if _, ok := n.(scopeHost); !ok {
				// the recorded host is no longer on a composite — the
				// document's two tables disagree. Let the derivation
				// speak, so one message covers both routes.
				return nil, nil, -1
			}

			return t, n, rec.Ordinal
		}

		return nil, nil, -1
	}

	return nil, nil, -1
}

// restoredScopeHost finds the restored track hosting the open scope at
// path: a track in the parent scope whose current node is a composite
// and whose child segment derives that path.
//
// **The Schema ≤ 6 path**. A Schema-7 document answers by lookup in
// recordedScopeHost above; this derivation stays for documents written before
// the scope table named its own hosts, and retires with Schema 6.
//
// It reports the instance ordinal the segment carries, or -1 for a host's own
// scope. A FANNED-OUT instance's segment is `sp-<id>-<ord>`, so the ordinal —
// the one thing about an open instance that the track table cannot show — is
// derivable from the path itself, and the open set needs no record of its
// own. A host's OWN scope is looked for across ALL candidates before any
// instance reading is tried, and only a node that actually fans out can own
// an instance. Both rules exist for the same collision: `sp-a-1` is node
// `a-1`'s own scope AND instance 1 of node `a`, and a single pass would
// answer whichever the track table happened to list first. Only one of the
// two can be open at a time — they are the same DataPath — so the precedence
// decides an interpretation, not a conflict.
func restoredScopeHost(
	initial []*track, parent, path scope.DataPath,
) (*track, flow.Node, int) {
	for _, t := range initial {
		n, seg, ok := restoredHostSegment(t, parent)
		if !ok {
			continue
		}

		if child, err := t.scopePath.Append(seg); err == nil && child == path {
			return t, n, -1
		}
	}

	for _, t := range initial {
		n, seg, ok := restoredHostSegment(t, parent)
		if !ok || !fansOut(n) {
			continue
		}

		if ord, ok := iterationOrdinalOf(t, seg, path); ok {
			return t, n, ord
		}
	}

	return nil, nil, -1
}

// restoredHostSegment reports the composite node a restored track is
// executing and the scope segment that track opens under parent, or false
// when the track hosts no scope there.
func restoredHostSegment(
	t *track, parent scope.DataPath,
) (flow.Node, string, bool) {
	if t.scopePath != parent {
		return nil, "", false
	}

	n := t.steps[len(t.steps)-1].node
	if _, ok := n.(scopeHost); !ok {
		return nil, "", false
	}

	if t.scopeSeg != "" {
		return n, t.scopeSeg, true
	}

	return n, scopeSegment(n), true
}

// iterationRecordedDone reports whether the host's restored executor set
// calls instance ord finished. False when the host carries no set at all — a
// document written before Schema 6, whose fanned-out position rides the group
// record instead.
func iterationRecordedDone(host *track, ord int) bool {
	if host.iterSeed == nil {
		return false
	}

	for _, inst := range host.iterSeed.Instances {
		if inst.Ordinal == ord {
			return inst.State == iterationCompleted
		}
	}

	return false
}

// iterationOrdinalOf reports the ordinal path carries as an instance scope
// of the host track's segment — `<seg>-<ord>` under the host's own scope.
//
// The prefix is built with Append rather than compared as a string, so the
// path grammar stays in one place; and what follows it must read back as
// exactly the number it names — which is also what keeps a DESCENDANT of an
// instance scope out, since any deeper path still carries a separator.
func iterationOrdinalOf(
	t *track, seg string, path scope.DataPath,
) (int, bool) {
	prefix, err := t.scopePath.Append(seg + "-")
	if err != nil {
		return 0, false
	}

	return ordinalAfter(string(path), string(prefix))
}

// iterationOrdinals lists the ordinals of the parallel iterations that a scope belongs
// to, the outermost first (ADR-006, §2.9.3). Such an iteration has a scope of its own,
// so its path names it, also for a restored track that waits before its scope is
// rebuilt. The iterations of a sequential activity follow one another, so there is
// nothing to choose between.
func (inst *Instance) iterationOrdinals(path scope.DataPath) []int {
	var prefixes []string

	inst.s.Walk(func(n flow.Node) bool {
		if fansOut(n) {
			prefixes = append(prefixes, scopeSegment(n)+"-")
		}

		return true
	})

	var ords []int

	for _, seg := range strings.Split(string(path), scope.PathSeparator) {
		for _, prefix := range prefixes {
			if ord, ok := ordinalAfter(seg, prefix); ok {
				ords = append(ords, ord)

				break
			}
		}
	}

	return ords
}

// ordinalAfter reads the ordinal that follows prefix. What follows must read back as
// exactly the number it names.
func ordinalAfter(s, prefix string) (int, bool) {
	rest, found := strings.CutPrefix(s, prefix)
	if !found {
		return 0, false
	}

	ord, err := strconv.Atoi(rest)
	if err != nil || ord < 0 || strconv.Itoa(ord) != rest {
		return 0, false
	}

	return ord, true
}

// incidentHoldsScope reports whether the incident still holds its scope's
// pin: open states do, and so does a dead letter — the token died unconsumed,
// the scope must never settle past it (ADR-036, §2.6). While a retry runs,
// its track holds the scope instead. An incident of an earlier run holds nothing: the
// present scope has only its path.
func incidentHoldsScope(inc *incident) bool {
	return !inc.attempting && !inc.scopeGone &&
		(inc.state.open() || inc.state == incidentDeadLettered)
}

// incScope counts a spawned track into its scope's drain accounting; root
// tracks have no entry and cost nothing. Runs on the loop goroutine.
func (ls *loopState) incScope(t *track) {
	if entry, ok := ls.scopes[t.scopePath]; ok {
		entry.active++
	}
}

// decScopePinned releases one incident scope pin (ADR-036, §2.2): the count
// the failing track's exit deliberately skipped, released when the incident is
// resolved or overtaken, when its next attempt takes over the pin, or when a
// further failed attempt would be a second pin (raiseIncident). The track
// object may be gone (a post-restore incident), so the ad-hoc settle — which
// needs the live track — is skipped; an ad-hoc scope re-routes on its next
// natural settle. Runs on the loop goroutine.
func (ls *loopState) decScopePinned(ctx context.Context, path scope.DataPath) {
	entry, ok := ls.scopes[path]
	if !ok {
		return
	}

	entry.active--

	if entry.active > 0 || entry.aborting {
		return
	}

	if entry.awaitAttach {
		entry.drainPending = true

		return
	}

	ls.completeScope(ctx, path, entry)
}

// decScope counts a terminal track out of its scope; at zero the scope
// drained (ADR-023, §2.4 — no tokens remain) and completes. Runs on the loop
// goroutine.
func (ls *loopState) decScope(ctx context.Context, t *track) {
	if t.scopeGone {
		return
	}

	entry, ok := ls.scopes[t.scopePath]
	if !ok {
		return
	}

	entry.active--

	// An Ad-Hoc scope routes on every settle (ADR-035, §2.2: "the enabled set is
	// updated"), which may start further activities — so the drain check comes
	// after routing, not before it.
	if entry.adHoc != nil && ls.settleAdHoc(ctx, t.scopePath, entry, t) {
		return
	}

	if entry.active > 0 {
		return
	}

	// a Transaction abort in flight drives its own teardown (finalizeTransaction
	// off the compensation sweep); a residual draining to zero here must not
	// resume the host normally.
	if entry.aborting {
		return
	}

	// a restored scope holds its drain for the runner's re-attach — the fence
	// that makes the host state loop-readable.
	if entry.awaitAttach {
		entry.drainPending = true

		return
	}

	ls.completeScope(ctx, t.scopePath, entry)
}

// completeScope closes a drained scope and signals the activity instance
// waiting for it (ADR-023, §2.4); a queued re-entry host reopens the scope
// afterwards. Runs on the loop goroutine.
func (ls *loopState) completeScope(
	ctx context.Context,
	path scope.DataPath,
	entry *scopeEntry,
) {
	// a completion condition that was met ends the iteration, also if nothing was left
	// to cancel
	early := entry.adHoc != nil && entry.adHoc.stopped

	// a scope with a token at a Parallel join isn't complete (ADR-005, §2.4.1). What takes
	// the token away runs in the scope or ends it from outside, and its end comes here again
	// or closes the scope itself.
	if !early && !ls.stopping && ls.tokenLeft(entry.runID) {
		return
	}

	if !ls.takeIteration(ctx, entry, path, early) {
		return
	}

	// A completing composite enters the parent's completion ledger (its own
	// handler and/or its folded child ledger, ADR-026, §2.1) — recorded here,
	// while the scope's data is still readable and its handlers still armed.
	ls.recordScopeCompletion(path, entry)

	if err := ls.inst.sc.plane.CloseScope(path); err != nil {
		// a child scope still open below — a corrupt tree; fail loudly, the
		// invariant-violation class.
		ls.inst.fail(errs.New(
			errs.M("couldn't close drained scope %q", string(path)),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err)))
		ls.stopAll()

		return
	}

	ls.cancelLeftovers(entry.runID)
	ls.removeScope(path)

	// the scope's window closed — its Event Sub-Process handlers no longer guard
	// anything.
	ls.disarmScopeHandlers(path)

	ls.reportScope(
		observability.PhaseCompleted, entry.node, path, scopeFactOrdinal(entry))
	ls.reportAdHocSettled(entry, observability.PhaseCompleted)

	// an executor's own scope drains to the executor. The close is the signal —
	// one scope drains exactly once, and a closed channel needs no reader to be
	// present yet, so an instance still between its open and its wait cannot
	// miss it.
	ls.releaseScopeHost(ctx, path, entry)
}

// releaseScopeHost wakes whatever was waiting on a scope that has just left
// the table — drained, canceled or terminated — and hands the path to the
// next host queued for it (ADR-025, §2.9.3a).
//
// Every scope is opened by an activity instance's executor, so the wake is
// its drain channel: closing it needs no reader to be present yet, which is
// what lets an instance still between its open and its wait not miss the
// signal. A restored entry carries no channel until its runner re-attaches,
// and closing nothing is correct there — the re-attach either finds the entry
// and adopts its drain, or finds the path free and opens it afresh.
func (ls *loopState) releaseScopeHost(
	ctx context.Context, path scope.DataPath, entry *scopeEntry,
) {
	if entry.drain != nil {
		// Until the host has gone on, a record would show it at the activity without a
		// scope, and a restore would run the body again (ADR-033, §2.2). An iterated host
		// goes on from its recorded iterations.
		if !entry.iterating {
			entry.host.ahead.Add(1)
		}

		close(entry.drain)
	}

	ls.serveScopeQueue(ctx, path, entry)
}

// vacateScope cancels the scope at path because its host leaves it, and gives the place to
// the next token that waits for it (ADR-025, §2.9.3a). A scope inside one that is ending is
// only canceled (cancelScope): its waiting tokens end with the outer one. Loop goroutine
// only.
func (ls *loopState) vacateScope(ctx context.Context, path scope.DataPath) {
	entry, open := ls.scopes[path]
	if !open {
		return
	}

	ls.cancelScope(ctx, path, observability.PhaseCanceled)
	ls.serveScopeQueue(ctx, path, entry)
}

// serveScopeQueue re-opens a just-closed path for the host that has been
// waiting on it (ADR-025, §2.9.3a). Runs on the loop goroutine, after the
// scope is closed and its entry removed, so the open sees a free path.
//
// The remaining queue is carried onto the fresh entry rather than served
// in a loop: only one of them can hold the path, and the next one waits
// exactly as this one did.
func (ls *loopState) serveScopeQueue(
	ctx context.Context, path scope.DataPath, entry *scopeEntry,
) {
	// drop the requests whose host no longer exists to serve. A queued host
	// waits inside its roundtrip, which honors its context — so a boundary fire
	// or a terminate can take it away while it waits, leaving a request nobody
	// is listening for. Opening its scope anyway would seed the sub-process body
	// and run it DETACHED from any live token: real work, real side effects, no
	// one to receive the result.
	//
	// Its reply channel is buffered, so the unsent reply costs nothing.
	for len(entry.queue) > 0 && !entry.queue[0].host.alive() {
		entry.queue = entry.queue[1:]
	}

	if len(entry.queue) == 0 {
		return
	}

	next, rest := entry.queue[0], entry.queue[1:]

	// the token before it is still on its way out, so the save follows the turn
	ls.saveDue = ls.saveDue || next.persist
	next.persist = false

	ls.handleScopeOpen(ctx, next)

	if len(rest) == 0 {
		return
	}

	if fresh, ok := ls.scopes[path]; ok {
		fresh.queue = append(fresh.queue, rest...)

		return
	}

	// the re-open failed and replied with the error, so nothing holds the
	// path now. Serving the next one keeps the queue draining instead of
	// stranding every host behind a single failure.
	ls.serveScopeQueue(ctx, path, &scopeEntry{queue: rest})
}

// underScope reports whether p is path itself or a descendant of it.
func underScope(p, path scope.DataPath) bool {
	return p == path ||
		len(p) > len(path) && string(p[:len(path)]) == string(path) &&
			p[len(path)] == '/'
}

// cancelScope abandons a scope as a unit (ADR-023, §2.5): every live track
// under path (descendant scopes included) is stopped and its context
// canceled — a parked inner track wakes through ctx.Done, a running one
// hits the discard checkpoint — and its loop-registry state is cleared;
// the subtree's data-plane scopes close deepest-first and their entries
// drop, each reported with phase. The HOST is untouched — callers decide
// its fate (resume for a scoped Terminate, cancellation for an
// interrupting boundary, the exception flow for an error catch). Runs on
// the loop goroutine.
func (ls *loopState) cancelScope(
	ctx context.Context, path scope.DataPath, phase observability.Phase,
) {
	if _, ok := ls.scopes[path]; !ok {
		return // already closed/canceled — a late signal is benign.
	}

	ls.stopScopeWork(path)

	// close deepest-first: collect the subtree entries, longest path first.
	sub := []scope.DataPath{}

	for p := range ls.scopes {
		if underScope(p, path) {
			sub = append(sub, p)
		}
	}

	slices.SortFunc(sub, func(a, b scope.DataPath) int {
		return len(b) - len(a)
	})

	for _, p := range sub {
		entry := ls.scopes[p]
		ls.removeScope(p)

		// the canceled scope's Event Sub-Process handlers no longer guard it.
		ls.disarmScopeHandlers(p)

		// best-effort close: the subtree is being abandoned; a close error
		// here cannot be acted on beyond logging (ADR-022, §2.3(2)).
		if err := ls.inst.sc.plane.CloseScope(p); err != nil {
			ls.inst.Logger().Debug("canceled-scope close failed",
				observability.AttrScopePath, string(p), observability.AttrError, err.Error())
		}

		ls.reportScope(phase, entry.node, p, scopeFactOrdinal(entry))

		// An ad-hoc container's routing ended here however the scope was cut short
		// — a Terminate still leaves the routing canceled, so the terminal fact
		// reads Canceled while the scope's own fact carries the phase (ADR-035,
		// §2.6).
		ls.reportAdHocSettled(entry, observability.PhaseCanceled)
	}

	ls.overtakeScopeIncidents(ctx, path)
}

// overtakeScopeIncidents closes the incidents of a scope that is canceled: its failed
// steps are canceled with it, and nobody is asked about them any more (ADR-036, §2.4).
func (ls *loopState) overtakeScopeIncidents(ctx context.Context, path scope.DataPath) {
	ls.overtakeIncidents(ctx, func(inc *incident) bool {
		return underScope(inc.scopePath, path)
	})
}

// terminateScope realizes the scoped Terminate End Event (ADR-023, §2.5): the
// enclosing scope's tokens are discarded, the scope closes, and the parked
// host resumes — the composite completes abnormally-but-locally and the
// parent continues on its outgoing. A late signal for an already-closed scope
// is a benign no-op. Runs on the loop goroutine.
func (ls *loopState) terminateScope(ctx context.Context, path scope.DataPath) {
	entry, ok := ls.scopes[path]
	if !ok {
		return
	}

	ls.endScopeEarly(ctx, path, entry, observability.PhaseTerminated)
}

// endScopeEarly ends a scope from inside before it has drained, and its host goes on: a
// Terminate End Event, or the completion condition of an Ad-Hoc Sub-Process.
//
// The host of a restored scope may not have re-attached yet. Its state can't be read
// then, and it would open the scope anew and run the body a second time. So everything in
// the scope ends at once, and the re-attach ends the scope itself.
func (ls *loopState) endScopeEarly(
	ctx context.Context, path scope.DataPath, entry *scopeEntry,
	phase observability.Phase,
) {
	if entry.awaitAttach {
		entry.endPending = phase

		for p := range ls.scopes {
			if p != path && underScope(p, path) {
				ls.cancelScope(ctx, p, phase)
			}
		}

		ls.stopScopeWork(path)
		ls.disarmScopeHandlers(path)
		ls.overtakeScopeIncidents(ctx, path)

		return
	}

	if !ls.takeIteration(ctx, entry, path, true) {
		return
	}

	ls.cancelScope(ctx, path, phase)
	ls.releaseScopeHost(ctx, path, entry)
}

// stopScopeWork ends the work of a scope and of those under it: its ledgers, its
// compensations and its tracks with their loop state.
func (ls *loopState) stopScopeWork(path scope.DataPath) {
	// a canceled scope's eligibility window closes with it: its completion
	// ledger (and every ledger under it) discards — the canceled work's
	// completed activities are no longer compensable (ADR-028, §2.3).
	ls.discardLedgers(path)

	// a compensation running there is abandoned too: the end of its handler must
	// not start the next one in a closed scope.
	for id, run := range ls.sweeps {
		if underScope(run.sweep.path, path) {
			delete(ls.sweeps, id)
		}
	}

	for _, t := range ls.inst.tracks {
		if !underScope(t.scopePath, path) {
			continue
		}

		t.stop()
		ls.interrupt(t)
		t.scopeGone = true
	}
}

// reportScope emits one scope-lifecycle fact (ADR-013, §2.6).
func (ls *loopState) reportScope(
	phase observability.Phase,
	node flow.Node,
	path scope.DataPath,
	loopCounter int,
) {
	details := map[string]string{
		observability.AttrScopePath: string(path),
	}

	addLoopCounter(details, loopCounter)

	ls.inst.report(observability.Fact{
		Kind:     observability.KindScope,
		Phase:    phase,
		NodeID:   node.ID(),
		NodeName: node.Name(),
		Details:  details,
	})
}

// scopeLoopCounter returns the host's Standard-Loop iteration ordinal for a
// looped composite, or -1 when the node is not looped (so its scope facts omit
// the attribute).
func scopeLoopCounter(node flow.Node, host *track) int {
	// a looped composite that drives its own iteration publishes its pass ordinal
	// to the iteration scope facts (ADR-025, §2.13b.1f): a Standard Loop or a
	// sequential Multi-Instance (both decorator-driven, ADR-025, §2.12).
	if drivesOwnIteration(node) {
		return host.loopCounterSnap()
	}

	return -1
}

// scopeFactOrdinal is the ordinal a scope's lifecycle fact carries.
//
// A FANNED-OUT iteration reports its OWN (ADR-025, §2.13b.1f), which is the
// one on its entry: the host's loopCounter is shared by all N and stands
// still for the whole fan-out, so it cannot name any of them. Every serial
// scope reads the host's pass counter.
//
// completeScope and cancelScope ask this one question, so that a closing fact
// reports the ordinal of the opening one. interruptScopeSiblings doesn't: it
// reports the host's pass counter for a fanned-out iteration too.
func scopeFactOrdinal(entry *scopeEntry) int {
	if entry.instance {
		return entry.ordinal
	}

	return scopeLoopCounter(entry.node, entry.host)
}

// addLoopCounter adds the ordinal of an iteration, so that each pass is observable by
// itself; a scope that doesn't iterate passes -1 to omit it.
func addLoopCounter(details map[string]string, loopCounter int) {
	if loopCounter >= 0 {
		details[observability.AttrLoopCounter] = strconv.Itoa(loopCounter)
	}
}
