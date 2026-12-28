package channel

import (
	"cmp"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The sink on an hls-program-date-time channel's own clock (#1342): the
// backstop, the fill's floor and ceiling, and the silence clauses all read
// inputclock.Frontier through one view, and these are the pairs that have to meet
// at timing.DeadlineGraceSegments on it, each on a scripted clock. The grid is
// the epoch's, as an inherited timeline's is, so a fixture unit's decode time
// is its own instant (TestASiblingsStepALoadLaterJoinsTheSpanTheFirstStepOpened).
//
// inputclock's frontier_test.go (same basename) proves inputclock.Frontier's own
// arithmetic; these prove the sink that reads it.

// frontierRun is the ladder fixture on the PDT anchor, with slate behind it,
// delivered whole segments at a time (an hls-pull input's shape), judged on
// frontier and with its clock at the first copy's last arrival plus lag.
type frontierRun struct {
	*starvedRun
	frontier *inputclock.Frontier
	feed     []fixtureUnit
	half     int
	epoch    time.Time
	last     int64         // the first copy's last video position
	lastSeen time.Duration // the first copy's last arrival, after the epoch
}

func startFrontierRun(t *testing.T, gap int64, lag time.Duration, frontier *inputclock.Frontier) *frontierRun {
	t.Helper()
	feed := reconnectedFeed(ladderFixture(readFixture(t)), gap)
	half := len(feed) / 2
	var lastVideo int64
	var lastArrival time.Duration
	for _, unit := range feed[:half] {
		if unit.track == "v720" {
			lastVideo = max(lastVideo, unit.pts)
		}
		lastArrival = max(lastArrival, unit.arrivalOffset)
	}
	epoch := time.Unix(0, 0)
	run := startLadderPhased(t, epoch.Add(lastArrival+lag).Sub(sinkEpoch), func(o *SinkOptions) {
		filled(o)
		o.InheritedTimeline, o.FrameRate = true, api.Rational{Num: 25, Den: 1}
		o.AnchorSource = config.AnchorHLSProgramDateTime
		o.SegmentGranular = true
		o.PDT = &ingest.PDTFacts{}
		o.Frontier = frontier
	})
	return &frontierRun{starvedRun: run, frontier: frontier, feed: feed, half: half, epoch: epoch,
		last: lastVideo / inheritedD, lastSeen: lastArrival}
}

// listed records every track's newest listed edge as edge, now.
func (r *frontierRun) listed(edge time.Time) {
	for _, track := range ladderTracks() {
		r.frontier.Listed(track.id, edge, sinkSegment, r.clock.Now())
	}
}

// units is part of the feed as the pipeline sees it, arriving late by delay.
func (r *frontierRun) units(part []fixtureUnit, delay time.Duration) []api.MediaUnit {
	out := make([]api.MediaUnit, 0, len(part))
	for _, unit := range part {
		media := unit.mediaUnit(r.epoch)
		media.ArrivalTS = media.ArrivalTS.Add(delay)
		out = append(out, media)
	}
	return out
}

// lastMedia is the feed's last video position.
func (r *frontierRun) lastMedia() int64 {
	var last int64
	for _, unit := range r.feed {
		if unit.track == "v720" {
			last = max(last, unit.pts/inheritedD)
		}
	}
	return last
}

// audioLast orders the audio track's units after the video tracks'.
func audioLast(unit api.MediaUnit) int {
	if unit.TrackID == "a-main" {
		return 1
	}
	return 0
}

func (r *frontierRun) instant(position int64) time.Time {
	return r.epoch.Add(time.Duration(position) * sinkSegment).UTC()
}

// events stops the run and reads what it published.
func (r *frontierRun) events() []api.TimelineEvent {
	r.t.Helper()
	if err := r.stop(); err != nil {
		r.t.Fatal(err)
	}
	return publishedBy(r.t, r.starvedRun.events, "ch-a")
}

func frontierMissing(events []api.TimelineEvent) []api.SegmentsMissing {
	var out []api.SegmentsMissing
	for _, event := range events {
		if row, ok := event.(api.SegmentsMissing); ok {
			out = append(out, row)
		}
	}
	return out
}

// TestABackwardPDTStepIsWaitedOutOnTheChannelsClock is #1342 at unit level: a
// backward PDT step of 2 on a prompt origin. The input drops the two repeats,
// so the sink hears nothing new for 3·d: past presence's 2.5·d and the loss
// timeout on the wall clock, which filled the next position, put the channel on
// FILLER, and dropped the media that came back for it. On the channel's clock,
// which stood still for the 2·d the listing announced, the silence is d and the
// channel never knew.
func TestABackwardPDTStepIsWaitedOutOnTheChannelsClock(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name     string
		frontier *inputclock.Frontier
		fills    bool
	}{
		{"on the channel's clock", inputclock.NewFrontier(60*time.Second, sinkSegment), false},
		{"on the wall clock (no Frontier, the base)", nil, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			run := startFrontierRun(t, 0, 0, row.frontier)
			at := run.clock.Now()
			if row.frontier != nil {
				run.listed(at)
			}
			run.feedUnits(run.units(run.feed[:run.half], 0))
			// The step's listing, a segment on: its PDT ends two segments back.
			run.starve(sinkSegment)
			if row.frontier != nil {
				run.listed(at.Add(-sinkSegment))
			}
			run.starve(sinkSegment)
			if row.frontier != nil {
				run.listed(at)
			}
			run.starve(sinkSegment)
			if row.frontier != nil {
				run.listed(at.Add(sinkSegment))
			}
			// The first new position's media, 3·d after the last.
			run.feedUnits(run.units(run.feed[run.half:], 3*sinkSegment))
			run.starve(2 * sinkSegment)
			filler := run.states.sawState(monitor.ChannelFiller)
			degraded := run.states.sawState(monitor.ChannelDegraded)
			events := run.events()
			var fills []output.FilledRun
			for _, track := range ladderTracks() {
				fills = append(fills, output.FilledRuns(events, run.sink.ConfigID(), track.id)...)
			}
			if got := len(fills) > 0; got != row.fills {
				t.Errorf("the step filled %v, want filled: %v", fills, row.fills)
			}
			if filler != row.fills {
				t.Errorf("the channel reported FILLER: %v, want %v", filler, row.fills)
			}
			if row.frontier != nil {
				// Presence's starvation is on the channel's clock too: on the
				// wall clock it calls the stepped tracks stalled, which is
				// DEGRADED, while the fill waits on the loss detector.
				if degraded {
					t.Error("a backward step waited out on the channel's clock reported DEGRADED")
				}
				// Past the feed's last video position is the stop's own tail: a
				// Configuration ending records what it never reached (the
				// packager's closeMissingSpan), and on a clock 2·d behind the
				// fill had not reached it yet.
				for _, missing := range frontierMissing(events) {
					if missing.From <= run.lastMedia() {
						t.Errorf("a backward step waited out on the channel's clock left a missing span: %+v",
							missing)
					}
				}
			}
		})
	}
}

// TestAForwardStepAfterABackwardOneFillsExactlyItsLength is B1 of the design's
// review: a channel running 2·d behind after a backward step sees its origin
// step forward 2·d. The listing moves the clock to the wall clock at once; the
// sink's view waits until each track's stepped unit has been placed, so the
// backstop concludes nothing the step skipped before the media that skipped it
// arrives, and fillStep, reading the clock as it stood, fills exactly the two
// skipped positions. With the listing read alone, the first of them was the
// backstop's: a missing span, and a fill one position short. The channel's
// first units arrive on time, as on every real channel before its origin steps
// back: a view that kept each track's best-ever lag read that prompt lag at
// the forward listing and was the listing read alone.
func TestAForwardStepAfterABackwardOneFillsExactlyItsLength(t *testing.T) {
	t.Parallel()
	for _, prompt := range []int{0, 40} {
		t.Run(fmt.Sprint("prompt units ", prompt), func(t *testing.T) {
			const k = 2
			lag := k * sinkSegment
			frontier := inputclock.NewFrontier(60*time.Second, sinkSegment)
			run := startFrontierRun(t, k, lag, frontier)
			run.listed(run.clock.Now().Add(-lag))
			first := run.feed[:run.half]
			run.feedUnits(run.units(first[:prompt], 0))
			run.feedUnits(run.units(first[prompt:], lag))

			resumed := run.last + 1 + k
			run.starve(sinkSegment)
			// The stepped segment's listing, on time again, and the step it tells.
			for _, track := range ladderTracks() {
				run.frontier.Listed(track.id, run.clock.Now(), sinkSegment, run.clock.Now())
				run.sink.options.PDT.Add(ingest.PDTFact{Track: track.id, Position: resumed, Step: k * sinkSegment,
					At: run.clock.Now()})
			}
			// A deadline poll between the listing and the stepped media: the race.
			run.starve(pollStep)
			// The video tracks' stepped units first: with audio's first, its
			// straddled position opens the span one position up and video's
			// first skipped position is a gap whatever the clock (#1344).
			second := run.units(run.feed[run.half:], lag)
			slices.SortStableFunc(second, func(a, b api.MediaUnit) int {
				return cmp.Compare(audioLast(a), audioLast(b))
			})
			run.feedUnits(second)
			run.starve(2 * sinkSegment)
			events := run.events()

			want := fmt.Sprint([]output.FilledRun{{SpanFrom: run.instant(resumed - k), From: run.instant(resumed - k),
				To: run.instant(resumed)}})
			if got := output.FilledRuns(events, run.sink.ConfigID(), "v720"); fmt.Sprint(got) != want {
				t.Errorf("a forward step of %d after a backward one filled v720's runs %v, want exactly [%d, %d)",
					k, got, resumed-k, resumed)
			}
			for _, row := range frontierMissing(events) {
				if row.From < resumed && row.To > resumed-k {
					t.Errorf("a position the forward step skipped is a missing span: %+v", row)
				}
			}
		})
	}
}

// TestAForwardStepWhoseTracksArriveAPollApartFillsExactlyItsLength is the
// order a live origin delivers a forward step after a backward one in: the
// video tracks' stepped segment, a tick, audio's, then a segment of nothing
// before the next. The shared view is held back until audio's stepped unit is
// handed (B1), so a video arrival stamped on it sat 2·d behind; once audio let
// go, video's silence read past the loss timeout at once, and the fill wrote
// video's next position as slate over media that was on its way, which the sink
// then dropped. Each track's arrival is stamped on its own reading of the
// clock, so the step fills exactly its length and drops nothing. The stepped
// segment is told from the rest by pts/inheritedD on every track, which holds
// because the fixture's audio pts is on video's timescale, as reconnectedFeed's
// one shift for every track already assumes.
func TestAForwardStepWhoseTracksArriveAPollApartFillsExactlyItsLength(t *testing.T) {
	t.Parallel()
	const k, prompt = 2, 40
	lag := k * sinkSegment
	frontier := inputclock.NewFrontier(60*time.Second, sinkSegment)
	run := startFrontierRun(t, k, lag, frontier)
	run.listed(run.clock.Now().Add(-lag))
	first := run.feed[:run.half]
	run.feedUnits(run.units(first[:prompt], 0))
	run.feedUnits(run.units(first[prompt:], lag))

	resumed := run.last + 1 + k
	run.starve(sinkSegment)
	for _, track := range ladderTracks() {
		run.frontier.Listed(track.id, run.clock.Now(), sinkSegment, run.clock.Now())
		run.sink.options.PDT.Add(ingest.PDTFact{Track: track.id, Position: resumed, Step: k * sinkSegment,
			At: run.clock.Now()})
	}
	// now is part of the second copy, arriving at the clock's instant.
	now := func(part []fixtureUnit) []api.MediaUnit {
		units := run.units(part, 0)
		for i := range units {
			units[i].ArrivalTS = run.clock.Now()
		}
		return units
	}
	var video, audio, rest []fixtureUnit
	for _, unit := range run.feed[run.half:] {
		switch {
		case unit.pts/inheritedD > resumed:
			rest = append(rest, unit)
		case unit.track == "a-main":
			audio = append(audio, unit)
		default:
			video = append(video, unit)
		}
	}
	run.feedUnits(now(video))
	run.starve(pollStep)
	run.feedUnits(now(audio))
	run.starve(sinkSegment)
	run.feedUnits(now(rest))
	run.starve(2 * sinkSegment)
	events := run.events()

	want := fmt.Sprint([]output.FilledRun{{SpanFrom: run.instant(resumed - k), From: run.instant(resumed - k),
		To: run.instant(resumed)}})
	if got := output.FilledRuns(events, run.sink.ConfigID(), "v720"); fmt.Sprint(got) != want {
		t.Errorf("a forward step of %d whose tracks arrived a poll apart filled v720's runs %v, want exactly [%d, %d)",
			k, got, resumed-k, resumed)
	}
	if dropped := run.states.droppedOn(monitor.EdgeSink); dropped != 0 {
		t.Errorf("the sink dropped %d units across the forward step, want none: its media lost to filler", dropped)
	}
}

// TestALaggedOutageIsFilledFromItsLastPositionAndAcrossTheFallback is the
// backstop and the fill's floor meeting on the channel's clock: an origin 2·d
// behind dies. The fill takes over from the position after the last one its
// media reached, as it does on the wall clock for a prompt one, and when the
// edge stops counting (the cap plus 3·T after it) the clock jumps 2·d to the
// wall clock and the fill writes the jump in one tick, before the backstop
// reads it. Neither moment leaves a missing span. With the fill's floor on the
// wall clock and the backstop on the channel's, the 2·d between them were
// nobody's.
func TestALaggedOutageIsFilledFromItsLastPositionAndAcrossTheFallback(t *testing.T) {
	t.Parallel()
	lag := 2 * sinkSegment
	frontier := inputclock.NewFrontier(60*time.Second, sinkSegment)
	run := startFrontierRun(t, 0, lag, frontier)
	run.listed(run.clock.Now().Add(-lag))
	run.feedUnits(run.units(run.feed[:run.half], lag))
	// Past the fallback: the edge counts for cap + 3·T = 6 s + 6 s.
	run.starve(20 * time.Second)
	events := run.events()

	runs := output.FilledRuns(events, run.sink.ConfigID(), "v720")
	if len(runs) == 0 {
		t.Fatal("a dead origin was not filled")
	}
	if from := runs[0].From; !from.Equal(run.instant(run.last + 1)) {
		t.Errorf("the fill began at %v, want the position after the last media, %v", from,
			run.instant(run.last+1))
	}
	if rows := frontierMissing(events); len(rows) != 0 {
		t.Errorf("a lagged outage left missing spans: %+v", rows)
	}
}

// TestAPlaylistThatStoppedMovingIsFilledBeforeTheFallback is B2's frozen
// origin: its playlist is still served, listing the same newest segment on
// every load, and no media comes. The clock extrapolates that edge from when
// it was first listed, so the silence clauses see the silence as it runs and
// the fill takes over on time, past the 2·d loss timeout and well before the
// edge stops counting at cap + 3·T = 12 s. A clock that restarted its
// extrapolation at every load would stand still on the edge until the cap's
// floor took it along, 6 s behind, and the fill would wait that long.
func TestAPlaylistThatStoppedMovingIsFilledBeforeTheFallback(t *testing.T) {
	t.Parallel()
	lag := 2 * sinkSegment
	frontier := inputclock.NewFrontier(60*time.Second, sinkSegment)
	run := startFrontierRun(t, 0, lag, frontier)
	edge := run.clock.Now().Add(-lag)
	run.listed(edge)
	run.feedUnits(run.units(run.feed[:run.half], lag))
	for range 5 { // 5 s of loads every T/2, each listing the same edge
		run.starve(sinkSegment / 2)
		run.listed(edge)
	}
	events := run.events()

	runs := output.FilledRuns(events, run.sink.ConfigID(), "v720")
	if len(runs) == 0 {
		t.Fatal("an origin whose playlist stopped moving was not filled within 5 s, past the 4 s loss timeout")
	}
	if from := runs[0].From; !from.Equal(run.instant(run.last + 1)) {
		t.Errorf("the fill began at %v, want the position after the last media, %v", from,
			run.instant(run.last+1))
	}
}

// TestASourceLostOnALaggedChannelIsJudgedOnTheChannelsClock is a source event
// translated onto the channel's clock (ADR-0015, "Who reads it"): an origin 2·d
// behind says SourceLost at the wall instant, and the media still on its way
// arrives right after. The loss latches at once and fills up to the instant it
// is dated, on any clock, so the lagged channel fills exactly what a prompt one
// does at the same instant on its own clock. Dated on the wall clock, it filled
// the 2·d more the channel had not reached yet, over the media that then
// arrived for them and was dropped.
func TestASourceLostOnALaggedChannelIsJudgedOnTheChannelsClock(t *testing.T) {
	t.Parallel()
	lost := func(lag time.Duration) (fills string, runs, dropped int) {
		run := startFrontierRun(t, 0, lag, inputclock.NewFrontier(60*time.Second, sinkSegment))
		run.listed(run.clock.Now().Add(-lag))
		run.feedUnits(run.units(run.feed[:run.half], lag))
		run.say(api.SourceLost)
		run.feedUnits(run.units(run.feed[run.half:], lag))
		run.starve(sinkSegment)
		events := run.events()
		for _, track := range ladderTracks() {
			filled := output.FilledRuns(events, run.sink.ConfigID(), track.id)
			fills += fmt.Sprint(track.id, filled)
			runs += len(filled)
		}
		return fills, runs, run.states.droppedOn(monitor.EdgeSink)
	}
	prompt, promptRuns, promptDropped := lost(0)
	lagged, _, laggedDropped := lost(2 * sinkSegment)
	// The comparison means something only if the latch filled at all.
	if promptRuns == 0 {
		t.Fatal("a SourceLost on a prompt channel filled nothing, want the latch's fill to compare against")
	}
	if lagged != prompt {
		t.Errorf("a SourceLost on a channel 2·d behind filled %s, want what a prompt one fills, %s", lagged, prompt)
	}
	if laggedDropped != promptDropped {
		t.Errorf("the sink dropped %d units after a SourceLost on a channel 2·d behind, want a prompt one's %d",
			laggedDropped, promptDropped)
	}
}

// TestALaggedChannelsStopRecordsUpToTheWallClockMissingOnItsOwnNamespace is a lagged
// channel's stop (ADR-0015, "What it changes"): the packager's stop closes its
// open span on the wall clock, so the positions between the channel's clock and
// the wall clock, which the channel never reached, are one missing span per
// track under the retiring Configuration, from the position after the track's
// last media to the cell the wall instant falls in (the packager's endingAt).
func TestALaggedChannelsStopRecordsUpToTheWallClockMissingOnItsOwnNamespace(t *testing.T) {
	t.Parallel()
	lag := 2 * sinkSegment
	frontier := inputclock.NewFrontier(60*time.Second, sinkSegment)
	run := startFrontierRun(t, 0, lag, frontier)
	run.listed(run.clock.Now().Add(-lag))
	first := run.feed[:run.half]
	run.feedUnits(run.units(first, lag))
	// A segment of silence: past nothing on the channel's clock, d behind.
	run.starve(sinkSegment)
	wall := int64(run.clock.Now().Sub(run.epoch) / sinkSegment)
	configID := run.sink.ConfigID()
	events := run.events()

	last := map[api.TrackID]int64{}
	for _, unit := range first {
		last[unit.track] = max(last[unit.track], unit.pts/inheritedD)
	}
	rows := map[api.TrackID][]api.SegmentsMissing{}
	for _, row := range frontierMissing(events) {
		rows[row.Track] = append(rows[row.Track], row)
	}
	for _, track := range ladderTracks() {
		want := fmt.Sprint([]api.SegmentsMissing{{ConfigID: configID, Track: track.id,
			From: last[track.id] + 1, To: wall}})
		got := rows[track.id]
		for i := range got {
			got[i].Detected = time.Time{}
		}
		if fmt.Sprint(got) != want {
			t.Errorf("a channel %v behind stopped with %s's missing rows %+v, want %s", lag, track.id, got, want)
		}
	}
}

// TestAChannelWithNoFrontierIsJudgedOnTheTicksOwnInstant is the other
// transports' half of #1342: no Frontier, and every instant the sink judges at
// is the one it was handed.
func TestAChannelWithNoFrontierIsJudgedOnTheTicksOwnInstant(t *testing.T) {
	t.Parallel()
	s := NewSink(SinkOptions{SegmentDuration: sinkSegment})
	for _, at := range []time.Time{sinkEpoch, sinkEpoch.Add(1234567 * time.Microsecond)} {
		if got := s.frontierAt(at); !got.Equal(at) {
			t.Errorf("a channel with no Frontier judged %v at %v", got, at)
		}
	}
}
