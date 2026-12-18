package store

import (
	"testing"
	"time"
)

// TestTheReportedTimeShiftDepthIsTheWindowPlusUnderTwoPartitions is A12's
// gauge read as a value (#984 gap 9, #1167 C2): open_origin_time_shift_depth_seconds
// is what the janitor keeps for the live Configuration, resident partitions
// times the partition S = K·d, and resident is ceil(W/S)+1 (residentPartitions).
// So for a window W the depth is W+S ≤ depth < W+2S: at least one partition
// past the window, never two. The runbook's A12 reading rests on both halves.
//
// spill_test.go's recorder kept every reported depth and nothing read one, so a
// janitor reporting half its depth passed every test (probe B1 survived), and
// one reporting a minute high passed too (probe A22 survived). Both tiers are
// run because the depth is the durable tier's when one is attached and the
// ring's when it is not. The windows are a whole number of partitions, where
// the depth is W+S exactly, and one position past one, where it is W+2S−d, the
// nearest the upper bound gets.
func TestTheReportedTimeShiftDepthIsTheWindowPlusUnderTwoPartitions(t *testing.T) {
	const partition = testPartition * testD

	for _, window := range []time.Duration{4 * partition, 4*partition + testD, 6 * partition} {
		for _, spilled := range []bool{false, true} {
			name := window.String() + map[bool]string{false: " ring only", true: " with a spill tier"}[spilled]
			t.Run(name, func(t *testing.T) {
				reporter := newRecordingReporter()
				var memory *Memory
				if spilled {
					memory, _, _ = spilling(t, window, 0, reporter)
				} else {
					retention := fixedRetention(Retention{Window: window, SegmentDuration: testD})
					memory = NewMemory(Options{Retention: retention, Reporter: reporter})
				}
				// Four windows' worth, so the ring rolls past the window many times.
				writeSegments(t, openSession(t, memory, 0), int64(4*window/testD))

				reporter.mu.Lock()
				depths := append([]time.Duration(nil), reporter.depth...)
				reporter.mu.Unlock()

				if len(depths) == 0 {
					t.Fatalf("four windows of %s written and the janitor reported no depth", window)
				}
				for i, depth := range depths {
					if depth < window+partition || depth >= window+2*partition {
						t.Errorf("reported time-shift depth %d of %d is %s for a %s window of %s "+
							"partitions: want [%s, %s), the window plus at least one partition and "+
							"under two, or A12 reads a store the channel did not configure (all: %v)",
							i, len(depths), depth, window, partition,
							window+partition, window+2*partition, depths)
						break
					}
				}
			})
		}
	}
}
