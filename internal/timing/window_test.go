package timing

import (
	"testing"
	"time"
)

// TestTheMinimumWindowIsThreeTargetDurationsOfWholeSegmentsAndTheGrace states
// the bound's arithmetic at the cadences #607 names, beside the rounding it
// builds on: ceil(3T/d) whole segments, plus DeadlineGraceSegments for the
// watermark the playlist's top waits on (#662). internal/hls's phase sweep is
// what shows each bound holds in a playlist.
func TestTheMinimumWindowIsThreeTargetDurationsOfWholeSegmentsAndTheGrace(t *testing.T) {
	for _, each := range []struct {
		d, want time.Duration
	}{
		{2 * time.Second, 10 * time.Second},
		{1500 * time.Millisecond, 9 * time.Second},
		{1600 * time.Millisecond, 9600 * time.Millisecond},
		{1400 * time.Millisecond, 7 * time.Second},
		{2002 * time.Millisecond, 10010 * time.Millisecond},
		{6006 * time.Millisecond, 30030 * time.Millisecond},
	} {
		if got := MinimumWindow(each.d); got != each.want {
			t.Errorf("MinimumWindow(%s) = %s, want %s", each.d, got, each.want)
		}
	}
}
