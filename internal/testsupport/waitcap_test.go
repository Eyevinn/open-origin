package testsupport

import (
	"math"
	"testing"
	"time"
)

// deadlined is a testing.TB whose go test deadline is a set instant.
type deadlined struct {
	testing.TB
	at time.Time
}

func (d deadlined) Deadline() (time.Time, bool) { return d.at, true }

// TestAWaitCapEndsATenthOfTheTimeLeftBeforeTheRunsDeadline is the user's
// decision on #1433: a wait gives up at the run's deadline less a tenth of the
// time left when it starts, so its own failure names it before go test's alarm
// does; with no deadline there is no alarm to beat and no cap.
func TestAWaitCapEndsATenthOfTheTimeLeftBeforeTheRunsDeadline(t *testing.T) {
	const left = 100 * time.Second
	got := WaitCap(deadlined{TB: t, at: time.Now().Add(left)})
	if want := left * 9 / 10; got > want || got < want-time.Second {
		t.Errorf("WaitCap with %s left = %s, want %s", left, got, want)
	}
	if got := WaitCap(struct{ testing.TB }{t}); got != math.MaxInt64 {
		t.Errorf("WaitCap with no deadline = %s, want no cap", got)
	}
}
