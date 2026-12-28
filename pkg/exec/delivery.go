package exec

import "github.com/dr-dobermann/gobpm/pkg/model/flow"

// DeliveryCarrier is the optional capability of a runtime environment to tell a node
// what was delivered to the execution that runs it: the answer to a human task, the
// report of a worker, the outcome of a called process.
//
// A node is shared by all executions of its instance, so it keeps no delivery itself
// (ADR-006, §2.9.1).
type DeliveryCarrier interface {
	// Delivery returns the definition that this execution has received, nil if it has
	// received none.
	Delivery() flow.EventDefinition
}
