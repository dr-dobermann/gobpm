// Command event-based-parallel-start demonstrates a process started by an
// event gateway (ADR-005, §2.12.3 and §2.12.4): two correlated messages
// instantiate one instance through a parallel instantiating Event-Based
// gateway that has neither an incoming flow nor a start event.
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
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
  event-based-parallel-start:
    (parallel instantiate gate) ─┬→ catch(order placed)     → record-order   → end
                                 └→ catch(payment received) → record-payment → end

    The gate has no start event: the FIRST message (correlated by order id)
    creates the instance, the other re-arms to it, and it completes on BOTH.

`)
	if err := data.CreateDefaultStates(); err != nil {
		return fmt.Errorf("init data states: %w", err)
	}

	broker := membroker.New()

	engine, err := thresher.New("order-fulfillment-engine",
		thresher.WithMessageBroker(broker))
	if err != nil {
		return fmt.Errorf("create engine: %w", err)
	}

	// Records which tasks ran, so the routing claim can be checked.
	ran := newPathSet()

	proc, err := buildProcess(ran)
	if err != nil {
		return fmt.Errorf("build process: %w", err)
	}

	if _, err := engine.RegisterProcess(proc); err != nil {
		return fmt.Errorf("register process: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := engine.Run(ctx); err != nil {
		return fmt.Errorf("run engine: %w", err)
	}

	return fulfill(ctx, engine, broker, ran)
}
