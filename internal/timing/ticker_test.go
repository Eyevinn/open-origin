package timing

import (
	"testing"
	"time"
)

func TestScriptedTickerFiresOnlyWhenTheClockAdvances(t *testing.T) {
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
	c := NewScriptedClock(epoch)

	defer func() {
		if recover() == nil {
			t.Fatal("NewTicker(0) did not panic; a zero cadence is a spin loop")
		}
	}()
	c.NewTicker(0)
}

func TestSystemTickerFires(t *testing.T) {
	var s Scheduler = SystemClock{}

	ticker := s.NewTicker(time.Millisecond)
	defer ticker.Stop()

	select {
	case <-ticker.Ticks():
	case <-time.After(5 * time.Second):
		t.Fatal("the system ticker did not fire within five seconds")
	}
}
