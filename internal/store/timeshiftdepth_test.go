package store

import (
	"testing"
	"time"
)

// TestTheReportedTimeShiftDepthIsAtLeastTheWindow is A12's gauge read as a
// value (#984 gap 9): fluxpackr_time_shift_depth_seconds is what the janitor
// keeps for the live Configuration, and the runbook's reading of it — at least
// the window by construction (docs/runbook.md, A12) — is a claim about the
// number the store reports, not about the partitions it happens to evict.
//
// spill_test.go's recorder kept every reported depth and nothing read one, so a
// janitor reporting half its depth passed every test (probe B1 survived). Both
// tiers are run because the depth is the durable tier's when one is attached
// and the ring's when it is not, and the report must be the window either way.
func TestTheReportedTimeShiftDepthIsAtLeastTheWindow(t *testing.T) {
	// Six partitions of testD at partitionSize(testD) = testPartition, so the
	// window is several partitions deep and the ring rolls past it many times.
	const window = 6 * testPartition * testD
	const written = 4 * window / testD

	for _, spilled := range []bool{false, true} {
		name := map[bool]string{false: "ring only", true: "with a spill tier"}[spilled]
		t.Run(name, func(t *testing.T) {
			reporter := newRecordingReporter()
			var memory *Memory
			if spilled {
				memory, _, _ = spilling(t, window, 0, reporter)
			} else {
				retention := fixedRetention(Retention{Window: window, SegmentDuration: testD})
				memory = NewMemory(Options{Retention: retention, Reporter: reporter})
			}
			writeSegments(t, openSession(t, memory, 0), int64(written))

			reporter.mu.Lock()
			depths := append([]time.Duration(nil), reporter.depth...)
			reporter.mu.Unlock()

			if len(depths) == 0 {
				t.Fatalf("%d segments over %s of window and the janitor reported no depth", written, window)
			}
			for i, depth := range depths {
				if depth < window {
					t.Errorf("reported time-shift depth %d of %d is %s, below the %s window the "+
						"channel declared: A12 would page on a store keeping everything it was "+
						"asked to (all: %v)", i, len(depths), depth, window, depths)
					break
				}
			}
		})
	}
}
