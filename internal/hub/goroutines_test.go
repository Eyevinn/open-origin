package hub

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// OPS-3 asks for a multi-day soak with zero goroutine growth, and a leak that
// only shows up after two days is a leak nobody finds. The cheap version of that
// gate is this: take a count before, take it after, and require the second to
// come back to the first.
//
// The settling and comparing itself now lives in internal/testsupport, not
// here: internal/ingest needs the identical check and this package imports
// internal/ingest, so a helper declared in either package's test files would
// make the other's use of it an import cycle in the test binary the moment it
// tried to reuse it. internal/testsupport imports nothing from this module, so
// it can sit above both. This file's own share of the concern is the pair of
// thin wrappers below — goroutineBaseline and assertNoGoroutineGrowth — kept
// local so this package's roughly twenty call sites (trace_test.go,
// admission_test.go, supervise_test.go, drain_test.go, restart_test.go,
// reconcile_test.go) are untouched, and so this package's own settle window,
// poll interval, and failure sentence are declared once, beside the tests they
// describe, rather than threaded through every call site.
//
// internal/testsupport is written rather than taken from go.uber.org/goleak on
// the same reasoning that keeps a third-party snapshot library out of the
// golden harness — a test-path dependency for twenty lines, and less control
// over what the failure says. If a soak gate later needs per-goroutine stacks
// rather than a count, that is the moment to reconsider.
//
// It polls rather than sampling once. A stage's last act is to close the channel
// it owns, and the goroutine is still unwinding for a moment after the close its
// consumer observed: an immediate count would report a leak that is a
// microsecond from not existing. Polling for a short while and failing on the
// last reading distinguishes "still unwinding" from "never going to exit".

const (
	// goroutineSettleWindow bounds how long a leak check waits for stages to
	// finish unwinding.
	goroutineSettleWindow = testsupport.DefaultSettleWindow

	// goroutineSettleInterval is how often it looks.
	goroutineSettleInterval = testsupport.DefaultPollInterval

	// goroutineLeakMessage is this package's own sentence naming what a
	// goroutine still running past baseline means in this package's topology.
	goroutineLeakMessage = "a stage outliving its channel is what OPS-3's soak gate eventually catches, expensively"
)

// goroutineOptions is this package's configuration of the shared checker: the
// default non-increase settle rule (StableSamples left at zero), this
// package's settle window and poll interval, and this package's failure
// sentence.
var goroutineOptions = testsupport.GoroutineOptions{
	SettleWindow: goroutineSettleWindow,
	PollInterval: goroutineSettleInterval,
	LeakMessage:  goroutineLeakMessage,
}

// goroutineBaseline records the count to come back to, after letting anything
// left over from an earlier test settle.
func goroutineBaseline(t *testing.T) int {
	t.Helper()
	return testsupport.SettledGoroutineCount(t, goroutineOptions)
}

// assertNoGoroutineGrowth fails when the count has not returned to baseline.
func assertNoGoroutineGrowth(t *testing.T, baseline int) {
	t.Helper()
	testsupport.AssertNoGoroutineGrowth(t, baseline, goroutineOptions)
}
