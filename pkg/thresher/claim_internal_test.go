package thresher

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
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
		require.NoError(t, th.HoldSubscription("i-1", "t-1", def, nil, exec.WaitNode, nil))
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

// iterationKeyOf declares a key that is the payload of the message ORDER.
func iterationKeyOf(t *testing.T) *bpmncommon.CorrelationKey {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	read := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			d, err := ds.Find(ctx, "ORDER_in")
			if err != nil {
				return nil, err
			}

			return d.Value(), nil
		})

	re, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(read,
		bpmncommon.MustMessage("ORDER", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("ORDER_in"))))
	require.NoError(t, err)

	prop, err := bpmncommon.NewCorrelationProperty("orderProp", "string",
		[]bpmncommon.CorrelationPropertyRetrievalExpression{*re})
	require.NoError(t, err)

	key, err := bpmncommon.NewCorrelationKey("order",
		[]bpmncommon.CorrelationProperty{*prop})
	require.NoError(t, err)

	return key
}

// messageWith is an ORDER that has come with the payload.
func messageWith(t *testing.T, payload string) flow.EventDefinition {
	t.Helper()

	return events.MustMessageEventDefinition(
		bpmncommon.MustMessage("ORDER", data.MustItemDefinition(
			values.NewVariable(payload), foundation.WithID("ORDER_in"))), nil)
}

// iterationHolds makes an engine hold the wait of each value, in this order, at one
// catch of an instance.
func iterationHolds(
	t *testing.T, th *Thresher, instanceID string, values ...string,
) (flow.EventDefinition, []*subHolder) {
	t.Helper()

	def := wakeMessageDef(t, "ORDER")
	key := iterationKeyOf(t)
	held := make([]*subHolder, len(values))

	for i, v := range values {
		track := "t-" + strconv.Itoa(i)
		require.NoError(t, th.HoldSubscription(instanceID, track, def, nil,
			exec.WaitNode, &exec.WaitIteration{Key: key, Value: v, Ordinals: []int{i}}))
		held[i] = th.subs[subKey{instanceID, track, def.ID()}]
	}

	return def, held
}

// Another engine has the instance: every iteration answers so, whether the message is
// for one of them or not, and none keeps its hold.
func TestIterationsOfAnotherEngineReturnTheMessage(t *testing.T) {
	for _, value := range []string{"a", "elsewhere"} {
		t.Run(value, func(t *testing.T) {
			th, cancel := armedWakeEngine(t, "engine-iter")
			defer cancel()

			rec := waitingRecord(t, th, "I")
			rec.Lease = repository.Lease{Owner: "engine-9", Incarnation: 1,
				Expiry: wakeEpoch.Add(time.Hour)}
			saveAll(t, th, map[string]repository.InstanceRecord{"I": rec})

			_, held := iterationHolds(t, th, "I", "a", "b")
			msg := messageWith(t, value)

			for _, h := range held {
				require.ErrorIs(t, h.ProcessEvent(t.Context(), msg),
					eventproc.ErrNotTaken)
			}

			require.Empty(t, th.subs)
			require.ErrorIs(t, held[1].ProcessEvent(t.Context(), messageWith(t, "b")),
				eventproc.ErrNotTaken, "a message after that isn't taken either")
		})
	}
}

// The record has gone on without this engine, and the wait isn't in it any more: what the
// engine knows of the other iterations is as old, so the message goes back.
func TestAGoneIterationReturnsTheMessage(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-gone")
	defer cancel()

	saveAll(t, th, map[string]repository.InstanceRecord{
		"I": waitingRecord(t, th, "I")})

	_, held := iterationHolds(t, th, "I", "a", "b")
	msg := messageWith(t, "a")

	for _, h := range []*subHolder{held[1], held[0]} {
		require.ErrorIs(t, h.ProcessEvent(t.Context(), msg), eventproc.ErrNotTaken)
	}

	require.Empty(t, th.subs)
}

// One of the holds has been kept by a rebuilt instance since the answer: none goes.
func TestHoldsAreGivenUpTogether(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-both")
	defer cancel()

	def, held := iterationHolds(t, th, "I", "a", "b")
	before := th.siblingsOf(held[0])
	require.Len(t, before, 2)

	require.NoError(t, th.HoldSubscription("I", "t-1", def, nil, exec.WaitNode,
		held[1].iteration))
	require.False(t, th.giveUpHolds(before))
	require.Len(t, th.subs, 2)

	require.True(t, th.giveUpHolds(th.siblingsOf(held[0])))
	require.Empty(t, th.subs)
}

// The outer ordinal decides first, and only waits of one catch in one instance are
// compared.
func TestTheLowestOrdinalsComeFirst(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-first")
	defer cancel()

	key, def := iterationKeyOf(t), wakeMessageDef(t, "ORDER")
	hold := func(
		instanceID, track string, def flow.EventDefinition, value string, ords ...int,
	) *subHolder {
		require.NoError(t, th.HoldSubscription(instanceID, track, def, nil,
			exec.WaitNode, &exec.WaitIteration{Key: key, Value: value, Ordinals: ords}))

		return th.subs[subKey{instanceID, track, def.ID()}]
	}

	hold("I", "t-1", def, "k", 1, 0)
	first := hold("I", "t-2", def, "k", 0, 1)
	hold("I", "t-3", def, "k", 0, 10)
	other := hold("I", "t-4", def, "", 0, 0)
	hold("another", "t-5", def, "k", 0, 0)
	hold("I", "t-6", wakeMessageDef(t, "ORDER"), "k", 0, 0)

	held := th.siblingsOf(other)
	require.Len(t, held, 4)
	require.Same(t, first, firstWith(held, "k"))
	require.Same(t, other, firstWith(held, ""), "an empty value is a value")
	require.Nil(t, firstWith(held, "nobody's"))
}

// A message without a key is not for the iteration with the empty value.
func TestAMessageWithoutAKeyWakesNobody(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-nokey")
	defer cancel()

	saveAll(t, th, map[string]repository.InstanceRecord{
		"I": waitingRecord(t, th, "I")})

	_, held := iterationHolds(t, th, "I", "")

	require.NoError(t, held[0].ProcessEvent(t.Context(), wakeMessageDef(t, "OTHER")))
	require.Len(t, th.subs, 1)
	require.Zero(t, leaseOf(t, th, "I"), "the instance isn't touched")
}

// FIX-049 T-19: requests that come together wait for their turn, however often others
// come first.
func TestACrowdTakesTheLatchInTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		th, err := New("engine-crowd", WithoutBanner(), WithoutStartupConfig())
		require.NoError(t, err)

		ctx, stop := context.WithCancel(t.Context())
		require.NoError(t, th.Run(ctx))

		const n = 50

		got := make(chan error, n)

		_, claimed := th.claimWake("I")
		require.True(t, claimed)

		for range n {
			go func() {
				err := th.awaitClaim(ctx, "I", "test")
				if err == nil {
					th.releaseWake("I")
				}

				got <- err
			}()
		}

		// each time all of them wake up, and somebody else has the latch already
		for range 2 * wakeDeliverAttempts {
			synctest.Wait()

			th.wakeMu.Lock()
			close(th.waking["I"])
			th.waking["I"] = make(chan struct{})
			th.wakeMu.Unlock()
		}

		synctest.Wait()
		require.Empty(t, got)
		th.releaseWake("I")

		for range n {
			require.NoError(t, <-got)
		}

		stop()
		synctest.Wait()
	})
}

// A store that can't be read isn't a foreign message.
func TestAnUnreadableRecordIsReported(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-unreadable")
	defer cancel()

	_, held := iterationHolds(t, th, "I", "a")

	logs := &recLogger{}
	th.cfg.logger = logs
	th.cfg.repository = loadBoomRepo{th.cfg.repository}

	require.NoError(t, held[0].ProcessEvent(t.Context(), wakeMessageDef(t, "OTHER")))
	require.Equal(t, 1, logs.countWith("WARN:a message is dropped"))
}

// A holder that keeps its hold across a rebuild has to stand for the same iteration.
func TestAHoldStandsForOneIteration(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-same")
	defer cancel()

	def, held := iterationHolds(t, th, "I", "a")
	first := held[0]

	hold := func(it *exec.WaitIteration) *subHolder {
		require.NoError(t, th.HoldSubscription("I", "t-0", def, nil, exec.WaitNode, it))

		return th.subs[subKey{"I", "t-0", def.ID()}]
	}

	same := *first.iteration
	require.Same(t, first, hold(&same))

	other := same
	other.Value = "b"
	require.NotSame(t, first, hold(&other))

	moved := other
	moved.Ordinals = []int{7}
	second := hold(&moved)
	require.Equal(t, []int{7}, second.iteration.Ordinals)

	require.Nil(t, hold(nil).iteration)
}

// Only the message catch of a node tells its iterations apart, by a key.
func TestAnIterationThatCannotBeCompared(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-refuses")
	defer cancel()

	key, def := iterationKeyOf(t), wakeMessageDef(t, "ORDER")
	it := &exec.WaitIteration{Key: key, Value: "a"}

	for name, c := range map[string]struct {
		def  flow.EventDefinition
		kind exec.WaitKind
		it   *exec.WaitIteration
		text string
	}{
		"no key":     {def, exec.WaitNode, &exec.WaitIteration{Value: "a"}, "without a key"},
		"a boundary": {def, exec.WaitBoundary, it, "only for the message catch"},
		"a signal": {wakeSignalDef(t, "go"), exec.WaitNode, it,
			"only for the message catch"},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t,
				th.HoldSubscription("I", "t-0", c.def, nil, c.kind, c.it), c.text)
			require.Empty(t, th.subs)
		})
	}
}

// The caller may use its iteration again for another hold.
func TestAHoldKeepsItsOwnIteration(t *testing.T) {
	th, cancel := armedWakeEngine(t, "engine-own")
	defer cancel()

	def := wakeMessageDef(t, "ORDER")
	it := &exec.WaitIteration{Key: iterationKeyOf(t), Value: "a", Ordinals: []int{0}}
	require.NoError(t, th.HoldSubscription("I", "t-0", def, nil, exec.WaitNode, it))

	it.Value, it.Ordinals[0] = "b", 7

	held := th.subs[subKey{"I", "t-0", def.ID()}].iteration
	require.Equal(t, "a", held.Value)
	require.Equal(t, []int{0}, held.Ordinals)
}
