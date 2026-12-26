package msgflow

import (
	"context"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// conversationKeyRecorder is the optional runtime capability that records a
// derived correlation key on the sending instance (SRD-017 FR-1). The
// in-instance RuntimeEnvironment implements it (via the Instance); mocks and
// other runtimes do not, so Send silently skips recording for them.
type conversationKeyRecorder interface {
	AssociateConversationKey(name, value string)
}

// Send binds msg's item from the execution scope (service.BindInput) and
// publishes it to the runtime's MessageBroker as an Envelope keyed by the
// message name (ADR-014 v.1 §2.6). When key is non-nil, Send derives the
// composite correlation key from the payload (ADR-016 v.1 §2.2) and stamps it
// onto the Envelope so a keyed consumer can correlate; an underivable key is
// left empty (name-match only). A message that carries no item is published
// with a nil payload. Send is the producer choreography shared by SendTask and
// the throw message event; it names the BPMN intent and hides the broker hop.
func Send(
	ctx context.Context,
	re renv.RuntimeEnvironment,
	msg *bpmncommon.Message,
	key *bpmncommon.CorrelationKey,
) error {
	if re == nil {
		return errs.New(
			errs.M("msgflow.Send: a nil RuntimeEnvironment isn't allowed"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	if msg == nil {
		return errs.New(
			errs.M("msgflow.Send: a nil Message isn't allowed"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	item, err := service.BindInput(ctx, re, msg)
	if err != nil {
		return errs.New(
			errs.M("msgflow.Send: couldn't bind message %q", msg.Name()),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	var payload any
	if item != nil {
		payload = payloadOf(ctx, item.Structure())
	}

	return publish(ctx, re, msg, key, payload)
}

// SendResolved is Send for a throw event (SRD-094 FR-2): the payload is
// what the execution resolves for the message item — the data input an
// association filled (frame-first), else the scope datum of that id — and,
// when there is nothing Ready to bind, the message's own item value: the
// message is "sent without payload data" (§10.4.1 p216, the engine's
// reading for a throw) rather than the throw failing. A message that
// carries no item is published with a nil payload.
func SendResolved(
	ctx context.Context,
	re renv.RuntimeEnvironment,
	msg *bpmncommon.Message,
	key *bpmncommon.CorrelationKey,
) error {
	if re == nil {
		return errs.New(
			errs.M("msgflow.SendResolved: a nil RuntimeEnvironment isn't allowed"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	if msg == nil {
		return errs.New(
			errs.M("msgflow.SendResolved: a nil Message isn't allowed"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	var payload any

	if item := msg.Item(); item != nil {
		payload = payloadOf(ctx, item.Structure())

		if d, err := re.GetDataByID(item.ID()); err == nil &&
			d.State().Name() == data.ReadyDataState.Name() {
			payload = payloadOf(ctx, d.Value())
		}
	}

	return publish(ctx, re, msg, key, payload)
}

// payloadOf takes the whole value for a message. It is taken from a clone: a
// message leaves the instance, so it shares nothing that a path can reach with the
// instance's data. A raw Go map or slice in a Variable is one scalar for a path, and
// it goes as Go assigns it.
func payloadOf(ctx context.Context, v data.Value) any {
	return v.Clone().Get(ctx)
}

// publish derives the correlation key and hands the envelope to the broker
// — the half of the send that does not depend on where the payload came
// from.
func publish(
	ctx context.Context,
	re renv.RuntimeEnvironment,
	msg *bpmncommon.Message,
	key *bpmncommon.CorrelationKey,
	payload any,
) error {
	var corrKey string
	if key != nil {
		// An underivable key (ok=false) stays empty — name-match only — rather
		// than failing the send.
		if k, ok, derr := DeriveKey(
			ctx, re.ExpressionEngine(), key, msg, payload); derr != nil {
			return errs.New(
				errs.M("msgflow.Send: correlation key derivation failed for %q",
					msg.Name()),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(derr))
		} else if ok {
			corrKey = k

			// Record the derived key on the sending instance so this
			// conversation is reachable by it (SRD-017 FR-1, first-keyed-send
			// initialization). The capability is optional — only the in-instance
			// runtime implements it; other runtimes skip recording.
			if r, recOK := re.(conversationKeyRecorder); recOK {
				r.AssociateConversationKey(key.Name, corrKey)
			}
		}
	}

	if err := re.MessageBroker().Publish(ctx, messaging.Envelope{
		Name:           msg.Name(),
		Payload:        payload,
		CorrelationKey: corrKey,
	}); err != nil {
		return errs.New(
			errs.M("msgflow.Send: broker rejected message %q", msg.Name()),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	return nil
}
