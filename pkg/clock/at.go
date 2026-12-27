package clock

import "time"

const (
	// tolerance is how far the clock may move while a wait is being set.
	tolerance = time.Millisecond

	// attempts is how often a wait is set before the last one is taken as it is, so that
	// a clock that moves with every reading doesn't keep the caller.
	attempts = 3
)

// At returns a channel that delivers one value when the clock c reaches t. A moment that
// has passed delivers at once.
//
// The clock may move between the reading of the time and the call of After: a fake clock
// is advanced, or the program has been suspended. The wait would then end too late by the
// same amount, so it is set again.
func At(c Clock, t time.Time) <-chan time.Time {
	var reached <-chan time.Time

	for range attempts {
		now := c.Now()
		reached = c.After(max(t.Sub(now), 0))

		if !t.After(now) || c.Now().Sub(now) < tolerance {
			break
		}
	}

	return reached
}
