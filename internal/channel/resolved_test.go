package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
)

// The resolved-through checkpoint as a channel publishes it. Three other
// packages have a resolved_test.go (same basename): internal/output renders an
// origin's documents from it, internal/packager's backstop publishes each
// position it rules, and internal/timeline holds the checkpoint's own rules.

// TestOnlyAPDTChannelPublishesWhatItRuled: the resolved-through checkpoint the
// renderers read in place of a clock is published on the hls-program-date-time
// anchor, for every track, and on no other, whose documents then render from
// the wall clock exactly as before (dev-1343).
func TestOnlyAPDTChannelPublishesWhatItRuled(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name     string
		frontier *inputclock.Frontier
	}{
		{"on the hls-program-date-time anchor", inputclock.NewFrontier(60*time.Second, sinkSegment)},
		{"on the wall clock (no Frontier)", nil},
	} {
		t.Run(row.name, func(t *testing.T) {
			run := startFrontierRun(t, 0, 0, row.frontier)
			if row.frontier != nil {
				run.listed(run.clock.Now())
			}
			run.feedUnits(run.units(run.feed[:run.half], 0))
			run.starve(sinkSegment)
			_ = run.events()

			ruled := run.starvedRun.events.ResolvedThrough("ch-a", run.sink.ConfigID())
			if row.frontier == nil {
				if ruled != nil {
					t.Fatalf("a channel on the wall clock published rulings %v, want none", ruled)
				}
				return
			}
			for _, track := range ladderTracks() {
				if _, published := ruled[track.id]; !published {
					t.Errorf("track %s published no ruling on the PDT anchor: %v", track.id, ruled)
				}
			}
		})
	}
}
