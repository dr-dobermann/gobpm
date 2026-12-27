package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// link is the way of one engine to the shared store. Both engines of the example live in
// one OS process, so a crash is shown by cutting the link: nothing of the engine reaches
// the store any more, its lease isn't renewed, and no end is recorded.
type link struct {
	repository.Repository
	cut atomic.Bool
}

var errCrashed = errors.New("the engine has crashed")

func (l *link) Save(ctx context.Context, rec repository.InstanceRecord) error {
	if l.cut.Load() {
		return errCrashed
	}

	return l.Repository.Save(ctx, rec)
}

func (l *link) Load(
	ctx context.Context, id string,
) (repository.InstanceRecord, bool, error) {
	if l.cut.Load() {
		return repository.InstanceRecord{}, false, errCrashed
	}

	return l.Repository.Load(ctx, id)
}

// crashParked runs an instance on engine-1 until it waits for its timer, and cuts the
// engine off from the store.
func crashParked(toStore *link, deadline time.Time) (string, error) {
	// engine-1 lives on in this OS process, as nothing else can fire its copy of
	// the timer, so it isn't stopped here
	e1, key, _, err := startEngine("engine-1", toStore, deadline)
	if err != nil {
		return "", err
	}

	h, err := e1.StartLatest(key)
	if err != nil {
		return "", fmt.Errorf("engine-1 start: %w", err)
	}

	fmt.Printf("  engine-1: instance %s parked on the timer, "+
		"checkpointed\n", h.ID())

	time.Sleep(lease + lease/2) // longer than the lease: the engine renews it

	toStore.cut.Store(true)
	fmt.Print("  engine-1: 💥 crashed (no graceful shutdown — the " +
		"record stays Active)\n\n")

	return h.ID(), nil
}
