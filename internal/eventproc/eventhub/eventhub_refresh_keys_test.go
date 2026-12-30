package eventhub_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

const orderPlaced = "order placed"

var errBroker = errors.New("the broker refuses")

// changedBroker is a real broker that remembers the keys of each subscription and can refuse
// the next one.
type changedBroker struct {
	messaging.MessageBroker

	refuse  error  // of every subscription after the first
	keep    error  // of every end of a subscription
	refuses string // the key that the broker doesn't take
	between func() // runs after the end of a subscription
	adding  func() // runs while the broker takes a key
	ending  func() // runs before the end of a subscription

	subscribing func()       // runs while the broker makes a subscription
	added       atomic.Int32 // keys added later
	subs        [][]string
	mu          sync.Mutex
	closedAt    int // the number of ended subscriptions
}

func newChangedBroker() *changedBroker {
	return &changedBroker{MessageBroker: membroker.New()}
}

func (b *changedBroker) Subscribe(
	ctx context.Context, name string, keys ...string,
) (messaging.Subscription, error) {
	b.mu.Lock()
	b.subs = append(b.subs, append([]string{}, keys...))
	n := len(b.subs)
	b.mu.Unlock()

	if b.subscribing != nil {
		b.subscribing()
	}

	if n > 1 && b.refuse != nil {
		return nil, b.refuse
	}

	s, err := b.MessageBroker.Subscribe(ctx, name, keys...)
	if err != nil {
		return nil, err
	}

	return &changedSub{Subscription: s, b: b}, nil
}

func (b *changedBroker) subscribed() [][]string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([][]string{}, b.subs...)
}

func (b *changedBroker) publish(t *testing.T, key string) {
	t.Helper()
	require.NoError(t, b.Publish(t.Context(), messaging.Envelope{
		Name: orderPlaced, Payload: "for " + key, CorrelationKey: key}))
}

type changedSub struct {
	messaging.Subscription

	b *changedBroker
}

func (s *changedSub) AddKey(key string) error {
	s.b.added.Add(1)

	if s.b.adding != nil {
		s.b.adding()
	}

	if s.b.refuses == key {
		return errBroker
	}

	return s.Subscription.AddKey(key)
}

func (s *changedSub) Unsubscribe() error {
	if s.b.ending != nil {
		s.b.ending()
	}

	if s.b.keep != nil {
		return s.b.keep
	}

	err := s.Subscription.Unsubscribe()

	s.b.mu.Lock()
	s.b.closedAt++
	first := s.b.closedAt == 1
	s.b.mu.Unlock()

	if first && s.b.between != nil {
		s.b.between()
	}

	return err
}

// waitingFor is a processor that waits by its keys and hears that its wait is lost.
type waitingFor struct {
	id   string
	keys []string
	got  chan any
	lost chan error
	mu   sync.Mutex
}

func newWaitingFor(id string, keys ...string) *waitingFor {
	return &waitingFor{
		id: id, keys: keys, got: make(chan any, 64), lost: make(chan error, 8)}
}

func (w *waitingFor) ID() string { return w.id }

func (w *waitingFor) CorrelationKeys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()

	return append([]string{}, w.keys...)
}

func (w *waitingFor) names(keys ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.keys = keys
}

func (w *waitingFor) ProcessEvent(
	ctx context.Context, eDef flow.EventDefinition,
) error {
	w.got <- eDef.GetItemsList()[0].Structure().Get(ctx)

	return nil
}

func (w *waitingFor) WaitLost(_ flow.EventDefinition, cause error) { w.lost <- cause }

var _ eventproc.WaitLoser = (*waitingFor)(nil)

func (w *waitingFor) gets(t *testing.T, want any) {
	t.Helper()

	select {
	case v := <-w.got:
		require.Equal(t, want, v)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s hasn't got %v", w.id, want)
	}
}

func (w *waitingFor) loses(t *testing.T, cause error) {
	t.Helper()

	select {
	case err := <-w.lost:
		require.ErrorIs(t, err, cause)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s doesn't know that its wait is lost", w.id)
	}
}

// twoWaiting registers two processors for one message.
func twoWaiting(
	t *testing.T, b *changedBroker, first, second *waitingFor,
) (*eventhub.EventHub, flow.EventDefinition) {
	t.Helper()

	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)
	require.NoError(t, hub.RegisterEvent(first, eDef))
	require.NoError(t, hub.RegisterEvent(second, eDef))

	return hub, eDef
}

// FIX-063 T-11: the key of a wait that has ended leaves the broker, and its next message
// goes to somebody else. The wait that stays goes on.
func TestTheKeyOfAnEndedWaitLeavesTheBroker(t *testing.T) {
	b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")
	hub, eDef := twoWaiting(t, b, a, stays)

	// what comes between the two subscriptions waits in the broker
	b.between = func() {
		b.publish(t, "a")
		b.publish(t, "b")
	}

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))
	stays.gets(t, "for b")
	require.Equal(t, [][]string{{"a"}, {"b"}}, b.subscribed())

	other, err := b.MessageBroker.Subscribe(t.Context(), orderPlaced, "a")
	require.NoError(t, err)

	select {
	case env := <-other.C():
		require.Equal(t, "for a", env.Payload)
	case <-time.After(5 * time.Second):
		t.Fatal("the message for the ended wait has got nowhere")
	}

	b.publish(t, "b")
	stays.gets(t, "for b")
	require.Empty(t, a.got)
}

// FIX-063 T-11: a subscriber that stays can name one key less, too.
func TestASubscriberNamesOneKeyLess(t *testing.T) {
	b, both := newChangedBroker(), newWaitingFor("both", "a", "b")
	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)
	require.NoError(t, hub.RegisterEvent(both, eDef))

	require.NoError(t, hub.RefreshEventKeys(eDef.ID()))
	require.Len(t, b.subscribed(), 1, "both keys are alive")

	both.names("b")
	require.NoError(t, hub.RefreshEventKeys(eDef.ID()))
	require.Equal(t, [][]string{{"a", "b"}, {"b"}}, b.subscribed())

	b.publish(t, "b")
	both.gets(t, "for b")

	// a key that was late: nobody names it any more
	require.NoError(t, hub.AddEventKey(eDef.ID(), "a"))
	require.Zero(t, b.added.Load())

	both.names("b", "a")
	require.NoError(t, hub.AddEventKey(eDef.ID(), "a"))
	require.EqualValues(t, 1, b.added.Load())

	require.Error(t, hub.RefreshEventKeys(" "))
	require.NoError(t, hub.RefreshEventKeys("unknown"))
}

// As long as one of the processors takes whatever comes, no key is dead.
func TestNoKeyIsDeadBesideAKeylessWait(t *testing.T) {
	b, a, any := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("any")
	hub, eDef := twoWaiting(t, b, a, any)
	require.NoError(t, hub.RegisterEvent(newWaitingFor("b", "b"), eDef))

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))
	require.Len(t, b.subscribed(), 1)

	b.publish(t, "a")
	any.gets(t, "for a")
}

// FIX-063 T-14: if the broker refuses the subscription without the key, each wait that is
// left hears it once, and the next registration subscribes anew.
func TestARefusedChangeLosesTheWaits(t *testing.T) {
	b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")
	hub, eDef := twoWaiting(t, b, a, stays)
	b.refuse = errBroker

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))
	stays.loses(t, errBroker)

	b.refuse = nil

	require.NoError(t, hub.RegisterEvent(stays, eDef))
	b.publish(t, "b")
	stays.gets(t, "for b")
	require.Empty(t, stays.lost)
	require.Empty(t, a.lost, "its wait had ended before")
}

// FIX-063 T-14: the same if the change is done by the one who brings a new key.
func TestAKeyThatComesWithARefusedChange(t *testing.T) {
	b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")
	hub, eDef := twoWaiting(t, b, a, stays)
	b.refuse = errBroker
	b.adding = func() { require.NoError(t, hub.UnregisterEvent(a, eDef.ID())) }

	stays.names("b", "c")
	require.ErrorIs(t, hub.AddEventKey(eDef.ID(), "c"), errBroker)
	stays.loses(t, errBroker)
	require.Empty(t, a.lost)
	require.Error(t, hub.UnregisterEvent(stays, eDef.ID()), "it isn't registered any more")
}

// A subscription that the broker doesn't end stays in use, with the dead key.
func TestASubscriptionThatDoesNotEndStays(t *testing.T) {
	for name, change := range map[string]func(
		hub *eventhub.EventHub, eDef flow.EventDefinition, stays *waitingFor,
	) error{
		"a wait ends": func(hub *eventhub.EventHub, eDef flow.EventDefinition, _ *waitingFor) error {
			return hub.RefreshEventKeys(eDef.ID())
		},
		"a key is learned": func(
			hub *eventhub.EventHub, eDef flow.EventDefinition, stays *waitingFor,
		) error {
			stays.names("b", "c")

			return hub.AddEventKey(eDef.ID(), "c")
		},
		"a wait begins": func(hub *eventhub.EventHub, eDef flow.EventDefinition, _ *waitingFor) error {
			return hub.RegisterEvent(newWaitingFor("d", "d"), eDef)
		},
	} {
		t.Run(name, func(t *testing.T) { doesNotEnd(t, change) })
	}
}

func doesNotEnd(t *testing.T, change func(
	hub *eventhub.EventHub, eDef flow.EventDefinition, stays *waitingFor,
) error) {
	t.Helper()

	b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")
	hub, eDef := twoWaiting(t, b, a, stays)
	b.keep = errBroker

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))
	b.publish(t, "b")
	stays.gets(t, "for b")
	require.Len(t, b.subscribed(), 1)
	require.Empty(t, stays.lost)

	// the next change tries it again, whatever it is
	b.keep = nil

	require.NoError(t, change(hub, eDef, stays))
	require.Len(t, b.subscribed(), 2)
	require.NotContains(t, b.subscribed()[1], "a")
}

// A change that is asked for from inside another one is done after it.
func TestAChangeInsideAChange(t *testing.T) {
	b := newChangedBroker()
	a, stays := newWaitingFor("a", "a"), newWaitingFor("b", "b", "c")
	hub, eDef := twoWaiting(t, b, a, stays)

	b.between = func() {
		stays.names("b")
		require.NoError(t, hub.RefreshEventKeys(eDef.ID()))
	}

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))
	require.Equal(t, [][]string{{"a"}, {"b", "c"}, {"b"}}, b.subscribed())
}

// FIX-063 T-13: a wait that ends during the change takes the new subscription with it, and
// nobody has lost anything.
func TestAWaitEndsDuringTheChange(t *testing.T) {
	for _, refused := range []bool{false, true} {
		b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")
		hub, eDef := twoWaiting(t, b, a, stays)

		if refused {
			b.refuse = errBroker
		}

		b.between = func() { require.NoError(t, hub.UnregisterEvent(stays, eDef.ID())) }

		require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))

		other, err := b.MessageBroker.Subscribe(t.Context(), orderPlaced, "b")
		require.NoError(t, err)
		b.publish(t, "b")

		select {
		case <-other.C():
		case <-time.After(5 * time.Second):
			t.Fatal("the ended wait still takes the messages")
		}

		require.Empty(t, stays.lost)
	}
}

// FIX-063 T-13: the end of the hub isn't a lost wait either.
func TestTheHubEndsDuringTheChange(t *testing.T) {
	for _, refused := range []bool{false, true} {
		b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")

		ctx, stop := context.WithCancel(t.Context())
		hub, eDef := hubUnder(t, ctx, b), msgEDef(t, orderPlaced)
		require.NoError(t, hub.RegisterEvent(a, eDef))
		require.NoError(t, hub.RegisterEvent(stays, eDef))

		if refused {
			b.refuse = errBroker
		}

		b.between = stop

		require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))
		require.Never(t, func() bool { return len(stays.lost) > 0 },
			50*time.Millisecond, 10*time.Millisecond)
	}
}

// FIX-063 T-15: many waits begin and end at once, and each message reaches its wait.
func TestManyWaitsChangeTheKeysAtOnce(t *testing.T) {
	b, stays := newChangedBroker(), newWaitingFor("stays", "stays")
	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)
	require.NoError(t, hub.RegisterEvent(stays, eDef))

	var wg sync.WaitGroup

	for i := range 8 {
		wg.Go(func() {
			w := newWaitingFor(string(rune('a'+i)), "k"+string(rune('a'+i)))
			w.got = make(chan any, 200) // it hears every message, and nobody reads them

			for range 20 {
				assert.NoError(t, hub.RegisterEvent(w, eDef))
				assert.NoError(t, hub.UnregisterEvent(w, eDef.ID()))
			}
		})
	}

	// no more at a time than the broker brings to one subscription
	for range 10 {
		for range 10 {
			b.publish(t, "stays")
		}

		for range 10 {
			stays.gets(t, "for stays")
		}
	}

	wg.Wait()

	subs := b.subscribed()
	require.Equal(t, []string{"stays"}, subs[len(subs)-1])
	require.Empty(t, stays.lost)
}

// A wait can end while the first subscription is on its way: its key leaves at once.
func TestAWaitEndsDuringTheFirstSubscription(t *testing.T) {
	b, both := newChangedBroker(), newWaitingFor("both", "a", "b")
	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)

	b.subscribing = func() {
		b.subscribing = nil

		both.names("b")
		require.NoError(t, hub.RefreshEventKeys(eDef.ID()))
	}

	require.NoError(t, hub.RegisterEvent(both, eDef))
	require.Equal(t, [][]string{{"a", "b"}, {"b"}}, b.subscribed())
}

// A key that a wait learns while the broker makes the first subscription isn't lost: the hub
// has no waiter then that could take it.
func TestAKeyIsLearnedDuringTheFirstSubscription(t *testing.T) {
	b, w := newChangedBroker(), newWaitingFor("w", "a")
	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)

	b.subscribing = func() {
		w.names("a", "b")
		require.NoError(t, hub.AddEventKey(eDef.ID(), "b"))
	}

	require.NoError(t, hub.RegisterEvent(w, eDef))
	b.publish(t, "b")
	w.gets(t, "for b")
}

// The broker may refuse it: then the registration has failed.
func TestAKeyLearnedDuringTheFirstSubscriptionIsRefused(t *testing.T) {
	b, w := newChangedBroker(), newWaitingFor("w", "a")
	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)
	b.refuses = "b"
	b.subscribing = func() { w.names("a", "b") }

	require.ErrorIs(t, hub.RegisterEvent(w, eDef), errBroker)
	require.False(t, hub.Listens(eDef.ID(), "w"))
}

// FIX-063 T-11: a message with the dead key that is left in the ending subscription goes back
// to the broker, also if the waiter is ready for the next message just then.
func TestAMessageLeftInAnEndingSubscriptionGoesBack(t *testing.T) {
	b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")
	stays.got = make(chan any) // it is busy until the test reads
	hub, eDef := twoWaiting(t, b, a, stays)

	b.publish(t, "b")
	require.Eventually(t, func() bool { return len(a.got) == 1 },
		5*time.Second, time.Millisecond)
	b.publish(t, "a")

	b.between = func() {
		stays.gets(t, "for b")
		time.Sleep(20 * time.Millisecond) // the waiter reads on
	}

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))

	other, err := b.MessageBroker.Subscribe(t.Context(), orderPlaced, "a")
	require.NoError(t, err)

	select {
	case env := <-other.C():
		require.Equal(t, "for a", env.Payload)
	case <-time.After(5 * time.Second):
		t.Fatal("the message for the dead key is lost")
	}
}

// FIX-063 T-13: a change that waits while the broker refuses to end a subscription is the
// next one, so it tries again.
func TestAChangeBesideARefusalTriesAgain(t *testing.T) {
	b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")
	hub, eDef := twoWaiting(t, b, a, stays)
	b.keep = errBroker

	done := make(chan error, 1)

	b.ending = func() {
		b.ending = func() { b.keep = nil }

		stays.names("b", "c")

		go func() { done <- hub.AddEventKey(eDef.ID(), "c") }()

		time.Sleep(20 * time.Millisecond) // it waits for its turn
	}

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))
	require.NoError(t, <-done)
	require.Equal(t, [][]string{{"a"}, {"b", "c"}}, b.subscribed())
}

// If the broker refuses the first key of a second wait of one processor, the first wait
// stays.
func TestASecondWaitThatIsRefusedLeavesTheFirst(t *testing.T) {
	b, both := newChangedBroker(), newWaitingFor("both", "a")
	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)
	require.NoError(t, hub.RegisterEvent(both, eDef))
	require.True(t, hub.Listens(eDef.ID(), "both"))
	require.False(t, hub.Listens(eDef.ID(), "nobody"))
	require.False(t, hub.Listens("unknown", "both"))

	b.refuses = "b"

	both.names("a", "b")
	require.ErrorIs(t, hub.RegisterEvent(both, eDef), errBroker)
	require.True(t, hub.Listens(eDef.ID(), "both"))

	b.publish(t, "a")
	both.gets(t, "for a")
}

// If the others go while the broker refuses the key of the one that joins, nobody is left,
// and the subscription ends.
func TestTheOthersGoDuringARefusedJoin(t *testing.T) {
	b, a := newChangedBroker(), newWaitingFor("a", "a")
	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)
	require.NoError(t, hub.RegisterEvent(a, eDef))

	b.refuses = "b"
	b.adding = func() { require.NoError(t, hub.UnregisterEvent(a, eDef.ID())) }

	require.ErrorIs(t, hub.RegisterEvent(newWaitingFor("b", "b"), eDef), errBroker)

	// nothing is left to join
	n := len(b.subscribed())
	next := newWaitingFor("c", "c")
	require.NoError(t, hub.RegisterEvent(next, eDef))
	require.Equal(t, [][]string{{"c"}}, b.subscribed()[n:])
	b.publish(t, "c")
	next.gets(t, "for c")
}

// stuck is a processor that takes its time with the news.
type stuck struct {
	*waitingFor

	free chan struct{}
}

func (s stuck) WaitLost(eDef flow.EventDefinition, cause error) {
	<-s.free
	s.waitingFor.WaitLost(eDef, cause)
}

// The news of a lost wait reaches each one at once, whatever the others do with it.
func TestAStuckLoserKeepsNobodyWaiting(t *testing.T) {
	b, a := newChangedBroker(), newWaitingFor("a", "a")
	slow := stuck{newWaitingFor("slow", "s"), make(chan struct{})}
	stays := newWaitingFor("b", "b")
	hub, eDef := startedHub(t, b), msgEDef(t, orderPlaced)

	for _, ep := range []eventproc.EventProcessor{a, slow, stays} {
		require.NoError(t, hub.RegisterEvent(ep, eDef))
	}

	b.refuse = errBroker

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))
	stays.loses(t, errBroker)
	close(slow.free)
	slow.loses(t, errBroker)
}

// A message that is there before the subscription changes gets to its wait all the same,
// and only once.
func TestAMessageBeforeTheChangeIsNotLost(t *testing.T) {
	b, a, stays := newChangedBroker(), newWaitingFor("a", "a"), newWaitingFor("b", "b")
	stays.got = make(chan any) // it is busy until the test reads
	hub, eDef := twoWaiting(t, b, a, stays)

	for range 5 {
		b.publish(t, "b")
	}

	require.NoError(t, hub.UnregisterEvent(a, eDef.ID()))

	for range 5 {
		stays.gets(t, "for b")
	}

	require.Never(t, func() bool {
		select {
		case <-stays.got:
			return true
		default:
			return false
		}
	}, 30*time.Millisecond, 5*time.Millisecond)
}
