package timing

import (
	"fmt"
	"time"
)

// Clock answers "what time is it". A stage that runs on a cadence also needs
// "wake me up", and that is a second seam — because a real time.Ticker fires on
// the wall clock no matter what a test scripted, so a ScriptedClock alone still
// leaves a heartbeat loop racing real time.
//
// Keeping the two apart is what lets Clock stay the two-method interface every
// stage takes: a stage that only stamps times asks for a Clock, and only a stage
// that sleeps asks for a Scheduler. Both SystemClock and ScriptedClock implement
// both, so the composition root passes one object either way.

// Ticker delivers a cadence. It is time.Ticker's shape minus Reset, which
// nothing needs yet and which a scripted implementation would have to define
// semantics for.
type Ticker interface {
	// Ticks delivers one value per elapsed interval. Like time.Ticker's channel
	// it holds a single value: a receiver that is slow misses ticks rather than
	// building a backlog, because a heartbeat that arrives late in a burst is
	// worse than one that was skipped.
	Ticks() <-chan time.Time

	// Stop releases the ticker. It does not close the channel — a closed cadence
	// channel would read as a tick in every select.
	Stop()
}

// Scheduler is a Clock that can also wake a caller. Stages that run on a cadence
// take one of these; everything else takes a Clock.
type Scheduler interface {
	Clock

	// NewTicker returns a Ticker firing every d. It panics on a non-positive d,
	// as time.NewTicker does: a zero-interval cadence is a spin loop, and
	// discovering that at runtime is worse than at construction.
	NewTicker(d time.Duration) Ticker
}

// NewTicker returns a real ticker over time.Ticker.
func (SystemClock) NewTicker(d time.Duration) Ticker {
	return systemTicker{ticker: time.NewTicker(d)}
}

type systemTicker struct{ ticker *time.Ticker }

func (s systemTicker) Ticks() <-chan time.Time { return s.ticker.C }
func (s systemTicker) Stop()                   { s.ticker.Stop() }

// NewTicker returns a ticker that fires only when the test advances the clock.
// Advance delivers every tick the advance crossed, so a heartbeat trace is a
// pure function of the advances a test scripted — no sleeps, and no dependence
// on how quickly the stage's goroutine woke up.
func (c *ScriptedClock) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic(fmt.Sprintf("timing: ScriptedClock.NewTicker(%v): a cadence must be positive", d))
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	t := &scriptedTicker{
		clock:    c,
		interval: d,
		next:     c.now.Add(d),
		ticks:    make(chan time.Time, 1),
	}
	c.tickers = append(c.tickers, t)
	return t
}

type scriptedTicker struct {
	clock    *ScriptedClock
	interval time.Duration
	next     time.Time
	ticks    chan time.Time
}

func (t *scriptedTicker) Ticks() <-chan time.Time { return t.ticks }

// Stop unregisters the ticker from its clock, so a later Advance neither fires
// it nor walks it.
func (t *scriptedTicker) Stop() {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()

	for i, registered := range t.clock.tickers {
		if registered == t {
			t.clock.tickers = append(t.clock.tickers[:i], t.clock.tickers[i+1:]...)
			return
		}
	}
}

// fire delivers every tick up to now. It is called with the clock's mutex held,
// so the send must not block — which is also the semantics a real ticker has
// when its receiver is behind.
func (t *scriptedTicker) fire(now time.Time) {
	for !t.next.After(now) {
		select {
		case t.ticks <- t.next:
		default:
		}
		t.next = t.next.Add(t.interval)
	}
}

// PendingTicks reports how many delivered-but-unread ticks this clock's tickers
// are holding. It is zero exactly when every tick Advance has fired has been
// taken by the goroutine that reads it.
//
// It exists because "the test advanced the clock" and "the stage woke up" are
// the same event only while the stage keeps up. A ticker holds one value and
// drops the rest, so a test whose ticks do real work — filling a grid position
// encodes an IDR per video rendition — has to let the reader catch up before
// advancing again, or the channel looks slower to react than it is. Sleeping a
// duration chosen for an untraced build is a guess that the race detector
// invalidates; asking whether the tick has been taken is the same barrier
// expressed against an observed fact, which is what every other wait in this
// tree is.
//
// It is not a claim that the tick has been *processed* — only that it has been
// received, which is what stops the next one being dropped. Every instant a
// caller then asserts on still comes off the scripted clock.
func (c *ScriptedClock) PendingTicks() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	pending := 0
	for _, t := range c.tickers {
		pending += len(t.ticks)
	}
	return pending
}
