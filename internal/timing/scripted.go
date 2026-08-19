package timing

import (
	"fmt"
	"sync"
	"time"
)

// ScriptedClock is a Clock whose time only moves when a test moves it. Every
// golden surface that observes duration — heartbeat cadence, restart backoff,
// channel state timestamps — is built over one of these, which is why none of
// them needs a time.Sleep.
//
// It is safe for concurrent use, so a scripted clock can be shared by the stages
// of a running pipeline while the test advances it from the outside.
//
// ScriptedClock lives in the non-test package on purpose: it is the double every
// other package's tests construct, and an _test.go file cannot be imported.
type ScriptedClock struct {
	mu  sync.Mutex
	now time.Time

	// tickers are the cadences handed out by NewTicker, fired from Advance. They
	// live on the clock rather than owning their own timers so that "the test
	// advanced five seconds" and "the stage woke up" are the same event.
	tickers []*scriptedTicker
}

// NewScriptedClock returns a clock reading start. The monotonic reading is
// stripped from start so that Now's results compare and format identically
// however the caller obtained it.
func NewScriptedClock(start time.Time) *ScriptedClock {
	return &ScriptedClock{now: start.Round(0)}
}

// Now returns the scripted time.
func (c *ScriptedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Since returns the scripted elapsed time, Now().Sub(t). It is derived from the
// scripted now rather than from a monotonic reading, so a caller that stores
// Now() and later asks Since observes exactly the advance the test scripted.
func (c *ScriptedClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

// Advance moves the clock forward by d, delivers every ticker tick the advance
// crossed, and returns the new time. It panics on a negative d: scripted time is
// monotonic, and a test that needs an earlier instant should construct one
// rather than rewind a clock other goroutines may already have read.
func (c *ScriptedClock) Advance(d time.Duration) time.Time {
	if d < 0 {
		panic(fmt.Sprintf("timing: ScriptedClock.Advance(%v): scripted time cannot move backwards", d))
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
	for _, t := range c.tickers {
		t.fire(c.now)
	}
	return c.now
}

var (
	_ Clock     = (*ScriptedClock)(nil)
	_ Scheduler = (*ScriptedClock)(nil)
	_ Scheduler = SystemClock{}
)
