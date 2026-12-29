package timing

import (
	"testing"
	"time"
)

func TestScriptedTickerFiresOnlyWhenTheClockAdvances(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(5 * time.Second)
	defer ticker.Stop()

	select {
	case at := <-ticker.Ticks():
		t.Fatalf("the ticker fired at %v before any advance", at)
	default:
	}

	c.Advance(5 * time.Second)
	select {
	case at := <-ticker.Ticks():
		if want := epoch.Add(5 * time.Second); !at.Equal(want) {
			t.Errorf("tick = %v, want %v", at, want)
		}
	default:
		t.Fatal("advancing one whole interval delivered no tick")
	}
}

// TestScriptedTickerDoesNotFireEarly is the property a heartbeat trace rests on:
// a partial advance must not produce a beat, or a golden fixture would depend on
// how a test happened to split its advances.
func TestScriptedTickerDoesNotFireEarly(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(5 * time.Second)
	defer ticker.Stop()

	c.Advance(4999 * time.Millisecond)
	select {
	case at := <-ticker.Ticks():
		t.Fatalf("the ticker fired at %v, one millisecond short of its interval", at)
	default:
	}

	c.Advance(time.Millisecond)
	select {
	case <-ticker.Ticks():
	default:
		t.Fatal("the ticker did not fire on reaching its interval")
	}
}

// TestScriptedTickerCoalescesASkippedInterval mirrors time.Ticker: a receiver
// that is behind misses beats rather than accumulating a backlog, because a
// burst of late heartbeats is worse than a skipped one.
func TestScriptedTickerCoalescesASkippedInterval(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(time.Second)
	defer ticker.Stop()

	c.Advance(3 * time.Second)

	received := 0
	for {
		select {
		case <-ticker.Ticks():
			received++
			continue
		default:
		}
		break
	}
	if received != 1 {
		t.Errorf("a three-interval advance delivered %d ticks, want 1", received)
	}

	// The walk still advanced past all three, so the next tick is the fourth.
	c.Advance(time.Second)
	select {
	case at := <-ticker.Ticks():
		if want := epoch.Add(4 * time.Second); !at.Equal(want) {
			t.Errorf("tick = %v, want %v — the skipped intervals were not walked past", at, want)
		}
	default:
		t.Fatal("no tick after the following interval")
	}
}

func TestStoppedScriptedTickerNeverFiresAgain(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(time.Second)
	ticker.Stop()

	c.Advance(10 * time.Second)
	select {
	case at := <-ticker.Ticks():
		t.Fatalf("a stopped ticker fired at %v", at)
	default:
	}
}

func TestScriptedTickerRejectsANonPositiveInterval(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)

	defer func() {
		if recover() == nil {
			t.Fatal("NewTicker(0) did not panic; a zero cadence is a spin loop")
		}
	}()
	c.NewTicker(0)
}

func TestSystemTickerFires(t *testing.T) {
	t.Parallel()
	var s Scheduler = SystemClock{}

	ticker := s.NewTicker(time.Millisecond)
	defer ticker.Stop()

	select {
	case <-ticker.Ticks():
	case <-time.After(5 * time.Second):
		t.Fatal("the system ticker did not fire within five seconds")
	}
}

// TestSettleTicksWaitsForTheConsumerToFinish is the property dev-20 turned on: a
// barrier that returns while the consumer is still inside the tick lets a test
// move scripted time through its hands, and everything the consumer then reads
// off the clock is an instant the product never saw.
//
// The consumer here holds each tick for a while and records the clock as it
// finishes with it, exactly as a stage that stamps a completion does. Nothing
// in this test sleeps for that hold: SettleTicks waits for it, and the recorded
// instants are the proof — every one of them is the instant of the step the
// tick belonged to.
func TestSettleTicksWaitsForTheConsumerToFinish(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(time.Second)
	defer ticker.Stop()

	stop := make(chan struct{})
	done := make(chan []time.Time, 1)
	go func() {
		var finished []time.Time
		for {
			select {
			case <-ticker.Ticks():
				time.Sleep(5 * time.Millisecond)
				// The instant the consumer sees on its way out of the tick. If
				// the clock moved while it was working, this is not the tick's.
				finished = append(finished, c.Now())
			case <-stop:
				done <- finished
				return
			}
		}
	}()

	const steps = 5
	for step := range steps {
		c.Advance(time.Second)
		if !c.SettleTicks(10 * time.Second) {
			t.Fatalf("step %d never settled", step)
		}
		if now, want := c.Now(), epoch.Add(time.Duration(step+1)*time.Second); !now.Equal(want) {
			t.Fatalf("clock = %v after step %d, want %v", now, step, want)
		}
	}

	close(stop)
	finished := <-done

	// Two ticks a step and no more: the real one, and the duplicate whose
	// receipt is the proof the real one was finished with.
	if len(finished) != 2*steps {
		t.Fatalf("the consumer finished %d ticks over %d steps, want %d — two each",
			len(finished), steps, 2*steps)
	}
	// Every real tick — the even ones — finished at the instant of its own
	// step. The duplicate after it is deliberately not checked: its receipt is
	// what proved the real one was over, so nothing waits for the duplicate
	// itself, and its handling may straddle the next advance. That is safe for
	// the reason SettleTicks gives — it is a poll at an instant already polled,
	// with nothing left to do.
	for step := range steps {
		at, want := finished[2*step], epoch.Add(time.Duration(step+1)*time.Second)
		if !at.Equal(want) {
			t.Errorf("the tick of step %d finished with the clock reading %v, want %v — "+
				"scripted time moved while the consumer was inside it",
				step+1, at.Sub(epoch), want.Sub(epoch))
		}
	}
}

// TestSettleTicksSaysNoWhenNobodyReads. The cap exists so a consumer that has
// stopped reading fails a caller's assertion rather than hanging it.
func TestSettleTicksSaysNoWhenNobodyReads(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(time.Second)
	defer ticker.Stop()

	c.Advance(time.Second)
	if c.SettleTicks(10 * time.Millisecond) {
		t.Error("SettleTicks reported a settled tick with nobody reading the cadence")
	}
}

// TestSettleTicksIsNothingBeforeTheFirstTick. A clock whose tickers have not
// fired has nothing to hand back, and a barrier that invented a tick there
// would wake a stage before its own cadence had begun.
func TestSettleTicksIsNothingBeforeTheFirstTick(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(time.Second)
	defer ticker.Stop()

	if !c.SettleTicks(time.Second) {
		t.Fatal("SettleTicks did not settle on a clock that has never fired")
	}
	select {
	case at := <-ticker.Ticks():
		t.Fatalf("a tick appeared at %v without the clock advancing", at)
	default:
	}
}

// TestTickersCountsTheCadencesHandedOut is what a caller waits on before it
// starts stepping: a clock with no ticker registered has no pending tick, and
// is otherwise indistinguishable from one whose every tick has been taken.
func TestTickersCountsTheCadencesHandedOut(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	if got := c.Tickers(); got != 0 {
		t.Errorf("Tickers = %d on a fresh clock, want 0", got)
	}

	first := c.NewTicker(time.Second)
	second := c.NewTicker(2 * time.Second)
	if got := c.Tickers(); got != 2 {
		t.Errorf("Tickers = %d after two NewTicker calls, want 2", got)
	}

	first.Stop()
	if got := c.Tickers(); got != 1 {
		t.Errorf("Tickers = %d after one Stop, want 1", got)
	}
	second.Stop()
	if got := c.Tickers(); got != 0 {
		t.Errorf("Tickers = %d after both were stopped, want 0", got)
	}
}

// TestAdvanceBetweenTicksStopsInsideTheInterval is what dev-64 exists for: an
// instant the clock can hold that is past the last tick and short of the next,
// so that an event landing there — a Configuration opening between two polls —
// is expressible in scripted time at all.
func TestAdvanceBetweenTicksStopsInsideTheInterval(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(time.Second)
	defer ticker.Stop()

	at := c.AdvanceBetweenTicks()
	if !at.After(epoch) || !at.Before(epoch.Add(time.Second)) {
		t.Fatalf("AdvanceBetweenTicks stopped at %v, want strictly inside (%v, %v)",
			at.Sub(epoch), time.Duration(0), time.Second)
	}
	if now := c.Now(); !now.Equal(at) {
		t.Errorf("the clock reads %v after stopping at %v", now.Sub(epoch), at.Sub(epoch))
	}
	select {
	case fired := <-ticker.Ticks():
		t.Fatalf("the ticker fired at %v on an advance that crossed no tick", fired.Sub(epoch))
	default:
	}
}

// TestAdvanceBetweenTicksLeavesTheGridWhereItWas is the half that keeps every
// existing test honest. A cadence is a property of the ticker and not of when a
// test happened to look at the clock, so an off-grid stop must not re-phase it:
// the tick after one still lands on the original grid, and it carries the grid's
// instant rather than the clock's.
func TestAdvanceBetweenTicksLeavesTheGridWhereItWas(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(time.Second)
	defer ticker.Stop()

	off := c.AdvanceBetweenTicks()
	c.Advance(time.Second)

	select {
	case fired := <-ticker.Ticks():
		if want := epoch.Add(time.Second); !fired.Equal(want) {
			t.Errorf("the tick after an off-grid stop at %v carried %v, want the grid's %v",
				off.Sub(epoch), fired.Sub(epoch), want.Sub(epoch))
		}
	default:
		t.Fatal("no tick was delivered by an advance that crossed the grid")
	}
	select {
	case fired := <-ticker.Ticks():
		t.Fatalf("a second tick at %v: one advance of one interval crossed one tick",
			fired.Sub(epoch))
	default:
	}
}

// TestAdvanceBetweenTicksTakesTheEarliestTickersGrid keeps the guarantee its
// name makes when a clock hands out more than one cadence: strictly inside the
// interval of every registered ticker, which is the shortest of them.
func TestAdvanceBetweenTicksTakesTheEarliestTickersGrid(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	slow := c.NewTicker(10 * time.Second)
	defer slow.Stop()
	fast := c.NewTicker(time.Second)
	defer fast.Stop()

	if at := c.AdvanceBetweenTicks(); !at.Before(epoch.Add(time.Second)) {
		t.Fatalf("AdvanceBetweenTicks stopped at %v, past the earliest ticker's %v",
			at.Sub(epoch), time.Second)
	}
	for name, ticker := range map[string]Ticker{"slow": slow, "fast": fast} {
		select {
		case fired := <-ticker.Ticks():
			t.Errorf("the %s ticker fired at %v on an advance that crossed no tick",
				name, fired.Sub(epoch))
		default:
		}
	}
}

// TestAdvanceBetweenTicksRejectsAClockWithNoGrid: with nothing registered there
// is no grid to be off, and a run that silently stayed on it is the failure mode
// dev-64 is about.
func TestAdvanceBetweenTicksRejectsAClockWithNoGrid(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)

	defer func() {
		if recover() == nil {
			t.Fatal("AdvanceBetweenTicks on a clock with no ticker did not panic")
		}
	}()
	c.AdvanceBetweenTicks()
}

// TestAdvanceBetweenTicksRejectsATickAlreadyDue is the same refusal one
// nanosecond out: an interval with no instant strictly inside it.
func TestAdvanceBetweenTicksRejectsATickAlreadyDue(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	ticker := c.NewTicker(time.Second)
	defer ticker.Stop()

	c.Advance(time.Second - time.Nanosecond)

	defer func() {
		if recover() == nil {
			t.Fatal("AdvanceBetweenTicks did not panic with the next tick one nanosecond away")
		}
	}()
	c.AdvanceBetweenTicks()
}
