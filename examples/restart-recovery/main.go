// Command restart-recovery demonstrates instance checkpoints and restart
// recovery (ADR-033, §2.8): engine-1 parks an instance on a timer and
// "crashes" (it is cut off from the store, so nothing renews its lease and no
// end is recorded); engine-2, sharing the SAME repository, claims the expired
// lease, restores the instance at the RECORDED deadline and finishes the
// process. One OS process, two engines, one store — the same trace a real
// restart follows.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	fmt.Print(`
  restart-recovery (one store, two engines):
    engine-1: start → park on timer → checkpoint → "crash" (cut off)
    engine-2: claim expired lease → restore at the RECORDED deadline
              → timer fires → complete

`)

	repo := memrepo.New() // the shared state of record

	deadline := time.Now().Add(3 * time.Second)

	id, err := crashParked(&link{Repository: repo}, deadline)
	if err != nil {
		return err
	}

	time.Sleep(lease + lease/2) // the lease expires; nobody renews it now

	// engine-2 has the same store and the same registered process. Its start
	// recovers the instances that nobody runs.
	_, _, stop, err := startEngine("engine-2", repo, deadline)
	if err != nil {
		return err
	}
	defer stop()

	fmt.Println("  engine-2: recovered the instance from the checkpoint")

	return awaitEnd(repo, id)
}

// awaitEnd waits until the store says that engine-2 has finished the instance.
func awaitEnd(repo repository.Repository, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for {
		rec, ok, err := repo.Load(ctx, id)
		if err != nil {
			return err
		}

		if ok && rec.Status.IsTerminal() {
			if rec.Lease.Owner != "engine-2" {
				return fmt.Errorf("the record belongs to %q", rec.Lease.Owner)
			}

			fmt.Printf("\n✓ restart-recovery completed: the record is "+
				"terminal and owned by %q.\n  (Both engines printed the "+
				"effect — effects are at-least-once; only the recovering "+
				"engine's STATE is in the store.)\n", rec.Lease.Owner)

			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("the recovered instance never completed")
		case <-time.After(50 * time.Millisecond):
		}
	}
}
