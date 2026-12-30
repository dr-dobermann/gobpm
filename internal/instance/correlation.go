package instance

import (
	"context"
	"slices"
	"sync"

	"github.com/dr-dobermann/gobpm/internal/eventproc"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/expression"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/msgflow"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// correlator owns the instance's conversation keys and the message-correlation
// protocol (ADR-016, §2.4). It has its own lock because it is touched from
// three goroutine contexts — track goroutines via the msgflow recorder
// (AssociateConversationKey on a keyed send), the message waiter's structural
// CorrelationKeys() read, and the loop (validateAndAssociate in dispatch). So it is
// NOT loop-confined, like the registers of performers and of iterations.
type correlator struct {
	inst *Instance
	keys map[string]string
	// iterKeys are the parked executions' iteration-correlation values (ADR-006,
	// §2.9.3), keyed by track id: they join CorrelationKeys() so the hub's
	// subscription filter sees each waiting iteration's value; the loop drops an
	// entry when its track flips out of waiting.
	iterKeys map[string]string

	m sync.Mutex
}

// addIterKey records a parked execution's iteration-correlation value.
func (c *correlator) addIterKey(trackID, value string) {
	c.m.Lock()
	defer c.m.Unlock()

	if c.iterKeys == nil {
		c.iterKeys = map[string]string{}
	}

	c.iterKeys[trackID] = value
}

// dropIterKey removes a track's iteration-correlation value.
func (c *correlator) dropIterKey(trackID string) {
	c.m.Lock()
	defer c.m.Unlock()

	delete(c.iterKeys, trackID)
}

// AssociateConversationKey records value under the conversation key named name
// set-if-absent (ADR-016, §2.4). It is the no-result form the optional msgflow
// recorder capability uses (first keyed send); the delivery path uses the
// bool-returning associate to learn whether to extend receivers.
func (inst *Instance) AssociateConversationKey(name, value string) {
	inst.corr.associate(name, value)
}

// associate records value under name if name is not already held, returning
// whether it was added (a new conversation key). Empty inputs are a no-op
// returning false. Guarded by c.m — forked tracks run concurrently.
func (c *correlator) associate(name, value string) bool {
	if name == "" || value == "" {
		return false
	}

	c.m.Lock()
	if _, ok := c.keys[name]; ok {
		c.m.Unlock()

		return false
	}

	c.keys[name] = value
	c.m.Unlock()

	// A new conversation key was learned. Emitted off c.m so the sink's
	// echo/fan-out never runs under the correlator lock.
	c.inst.report(observability.Fact{
		Kind:  observability.KindCorrelation,
		Phase: observability.PhaseKeyAssociated,
		Details: map[string]string{
			observability.AttrCorrelationKey:   name,
			observability.AttrCorrelationValue: value,
		},
	})

	return true
}

// values returns a snapshot of the instance's conversation key values (ADR-016,
// §2.4) and of the keys of its waiting iterations (ADR-006, §2.9.3): the keys its
// in-instance message receivers subscribe on so a follow-up message routes to this
// instance. An instance with neither returns nil (a wildcard subscription). Taken
// under c.m — forked tracks run on concurrent goroutines.
func (c *correlator) values() []string {
	vals := c.conversation()

	c.m.Lock()
	defer c.m.Unlock()

	// each waiting iteration is reachable by its own key.
	for _, v := range c.iterKeys {
		vals = append(vals, v)
	}

	return vals
}

// conversation returns the values of the conversation keys, without those of the
// iterations.
func (c *correlator) conversation() []string {
	c.m.Lock()
	defer c.m.Unlock()

	if len(c.keys) == 0 {
		return nil
	}

	vals := make([]string, 0, len(c.keys))
	for _, v := range c.keys {
		vals = append(vals, v)
	}

	return vals
}

// declaredKey returns the correlation key that the process declares under the name,
// or nil.
func (c *correlator) declaredKey(name string) *bpmncommon.CorrelationKey {
	for _, key := range c.inst.s.CorrelationKeys {
		if key.Name == name {
			return key
		}
	}

	return nil
}

// deriveNamed derives the NAMED declared correlation key's value from a
// received message's payload (ADR-006, §2.9.3) — the envelope side of the
// iteration-correlation match. false when it can't be derived.
func (c *correlator) deriveNamed(
	ctx context.Context,
	eDef flow.EventDefinition,
	keyName string,
) (string, bool) {
	v, ok, err := MessageKey(
		ctx, c.inst.ExpressionEngine(), c.declaredKey(keyName), eDef)

	return v, ok && err == nil
}

// MessageKey derives the value of key from the payload of the message that eDef
// brings. It reports false for a definition that brings no message and for a message
// without the key.
func MessageKey(
	ctx context.Context,
	eng expression.Engine,
	key *bpmncommon.CorrelationKey,
	eDef flow.EventDefinition,
) (string, bool, error) {
	mr, ok := eDef.(interface {
		Message() *bpmncommon.Message
	})
	if !ok {
		return "", false, nil
	}

	var payload any
	if items := eDef.GetItemsList(); len(items) != 0 {
		payload = items[0].Structure().Get(ctx)
	}

	return msgflow.DeriveKey(ctx, eng, key, mr.Message(), payload)
}

// The Instance is the hub-facing event processor for Message catches.
var _ eventproc.EventProcessor = (*Instance)(nil)

// ProcessEvent (eventproc.EventProcessor) is the hub-facing entry for a Message catch: the
// Instance is the registered processor, because message correlation state is instance-owned
// (an iterated activity registers its decorator instead: ADR-006, §2.9.5).
// It does NOT touch track state — it emits the fired event to its own loop carrying NO
// track; the loop resolves the parked track via its msgEDef→track index and runs
// validateAndAssociate before dispatch. Returns once enqueued, not once applied.
func (inst *Instance) ProcessEvent(
	_ context.Context,
	eDef flow.EventDefinition,
) error {
	if eDef == nil {
		return errs.New(
			errs.M("Instance.ProcessEvent: a nil EventDefinition isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed, errs.InvalidParameter))
	}

	// track == nil marks the Message branch — the loop resolves the target via msgIdx.
	inst.emit(trackEvent{kind: evDeliver, eDef: eDef})

	return nil
}

// CorrelationKeys returns the conversation key values this instance has established
// (ADR-016, §2.4) and the keys of its waiting iterations (ADR-006, §2.9.3). The message
// waiter reads it structurally (the "declared filter") to subscribe this receiver keyed to
// its conversation; an instance with no keys of either kind yields none, leaving a wildcard
// subscription. The Instance owns them as it is the message processor — only the message
// path is keyed.
func (inst *Instance) CorrelationKeys() []string {
	return inst.corr.values()
}

// validateAndAssociate applies the conversation-token rules on a received
// message (ADR-016, §2.4). It derives every declared conversation key from the
// message payload, passing over the keys of iterations (ADR-006, §2.9.3), and works
// in two passes: first it checks for a mismatch — a key this
// instance already holds whose derived value differs — and, if any, reports
// mismatch=true and associates nothing (the message isn't for this conversation,
// so the caller rejects it); otherwise it associates each not-yet-held value
// (lazy secondary-key initialization), extending currently-parked receivers so
// the conversation becomes reachable by the new key, and reports mismatch=false.
func (c *correlator) validateAndAssociate(
	ctx context.Context,
	eDef flow.EventDefinition,
) (mismatch bool) {
	keys := c.inst.s.CorrelationKeys
	if len(keys) == 0 {
		return false
	}

	mr, ok := eDef.(interface {
		Message() *bpmncommon.Message
	})
	if !ok {
		return false
	}

	msg := mr.Message()

	var payload any
	if items := eDef.GetItemsList(); len(items) != 0 {
		payload = items[0].Structure().Get(ctx)
	}

	derived := make(map[string]string, len(keys))

	for _, key := range keys {
		// an iteration-granular key is not a conversation key (ADR-006,
		// §2.9.3): N iterations of one instance legitimately hold N
		// values of it, so the conversation gate neither associates nor
		// mismatches on it — the loop's subscription match routes it.
		// Known from the model, because a message may come before any
		// track of a rebuilt instance waits. A record of an older engine
		// may hold a value under such a name: it is passed over too.
		if slices.Contains(c.inst.s.IterationKeys, key.Name) {
			continue
		}

		v, ok, err := msgflow.DeriveKey(
			ctx, c.inst.ExpressionEngine(), key, msg, payload)
		if err != nil {
			c.inst.Logger().Warn("conversation key derivation failed",
				observability.AttrInstanceID, c.inst.ID(), observability.AttrCorrelationKey, key.Name,
				observability.AttrError, err.Error())

			continue
		}

		if !ok {
			continue
		}

		if held, isHeld := c.held(key.Name); isHeld && held != v {
			// The message belongs to a different conversation — dropped. The producer
			// echoes this at Debug.
			c.inst.report(observability.Fact{
				Kind:  observability.KindCorrelation,
				Phase: observability.PhaseMismatched,
				Details: map[string]string{
					observability.AttrCorrelationKey:   key.Name,
					observability.AttrCorrelationValue: v,
				},
			})

			return true
		}

		derived[key.Name] = v
	}

	for name, v := range derived {
		if c.associate(name, v) {
			c.extendReceivers(v)
		}
	}

	// The message correlated to this instance's conversation (no mismatch, at
	// least one declared key derived): announce Matched.
	if len(derived) != 0 {
		c.inst.report(observability.Fact{
			Kind:    observability.KindCorrelation,
			Phase:   observability.PhaseMatched,
			Details: map[string]string{observability.AttrEventDefinitionID: eDef.ID()},
		})
	}

	return false
}

// held returns the value held for the named conversation key and whether it is
// held. Read under c.m — forked tracks run concurrently.
func (c *correlator) held(name string) (string, bool) {
	c.m.Lock()
	defer c.m.Unlock()

	v, ok := c.keys[name]

	return v, ok
}

// extendReceivers adds a newly-learned correlation value to every in-instance
// message receiver's broker subscription (ADR-016, §2.4), so a follow-up
// carrying it routes here. It reaches the EventHub's optional AddEventKey
// capability structurally (no interface change). A receiver that isn't parked
// yet has no waiter — a benign no-op; it picks the value up from the grown
// key-set when it registers.
//
// A wait that the engine holds names the keys that it was armed with, so it learns the new
// one first: the hub doesn't take a key that nobody names.
func (c *correlator) extendReceivers(value string) {
	c.extendHolds(value)

	adder, ok := c.inst.parentEventProducer.(keyAdder)
	if !ok {
		return
	}

	for _, n := range c.inst.s.Nodes {
		c.extendNode(n, adder, value)
	}
}

// catchUp adds the keys that the conversation has learned while a hold for d was made with
// the keys known: extendReceivers couldn't find it yet.
func (c *correlator) catchUp(d flow.EventDefinition, known []string) {
	for _, v := range c.conversation() {
		if slices.Contains(known, v) {
			continue
		}

		c.extendHolds(v)

		if adder, ok := c.inst.parentEventProducer.(keyAdder); ok {
			c.addKey(adder, d, v)
		}
	}
}

// extendHolds adds a key to the holds of the instance's messages.
func (c *correlator) extendHolds(value string) {
	if h, ok := c.inst.waitHolders.(interface {
		ExtendHolds(instanceID, key string)
	}); ok {
		h.ExtendHolds(c.inst.ID(), value)
	}
}

// keyAdder is the hub's capability to extend the subscription of a message.
type keyAdder interface {
	AddEventKey(eDefID, key string) error
}

// addKey extends the subscription for d. It is best-effort (ADR-022, §2.3, item 2): it does
// nothing for a receiver that isn't parked yet, and a real failure is degradation, logged
// with its error, and the flow goes on.
func (c *correlator) addKey(adder keyAdder, d flow.EventDefinition, value string) {
	if err := adder.AddEventKey(d.ID(), value); err != nil {
		c.inst.Logger().Debug("extend receiver subscription failed",
			observability.AttrInstanceID, c.inst.ID(),
			observability.AttrEventDefinitionID, d.ID(),
			observability.AttrError, err.Error())
	}
}

// extendNode extends one node's message subscriptions and DESCENDS into a
// composite's inner nodes: a message catch inside a Sub-Process body — a
// parallel-MI iteration's catch being the canonical case — is a receiver too,
// which a flat top-level walk would silently miss.
func (c *correlator) extendNode(
	n flow.Node,
	adder keyAdder,
	value string,
) {
	if en, ok := n.(flow.EventNode); ok {
		for _, d := range en.Definitions() {
			if d.Type() != flow.TriggerMessage {
				continue
			}

			c.addKey(adder, d, value)
		}
	}

	if inner, ok := n.(interface{ Nodes() []flow.Node }); ok {
		for _, in := range inner.Nodes() {
			c.extendNode(in, adder, value)
		}
	}
}

// snapshotKeys copies the conversation key-set for the checkpoint (ADR-033,
// §2.1, item 5); nil when no key is associated yet.
func (c *correlator) snapshotKeys() map[string]string {
	c.m.Lock()
	defer c.m.Unlock()

	if len(c.keys) == 0 {
		return nil
	}

	out := make(map[string]string, len(c.keys))
	for k, v := range c.keys {
		out[k] = v
	}

	return out
}

// restoreKeys adopts a checkpoint's recorded conversation key-set.
func (c *correlator) restoreKeys(keys map[string]string) {
	if len(keys) == 0 {
		return
	}

	c.m.Lock()
	defer c.m.Unlock()

	for k, v := range keys {
		c.keys[k] = v
	}
}
