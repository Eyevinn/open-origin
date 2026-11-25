package channel

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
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
// re-anchor is. Nothing a client was already served changes. Since #2260 the
// resumed run keeps the map its log left when its anchoring IDR continues it
// (timing.StageOptions.Adopt), so the map moves only when the feed did not.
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
	// A feed back 100ms nearer its arrivals, whose first IDR's arrival falls in
	// the cell before its old map: a fresh snap moved the map a whole segment
	// back, and the restart keeps it (#2260), as the mid-run arm below does.
	{name: "it arrives 100ms earlier, in the cell before", shift: skewed(0, -100*time.Millisecond),
		intervals: []api.IntervalID{1, 2}},
	// The restart keeps the map exactly when a live gap of the same length
	// would (user, 2026-11-23 on #2260): its first IDR within DriftTolerance of
	// the drift the Interval opened with, which the log records. 2.4 s off it
	// is outside 1 s, so it re-anchors, as the mid-run arm below does.
	{name: "it arrives 2.4s later", shift: skewed(0, 2400*time.Millisecond),
		intervals: []api.IntervalID{1, 2}, moved: true},
	{name: "it arrives 3.4s later", shift: skewed(0, 3400*time.Millisecond),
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
	// Kept only because adopt moves the log's map by whole wraps: a fresh snap
	// here lands a segment back, as in the unwrapped arm above.
	{name: "it arrives 100ms earlier after a 33-bit wrap", shift: skewed(0, -100*time.Millisecond),
		wrapped: true, intervals: []api.IntervalID{1, 2}},
	{name: "mid-run, the feed ran on through a 33-bit wrap", shift: afterOutage, wrapped: true, midRun: true,
		intervals: []api.IntervalID{1}},
	{name: "mid-run, the feed ran on", shift: afterOutage, midRun: true,
		intervals: []api.IntervalID{1}},
	{name: "mid-run, it arrives 100ms earlier", shift: skewed(0, -100*time.Millisecond), midRun: true,
		intervals: []api.IntervalID{1}},
	{name: "mid-run, it arrives 2.4s later", shift: skewed(0, 2400*time.Millisecond), midRun: true,
		intervals: []api.IntervalID{1, 2}, moved: true},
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

// A restart across a config edit that mints a Configuration, here dropping the
// audio, with the same grid and reference video, opens the new Configuration
// on the map the log left when the feed continues it (user, 2026-11-23 on
// #2260; OUT-8): the minted Period starts on the old map. The feed is back
// 100ms nearer its arrivals, so a snap afresh would move the map a segment.
func TestARestartAcrossAMintingEditOpensTheNewConfigurationOnTheOldMap(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	units := readFixture(t)
	first := startTrunkOn(t, sinkEpoch, segments, events)
	first.feed(units)
	first.starve(lastArrival + sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("first run: %v", err)
	}
	restartAt := sinkEpoch.Add(20 * time.Second)
	var video []fixtureUnit
	for _, unit := range skewed(0, -100*time.Millisecond)(units, restartAt.Sub(sinkEpoch)) {
		if unit.track == "v720" {
			video = append(video, unit)
		}
	}
	run := startTrunkOn(t, restartAt, segments, events, func(o *SinkOptions) { o.Tracks = o.Tracks[:1] })
	run.feed(video)
	run.starve(3 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("resumed run: %v", err)
	}

	opened := map[api.ConfigID]api.IntervalOpened{}
	var timescale int64
	for _, event := range channelEvents(t, events) {
		switch e := event.(type) {
		case api.ConfigurationOpened:
			timescale = e.Grid.Timescale
		case api.IntervalOpened:
			opened[e.ConfigID] = e
		}
	}
	left, minted := opened[1], opened[2]
	if minted.ConfigID != 2 {
		t.Fatalf("the edit minted no Configuration 2: newest Intervals %v", opened)
	}
	if !timing.SameMap(left.Anchor, minted.Anchor, timescale) {
		t.Errorf("Configuration 2 opened on %+v, want the map Configuration 1 left, %+v", minted.Anchor, left.Anchor)
	}
}

// The same restart with the reference video marked instead (TIME-8, #1664)
// mints too, but the Configuration it opens places its Intervals on another
// track's IDRs, so the map the log left is not offered (leftAnchor) and the
// minted Interval derives its own anchor (OUT-8). The feed is the one above,
// whose fresh snap lands a segment off the old map, so a kept map is told from a
// derived one. Probe C5 of the 2026-11-24 coverage record dropped this guard.
func TestARestartThatMarksTheReferenceVideoDerivesItsAnchorAfresh(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	units := readFixture(t)
	first := startTrunkOn(t, sinkEpoch, segments, events)
	first.feed(units)
	first.starve(lastArrival + sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("first run: %v", err)
	}
	restartAt := sinkEpoch.Add(20 * time.Second)
	run := startTrunkOn(t, restartAt, segments, events, func(o *SinkOptions) { o.ReferenceVideo = "v720" })
	run.feed(skewed(0, -100*time.Millisecond)(units, restartAt.Sub(sinkEpoch)))
	run.starve(3 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("resumed run: %v", err)
	}

	opened := map[api.ConfigID]api.IntervalOpened{}
	var timescale int64
	for _, event := range channelEvents(t, events) {
		switch e := event.(type) {
		case api.ConfigurationOpened:
			timescale = e.Grid.Timescale
		case api.IntervalOpened:
			opened[e.ConfigID] = e
		}
	}
	left, minted := opened[1], opened[2]
	if minted.ConfigID != 2 {
		t.Fatalf("marking the reference minted no Configuration 2: newest Intervals %v", opened)
	}
	if timing.SameMap(left.Anchor, minted.Anchor, timescale) {
		t.Errorf("Configuration 2, under another reference video, opened on the map Configuration 1 left, %+v: "+
			"the retired anchor was kept", left.Anchor)
	}
}

// A return 1.3 s late on the same map (#1421) keeps the Interval and reads its
// drift again, and the log records the new reading (api.IntervalDriftMeasured),
// so a restart is judged against the drift in force when the node stopped, as
// a live gap is (user, 2026-11-23 on #2260; OUT-8). The restart's feed sits 2 s
// behind the arrivals the Interval opened on: 0.7 s off the recorded reading,
// inside the 1 s tolerance, and 2 s off the opening drift, outside it.
func TestARestartAfterASameMapReleaseKeepsTheMapTheReleaseRecorded(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	units := readFixture(t)
	run := startTrunkOn(t, sinkEpoch, segments, events)
	run.feed(units)
	run.starve(lastArrival + sinkSegment)
	back := run.clock.Now().Add(sinkSegment)
	run.starve(sinkSegment)
	run.feed(skewed(0, 1300*time.Millisecond)(units, back.Sub(sinkEpoch)))
	run.starve(3 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("first run: %v", err)
	}
	restartAt := run.clock.Now().Add(sinkSegment)
	run = startTrunkOn(t, restartAt, segments, events)
	run.feed(skewed(0, 2*time.Second)(units, restartAt.Sub(sinkEpoch)))
	run.starve(3 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("resumed run: %v", err)
	}

	var opened []api.IntervalOpened
	var measured []api.IntervalDriftMeasured
	var timescale int64
	for _, event := range channelEvents(t, events) {
		switch e := event.(type) {
		case api.ConfigurationOpened:
			timescale = e.Grid.Timescale
		case api.IntervalOpened:
			opened = append(opened, e)
		case api.IntervalDriftMeasured:
			measured = append(measured, e)
		}
	}
	if len(opened) != 2 || len(measured) != 1 || measured[0].IntervalID != 1 || opened[0].Drift == nil ||
		measured[0].Drift == *opened[0].Drift {
		t.Fatalf("the log opened %+v and read a drift again %+v, want Interval 1 and one new reading for it, "+
			"then the restart's Interval", opened, measured)
	}
	if !timing.SameMap(opened[0].Anchor, opened[1].Anchor, timescale) {
		t.Errorf("the restart opened on %+v, want the map the release kept, %+v (drift %d read again as %d)",
			opened[1].Anchor, opened[0].Anchor, *opened[0].Drift, measured[0].Drift)
	}
}
