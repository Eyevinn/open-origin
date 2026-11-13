package testsupport

import (
	"math"
	"testing"
	"time"
)

// WaitCap is how long a wait that starts now may block before it fails t on its
// own: the time left before go test's -timeout alarm, less a tenth of it (user
// decision, 2026-11-09, #1433). A cap is there to name what a broken build never
// delivered, not to judge how fast the machine is, so it is taken from the run's
// own deadline rather than from a constant tuned on one machine: a loaded runner
// can make a wait slow, never make it fail. The tenth is what lets the wait's own
// t.Fatalf name the wait before go test panics with every goroutine's stack.
//
// With no deadline (-timeout 0, or a t with no Deadline method) there is no
// alarm to beat, and no cap.
func WaitCap(t testing.TB) time.Duration {
	if timed, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if deadline, ok := timed.Deadline(); ok {
			return time.Until(deadline) * 9 / 10
		}
	}
	return math.MaxInt64
}
