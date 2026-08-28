package testsupport

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// internal/hub/goroutines_test.go shares this basename, and each file checks
// its own half of the same OPS-3 rationale. internal/hub's file (and internal/
// ingest's and internal/channel's, the reason this package exists at all)
// brackets a real scenario test with the checker this package exports; this
// file is where that checker's own settle rules and failure diagnostics are
// proven, once, against a recording testing.TB double rather than the real
// *testing.T every other caller passes. Neither file duplicates the other's
// coverage: internal/hub is a consumer test, this is the mechanism's own
// self-test.

// recordingTB is a minimal testing.TB double. It embeds testing.TB itself,
// left nil, so it satisfies the interface without restating every method this
// package's functions do not call — GoroutineBaseline, SettledGoroutineCount
// and AssertNoGoroutineGrowth call only Helper and Errorf, so overriding
// those two is enough; reaching for any other embedded method would panic on
// the nil interface, which is the correct failure for a test exercising more
// than this package actually uses.
type recordingTB struct {
	testing.TB
	messages []string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.messages = append(r.messages, fmt.Sprintf(format, args...))
}

// selfTestOptions keeps this file's own checks fast: a real *testing.T run
// still waits out SettleWindow whenever a goroutine genuinely has not exited,
// and the point below is to prove that wait ends in a reported failure, not
// to spend a production-sized window doing it.
var selfTestOptions = GoroutineOptions{
	SettleWindow: 300 * time.Millisecond,
	PollInterval: 5 * time.Millisecond,
	LeakMessage:  "testsupport self-test: a goroutine that should have exited did not",
}

// TestAGoroutineThatExitsOnItsChannelIsNotReportedAsALeak is the false-positive
// case the package header promises: a goroutine that is still winding down
// the instant its channel closes must not trip the checker.
func TestAGoroutineThatExitsOnItsChannelIsNotReportedAsALeak(t *testing.T) {
	baseline := GoroutineBaseline(t, selfTestOptions)

	exit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		<-exit
		close(done)
	}()

	close(exit)
	<-done

	recorder := &recordingTB{}
	AssertNoGoroutineGrowth(recorder, baseline, selfTestOptions)
	if len(recorder.messages) != 0 {
		t.Fatalf("a goroutine that had already exited on its channel was reported as a leak: %v", recorder.messages)
	}
}

// TestTheCheckerReportsAStackWhenAGoroutineDoesNotExit is the plan's required
// intentional-failure case: without this, AssertNoGoroutineGrowth could
// degrade to "never fails" and every consumer's leak check would be
// decorative. The leaking goroutine here is scoped to this test alone — it is
// released and confirmed exited before the test returns, via a second,
// ordinary call to AssertNoGoroutineGrowth against the real t — so this file
// adds no goroutine that outlives it.
func TestTheCheckerReportsAStackWhenAGoroutineDoesNotExit(t *testing.T) {
	baseline := GoroutineBaseline(t, selfTestOptions)

	started := make(chan struct{})
	release := make(chan struct{})
	go func() {
		close(started)
		<-release
	}()
	<-started

	recorder := &recordingTB{}
	AssertNoGoroutineGrowth(recorder, baseline, selfTestOptions)

	if len(recorder.messages) != 1 {
		t.Fatalf("got %d Errorf calls against a goroutine that had not exited, want exactly 1: %v",
			len(recorder.messages), recorder.messages)
	}
	message := recorder.messages[0]
	if !strings.Contains(message, selfTestOptions.LeakMessage) {
		t.Errorf("failure message does not contain the configured LeakMessage %q:\n%s", selfTestOptions.LeakMessage, message)
	}
	if !strings.Contains(message, "goroutine ") || !strings.Contains(message, ".go:") {
		t.Errorf("failure message does not look like it carries a goroutine stack dump:\n%s", message)
	}

	close(release)
	AssertNoGoroutineGrowth(t, baseline, selfTestOptions)
}
