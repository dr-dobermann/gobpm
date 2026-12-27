package thresher_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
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
