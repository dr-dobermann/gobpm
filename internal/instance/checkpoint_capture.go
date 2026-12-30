package instance

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// WithCheckpointing arms the instance's consistent-cut checkpoints (ADR-033,
// §2.2): owner is the engine id the ownership lease names, group the engine's
// group every record is stamped with (ADR-033, §2.8 — never empty for a
// grouped write), ttl the lease's validity window. Without this option the
// instance runs volatile; the engine wires it when a Repository is meant to
// hold the state of record. An empty owner/group or non-positive ttl leaves
// checkpointing off (the option constructors' nil-safety posture: never break
// a working default).
func WithCheckpointing(owner, group string, ttl time.Duration) Option {
	return func(cfg *newConfig) {
		if owner == "" || group == "" || ttl <= 0 {
			return
		}

		cfg.cpOwner = owner
		cfg.cpGroup = group
		cfg.cpTTL = ttl
	}
}

// checkpointTransitions lists the trackEvent kinds that close an
// observable lifecycle transition — the persist points (ADR-033, §2.2;
// the loop checkpoints AFTER applying one of these).
var checkpointTransitions = map[trackEventKind]bool{
	// a token has left a node: the node is completed and its data is committed
	evMoved:       true,
	evEnded:       true,
	evWaiting:     true,
	evTaskWaiting: true,
	evJobWaiting:  true,
	// a Call Activity park is a persist point since the call is recorded
	// (ADR-033, §2.1, item 7): the parent's document must carry the in-flight
	// call the moment the child exists — a crash between the launch and the next
	// transition would otherwise restore a parent that re-invokes.
	evCallWaiting: true,
	// an incident raise is a persist point (ADR-036, §2.5): an incident that
	// vanished with the process would be no incident at all.
	evIncident: true,
}

// liveTrackStates lists the states a track restores from — everything not yet
// finished or absorbed. Ended/merged/canceled/failed tracks are never
// persisted: their effect lives in the committed data (ADR-033, §2.1, item
// 4).
var liveTrackStates = map[trackState]bool{
	TrackCreated:            true,
	TrackReady:              true,
	TrackExecutingStep:      true,
	TrackProcessStepResults: true,
	TrackWaitForEvent:       true,
	// An iterating or scope-hosting track is live and working (ADR-025,
	// §2.13b.1e): its activity is mid-flight, so the document must carry it
	// or a restore would lose the token altogether.
	TrackIterating:    true,
	TrackHostingScope: true,
	// AwaitingMerge restores too: the track already ARRIVED at its join,
	// and the join's reachability math needs that arrival — re-entering
	// the join node re-delivers it.
	TrackAwaitingMerge: true,
	TrackAwaitSync:     true,
	// A dehydrated track is a live record whose wait is held externally
	// (ADR-033, §2.4) — persisted so the checkpoint IS the hydration source.
	TrackDehydrated: true,
}

// maybeCheckpoint captures and saves the instance's document after an applied
// transition (ADR-033, §2.2), or after one that gave birth to a waiting track,
// whose task or job is known outside from then on. Persistence never faults
// execution: an uncodable payload or a failed save degrade to the
// CheckpointDeferred fact at Warn and the instance runs on volatile until the next
// transition retries; the renewal of the lease retries a failed save too. A save
// that finds the instance claimed by another engine detaches it instead
// (saveLost), and its tracks stop.
func (ls *loopState) maybeCheckpoint(ctx context.Context, kind trackEventKind) {
	if checkpointTransitions[kind] {
		ls.saveDue = true
	}

	ls.saveIfDue(ctx)
}

// saveIfDue writes the checkpoint that an event has asked for.
func (ls *loopState) saveIfDue(ctx context.Context) {
	if ls.saveDue {
		ls.checkpointNow(ctx)
	}
}

// checkpointNow builds and saves the document unconditionally (the
// activation and terminal writes call it directly).
func (ls *loopState) checkpointNow(ctx context.Context) {
	inst := ls.inst
	if inst.cpOwner == "" || ls.detached {
		return
	}

	// a record between a move and its fork would know one branch of them
	ls.saveDue = len(ls.forking) > 0
	if ls.saveDue {
		return
	}

	if ls.writeCheckpoint(ctx, inst.State()) == saveLost {
		ls.detach()
	}
}

// eventOwed reports whether a track has done something that the loop has yet to hear of
// and that a record must not show alone: a move that owes more (track.movesOwed), or its
// end. Without the track the record would show its scope as open with nothing in it, or
// a failure without its incident. The event is on the way, and the save follows it.
func (ls *loopState) eventOwed() bool {
	for _, t := range ls.inst.tracks {
		if t.movesOwed.Load() > 0 ||
			t.running && !t.interrupted && !liveTrackStates[t.currentState()] {
			return true
		}
	}

	return false
}

// dataAhead reports whether a track has begun to write the data of a step and the record
// can't yet show that the step is over (track.beginCommit). A restore would run the step on
// its own result. The step reports to the loop when it is over, and the save follows that.
func (ls *loopState) dataAhead() bool {
	for _, t := range ls.inst.tracks {
		if t.ahead.Load() > 0 && !t.interrupted && liveTrackStates[t.currentState()] {
			return true
		}
	}

	return false
}

// writeCheckpoint builds the document of an instance in the state st and saves it. An
// instance without checkpointing has nothing to save.
func (ls *loopState) writeCheckpoint(ctx context.Context, st State) saveResult {
	inst := ls.inst
	if inst.cpOwner == "" {
		return saveDone
	}

	last := persistedStatusOf(inst, st).IsTerminal()

	// no step writes its data while the record is read
	inst.cut.Lock()

	if !last && ls.dataAhead() {
		inst.cut.Unlock()

		ls.saveDue = true

		return saveUndecided
	}

	doc, deferReason := ls.captureDocument(ctx)

	inst.cut.Unlock()

	if deferReason != "" {
		inst.reportCheckpointDeferred(deferReason)

		return saveImpossible
	}

	// asked after the capture: a track may have moved or ended while it was read. After the
	// last step no event follows, and the record of an end shows no move.
	if !last && ls.eventOwed() {
		ls.saveDue = true

		return saveUndecided
	}

	doc.Status = st.String()

	payload, err := doc.Marshal()
	if err != nil {
		inst.reportCheckpointDeferred("marshal: " + err.Error())

		return saveImpossible
	}

	res := inst.saveRecord(ctx, repository.InstanceRecord{
		ID:      inst.ID(),
		Status:  persistedStatusOf(inst, st),
		Payload: payload,
		// The partition keys (ADR-033, §2.7 and §2.8): the engine's group; the
		// tenant stays the default ("") until the Multi-tenancy ADR wires real
		// assignment.
		Group: inst.cpGroup,
		Lease: ls.lease(),
	})
	ls.unsaved = res == saveUndecided

	return res
}

// lease is what the next record says about the owner. An instance that leaves memory
// has none, so that any engine of the group may go on with it (ADR-033, §2.8).
func (ls *loopState) lease() repository.Lease {
	inst := ls.inst
	if ls.releasing {
		return repository.Lease{Incarnation: inst.cpIncarnation}
	}

	return repository.Lease{
		Owner:       inst.cpOwner,
		Incarnation: inst.cpIncarnation,
		Expiry:      inst.now().Add(inst.cpTTL),
	}
}

// captureDocument builds the checkpoint document from the loop-confined state
// — a consistent cut by construction (the loop is the single writer). A
// non-empty defer reason means the document cannot be captured faithfully: a
// read or an encoding failed (ADR-033, §2.10).
func (ls *loopState) captureDocument(
	ctx context.Context,
) (*checkpoint.Document, string) {
	inst := ls.inst

	// Every composite construct records its position, so none defers the
	// capture: only a real read or encoding failure does, loudly.

	doc := &checkpoint.Document{
		InstanceID:      inst.ID(),
		ParentID:        inst.parentInstanceID,
		CallNodeID:      inst.callNodeID,
		ProcessID:       inst.s.ProcessID,
		Version:         inst.s.Version,
		Status:          inst.State().String(),
		ConvKeys:        inst.corr.snapshotKeys(),
		CompletedBy:     inst.performers.snapshot(),
		IterationOwners: inst.iterationOwners.snapshot(),
		Iterations:      inst.iterations.records(),
		StartedAt:       inst.startedAtRFC3339(),
	}

	for _, path := range inst.sc.plane.OpenPaths() {
		dd, err := inst.sc.plane.OwnData(path)
		if err != nil {
			return nil, "scope read: " + err.Error()
		}

		raw, err := checkpoint.EncodeData(ctx, string(path), dd)
		if err != nil {
			return nil, "encode: " + err.Error()
		}

		rec := checkpoint.ScopeRecord{Path: string(path), Data: raw}

		// who opened it (Schema 7, ADR-025, §2.9.3a). The loop's own entry already
		// knows, so recording it costs one field and spares restore a search that
		// needs a precedence rule. The root scope and any path with no entry are
		// left unnamed — the same "nothing to rebuild" reading a Schema-6 document
		// gets.
		if entry, ok := ls.scopes[path]; ok && entry.host != nil {
			rec.HostTrack = entry.host.ID()

			// -1 marks a host's OWN scope; an instance carries its
			// 0-based ordinal. The two are distinguished here rather
			// than by re-reading the path, which is the whole point.
			rec.Ordinal = -1
			if entry.instance {
				rec.Ordinal = entry.ordinal
			}

			rec.Ending = string(entry.endPending)
		}

		doc.Scopes = append(doc.Scopes, rec)
	}

	for path, entries := range ls.ledgers {
		rr, err := ledgerRecords(ctx, string(path), entries)
		if err != nil {
			return nil, "ledger encode: " + err.Error()
		}

		doc.Ledgers = append(doc.Ledgers, rr...)
	}

	shown := map[*track]shownStep{}

	for _, t := range inst.tracks {
		// a sweep handler's track is fully represented by its SweepRecord.Running —
		// restoring it as a plain track TOO would run the handler twice.
		if _, isHandler := ls.sweeps[t.ID()]; isHandler {
			continue
		}

		// an interrupted track is over, although its goroutine may not have
		// noticed yet.
		if t.interrupted {
			continue
		}

		rec, step, err := trackRecord(ctx, ls, t, ls.iter[t.ID()])
		if err != nil {
			return nil, "encode: " + err.Error()
		}

		if step != nil {
			doc.Tracks = append(doc.Tracks, rec)
			shown[t] = shownStep{step: step, pass: rec.Pass}
		}
	}

	sweeps, encErr := ls.sweepRecords(ctx)
	if encErr != "" {
		return nil, encErr
	}

	doc.Sweeps = sweeps
	doc.Calls = ls.callRecords(shown)
	doc.AdHoc = ls.adHocRecords()
	doc.Boundaries = ls.boundaryRecords()
	doc.Handlers = ls.handlerRecords()
	doc.Interrupted = ls.interruptedRecords()
	doc.Incidents = inst.incidentRecords()

	return withoutHandlers(doc), ""
}

// adHocRecords captures every open Ad-Hoc container's routing state (ADR-033,
// §2.10). All of it — the progress maps, the offer, the flags — is
// loop-owned, so the capture is a consistent cut by construction. The running
// counts are deliberately absent: each routed track's record carries its
// AdHocActivity, and restore rebuilds the counts from the track table rather
// than trusting two tables to agree.
func (ls *loopState) adHocRecords() []checkpoint.AdHocRecord {
	out := make([]checkpoint.AdHocRecord, 0, len(ls.scopes))

	for path, entry := range ls.scopes {
		if entry.adHoc == nil {
			continue
		}

		rec := checkpoint.AdHocRecord{
			HostTrack:  entry.host.ID(),
			ScopePath:  string(path),
			Completed:  copyCounts(entry.adHoc.completed),
			StopReason: entry.adHoc.stopReason,
			Stopped:    entry.adHoc.stopped,
		}

		for _, n := range entry.adHoc.offered {
			rec.Offered = append(rec.Offered, n.ID())
		}

		out = append(out, rec)
	}

	// scope paths are unique, so the sort makes the document
	// deterministic (the ordered-records discipline).
	sort.Slice(out, func(i, j int) bool {
		return out[i].ScopePath < out[j].ScopePath
	})

	return out
}

// boundaryRecords captures the boundary events armed over the live tracks
// (ADR-007, §2.4). ls.watchers is loop-owned and the capture runs on the loop,
// so no lock is involved — unlike the track records, whose fields the tracks'
// own goroutines write.
//
// A watch over a track that is no longer live is skipped: the capture writes
// what a restore must rebuild, and a boundary whose host is gone guards
// nothing. A track that has ended in an incident still guards its activity
// (ADR-036, §2.4).
func (ls *loopState) boundaryRecords() []checkpoint.BoundaryRecord {
	var out []checkpoint.BoundaryRecord

	for trackID, ws := range ls.watchers {
		t, live := ls.inst.tracks[trackID]
		if !live {
			continue
		}

		if st := t.currentState(); st != TrackIncident && !liveTrackStates[st] {
			continue
		}

		for _, w := range ws {
			rec := checkpoint.BoundaryRecord{
				HostTrack:  trackID,
				BoundaryID: w.boundary.ID(),
				DefIndex:   w.defIndex,
				Fired:      w.fired,
				Met:        w.cond.holds(),
			}

			if !w.deadline.IsZero() {
				rec.Timer = &checkpoint.TimerDescriptor{
					Deadline:   w.deadline,
					CyclesLeft: w.cycles,
				}
			}

			out = append(out, rec)
		}
	}

	return out
}

// interruptedRecords names the scopes that an interrupting Event Sub-Process has taken
// (ADR-033, §2.1, item 10).
func (ls *loopState) interruptedRecords() []string {
	out := make([]string, 0, len(ls.scopeInterrupted))

	for path := range ls.scopeInterrupted {
		out = append(out, string(path))
	}

	slices.Sort(out)

	return out
}

// handlerRecords captures the armed Event Sub-Processes whose trigger has a state of its
// own: a timer or a condition (ADR-033, §2.1, item 10).
func (ls *loopState) handlerRecords() []checkpoint.HandlerRecord {
	var out []checkpoint.HandlerRecord

	for path, ws := range ls.scopeHandlers {
		for _, w := range ws {
			rec := checkpoint.HandlerRecord{
				ScopePath: string(path),
				NodeID:    w.handler.ID(),
				Fired:     w.spent,
				Met:       w.cond.holds(),
			}

			switch {
			case !w.deadline.IsZero():
				rec.Timer = &checkpoint.TimerDescriptor{
					Deadline: w.deadline, CyclesLeft: w.cycles,
				}

			case !w.loopOwned:
				continue
			}

			out = append(out, rec)
		}
	}

	// the ordered-records discipline
	slices.SortFunc(out, func(a, b checkpoint.HandlerRecord) int {
		return cmp.Or(cmp.Compare(a.ScopePath, b.ScopePath), cmp.Compare(a.NodeID, b.NodeID))
	})

	return out
}

// ledgerRecords flattens one scope's ledger (folded children recurse
// into their own records under the same scope path — the ordinal +
// activity id keep them addressable).
func ledgerRecords(
	ctx context.Context, path string, entries []*ledgerEntry,
) ([]checkpoint.LedgerRecord, error) {
	out := make([]checkpoint.LedgerRecord, 0, len(entries))

	for _, e := range entries {
		rec, err := ledgerRecordOf(ctx, path, e)
		if err != nil {
			return nil, err
		}

		out = append(out, rec)

		folded, err := ledgerRecords(ctx, path, e.folded)
		if err != nil {
			return nil, err
		}

		out = append(out, folded...)
	}

	return out, nil
}

// ledgerRecordOf encodes ONE ledger entry (folded children not included — the
// sweep queue is 1:1 entry→handler run).
func ledgerRecordOf(
	ctx context.Context, path string, e *ledgerEntry,
) (checkpoint.LedgerRecord, error) {
	snap, err := checkpoint.EncodeData(ctx, path, e.snapshot)
	if err != nil {
		return checkpoint.LedgerRecord{}, err
	}

	return checkpoint.LedgerRecord{
		ScopePath:       path,
		ActivityID:      e.activityID,
		ActivityName:    e.activityName,
		HandlerID:       e.handlerID,
		HandlerName:     e.handlerName,
		Snapshot:        snap,
		Ordinal:         e.ordinal,
		HandlerEventSub: e.handlerEventSub,
	}, nil
}

// shownStep is where the record of a track shows it: the visit of the node, and the pass if
// the activity runs one at a time.
type shownStep struct {
	step *stepInfo
	pass *checkpoint.IterationEntry
}

// at says whether the caller is still at the call. It moves on its own goroutine, so it may
// have gone further before the loop hears of it.
func (s shownStep) at(entry *callEntry) bool {
	return s.step == entry.step &&
		(s.pass == nil || s.pass.Ordinal == entry.ord)
}

// callRecords captures the in-flight Call Activities (ADR-033, §2.1, item 7):
// the parent's half of the symmetric link — the awaited child, the call node
// and the parked caller track. The child instance is its own record; ls.calls
// is loop-owned, so the read is a consistent cut.
//
// A call whose result the caller has got is recorded as long as the record of the caller,
// shown, doesn't tell that the result is in: a restore takes it from the child once more
// and doesn't call again (ADR-025, §2.13).
func (ls *loopState) callRecords(
	shown map[*track]shownStep,
) []checkpoint.CallRecord {
	if len(ls.calls) == 0 {
		return nil
	}

	out := make([]checkpoint.CallRecord, 0, len(ls.calls))

	for id, entry := range ls.calls {
		if entry.answered && !shown[entry.track].at(entry) {
			continue
		}

		out = append(out, checkpoint.CallRecord{
			ChildID: id,
			NodeID:  entry.node.ID(),
			TrackID: entry.track.ID(),
			Ordinal: entry.ord,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].ChildID < out[j].ChildID
	})

	return out
}

// sweepRecords captures the resolving compensation sweeps (ADR-033, §2.1,
// item 6): one record per live handler run — the parked thrower (or the
// Transaction host), the remaining queue in run order, and the entry being
// undone, which RE-RUNS on restore (a handler is an effect; at-least-once per
// ADR-033, §2.3). Everything read is loop-owned.
func (ls *loopState) sweepRecords(
	ctx context.Context,
) ([]checkpoint.SweepRecord, string) {
	if len(ls.sweeps) == 0 {
		return nil, ""
	}

	out := make([]checkpoint.SweepRecord, 0, len(ls.sweeps))

	for _, run := range ls.sweeps {
		rec := checkpoint.SweepRecord{
			ScopePath: string(run.sweep.path),
			Wait:      run.sweep.wait,
		}

		if run.sweep.thrower != nil && !run.sweep.thrower.interrupted {
			rec.ThrowerTrack = run.sweep.thrower.ID()
		}

		if run.sweep.txHost != nil && !run.sweep.txHost.interrupted {
			rec.TxHostTrack = run.sweep.txHost.ID()
		}

		running, err := ledgerRecordOf(ctx, rec.ScopePath, run.entry)
		if err != nil {
			return nil, "encode: " + err.Error()
		}

		rec.Running = &running

		for _, e := range run.sweep.queue {
			qr, err := ledgerRecordOf(ctx, rec.ScopePath, e)
			if err != nil {
				return nil, "encode: " + err.Error()
			}

			rec.Queue = append(rec.Queue, qr)
		}

		out = append(out, rec)
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].ScopePath < out[j].ScopePath
	})

	return out, ""
}

// trackRecord captures one live track, and returns the step that the record shows, nil for
// a track that isn't live. Every read rides the track mutex: the capture runs on the loop
// goroutine while the track's own goroutine may be mid-arming (writes guarded on its side
// too). mirror is the loop-owned iteration position of an own-iteration host, nil for every
// other track.
func trackRecord(
	ctx context.Context, ls *loopState, t *track, mirror *iterMirror,
) (checkpoint.TrackRecord, *stepInfo, error) {
	t.m.RLock()
	defer t.m.RUnlock()

	if !liveTrackStates[t.state] {
		return checkpoint.TrackRecord{}, nil, nil
	}

	rec := checkpoint.TrackRecord{
		ID:        t.ID(),
		State:     t.state.String(),
		NodeID:    t.steps[len(t.steps)-1].node.ID(),
		ScopePath: string(t.scopePath),
		ScopeSeg:  t.scopeSeg,
		TaskID:    t.taskID,
		// the routed-activity assignment is set pre-spawn on the loop (spawnAdHoc)
		// and never rewritten, so the read is safe here; restore rebuilds the
		// container's running counts from it.
		AdHocActivity: t.adHocActivity,
		Prev:          append([]string{}, t.prev...),
		MsgDefIDs:     append([]string{}, t.msgDefIDs...),
		LoopCounter:   t.loopCounter,
		Trailing:      t.trailing.ids(),
	}

	if step := t.steps[len(t.steps)-1]; isJoin(step.node) {
		rec.Survivor = step.joined

		if step.inFlow != nil {
			rec.InFlow = step.inFlow.ID()
		}
	}

	// A released wait needs its deadline more than a live one: the last save
	// before the instance leaves memory is the only place that keeps it
	// (ADR-033, §2.5).
	waits := t.state == TrackWaitForEvent || t.state == TrackDehydrated

	if waits {
		t.recordTimers(&rec)
	}

	if passesInTurn(t.steps[len(t.steps)-1].node) {
		rec.Pass = &withTaskIDs(ls, t, []checkpoint.IterationEntry{
			{Ordinal: t.loopCounter, State: iterationRunning},
		})[0]
	}

	// Read after the pass: a result of a later pass is replaced when that pass
	// runs again, a missing one is never made up for.
	results, err := t.results.Load().record(ctx, t.ID())
	if err != nil {
		return checkpoint.TrackRecord{}, nil, err
	}

	rec.Results = results

	// the own-iteration position. Until the host has a mirror, it is the position
	// a restore brought (iterRecord). The mirror stays, whatever step-state the
	// host shows between passes, until the host moves on or ends. It is
	// loop-owned, so its read is loop-serialized. The staging it points to is
	// written by the loop for a composite pass, and by the decorator's goroutine
	// for a leaf and for a fan-out: there the array's own lock guards the read.
	rec.Iteration = t.iterRecord

	if mirror != nil && mirror.node == t.steps[len(t.steps)-1].node {
		if err := recordIteration(ctx, ls, &rec, t, mirror); err != nil {
			return checkpoint.TrackRecord{}, nil, err
		}
	}

	return rec, t.steps[len(t.steps)-1], nil
}

// recordIteration writes the host's iteration position onto its track record,
// as an executor set (ADR-025, §2.13).
//
// Every mirrored host writes one. `TrackRecord.MI` is written by nothing: it
// is only read, so that a schema-5 document still restores.
func recordIteration(
	ctx context.Context, ls *loopState, rec *checkpoint.TrackRecord, t *track,
	mirror *iterMirror,
) error {
	var staging json.RawMessage

	if mirror.staging != nil {
		raw, err := checkpoint.EncodeValue(ctx, "track "+t.ID(), mirror.staging)
		if err != nil {
			return err
		}

		staging = raw
	}

	rec.Iteration = &checkpoint.IterationRecord{
		Kind:         mirror.kind,
		N:            mirror.n,
		Completed:    mirror.completed,
		ConditionMet: mirror.conditionMet,
		Last:         mirror.last,
		Staging:      staging,
		Instances:    withTaskIDs(ls, t, mirror.instances),
	}

	return nil
}

// withTaskIDs stamps each instance with the parked-work identity it was
// announced under, so a restore returns it rather than minting a new one
// (ADR-020, §2.12).
//
// Read at CAPTURE rather than posted at launch, because an instance mints its
// id when it parks — after the position is posted, and only if it parks at
// all. Reading here also keeps the loop's mirror describing positions, which
// is what it is for.
func withTaskIDs(
	ls *loopState, t *track, insts []checkpoint.IterationEntry,
) []checkpoint.IterationEntry {
	if len(insts) == 0 {
		return insts
	}

	// from the TRACK's live register rather than the executor: a released
	// track has none left to ask, and that is exactly the capture whose ids
	// matter — the one a restore reads (track.rememberTaskID).
	ids := t.taskIDRegister()
	if len(ids) == 0 {
		return insts
	}

	out := make([]checkpoint.IterationEntry, len(insts))
	copy(out, insts)

	for i := range out {
		id, ok := ids[out[i].Ordinal]
		if !ok {
			continue
		}

		out[i].TaskID = id

		// and the verdict its announcement resolved, beside the identity it
		// was announced under. Read off the loop-owned registry, on the loop
		// goroutine, where it was written once and never rewritten — see
		// eligibility_record.go for why a restore cannot recompute it.
		if entry, known := ls.tasks[id]; known {
			out[i].Eligible = freezeEligibility(entry.eligible)
		}
	}

	return out
}

// persistedStatus maps the runtime lifecycle onto the repository's
// persisted status vocabulary.
var persistedStatusMap = map[State]repository.Status{
	Created:     repository.StatusActive,
	Active:      repository.StatusActive,
	Completed:   repository.StatusCompleted,
	Terminating: repository.StatusTerminated,
	Terminated:  repository.StatusTerminated,
	// a dehydrated instance is in-flight, not terminal and not
	// operator-suspended — recovery claims it as an active record and wakes it
	// from its checkpoint (ADR-033, §2.1, item 2).
	Dehydrated: repository.StatusActive,
}

func persistedStatus(s State) repository.Status {
	if st, ok := persistedStatusMap[s]; ok {
		return st
	}

	return repository.StatusActive
}

// persistedStatusOf is the incident-aware persisted status (ADR-036, §2.5):
// an in-flight instance with open incidents persists as
// StatusActiveIncidents, so "what needs an operator" is answerable from the
// store without loading payloads. The runtime State vocabulary is untouched —
// the condition is a predicate, not a state (ADR-036, §2.2). Loop goroutine
// only (it reads the loop-owned incident set).
func persistedStatusOf(inst *Instance, state State) repository.Status {
	st := persistedStatus(state)
	if st == repository.StatusActive && inst.openIncidents() > 0 {
		return repository.StatusActiveIncidents
	}

	return st
}

// reportCheckpointDeferred emits the degradation fact (ADR-013, §2.6): the
// instance keeps running, the operator sees durability is off.
func (inst *Instance) reportCheckpointDeferred(reason string) {
	inst.report(observability.Fact{
		Kind:  observability.KindInstanceState,
		Phase: observability.PhaseCheckpointDeferred,
		Details: map[string]string{
			observability.AttrReason:    reason,
			observability.AttrProcessID: inst.s.ProcessID,
			observability.AttrVersion:   strconv.Itoa(inst.s.Version),
		},
	})
}
