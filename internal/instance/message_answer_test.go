package instance

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// answered applies an event with a message and returns the answer of the loop.
func answered(ls *loopState, ev trackEvent) error {
	ev.answer = answerFor(ev.message())
	ls.apply(context.Background(), ev)

	select {
	case err := <-ev.answer:
		return err
	default:
		return errors.New("the loop hasn't answered")
	}
}

// FIX-077 T-1, T-2, T-3, T-5: what the loop answers for a message to a boundary event, one
// by one over its life.
func TestTheLoopAnswersForAMessage(t *testing.T) {
	inst, err := New(watchedItems(t, false, make(chan string, 1), itemExpr()),
		scope.EmptyDataPath, enginert.Default(), &recordingProducer{}, nil)
	require.NoError(t, err)
	inst.corr.associate("orderKey", "ORD-1")

	ls := newLoopState(inst)
	w := keyedWatch(t, inst, bareTrack(t, inst, nil))
	ls.watchers[w.host.ID()] = []*boundaryWatch{w}

	bring := func(held bool, payload string) (error, flow.EventDefinition) {
		def := firedConfirm(t, w.def.ID(), payload)
		if held {
			return answered(ls, trackEvent{kind: evBoundary, arm: &heldArm{
				trackID: w.host.ID(), defID: w.def.ID(), eDef: def,
			}}), def
		}

		return answered(ls, trackEvent{kind: evBoundary, track: w.host, eDef: def}), def
	}

	err, _ = bring(false, "z/ORD-1")
	require.NoError(t, err, "no iteration waits for its key: dropped")
	err, _ = bring(false, "b/ORD-2")
	require.NoError(t, err, "another conversation: dropped")

	w.held = true
	err, _ = bring(true, "b/ORD-2")
	require.NoError(t, err)
	require.NotEmpty(t, ls.watchers, "it waits still")

	w.held = false
	err, def := bring(false, "b/ORD-1")
	require.NoError(t, err)
	require.Empty(t, ls.watchers)

	require.NoError(t, answered(ls,
		trackEvent{kind: evBoundary, track: w.host, eDef: def}),
		"the same message by its other subscription is served")

	for _, held := range []bool{false, true} {
		err, _ = bring(held, "b/ORD-1")
		require.ErrorIs(t, err, eventproc.ErrNotTaken, "the boundary has fired")
	}

	late := firedConfirm(t, "nobody", "b/ORD-1")
	for name, ev := range map[string]trackEvent{
		"a wait":               {kind: evDeliver, eDef: late},
		"an Event Sub-Process": {kind: evScopeHandlerFire, eDef: late},
	} {
		require.ErrorIs(t, answered(ls, ev), eventproc.ErrNotTaken, name)
	}
}

// FIX-077 T-4: an instance that ends, or that another engine has, takes no message.
func TestAnEndingInstanceTakesNoMessage(t *testing.T) {
	for name, set := range map[string]func(*loopState){
		"it stops":               func(ls *loopState) { ls.stopping = true },
		"another engine runs it": func(ls *loopState) { ls.detached = true },
	} {
		t.Run(name, func(t *testing.T) {
			inst, err := New(watchedItems(t, false, make(chan string, 1), itemExpr()),
				scope.EmptyDataPath, enginert.Default(), &recordingProducer{}, nil)
			require.NoError(t, err)

			ls := newLoopState(inst)
			w := keyedWatch(t, inst, bareTrack(t, inst, nil))
			ls.watchers[w.host.ID()] = []*boundaryWatch{w}
			set(ls)

			require.ErrorIs(t, answered(ls, trackEvent{
				kind: evBoundary, track: w.host,
				eDef: firedConfirm(t, w.def.ID(), "b/ORD-1"),
			}), eventproc.ErrNotTaken)
		})
	}
}

// FIX-077 T-4: the loop has ended. An event that it hasn't read isn't taken, and an answer
// that it gave with its last step counts.
func TestAnEndedLoopTakesNoMessage(t *testing.T) {
	inst := newBareLoopInstance()
	close(inst.loopDone)

	def := firedConfirm(t, "d", "b/ORD-1")
	require.ErrorIs(t, inst.answerTo(trackEvent{answer: answerFor(def)}),
		eventproc.ErrNotTaken)

	for range 50 { // the select picks any of two
		ev := trackEvent{answer: answerFor(def)}
		ev.taken()
		ev.reply(eventproc.ErrNotTaken)
		require.NoError(t, inst.answerTo(ev))
	}

	require.NoError(t, inst.answerTo(trackEvent{}), "nobody asked")

	full, err := New(watchedItems(t, false, make(chan string, 1), itemExpr()),
		scope.EmptyDataPath, enginert.Default(), &recordingProducer{}, nil)
	require.NoError(t, err)

	ev := trackEvent{kind: evDeliver, answer: answerFor(def)}
	newLoopState(full).dropLate(ev)
	require.ErrorIs(t, full.answerTo(ev), eventproc.ErrNotTaken)
}

// FIX-077 T-14: the index still names a track that has got its event already.
func TestAMessageForATrackThatHasItsEvent(t *testing.T) {
	inst, err := New(watchedItems(t, false, make(chan string, 1), itemExpr()),
		scope.EmptyDataPath, enginert.Default(), &recordingProducer{}, nil)
	require.NoError(t, err)

	ls := newLoopState(inst)
	ls.msgIdx["wait"] = []msgSub{{track: bareTrack(t, inst, nil)}}

	require.ErrorIs(t, answered(ls, trackEvent{
		kind: evDeliver, eDef: firedConfirm(t, "wait", "b/ORD-1")}),
		eventproc.ErrNotTaken)
}
