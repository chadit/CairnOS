package authtest

import (
	"sync"
	"time"
)

// Clock is an advanceable clock a test injects as auth.Config.Now, so an
// expiry case moves time past a token's exp without sleeping. The lock is there
// because a served fixture reads it from request goroutines while the test
// advances it.
type Clock struct {
	now time.Time
	mu  sync.Mutex
}

// NewClock builds a clock that reads start until a test advances it.
func NewClock(start time.Time) *Clock {
	return &Clock{now: start}
}

// Now implements the auth.Config.Now contract.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

// Advance moves the clock forward by step.
func (c *Clock) Advance(step time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(step)
}
