// Package bpmn is the batteries-included BPMN 2.0 XML converter for the
// github.com/dr-dobermann/gobpm/pkg/convert seam. Import covers the whole
// execution-conformance element set (ADR-024, §2.9); export covers the executable core
// (ADR-024, §2.6), which maps to the gobpm model as:
//
//	<bpmn:process>                                  process.New (id via foundation.WithID)
//	<bpmn:startEvent> / <bpmn:endEvent> (none)      events.NewStartEvent / NewEndEvent
//	<bpmn:task> / <bpmn:manualTask>                 activities.NewManualTask
//	<bpmn:userTask>                                 activities.NewUserTask
//	<bpmn:serviceTask> (+ operationRef)             activities.NewServiceTask
//	  <bpmn:interface>/<bpmn:operation>             service.NewOperation (catalog stub)
//	<bpmn:sequenceFlow> (+ conditionExpression)     flow.Link (+ flow.WithCondition)
//	<bpmn:exclusiveGateway> (+ default)             gateways.NewExclusiveGateway
//	<bpmn:parallelGateway>                          gateways.NewParallelGateway
//
// The package has no exported surface beyond its init() self-registration: consumers use
// the convert façade and blank-import this package to turn BPMN on (ADR-024, §2.3):
//
//	import _ "github.com/dr-dobermann/gobpm/pkg/convert/bpmn"
//
// Import uses a namespace-aware xml.Decoder token stream (ADR-024, §2.7):
// diagram-interchange and other unrecognized foreign-namespace subtrees (bpmndi:*, dc:*,
// di:*) are skipped silently. Constructs of the recognized Camunda dialect that the
// model cannot hold are reported (ADR-024, §2.14), and documentation is kept. An
// in-BPMN-namespace *flow element* the converter does not map yields
// *convert.UnsupportedElementError with the BPMN section when known. Export marshals
// typed XML structs through xml.Encoder and emits no Diagram Interchange; the export
// walk checks ctx between elements.
//
// Import is semantic, not byte-lossless (ADR-024, §2.8): ids, node kinds, flows,
// conditions, gateway directions and defaults survive an import → export → re-import
// round-trip; whitespace, attribute order and the <bpmn:task> vs <bpmn:manualTask>
// spelling do not.
//
// One model-level workaround: gobpm's UserTask requires at least one output resource
// parameter, so an imported <bpmn:userTask> gets a synthesized optional placeholder
// output (see nodeBuilders); it is not BPMN content and is not written back on export.
//
// serviceTask: import resolves operationRef against the definitions-level
// interface/operation catalog into a service.Operation with matching id/name and a nil
// Implementor (the converter is not an execution engine, and nothing binds an
// implementor to the imported operation later, so it cannot run in process, ADR-024,
// §2.9). Export writes <serviceTask> with operationRef and the interface catalog, read
// from ServiceTask.Operation() (structural operationCarrier).
package bpmn
