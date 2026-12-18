package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// A door is handed a grid only on an inherited anchor (ING-14): a CMAF-Ingest
// channel left on the default arrival-time numbers from arrival instants, so a
// fragment boundary between two grid positions costs it nothing and a door that
// refused one (off-grid) would break a channel that works today.
func TestSegmentDurationForHandsADoorAGridOnlyOnAnInheritedAnchor(t *testing.T) {
	t.Parallel()
	cfg := config.ChannelConfig{SegmentDuration: config.Duration(2 * time.Second)}
	for _, tc := range []struct {
		anchor string
		want   time.Duration
	}{
		{config.AnchorArrivalTime, 0},
		{config.AnchorCMAFIngestTfdt, 2 * time.Second},
		{config.AnchorHLSProgramDateTime, 2 * time.Second},
	} {
		cfg.AnchorSource = tc.anchor
		if got := segmentDurationFor(inheritedTimeline(cfg), cfg); got != tc.want {
			t.Errorf("anchorSource %q: door grid = %v, want %v", tc.anchor, got, tc.want)
		}
	}
}
