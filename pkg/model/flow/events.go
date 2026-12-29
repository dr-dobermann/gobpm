package flow

import (
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
)

// EventClass represents different classes of BPMN events.
type EventClass string

const (
	// StartEventClass represents a BPMN start event class.
	StartEventClass EventClass = "Start"
	// IntermediateEventClass represents a BPMN intermediate event class.
	IntermediateEventClass EventClass = "Intermediate"
	// EndEventClass represents a BPMN end event class.
	EndEventClass EventClass = "End"
	// BoundaryEventClass represents a BPMN boundary event class — a catch event
	// attached to an activity's execution window (ADR-018, §2.1).
	BoundaryEventClass EventClass = "Boundary"
)

// EventTrigger represents different types of BPMN event triggers.
type EventTrigger string

// Multiple and ParallelMultiple have no direct trigger since they are
// calculated based on event definitions.
// As well, None trigger also isn't existed since it appears with empty
// Definitions list.
const (
	// Common Start and End events triggers
	// TriggerNone    Trigger = "None"
	TriggerMessage EventTrigger = "Message"
	TriggerSignal  EventTrigger = "Signal"
	// TriggerMultiple Trigger = "Multiple"

	// Only Start events triggers
	TriggerTimer       EventTrigger = "Timer"
	TriggerConditional EventTrigger = "Conditional"
	// TriggerParallelMultiple Trigger = "ParallelMultiple"

	// Only End events triggers
	TriggerError        EventTrigger = "Error"
	TriggerEscalation   EventTrigger = "Escalation"
	TriggerCancel       EventTrigger = "Cancel"
	TriggerCompensation EventTrigger = "Compensation"
	TriggerTerminate    EventTrigger = "Terminate"

	// Only Intermediate events triggers
	TriggerLink EventTrigger = "Link"
)

// EventDefinition represents a BPMN event definition interface.
type EventDefinition interface {
	foundation.Identifyer
	foundation.Documentator

	// Type returns the trigger of the event definition.
	Type() EventTrigger

	// If EventDefinition isn't based on any data.ItemDefinition, empty list
	// will be returned.
	GetItemsList() []*data.ItemDefinition
}

// EventDefCloner implemented by EventDefinitions, related to data.ItemDefinition
// for cloning EventDefinition with concrete ItemDefinition
type EventDefCloner interface {
	EventDefinition

	// CloneEventDefinition clones EventDefinition with dedicated data.ItemDefinition
	// list.
	CloneEventDefinition(data []data.Data) (EventDefinition, error)
}

// BoundaryEvent is an interface for boundary events.
type BoundaryEvent interface {
	EventNode

	// BoundTo attaches the boundary event to the ActivityNode it guards.
	BoundTo(ActivityNode) error

	// AttachedTo returns the activity the boundary event guards (nil until
	// BoundTo succeeds).
	AttachedTo() ActivityNode

	// CancelActivity reports whether the boundary interrupts its host
	// (interrupting) or fires in parallel (non-interrupting).
	CancelActivity() bool
}

// EventNode represents a BPMN event node interface.
type EventNode interface {
	Node

	// Definitions returns a list of the EventNode's event definitions.
	Definitions() []EventDefinition

	// EventClass returns the class of the Event (Start, Intermediate or End).
	EventClass() EventClass
}
