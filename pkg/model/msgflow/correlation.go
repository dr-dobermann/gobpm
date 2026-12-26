package msgflow

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/expression"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// keySeparator joins the partial keys of a composite CorrelationKey into the
// single string carried by Envelope.CorrelationKey. It is opaque to the broker
// (which only compares keys for equality), so any value that can't appear
// inside a partial key works.
const keySeparator = "\x1f"

// payloadSource exposes a message payload as a data.Source so a
// CorrelationPropertyRetrievalExpression.MessagePath can read it. The payload is
// reconstructed as a single Ready datum keyed by the message item's id (the same
// shape Send publishes and the MessageWaiter rebuilds on fire), addressable by
// that id.
type payloadSource struct {
	datum data.Data
	name  string
}

// Find returns the payload datum when name addresses it.
func (s payloadSource) Find(_ context.Context, name string) (data.Data, error) {
	if name == s.name {
		return s.datum, nil
	}

	return nil, errs.New(
		errs.M("correlation payload source: %q isn't found", name),
		errs.C(errorClass, errs.ObjectNotFound),
		errs.D("requested", name),
		errs.D("available", s.name))
}

// DeriveKey composes the composite correlation key for msg's payload from key's
// CorrelationProperties (SRD-015 §4.5, BPMN §8.4.2): each property's retrieval
// expression for msg is evaluated over a payload-backed source and the results
// are joined. ok is false when the key cannot be fully populated — a property
// has no retrieval expression for msg, or one yields no value — because an
// unpopulated composite key must never match (all partial keys are required).
// No payload values are logged (NFR-1).
func DeriveKey(
	ctx context.Context,
	eng expression.Engine,
	key *bpmncommon.CorrelationKey,
	msg *bpmncommon.Message,
	payload any,
) (string, bool, error) {
	if eng == nil || key == nil || msg == nil {
		return "", false, errs.New(
			errs.M("DeriveKey: engine, key and message are all required"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	item := msg.Item()
	if item == nil {
		return "", false, errs.New(
			errs.M("DeriveKey: message %q has no item to read", msg.Name()),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	datum, err := data.ReadyValueParameter(item.ID(),
		values.NewVariable(payload), foundation.WithID(item.ID()))
	if err != nil {
		return "", false, deriveErr(item.ID(), err)
	}

	src := payloadSource{
		name:  item.ID(),
		datum: datum,
	}

	parts := make([]string, 0, len(key.Properties))
	for i := range key.Properties {
		expr := retrievalExprFor(key.Properties[i], msg)
		if expr == nil {
			return "", false, nil
		}

		val, err := eng.Evaluate(ctx, expr.MessagePath, src)
		if err != nil {
			return "", false, errs.New(
				errs.M("DeriveKey: property %q evaluation failed",
					key.Properties[i].Name),
				errs.C(errorClass, errs.OperationFailed),
				errs.E(err))
		}

		part, ok := KeyPart(ctx, val)
		if !ok {
			return "", false, nil
		}

		parts = append(parts, part)
	}

	return strings.Join(parts, keySeparator), true, nil
}

// noKeyPart are the kinds of a payload that can't tell one key from another: a
// pointer prints as its address, and an empty map as every other empty one.
var noKeyPart = map[reflect.Kind]bool{
	reflect.Pointer: true,
	reflect.Map:     true,
	reflect.Slice:   true,
	reflect.Chan:    true,
	reflect.Func:    true,
}

// KeyPart returns the text of v as a part of a correlation key. It is false if v can't
// be one: a nil value, a list, a record or a map, or a payload that is nil, a
// pointer, a raw Go slice or map. An absent payload, such as an unset optional field,
// thus fails the correlation and doesn't stamp a "<nil>" part (ADR-016 v.1).
func KeyPart(ctx context.Context, v data.Value) (string, bool) {
	if data.IsNil(v) || data.IsComposite(v) {
		return "", false
	}

	raw := v.Get(ctx)
	if raw == nil || noKeyPart[reflect.TypeOf(raw).Kind()] {
		return "", false
	}

	return fmt.Sprint(raw), true
}

// MissingKeyProperties reports which of key's properties declare no retrieval
// expression for msg — the properties DeriveKey could never populate from that
// message. An empty result means msg covers the key (BPMN §10.6.6: gateway-arm
// messages MUST share the same correlation information); it is the static
// registration-time counterpart of DeriveKey's runtime ok=false (SRD-033). A
// nil key has nothing to cover (nil result); a nil msg can populate nothing, so
// every property is missing.
func MissingKeyProperties(
	key *bpmncommon.CorrelationKey,
	msg *bpmncommon.Message,
) []string {
	if key == nil {
		return nil
	}

	var missing []string

	for i := range key.Properties {
		if msg == nil || retrievalExprFor(key.Properties[i], msg) == nil {
			missing = append(missing, key.Properties[i].Name)
		}
	}

	return missing
}

// deriveErr classifies a DeriveKey payload datum build failure (FIX-026).
func deriveErr(itemID string, err error) error {
	return errs.New(
		errs.M("DeriveKey: couldn't build payload datum"),
		errs.C(errorClass, errs.OperationFailed),
		errs.E(err),
		errs.D(observability.AttrItemID, itemID))
}

// retrievalExprFor returns prop's retrieval expression whose MessageRef matches
// msg (by name), or nil when prop declares none for msg.
func retrievalExprFor(
	prop bpmncommon.CorrelationProperty,
	msg *bpmncommon.Message,
) *bpmncommon.CorrelationPropertyRetrievalExpression {
	for i := range prop.Expressions {
		e := &prop.Expressions[i]
		if e.MessageRef != nil && e.MessageRef.Name() == msg.Name() {
			return e
		}
	}

	return nil
}
