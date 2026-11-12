package timing

import (
	"sync"
	"testing"
	"time"
)

var epoch = time.Date(2026, time.August, 14, 11, 2, 3, 0, time.UTC)

func TestScriptedClockDoesNotMoveOnItsOwn(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)

	first := c.Now()
	time.Sleep(2 * time.Millisecond) // real time passes; scripted time must not
	second := c.Now()

	if !first.Equal(epoch) {
		t.Errorf("Now() = %v, want %v", first, epoch)
	}
	if !second.Equal(first) {
		t.Errorf("Now() moved without Advance: %v then %v", first, second)
	}
}

func TestScriptedClockSinceIsDerivedFromScriptedNow(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)
	start := c.Now()

	if got := c.Since(start); got != 0 {
		t.Errorf("Since(now) = %v, want 0", got)
	}

	c.Advance(1500 * time.Millisecond)
	if got := c.Since(start); got != 1500*time.Millisecond {
		t.Errorf("Since(start) after 1.5s advance = %v, want 1.5s", got)
	}

	c.Advance(500 * time.Millisecond)
	if got := c.Since(start); got != 2*time.Second {
		t.Errorf("Since(start) after a further 0.5s advance = %v, want 2s", got)
	}
}

func TestScriptedClockAdvanceIsOrdered(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)

	after1s := c.Advance(time.Second)
	after3s := c.Advance(2 * time.Second)

	if want := epoch.Add(time.Second); !after1s.Equal(want) {
		t.Errorf("Advance(1s) = %v, want %v", after1s, want)
	}
	if want := epoch.Add(3 * time.Second); !after3s.Equal(want) {
		t.Errorf("Advance(2s) = %v, want %v", after3s, want)
	}
	if !after3s.After(after1s) {
		t.Errorf("scripted time went backwards: %v then %v", after1s, after3s)
	}
	if got := c.Now(); !got.Equal(after3s) {
		t.Errorf("Now() = %v, want the last advance %v", got, after3s)
	}
}

func TestScriptedClockRejectsNegativeAdvance(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)

	defer func() {
		if recover() == nil {
			t.Fatal("Advance(-1s) did not panic; scripted time must be monotonic")
		}
		if got := c.Now(); !got.Equal(epoch) {
			t.Errorf("Now() = %v after the rejected advance, want %v", got, epoch)
		}
	}()

	c.Advance(-time.Second)
}

func TestScriptedClockIsConcurrencySafe(t *testing.T) {
	t.Parallel()
	c := NewScriptedClock(epoch)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				c.Advance(time.Millisecond)
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				_ = c.Since(c.Now())
			}
		}()
	}
	wg.Wait()

	if want := epoch.Add(800 * time.Millisecond); !c.Now().Equal(want) {
		t.Errorf("Now() = %v after 800 concurrent 1ms advances, want %v", c.Now(), want)
	}
}

func TestScriptedClockStripsMonotonicReading(t *testing.T) {
	t.Parallel()
	// A caller may hand us a time.Now() result. Now must return a wall-clock-only
	// time so that formatting and equality do not depend on how the start value
	// was obtained.
	c := NewScriptedClock(time.Now())

	if got := c.Now(); got.Round(0) != got {
		t.Errorf("Now() = %v still carries a monotonic reading", got)
	}
}

func TestSystemClockMeasuresElapsedTime(t *testing.T) {
	t.Parallel()
	var c Clock = SystemClock{}

	before := time.Now()
	start := c.Now()
	if start.Before(before.Add(-time.Second)) || start.After(time.Now().Add(time.Second)) {
		t.Errorf("Now() = %v, not near the real clock", start)
	}

	time.Sleep(2 * time.Millisecond)
	if got := c.Since(start); got < time.Millisecond {
		t.Errorf("Since(start) = %v after a 2ms sleep, want at least 1ms", got)
	}
}
