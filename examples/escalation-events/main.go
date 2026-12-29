// Command escalation-events demonstrates Escalation events (ADR-023, §2.6): a
// non-critical signal a sub-process raises to hand a business condition to an
// enclosing handler, without faulting the instance.
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	fmt.Print(`
  escalation-events:
    start → [review-order] ─────────────────────> end-approved
                 (raise OVER_BUDGET, Escalation End Event)
                 ╳ (escalation boundary OVER_BUDGET, interrupting)
                 └─> [notify-manager] ──────────> end-escalated

`)

	if err := data.CreateDefaultStates(); err != nil {
		return fmt.Errorf("init data states: %w", err)
	}

	engine, err := thresher.New("escalation-events-engine")
	if err != nil {
		return fmt.Errorf("create engine: %w", err)
	}

	// Records which tasks ran, so the escalation routing is checked.
	ran := newPathSet()

	proc, err := buildProcess(ran)
	if err != nil {
		return fmt.Errorf("build process: %w", err)
	}

	if _, err = engine.RegisterProcess(proc); err != nil {
		return fmt.Errorf("register process: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err = engine.Run(ctx); err != nil {
		return fmt.Errorf("run engine: %w", err)
	}

	h, err := engine.StartLatest(proc.ID())
	if err != nil {
		return fmt.Errorf("start process: %w", err)
	}

	state, err := h.WaitCompletion(ctx)
	if err != nil {
		return fmt.Errorf("waiting for completion: %w", err)
	}

	// notify-manager sits on the boundary's exception flow and is reachable
	// ONLY through it, so its having run is what proves the escalation was
	// caught. A sub-process that swallowed the escalation would take the
	// normal flow to end-approved and still complete the process.
	if err := ran.check([]string{"notify-manager"}, nil); err != nil {
		return fmt.Errorf("escalation routing: %w", err)
	}

	fmt.Printf("\n✓ escalation-events completed (%s): review-order raised a "+
		"non-critical OVER_BUDGET escalation; the interrupting boundary caught "+
		"it by code and routed to notify-manager (end-escalated)\n", state)

	return nil
}
