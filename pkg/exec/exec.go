// Package exec holds the public node-execution contracts (ADR-012): the node
// executor that a model element implements, and the data-binding consumer/producer +
// Frame surface. The implementations (the instance's runtime environment, the
// data-plane Frame) live in internal/*; pkg/model depends only on these interfaces.
package exec

import (
	"context"

	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// NodeExecutor runs a single node and returns its valid outgoing sequence
// flows on success or an error on failure.
type NodeExecutor interface {
	Exec(
		ctx context.Context,
		re renv.RuntimeEnvironment,
	) ([]*flow.SequenceFlow, error)
}
