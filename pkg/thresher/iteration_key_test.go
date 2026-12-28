package thresher_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// confirm sends a message to the iteration key.
func confirm(t *testing.T, broker messaging.MessageBroker, payload, key string) {
	t.Helper()

	require.NoError(t, broker.Publish(shortCtx(t), messaging.Envelope{
		Name: "confirm", Payload: payload, CorrelationKey: key}))
}

// served waits until an iteration reports what it has got.
func served(t *testing.T, got <-chan string, want string) {
	t.Helper()

	select {
	case pair := <-got:
		require.Equal(t, want, pair)
	case <-time.After(5 * time.Second):
		t.Fatalf("no iteration has got %q", want)
	}
}

// documentOf reads the record of an instance.
func documentOf(
	t *testing.T, repo repository.Repository, id string,
) (repository.InstanceRecord, *checkpoint.Document) {
	t.Helper()

	rec, ok, err := repo.Load(context.Background(), id)
	require.NoError(t, err)
	require.True(t, ok)

	doc, err := checkpoint.Unmarshal(rec.Payload)
	require.NoError(t, err)

	return rec, doc
}

// FIX-049 T-11: the message that wakes an instance is for one of its iterations, and
// its key isn't a key of the conversation.
func TestEachMessageReachesTheIterationAfterARelease(t *testing.T) {
	broker, repo := membroker.New(), memrepo.New()
	got := make(chan string, 3)
	p := iterCorrOver(t, "one-by-one", got, true, []string{"a", "b", "c"},
		activities.WithSequential())

	th, _, cancel := msgEngine(t, "engine", repo, broker, p)
	defer cancel()

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	for _, key := range []string{"a", "b", "c"} {
		settledOut(t, h)

		_, doc := documentOf(t, repo, h.ID())
		require.Empty(t, doc.ConvKeys)

		confirm(t, broker, key, key)
		served(t, got, key+"="+key)
	}

	completes(t, h)
}

// FIX-049 T-13: an older engine has recorded the value of an iteration as a key of the
// conversation. The other keys still decide.
func TestARecordedIterationKeyRefusesNothing(t *testing.T) {
	const key = "recorded-key"

	repo := memrepo.New()
	broker := membroker.New()
	got := make(chan string, 2)
	p := iterCorrOver(t, key, got, true, []string{"a", "b"},
		activities.WithSequential())

	cord, wire := &storeLink{Repository: repo}, &cuttableBroker{MessageBroker: broker}
	th, _, stop := iterCorrEngine(t, "engine-1", cord, wire, 80*time.Millisecond, p)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	settledOut(t, h)
	confirm(t, broker, "a/ORD-1", "a")
	served(t, got, "a=a/ORD-1")
	settledOut(t, h)
	wire.cut()
	crash(cord, stop)

	rec, doc := documentOf(t, repo, h.ID())
	require.Equal(t, map[string]string{"orderKey": "ORD-1"}, doc.ConvKeys)

	doc.ConvKeys["iterKey"] = "a"
	rec.Payload, err = doc.Marshal()
	require.NoError(t, err)
	require.NoError(t, repo.Save(shortCtx(t), rec))

	th2, _, stop2 := iterCorrEngine(t, "engine-2", repo, broker, time.Minute,
		iterCorrOver(t, key, got, true, []string{"a", "b"},
			activities.WithSequential()))
	defer stop2()

	require.Eventually(t, func() bool {
		return thresher.HeldSubscriptions(th2) == 1
	}, 5*time.Second, time.Millisecond)

	confirm(t, broker, "b/ORD-9", "b")
	require.Never(t, func() bool { return len(got) > 0 },
		200*time.Millisecond, 5*time.Millisecond)

	confirm(t, broker, "b/ORD-1", "b")
	served(t, got, "b=b/ORD-1")
	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), h.ID())

		return err == nil && ok && rec.Status == repository.StatusCompleted
	}, 5*time.Second, time.Millisecond)
}

// crossedRows builds a parallel activity in a parallel one, two by two. The iterations
// 0/1 and 1/0 wait for the same value, and the other two for their own names.
func crossedRows(t *testing.T, key string, got chan<- string) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	body := iterCorrBody(t, key, got, true,
		func(read dataByName) (string, error) {
			row, err := read("row")
			if err != nil {
				return "", err
			}

			item, err := read("item")

			return row + item, err
		},
		func(name string) string {
			if name[0] != name[1] {
				return "k"
			}

			return name
		})

	return iterCorrAround(t, key, []string{"0", "1"}, subProcess(t, key+"-rows",
		times(t, activities.WithInputCollection("items", "row")), body))
}

// waitingInstance runs an instance until n iterations wait, on an engine that is as
// how says. It returns a function that waits until the instance has completed.
func waitingInstance(
	t *testing.T, how string, broker messaging.MessageBroker, n int,
	build func() *process.Process,
) func() {
	t.Helper()

	if how == "without a repository" {
		th, err := thresher.New("engine", thresher.WithoutBanner(),
			thresher.WithoutStartupConfig(), thresher.WithMessageBroker(broker))
		require.NoError(t, err)

		ctx, stop := context.WithCancel(context.Background())
		t.Cleanup(stop)

		p := build()
		_, err = th.RegisterProcess(p)
		require.NoError(t, err)
		require.NoError(t, th.Run(ctx))

		facts := &collector{}
		defer th.Observe(facts).Cancel()

		h, err := th.StartLatest(p.ID())
		require.NoError(t, err)

		// a wait is registered after the loop has heard of it, and a token reads as
		// waiting before that
		require.Eventually(t, func() bool {
			return registrations(facts) >= n
		}, 5*time.Second, time.Millisecond)

		return func() { completes(t, h) }
	}

	repo := memrepo.New()
	cord, wire := &storeLink{Repository: repo}, &cuttableBroker{MessageBroker: broker}
	p := build()
	th, _, stop := iterCorrEngine(t, "engine-1", cord, wire, 80*time.Millisecond, p)
	t.Cleanup(stop)

	h, err := th.StartLatest(p.ID())
	require.NoError(t, err)

	held := func(th *thresher.Thresher) {
		require.Eventually(t, func() bool {
			return thresher.HeldSubscriptions(th) == n
		}, 5*time.Second, time.Millisecond)
	}
	held(th)
	settledOut(t, h)

	if how == "after a restart" {
		require.Eventually(t, func() bool {
			_, doc := documentOf(t, repo, h.ID())

			return liveIterations(doc) >= n
		}, 5*time.Second, time.Millisecond)
		wire.cut()
		crash(cord, stop)
		time.Sleep(120 * time.Millisecond) // longer than the lease

		th, _, stop = iterCorrEngine(t, "engine-2", repo, broker, time.Minute, build())
		t.Cleanup(stop)
		held(th)
	}

	return func() {
		require.Eventually(t, func() bool {
			rec, ok, err := repo.Load(context.Background(), h.ID())

			return err == nil && ok && rec.Status == repository.StatusCompleted
		}, 5*time.Second, time.Millisecond)
	}
}

// registrations counts the waits that have reached the hub.
func registrations(facts *collector) int {
	facts.mu.Lock()
	defer facts.mu.Unlock()

	n := 0

	for _, f := range facts.events {
		if f.Kind == observability.KindEventFlow && f.Phase == observability.PhaseRegistered {
			n++
		}
	}

	return n
}

// FIX-049 T-17: messages that the broker keeps from before the iterations have waited
// reach each of them. The broker hands one over as soon as it is told the key.
func TestMessagesFromBeforeTheWaitAreNotLost(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprint("stored ", stored), func(t *testing.T) {
			for range 60 {
				broker, got := membroker.New(), make(chan string, 4)
				p := iterCorrOver(t, "early", got, true, []string{"a", "b", "c"})

				opts := []thresher.Option{
					thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
					thresher.WithMessageBroker(broker),
				}
				if stored {
					opts = append(opts, thresher.WithRepository(memrepo.New()))
				}

				th, err := thresher.New("engine", opts...)
				require.NoError(t, err)

				ctx, stop := context.WithCancel(context.Background())

				_, err = th.RegisterProcess(p)
				require.NoError(t, err)
				require.NoError(t, th.Run(ctx))

				for _, v := range []string{"c", "b", "a"} {
					confirm(t, broker, v, v)
				}

				h, err := th.StartLatest(p.ID())
				require.NoError(t, err)
				completes(t, h)
				require.ElementsMatch(t, []string{"a=a", "b=b", "c=c"}, drained(got))
				stop()
			}
		})
	}
}

// engineWays are the ways an instance waits.
var engineWays = []string{"without a repository", "with a repository", "after a restart"}

// FIX-049 T-12, T-14: a message is for one iteration, and it gets the message once. One
// that no key can be derived from is for none of them.
func TestAMessageIsForOneIteration(t *testing.T) {
	orders := map[string][][]string{
		"b before a":       {{"b"}, {"a"}},
		"both at once":     {{"a", "b"}},
		"b twice":          {{"b"}, {"b", "a"}},
		"without a key":    {{"?@a"}, {"b"}, {"a"}},
		"of another value": {{"c@a"}, {"b"}, {"a"}},
	}

	for _, how := range engineWays {
		for order, rounds := range orders {
			t.Run(order+", "+how, func(t *testing.T) {
				broker := membroker.New()
				got := make(chan string, 8)
				done := waitingInstance(t, how, broker, 2, func() *process.Process {
					return iterCorrOver(t, "for-one", got, true, []string{"a", "b"})
				})

				for _, round := range rounds {
					atOnce(t, len(round), func(i int) error {
						// the broker brings "c@a" to those who wait for a
						payload, key, found := strings.Cut(round[i], "@")
						if !found {
							key = payload
						}

						return broker.Publish(shortCtx(t), messaging.Envelope{
							Name: "confirm", Payload: payload, CorrelationKey: key})
					})
				}

				done()
				require.ElementsMatch(t, []string{"a=a", "b=b"}, drained(got))
			})
		}
	}
}

// drained reads what the iterations have reported.
func drained(got <-chan string) []string {
	var all []string

	for {
		select {
		case s := <-got:
			all = append(all, s)
		default:
			return all
		}
	}
}

// numbered is a message for the key k that can be told from the others. It has no key
// of a conversation.
func numbered(i int) string { return fmt.Sprint("k/?/", i) }

// FIX-049 T-16: of the iterations with the same value the one with the lowest ordinals
// gets the message, the outer ordinal first.
func TestEqualValuesAreServedInOrder(t *testing.T) {
	cases := map[string]struct {
		build func(t *testing.T, got chan<- string) *process.Process
		first []string
		rest  []string
		waits int
	}{
		"in a row": {
			build: func(t *testing.T, got chan<- string) *process.Process {
				return iterCorrOver(t, "equal", got, true,
					[]string{"k#0", "k#1", "k#2"})
			},
			waits: 3, first: []string{"k#0", "k#1", "k#2"},
		},
		"nested": {
			build: func(t *testing.T, got chan<- string) *process.Process {
				return crossedRows(t, "crossed", got)
			},
			waits: 4, first: []string{"01", "10"}, rest: []string{"00", "11"},
		},
	}

	for name, tc := range cases {
		for _, how := range engineWays {
			build := func(got chan<- string) func() *process.Process {
				return func() *process.Process { return tc.build(t, got) }
			}

			t.Run(name+", one by one, "+how, func(t *testing.T) {
				broker := membroker.New()
				got := make(chan string, 8)
				done := waitingInstance(t, how, broker, tc.waits, build(got))

				for i, name := range tc.first {
					confirm(t, broker, numbered(i), "k")
					served(t, got, name+"="+numbered(i))
				}

				for _, value := range tc.rest {
					confirm(t, broker, value, value)
					served(t, got, value+"="+value)
				}

				done()
				require.Empty(t, drained(got))
			})

			t.Run(name+", at once, "+how, func(t *testing.T) {
				broker := membroker.New()
				got := make(chan string, 8)
				done := waitingInstance(t, how, broker, tc.waits, build(got))

				n := len(tc.first)
				atOnce(t, n+len(tc.rest), func(i int) error {
					payload, key := numbered(i), "k"
					if i >= n {
						key = tc.rest[i-n]
						payload = key
					}

					return broker.Publish(shortCtx(t), messaging.Envelope{
						Name: "confirm", Payload: payload, CorrelationKey: key})
				})

				done()

				// each iteration once, each message once, and to the one it is for
				var names, payloads, want []string

				for _, pair := range drained(got) {
					name, payload, _ := strings.Cut(pair, "=")
					if slices.Contains(tc.rest, name) {
						require.Equal(t, name, payload)
					}

					names, payloads = append(names, name), append(payloads, payload)
				}

				for i := range n {
					want = append(want, numbered(i))
				}

				require.ElementsMatch(t, slices.Concat(tc.first, tc.rest), names)
				require.ElementsMatch(t, append(want, tc.rest...), payloads)
			})
		}
	}
}
