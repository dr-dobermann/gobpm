// Package msgflow holds the message-flow choreography shared by the BPMN nodes
// that send and receive messages (ADR-014). It bridges a node's
// bpmncommon.Message to the engine's MessageBroker without coupling the node to
// the broker's wire shape: SendTask uses Send, and the throw message events use
// SendResolved. It imports only public packages, so pkg/model nodes can call it
// without reaching into internal.
package msgflow

// errorClass identifies errors raised by the message-flow choreography.
const errorClass = "MSGFLOW_ERRORS"
