package demux

import (
	"testing"
	"time"
)

// TestTheArrivalSilenceBoundIsTwiceThePATInterval pins MaxArrivalSilence to
// the literal its derivation gives (#2672 item 6, #2677): twice TR 101 290's
// 500 ms PAT interval, 1 s, the silence after which the next packet on an
// input is stamped as a tear.
func TestTheArrivalSilenceBoundIsTwiceThePATInterval(t *testing.T) {
	if MaxArrivalSilence != time.Second {
		t.Errorf("MaxArrivalSilence is %s, want 1s: twice TR 101 290's 500 ms PAT interval", MaxArrivalSilence)
	}
}
