package channel

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// straddleK is the step the ladder's media takes in these tests: two
// positions, so the audio's media straddles the first one skipped.
const straddleK = 2

// TestAForwardStepWhoseAudioLandsFirstLeavesEveryVideoPositionFilled is #1344:
// a forward PDT step of k = 2 told for every track of the ladder, its media
// fed in the order the fixture interleaves it, so the audio's unit reaches the
// stepped position before any video's. The audio's segments are not a whole
// number of d, so its media straddles the first skipped position, P−k, and its
// fill starts at P−k+1. Each video track's step still fills exactly [P−k, P)
// under the one span, with no missing span over it (the user's decision of
// 2026-10-23 on #1249), and audio's straddled position stays concealed, never
// half filler.
func TestAForwardStepWhoseAudioLandsFirstLeavesEveryVideoPositionFilled(t *testing.T) {
	t.Parallel()
	run, events, resumed, instant := runStraddledStep(t, map[api.TrackID]int64{
		"v1080": straddleK, "v720": straddleK, "v540": straddleK, "a-main": straddleK})

	want := fmt.Sprint([]output.FilledRun{{SpanFrom: instant(resumed - straddleK),
		From: instant(resumed - straddleK), To: instant(resumed)}})
	for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
		if got := output.FilledRuns(events, run.sink.ConfigID(), track); fmt.Sprint(got) != want {
			t.Errorf("track %s's filled runs are %v, want %s", track, got, want)
		}
	}
	audio := fmt.Sprint([]output.FilledRun{{SpanFrom: instant(resumed - straddleK),
		From: instant(resumed - straddleK + 1), To: instant(resumed)}})
	if got := output.FilledRuns(events, run.sink.ConfigID(), "a-main"); fmt.Sprint(got) != audio {
		t.Errorf("the audio's filled runs are %v, want %s: its straddled position concealed", got, audio)
	}
	for _, event := range events {
		if row, ok := event.(api.SegmentsMissing); ok && row.From < resumed && row.To > resumed-straddleK {
			t.Errorf("a position the step's filler covers is a missing span: %+v", row)
		}
	}
}

// TestAStepNeverMovesASpanAVideoTrackIsFilledIn is the bound on #1344's move:
// a span's start is the instant every filled video position's overlay clock
// counts from, so once a video track is filled in it the start stays, and a
// later step reaching below it keeps #603's floor. Here v1080 is told a step
// of one position, and fills [P−1, P) under the span the audio opened at P−1,
// before v720's step of two lands.
func TestAStepNeverMovesASpanAVideoTrackIsFilledIn(t *testing.T) {
	t.Parallel()
	run, events, resumed, instant := runStraddledStep(t, map[api.TrackID]int64{
		"a-main": straddleK, "v1080": 1, "v720": straddleK})

	want := fmt.Sprint([]output.FilledRun{{SpanFrom: instant(resumed - 1), From: instant(resumed - 1),
		To: instant(resumed)}})
	for _, track := range []api.TrackID{"v1080", "v720"} {
		if got := output.FilledRuns(events, run.sink.ConfigID(), track); fmt.Sprint(got) != want {
			t.Errorf("track %s's filled runs are %v, want %s: the span v1080 was filled in kept its start",
				track, got, want)
		}
	}
}

// TestAStepNeverMovesASpanBelowTheEndOfTheOneThatClosed is review r1 B1 of
// #1345: the span this Configuration last closed ended at P−k+1, with the
// audio filled at P−k under it (a lagging rendition the fill ran ahead of),
// so the step's span opens at that end (#1082). A video track's step reaching
// below it keeps #603's floor: a row dated below the closed span's end would
// sort ahead of its close, and every in-order reader would take the video
// track as joining the closed span. The closed span is the audio's alone,
// opened and closed through the sink's own openFillerSpan and closeFillerSpan,
// since generated holds only the audio's highest position once the open span
// fills it, which is what hid that span.
func TestAStepNeverMovesASpanBelowTheEndOfTheOneThatClosed(t *testing.T) {
	t.Parallel()
	run, events, resumed, instant := runStraddledStep(t, map[api.TrackID]int64{
		"v1080": straddleK, "v720": straddleK, "v540": straddleK, "a-main": straddleK},
		func(sink *Sink, resumed int64) {
			end := resumed - straddleK + 1
			if err := sink.openFillerSpan(end-1, []api.TrackID{"a-main"}); err != nil {
				t.Fatal(err)
			}
			sink.slate.through, sink.slate.generated["a-main"] = end, end-1
			if err := sink.closeFillerSpan(); err != nil {
				t.Fatal(err)
			}
		})

	end := instant(resumed - straddleK + 1)
	for _, event := range events {
		if row, ok := event.(api.FillerOpened); ok && row.From.Before(end) && !slices.Equal(row.Tracks,
			[]api.TrackID{"a-main"}) {
			t.Errorf("a filler row is dated below the closed span's end %s: %+v", end, row)
		}
	}
	want := fmt.Sprint([]output.FilledRun{{SpanFrom: end, From: end, To: instant(resumed)}})
	if got := output.FilledRuns(events, run.sink.ConfigID(), "v720"); fmt.Sprint(got) != want {
		t.Errorf("v720's filled runs are %v, want %s", got, want)
	}
}

// runStraddledStep feeds the ladder with a gap of straddleK positions on the PDT
// anchor at lag 0, telling each track in steps a forward step of that many
// positions before the stepped half, which opens with the audio's unit. It
// returns the stopped run, its timeline, the stepped position and the grid's
// instants. Each before runs on the idle sink once the first half is placed and
// before the clock moves; the sends that follow order its writes before the sink's next read.
func runStraddledStep(t *testing.T, steps map[api.TrackID]int64, before ...func(*Sink, int64)) (
	*starvedRun, []api.TimelineEvent, int64, func(int64) time.Time,
) {
	t.Helper()
	feed := reconnectedFeed(ladderFixture(readFixture(t)), straddleK)
	half := len(feed) / 2
	if feed[half].track != "a-main" {
		t.Fatalf("the stepped half opens with %s's unit, want the audio's", feed[half].track)
	}
	var lastVideo int64
	var lastArrival time.Duration
	for _, unit := range feed[:half] {
		if unit.track == "v720" {
			lastVideo = max(lastVideo, unit.pts)
		}
		lastArrival = max(lastArrival, unit.arrivalOffset)
	}
	resumed := lastVideo/inheritedD + 1 + straddleK
	epoch := time.Unix(0, 0)
	instant := func(position int64) time.Time { return epoch.Add(time.Duration(position) * sinkSegment).UTC() }
	facts := &ingest.PDTFacts{}
	run := startLadderPhased(t, epoch.Add(lastArrival).Sub(sinkEpoch), func(o *SinkOptions) {
		filled(o)
		o.Filler.LossTimeout = 10 * sinkSegment
		o.InheritedTimeline, o.FrameRate = true, api.Rational{Num: 25, Den: 1}
		o.AnchorSource, o.PDT = config.AnchorHLSProgramDateTime, facts
	})
	units := func(part []fixtureUnit) []api.MediaUnit {
		out := make([]api.MediaUnit, 0, len(part))
		for _, unit := range part {
			out = append(out, unit.mediaUnit(epoch))
		}
		return out
	}
	run.feedUnits(units(feed[:half]))
	// A heartbeat is taken only once the sink has finished the last unit, and its
	// handling reads the detector alone: it orders the sink's reads of its own
	// state before the writes below, and the clock has not moved yet, so no poll
	// (SettleTicks redelivers one that runs beside the test) can be reading them.
	run.say(api.SourceHeartbeat)
	for _, adjust := range before {
		adjust(run.sink, resumed)
	}
	// Lag 0: the clock is in the stepped position when its media lands.
	run.starve(instant(resumed).Sub(run.clock.Now()))
	for track, k := range steps {
		facts.Add(ingest.PDTFact{Track: track, Position: resumed, Step: time.Duration(k) * sinkSegment,
			At: run.clock.Now()})
	}
	run.feedUnits(units(feed[half:]))
	if err := run.stop(); err != nil {
		t.Fatal(err)
	}
	return run, publishedBy(t, run.events, "ch-a"), resumed, instant
}
