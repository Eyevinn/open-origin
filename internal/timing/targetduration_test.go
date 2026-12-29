package timing

import (
	"testing"
	"time"
)

// EXT-X-TARGETDURATION is d rounded to the nearest second with a floor of one,
// and the loader's window bound counts in it (dev-523), so both read this one
// function.
func TestTargetDurationRoundsToTheNearestSecondAndIsNeverZero(t *testing.T) {
	t.Parallel()
	for _, each := range []struct {
		d, want time.Duration
	}{
		{2 * time.Second, 2 * time.Second},
		{2002 * time.Millisecond, 2 * time.Second},
		{1600 * time.Millisecond, 2 * time.Second},
		{1500 * time.Millisecond, 2 * time.Second},
		{1499 * time.Millisecond, time.Second},
		{400 * time.Millisecond, time.Second},
		{time.Millisecond, time.Second},
		{2500 * time.Millisecond, 3 * time.Second},
	} {
		if got := TargetDuration(each.d); got != each.want {
			t.Errorf("TargetDuration(%s) = %s, want %s", each.d, got, each.want)
		}
	}
}
