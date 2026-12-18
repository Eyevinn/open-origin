package packager

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// PKG-12's second mechanism is a derived track (AD-3): per video rendition, a
// sibling whose segment at position n holds that segment's first sample — an IDR
// by PKG-6 — under its own key. These four tests are the whole of what this
// package owns about it. What the playlist then says is internal/hls's, and that
// the origin needs no new route to serve it is internal/output's.

// iframeSpec is the fixture's derived track: the video spec's codec, timescale
// and parameter sets, its own name, and the one field that says what it is.
func iframeSpec() TrackSpec {
	spec := videoSpec()
	spec.DerivedFrom = spec.ID
	spec.ID = spec.ID + "-iframe"
	return spec
}

// packageWithIFrameTrack runs the ordinary fixture through a packager that also
// carries the derived track, and returns what the writer received.
func packageWithIFrameTrack(t *testing.T, report Reporter) *recordingWriter {
	t.Helper()

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec(), iframeSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Report:  report,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range fixtureUnits() {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return written
}

// TestTheIFrameTracksSegmentIsItsParentsFirstSampleAndNothingElse. The whole of
// AD-3's claim about the bytes: a segment a client fetches to scrub holds one
// picture, that picture is the one its parent's segment opens with, and it lasts
// the position — so an EXTINF of d over it is true and a player that seeks into
// the position lands on a frame it can decode.
//
// The duration is stated rather than left to arrive. On a healthy feed the step
// between two positions' IDRs *is* d, so the ordinary path would reach the same
// number by measurement — but a position whose head was lost, a Configuration
// ending, and above all a filled position regenerated from a single generated
// unit (internal/output's repackage) all hand emitHeld something else, and a
// sample a fiftieth of a second long in a segment advertised as two is a defect no
// golden and no 404 would notice. internal/output's
// TestARegeneratedIFramePositionCarriesOneSample is where that case is held.
func TestTheIFrameTracksSegmentIsItsParentsFirstSampleAndNothingElse(t *testing.T) {
	t.Parallel()

	written := packageWithIFrameTrack(t, nil)
	derived := iframeSpec().ID
	positions := written.completed(derived)
	if len(positions) == 0 {
		t.Fatalf("the derived track completed no positions at all")
	}

	grid := fixtureGrid(t)
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the fixture's video grid: %v", err)
	}

	for _, seg := range positions {
		body, complete := written.segment(derived, seg)
		if !complete {
			t.Errorf("position %d of %s is not complete", seg, derived)
			continue
		}
		samples := allSamples(t, body)
		if len(samples) != 1 {
			t.Errorf("position %d of %s holds %d samples, want the one IDR it opens on",
				seg, derived, len(samples))
			continue
		}
		if want := uint32(video.SegmentDuration); samples[0].Dur != want {
			t.Errorf("position %d of %s lasts %d ticks, want the position's own %d",
				seg, derived, samples[0].Dur, want)
		}

		parent, parentComplete := written.segment(videoSpec().ID, seg)
		if !parentComplete {
			continue
		}
		first := allSamples(t, parent)
		if len(first) == 0 {
			continue
		}
		if !bytes.Equal(samples[0].Data, first[0].Data) {
			t.Errorf("position %d of %s does not carry %s's first sample",
				seg, derived, videoSpec().ID)
		}
	}
}

// TestTheIFrameTrackIsNeverAdvertisedAheadOfItsParent.
//
// The packaged-through watermark moves on a segment's first Append and again on
// its Complete (internal/output's segmentWriter), so whichever of the two tracks
// writes first is the one a renderer lists first. A derived track that got there
// first would put position n in the I-frame playlist while its parent's playlist
// still stops at n-1 — a player scrubbing to a keyframe whose segment nothing has
// begun writing, which is the one thing AD-3 forbids this design to do.
//
// The fixture is the one that can tell the difference, and finding that out is
// most of what this test is worth. On the ordinary 500 ms chunk cadence the
// parent flushes its first chunk a quarter of the way into every position, so its
// watermark is already at n long before the boundary and the two calls' order is
// unobservable — reversing them in Push changes nothing this can see. With the
// chunk target at the position's own length the parent flushes nothing until the
// boundary, both tracks write inside the same Push, and the order is the whole of
// the answer.
//
// Asserted over the writer rather than inferred from a live run, because it is a
// property of the order Push makes its two calls in and of nothing else.
func TestTheIFrameTrackIsNeverAdvertisedAheadOfItsParent(t *testing.T) {
	t.Parallel()

	written := newRecordingWriter()
	media, err := New(Options{
		Writer: written,
		Tracks: []TrackSpec{videoSpec(), iframeSpec()},
		Clock:  frozenClock{at: packagerEpoch},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range wholePositionChunkUnits(t) {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	parent, derived := videoSpec().ID, iframeSpec().ID

	watermark := map[api.TrackID]int64{}
	seen := false
	for _, moved := range written.advances {
		if moved.seg > watermark[moved.track] || watermark[moved.track] == 0 {
			watermark[moved.track] = moved.seg
		}
		if moved.track != derived {
			continue
		}
		seen = true
		if watermark[derived] > watermark[parent] {
			t.Fatalf("%s reached position %d while %s had only reached %d: "+
				"the I-frame playlist would list a keyframe whose parent segment "+
				"nothing has begun writing",
				derived, watermark[derived], parent, watermark[parent])
		}
	}
	if !seen {
		t.Fatalf("the derived track never wrote anything, so this proved nothing")
	}
}

// TestTheIFrameTrackIsInvisibleToTheHealthSLI. MON-11 is about the channel a
// client watches, and a derived track is not one: nothing plays it end to end, so
// a sibling that stalled while every real track kept producing must not decide
// readiness for the channel. It raises no freshness row, no production count, no
// refusal, no missed deadline and no SegmentsMissing span — the last of which is
// also what keeps the two playlists agreeing, since the I-frame playlist takes its
// EXT-X-GAP from the parent's rows (internal/hls).
func TestTheIFrameTrackIsInvisibleToTheHealthSLI(t *testing.T) {
	t.Parallel()

	report := &recordingReporter{}
	written := packageWithIFrameTrack(t, report)
	derived := iframeSpec().ID

	if len(written.completed(derived)) == 0 {
		t.Fatalf("the derived track completed nothing, so this proved nothing")
	}
	for _, produced := range report.segments {
		if len(produced) > len(derived) && produced[:len(derived)] == string(derived) {
			t.Errorf("the SLI reports %s, which is a derived track", produced)
		}
	}
	for _, span := range written.missing {
		if span.Track == derived {
			t.Errorf("a SegmentsMissing span was recorded for the derived track %s", derived)
		}
	}
	for _, row := range written.concealedOn(derived) {
		t.Errorf("a concealment row was recorded for the derived track %s: %+v", derived, row)
	}
}

// TestADeadIFrameTrackReportsNothingWhileItsParentIsJudged: the same invisibility
// under the one condition that would otherwise break a channel — the deadline
// backstop firing. A track the input stopped feeding is judged, counted and
// recorded missing, and the derived sibling beside it goes through the identical
// code path with the identical timings. If the suppression were at the wrong
// level, this is where a healthy channel would start reporting missed deadlines on
// a track nobody is playing.
func TestADeadIFrameTrackReportsNothingWhileItsParentIsJudged(t *testing.T) {
	t.Parallel()

	written := newRecordingWriter()
	report := &recordingReporter{}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), iframeSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Report:  report,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range fixtureUnits() {
		if unit.Unit.TrackID != videoSpec().ID {
			continue
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	// Long enough past the last unit that every position it left open, and
	// several after it, are overdue.
	if err := media.CheckDeadlines(packagerEpoch.Add(time.Minute)); err != nil {
		t.Fatalf("CheckDeadlines: %v", err)
	}

	parent, derived := videoSpec().ID, iframeSpec().ID
	if len(report.missed) == 0 {
		t.Fatalf("the backstop judged nothing at all, so this proved nothing")
	}
	for _, missed := range report.missed {
		if len(missed) > len(derived) && missed[:len(derived)] == string(derived) {
			t.Errorf("the backstop reported %s missed, and a derived track has no deadline "+
				"anybody is watching", missed)
		}
	}
	for _, span := range written.missing {
		if span.Track == derived {
			t.Errorf("a dead derived track recorded a missing span: %+v", span)
		}
		if span.Track != parent {
			t.Errorf("a span was recorded for %s, which is neither track here", span.Track)
		}
	}
}

// wholePositionChunkUnits is the fixture's video track on a grid whose chunk
// target is the whole position, so nothing is flushed until a position closes.
func wholePositionChunkUnits(t *testing.T) []timing.GridUnit {
	t.Helper()

	config := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	grid, err := timing.NewGrid(config, 2*time.Second)
	if err != nil {
		t.Fatalf("a grid whose chunk is its whole position: %v", err)
	}
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the video grid: %v", err)
	}

	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: packagerEpoch}
	var units []timing.GridUnit
	for frame := range 150 {
		pts := int64(frame) * videoStep
		units = append(units, timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      videoSpec().ID,
				Payload:      payload(0x21, 64+frame),
				PTS:          pts,
				DTS:          pts,
				RandomAccess: frame%50 == 0,
				ArrivalTS: packagerEpoch.Add(
					time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: video.Segment(anchor.GridTime(grid, pts, timing.VideoTimescale)),
		})
	}
	return units
}

// TestAUnitForASettledPositionIsNotForwardedToTheSibling. push refuses a unit for
// a position at or below the one already open and says so once (#121). Forwarding
// it would have the sibling refuse it a second time and log a second line about
// one unit — and, worse, would be the one path on which the two tracks are told
// different things about the same unit.
func TestAUnitForASettledPositionIsNotForwardedToTheSibling(t *testing.T) {
	t.Parallel()

	written := newRecordingWriter()
	var log bytes.Buffer
	media, err := New(Options{
		Writer: written,
		Tracks: []TrackSpec{videoSpec(), iframeSpec()},
		Clock:  frozenClock{at: packagerEpoch},
		Logger: slog.New(slog.NewTextHandler(&log, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	units := wholePositionChunkUnits(t)
	for _, unit := range units {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	// The first unit again, long after its position was settled: a sync sample
	// for a position below the open one, which is exactly the shape #121 refuses.
	before := len(written.advances)
	if err := media.Push(units[0]); err != nil {
		t.Fatalf("Push(replayed): %v", err)
	}
	if got := len(written.advances); got != before {
		t.Errorf("replaying a settled position moved %d watermarks, want none", got-before)
	}
	if written.began(iframeSpec().ID, units[0].Segment) &&
		!slices.Contains(written.completed(iframeSpec().ID), units[0].Segment) {
		t.Errorf("the sibling re-opened position %d, which was settled", units[0].Segment)
	}

	// The log is where this is visible at all: both tracks refuse the unit
	// without touching the writer, so the only difference a forwarded copy makes
	// is that one unit is reported twice — once against a track the operator
	// declared and once against a name they have never seen.
	refusals := strings.Count(log.String(), "refusing a unit for a position already settled")
	if refusals != 1 {
		t.Errorf("one replayed unit was refused %d times, want once:\n%s", refusals, log.String())
	}
	if strings.Contains(log.String(), string(iframeSpec().ID)) {
		t.Errorf("a derived track name reached the channel's log:\n%s", log.String())
	}
}
