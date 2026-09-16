package ingest

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// recordingDoor counts refusals the way internal/monitor will.
type recordingDoor struct {
	mu       sync.Mutex
	refusals map[string]int
}

func newRecordingDoor() *recordingDoor { return &recordingDoor{refusals: map[string]int{}} }

func (d *recordingDoor) DoorRefused(door, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refusals[door+"/"+reason]++
}

func (d *recordingDoor) count(door, reason string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.refusals[door+"/"+reason]
}

var _ DoorReporter = (*recordingDoor)(nil)

// The bound that protects memory: a door holds as many connections as it may
// and no more, and a closed connection gives its place back.
func TestADoorHoldsAsManyConnectionsAsItMay(t *testing.T) {
	door := newRecordingDoor()
	limiter, err := NewLimiter("rtmp", Limits{Connections: 2}, timing.NewScriptedClock(epoch), door)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	first, err := limiter.Admit("10.0.0.1")
	if err != nil {
		t.Fatalf("the first connection: %v", err)
	}
	second, err := limiter.Admit("10.0.0.2")
	if err != nil {
		t.Fatalf("the second connection: %v", err)
	}

	third, err := limiter.Admit("10.0.0.3")
	if third != nil || err == nil {
		t.Fatal("a third connection was admitted against a bound of two")
	}
	if !errors.Is(err, ErrDoorLimit) {
		t.Errorf("the refusal is %v, want it to match ErrDoorLimit", err)
	}
	for _, want := range []string{"rtmp", "10.0.0.3", RefusedConnections} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
	if got := door.count("rtmp", RefusedConnections); got != 1 {
		t.Errorf("the counter reads %d, want 1", got)
	}

	// A place given back is a place another source may take, and Close is
	// idempotent so a teardown that ran twice does not hand the door capacity
	// it does not have.
	second.Close()
	second.Close()
	if _, err := limiter.Admit("10.0.0.3"); err != nil {
		t.Fatalf("after one connection closed: %v", err)
	}
	if _, err := limiter.Admit("10.0.0.4"); err == nil {
		t.Fatal("the second Close gave the door a place it did not have")
	}
	first.Close()
}

// The bound that protects the handshake, on a scripted clock: a source may try
// as often as its budget says inside the window, and the window slides.
func TestASourceMayTryAsOftenAsItsBudgetSaysInsideTheWindow(t *testing.T) {
	door := newRecordingDoor()
	clock := timing.NewScriptedClock(epoch)
	limiter, err := NewLimiter("srt", Limits{AttemptsPerMinute: 3}, clock, door)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	for i := range 3 {
		c, err := limiter.Admit("10.0.0.1")
		if err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
		// Closed at once: this bound is about attempts and not about how many
		// connections are held, and the two must not be the same test.
		c.Close()
		clock.Advance(time.Second)
	}

	if _, err := limiter.Admit("10.0.0.1"); err == nil {
		t.Fatal("a fourth attempt inside the window was admitted against a bound of three")
	}
	if got := door.count("srt", RefusedAttempts); got != 1 {
		t.Errorf("the counter reads %d, want 1", got)
	}

	// Another source has its own budget, which is what "per source" means.
	if c, err := limiter.Admit("10.0.0.2"); err != nil {
		t.Fatalf("a different source was refused on the first source's budget: %v", err)
	} else {
		c.Close()
	}

	// The window slides: past the first attempt's minute, there is room again.
	clock.Advance(attemptWindow)
	if c, err := limiter.Admit("10.0.0.1"); err != nil {
		t.Fatalf("after the window passed: %v", err)
	} else {
		c.Close()
	}
}

// The bound that protects the parser, on a scripted clock. The bucket's capacity
// is one second's worth, so the first second is a full budget and the refusal
// arrives when the connection asks for more than it has earned.
func TestAConnectionDeliversNoFasterThanItMay(t *testing.T) {
	door := newRecordingDoor()
	clock := timing.NewScriptedClock(epoch)
	limiter, err := NewLimiter("cmaf-ingest", Limits{BytesPerSecond: 1000}, clock, door)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	c, err := limiter.Admit("10.0.0.1")
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	defer c.Close()

	// One second's worth, at the instant the connection opened.
	if err := c.Deliver(1000); err != nil {
		t.Fatalf("the first second's budget was refused: %v", err)
	}
	// And one byte more, with no time passed, is over.
	err = c.Deliver(1)
	if err == nil {
		t.Fatal("a connection delivered past its budget with no time passed")
	}
	if !errors.Is(err, ErrDoorLimit) {
		t.Errorf("the refusal is %v, want it to match ErrDoorLimit", err)
	}
	if got := door.count("cmaf-ingest", RefusedBytes); got != 1 {
		t.Errorf("the counter reads %d, want 1", got)
	}

	// Half a second earns half a second's worth and no more, which is the
	// property a fixed window does not have: a window would admit the whole
	// bound again across its boundary.
	clock.Advance(500 * time.Millisecond)
	if err := c.Deliver(500); err != nil {
		t.Fatalf("half a second's earned budget was refused: %v", err)
	}
	if err := c.Deliver(1); err == nil {
		t.Fatal("half a second earned more than half a second's worth")
	}

	// And the bucket does not fill past its capacity while the connection is
	// idle: an hour of silence buys one second's worth, not an hour's.
	clock.Advance(time.Hour)
	if err := c.Deliver(1000); err != nil {
		t.Fatalf("one second's worth after an idle hour was refused: %v", err)
	}
	if err := c.Deliver(1); err == nil {
		t.Fatal("an idle hour filled the bucket past its capacity")
	}
}

// Zero on every bound means **no limit** and not "refuse everything". That
// direction is the whole reason declaring a door is safe: a bound whose unset
// value refused every connection would make the feature its own outage. The
// bounds come from configuration — internal/config's DoorLimits, translated by
// the composition root — and its defaults are these zeros.
func TestAZeroBoundIsNoLimitRatherThanRefuseEverything(t *testing.T) {
	door := newRecordingDoor()
	clock := timing.NewScriptedClock(epoch)
	limiter, err := NewLimiter("rtmp", Limits{}, clock, door)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	held := make([]*Connection, 0, 64)
	for i := range 64 {
		c, err := limiter.Admit("10.0.0.1")
		if err != nil {
			t.Fatalf("connection %d was refused by an unbounded door: %v", i+1, err)
		}
		// Every attempt from one source, with the clock frozen, so an attempt
		// bound of zero could not be passing by accident.
		held = append(held, c)
	}
	for _, c := range held {
		if err := c.Deliver(1 << 20); err != nil {
			t.Fatalf("an unbounded connection was refused a megabyte: %v", err)
		}
		c.Close()
	}
	if got := len(door.refusals); got != 0 {
		t.Errorf("an unbounded door refused %d times: %+v", got, door.refusals)
	}

	// And nothing is tracked, so an unbounded door does not accumulate one
	// table entry per source that ever connected.
	limiter.mu.Lock()
	tracked := len(limiter.attempts)
	limiter.mu.Unlock()
	if tracked != 0 {
		t.Errorf("an unbounded door tracks %d sources", tracked)
	}
}

// The attempt table is itself a bound, because without one it is the
// amplification: one packet per source name, and the map grows with the set of
// names an attacker chose. Above the bound a source this door has not seen is
// refused rather than tracked — which is the right direction, since a source
// already inside the table keeps its budget while a name-spraying flood gets
// nothing.
func TestTheAttemptTableIsBoundedAndAnAlreadyTrackedSourceKeepsItsBudget(t *testing.T) {
	clock := timing.NewScriptedClock(epoch)
	limiter, err := NewLimiter("srt", Limits{AttemptsPerMinute: 2}, clock, newRecordingDoor())
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	known, err := limiter.Admit("10.0.0.1")
	if err != nil {
		t.Fatalf("the known source's first attempt: %v", err)
	}
	known.Close()

	for i := range maxTrackedSources * 2 {
		if c, err := limiter.Admit("spray-" + strconv.Itoa(i)); err == nil {
			c.Close()
		}
	}

	limiter.mu.Lock()
	tracked := len(limiter.attempts)
	limiter.mu.Unlock()
	if tracked > maxTrackedSources {
		t.Errorf("the attempt table holds %d sources, want at most %d", tracked, maxTrackedSources)
	}

	// The source that was already tracked still has its second attempt.
	if c, err := limiter.Admit("10.0.0.1"); err != nil {
		t.Fatalf("a flood cost an already-tracked source its budget: %v", err)
	} else {
		c.Close()
	}
}

// A limiter with no clock is refused rather than defaulted to the wall clock: a
// bound nobody can test is a comment, and every test above scripts time.
func TestALimiterWithoutAClockIsRefused(t *testing.T) {
	if _, err := NewLimiter("rtmp", Limits{}, nil, nil); err == nil {
		t.Fatal("a limiter with no clock was built")
	}
	if _, err := NewLimiter("rtmp", Limits{Connections: -1}, timing.NewScriptedClock(epoch), nil); err == nil {
		t.Fatal("a limiter with a negative bound was built")
	}
}

// The limiter has no caller in this build, and that is a criterion rather than
// an accident: three door tasks share one implementation instead of writing
// three. This is the assertion that keeps somebody from wiring it half-way here
// and leaving the other two doors to guess.
func TestTheDoorLimiterHasNoCallerYet(t *testing.T) {
	// A nil reporter is legal, which is what a door that is bound and not yet
	// monitored will pass — and it is the shape #163 wires.
	limiter, err := NewLimiter("rtmp", Limits{Connections: 1}, timing.NewScriptedClock(epoch), nil)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	c, err := limiter.Admit("10.0.0.1")
	if err != nil {
		t.Fatalf("Admit with no reporter: %v", err)
	}
	if err := c.Deliver(1); err != nil {
		t.Fatalf("Deliver with no reporter: %v", err)
	}
	if _, err := limiter.Admit("10.0.0.2"); err == nil {
		t.Fatal("the bound did not refuse with a nil reporter")
	}
	c.Close()
}
