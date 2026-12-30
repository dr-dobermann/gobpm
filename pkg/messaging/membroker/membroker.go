// Package membroker provides the engine's default MessageBroker: an in-memory
// inbox + correlation router. Undelivered envelopes are buffered in a bounded
// inbox that drops the oldest and warns once past the cap, so uncorrelated
// messages cannot grow unbounded (the bounded-in-memory-defaults principle,
// ADR-002, §4.2).
//
// Delivery is most-specific (ADR-016, §2.3): a keyed subscription — one whose
// key-set contains the message's correlation key — is preferred over a wildcard
// subscription, so a follow-up message routes to the conversation that owns it
// rather than to the engine-level instance-starter. A subscription's key-set can
// grow at runtime via AddKey (lazy secondary-key association).
//
// A message whose subscriber is busy, because its channel is full, waits in the inbox and
// follows as soon as the subscriber has room. The messages of a subscription keep their order.
package membroker

import (
	"context"
	"log/slog"
	"slices"
	"sync"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

const (
	// DefaultMaxInbox is the default cap on buffered undelivered envelopes.
	DefaultMaxInbox = 1024
	// subBuffer is the per-subscription channel buffer.
	subBuffer = 16

	errorClass = "MEMBROKER_ERROR"
)

// Broker is an in-memory messaging.MessageBroker.
type Broker struct {
	logger   observability.Logger
	inbox    []messaging.Envelope
	subs     []*subscription
	maxInbox int
	mu       sync.Mutex
	warnOnce sync.Once
}

// subscription is a live registration. An empty keys set is a wildcard that
// matches any correlation key for the name; a non-empty set matches only a
// message whose CorrelationKey is in it.
type subscription struct {
	ch   chan messaging.Envelope
	keys map[string]struct{}
	// over is closed when the subscription ends.
	over chan struct{}
	// fed is open while a goroutine of feed brings messages from the inbox, and nil if
	// there is none. Guarded by Broker.mu.
	fed  chan struct{}
	name string
	// wait names the wait of an instance that the subscription is for, "" if it is for none.
	wait string
	// held is the envelope that feed has had in its hands when sub was replaced.
	held []messaging.Envelope
	// replaced says that another subscription has taken its place. It and held are
	// guarded by Broker.mu.
	replaced bool
}

// keyed reports whether s restricts delivery to its key-set (vs wildcard).
func (s *subscription) keyed() bool { return len(s.keys) > 0 }

// matches reports whether s should receive e: same name, and either a wildcard
// subscription or a key-set containing e's (non-empty) correlation key.
func (s *subscription) matches(e messaging.Envelope) bool {
	if s.name != e.Name {
		return false
	}

	if !s.keyed() {
		return true
	}

	if e.CorrelationKey == "" {
		return false
	}

	_, ok := s.keys[e.CorrelationKey]

	return ok
}

// brokerSub is the messaging.Subscription handle bound to a broker and its
// subscription.
type brokerSub struct {
	b   *Broker
	sub *subscription
}

// C returns the channel of envelopes matching the subscription.
func (h brokerSub) C() <-chan messaging.Envelope { return h.sub.ch }

// AddKey adds key to the subscription's key-set and drains any already-buffered
// envelopes that now match (lazy secondary-key association, ADR-016, §2.4). An
// empty key is rejected.
func (h brokerSub) AddKey(key string) error {
	if key == "" {
		return errs.New(
			errs.M("membroker.AddKey: an empty correlation key isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	h.b.mu.Lock()
	defer h.b.mu.Unlock()

	if !slices.Contains(h.b.subs, h.sub) {
		return nil // it is over, and nothing may come into its channel any more
	}

	before := len(h.b.inbox)
	h.sub.keys[key] = struct{}{}
	h.b.drainInboxLocked(h.sub)

	h.b.logger.Debug("membroker: key added; drained buffered",
		observability.AttrCorrelationValue, key, "drained", before-len(h.b.inbox))

	return nil
}

// Unsubscribe removes the subscription from the broker so no further published
// message is routed to it. Idempotent — unsubscribing twice (or after the broker
// already dropped it) finds nothing and is a no-op. Envelopes still buffered on
// the subscription channel stay there for the subscriber to publish again.
func (h brokerSub) Unsubscribe() error {
	// after this nothing comes into the channel, so the subscriber can empty it
	if fed := h.b.remove(h.sub); fed != nil {
		<-fed
	}

	return nil
}

// remove takes sub out of the broker. It returns what to wait for if messages are still
// being brought to sub.
func (b *Broker) remove(sub *subscription) <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()

	i := slices.Index(b.subs, sub)
	if i < 0 {
		return sub.fed
	}

	b.subs = slices.Delete(b.subs, i, i+1)

	close(sub.over)

	// What has waited for sub to have room may be for another one now. The envelope that is
	// just brought to sub comes before it, see takeBack.
	if sub.fed == nil {
		b.drainAllLocked()
	}

	b.logger.Debug("membroker: unsubscribed", observability.AttrMessageName, sub.name)

	return sub.fed
}

// Option configures a Broker.
type Option func(*Broker)

// WithMaxInbox sets the cap on buffered undelivered envelopes; n <= 0 disables it.
func WithMaxInbox(n int) Option { return func(b *Broker) { b.maxInbox = n } }

// WithLogger sets the logger used for the inbox-eviction warning.
func WithLogger(l observability.Logger) Option { return func(b *Broker) { b.logger = l } }

// New returns an in-memory Broker with the default inbox cap and slog.Default()
// logger, overridden by opts.
// A nil option is skipped: New has no error to return.
func New(opts ...Option) *Broker {
	b := &Broker{
		logger:   slog.Default(),
		maxInbox: DefaultMaxInbox,
	}

	for _, o := range opts {
		if o == nil {
			continue
		}

		o(b)
	}

	return b
}

// Publish delivers the message most-specifically: to a keyed subscriber whose
// key-set contains the message key if one exists, else to a wildcard subscriber,
// else it is buffered in the bounded inbox. A message claimed by a keyed
// subscriber whose channel is momentarily full is buffered until that
// subscriber has room, never handed to a wildcard subscriber.
func (b *Broker) Publish(ctx context.Context, msg messaging.Envelope) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.routeLocked(msg)

	return nil
}

// routeLocked gives msg to a subscriber or puts it into the inbox. Caller holds mu.
func (b *Broker) routeLocked(msg messaging.Envelope) {
	subs := b.receiversLocked(msg)

	outcome := "buffered (no subscriber)"
	if len(subs) > 0 {
		outcome = "buffered (subscriber busy)"
	}

	i := slices.IndexFunc(subs, func(s *subscription) bool {
		return s.fed == nil && trySend(s.ch, msg)
	})
	if i >= 0 {
		outcome = "routed (wildcard)"
		if subs[i].keyed() {
			outcome = "routed (keyed)"
		}
	}

	b.logger.Debug("membroker: "+outcome,
		observability.AttrMessageName, msg.Name, observability.AttrCorrelationValue, msg.CorrelationKey)

	if i >= 0 {
		return
	}

	b.bufferLocked(msg)

	for _, s := range subs {
		b.feedLocked(s)
	}
}

// receiversLocked returns the subscriptions that msg may go to: those with its key, or, if
// there are none, the wildcards. Caller holds mu.
func (b *Broker) receiversLocked(msg messaging.Envelope) []*subscription {
	var keyed, wild []*subscription

	for _, s := range b.subs {
		switch {
		case !s.matches(msg):
		case s.keyed():
			keyed = append(keyed, s)
		default:
			wild = append(wild, s)
		}
	}

	if len(keyed) > 0 {
		return keyed
	}

	return wild
}

// Subscribe registers interest in messages named name. With no keys (or only
// empty keys) the subscription is a wildcard; otherwise it matches a message
// whose CorrelationKey is in the key-set. Already-buffered matches are drained
// to the new subscription first.
func (b *Broker) Subscribe(
	ctx context.Context, name string, keys ...string,
) (messaging.Subscription, error) {
	return b.subscribe(ctx, "", name, keys)
}

// SubscribeWait implements messaging.WaitSubscriber.
func (b *Broker) SubscribeWait(
	ctx context.Context, waitID, name string, keys ...string,
) (messaging.Subscription, error) {
	if waitID == "" {
		return nil, errs.New(
			errs.M("membroker.SubscribeWait: an empty waitID isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	return b.subscribe(ctx, waitID, name, keys)
}

// subscribe makes the subscription, in the place of the one that the wait has had.
func (b *Broker) subscribe(
	ctx context.Context, waitID, name string, keys []string,
) (messaging.Subscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sub := &subscription{
		ch:   make(chan messaging.Envelope, subBuffer),
		keys: keySet(keys),
		over: make(chan struct{}),
		name: name,
		wait: waitID,
	}

	b.takePlace(sub)

	b.logger.Debug("membroker: subscribed",
		observability.AttrMessageName, name, "keys", len(sub.keys))

	return brokerSub{b: b, sub: sub}, nil
}

// takePlace makes sub a subscription of the broker, in the place of the one that its wait
// has had. What that one leaves goes to the front of the inbox, in its order, and sub gets
// it before anything newer.
//
// The old one may just be brought a message. Until that is over, sub counts as fed, so what
// is published for it meanwhile waits in the inbox.
func (b *Broker) takePlace(sub *subscription) {
	b.mu.Lock()

	i := -1
	if sub.wait != "" {
		i = slices.IndexFunc(b.subs, func(s *subscription) bool { return s.wait == sub.wait })
	}

	if i < 0 {
		b.subs = append(b.subs, sub)
		b.drainInboxLocked(sub)
		b.mu.Unlock()

		return
	}

	old, taking := b.subs[i], make(chan struct{})
	defer close(taking)

	sub.fed = taking
	b.subs[i] = sub
	old.replaced = true

	close(old.over)

	fed := old.fed
	old.fed = taking // its Unsubscribe waits until its channel is empty

	b.mu.Unlock()

	if fed != nil {
		<-fed
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	// nothing comes into the old channel any more
	left := append(unread(old.ch), old.held...)
	b.inbox = append(left, b.inbox...)

	close(old.ch)

	// a third one may have taken the place of sub meanwhile
	if sub.fed == taking {
		sub.fed = nil

		b.drainInboxLocked(sub)
	}

	// What doesn't match sub may be for another one. The rest may exceed the cap of the
	// inbox until the next message is put there: a move drops nothing by itself.
	b.drainAllLocked()

	b.logger.Debug("membroker: subscription replaced",
		observability.AttrMessageName, old.name, "left", len(left))
}

// unread empties the channel without waiting for more.
func unread(ch <-chan messaging.Envelope) []messaging.Envelope {
	var left []messaging.Envelope

	for {
		select {
		case e := <-ch:
			left = append(left, e)
		default:
			return left
		}
	}
}

// drainAllLocked offers the inbox to every subscription. Caller holds mu.
func (b *Broker) drainAllLocked() {
	if len(b.inbox) == 0 {
		return
	}

	for _, s := range b.subs {
		b.drainInboxLocked(s)
	}
}

// nextIndexLocked finds the first envelope of the inbox that is for sub, -1 if there is
// none. One that a subscription with its key waits for isn't for a wildcard, as in Publish.
// Caller holds mu.
func (b *Broker) nextIndexLocked(sub *subscription) int {
	return slices.IndexFunc(b.inbox, func(e messaging.Envelope) bool {
		return sub.matches(e) && slices.Contains(b.receiversLocked(e), sub)
	})
}

// drainInboxLocked delivers the envelopes of the inbox that match sub, in their order.
// Those that sub has no room for follow later. Caller holds mu.
func (b *Broker) drainInboxLocked(sub *subscription) {
	for sub.fed == nil {
		i := b.nextIndexLocked(sub)
		if i < 0 {
			return
		}

		if !trySend(sub.ch, b.inbox[i]) {
			b.feedLocked(sub)

			return
		}

		b.inbox = slices.Delete(b.inbox, i, i+1)
	}
}

// feedLocked starts to bring sub what the inbox has for it, unless that is going on
// already. Caller holds mu.
func (b *Broker) feedLocked(sub *subscription) {
	if sub.fed != nil {
		return
	}

	sub.fed = make(chan struct{})

	go b.feed(sub, sub.fed)
}

// feed brings sub the envelopes of the inbox one by one, each when there is room for it,
// until none is left or the subscription ends.
func (b *Broker) feed(sub *subscription, fed chan struct{}) {
	defer close(fed)

	for {
		e, ok := b.nextFor(sub)
		if !ok {
			b.takeBack(sub)

			return
		}

		select {
		case sub.ch <- e:
		case <-sub.over:
			b.takeBack(sub, e)

			return
		}
	}
}

// takeBack finds another place for what sub, if it has ended, has had no room for: the
// envelope that feed was bringing it, if any, and then what has waited behind that. That of
// a replaced one is for its successor (see takePlace).
func (b *Broker) takeBack(sub *subscription, e ...messaging.Envelope) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if sub.replaced {
		sub.held = append(sub.held, e...)

		return
	}

	b.inbox = append(e, b.inbox...)

	b.drainAllLocked()
}

// nextFor takes the first envelope for sub out of the inbox. If there is none, sub isn't
// fed any more.
func (b *Broker) nextFor(sub *subscription) (messaging.Envelope, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	select {
	case <-sub.over:
		return messaging.Envelope{}, false
	default:
	}

	i := b.nextIndexLocked(sub)
	if i < 0 {
		sub.fed = nil

		return messaging.Envelope{}, false
	}

	e := b.inbox[i]
	b.inbox = slices.Delete(b.inbox, i, i+1)

	return e, true
}

// bufferLocked appends to the bounded inbox, evicting the oldest past the cap.
// Caller holds mu.
func (b *Broker) bufferLocked(msg messaging.Envelope) {
	b.inbox = append(b.inbox, msg)
	b.evictInboxLocked()
}

// evictInboxLocked drops oldest buffered envelopes past the cap. Caller holds mu.
func (b *Broker) evictInboxLocked() {
	if b.maxInbox <= 0 {
		return
	}

	for len(b.inbox) > b.maxInbox {
		b.inbox = b.inbox[1:]

		b.warnOnce.Do(func() {
			b.logger.Warn("membroker: inbox cap reached, dropping oldest",
				"cap", b.maxInbox)
		})
	}
}

// trySend delivers e to ch without blocking; it reports whether it succeeded.
func trySend(ch chan messaging.Envelope, e messaging.Envelope) bool {
	select {
	case ch <- e:
		return true
	default:
		return false
	}
}

// keySet builds a key-set from keys, dropping empty strings; an all-empty or
// zero input yields an empty set (a wildcard).
func keySet(keys []string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))

	for _, k := range keys {
		if k != "" {
			set[k] = struct{}{}
		}
	}

	return set
}

var (
	_ messaging.MessageBroker  = (*Broker)(nil)
	_ messaging.WaitSubscriber = (*Broker)(nil)
	_ messaging.Subscription   = brokerSub{}
)
