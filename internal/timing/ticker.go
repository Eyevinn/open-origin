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

	// last is the instant most recently fired, or the zero time on a ticker
	// that has not fired yet. SettleTicks hands it back to prove the consumer
	// has come round its loop again; a ticker that has never fired has nothing
	// to hand back and must not invent one.
	last time.Time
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
		t.last = t.next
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
// caller then asserts on still comes off the scripted clock. A caller that
// needs the stronger fact — the consumer is done with the tick, so nothing it
// reads off the clock next belongs to a later instant — wants SettleTicks
// below, and dev-20 is what the difference cost.
func (c *ScriptedClock) PendingTicks() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	pending := 0
	for _, t := range c.tickers {
		pending += len(t.ticks)
	}
	return pending
}

// Tickers reports how many cadences this clock has handed out and not had
// stopped.
//
// It answers a question PendingTicks cannot: a clock with no ticker registered
// yet is indistinguishable from one whose every tick has been taken, and a test
// that started stepping before the stage it drives had asked for its cadence
// would advance the whole run past the stage's first tick. What it is for is
// waiting until the consumer exists, once, before the stepping begins.
func (c *ScriptedClock) Tickers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.tickers)
}

// SettleTicks blocks until every tick this clock has delivered has been
// *processed* rather than merely received, and reports whether it got there
// inside timeout.
//
// PendingTicks answers the smaller question — has the tick been taken — which
// is what stops the next one being dropped. It says nothing about whether the
// consumer is done with it, and the difference is one whole poll's work. Two
// failures on a contended runner are that difference (dev-20):
//
//   - A stage that reads the tick and then reads the clock while acting on it
//     sees an instant the test has already moved past, so a completion the
//     product timed to the tick's own instant is recorded a step late. A
//     cadence measured off those stamps reads a stall the product never had.
//   - A document read at that moment shows the tick half applied: the part of
//     the poll that had run, and not the part that had not.
//
// Both are the harness lying about the product, and neither is reachable when
// the clock only moves between whole polls. That is what this waits for.
//
// The proof is the consumer's own next receive. A ticker holds one value and is
// read from a single loop, so a second value the consumer accepts is a second
// trip round that loop — which it cannot make until the first tick is
// finished. So this hands each ticker its last instant back and waits for that
// to be taken too.
//
// The duplicate is a poll at an instant already polled. Everything a cadence
// consumer does with a tick is a function of the instant the tick carries and
// of state the first pass already brought up to date, so the second pass has
// nothing left to do — which is the same property that lets a real ticker drop
// ticks on a slow reader at all. What it costs is one extra no-op poll per
// step; what it buys is that scripted time never moves through a consumer's
// hands.
//
// The one thing it does not wait for is the duplicate's own handling, and it
// cannot: the receipt that proves the real tick is over is the moment the
// duplicate's handling begins. That residue is exactly the no-op above — the
// same instant, nothing left to act on — which is why the argument that the
// duplicate is harmless is also the argument that this barrier is enough.
func (c *ScriptedClock) SettleTicks(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	if !c.awaitTaken(deadline) {
		return false
	}
	c.redeliver()
	return c.awaitTaken(deadline)
}

// awaitTaken waits for every delivered tick to be taken, or for the deadline.
func (c *ScriptedClock) awaitTaken(deadline time.Time) bool {
	for c.PendingTicks() > 0 {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

// redeliver hands every ticker that has fired at least once its last instant
// again. The send cannot block, for fire's reason: it holds the clock's mutex,
// and a ticker whose consumer is behind is one whose buffer is already full.
func (c *ScriptedClock) redeliver() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, t := range c.tickers {
		if t.last.IsZero() {
			continue
		}
		select {
		case t.ticks <- t.last:
		default:
		}
	}
}
