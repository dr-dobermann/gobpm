package thresher

import (
	"github.com/dr-dobermann/gobpm/pkg/errs"
)

// DeadlockPolicy says what becomes of an instance in a deadlock: every token waits at a
// join, and no event can end that (ADR-005, §2.4.1). The engine reports the deadlock under
// each policy.
type DeadlockPolicy uint8

const (
	// DeadlockWait lets the instance wait, as BPMN says, until the host cancels it. It is
	// the default.
	DeadlockWait DeadlockPolicy = iota
	// DeadlockTerminate ends the instance as Terminated with an error that names the joins
	// and the flows without a token. It suits development and tests: WaitCompletion
	// returns at once.
	DeadlockTerminate
)

// WithDeadlockPolicy sets the policy for all instances of the engine. It isn't saved with
// an instance: after a restart the policy of the engine that continues it holds. An
// unknown policy is refused.
func WithDeadlockPolicy(p DeadlockPolicy) Option {
	return func(c *thresherConfig) error {
		if p != DeadlockWait && p != DeadlockTerminate {
			return errs.New(
				errs.M("WithDeadlockPolicy: unknown policy p: %d", p),
				errs.C(errorClass, errs.InvalidParameter))
		}

		c.deadlockPolicy = p

		return nil
	}
}
