package thresher_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// itemKey is the key of an iteration: what its item has before "#".
func itemKey() data.FormalExpression {
	return goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			d, err := ds.Find(ctx, "item")
			if err != nil {
				return nil, err
			}

			key, _, _ := strings.Cut(fmt.Sprint(d.Value().Get(ctx)), "#")
			if key == "" {
				return nil, errors.New("the item has no key")
			}

			return values.NewVariable(key), nil
		})
}

// receiveTask is a Receive Task that is run for each item, by its key.
func receiveTask(
	t *testing.T, key string, opts ...activities.MultiInstanceOption,
) *activities.ReceiveTask {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	mi, err := activities.NewMultiInstance(append(opts,
		activities.WithInputCollection("items", "item"),
		activities.WithOutputCollection("results", "confirm_in"))...)
	require.NoError(t, err)

	recv, err := activities.NewReceiveTask("await",
		bpmncommon.MustMessage("confirm", data.MustItemDefinition(
			values.NewVariable(""), foundation.WithID("confirm_in"))),
		activities.WithoutParams(), activities.WithLoop(mi),
		activities.WithIterationCorrelation("iterKey", itemKey()),
		foundation.WithID(key+"-await"))
	require.NoError(t, err)

	return recv
}

// reportResults sends the assembled collection as text.
func reportResults(t *testing.T, key string, got chan<- string) *activities.ServiceTask {
	t.Helper()

	return reportOf(t, key, "results", got)
}

// reportOf sends the datum of the name as text.
func reportOf(
	t *testing.T, key, name string, got chan<- string,
) *activities.ServiceTask {
	t.Helper()

	op, err := gooper.New(key+"-report", func(ctx context.Context,
		r service.DataReader, _ *data.ItemDefinition,
	) (*data.ItemDefinition, error) {
		d, err := r.GetData(name)
		if err != nil {
			return nil, err
		}

		if col, ok := d.Value().(data.Collection); ok {
			got <- fmt.Sprint(col.GetAll(ctx))
		} else {
			got <- fmt.Sprint(d.Value().Get(ctx))
		}

		return nil, nil
	})
	require.NoError(t, err)

	report, err := activities.NewServiceTask("report", op, activities.WithoutParams(),
		foundation.WithID(key+"-report"))
	require.NoError(t, err)

	return report
}

func receiveEach(
	t *testing.T, key string, got chan<- string, items []string,
	opts ...activities.MultiInstanceOption,
) *process.Process {
	t.Helper()

	return iterCorrAround(t, key, items,
		receiveTask(t, key, opts...), reportResults(t, key, got))
}

// receiveEngine runs an engine, with a repository if there is one.
func receiveEngine(
	t *testing.T, broker messaging.MessageBroker, repo repository.Repository,
	ps ...*process.Process,
) *thresher.Thresher {
	t.Helper()

	opts := []thresher.Option{
		thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
		thresher.WithMessageBroker(broker),
	}
	if repo != nil {
		opts = append(opts, thresher.WithRepository(repo))
	}

	th, err := thresher.New("engine", opts...)
	require.NoError(t, err)

	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)

	for _, p := range ps {
		_, err = th.RegisterProcess(p)
		require.NoError(t, err)
	}

	require.NoError(t, th.Run(ctx))

	return th
}

// waitsAt says that the instance waits at the activity.
func waitsAt(t *testing.T, h *thresher.InstanceHandle) {
	t.Helper()

	require.Eventually(t, func() bool {
		for _, tk := range h.Tokens() {
			if tk.State == thresher.TokenWaitForEvent {
				return true
			}
		}

		return h.State() == thresher.StateDehydrated
	}, 5*time.Second, 5*time.Millisecond)

	// a token shows its wait before the subscription is made
	time.Sleep(50 * time.Millisecond)
}

// savedPosition waits until the record says that n iterations are complete.
func savedPosition(t *testing.T, repo repository.Repository, id string, n int) {
	t.Helper()

	assert.Eventually(t, func() bool {
		_, doc := documentOf(t, repo, id)
		for _, tr := range doc.Tracks {
			if tr.Iteration != nil && tr.Iteration.Completed == n {
				return true
			}
		}

		return false
	}, 5*time.Second, 5*time.Millisecond)
}

// FIX-063 T-1: each message ends the wait of the iteration that has its key.
func TestAReceiveTaskWaitsForEachItem(t *testing.T) {
	for name, opts := range map[string][]activities.MultiInstanceOption{
		"parallel": nil, "sequential": {activities.WithSequential()},
	} {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " stored=", stored), func(t *testing.T) {
				var repo repository.Repository
				if stored {
					repo = memrepo.New()
				}

				got, broker := make(chan string, 1), membroker.New()
				p := receiveEach(t, "re", got, []string{"a", "b", "c"}, opts...)
				h, err := receiveEngine(t, broker, repo, p).StartLatest(p.ID())
				require.NoError(t, err)
				waitsAt(t, h)

				confirm(t, broker, "other", "other")
				require.Never(t, func() bool { return len(got) > 0 },
					60*time.Millisecond, 10*time.Millisecond)

				for _, k := range []string{"c", "a", "b"} {
					confirm(t, broker, k, k)
				}

				served(t, got, "[a b c]")
				completes(t, h)
			})
		}
	}
}

// FIX-063 T-2: of two iterations with one key, the first one gets the first message.
func TestIterationsWithOneKeyAreServedInTheirOrder(t *testing.T) {
	got, broker := make(chan string, 1), membroker.New()
	p := receiveEach(t, "rq", got, []string{"a#0", "b", "a#1"})
	h, err := receiveEngine(t, broker, nil, p).StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)

	for _, m := range []string{"a/o/first", "a/o/second", "b/o/only"} {
		confirm(t, broker, m, m[:1])
	}

	served(t, got, "[a/o/first b/o/only a/o/second]")
	completes(t, h)
}

// FIX-063 T-7: the first message begins the conversation of the instance, and one of
// another conversation is dropped, though an iteration waits for its key.
func TestAnIterationTakesNoMessageOfAnotherConversation(t *testing.T) {
	got, broker := make(chan string, 1), membroker.New()
	p := receiveEach(t, "rv", got, []string{"a", "b"})
	h, err := receiveEngine(t, broker, nil, p).StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)

	for _, m := range []string{"a/o/1", "b/other/2", "b/o/3"} {
		confirm(t, broker, m, m[:1])
	}

	served(t, got, "[a/o/1 b/o/3]")
	completes(t, h)
}

// FIX-063 T-3: an iteration without a key stops the activity with an incident, and no
// subscription is left.
func TestAnIterationWithoutAKeyIsAnIncident(t *testing.T) {
	got, broker := make(chan string, 1), membroker.New()
	p := receiveEach(t, "rk", got, []string{"a", ""})
	next := receiveEach(t, "rk-next", got, []string{"a"})
	th := receiveEngine(t, broker, nil, p, next)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(h.Incidents()) == 1 },
		5*time.Second, 5*time.Millisecond)

	h, err = th.StartLatest(next.ID())
	require.NoError(t, err)
	waitsAt(t, h)
	confirm(t, broker, "a", "a")
	served(t, got, "[a]")
	completes(t, h)
}

// FIX-063 T-4: after a restart the served iterations stay served, and the others wait.
func TestAReceiveTaskOfEachItemSurvivesARestart(t *testing.T) {
	for name, opts := range map[string][]activities.MultiInstanceOption{
		"parallel": nil, "sequential": {activities.WithSequential()},
	} {
		t.Run(name, func(t *testing.T) {
			got, broker, repo := make(chan string, 1), membroker.New(), memrepo.New()
			build := func() *process.Process {
				return receiveEach(t, "rr", got, []string{"a", "b", "c"}, opts...)
			}

			p := build()
			cord, wire := &storeLink{Repository: repo}, &cuttableBroker{MessageBroker: broker}
			th, _, stop := iterCorrEngine(t, "engine-1", cord, wire, 80*time.Millisecond, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			waitsAt(t, h)
			confirm(t, broker, "a", "a")
			savedPosition(t, repo, h.ID(), 1)

			wire.cut()
			crash(cord, stop)
			time.Sleep(120 * time.Millisecond) // the lease is over

			wire2 := &cuttableBroker{MessageBroker: broker}
			th2, _, stop2 := iterCorrEngine(t, "engine-2", repo, wire2, time.Minute, build())
			defer stop2()

			require.Eventually(t, func() bool {
				wire2.mu.Lock()
				defer wire2.mu.Unlock()

				return len(wire2.subs) > 0
			}, 5*time.Second, 5*time.Millisecond)

			h2, ok := th2.Instance(h.ID())
			require.True(t, ok)

			for _, k := range []string{"b", "c"} {
				confirm(t, broker, k, k)
			}

			served(t, got, "[a b c]")
			completes(t, h2)
		})
	}
}

// FIX-063 T-5: two iterations of an outer Sub-Process run the same Receive Task, and both
// wait by the same keys. One message ends one wait.
func TestOneMessageServesOneOfTwoEqualActivities(t *testing.T) {
	got, broker := make(chan string, 2), membroker.New()

	outer, err := activities.NewMultiInstance(activities.WithCardinality(intExpr(t, 2)))
	require.NoError(t, err)

	body, err := activities.NewSubProcess("body", activities.WithLoop(outer),
		foundation.WithID("ro-body"))
	require.NoError(t, err)

	start, err := events.NewStartEvent("b-start")
	require.NoError(t, err)

	end, err := events.NewEndEvent("b-end")
	require.NoError(t, err)

	chain := []flow.Element{start, receiveTask(t, "ro"), reportResults(t, "ro", got), end}
	for i, e := range chain {
		require.NoError(t, body.Add(e))

		if i > 0 {
			link(t, chain[i-1].(flow.SequenceSource), e.(flow.SequenceTarget))
		}
	}

	p := iterCorrAround(t, "ro", []string{"a", "b"}, body)
	h, err := receiveEngine(t, broker, nil, p).StartLatest(p.ID())
	require.NoError(t, err)
	waitsAt(t, h)

	for _, m := range []string{"a/o/1", "b/o/1"} {
		confirm(t, broker, m, m[:1])
	}

	require.Never(t, func() bool { return h.State() != thresher.StateActive },
		100*time.Millisecond, 10*time.Millisecond)

	for _, m := range []string{"a/o/2", "b/o/2"} {
		confirm(t, broker, m, m[:1])
	}

	completes(t, h)

	all := <-got + <-got
	for _, m := range []string{"a/o/1", "a/o/2", "b/o/1", "b/o/2"} {
		require.Equal(t, 1, strings.Count(all, m), all)
	}
}

// FIX-063 T-6: when the activity ends, its subscription ends too, and the next message
// goes to another instance.
func TestAnActivityThatIsOverTakesNoMessage(t *testing.T) {
	for name, opts := range map[string][]activities.MultiInstanceOption{
		"parallel": nil, "sequential": {activities.WithSequential()},
	} {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " stored=", stored), func(t *testing.T) {
				var repo repository.Repository
				if stored {
					repo = memrepo.New()
				}

				got, broker := make(chan string, 1), membroker.New()
				recv := receiveTask(t, "rb", opts...)
				p := iterCorrAround(t, "rb", []string{"a", "b"},
					recv, reportResults(t, "rb", got))

				bnd, err := events.NewBoundaryEvent("stop", recv, sigDef(t, "stop"), true,
					foundation.WithID("rb-stop"))
				require.NoError(t, err)

				over, err := events.NewEndEvent("over", foundation.WithID("rb-over"))
				require.NoError(t, err)
				require.NoError(t, p.Add(bnd))
				require.NoError(t, p.Add(over))
				link(t, bnd, over)

				th := receiveEngine(t, broker, repo, p)
				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)
				waitsAt(t, h)
				require.NoError(t, th.PropagateEvent(context.Background(), sigDef(t, "stop")))
				completes(t, h)
				require.Zero(t, thresher.HeldSubscriptions(th))

				h, err = th.StartLatest(p.ID())
				require.NoError(t, err)
				waitsAt(t, h)
				confirm(t, broker, "a", "a")
				confirm(t, broker, "b", "b")
				served(t, got, "[a b]")
				completes(t, h)
				require.Zero(t, thresher.HeldSubscriptions(th))
			})
		}
	}
}
