package testsupport

import (
	"testing"
	"time"
)

// Observer is what a test waits on to know a poll loop has read its file:
// internal/schedule's Schedule, whose Observed reports whether the file was ever
// read good as of at. It is named by its method so this package imports nothing
// from the module.
type Observer interface {
	Observed(at time.Time) (time.Time, bool)
}

// AwaitFirstRead waits until the schedule current returns reports a read as of
// clock's instant, and returns that schedule; it fails t, naming what, once
// WaitCap has passed. current is asked again on every look, so a caller waiting on
// whatever a table holds sees a schedule the table swapped in meanwhile.
//
// It spins on the wall clock, which a scripted cadence otherwise never does
// (developer guide section 6), because there is no tick to settle: a poll loop
// reads its file at once, before its first tick, so the read this waits for is
// off-tick and ScriptedClock.SettleTicks returns before it. A test that also
// advanced the clock settles its ticks first and then waits here.
func AwaitFirstRead[S Observer](t testing.TB, clock interface{ Now() time.Time }, what string, current func() S) S {
	t.Helper()
	for deadline := time.Now().Add(WaitCap(t)); ; time.Sleep(time.Millisecond) {
		schedule := current()
		if _, read := schedule.Observed(clock.Now()); read {
			return schedule
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s had not been read before the test's deadline", what)
		}
	}
}
