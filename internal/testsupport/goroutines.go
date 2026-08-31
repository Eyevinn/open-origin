package testsupport

import (
	"runtime"
	"testing"
	"time"
)

// Defaults applied to a zero-valued GoroutineOptions, so a caller that only
// needs the standard behavior can write GoroutineOptions{}.
const (
	// DefaultSettleWindow bounds how long a leak check waits for goroutines to
	// finish unwinding before it gives up and reports whatever it last read.
	DefaultSettleWindow = 2 * time.Second

	// DefaultPollInterval is how often it looks while waiting.
	DefaultPollInterval = time.Millisecond

	// defaultLeakMessage is used only when a caller leaves LeakMessage empty.
	// Every current call site sets its own — see GoroutineOptions.LeakMessage —
	// so this exists for a future caller that has nothing package-specific to
	// say yet, not because it is expected to appear in a real failure.
	defaultLeakMessage = "a goroutine that should have exited is still running"
)

// GoroutineOptions configures SettledGoroutineCount and
// AssertNoGoroutineGrowth. The zero value is the standard behavior: a
// 2-second settle window, a 1-millisecond poll interval, and the
// non-increase settle rule described below.
//
// StableSamples selects between the two settle rules this package's three
// callers actually use, rather than interpolating between them, because the
// two are not the same property — see settle's comment for the evidence.
// Leaving it at its zero value (or setting it to 1) selects the cheaper
// non-increase rule; setting it above 1 selects the stricter rule and means
// "require this many consecutive equal readings".
type GoroutineOptions struct {
	// SettleWindow bounds how long a check is willing to wait. Zero means
	// DefaultSettleWindow.
	SettleWindow time.Duration

	// PollInterval is how often it samples runtime.NumGoroutine while
	// waiting. Zero means DefaultPollInterval.
	PollInterval time.Duration

	// StableSamples chooses the settle rule; see the type comment. Zero or 1
	// selects the non-increase rule; N > 1 selects the N-equal-readings rule.
	StableSamples int

	// LeakMessage is one sentence naming, in the caller's own package and
	// vocabulary, what a goroutine still running past baseline means there. It
	// is printed ahead of the stack dump on failure. internal/hub, internal/
	// ingest and internal/channel each had a different sentence here before
	// this package existed, and the three say genuinely different things — a
	// stage outliving its channel, a branch outliving its socket, a sink stage
	// outliving the scenario that composed it — so this field exists to keep
	// all three rather than flatten them into one generic message. Empty
	// means defaultLeakMessage.
	LeakMessage string
}

// resolved fills in the documented defaults for every zero field.
func (o GoroutineOptions) resolved() GoroutineOptions {
	if o.SettleWindow <= 0 {
		o.SettleWindow = DefaultSettleWindow
	}
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultPollInterval
	}
	if o.LeakMessage == "" {
		o.LeakMessage = defaultLeakMessage
	}
	return o
}

// SettledGoroutineCount returns the current goroutine count once it has
// stopped changing by the configured settle rule, bounded by SettleWindow. It
// is both the baseline a scenario test brackets itself with and the reading a
// budget test takes mid-scenario — one operation, whichever end of the test it
// is read at.
func SettledGoroutineCount(t testing.TB, options GoroutineOptions) int {
	t.Helper()
	return settle(options.resolved())
}

// AssertNoGoroutineGrowth fails t when the goroutine count has not returned
// to baseline within the configured settle window, printing LeakMessage and a
// full stack dump of every running goroutine so a leak is diagnosable from
// the failure alone.
func AssertNoGoroutineGrowth(t testing.TB, baseline int, options GoroutineOptions) {
	t.Helper()
	options = options.resolved()

	var current int
	if options.StableSamples > 1 {
		// The stricter rule already waits for a stable reading regardless of
		// baseline; comparing that single settled reading once is the whole check.
		current = settle(options)
	} else {
		// The cheaper rule is baseline-directed: poll the raw count and stop
		// the moment it is at or under baseline. A leak that never drops below
		// baseline still bounds this to SettleWindow.
		current = poll(options, func(current int) bool { return current <= baseline })
	}

	if current > baseline {
		buffer := make([]byte, 1<<16)
		buffer = buffer[:runtime.Stack(buffer, true)]
		t.Errorf("%d goroutines are still running against a baseline of %d after %v;\n%s\n\n%s",
			current, baseline, options.SettleWindow, options.LeakMessage, buffer)
	}
}

// settle runs the settle rule StableSamples selects. The two rules are not the
// same property. StableSamples <= 1 is the non-increase rule: the first later
// reading no greater than the one before it is the answer — tuned for the start
// of a test, where an earlier test's teardown can only be counting down. N > 1
// requires N consecutive equal readings, so a count still trending down (105,
// 104, 103, ...) — a goroutine genuinely on its way out — is not mistaken for
// settled merely because it happened not to grow between two samples.
func settle(options GoroutineOptions) int {
	if options.StableSamples > 1 {
		last, stable := -1, 0
		return poll(options, func(current int) bool {
			if current == last {
				stable++
				return stable >= options.StableSamples
			}
			last, stable = current, 0
			return false
		})
	}
	previous := -1
	return poll(options, func(current int) bool {
		if previous >= 0 && current <= previous {
			return true
		}
		previous = current
		return false
	})
}

// poll samples runtime.NumGoroutine every PollInterval until settled says the
// reading is the answer or SettleWindow expires, returning the last reading.
// The settled predicate carries whatever state its rule needs.
func poll(options GoroutineOptions, settled func(current int) bool) int {
	current := runtime.NumGoroutine()
	deadline := time.Now().Add(options.SettleWindow)
	for !settled(current) && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(options.PollInterval)
		current = runtime.NumGoroutine()
	}
	return current
}
