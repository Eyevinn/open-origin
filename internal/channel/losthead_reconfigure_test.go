package channel

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A reconfiguration committed on a unit that is not a sync sample (dev-719). The
// new Configuration opens at that unit's position and the packager drops the
// position's head (loseHead), so under pad or short that position holds nothing.
// It must be recorded missing and marked a gap in both documents, not listed as a
// segment that answers 404 (PKG-5).

// TestAReconfigurationOnAPFrameListsNoPositionThatAnswers404 is dev-719: a
// reconfiguration committed on a unit that is not a sync sample — a redundancy
// leg whose sets ride its first forwarded unit, an eRTMP sequence header or a
// CMAF-Ingest header mid-GOP — opens the new Configuration at that unit's
// position, and the packager drops the position's head (loseHead). Under pad or
// short nothing is opened for it, so the position is the new Configuration's
// first and holds nothing.
//
// It must be judged missing, as loseHead promises: a SegmentsMissing row, and
// both documents marking it a gap rather than listing a segment that answers
// 404 (PKG-5). Before the fix neither the jump-over rule nor the backstop saw
// it, because both start from the track's expected position and a fragmenter
// that has completed nothing has none.
func TestAReconfigurationOnAPFrameListsNoPositionThatAnswers404(t *testing.T) {
	t.Parallel()
	// Frame 75 is mid-GOP: the GOPs open at 0, 50, 100 and 150.
	const changeAt = reconfGOP + reconfGOP/2
	run := runReconfigureChangingAt(t, changeAt)

	if got := run.ConfigID(); got != 2 {
		t.Fatalf("the sink ended writing under Configuration %d, want 2", got)
	}
	grid := run.grid(t)
	lost := grid.Segment(grid.TicksSince(sinkEpoch.Add(time.Duration(changeAt)*time.Second/25), grid.Config().Timescale))

	stored := storedSegmentsUnderConfig(t, run.segments, 2, "v720")
	if slices.Contains(stored, lost) {
		t.Fatalf("Configuration 2 holds v720 position %d, whose head was lost; the case is about one it does not", lost)
	}
	if len(stored) == 0 {
		t.Fatal("Configuration 2 produced no v720 position; the boundary has to have content after it to be about")
	}

	marked := false
	for _, event := range publishedBy(t, run.events, "ch-a") {
		if missing, ok := event.(api.SegmentsMissing); ok && missing.ConfigID == 2 && missing.Track == "v720" &&
			missing.From <= lost && lost < missing.To {
			marked = true
		}
	}
	if !marked {
		t.Errorf("no SegmentsMissing row of Configuration 2 covers v720 position %d, whose head was lost", lost)
	}

	end := sinkEpoch.Add(8 * time.Second)
	listed := 0
	for at := end; at.Before(end.Add(60 * time.Second)); at = at.Add(time.Second) {
		origin := originAt(t, run.segments, run.events, at)
		for _, ad := range retiredAdvertised(t, origin, at, 2) {
			listed++
			if code := status(origin, ad.path); code != http.StatusOK {
				t.Errorf("at %s, %s lists %s of Configuration 2, which answers %d",
					at.UTC().Format(time.RFC3339), ad.document, ad.path, code)
			}
		}
	}
	if listed == 0 {
		t.Fatal("the documents listed no position of Configuration 2")
	}

	// retiredAdvertised skips gap entries, so the gap itself is asserted here:
	// the position stays in the media playlist, tagged, rather than dropped.
	origin := originAt(t, run.segments, run.events, end)
	playlist := string(served(origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+decimal(end.UnixMilli())))
	uri := "../2/v720/" + strconv.FormatInt(lost, 10) + ".m4s"
	gap, found := false, false
	for _, line := range strings.Split(playlist, "\n") {
		if line == "#EXT-X-GAP" {
			gap = true
		}
		if strings.HasSuffix(line, ".m4s") {
			if line == uri {
				found = true
				break
			}
			gap = false
		}
	}
	if !found || !gap {
		t.Errorf("v720.m3u8 lists %s %v with EXT-X-GAP %v, want it listed as a gap:\n%s", uri, found, gap, playlist)
	}
}
