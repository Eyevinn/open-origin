package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestASegmentDurationChangeAcrossARestartWritesNearTheRestart is #559: a
// channel restarted over a surviving log on a different segmentDuration mints a
// Configuration on a new grid, and the predecessor's handover it is pushed past
// is a position on the old one. Compared raw, a 2 s position read as a 4 s one is
// decades ahead, so the new Interval anchored in 2083 and every unit and every
// filler position fell below its handover: nothing was written at all.
//
// The fixture runs once on d1 from sinkEpoch and again, on the same store and
// the same in-process log, on d2 twenty seconds later — the shape a SIGHUP or a
// PUT that changes a restart field takes.
func TestASegmentDurationChangeAcrossARestartWritesNearTheRestart(t *testing.T) {
	for _, change := range []struct{ d1, d2 time.Duration }{
		{2 * time.Second, 4 * time.Second},
		{2 * time.Second, 6 * time.Second},
		{4 * time.Second, 2 * time.Second},
	} {
		t.Run(change.d1.String()+"_to_"+change.d2.String(), func(t *testing.T) {
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })

			first := runOnSegmentDuration(t, segments, events, sinkEpoch, change.d1)
			restart := sinkEpoch.Add(20 * time.Second)
			second := runOnSegmentDuration(t, segments, events, restart, change.d2)

			if first.ConfigID() == second.ConfigID() {
				t.Fatalf("both runs are Configuration %d; a segmentDuration change must mint one", first.ConfigID())
			}
			published := publishedBy(t, events, "ch-a")
			oldGrid, oldAnchor := configurationOf(t, published, first.ConfigID())
			newGrid, newAnchor := configurationOf(t, published, second.ConfigID())

			// Within one new d of the restart: the stream's anchor, snapped down to
			// the new grid, with nothing in front of it to push it past.
			if lag := newAnchor.Sub(restart); lag < -change.d2 || lag > change.d2 {
				t.Errorf("Configuration %d's Interval anchored at %s, %s from the restart at %s; want within %s",
					second.ConfigID(), newAnchor.UTC().Format(time.RFC3339), lag,
					restart.UTC().Format(time.RFC3339), change.d2)
			}

			oldWritten := segments.SegmentNumbers(api.TrackRef{Channel: "ch-a", ConfigID: first.ConfigID(), Track: "v720"})
			newWritten := segments.SegmentNumbers(api.TrackRef{Channel: "ch-a", ConfigID: second.ConfigID(), Track: "v720"})
			if len(oldWritten) == 0 {
				t.Fatalf("the first run on %s wrote no v720 segments (anchored at %s)", change.d1, oldAnchor)
			}
			if len(newWritten) == 0 {
				t.Fatalf("the second run on %s wrote no v720 segments under Configuration %d (anchored at %s)",
					change.d2, second.ConfigID(), newAnchor.UTC().Format(time.RFC3339))
			}

			// Judged by instant, because the two grids number the same instant
			// differently: the new Configuration's first position begins at or
			// after the end of the old one's last.
			oldEnd := timing.InstantOfSegment(oldGrid, slices.Max(oldWritten)+1)
			newStart := timing.InstantOfSegment(newGrid, slices.Min(newWritten))
			if newStart.Before(oldEnd) {
				t.Errorf("Configuration %d's first segment begins at %s, inside Configuration %d's last, which ends at %s",
					second.ConfigID(), newStart.UTC().Format(time.RFC3339), first.ConfigID(),
					oldEnd.UTC().Format(time.RFC3339))
			}
		})
	}
}

// runOnSegmentDuration is runTrunkOn on a declared segmentDuration of d.
func runOnSegmentDuration(
	t *testing.T, segments *store.Memory, events *timeline.InProcess, base time.Time, d time.Duration,
) *Sink {
	t.Helper()

	options := sinkOptions(segments, events, base)
	options.SegmentDuration = d
	sink := NewSink(options)
	media, sourceEvents, err := syntheticSource(readFixture(t), base)(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Fatalf("Drain on d=%s: %v", d, err)
	}
	return sink
}

// configurationOf is the grid a Configuration opened on and the instant its
// earliest Interval anchored at.
func configurationOf(t *testing.T, events []api.TimelineEvent, id api.ConfigID) (api.GridConfig, time.Time) {
	t.Helper()

	var grid api.GridConfig
	var anchored time.Time
	for _, event := range events {
		switch e := event.(type) {
		case api.ConfigurationOpened:
			if e.ConfigID == id && grid == (api.GridConfig{}) {
				grid = e.Grid
			}
		case api.IntervalOpened:
			if e.ConfigID == id && anchored.IsZero() {
				anchored = e.Anchor.At
			}
		}
	}
	if grid == (api.GridConfig{}) || anchored.IsZero() {
		t.Fatalf("Configuration %d has no ConfigurationOpened or no IntervalOpened on the log", id)
	}
	return grid, anchored
}
