package timing

import (
	"testing"
	"time"
)

// TestTheMinimumWindowIsThreeTargetDurationsOfWholeSegments states the bound's
// arithmetic at the cadences #607 names, beside the rounding it builds on.
// internal/hls's phase sweep is what shows each bound holds in a playlist.
func TestTheMinimumWindowIsThreeTargetDurationsOfWholeSegments(t *testing.T) {
	for _, each := range []struct {
		d, want time.Duration
	}{
		{2 * time.Second, 6 * time.Second},
		{1500 * time.Millisecond, 6 * time.Second},
		{1600 * time.Millisecond, 6400 * time.Millisecond},
		{1400 * time.Millisecond, 4200 * time.Millisecond},
		{2002 * time.Millisecond, 6006 * time.Millisecond},
		{6006 * time.Millisecond, 18018 * time.Millisecond},
	} {
		if got := MinimumWindow(each.d); got != each.want {
			t.Errorf("MinimumWindow(%s) = %s, want %s", each.d, got, each.want)
		}
	}
}
