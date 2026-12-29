package live

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// Concern: waitUntil, the poll of a fact that gives up at the run's own
// deadline, shared by the pure layer (heldfetch_test.go) and the live one
// (dev-2185).

// waitUntilPoll is how often waitUntil reads its fact, so no latency it sees is
// known to finer than this.
const waitUntilPoll = 50 * time.Millisecond

// waitUntil polls done every waitUntilPoll until it holds, and gives up at the
// run's own deadline. Untagged, so the pure layer (heldfetch_test.go) and the
// live one share it (dev-2185).
func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
		time.Sleep(waitUntilPoll)
	}
}
