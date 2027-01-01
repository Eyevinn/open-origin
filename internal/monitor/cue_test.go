package monitor

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

func TestACueSaysWhatItAnnouncesAndWhen(t *testing.T) {
	at := time.Date(2026, 12, 31, 12, 0, 10, 0, time.UTC)
	for section, want := range map[string]string{
		// TSDuck 3.46's: a splice_insert out for 30 s, a cancellation, and a
		// time_signal that ends a placement opportunity.
		"FC302500000000000000FFF01405000012347FEFFE000DBBA0FE002932E0000100000000FEF4F623":     "SCTE-35: a break starts (event 4660, 30s planned) at 2026-12-31T12:00:10Z",
		"FC301600000000000000FFF0050500001234FF00001945FF60":                                   "SCTE-35: a cue is cancelled (event 4660) at 2026-12-31T12:00:10Z",
		"FC302700000000000000FFF00506FE0036EE800011020F43554549000000087FBF000035010161ED0AAA": "SCTE-35: a break ends (event 8, segmentation type 0x35) at 2026-12-31T12:00:10Z",
	} {
		raw, err := hex.DecodeString(section)
		if err != nil {
			t.Fatal(err)
		}
		if got := describe(api.SpliceCue{Section: raw, Splice: at}, false); got != want {
			t.Errorf("the events route says %q, want %q", got, want)
		}
	}
}
