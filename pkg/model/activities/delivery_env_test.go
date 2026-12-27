package activities_test

import (
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// deliveredEnv is a runtime environment that carries what was delivered to the
// execution, as the engine's own does (ADR-006, §2.9.1).
type deliveredEnv struct {
	renv.RuntimeEnvironment
	eDef flow.EventDefinition
}

func (e *deliveredEnv) Delivery() flow.EventDefinition { return e.eDef }

// withDelivery adds a delivery to re; a nil eDef stands for "nothing was delivered".
func withDelivery(
	re renv.RuntimeEnvironment, eDef flow.EventDefinition,
) *deliveredEnv {
	return &deliveredEnv{RuntimeEnvironment: re, eDef: eDef}
}
