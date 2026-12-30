package instance

import (
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// codeCatch says how an event catches an Error or an Escalation by its code.
type codeCatch uint8

const (
	catchesNothing codeCatch = iota
	// catchesAny is an event without a code. A matching code on the same level wins over
	// it (ADR-006, §2.6).
	catchesAny
	catchesCode
)

// codeOf reads the code of a definition of one kind, and reports false for another kind.
type codeOf func(def flow.EventDefinition) (string, bool)

// errorCodeOf is the codeOf of Error events.
func errorCodeOf(def flow.EventDefinition) (string, bool) {
	eed, ok := def.(*events.ErrorEventDefinition)
	if !ok {
		return "", false
	}

	return eed.ErrorCode(), true
}

// escalationCodeOf is the codeOf of Escalation events.
func escalationCodeOf(def flow.EventDefinition) (string, bool) {
	eed, ok := def.(*events.EscalationEventDefinition)
	if !ok {
		return "", false
	}

	return eed.Escalation().Code(), true
}

// catches tells how a definition catches what was thrown with the code.
func catches(def flow.EventDefinition, of codeOf, code string) codeCatch {
	own, ok := of(def)

	switch {
	case !ok:
		return catchesNothing
	case own == code:
		return catchesCode
	case own == "":
		return catchesAny
	default:
		return catchesNothing
	}
}

// handlerFor returns the handler of one scope that catches the code, or nil.
func handlerFor(ww []*scopeHandlerWatch, of codeOf, code string) *scopeHandlerWatch {
	var found *scopeHandlerWatch

	best := catchesNothing

	for _, w := range ww {
		if c := catches(w.def, of, code); c > best {
			found, best = w, c
		}
	}

	return found
}

// boundaryFor returns the boundary event of the node that catches the code, or nil. The
// boundary of the throwing activity and the walk up the scopes use it.
func boundaryFor(node flow.Node, of codeOf, code string) flow.BoundaryEvent {
	host, ok := node.(boundaryHoster)
	if !ok {
		return nil
	}

	var found flow.BoundaryEvent

	best := catchesNothing

	for _, bev := range host.BoundaryEvents() {
		for _, d := range bev.Definitions() {
			if c := catches(d, of, code); c > best {
				found, best = bev, c
			}
		}
	}

	return found
}
