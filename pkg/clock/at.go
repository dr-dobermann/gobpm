package clock

import "time"

// tolerance is how far the clock may move while a wait is being set.
const tolerance = time.Millisecond

// At returns a channel that delivers one value when the clock c reaches t. A moment that
// has passed delivers at once.
//
// The clock may move between the reading of the time and the call of After: a fake clock
// is advanced, or the program has been suspended. The wait would then end too late by the
// same amount, so it is set again.
func At(c Clock, t time.Time) <-chan time.Time {
	for {
		now := c.Now()
		reached := c.After(max(t.Sub(now), 0))

		if !t.After(now) || c.Now().Sub(now) < tolerance {
			return reached
		}
	}
}
