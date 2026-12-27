package thresher

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
)

func editDoc(
	t *testing.T, rec *repository.InstanceRecord, edit func(*checkpoint.Document),
) {
	t.Helper()

	doc, err := checkpoint.Unmarshal(rec.Payload)
	require.NoError(t, err)
	edit(doc)

	rec.Payload, err = doc.Marshal()
	require.NoError(t, err)
}

// callingRecords saves a caller with its called instances, each waiting for its timer.
func callingRecords(
	t *testing.T, th *Thresher, caller string, children ...string,
) map[string]repository.InstanceRecord {
	t.Helper()

	recs := map[string]repository.InstanceRecord{
		caller: waitingRecord(t, th, caller)}

	for _, id := range children {
		rec := waitingRecord(t, th, id)
		editDoc(t, &rec, func(d *checkpoint.Document) { d.ParentID = caller })
		recs[id] = rec
	}

	rec := recs[caller]
	editDoc(t, &rec, func(d *checkpoint.Document) {
		for _, id := range children {
			d.Calls = append(d.Calls, checkpoint.CallRecord{
				ChildID: id, NodeID: "elsewhere", TrackID: "t-1"})
		}
	})
	recs[caller] = rec

	return recs
}

func saveAll(
	t *testing.T, th *Thresher, recs map[string]repository.InstanceRecord,
) {
	t.Helper()

	for _, rec := range recs {
		require.NoError(t, th.cfg.Repository().Save(t.Context(), rec))
	}
}

func leaseOf(t *testing.T, th *Thresher, id string) repository.Lease {
	t.Helper()

	rec, found, err := th.cfg.Repository().Load(context.Background(), id)
	require.NoError(t, err)
	require.True(t, found)

	return rec.Lease
}

// T-14: what this engine can't run it doesn't claim.
func TestAnUnknownVersionIsNotClaimed(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-nov")
	defer cancel()

	unregisteredRecord(t, th, "nov")

	_, err := th.claimInstance(t.Context(), "nov", claimToWake, nil)
	require.ErrorContains(t, err, "isn't registered")
	require.Zero(t, leaseOf(t, th, "nov"))
}

// T-14: the second called instance can't be rebuilt, so nothing of the tree runs and
// nothing stays claimed.
func TestABrokenCallTreeIsGivenBackWhole(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-tree")
	defer cancel()

	recs := callingRecords(t, th, "P", "C1", "C2")
	broken := recs["C2"]
	addBrokenTrack(t, &broken)
	recs["C2"] = broken
	saveAll(t, th, recs)

	require.ErrorContains(t, th.recoverListed(t.Context(), "P"),
		`the instance "C2" doesn't rebuild`)

	for id := range recs {
		require.False(t, th.hasInstance(id), id)
		require.Equal(t, repository.Lease{Incarnation: 1}, leaseOf(t, th, id), id)
	}

	_, held := th.claimWake("C1")
	require.True(t, held, "the latches are free")
}

// The caller is rebuilt and finds then that it can't take its call over: what it has
// called leaves this engine as well.
func TestACallerThatGivesUpTakesItsCallsAlong(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-up")
	defer cancel()

	// the record says that the call stands at another node than the caller
	saveAll(t, th, callingRecords(t, th, "P", "C"))
	require.NoError(t, th.recoverListed(t.Context(), "P"))

	for _, id := range []string{"P", "C"} {
		require.Eventually(t, func() bool {
			return !th.hasInstance(id) &&
				leaseOf(t, th, id).Owner == ""
		}, 5*time.Second, 5*time.Millisecond, id)
	}
}

// An instance that this engine had before a crash still has a valid lease of the same
// engine id. A called one belongs to the previous run as well.
func TestARecoveryTakesNoValidLeaseOfItsOwn(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-own")
	defer cancel()

	recs := callingRecords(t, th, "P", "C")
	child := recs["C"]
	child.Lease = repository.Lease{Owner: "engine-own", Incarnation: 4,
		Expiry: wakeEpoch.Add(time.Minute)}
	recs["C"] = child
	saveAll(t, th, recs)

	require.ErrorContains(t, th.recoverListed(t.Context(), "P"),
		`the called instance "C" is live on engine "engine-own"`)
	require.False(t, th.hasInstance("P"))
	require.Equal(t, child.Lease, leaseOf(t, th, "C"))
	require.Empty(t, leaseOf(t, th, "P").Owner)

	require.NoError(t, th.recoverListed(t.Context(), "C"))
	require.Equal(t, child.Lease, leaseOf(t, th, "C"))
}

// T-13: no failure is reported for a child whose caller another engine has.
func TestAChildOfAnotherEnginesCallerIsNoFailure(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-other")
	defer cancel()

	recs := callingRecords(t, th, "P", "C")
	caller := recs["P"]
	caller.Lease = repository.Lease{Owner: "engine-9", Incarnation: 1,
		Expiry: wakeEpoch.Add(time.Hour)}
	recs["P"] = caller
	saveAll(t, th, recs)

	require.NoError(t, th.recoverListed(t.Context(), "C"))
	require.False(t, th.hasInstance("C"))
	require.Zero(t, leaseOf(t, th, "C"))
}

// A failure to give a claim back is told, and the lease expires by itself.
func TestAGiveBackThatFailsIsLogged(t *testing.T) {
	log := &warnLog{}

	th, err := New("engine-gb", WithoutBanner(), WithoutStartupConfig(),
		WithLogger(log), WithRepository(&claimStubRepo{
			saveErr: errors.New("the store is down")}))
	require.NoError(t, err)

	th.giveBack(t.Context(), &claim{
		rec: repository.InstanceRecord{ID: "i-gb"}})
	require.Contains(t, log.String(), "the store is down")
	require.Contains(t, log.String(), "i-gb")
}

// FIX-048 T-6: a dropped signal is told at Warn with the engine that has the instance.
func TestADroppedTriggerNamesTheOwner(t *testing.T) {
	log := &warnLog{}

	th, err := New("engine-dt", WithoutBanner(), WithoutStartupConfig(),
		WithLogger(log))
	require.NoError(t, err)

	def := wakeSignalDef(t, "dt")
	h := &subHolder{th: th, instanceID: "i-dt", trackID: "t-1", eDef: def}

	pending, again := th.pendingOf(h, def)

	th.reportDropOrFailure(h, pending, def, again,
		refuse(finishedAlready, "i-dt", ""))
	require.Empty(t, log.String(), "nothing is lost")

	th.reportDropOrFailure(h, pending, def, again,
		refuse(heldElsewhere, "i-dt", "engine-9"))
	require.Contains(t, log.String(), "engine-9")
}

// warnLog keeps what is logged at Warn.
type warnLog struct{ bytes.Buffer }

func (l *warnLog) Debug(string, ...any) {}
func (l *warnLog) Info(string, ...any)  {}
func (l *warnLog) Error(string, ...any) {}
func (l *warnLog) Warn(msg string, args ...any) {
	l.WriteString(msg)

	for _, a := range args {
		if s, ok := a.(string); ok {
			l.WriteString(" " + s)
		}
	}
}

var _ observability.Logger = (*warnLog)(nil)

// Of a call tree the claim takes what is to run: neither an instance that has finished
// nor one that a broken record names twice.
func TestAClaimTakesWhatIsToRun(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-part")
	defer cancel()

	recs := callingRecords(t, th, "P", "P2", "C1", "C2")
	delete(recs, "P2")

	caller := recs["P"]
	editDoc(t, &caller, func(d *checkpoint.Document) { d.Calls[0].ChildID = "P" })
	recs["P"] = caller

	over := recs["C1"]
	over.Status = repository.StatusCompleted
	recs["C1"] = over
	saveAll(t, th, recs)

	tree := &callTree{thr: th, seen: map[string]struct{}{}}
	defer tree.releaseLatches()

	require.NoError(t, tree.claim(t.Context(), "P", claimToRecover, nil))
	require.Len(t, tree.claims, 2)
	require.Equal(t, "P", tree.claims[0].rec.ID)
	require.Equal(t, "C2", tree.claims[1].rec.ID)
	require.Zero(t, leaseOf(t, th, "C1"))
}

// Another engine ends the orphan first, and that is no failure.
func TestAnOrphanThatAnotherEngineEndsIsNoFailure(t *testing.T) {
	base := memrepo.New()
	require.NoError(t, base.RegisterGroup(t.Context(), "orphans"))

	th, err := New("orphans", WithoutBanner(), WithoutStartupConfig(),
		WithRepository(&failingSaveRepo{Repository: base, id: "C",
			err: errs.New(errs.M("changed"), errs.C(errorClass, errs.ConcurrentUpdate))}))
	require.NoError(t, err)

	recs := callingRecords(t, th, "P", "C")
	caller := recs["P"]
	caller.Status = repository.StatusTerminated
	require.NoError(t, base.Save(t.Context(), caller))
	require.NoError(t, base.Save(t.Context(), recs["C"]))

	require.NoError(t, th.recoverListed(t.Context(), "C"))
}

// countingHub counts the subscriptions that stand.
type countingHub struct {
	eventproc.EventHub
	taken, standing int
}

func (h *countingHub) RegisterEvent(
	eventproc.EventProcessor, flow.EventDefinition,
) error {
	h.taken++
	h.standing++

	return nil
}

func (h *countingHub) UnregisterEvent(eventproc.EventProcessor, string) error {
	h.standing--

	return nil
}

// The first called instance has been restored and has subscribed when the second fails.
func TestABrokenCallTreeLeavesNoSubscription(t *testing.T) {
	th, err := New("engine-subs", WithoutBanner(), WithoutStartupConfig(),
		WithRepository(memrepo.New()), WithClock(clocktest.New(wakeEpoch)))
	require.NoError(t, err)

	hub := &countingHub{EventHub: th.eventHub}
	th.eventHub = hub
	require.NoError(t, th.Run(t.Context()))

	recs := callingRecords(t, th, "P", "C1", "C2")
	broken := recs["C2"]
	addBrokenTrack(t, &broken)
	recs["C2"] = broken
	saveAll(t, th, recs)

	require.ErrorContains(t, th.recoverListed(t.Context(), "P"), "doesn't rebuild")
	require.Positive(t, hub.taken)
	require.Zero(t, hub.standing)
}

// An answer that is older than the last hold doesn't take the wait away.
func TestAnOutdatedAnswerKeepsTheHold(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-out")
	defer cancel()

	def := wakeSignalDef(t, "out")
	hold := func() {
		require.NoError(t, th.HoldSubscription("i-1", "t-1", def, nil, exec.WaitNode))
	}
	hold()

	h := th.subs[subKey{"i-1", "t-1", def.ID()}]
	_, again := th.pendingOf(h, def)

	hold()
	require.False(t, th.giveUpHold(h, again))
	require.Len(t, th.subs, 1)

	_, again = th.pendingOf(h, def)
	require.True(t, th.giveUpHold(h, again))
	require.Empty(t, th.subs)
	require.True(t, th.giveUpHold(h, again), "it is given up already")
}
