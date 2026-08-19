package hub

import (
	"runtime"
	"testing"
	"time"
)

// OPS-3 asks for a multi-day soak with zero goroutine growth, and a leak that
// only shows up after two days is a leak nobody finds. The cheap version of that
// gate is this: take a count before, take it after, and require the second to
// come back to the first.
//
// The helper is written here rather than taken from go.uber.org/goleak on the
// same reasoning that keeps a third-party snapshot library out of the golden
// harness — a test-path dependency for twenty lines, and less control over what
// the failure says. If a soak gate later needs per-goroutine stacks rather than
// a count, that is the moment to reconsider.
//
// It polls rather than sampling once. A stage's last act is to close the channel
// it owns, and the goroutine is still unwinding for a moment after the close its
// consumer observed: an immediate count would report a leak that is a
// microsecond from not existing. Polling for a short while and failing on the
// last reading distinguishes "still unwinding" from "never going to exit".

const (
	// goroutineSettleWindow bounds how long a leak check waits for stages to
	// finish unwinding.
	goroutineSettleWindow = 2 * time.Second

	// goroutineSettleInterval is how often it looks.
	goroutineSettleInterval = time.Millisecond
)

// goroutineBaseline records the count to come back to, after letting anything
// left over from an earlier test settle.
func goroutineBaseline(t *testing.T) int {
	t.Helper()

	settled := runtime.NumGoroutine()
	deadline := time.Now().Add(goroutineSettleWindow)
	for time.Now().Before(deadline) {
		time.Sleep(goroutineSettleInterval)
		if current := runtime.NumGoroutine(); current <= settled {
			return current
		}
		settled = runtime.NumGoroutine()
	}
	return settled
}

// assertNoGoroutineGrowth fails when the count has not returned to baseline.
func assertNoGoroutineGrowth(t *testing.T, baseline int) {
	t.Helper()

	deadline := time.Now().Add(goroutineSettleWindow)
	current := runtime.NumGoroutine()
	for current > baseline && time.Now().Before(deadline) {
		time.Sleep(goroutineSettleInterval)
		current = runtime.NumGoroutine()
	}
	if current > baseline {
		buffer := make([]byte, 1<<16)
		buffer = buffer[:runtime.Stack(buffer, true)]
		t.Errorf("%d goroutines are still running against a baseline of %d after %v;\n"+
			"a stage outliving its channel is what OPS-3's soak gate eventually catches, expensively\n\n%s",
			current, baseline, goroutineSettleWindow, buffer)
	}
}
