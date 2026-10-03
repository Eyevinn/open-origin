package channel

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/output"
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
// The fixture runs once on d1 from sinkEpoch, stopping just after its last unit
// (at 6.016 s), and again, on the same store and the same in-process log, on d2
// later: the shape a SIGHUP or a PUT that changes a restart field takes. Twenty
// seconds later, and also less than one old d later, which is #611: on a
// coarser grid the restart lands in a cell that began before the old run's last
// complete position ended. Pushed past only the predecessor's first position,
// the successor took over inside it, the old Period was bounded below a
// position its playlist had listed, and the new Period began before the end of
// content a client may already have played.
//
// What the user decided on 2026-10-02 is the coarser grid only, and the rows
// hold the other side of it too: a successor takes over no later than the
// decision implies, so it drops none of its own media beyond that, and a finer
// grid keeps the behaviour it had (4 s to 2 s loses the old run's drained
// partial cell, which nothing had listed).
func TestASegmentDurationChangeAcrossARestartWritesNearTheRestart(t *testing.T) {
	for _, change := range []struct{ d1, d2, restart time.Duration }{
		{2 * time.Second, 4 * time.Second, 20 * time.Second},
		{2 * time.Second, 6 * time.Second, 20 * time.Second},
		{4 * time.Second, 2 * time.Second, 20 * time.Second},
		{2 * time.Second, 4 * time.Second, 6500 * time.Millisecond},
		{2 * time.Second, 4 * time.Second, 7 * time.Second},
		{2 * time.Second, 4 * time.Second, 7500 * time.Millisecond},
		{2 * time.Second, 6 * time.Second, 6500 * time.Millisecond},
		{2 * time.Second, 6 * time.Second, 7 * time.Second},
		{2 * time.Second, 6 * time.Second, 7500 * time.Millisecond},
		{4 * time.Second, 2 * time.Second, 7 * time.Second},
	} {
		t.Run(change.d1.String()+"_to_"+change.d2.String()+"_at_"+change.restart.String(), func(t *testing.T) {
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })

			first, stopped := runOnSegmentDuration(t, segments, events, sinkEpoch, change.d1)
			// What a player held when the first run stopped.
			listed := playlistListed(t, segments, events, stopped)[first.ConfigID()]
			if len(listed) == 0 {
				t.Fatalf("the first run on %s had listed nothing when it stopped at %s", change.d1, stopped)
			}
			restart := sinkEpoch.Add(change.restart)
			second, ended := runOnSegmentDuration(t, segments, events, restart, change.d2)

			if first.ConfigID() == second.ConfigID() {
				t.Fatalf("both runs are Configuration %d; a segmentDuration change must mint one", first.ConfigID())
			}
			published := publishedBy(t, events, "ch-a")
			oldGrid, _ := configurationOf(t, published, first.ConfigID())
			newGrid, newAnchor := configurationOf(t, published, second.ConfigID())
			if written := segments.SegmentNumbers(api.TrackRef{Channel: "ch-a", ConfigID: second.ConfigID(),
				Track: "v720"}); len(written) == 0 {
				t.Fatalf("the second run on %s wrote no v720 segments under Configuration %d (anchored at %s)",
					change.d2, second.ConfigID(), newAnchor.UTC().Format(time.RFC3339))
			}

			// The MPD after the restart: the old Period runs to the new one's
			// start, so it lists a position of its own only if the position
			// ends by then. Every position listed when the first run stopped
			// is still listed, and so the new Period begins at or after the
			// end of them.
			newStart := periodStart(t, segments, events, ended, second.ConfigID())
			listedEnd := timing.InstantOfSegment(oldGrid, listed[len(listed)-1]+1)
			if newStart.Before(listedEnd) {
				t.Errorf("Configuration %d's Period begins at %s, so Configuration %d's Period no longer lists "+
					"positions %d to %d, which it listed when the first run stopped; they end at %s",
					second.ConfigID(), newStart.UTC().Format(time.RFC3339), first.ConfigID(),
					timing.SegmentAt(oldGrid, newStart), listed[len(listed)-1], listedEnd.UTC().Format(time.RFC3339))
			}

			// And no later than that requires: the cell the restart arrived in,
			// or on a coarser grid the first cell at or after that end.
			arrived := timing.InstantOfSegment(newGrid, timing.SegmentAt(newGrid, restart))
			latest := arrived
			if cleared := ceilOnGrid(newGrid, listedEnd); cleared.After(latest) {
				latest = cleared
			}
			if newStart.After(latest) {
				t.Errorf("Configuration %d's Period begins at %s, past %s, the latest the decision allows; "+
					"the successor dropped its own media from %s on", second.ConfigID(),
					newStart.UTC().Format(time.RFC3339), latest.UTC().Format(time.RFC3339),
					restart.UTC().Format(time.RFC3339))
			}
		})
	}
}

// runOnSegmentDuration is runTrunkOn on a declared segmentDuration of d. The run
// stops a moment after its last unit, which is the instant it reports: the
// clock is moved there before the source ends, so the Interval closes when a
// stop at that moment would close it.
func runOnSegmentDuration(
	t *testing.T, segments *store.Memory, events *timeline.InProcess, base time.Time, d time.Duration,
) (*Sink, time.Time) {
	t.Helper()

	units := readFixture(t)
	options := sinkOptions(segments, events, base)
	options.SegmentDuration = d
	clock := timing.NewScriptedClock(base)
	options.Clock = clock
	sink := NewSink(options)
	media, sourceEvents, err := syntheticSource(units, base)(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	var last time.Duration
	for _, unit := range units {
		last = max(last, unit.arrivalOffset)
	}
	stop := base.Add(last + 10*time.Millisecond)
	stopped := make(chan api.MediaUnit)
	go func() {
		defer close(stopped)
		for unit := range media {
			stopped <- unit
		}
		clock.Advance(stop.Sub(clock.Now()))
	}()
	if err := sink.Drain(t.Context(), stopped, nil); err != nil {
		t.Fatalf("Drain on d=%s: %v", d, err)
	}
	return sink, stop
}

// playlistListed is the v720 positions the HLS media playlist lists without a
// gap at one instant, by Configuration: what a player could have fetched then.
// Before a reconfiguration it is the same run the MPD's one Period lists; after
// one, the playlist moves to the new Configuration, so the old run's fate is
// read off the MPD (periodStart).
func playlistListed(t *testing.T, segments *store.Memory, events *timeline.InProcess,
	at time.Time) map[api.ConfigID][]int64 {
	t.Helper()

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(at),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	playlist := string(fetch(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+decimal(at.UnixMilli())))
	listed := map[api.ConfigID][]int64{}
	gap := false
	for _, line := range strings.Split(playlist, "\n") {
		switch {
		case line == "#EXT-X-GAP":
			gap = true
		case strings.HasSuffix(line, ".m4s"):
			parts := strings.Split(strings.TrimSuffix(line, ".m4s"), "/")
			id, idErr := strconv.ParseUint(parts[len(parts)-3], 10, 64)
			seg, segErr := strconv.ParseInt(parts[len(parts)-1], 10, 64)
			if idErr != nil || segErr != nil {
				t.Fatalf("v720's playlist lists %q", line)
			}
			if !gap {
				listed[api.ConfigID(id)] = append(listed[api.ConfigID(id)], seg)
			}
			gap = false
		}
	}
	return listed
}

// periodStart is where the MPD at one instant starts a Configuration's Period:
// the availabilityStartTime, which every grid here shares at the epoch, plus
// the Period's start.
func periodStart(t *testing.T, segments *store.Memory, events *timeline.InProcess, at time.Time,
	id api.ConfigID) time.Time {
	t.Helper()

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(at),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	mpd := string(fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+decimal(at.UnixMilli())))
	if !strings.Contains(mpd, `availabilityStartTime="1970-01-01T00:00:00Z"`) {
		t.Fatalf("the MPD's availabilityStartTime is not the epoch:\n%s", mpd)
	}
	match := regexp.MustCompile(`<Period id="cfg-` + strconv.FormatUint(uint64(id), 10) +
		`" start="PT(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?"`).FindStringSubmatch(mpd)
	if match == nil {
		t.Fatalf("the MPD has no Period for Configuration %d:\n%s", id, mpd)
	}
	var start time.Duration
	for i, unit := range []time.Duration{time.Hour, time.Minute} {
		if match[i+1] != "" {
			n, _ := strconv.ParseInt(match[i+1], 10, 64)
			start += time.Duration(n) * unit
		}
	}
	if match[3] != "" {
		seconds, _ := strconv.ParseFloat(match[3], 64)
		start += time.Duration(seconds * float64(time.Second))
	}
	return time.Unix(0, 0).UTC().Add(start)
}

// ceilOnGrid is the first boundary of grid at or after an instant.
func ceilOnGrid(grid api.GridConfig, at time.Time) time.Time {
	start := timing.InstantOfSegment(grid, timing.SegmentAt(grid, at))
	if start.Before(at) {
		return timing.InstantOfSegment(grid, timing.SegmentAt(grid, at)+1)
	}
	return start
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
