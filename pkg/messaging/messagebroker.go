// Package messaging defines the engine's message-delivery extensions. This file
// holds the MessageBroker contract (incoming-message inbox + correlation
// routing). The in-memory MessageBroker default lives in the membroker sibling
// subpackage. The production correlation contract is owned by a dedicated
// messaging adapter ADR (ADR-001, §9); this is the minimal skeleton contract.
package messaging

import "context"

// Envelope is an incoming message instance awaiting correlation/delivery.
type Envelope struct {
	// Payload is the message body, opaque to the broker.
	Payload any
	// Name is the message name (matches bpmncommon.Message.Name).
	Name string
	// CorrelationKey selects the target instance/subscription; empty means
	// "no key" (a wildcard subscription matches any key for Name).
	CorrelationKey string
}

// Subscription is a live subscription handle returned by MessageBroker.Subscribe.
type Subscription interface {
	// C is the channel of envelopes matching the subscription. After Unsubscribe the
	// envelopes that are in it already stay there and can be read.
	C() <-chan Envelope
	// AddKey extends the subscription's correlation key-set so that subsequent
	// (and already-buffered) messages carrying key are delivered here. It backs
	// lazy secondary-key association (ADR-016, §2.4): a conversation that learns
	// a new key becomes reachable by it. An empty key is rejected.
	AddKey(key string) error
	// Unsubscribe removes the subscription from the broker; no further published
	// message is routed to it. A stopped subscriber MUST Unsubscribe, otherwise
	// its (buffered) channel keeps claiming matching messages and silently
	// swallows them away from live subscribers. Idempotent: a second call, or one
	// after the broker already dropped the subscription, is a no-op. Once it has
	// returned, nothing more is put into the channel: the subscriber reads what is left
	// there and publishes it again (ADR-006, §2.4).
	Unsubscribe() error
}

// MessageBroker delivers incoming messages to interested subscribers, buffering
// undelivered ones in a (bounded, in the default) inbox. A message goes to ONE
// subscription, also if several match it equally well: the engines of a group share a
// broker, and each of them may be subscribed for the same instance. Delivery is
// most-specific: a keyed subscription (one whose key-set contains the message's
// correlation key) is preferred over a wildcard subscription (ADR-016, §2.3).
type MessageBroker interface {
	// Publish submits an incoming message for delivery or buffering. A message that
	// no subscription matches is buffered, and that is no error. One whose subscriber has
	// no room at the moment is delivered to it as soon as it has.
	Publish(ctx context.Context, msg Envelope) error
	// Subscribe returns a subscription for messages named name. With no keys (or
	// only empty keys) it is a wildcard, matching any key for name; otherwise it
	// matches only a message whose CorrelationKey is in the key-set.
	Subscribe(ctx context.Context, name string, keys ...string) (Subscription, error)
}

// WaitSubscriber is an optional part of a MessageBroker. The engines of a group share a
// broker, and an instance may move from one of them to another. A broker that implements
// this moves the subscriptions of the instance along (ADR-033, §2.8). With another one an
// engine that has had the instance may still get a message for it, and publishes it again.
type WaitSubscriber interface {
	// SubscribeWait is Subscribe for the wait that waitID names. There is one
	// subscription for a wait: a new one takes the place of the one before, whoever has
	// made that, and gets the envelopes that are left in its channel, in their order, if it
	// matches them now or after AddKey. Another subscription may take those that it doesn't
	// match. The channel of the one before is closed, and its Unsubscribe is a no-op. The
	// engine takes a closed channel for the sign that the wait has moved, so a broker closes
	// one for no other reason. An empty waitID is rejected.
	SubscribeWait(
		ctx context.Context, waitID, name string, keys ...string,
	) (Subscription, error)
}
