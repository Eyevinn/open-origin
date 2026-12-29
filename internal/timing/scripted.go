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

// AdvanceBetweenTicks moves the clock to an instant strictly inside the tick
// interval every registered ticker is currently in — past the present instant,
// short of the next tick of each of them — delivers nothing, and returns the new
// time.
//
// Advance already accepts any duration, so an off-grid instant was always
// expressible; what was missing is a caller that can reach one without first
// working out where the grid is. That arithmetic lives here because the grid
// does: a test that computed its own offset would have to know when each ticker
// was handed out, and would start crossing ticks the moment a cadence changed.
//
// It matters because a threshold measured from an event can be indistinguishable
// from one measured from the poll that notices it, whenever the event can only
// land on a poll. Sink.starvationThreshold is d − d/2 against a d/2 poll cadence,
// so under a clock that only ever stopped on the grid, a generation opening
// always coincided with a poll and presence's seeded last-seen instant was worth
// exactly nothing that the zero value was not (dev-63, dev-64). Every production
// reconfiguration opens between two polls; this is how a test does.
//
// The tickers' own grid is untouched — next is not moved — so the cadence after
// an off-grid advance is the cadence before it, which is what a real ticker does
// while a Configuration opens underneath it.
//
// It panics when there is no such instant: with no ticker registered there is no
// grid to be off, and a ticker due within a nanosecond leaves nowhere strictly
// between. Both are a test asking for a case it has not set up, and discovering
// that as a silently on-grid run is how dev-63's survivor happened in the first
// place.
func (c *ScriptedClock) AdvanceBetweenTicks() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.tickers) == 0 {
		panic("timing: ScriptedClock.AdvanceBetweenTicks: no ticker registered, so there is no poll grid to be off")
	}

	// The starting gap is negative because zero is a reading a ticker could
	// legitimately have — a next equal to now — and a zero that also means "no
	// ticker considered yet" would discard that ticker at the next iteration's
	// test and let the clock advance across a tick it never delivered. Nothing
	// leaves next == now today: fire leaves next past now, NewTicker sets it to
	// now+d, and this method moves now by gap/2 without touching next. So this
	// is hardening against the Reset, or the bookkeeping, that would make the
	// sentinel real, and it costs one comparison.
	gap := time.Duration(-1)
	for _, t := range c.tickers {
		if until := t.next.Sub(c.now); gap < 0 || until < gap {
			gap = until
		}
	}
	if gap < 2*time.Nanosecond {
		panic(fmt.Sprintf("timing: ScriptedClock.AdvanceBetweenTicks: the next tick is %v away, "+
			"so there is no instant strictly between this one and it", gap))
	}

	c.now = c.now.Add(gap / 2)
	return c.now
}

var (
	_ Clock     = (*ScriptedClock)(nil)
	_ Scheduler = (*ScriptedClock)(nil)
	_ Scheduler = SystemClock{}
)
