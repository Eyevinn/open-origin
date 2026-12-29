package channel

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is dev-603: which filler.opened row names each track of a span, and
// whether a node holding none of the span can regenerate every position a
// track was filled at.
//
// A read dates a track's part of a span by the row that first names it
// (internal/output's fillerSpanAt), never below the span's start, and counts
// the overlay clock from the first row the log holds, which is sorted by From.
// Filler is not written through to spill, so a filled position a read cannot
// regenerate byte for byte is served live from the RAM tail and then answers
// 404, or different bytes, once it has left it, while both manifests still list
// it. Three ways in were found. Each depends on where the loss lands against
// the deadline poll and the segment grid, so every test sweeps the phase:
//
//   - A track joining an open span. The row another track's delivery wrote
//     named it at that track's position, before its own fill began, and its
//     fill then started up to DeadlineGraceSegments below.
//   - A track behind the opener, in one pass. The first track filled opened the
//     span at its own first position, and a track whose ingest stopped a
//     position earlier was filled from below the span's start.
//   - A track behind the opener, on a later pass. Its own row, dated below the
//     span's start, sorted ahead of the opening row and moved the start every
//     other track's overlay clock is regenerated from.

// TestATrackJoiningAnOpenSpanIsNamedFromItsOwnFirstFill: the video renditions
// come from input v and starve, and the audio comes from input a and stops a
// second or two later, so it joins the span video opened. Whether the tick that
// first finds audio awaiting fill also has a video position to deliver depends
// on where the cuts fall against the deadline poll.
func TestATrackJoiningAnOpenSpanIsNamedFromItsOwnFirstFill(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	const phases = 8
	joined := 0
	for _, lag := range []time.Duration{time.Second, 1500 * time.Millisecond} {
		for phase := range phases {
			cut := 2*sinkSegment + time.Duration(phase)*sinkSegment/phases
			t.Run(fmt.Sprintf("lag=%s/cut=%s", lag, cut), func(t *testing.T) {
				first := everyListedPositionIsServedOrRegenerates(t, units, outage{split: true, video: cut, audio: cut + lag})
				if first.audio > first.span {
					joined++
				}
			})
		}
	}
	if joined == 0 {
		t.Fatalf("audio joined an open span in none of the phases; the sweep cannot see dev-603")
	}
}

// TestATrackBehindTheOpenerInOnePassIsFilledFirst: one input carries the whole
// ladder and stops just after a segment boundary. The video unit at the
// boundary has already arrived and the audio unit after it has not, so video's
// ingest reached the new position and audio's did not, and both are found lost
// on the same poll.
func TestATrackBehindTheOpenerInOnePassIsFilledFirst(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	behind := 0
	for offset := time.Millisecond; offset < 40*time.Millisecond; offset += 5 * time.Millisecond {
		cut := 2*sinkSegment + offset
		t.Run(fmt.Sprintf("cut=%s", cut), func(t *testing.T) {
			first := everyListedPositionIsServedOrRegenerates(t, units, outage{video: cut, audio: cut})
			if first.audioStopped < first.video {
				behind++
			}
			// Filled from where its ingest stopped, not left a gap below a span
			// video opened first.
			if first.audio > first.audioStopped {
				t.Errorf("audio's ingest stopped at position %d and its fill began at %d, above the span "+
					"video opened at %d; a track behind the opener is filled first, so the span opens "+
					"at its position", first.audioStopped, first.audio, first.span)
			}
		})
	}
	if behind == 0 {
		t.Fatalf("audio's ingest stopped below video's in none of the phases; the sweep cannot see a track behind the opener")
	}
}

// TestATrackBehindTheOpenerOnALaterPassIsNotFilledBelowTheSpan: audio from
// input a goes silent, and input v is reported lost a little later. Video's fill
// opens the span on the spot; audio's silence is judged only when its timeout
// runs out, by which time the position its ingest stopped in can be below the
// span's start. That position is left to the backstop, which lists it as a gap,
// rather than filled under a row that would move the span.
func TestATrackBehindTheOpenerOnALaterPassIsNotFilledBelowTheSpan(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	reached := 0
	for _, gap := range []time.Duration{250 * time.Millisecond, time.Second, 1500 * time.Millisecond} {
		for offset := time.Duration(0); offset < sinkSegment; offset += sinkSegment / 4 {
			cut := 2*sinkSegment + offset
			t.Run(fmt.Sprintf("gap=%s/cut=%s", gap, cut), func(t *testing.T) {
				first := everyListedPositionIsServedOrRegenerates(t, units,
					outage{split: true, told: true, video: cut + gap, audio: cut})
				if first.audioStopped < first.span {
					reached++
				}
			})
		}
	}
	if reached == 0 {
		t.Fatalf("audio's ingest stopped below the span's start in none of the phases; the sweep cannot see a later-pass track behind the opener")
	}
}

// outage is one phase: video cut at video and audio at audio, from inputs v and a
// when split and from one input otherwise, with input v reported lost at its
// cut when told.
type outage struct {
	split, told  bool
	video, audio time.Duration
}

// firsts is where a phase's span began and where the fills began.
type firsts struct {
	span, video, audio int64
	// audioStopped is the position after the last one audio's ingest reached.
	audioStopped int64
}

// everyListedPositionIsServedOrRegenerates runs one phase. Every filled
// position of every track has to be at or above the row that first names that
// track and regenerate byte for byte on a node holding none of the span, and
// every position the media playlist lists without a gap has to be one the
// ingest stored or the fill wrote.
func everyListedPositionIsServedOrRegenerates(t *testing.T, units []fixtureUnit, phase outage) firsts {
	t.Helper()
	var fed []fixtureUnit
	for _, unit := range units {
		cut := phase.video
		if unit.track == "a-main" {
			cut = phase.audio
		}
		if unit.arrivalOffset < cut {
			fed = append(fed, unit)
		}
	}

	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		for i := range o.Tracks {
			o.Tracks[i].input = "v"
			if phase.split && o.Tracks[i].id == "a-main" {
				o.Tracks[i].input = "a"
			}
		}
	})
	run.feedPaced(fed)
	if phase.told {
		run.said <- api.SourceEvent{Kind: api.SourceLost, At: run.clock.Now(), Detail: "test://ladder/v",
			Input: "v", Err: io.EOF}
	}
	run.starve(max(phase.video, phase.audio) + 3*fillTimeout - run.clock.Now().Sub(sinkEpoch))
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	openedRows, _ := fillerSpans(t, run)
	if len(openedRows) != 1 {
		t.Fatalf("one outage recorded %d filler spans, want 1", len(openedRows))
	}
	grid := ladderGrid()
	span := timing.SegmentAt(grid, openedRows[0].From)

	named := map[api.TrackID]int64{}
	for _, row := range append(openedRows, fillerJoins(t, run)...) {
		for _, track := range row.Tracks {
			if _, twice := named[track]; !twice {
				named[track] = timing.SegmentAt(grid, row.From)
			}
		}
	}
	for _, track := range ladderTrackIDs() {
		positions := run.states.filled[track]
		if len(positions) == 0 {
			t.Fatalf("%s was never filled; the phase is vacuous", track)
		}
		at, ok := named[track]
		switch {
		case !ok:
			t.Errorf("%s was filled at %v and no filler.opened row names it", track, positions)
		case max(at, span) > positions[0]:
			t.Errorf("%s was filled from position %d and its part of the span is dated from %d "+
				"(named at %d, span opened at %d); a read regenerates none below it",
				track, positions[0], max(at, span), at, span)
		}
	}
	requireRegenerated(t, run, "v720", "a-main")

	origin := originOver(t, run)
	for _, track := range []api.TrackID{"v720", "a-main"} {
		playlist := string(fetch(t, origin, "/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+
			decimal(run.clock.Now().UnixMilli())))
		stored := run.segments.SegmentNumbers(ladderRef(track))
		gap := false
		for _, line := range strings.Split(playlist, "\n") {
			switch {
			case line == "#EXT-X-GAP":
				gap = true
			case strings.HasSuffix(line, ".m4s"):
				name := line[strings.LastIndex(line, "/")+1 : len(line)-len(".m4s")]
				seg, err := strconv.ParseInt(name, 10, 64)
				if err != nil {
					t.Fatalf("%s's playlist lists %q", track, line)
				}
				if !gap && !slices.Contains(stored, seg) {
					t.Errorf("%s's playlist lists position %d with no gap and nothing wrote it:\n%s",
						track, seg, playlist)
				}
				gap = false
			}
		}
	}
	// The position after the newest one audio's ingest stored.
	audioStopped := int64(0)
	for _, seg := range run.segments.SegmentNumbers(ladderRef("a-main")) {
		if !slices.Contains(run.states.filled["a-main"], seg) {
			audioStopped = max(audioStopped, seg+1)
		}
	}
	return firsts{span: span, video: run.states.filled["v720"][0], audio: run.states.filled["a-main"][0],
		audioStopped: audioStopped}
}
