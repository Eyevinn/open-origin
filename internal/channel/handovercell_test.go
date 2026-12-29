package channel

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A track with nothing in the handover cell (dev-859). Both documents list every
// track of a Configuration from its handover, so a track whose first unit under
// the successor opens a later position must have the positions between recorded
// missing rather than listed bare and answered 404 (PKG-5). The other side of the
// rule: a resumed ConfigID must not mark EXT-X-GAP over positions the store
// already holds (dev-21), whether the resume reads the log or only the volume.
// internal/packager's handover_test.go proves the rule at the packager.

// TestATrackWithNothingInTheHandoverCellIsListedAsAGap is dev-859. Both documents
// list every track of a Configuration from its handover. A track whose first
// unit under the successor opens a later position (an audio leg whose units
// resume one cell later, as a-main's did on a failover that replayed the
// standby's held units) has no segment at the handover and, before the fix, no
// row either: the position was listed bare and answered 404 (PKG-5).
//
// The issue's shape is mid-cell: the change lands in the cell its predecessor
// has just concealed and published cut short, and the successor opens in that
// same cell, where the video leg's lost head already gets dev-719's row. On a cell
// boundary the predecessor publishes nothing in the successor's first cell, and
// the audio leg's hole was listed bare all the same: the collision is not the
// cause.
func TestATrackWithNothingInTheHandoverCellIsListedAsAGap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		changeAt int // the frame the new sets ride on; a-main is silent from it to the cell's end
	}{
		{name: "in the predecessor's last published cell", changeAt: reconfGOP + reconfGOP/2},
		{name: "on a cell boundary", changeAt: 2 * reconfGOP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			silentFrom := int64(tc.changeAt) * reconfVideoStep
			silentTo := int64((tc.changeAt/reconfGOP+1)*reconfGOP) * reconfVideoStep

			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })
			sink := NewSink(sinkOptions(segments, events, sinkEpoch))

			in := make(chan api.MediaUnit)
			go func() {
				defer close(in)
				for _, unit := range reconfigureUnitsChangingAt(sinkEpoch, tc.changeAt) {
					if unit.TrackID == "a-main" && unit.PTS >= silentFrom && unit.PTS < silentTo {
						continue
					}
					in <- unit
				}
			}()
			if err := sink.Drain(t.Context(), in, nil); err != nil {
				t.Fatalf("Drain: %v", err)
			}
			run := trunkRun{sink: sink, segments: segments, events: events}

			if got := run.ConfigID(); got != 2 {
				t.Fatalf("the sink ended writing under Configuration %d, want 2", got)
			}
			grid := run.grid(t)
			cell := grid.Segment(grid.TicksSince(sinkEpoch.Add(time.Duration(tc.changeAt)*time.Second/25),
				grid.Config().Timescale))
			stored := storedSegmentsUnderConfig(t, run.segments, 2, "a-main")
			if len(stored) == 0 || stored[0] <= cell {
				t.Fatalf("Configuration 2 holds a-main positions %v; the case is about a first one past %d", stored, cell)
			}

			marked := false
			for _, event := range publishedBy(t, run.events, "ch-a") {
				if missing, ok := event.(api.SegmentsMissing); ok && missing.ConfigID == 2 && missing.Track == "a-main" &&
					missing.From <= cell && cell < missing.To {
					marked = true
				}
			}
			if !marked {
				t.Errorf("no SegmentsMissing row of Configuration 2 covers a-main position %d, which holds nothing", cell)
			}

			end := sinkEpoch.Add(8 * time.Second)
			listed := 0
			for at := end; at.Before(end.Add(60 * time.Second)); at = at.Add(time.Second) {
				origin := originAt(t, run.segments, run.events, at)
				// retiredAdvertised reads v720's playlist and every representation of
				// timeline.mpd; a-main's playlist is read here.
				ads := append(retiredAdvertised(t, origin, at, 2), playlistAdvertised(origin, at, "a-main", 2)...)
				for _, ad := range ads {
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
		})
	}
}

// playlistAdvertised is every segment URL of one Configuration that one track's
// HLS media playlist lists without a gap at one view instant.
func playlistAdvertised(origin *output.Origin, at time.Time, track string, id api.ConfigID) []advertised {
	prefix := "/channels/ch-a/" + strconv.FormatUint(uint64(id), 10) + "/"
	var out []advertised
	gap := false
	body := served(origin, "/channels/ch-a/hls/"+track+".m3u8?nowMS="+decimal(at.UnixMilli()))
	for _, line := range strings.Split(string(body), "\n") {
		switch {
		case line == "#EXT-X-GAP":
			gap = true
		case strings.HasSuffix(line, ".m4s"):
			path := "/channels/ch-a/" + strings.TrimPrefix(line, "../")
			if !gap && strings.HasPrefix(path, prefix) {
				out = append(out, advertised{document: track + ".m3u8", path: path})
			}
			gap = false
		}
	}
	return out
}

// TestAResumedTrackStartingPastTheHandoverGapsNothingTheStoreHolds is the
// other side of dev-859's rule. A process that resumes the same ConfigID inside
// the cell its predecessor's teardown completed short hands over in a cell the
// store already holds under that namespace. A track whose first unit then lands
// one cell later must not be ruled missing from the handover: that would
// advertise EXT-X-GAP over a position the origin serves (dev-21). Its skipped
// positions start above what the namespace already holds, which a resume reads
// off the log's watermarks when the log survived and off the volume's packs
// when only the volume did.
func TestAResumedTrackStartingPastTheHandoverGapsNothingTheStoreHolds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// runs returns the first run's store and log, and a function giving the
		// second run's once the first has stopped.
		runs func(t *testing.T) (*store.Memory, *timeline.InProcess, func() (*store.Memory, *timeline.InProcess))
	}{
		{"over a surviving log", func(t *testing.T) (*store.Memory, *timeline.InProcess, func() (*store.Memory, *timeline.InProcess)) {
			segments, events := store.NewMemory(store.Options{}), newEvents(t)
			return segments, events, func() (*store.Memory, *timeline.InProcess) { return segments, events }
		}},
		{"over the volume alone", func(t *testing.T) (*store.Memory, *timeline.InProcess, func() (*store.Memory, *timeline.InProcess)) {
			dir := t.TempDir()
			segments, spill := spillingStore(t, dir)
			return segments, newEvents(t), func() (*store.Memory, *timeline.InProcess) {
				sealed(t, spill)
				return resumedStore(t, dir), newEvents(t)
			}
		}},
		// The log survives in the timeline's database and the watermarks do not,
		// so what the namespace holds is read off the packs (packagedThrough, dev-2259).
		{"over the timeline database", func(t *testing.T) (*store.Memory, *timeline.InProcess, func() (*store.Memory, *timeline.InProcess)) {
			dir := t.TempDir()
			segments, spill := spillingStore(t, dir)
			events := durableEvents(t, dir)
			return segments, events, func() (*store.Memory, *timeline.InProcess) {
				sealed(t, spill)
				_ = events.Close()
				return resumedStore(t, dir), durableEvents(t, dir)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			units := readFixture(t)
			segments, events, restart := tc.runs(t)

			first := startTrunkOn(t, sinkEpoch, segments, events)
			first.feed(units)
			if err := first.stop(); err != nil {
				t.Fatalf("the first run: %v", err)
			}
			grid := first.written().grid(t).Config()
			held := storedPositions(first.written(), "a-main")
			if len(held) == 0 {
				t.Fatal("the first run stored no a-main position")
			}
			last := slices.Max(held)

			// Restarted inside the cell the first run last completed, with a-main
			// silent for the rest of that cell. The first unit anchors the run
			// with its presentation time at the start of the cell it arrives in
			// (ADR-0002), so that cell's media is the first d of presentation
			// time from it.
			restartAt := timing.InstantOfSegment(grid, last).Add(100 * time.Millisecond)
			shifted := afterOutage(units, restartAt.Sub(sinkEpoch))
			cellEnd := shifted[0].pts + timing.TicksIn(sinkSegment, timing.MPEG2TSTimescale)
			var sets *api.ParamSets
			resumed := make([]fixtureUnit, 0, len(shifted))
			for _, unit := range shifted {
				if unit.track == "a-main" && unit.pts < cellEnd {
					if unit.paramSets != nil {
						sets = unit.paramSets
					}
					continue
				}
				if unit.track == "a-main" && sets != nil {
					unit.paramSets, sets = sets, nil
				}
				resumed = append(resumed, unit)
			}
			segments, events = restart()
			second := startTrunkOn(t, restartAt, segments, events)
			second.feed(resumed)
			if err := second.stop(); err != nil {
				t.Fatalf("the second run: %v", err)
			}
			if got := second.sink.ConfigID(); got != 1 {
				t.Fatalf("the restarted run opened Configuration %d, want the same 1; this test is about a resume", got)
			}
			after := storedPositions(second.written(), "a-main")
			if slices.Max(after) <= last {
				t.Fatalf("the restarted run stored no a-main position above %d (%v); the case is a first unit past it",
					last, after)
			}

			// Both runs' positions: the second run's store need not list the
			// first run's packs, and the origin serves them all the same.
			stored := append(slices.Clone(held), after...)
			origin := originOver(t, second)
			at := timing.InstantOfSegment(grid, slices.Max(after)+1).Add(100 * time.Millisecond)
			body, code := probePlaylist(origin, "a-main", decimal(at.UnixMilli()))
			if code != http.StatusOK {
				t.Fatalf("a-main.m3u8 answered %d", code)
			}
			for seg, gap := range advertisedGapModes(body) {
				if gap && slices.Contains(stored, seg) {
					t.Errorf("a-main.m3u8 marks %d EXT-X-GAP and the store holds it under Configuration 1; "+
						"a client is told to skip media the origin serves (dev-21)\n%s", seg, body)
				}
			}
		})
	}
}
