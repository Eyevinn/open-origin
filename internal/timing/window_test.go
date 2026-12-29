package timing

import (
	"testing"
	"time"
)

// TestTheMinimumWindowIsThreeTargetDurationsOfWholeSegmentsAndTheGrace states
// the bound's arithmetic at the cadences dev-607 names, beside the rounding it
// builds on: ceil(3T/d) whole segments, plus DeadlineGraceSegments for the
// watermark the playlist's top waits on (dev-662). internal/hls's phase sweep is
// what shows each bound holds in a playlist.
func TestTheMinimumWindowIsThreeTargetDurationsOfWholeSegmentsAndTheGrace(t *testing.T) {
	t.Parallel()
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

// TestTheMinimumThumbnailWindowIsThreeTargetDurationsOfWholeSheetsAndTheGrace
// is the same arithmetic on the sheet grid (dev-1162): ceil(3T/S) sheets of S =
// SheetSpan·d, T = TargetDuration(S), plus DeadlineGraceSegments·d. internal/hls's
// image phase sweep shows the bound holds in a playlist.
func TestTheMinimumThumbnailWindowIsThreeTargetDurationsOfWholeSheetsAndTheGrace(t *testing.T) {
	t.Parallel()
	for _, each := range []struct {
		d, want time.Duration
	}{
		{2 * time.Second, 94 * time.Second},                  // k 5, S 30s, T 30s: 3 sheets
		{3200 * time.Millisecond, 121600 * time.Millisecond}, // k 3, S 28.8s, T 29s: 4 sheets
		{6 * time.Second, 120 * time.Second},                 // k 2, S 36s, T 36s: 3 sheets
	} {
		if got := MinimumThumbnailWindow(each.d); got != each.want {
			t.Errorf("MinimumThumbnailWindow(%s) = %s, want %s", each.d, got, each.want)
		}
	}
}
