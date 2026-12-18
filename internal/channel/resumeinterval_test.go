package channel

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// What an in-process resume opens its Configuration's timeline with (#1076).
//
// A supervised restart, a reapply restart and a DELETE+PUT all build a new Sink
// over the log the channel already ran on, and the Configuration in force
// matches, so it continues. The run before it already opened Intervals under
// that ConfigID, so the resumed run's Interval is numbered past them, because an
// IntervalID is monotonic within a Configuration. Whether a client is told
// about it depends on the map, not the number. A resume whose anchor maps PTS to
// the grid exactly as the Interval before it did is no break in the timeline: no
// EXT-X-DISCONTINUITY, and no Period under periodPolicy "interval". That is the
// mid-run rule for a feed that ran on through an outage. One whose map moved is
// a re-anchor: the encoder restarted its timeline, or the first IDR after the
// restart landed off the old map. It is marked in both protocols as a mid-run
// re-anchor is. Nothing a client was already served changes.
//
// Each arm moves the resumed feed's timestamps and arrivals apart by a stated
// amount. The mid-run arms are the same feeds inside one running sink, the rule
// the resume is held to.

type resumeArm struct {
	name string
	// shift is the resumed feed: the fixture moved to the restart instant.
	shift func(units []fixtureUnit, by time.Duration) []fixtureUnit
	// wrapped starts the first feed 9 s short of the 33-bit PTS rollover, and the
	// shifted feed is restated modulo 2^33, as a TS encoder sends it.
	wrapped bool
	// midRun feeds the shifted fixture to the first sink instead of a second.
	midRun bool
	// intervals is the IntervalIDs the log opens for ConfigID 1, in order, and
	// moved is whether the last one is a boundary a client is told about.
	intervals []api.IntervalID
	moved     bool
}

// skewed is the fixture after an outage whose timestamps ran on by pts while its
// arrivals moved by by+arrival: afterOutage moves both, restartedAfter only the
// arrivals.
func skewed(pts, arrival time.Duration) func([]fixtureUnit, time.Duration) []fixtureUnit {
	return func(units []fixtureUnit, by time.Duration) []fixtureUnit {
		return restartedAfter(afterOutage(units, by+pts), arrival-pts)
	}
}

// tsWrap is the modulus of a 33-bit MPEG-2 TS timestamp.
const tsWrap = int64(1) << 33

// ptsBy moves the fixture's timestamps by ticks and leaves its arrivals alone.
func ptsBy(units []fixtureUnit, ticks int64) []fixtureUnit {
	out := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		unit.pts += ticks
		unit.dts += ticks
		out = append(out, unit)
	}
	return out
}

var resumeArms = []resumeArm{
	{name: "the feed ran on", shift: afterOutage, intervals: []api.IntervalID{1, 2}},
	{name: "it arrives 400ms later inside the same cell", shift: skewed(0, 400*time.Millisecond),
		intervals: []api.IntervalID{1, 2}},
	{name: "it arrives 2.4s later", shift: skewed(0, 2400*time.Millisecond),
		intervals: []api.IntervalID{1, 2}, moved: true},
	{name: "its timestamps ran 100ms further than its arrivals", shift: skewed(100*time.Millisecond, 0),
		intervals: []api.IntervalID{1, 2}, moved: true},
	{name: "its first IDR sits 1s off the old map", shift: skewed(time.Second, 0),
		intervals: []api.IntervalID{1, 2}, moved: true},
	{name: "the encoder restarted its timeline", shift: restartedAfter,
		intervals: []api.IntervalID{1, 2}, moved: true},
	// The resumed stage counts 33-bit wraps from zero, so its anchor states the
	// raw wrapped PTS where the Interval before it stated the one from before
	// the wrap. That is the same map, modulo 2^33 (#1061).
	{name: "the feed ran on through a 33-bit wrap", shift: afterOutage, wrapped: true,
		intervals: []api.IntervalID{1, 2}},
	{name: "its timestamps ran 100ms further after a 33-bit wrap", shift: skewed(100*time.Millisecond, 0),
		wrapped: true, intervals: []api.IntervalID{1, 2}, moved: true},
	{name: "mid-run, the feed ran on through a 33-bit wrap", shift: afterOutage, wrapped: true, midRun: true,
		intervals: []api.IntervalID{1}},
	{name: "mid-run, the feed ran on", shift: afterOutage, midRun: true,
		intervals: []api.IntervalID{1}},
	{name: "mid-run, the encoder restarted its timeline", shift: restartedAfter, midRun: true,
		intervals: []api.IntervalID{1, 2}, moved: true},
}

// periodElements is every Period a DASH document lists, keyed by its id.
var periodElement = regexp.MustCompile(`(?s)<Period id="([^"]*)".*?</Period>`)

func periodElements(mpd string) map[string]string {
	out := map[string]string{}
	for _, match := range periodElement.FindAllStringSubmatch(mpd, -1) {
		out[match[1]] = match[0]
	}
	return out
}

func TestAResumeIsMarkedExactlyWhenItsAnchorMovedTheMap(t *testing.T) {
	t.Parallel()
	documents := []string{"hls/v720.m3u8", "hls/a-main.m3u8", "dash/manifest.mpd"}
	for _, policy := range []string{"", api.PeriodPerInterval} {
		for _, arm := range resumeArms {
			t.Run("periodPolicy="+policy+"/"+arm.name, func(t *testing.T) {
				declared := func(o *SinkOptions) {
					if policy != "" {
						o.PeriodPolicy = func(api.ChannelID) string { return policy }
					}
				}
				segments, events := store.NewMemory(store.Options{}), newEvents(t)
				units := readFixture(t)
				if arm.wrapped {
					units = ptsBy(units, tsWrap-9*90000)
				}

				run := startTrunkOn(t, sinkEpoch, segments, events, declared)
				run.feed(units)
				run.starve(lastArrival + sinkSegment)
				restartAt := run.clock.Now().Add(sinkSegment)
				shifted := arm.shift(units, restartAt.Sub(sinkEpoch))
				if arm.wrapped {
					shifted = ptsBy(shifted, -tsWrap)
				}

				// What a client fetching at the restart was served, before the
				// resumed run wrote anything.
				served := restartAt.Add(100 * time.Millisecond)
				view := func(run *starvedRun, path string, at time.Time) string {
					return string(fetch(t, originOver(t, run), "/channels/ch-a/"+path+"?nowMS="+decimal(at.UnixMilli())))
				}
				before := map[string]string{}
				for _, path := range documents {
					before[path] = view(run, path, served)
				}

				if arm.midRun {
					run.starve(sinkSegment)
				} else {
					if err := run.stop(); err != nil {
						t.Fatalf("first run: %v", err)
					}
					run = startTrunkOn(t, restartAt, segments, events, declared)
				}
				run.feed(shifted)
				run.starve(3 * sinkSegment)
				if err := run.stop(); err != nil {
					t.Fatalf("stop: %v", err)
				}

				var intervals []api.IntervalID
				for _, event := range channelEvents(t, events) {
					if opened, ok := event.(api.IntervalOpened); ok && opened.ConfigID == 1 {
						intervals = append(intervals, opened.IntervalID)
					}
				}
				if !slices.Equal(intervals, arm.intervals) {
					t.Errorf("IntervalOpened IDs under ConfigID 1 = %v, want %v", intervals, arm.intervals)
				}

				later := sinkEpoch.Add(shifted[len(shifted)-1].arrivalOffset).Add(3 * sinkSegment).
					Truncate(time.Second).Add(100 * time.Millisecond)
				marks := 0
				if arm.moved {
					marks = 1
				}
				for _, path := range documents[:2] {
					if got := strings.Count(view(run, path, later), "#EXT-X-DISCONTINUITY\n"); got != marks {
						t.Errorf("%s lists %d EXT-X-DISCONTINUITY, want %d", path, got, marks)
					}
				}
				periods := []string{"cfg-1"}
				if arm.moved && policy == api.PeriodPerInterval {
					periods = append(periods, "cfg-1-i2")
				}
				listed := periodElements(view(run, documents[2], later))
				if got := slices.Sorted(maps.Keys(listed)); !slices.Equal(got, periods) {
					t.Errorf("Periods = %v, want %v", got, periods)
				}

				// Nothing already served is rewritten: a playlist only gains
				// lines, and every Period it listed is listed byte for byte.
				for _, path := range documents[:2] {
					if after := view(run, path, served); !strings.HasPrefix(after, strings.TrimRight(before[path], "\n")) {
						t.Errorf("%s served at the restart was rewritten:\nbefore:\n%s\nafter:\n%s", path, before[path], after)
					}
				}
				now := periodElements(view(run, documents[2], served))
				for id, element := range periodElements(before[documents[2]]) {
					if now[id] != element {
						t.Errorf("Period %s served at the restart was rewritten:\nbefore:\n%s\nafter:\n%s", id, element, now[id])
					}
				}
			})
		}
	}
}
