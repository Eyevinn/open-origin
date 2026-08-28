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

// GoroutineOptions configures GoroutineBaseline, SettledGoroutineCount and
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

// GoroutineBaseline records the count a scenario test should return to, after
// letting anything left over from an earlier test settle. It is
// SettledGoroutineCount under a name that reads better at the top of a test
// that is about to bracket a scenario; the two do the same read for the same
// reason — internal/ingest's N-source budget test takes the identical
// reading while a source is still running, not bracketing one, which is why
// that reading needs its own exported name rather than only a "baseline" one.
func GoroutineBaseline(t testing.TB, options GoroutineOptions) int {
	t.Helper()
	return settle(options.resolved())
}

// SettledGoroutineCount returns the current goroutine count once it has
// stopped changing by the configured settle rule, bounded by SettleWindow.
// See GoroutineBaseline for why this and GoroutineBaseline are the same
// operation under two names.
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
		// baseline (see settleByRepetition); comparing that single settled
		// reading once is the whole check.
		current = settleByRepetition(options)
	} else {
		// The cheaper rule is baseline-directed: it polls the raw count and
		// stops the moment it is at or under baseline, rather than first
		// settling to an unrelated stable value and comparing afterward. A
		// leak that never drops below baseline still bounds this to
		// SettleWindow.
		current = settleAgainstBaseline(baseline, options)
	}

	if current > baseline {
		buffer := make([]byte, 1<<16)
		buffer = buffer[:runtime.Stack(buffer, true)]
		t.Errorf("%d goroutines are still running against a baseline of %d after %v;\n%s\n\n%s",
			current, baseline, options.SettleWindow, options.LeakMessage, buffer)
	}
}

// settle picks the settle rule StableSamples selects and runs it with no
// baseline to compare against — what GoroutineBaseline and
// SettledGoroutineCount both need.
//
// The two rules below are not the same property, which is why StableSamples
// selects between two distinct implementations rather than parameterizing
// one. internal/hub and internal/ingest's original copies tested "current <=
// the previous reading": a single non-increase ends the wait. internal/
// channel's original copy tested "current == the previous reading, three
// times running": nothing but a value that has stopped moving entirely ends
// the wait, so a count that is still trending down — a goroutine genuinely on
// its way out — is not mistaken for settled. Relaxing channel's rule to
// accept any non-increase would let a monotonically draining count (105, 104,
// 103, ...) satisfy three "non-increasing" samples in a row without the value
// ever actually stopping, which is precisely the false settlement its own
// comment says the repetition is there to rule out. The two rules were
// therefore kept as two code paths rather than folded into one loop with a
// relaxed comparison.
func settle(options GoroutineOptions) int {
	if options.StableSamples > 1 {
		return settleByRepetition(options)
	}
	return settleByNonIncrease(options)
}

// settleByNonIncrease is internal/hub and internal/ingest's original settle
// rule: take a reading, and return the first later reading that is no
// greater than the one before it. It is tuned for where both packages call
// it — the start of a test, where any earlier test's teardown goroutines can
// only be counting down, never starting new work — so the first sign the
// count has stopped climbing is already the answer, and continuing to poll
// would only rediscover the same number.
func settleByNonIncrease(options GoroutineOptions) int {
	settled := runtime.NumGoroutine()
	deadline := time.Now().Add(options.SettleWindow)
	for time.Now().Before(deadline) {
		time.Sleep(options.PollInterval)
		current := runtime.NumGoroutine()
		if current <= settled {
			return current
		}
		settled = current
	}
	return settled
}

// settleAgainstBaseline is internal/hub and internal/ingest's original
// growth-check rule: poll the raw count directly against baseline, stopping
// the instant it is at or under baseline rather than first computing an
// unrelated settled value. A leak that never returns bounds this to
// SettleWindow and reports whatever the last raw reading was.
func settleAgainstBaseline(baseline int, options GoroutineOptions) int {
	deadline := time.Now().Add(options.SettleWindow)
	current := runtime.NumGoroutine()
	for current > baseline && time.Now().Before(deadline) {
		time.Sleep(options.PollInterval)
		current = runtime.NumGoroutine()
	}
	return current
}

// settleByRepetition is internal/channel's original settle rule: poll until
// the count repeats itself StableSamples times running, so a goroutine still
// unwinding — one more reading away from exiting — is not counted as settled
// merely because it happened not to grow between two samples.
func settleByRepetition(options GoroutineOptions) int {
	last := runtime.NumGoroutine()
	stable := 0
	deadline := time.Now().Add(options.SettleWindow)
	for time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(options.PollInterval)

		current := runtime.NumGoroutine()
		if current == last {
			stable++
			if stable >= options.StableSamples {
				return current
			}
			continue
		}
		last, stable = current, 0
	}
	return last
}
