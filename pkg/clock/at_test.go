package clock_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/clock"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
)

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// jumpClock moves by jump right before the first wait is set.
type jumpClock struct {
	*clocktest.Clock
	jump time.Duration
}

func (c *jumpClock) After(d time.Duration) <-chan time.Time {
	jump := c.jump
	c.jump = 0
	c.Advance(jump)

	return c.Clock.After(d)
}

// FIX-048 T-22.
func TestAt(t *testing.T) {
	for name, c := range map[string]struct {
		in, jump, advance time.Duration
		reached           bool
	}{
		"in the past":                   {in: -time.Hour, reached: true},
		"now":                           {reached: true},
		"later":                         {in: time.Hour, advance: 59 * time.Minute},
		"reached":                       {in: time.Hour, advance: time.Hour, reached: true},
		"the clock jumps over it":       {in: time.Hour, jump: 2 * time.Hour, reached: true},
		"the clock jumps closer":        {in: 3 * time.Hour, jump: time.Hour, advance: 2 * time.Hour, reached: true},
		"the clock jumps, not yet over": {in: 3 * time.Hour, jump: time.Hour, advance: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			clk := &jumpClock{Clock: clocktest.New(start), jump: c.jump}
			ch := clock.At(clk, start.Add(c.in))
			clk.Advance(c.advance)
			require.Equal(t, c.reached, len(ch) == 1)
		})
	}
}

// tickClock moves by an hour with every reading.
type tickClock struct {
	*clocktest.Clock
	readings int
}

func (c *tickClock) Now() time.Time {
	c.readings++
	c.Advance(time.Hour)

	return c.Clock.Now()
}

func TestAtEndsWithARestlessClock(t *testing.T) {
	clk := &tickClock{Clock: clocktest.New(start)}
	require.Empty(t, clock.At(clk, start.Add(1000*time.Hour)))
	require.LessOrEqual(t, clk.readings, 6)
}
