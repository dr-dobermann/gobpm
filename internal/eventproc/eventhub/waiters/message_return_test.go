package waiters_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/generated/mockeventproc"
	"github.com/dr-dobermann/gobpm/internal/enginert"
	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/internal/eventproc/eventhub/waiters"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// fullBroker has one subscription with messages in its channel, and records what is
// published again.
type fullBroker struct {
	ch chan messaging.Envelope
	// refuse makes the return of the message with this payload fail.
	refuse any
	mu     sync.Mutex
	back   []any
	ended  bool
	// early is set if something came back before the subscription had ended.
	early bool
	// unbounded is set if a return could wait for the broker without end, or was
	// canceled with the engine.
	unbounded bool
}

func (b *fullBroker) Publish(ctx context.Context, e messaging.Envelope) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	_, bounded := ctx.Deadline()

	b.early = b.early || !b.ended
	b.unbounded = b.unbounded || !bounded || ctx.Err() != nil

	if b.refuse != nil && e.Payload == b.refuse {
		return errors.New("the broker is down")
	}

	b.back = append(b.back, e.Payload)

	return nil
}

func (b *fullBroker) Subscribe(
	context.Context, string, ...string,
) (messaging.Subscription, error) {
	return b, nil
}

func (b *fullBroker) C() <-chan messaging.Envelope { return b.ch }
func (b *fullBroker) AddKey(string) error          { return errors.New("no keys") }

func (b *fullBroker) Unsubscribe() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.ended = true

	return nil
}

// errorLog keeps what is logged at Error.
type errorLog struct {
	observability.Logger
	mu   sync.Mutex
	args [][]any
}

func (l *errorLog) Error(_ string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.args = append(l.args, args)
}

type loggedRT struct {
	brokerRT
	log *errorLog
}

func (r loggedRT) Logger() observability.Logger { return r.log }

// FIX-048 T-7, T-9: what a waiter has taken from the broker and given to nobody goes
// back when it ends, in the order in which it came.
func TestAnEndedWaiterReturnsMessages(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	type bed struct {
		w      *fullBroker
		stop   func() error
		cancel context.CancelFunc
	}

	notTaken := func(*bed) error { return eventproc.ErrNotTaken }

	for name, tc := range map[string]struct {
		// answers are those of the processors to the first message.
		answers []func(*bed) error
		refuse  any
		back    []any
		state   eventproc.EventWaiterState
		// gone says that the hub doesn't know the waiter any more.
		gone bool
	}{
		"the wait is over after the first": {
			answers: []func(*bed) error{func(b *bed) error { return b.stop() }},
			back:    []any{2, 3}, state: eventproc.WSStopped, gone: true},
		"the context ends": {
			answers: []func(*bed) error{func(b *bed) error {
				b.cancel()

				return nil
			}},
			back: []any{2, 3}, state: eventproc.WSStopped},
		"a processor fails": {
			answers: []func(*bed) error{
				func(*bed) error { return errors.New("failed") }},
			back: []any{2, 3}, state: eventproc.WSFailed},
		"nobody takes it": {
			answers: []func(*bed) error{notTaken, notTaken},
			back:    []any{1, 2, 3}, state: eventproc.WSEnded},
		"nobody takes it, and the hub is told already": {
			answers: []func(*bed) error{func(b *bed) error {
				return errors.Join(eventproc.ErrNotTaken, b.stop())
			}},
			back: []any{1, 2, 3}, state: eventproc.WSStopped, gone: true},
		"the broker refuses one": {
			answers: []func(*bed) error{notTaken}, refuse: 2,
			back: []any{1, 3}, state: eventproc.WSEnded},
		"nobody takes it, and the hub has no such waiter": {
			answers: []func(*bed) error{notTaken},
			back:    []any{1, 2, 3}, state: eventproc.WSEnded, gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := &bed{w: &fullBroker{
				ch: make(chan messaging.Envelope, 3), refuse: tc.refuse}}
			for i := 1; i <= 3; i++ {
				b.w.ch <- messaging.Envelope{
					Name: "order placed", Payload: i, CorrelationKey: "k"}
			}

			var hubErr error
			if tc.gone {
				hubErr = errs.New(errs.M("no waiter"), errs.C(errs.ObjectNotFound))
			}

			eDef := msgEventDef(t)
			hub := mockeventproc.NewMockEventHub(t)
			fired := hub.EXPECT().WaiterFired(eDef.ID(), mock.Anything).Return(hubErr)

			if tc.state == eventproc.WSEnded {
				fired.Once() // the hub is told, or it would keep the waiter
			} else {
				fired.Maybe()
			}

			log := &errorLog{Logger: enginert.Default().Logger()}
			rt := loggedRT{brokerRT{enginert.Default(), b.w}, log}

			var w eventproc.EventWaiter

			procs := make([]*mockeventproc.MockEventProcessor, len(tc.answers))
			for i, answer := range tc.answers {
				procs[i] = mockeventproc.NewMockEventProcessor(t)
				procs[i].EXPECT().ID().Return(string(rune('a' + i))).Maybe()
				procs[i].EXPECT().ProcessEvent(mock.Anything, mock.Anything).
					RunAndReturn(func(context.Context, flow.EventDefinition) error {
						return answer(b)
					}).Once()
			}

			w, err := waiters.NewMessageWaiter(hub, procs[0], eDef, "", rt)
			require.NoError(t, err)

			for _, p := range procs[1:] {
				require.NoError(t, w.AddEventProcessor(p))
			}

			var ctx context.Context

			ctx, b.cancel = context.WithCancel(t.Context())
			defer b.cancel()

			b.stop = w.Stop
			require.NoError(t, w.Service(ctx))

			select {
			case <-w.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the waiter doesn't end")
			}

			require.Equal(t, tc.back, b.w.back)
			require.False(t, b.w.early, "it would get them again")
			require.False(t, b.w.unbounded)
			require.Equal(t, tc.state, w.State())

			if tc.refuse != nil {
				require.Len(t, log.args, 1)
				require.Contains(t, log.args[0], "order placed")
				require.Contains(t, log.args[0], "k")
			}
		})
	}
}

// One processor has the wait still, so the message is delivered and the waiter goes on.
func TestAMessageThatOneProcessorTakesIsDelivered(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	eDef := msgEventDef(t)
	hub := mockeventproc.NewMockEventHub(t)
	hub.EXPECT().WaiterFired(eDef.ID(), mock.Anything).Return(nil).Times(2)

	taken := make(chan struct{}, 2)
	gone, has := mockeventproc.NewMockEventProcessor(t),
		mockeventproc.NewMockEventProcessor(t)
	gone.EXPECT().ID().Return("gone").Maybe()
	has.EXPECT().ID().Return("has").Maybe()
	gone.EXPECT().ProcessEvent(mock.Anything, mock.Anything).
		Return(eventproc.ErrNotTaken).Times(2)
	has.EXPECT().ProcessEvent(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, flow.EventDefinition) error {
			taken <- struct{}{}

			return nil
		}).Times(2)

	b := &fullBroker{ch: make(chan messaging.Envelope, 2)}
	b.ch <- messaging.Envelope{Name: "order placed", Payload: 1}
	b.ch <- messaging.Envelope{Name: "order placed", Payload: 2}

	w, err := waiters.NewMessageWaiter(hub, gone, eDef, "",
		brokerRT{enginert.Default(), b})
	require.NoError(t, err)
	require.NoError(t, w.AddEventProcessor(has))
	require.NoError(t, w.Service(t.Context()))

	require.Eventually(t, func() bool { return len(taken) == 2 },
		5*time.Second, time.Millisecond)

	require.Equal(t, eventproc.WSRunned, w.State())
	require.NoError(t, w.Stop())
	<-w.Done()
	require.Empty(t, b.back)
}

// A processor that joins while the only other one refuses the message is asked too, and
// the waiter goes on for it.
func TestAProcessorThatJoinsDuringARefusalGetsTheMessage(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	eDef := msgEventDef(t)
	hub := mockeventproc.NewMockEventHub(t)
	hub.EXPECT().WaiterFired(eDef.ID(), mock.Anything).Return(nil).Maybe()

	b := &fullBroker{ch: make(chan messaging.Envelope, 1)}
	b.ch <- messaging.Envelope{Name: "order placed", Payload: 1}

	var w eventproc.EventWaiter

	taken := make(chan struct{}, 1)
	gone, joins := mockeventproc.NewMockEventProcessor(t),
		mockeventproc.NewMockEventProcessor(t)
	gone.EXPECT().ID().Return("gone").Maybe()
	joins.EXPECT().ID().Return("joins").Maybe()
	gone.EXPECT().ProcessEvent(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, flow.EventDefinition) error {
			return errors.Join(eventproc.ErrNotTaken,
				w.AddEventProcessor(joins), w.RemoveEventProcessor(gone))
		}).Once()
	joins.EXPECT().ProcessEvent(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, flow.EventDefinition) error {
			taken <- struct{}{}

			return nil
		}).Once()

	w, err := waiters.NewMessageWaiter(hub, gone, eDef, "",
		brokerRT{enginert.Default(), b})
	require.NoError(t, err)
	require.NoError(t, w.Service(t.Context()))

	select {
	case <-taken:
	case <-time.After(5 * time.Second):
		t.Fatal("the processor waits for nothing")
	}

	require.Equal(t, eventproc.WSRunned, w.State())
	require.NoError(t, w.Stop())
	<-w.Done()
	require.Empty(t, b.back)
	require.ErrorIs(t, w.AddEventProcessor(joins), eventproc.ErrWaiterOver)
}

// FIX-077 T-7: a processor refuses the message for its old wait and has registered a new
// one meanwhile. It is asked again, and the waiter goes on for it.
func TestAProcessorThatRegistersAgainIsAskedAgain(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	eDef := msgEventDef(t)
	hub := mockeventproc.NewMockEventHub(t)
	hub.EXPECT().WaiterFired(eDef.ID(), mock.Anything).Return(nil).Maybe()

	b := &fullBroker{ch: make(chan messaging.Envelope, 1)}
	b.ch <- messaging.Envelope{Name: "order placed", Payload: 1}

	var w eventproc.EventWaiter

	asked, taken := 0, make(chan struct{})
	p := mockeventproc.NewMockEventProcessor(t)
	p.EXPECT().ID().Return("p").Maybe()
	p.EXPECT().ProcessEvent(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, flow.EventDefinition) error {
			asked++
			if asked == 1 {
				return errors.Join(eventproc.ErrNotTaken, w.AddEventProcessor(p))
			}

			close(taken)

			return nil
		}).Times(2)

	w, err := waiters.NewMessageWaiter(hub, p, eDef, "",
		brokerRT{enginert.Default(), b})
	require.NoError(t, err)
	require.NoError(t, w.Service(t.Context()))

	select {
	case <-taken:
	case <-time.After(5 * time.Second):
		t.Fatal("the processor waits for nothing")
	}

	require.Equal(t, eventproc.WSRunned, w.State())
	require.NoError(t, w.Stop())
	<-w.Done()
	require.Empty(t, b.back)
}

// deafBroker answers a publication only when its context ends.
type deafBroker struct{ *fullBroker }

func (b deafBroker) Publish(ctx context.Context, _ messaging.Envelope) error {
	<-ctx.Done()

	return ctx.Err()
}

func (b deafBroker) Subscribe(
	context.Context, string, ...string,
) (messaging.Subscription, error) {
	return b, nil
}

// FIX-048 T-9: a broker that doesn't answer keeps nobody from stopping.
func TestADeafBrokerDoesNotKeepTheWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require.NoError(t, data.CreateDefaultStates())

		b := deafBroker{&fullBroker{ch: make(chan messaging.Envelope, 2)}}
		b.ch <- messaging.Envelope{Name: "order placed", Payload: 1}
		b.ch <- messaging.Envelope{Name: "order placed", Payload: 2}

		eDef := msgEventDef(t)
		hub := mockeventproc.NewMockEventHub(t)
		hub.EXPECT().WaiterFired(eDef.ID(), mock.Anything).Return(nil).Once()

		p := mockeventproc.NewMockEventProcessor(t)
		p.EXPECT().ID().Return("a").Maybe()
		p.EXPECT().ProcessEvent(mock.Anything, mock.Anything).
			Return(eventproc.ErrNotTaken).Once()

		w, err := waiters.NewMessageWaiter(hub, p, eDef, "",
			brokerRT{enginert.Default(), b})
		require.NoError(t, err)

		start := time.Now()
		require.NoError(t, w.Service(t.Context()))
		<-w.Done()
		require.Less(t, time.Since(start), 8*time.Second,
			"one deadline for all messages")
	})
}

// A waiter that can't start gives back what its subscription has got meanwhile.
func TestAWaiterThatCannotStartReturnsMessages(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	b := &fullBroker{ch: make(chan messaging.Envelope, 1)}
	b.ch <- messaging.Envelope{Name: "order placed", Payload: 1}

	gate := &joinOnSubscribe{fullBroker: b}

	first := mockeventproc.NewMockEventProcessor(t)
	first.EXPECT().ID().Return("a").Maybe()

	w, err := waiters.NewMessageWaiter(mockeventproc.NewMockEventHub(t), first,
		msgEventDef(t), "", brokerRT{enginert.Default(), gate})
	require.NoError(t, err)

	kw, ok := w.(interface{ AddKey(string) error })
	require.True(t, ok)

	gate.join = func() error { return kw.AddKey("late") }

	require.Error(t, w.Service(t.Context()))
	require.Equal(t, []any{1}, b.back)
}

// joinOnSubscribe adds a key while the subscription is being made.
type joinOnSubscribe struct {
	*fullBroker
	join func() error
}

func (b *joinOnSubscribe) Subscribe(
	ctx context.Context, name string, keys ...string,
) (messaging.Subscription, error) {
	if err := b.join(); err != nil {
		return nil, err
	}

	return b.fullBroker.Subscribe(ctx, name, keys...)
}

// FIX-049 T-22: whatever a waiter reports, it gives its own id, by which the hub tells it
// from a waiter that has taken its place.
func TestAWaiterReportsItsOwnID(t *testing.T) {
	const id = "waiter-1"

	require.NoError(t, data.CreateDefaultStates())

	message := func(answer error) func(
		*testing.T, eventproc.EventHub, *mockeventproc.MockEventProcessor,
	) eventproc.EventWaiter {
		return func(t *testing.T, hub eventproc.EventHub,
			p *mockeventproc.MockEventProcessor,
		) eventproc.EventWaiter {
			b := &fullBroker{ch: make(chan messaging.Envelope, 1)}
			b.ch <- messaging.Envelope{Name: "order placed", Payload: 1}

			p.EXPECT().ProcessEvent(mock.Anything, mock.Anything).Return(answer).Once()

			w, err := waiters.NewMessageWaiter(hub, p, msgEventDef(t), id,
				brokerRT{enginert.Default(), b})
			require.NoError(t, err)

			return w
		}
	}

	for name, build := range map[string]func(
		*testing.T, eventproc.EventHub, *mockeventproc.MockEventProcessor,
	) eventproc.EventWaiter{
		"a message is taken":   message(nil),
		"a delivery fails":     message(errors.New("boom")),
		"nobody takes message": message(eventproc.ErrNotTaken),
		"a timer has fired": func(t *testing.T, hub eventproc.EventHub,
			p *mockeventproc.MockEventProcessor,
		) eventproc.EventWaiter {
			p.EXPECT().ProcessEvent(mock.Anything, mock.Anything).Return(nil).Once()

			at := time.Now().Add(time.Hour)
			w, err := waiters.NewTimeWaiter(hub, p, events.MustTimerEventDefinition(
				goexpr.Must(nil, data.MustItemDefinition(values.NewVariable(at)),
					func(context.Context, data.Source) (data.Value, error) {
						return values.NewVariable(at), nil
					}), nil, nil), id, enginert.Default())
			require.NoError(t, err)

			return w
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub := mockeventproc.NewMockEventHub(t)
				p := mockeventproc.NewMockEventProcessor(t)
				p.EXPECT().ID().Return("a").Maybe()

				w := build(t, hub, p)
				hub.EXPECT().WaiterFired(w.EventDefinition().ID(), id).Return(nil).Once()

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				require.NoError(t, w.Service(ctx))
				time.Sleep(2 * time.Hour)
				synctest.Wait()
			})
		})
	}
}
