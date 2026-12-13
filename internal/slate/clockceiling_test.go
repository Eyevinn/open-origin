package slate

import (
	"testing"
	"time"
)

// TestTheOverlayClockStopsAtNinetyNineHoursFiftyNineMinutesFiftyNineSeconds is
// the clamp at appearance.go's clockCeiling, held on both sides. The overlay is
// laid out once, for a fixed-width HH:MM:SS, so a clock that read 100:00:00 would
// be a character wider than the scale chosen for it. The goldens run at 3 h 25 m,
// so nothing else reached the ceiling. The strings are written out and not taken
// from the constant.
func TestTheOverlayClockStopsAtNinetyNineHoursFiftyNineMinutesFiftyNineSeconds(t *testing.T) {
	for _, c := range []struct {
		elapsed time.Duration
		want    string
	}{
		{99*time.Hour + 59*time.Minute + 58*time.Second, "99:59:58"},
		{99*time.Hour + 59*time.Minute + 59*time.Second, "99:59:59"},
		{100 * time.Hour, "99:59:59"},
		{5 * 24 * time.Hour, "99:59:59"},
		{-time.Second, "00:00:00"},
	} {
		if got := clock(c.elapsed); got != c.want {
			t.Errorf("clock(%s) = %q, want %q", c.elapsed, got, c.want)
		}
	}
}
