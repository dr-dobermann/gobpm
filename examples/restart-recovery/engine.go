package main

import (
	"context"
	"fmt"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

const (
	// group lets the engines recover each other's instances: without it, each engine
	// is a group of its own.
	group = "shipping"

	// lease is how long an instance stays with an engine that has crashed.
	lease = 500 * time.Millisecond
)

// startEngine runs an engine over the store with the process of the example registered,
// and returns the key of the process.
func startEngine(
	name string, repo repository.Repository, deadline time.Time,
) (*thresher.Thresher, string, context.CancelFunc, error) {
	e, err := thresher.New(name,
		thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
		thresher.WithRepository(repo),
		thresher.WithEngineGroup(group),
		thresher.WithLeaseTTL(lease))
	if err != nil {
		return nil, "", nil, fmt.Errorf("%s: %w", name, err)
	}

	proc, err := buildProcess(name, deadline)
	if err != nil {
		return nil, "", nil, err
	}

	if _, err = e.RegisterProcess(proc); err != nil {
		return nil, "", nil, fmt.Errorf("%s register: %w", name, err)
	}

	ctx, stop := context.WithCancel(context.Background())

	if err = e.Run(ctx); err != nil {
		stop()

		return nil, "", nil, fmt.Errorf("%s run: %w", name, err)
	}

	return e, proc.ID(), stop, nil
}
