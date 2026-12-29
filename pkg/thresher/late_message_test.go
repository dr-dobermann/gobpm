package thresher_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/exec"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/gateways"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// quickly is how often a test of a race is repeated.
const quickly = 20

// FIX-077 T-2: two messages come for one wait at once. The second one is for the next
// instance.
func TestTheSecondOfTwoMessagesIsKept(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprint("stored=", stored), func(t *testing.T) {
			var repo repository.Repository
			if stored {
				repo = memrepo.New()
			}

			got, broker := make(chan string, 2), membroker.New()
			p := catching(t, "tw", false, got)
			th := receiveEngine(t, broker, repo, p)

			for range quickly {
				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)
				waitsAt(t, h)
				confirm(t, broker, "first", "")
				confirm(t, broker, "second", "")
				served(t, got, "[tw]=first")
				completes(t, h)

				h, err = th.StartLatest(p.ID())
				require.NoError(t, err)
				served(t, got, "[tw]=second")
				completes(t, h)
			}
		})
	}
}

// FIX-077 T-1: an Event-Based Gateway has got one message when another one comes for its
// other arm.
func TestAMessageForALosingArmIsKept(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	gate, err := gateways.NewEventBasedGateway()
	require.NoError(t, err)

	p := plain(t, "la", gate)

	for _, name := range []string{"confirm", "refuse"} {
		c, err := events.NewIntermediateCatchEvent(name, messageOf(name, name+"_in"))
		require.NoError(t, err)

		end, err := events.NewEndEvent("end-"+name, foundation.WithID("end-"+name))
		require.NoError(t, err)
		addChain(t, p, c, end)
		link(t, gate, c)
	}

	broker := membroker.New()
	th := receiveEngine(t, broker, nil, p)

	for range quickly {
		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)
		waitsAt(t, h)
		confirm(t, broker, "m", "")
		require.NoError(t, broker.Publish(shortCtx(t),
			messaging.Envelope{Name: "refuse", Payload: "n"}))
		completes(t, h)

		var left []any
		for _, name := range []string{"confirm", "refuse"} {
			sub, err := broker.Subscribe(context.Background(), name)
			require.NoError(t, err)

			select {
			case e := <-sub.C():
				left = append(left, e.Payload)
			case <-time.After(50 * time.Millisecond):
			}

			require.NoError(t, sub.Unsubscribe())
		}

		lost := map[string]any{"end-confirm": "n", "end-refuse": "m"}
		require.Equal(t, []any{lost[lastNode(h)]}, left,
			"one was taken, and the other one is kept")
	}
}

// lastNode returns the End Event that the only path of the instance has come to.
func lastNode(h *thresher.InstanceHandle) string {
	last := ""

	for _, p := range h.History() {
		for _, s := range p.Steps {
			if strings.HasPrefix(s.NodeID, "end-") {
				last = s.NodeID
			}
		}
	}

	return last
}

// FIX-077 T-6: the passes of a sequential activity wait one after another, and all their
// messages come at once.
func TestEveryPassGetsAMessage(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(activities.WithSequential(),
		activities.WithCardinality(intExpr(t, 3)),
		activities.WithOutputCollection("results", "confirm_in"))
	require.NoError(t, err)

	recv, err := activities.NewReceiveTask("await",
		bpmncommon.MustMessage("confirm", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("confirm_in"))),
		activities.WithoutParams(), activities.WithLoop(mi))
	require.NoError(t, err)

	got, broker := make(chan string, 1), membroker.New()
	p := plain(t, "ep", recv, reportResults(t, "ep", got))
	h, err := receiveEngine(t, broker, nil, p).StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)

	for _, m := range []string{"1", "2", "3"} {
		confirm(t, broker, m, "")
	}

	select {
	case res := <-got:
		require.Equal(t, "[1 2 3]", res)
	case <-time.After(5 * time.Second):
		t.Fatal("a pass has got no message")
	}

	completes(t, h)
}

// FIX-077 T-8: the engine holds a wait that the instance in memory doesn't have any more.
func TestAStaleHoldGivesItsMessageBack(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	entered, leave := make(chan struct{}), make(chan struct{})
	op, err := gooper.New("busy", func(context.Context, service.DataReader,
		*data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		close(entered)
		<-leave

		return nil, nil
	})
	require.NoError(t, err)

	busy, err := activities.NewServiceTask("busy", op, activities.WithoutParams())
	require.NoError(t, err)

	broker := membroker.New()
	p := plain(t, "st", busy)
	th := receiveEngine(t, broker, memrepo.New(), p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	<-entered

	for _, kind := range []exec.WaitKind{exec.WaitNode, exec.WaitBoundary} {
		require.NoError(t, th.HoldSubscription(h.ID(), "gone", msgDef(t, "cl-msg"),
			nil, kind, nil))
		require.NoError(t, broker.Publish(shortCtx(t),
			messaging.Envelope{Name: "cl-msg", Payload: "x"}))

		sub := subscriber(t, broker)
		getsOne(t, sub)
		require.NoError(t, sub.Unsubscribe())
		require.Zero(t, thresher.HeldSubscriptions(th))
	}

	close(leave)
	completes(t, h)
}

// FIX-077 T-9: the store doesn't answer when the message comes. The message wakes the
// instance after the pause.
func TestAMessageWakesAfterAFailedWake(t *testing.T) {
	c := claimCases()["message"]
	b := c.bed(t)

	b.repo.broken.Store(true)
	require.NoError(t, b.raised(t, c))
	b.repo.broken.Store(false)

	b.pauseIsOver(t)
	b.done(t, "message")
}

// pauseIsOver lets the pause before the next wake pass, once a failed wake has begun it.
func (b *claimBed) pauseIsOver(t *testing.T) {
	t.Helper()

	before := b.repo.reads.Load()

	require.Eventually(t, func() bool {
		b.clk.Advance(time.Hour)

		return b.repo.reads.Load() > before
	}, 5*time.Second, 10*time.Millisecond)
}

// FIX-077 T-10: the engine stops, or the wait is given up, before the next attempt.
func TestAMessageOfAFailedWakeIsReturned(t *testing.T) {
	for _, why := range []string{"the engine stops", "the hold is released", "claimed"} {
		t.Run(why, func(t *testing.T) {
			c := claimCases()["message"]
			b := c.bed(t)

			b.repo.broken.Store(true)
			require.NoError(t, b.raised(t, c))

			switch why {
			case "the engine stops":
				require.NoError(t, b.th.Shutdown(shortCtx(t)))

			case "the hold is released":
				for _, p := range b.h.History() {
					b.th.ReleaseWaits(b.h.ID(), p.TrackID)
				}

				require.Zero(t, thresher.HeldSubscriptions(b.th))

				reads := b.repo.reads.Load()

				defer func() { require.Equal(t, reads, b.repo.reads.Load()) }()

				go func() {
					for range 50 {
						b.clk.Advance(time.Second)
						time.Sleep(time.Millisecond)
					}
				}()

			default:
				b.repo.broken.Store(false)
				b.change(t, func(r *repository.InstanceRecord) {
					r.Lease.Owner = "engine-9"
					r.Lease.Expiry = dehydrationEpoch.Add(100000 * time.Hour)
				})
				b.pauseIsOver(t)
			}

			b.keptByBroker(t)
		})
	}
}
