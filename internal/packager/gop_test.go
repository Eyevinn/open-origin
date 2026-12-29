package packager

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"log/slog"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// GEN-8's coverage, and it is a third file for a third fixture with a third
// reason to exist.
//
// The first two captures ask what a packager does with media that is *there*:
// units.fixture is the well-behaved stream every trunk test runs, and
// units-bframes.fixture is that stream with the reordering the first one leaves
// out. This one asks what it does with media that is not. capture-damaged.ts is
// capture.ts with three declared runs of video access units dropped by ffmpeg's
// noise bitstream filter — the command is in test/fixtures.md
// — so the damage is a recorded transformation of a committed capture rather
// than a mutation someone typed, and re-deriving it is `make fixtures-check`.
//
// One damage class per grid position, deliberately: a fixture that put a PTS gap
// and a truncated GOP in the same segment would let a policy that handles only
// the first of them pass every assertion below.

// damagedFixture is internal/channel's fourth derivation, read from where it
// lives for the reason bframeFixture is: a second copy of a megabyte fixture is
// a second thing to keep in step.
const damagedFixture = "../channel/testdata/units-damaged.fixture"

// The frame and segment arithmetic the assertions are stated in. The video
// track counts in TIME-2's 240000, so a 25 fps frame is 9600 ticks and the 2 s
// grid position the fixture is packaged on is 480000 of them.
const (
	videoFrame   = timing.VideoTimescale / 25
	videoSegment = 2 * timing.VideoTimescale
)

// The three damaged positions and what survives in each, in video frames. They
// are the ffmpeg command's three drop expressions restated as the consequence
// the packager must produce: the media ends at the hole, so what a position
// carries is its frames up to the first one that is missing.
//
//	position 0  frames 30-34 dropped   → 30 frames survive (0-29)
//	position 1  frame  60    dropped   → 10 frames survive (50-59)
//	position 2  frames 125+ dropped    → 25 frames survive (100-124)
//
// They are offsets from the first position the run produces rather than segment
// numbers, because a segment number is a grid position counted from the epoch
// and the fixture's own is whatever wall clock its units arrive on.
var damagedFrames = []int64{30, 10, 25}

// TestTheDamagedCaptureCarriesAllThreeDamageClasses is the guard on every test
// below it, and it exists for the reason TestTheReorderedFixtureActuallyReorders
// does: a fixture that quietly stopped carrying damage — a regenerated capture,
// an ffmpeg whose noise filter changed its expression syntax — would make all of
// them pass by having nothing to find.
//
// It asserts the shape of the damage rather than its existence, because the
// three classes are not interchangeable: a capture that dropped thirty-one
// consecutive frames would satisfy "some frames are missing" and would exercise
// exactly one of the three answers this file tests.
//
// Fixture claim: in-segment-damage.
func TestTheDamagedCaptureCarriesAllThreeDamageClasses(t *testing.T) {
	var (
		holes    []int64
		previous int64
		seen     bool
		last     int64
	)
	for _, unit := range readUnitFixture(t, damagedFixture) {
		if unit.TrackID != "v720" {
			continue
		}
		if seen {
			if step := unit.DTS - previous; step != mpeg2TSFrameStep {
				holes = append(holes, step/mpeg2TSFrameStep-1)
			}
		}
		previous, last, seen = unit.DTS, unit.DTS, true
	}

	// Two holes inside positions — five frames and one frame — which are the
	// PTS gap and the dropped reference frame. A capture with one hole, or with
	// two holes of the same size, is not this fixture.
	if want := []int64{5, 1}; !slices.Equal(holes, want) {
		t.Errorf("the damaged capture's video holes are %v frames, want %v", holes, want)
	}
	// And a third class that is not a hole at all: the stream simply stops,
	// twenty-five frames before the position it stops in ends.
	if want := int64(124 * mpeg2TSFrameStep); last != want {
		t.Errorf("the damaged capture's last video DTS is %d, want %d — a truncated"+
			" trailing GOP is the third damage class", last, want)
	}
	for _, unit := range readUnitFixture(t, damagedFixture) {
		if unit.TrackID == "a-main" && unit.DTS > last {
			return
		}
	}
	t.Error("the damaged capture's audio stops no later than its video;" +
		" per-track damage is what this fixture is for")
}

// TestAHoleInsideAPositionIsAWarning (dev-2267): a position the packager cuts short
// at a hole drops the rest of its media, and the drops are a counter and the
// shortfall an INFO segment.concealed row, so nothing in the log at WARN said a
// picture was lost. The capture's two holes inside a position are two WARNs, one
// each, naming the track and the position; the third damaged position, where the
// stream simply stops, is no hole and no WARN.
func TestAHoleInsideAPositionIsAWarning(t *testing.T) {
	var logged bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	_, first := packageDamagedLogging(t, PolicyShort, logger)

	var positions []string
	for line := range strings.Lines(logged.String()) {
		if strings.Contains(line, "a hole inside a position") {
			if !strings.Contains(line, "track=v720") {
				t.Errorf("the hole's WARN does not name the video track: %s", line)
			}
			positions = append(positions, regexp.MustCompile(`position=(\d+)`).FindStringSubmatch(line)[1])
		}
	}
	if want := []string{fmt.Sprint(first), fmt.Sprint(first + 1)}; !slices.Equal(positions, want) {
		t.Errorf("the hole WARNs name positions %v, want %v — one for each of the capture's two holes "+
			"inside a position, and none for the stream that stops\n%s", positions, want, logged.String())
	}
}

// TestNoPolicyPublishesAFrameFromAfterAHole is the rule that no corrupt
// segment is ever published, asserted where it can actually be checked.
//
// A frame that follows a hole in its own GOP references a picture the hole took
// away. Nothing about it is visible in a box — its duration is exact, its
// composition offset is right, its size is real — so no structural reading of
// the segment can find it, and the only assertion that can is this one: the real
// samples a damaged position carries are the fixture's own units up to the hole,
// in order, and nothing after it. It is asserted for all three policies because
// truncation is what the three of them share; what differs is only what covers
// the rest.
func TestNoPolicyPublishesAFrameFromAfterAHole(t *testing.T) {
	for _, policy := range []Policy{PolicyShort, PolicyPad, PolicySplice} {
		t.Run(string(policy), func(t *testing.T) {
			written, first := packageDamaged(t, policy)
			ingested := videoPayloads(t)

			// How many positions actually had a frame after their hole. The
			// third one has none — its damage is the stream stopping — and the
			// count is asserted at the end because this loop's bound was a grid
			// position rather than a frame number for one commit, so it built
			// nothing to look for and the whole assertion passed against a
			// packager that published every post-hole frame. A vacuous check of
			// "no corrupt segment is ever published" is worse than no check.
			checked := 0

			for position, surviving := range damagedFrames {
				seg := first + int64(position)
				body, complete := written.segment("v720", seg)
				if !complete {
					t.Fatalf("segment %d was never completed", seg)
				}
				samples := allSamples(t, body)
				if int64(len(samples)) < surviving {
					t.Fatalf("segment %d holds %d samples, fewer than the %d frames"+
						" that survived the damage", seg, len(samples), surviving)
				}
				for i := range surviving {
					want := ingested[int64(position)*50+i]
					if want == nil {
						t.Fatalf("the fixture has no frame %d at all", int64(position)*50+i)
					}
					if got := samples[i].Data; !slices.Equal(got, want) {
						t.Fatalf("segment %d sample %d is not the fixture's frame %d;"+
							" the media does not stop where the damage does",
							seg, i, int64(position)*50+i)
					}
				}
				// The frames after the hole are the ones that must not be here.
				// Every one of them is a payload this segment could only have
				// got from the ingest, so finding any of them at all is enough.
				//
				// The map is asserted non-empty first, and that is not
				// defensive: this loop's bound was a grid position rather than
				// a frame number for one commit, so it built nothing and the
				// whole assertion below it passed against a packager that
				// published every post-hole frame. A vacuous check of "no
				// corrupt segment is ever published" is worse than no check.
				dropped := map[string]int64{}
				for frame := surviving; frame < 50; frame++ {
					if payload, survived := ingested[int64(position)*50+frame]; survived {
						dropped[string(payload)] = int64(position)*50 + frame
					}
				}
				if len(dropped) > 0 {
					checked++
				}
				for i, sample := range samples {
					if frame, published := dropped[string(sample.Data)]; published {
						t.Errorf("segment %d sample %d is the fixture's frame %d, which"+
							" follows the hole and references a picture this segment"+
							" does not carry", seg, i, frame)
					}
				}
			}
			if checked < 2 {
				t.Fatalf("only %d of the capture's positions had a post-hole frame to"+
					" look for; this assertion would pass against anything", checked)
			}
		})
	}
}

// TestEveryUnitADamagedPositionDropsIsCounted is dev-658's (e2): GEN-8 ends a
// damaged position's media at the hole and drops the rest of it, and a position
// whose head was lost is dropped whole (dev-70). The units dropped are counted on
// StageEdge rather than silent.
//
// The count is checked against what the archive holds, not against the fixture's
// description of itself: under short nothing synthetic is published, so every
// unit pushed and not published is one the packager dropped, and the counter
// must say exactly that many — the frame that showed the damage and every one
// after it in its position.
func TestEveryUnitADamagedPositionDropsIsCounted(t *testing.T) {
	for _, arm := range []struct {
		name  string
		units func(t *testing.T) []api.MediaUnit
	}{
		{"holes", func(t *testing.T) []api.MediaUnit { return readUnitFixture(t, damagedFixture) }},
		{"lost_head", func(t *testing.T) []api.MediaUnit { units, _ := loseTheHead(t); return units }},
	} {
		t.Run(arm.name, func(t *testing.T) {
			written, report := newRecordingWriter(), &recordingReporter{}
			media, err := New(Options{
				Writer:    written,
				Tracks:    []TrackSpec{videoSpec(), audioSpec()},
				Clock:     frozenClock{at: packagerEpoch},
				Report:    report,
				GOPPolicy: PolicyShort,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			pushed := 0
			for _, unit := range placeOnTheGrid(t, arm.units(t)) {
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push: %v", err)
				}
				pushed++
			}
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			published := 0
			for _, track := range []api.TrackID{"v720", "a-main"} {
				for _, seg := range written.completed(track) {
					body, _ := written.segment(track, seg)
					published += len(allSamples(t, body))
				}
			}
			lost := pushed - published
			if lost == 0 {
				t.Fatal("the capture lost no unit to its damage, so this asserts nothing")
			}
			if got := report.dropped[StageEdge]; got != lost {
				t.Errorf("the packager published %d of %d units and counted %d dropped on %q, want %d",
					published, pushed, got, StageEdge, lost)
			}
		})
	}
}

// TestShortLeavesTheDamagedPositionUnderItsNominalDuration is `short` stated as
// the arithmetic the schema promises: "publishes what actually decodes and lets
// the segment be under its nominal duration".
//
// The grid is the other half and it is asserted in the same test, because the
// two together are the whole rule: every damaged position is still
// published, still numbered where it belongs, and the position after it is
// unaffected. A policy that dropped the position instead would satisfy "no
// corrupt segment" and fail this.
func TestShortLeavesTheDamagedPositionUnderItsNominalDuration(t *testing.T) {
	written, first := packageDamaged(t, PolicyShort)

	for position, surviving := range damagedFrames {
		seg := first + int64(position)
		body, complete := written.segment("v720", seg)
		if !complete {
			t.Fatalf("segment %d was never completed; short publishes what decodes"+
				" rather than nothing", seg)
		}
		if got, want := coveredTicks(t, body), surviving*videoFrame; got != want {
			t.Errorf("segment %d covers %d ticks, want the %d frames that survived (%d ticks)",
				seg, got, surviving, want)
		}
		if got := coveredTicks(t, body); got >= videoSegment {
			t.Errorf("segment %d covers %d ticks, which is its whole nominal %d;"+
				" short publishes nothing the encoder did not send", seg, got, videoSegment)
		}
	}

	if got, want := written.completed("v720"), []int64{first, first + 1, first + 2}; !slices.Equal(got, want) {
		t.Errorf("the damaged run completed video segments %v, want %v — a damaged"+
			" position must not renumber the one after it", got, want)
	}
	// Audio is untouched by the capture's damage, so it is untouched here: the
	// per-track independence PKG-5 and ADR-0012 rest on is a property of the
	// fragmenters and this is the cheapest place it can be seen failing. A full
	// 2 s position is 93 or 94 frames of 1024-sample AAC at 48 kHz (TIME-4), so
	// anything below 93 is a track this damage reached.
	for position := range damagedFrames {
		body, complete := written.segment("a-main", first+int64(position))
		if !complete {
			t.Fatalf("audio position %d was never completed; only video was damaged", position)
		}
		if got := len(allSamples(t, body)); got < 93 {
			t.Errorf("audio position %d holds %d frames, want a full 93 or 94 —"+
				" the damage reached a track the capture never touched", position, got)
		}
	}
}

// TestPadHoldsTheLastPictureToTheBoundaryWithAContinuingFrameNum is the half of
// `pad` that a byte golden cannot see.
//
// A repeated frame that is coded as a fresh picture, or as a P_Skip whose
// frame_num restarts at zero, is a gap_in_frame_num to every conforming decoder
// — a frame the decoder is entitled to reject, published under a policy whose
// whole promise is that the picture stays on screen. So the slice headers are
// read back: every concealing sample is a P slice, none is a random access
// point, and frame_num continues the encoder's own counting one at a time from
// the last real frame the position carried.
func TestPadHoldsTheLastPictureToTheBoundaryWithAContinuingFrameNum(t *testing.T) {
	written, first := packageDamaged(t, PolicyPad)
	sps, pps := fixtureParameterSets(t)

	for position, surviving := range damagedFrames {
		seg := first + int64(position)
		body, complete := written.segment("v720", seg)
		if !complete {
			t.Fatalf("segment %d was never completed", seg)
		}
		if got := coveredTicks(t, body); got != videoSegment {
			t.Errorf("segment %d covers %d ticks, want the whole %d — pad repeats"+
				" the last good frame *to the boundary*", seg, got, videoSegment)
		}

		samples := allSamples(t, body)
		// frame_num counts modulo MaxFrameNum, which this capture's SPS makes
		// sixteen — smaller than the run a pad produces, so the wrap is
		// exercised on every position rather than being a branch nothing takes.
		maxFrameNum := uint32(1) << (sps.Log2MaxFrameNumMinus4 + 4)
		want := lastSliceHeader(t, samples[surviving-1].Data, sps, pps).FrameNum
		for i, sample := range samples[surviving:] {
			header := lastSliceHeader(t, sample.Data, sps, pps)
			want = (want + 1) % maxFrameNum
			if header.FrameNum != want {
				t.Fatalf("segment %d: repeat %d carries frame_num %d, want %d —"+
					" a repeat that restarts the numbering is a gap_in_frame_num",
					seg, i, header.FrameNum, want)
			}
			if header.SliceType != avc.SLICE_P {
				t.Errorf("segment %d: repeat %d is slice type %v, want a P slice —"+
					" a repeat carries no picture of its own", seg, i, header.SliceType)
			}
			if sample.Flags == mp4.SyncSampleFlags {
				t.Errorf("segment %d: repeat %d is marked a sync sample; a P_Skip"+
					" that a player could seek to references a frame it has not decoded",
					seg, i)
			}
		}
	}
}

// TestSpliceCoversTheRemainderFromTheGeneratorStartingOnAnIDR is the half of
// `splice` that decides whether the spliced tail decodes at all.
//
// internal/slate lays a segment as an IDR followed by P_Skips whose frame_num
// counts from it, so a remainder taken from the middle of that run — the frames
// whose grid positions happen to match the damage — would reference an IDR the
// damaged segment never carried. Taking the head of the run and laying it from
// the damage is what makes the tail self-contained, and this is the assertion
// that says so: the first concealing sample is a random access point and an IDR
// slice, and the ones after it are not.
func TestSpliceCoversTheRemainderFromTheGeneratorStartingOnAnIDR(t *testing.T) {
	written, first := packageDamaged(t, PolicySplice)
	sps, pps := fixtureParameterSets(t)

	for position, surviving := range damagedFrames {
		seg := first + int64(position)
		body, complete := written.segment("v720", seg)
		if !complete {
			t.Fatalf("segment %d was never completed", seg)
		}
		if got := coveredTicks(t, body); got != videoSegment {
			t.Errorf("segment %d covers %d ticks, want the whole %d — splice fills"+
				" the remainder from the generator", seg, got, videoSegment)
		}

		samples := allSamples(t, body)
		opening := samples[surviving]
		if opening.Flags != mp4.SyncSampleFlags {
			t.Errorf("segment %d: the spliced remainder opens on a non-sync sample;"+
				" nothing after it can decode", seg)
		}
		if got := lastSliceHeader(t, opening.Data, sps, pps).SliceType; got != avc.SLICE_I {
			t.Errorf("segment %d: the spliced remainder opens on slice type %v, want an I slice", seg, got)
		}
		for i, sample := range samples[surviving+1:] {
			if sample.Flags == mp4.SyncSampleFlags {
				t.Errorf("segment %d: spliced frame %d is a second random access point;"+
					" a slate segment is one IDR and a run of P_Skips", seg, i+1)
			}
		}
	}
}

// TestEveryPolicyPublishesAnInternallyConsistentSegment is the in-process half
// of the conformance check.
//
// GPAC and mediastreamvalidator are what actually settle "every segment emitted
// under every policy passes", and they run outside `go test` — `make
// oracle-check` shows the goldens below to MP4Box, and the Apple validator needs
// a live origin. What can be asserted here is the arithmetic those two derive
// their verdicts from, and it is asserted for every published segment of every
// policy rather than for a sampled one: a segment re-parses, opens on exactly one
// styp, and its fragments partition its presentation interval without
// overlapping — which is the sum mediastreamvalidator turns into a frame rate,
// and the sum that made a healthy live channel report -50041 the last time it
// was wrong (see cutsCleanlyBefore).
func TestEveryPolicyPublishesAnInternallyConsistentSegment(t *testing.T) {
	for _, policy := range []Policy{PolicyShort, PolicyPad, PolicySplice} {
		t.Run(string(policy), func(t *testing.T) {
			written, _ := packageDamaged(t, policy)
			checked := 0
			for _, track := range []api.TrackID{"v720", "a-main"} {
				for _, seg := range written.completed(track) {
					body, _ := written.segment(track, seg)
					parsed := mustParseSegment(t, body)
					if len(parsed.Segments[0].Fragments) == 0 {
						t.Fatalf("%s segment %d parsed as no fragments at all", track, seg)
					}

					var (
						spans      int64
						previousHi int64
						havePrev   bool
					)
					for i, fragment := range parsed.Segments[0].Fragments {
						lo, hi, _ := presentationSpan(fragment)
						spans += hi - lo
						if havePrev && lo < previousHi {
							t.Errorf("%s segment %d: fragment %d starts presenting %d ticks"+
								" before fragment %d has finished", track, seg, i, previousHi-lo, i-1)
						}
						previousHi, havePrev = hi, true
					}
					if got := coveredTicks(t, body); spans != got {
						t.Errorf("%s segment %d: its fragments span %d ticks between them"+
							" over a segment of %d; a sum that is not the segment reads"+
							" back as a frame-rate change", track, seg, spans, got)
					}
					checked++
				}
			}
			if checked < 6 {
				t.Fatalf("only %d segments were checked under %s; the damaged fixture"+
					" produces three positions on each of two tracks", checked, policy)
			}
		})
	}
}

// TestAHealthyReorderedPositionIsNeverJudgedShort is the negative half of the
// shortfall measurement, and it exists because the fixture the positive half
// runs on cannot express the way it goes wrong.
//
// The damaged capture is `-bf 0`, so its every composition offset is zero and a
// shortfall measured in decode time and one measured in presentation time are
// the same number. On a reordered stream they are not: a segment's tfdt is below
// its own first presentation instant by the leading composition offset, so a
// decode reading calls *every* position short by the reorder depth — and under
// pad or splice that means every healthy segment of a B-frame channel gets
// frames appended to it that the encoder never sent.
//
// So the reordered fixture is packaged under pad and the assertion is that
// nothing was invented: every sample of every position but the trailing one is a
// unit the fixture actually carried. The trailing one is excluded because a
// capture ends mid-position and filling that is the policy working.
func TestAHealthyReorderedPositionIsNeverJudgedShort(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		GOPPolicy: PolicyPad,
		Conceal:   newSlateConcealer(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ingested := map[string]bool{}
	units := readUnitFixture(t, bframeFixture)
	for _, unit := range units {
		ingested[string(unit.Payload)] = true
	}
	for _, placed := range placeOnTheGrid(t, units) {
		if err := media.Push(placed); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	produced := written.completed("v720")
	if len(produced) < 3 {
		t.Fatalf("the reordered fixture completed %d video positions, want at least three", len(produced))
	}
	reordered := 0
	for _, seg := range produced[:len(produced)-1] {
		body, _ := written.segment("v720", seg)
		for i, sample := range allSamples(t, body) {
			if !ingested[string(sample.Data)] {
				t.Fatalf("position %d sample %d is not a frame the encoder sent;"+
					" a healthy reordered position was judged short", seg, i)
			}
			if sample.CompositionTimeOffset > 0 {
				reordered++
			}
		}
	}
	if reordered == 0 {
		t.Error("no sample in any checked position carries a composition offset;" +
			" this test asserts nothing about a stream that does not reorder")
	}
}

// What the reordered fixture discriminates, measured rather than reasoned (dev-18):
// replacing conceal's presentation reading (segEnd) with the decode one (tfdt plus
// the durations) is caught twice over. With only the comparison read in decode
// time, TestAHealthyPositionIsNotRecordedConcealed fails — every healthy position
// is recorded concealed by 80 ms, which is 7200 ticks, the two-frame reorder
// delay. With the concealing run laid from the same reading, the test above fails
// as well, because two frames the encoder never sent are appended to every
// position.
//
// A note here once said the opposite: that both captures use closed GOPs, so a
// segment's opening sample decodes and presents at the same instant and the two
// readings are the same number, and that only an open-GOP capture could tell them
// apart. Its arithmetic was wrong. A closed GOP with B-frames still carries the
// reorder delay on its IDR — units-bframes.golden's IDR at two seconds has dts
// 180000 and pts 187200 — so a healthy position's decode end is 7200 ticks below
// its boundary. The comparison-only mutation survived on the day the note was
// written only because the run was still laid from the presentation end: the
// phantom shortfall produced no bytes, and nothing recorded it until dev-19 made a
// concealed position a row. And an open-GOP capture would not have been the
// instrument. x264's open-GOP keyframes are non-IDR I slices with a recovery-point
// SEI, which internal/demux/es/avc.go does not mark RandomAccess, so every position
// after the first opens on a non-sync unit and is a lost head (dev-70) — input out of
// contract under PKG-6, not a healthy reordered stream.

// TestTheDeadlineBackstopPublishesADamagedPositionOnTime is the grid-never-blocks
// rule for the one position no later unit closes: the truncated trailing GOP.
//
// Nothing arrives after it, so the ordinary closer — the next position's first
// unit — never comes, and what publishes it is PKG-5's existing backstop. The
// assertion is that GEN-8 changed neither of that deadline's two halves: the
// position is still absent before it and complete after it, at the same instant
// it would have been without any damage at all.
func TestTheDeadlineBackstopPublishesADamagedPositionOnTime(t *testing.T) {
	written := newRecordingWriter()
	clock := &steppingClock{at: packagerEpoch}
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     clock,
		Missing:   written,
		GOPPolicy: PolicySplice,
		Conceal:   newSlateConcealer(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range placeOnTheGrid(t, readUnitFixture(t, damagedFixture)) {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	// The two positions before it closed the ordinary way, on the first unit of
	// the position after them; the truncated one has no such unit and is the
	// only thing still open.
	produced := written.completed("v720")
	if len(produced) != 2 {
		t.Fatalf("%d video positions completed before any deadline fired, want the two"+
			" that a later unit closed", len(produced))
	}
	trailing := produced[1] + 1

	// The deadline is d·(N+1) since the grid's origin plus the grace
	// checkDeadline computes, which is one segment plus ADR-0002's snap
	// residual bound. Nothing here restates that arithmetic: the clock is moved
	// to well past it and the backstop is asked.
	clock.at = timing.InstantOfSegment(fixtureGrid(t).Config(), trailing+1).Add(4 * 2 * time.Second)
	if err := media.CheckDeadlines(clock.at); err != nil {
		t.Fatalf("CheckDeadlines: %v", err)
	}
	if _, complete := written.segment("v720", trailing); !complete {
		t.Fatal("the truncated trailing position was still open after its PKG-5 deadline")
	}
	if got, want := written.completed("v720"),
		[]int64{trailing - 2, trailing - 1, trailing}; !slices.Equal(got, want) {
		t.Errorf("the backstop completed video positions %v, want %v — a damaged"+
			" position must not renumber the one after it", got, want)
	}
}

// TestAConcealedSegmentIsAGolden puts all three GEN-8 answers to one damaged
// position in front of GPAC as well: internal/packager/oracle.go finds its
// inputs by walking this directory, so a golden here is also an oracle input.
// Until these existed the lane had never been shown a segment whose samples did
// not all come from an encoder.
//
// PolicyShort is here although it adds no sample the encoder did not send, and
// that is the reason it is here: it still publishes a position whose media stops
// short of its nominal end, and whether an independent reader calls that
// well-formed is a question no in-process assertion can answer. Reading the
// three side by side is also what makes the other two legible — a pad and a
// splice are only interesting against the truncation they conceal.
func TestAConcealedSegmentIsAGolden(t *testing.T) {
	for _, golden := range []struct {
		policy Policy
		name   string
	}{
		{PolicyShort, "video-segment-short"},
		{PolicyPad, "video-segment-padded"},
		{PolicySplice, "video-segment-spliced"},
	} {
		written, first := packageDamaged(t, golden.policy)
		body, complete := written.segment("v720", first+1)
		if !complete {
			t.Fatalf("%s: segment 1 was never completed", golden.policy)
		}
		testgolden.Assert(t, golden.name, body)
	}
}

// packageDamaged runs the damaged fixture through the real anchoring stage and a
// packager on one policy, and returns what the writer received together with the
// first grid position the video track produced. The position is found rather than
// stated: it is a grid position counted from the epoch, so it is a function of the
// wall clock the fixture's units arrive on.
func packageDamaged(t *testing.T, policy Policy) (*recordingWriter, int64) {
	t.Helper()
	return packageDamagedLogging(t, policy, nil)
}

// packageDamagedLogging is packageDamaged with the packager's log handed in.
func packageDamagedLogging(t *testing.T, policy Policy, logger *slog.Logger) (*recordingWriter, int64) {
	t.Helper()

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Concealed: written,
		GOPPolicy: policy,
		Conceal:   newSlateConcealer(t),
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range placeOnTheGrid(t, readUnitFixture(t, damagedFixture)) {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	produced := written.completed("v720")
	if len(produced) != 3 {
		t.Fatalf("the damaged run completed %d video positions, want the capture's three", len(produced))
	}
	return written, produced[0]
}

// slateConcealer stands in for internal/channel's Sink, which is the tree's one
// Concealer and which this package cannot import: internal/channel imports
// internal/packager, so the dependency only runs one way.
//
// It is a stand-in for the *dispatch* and not for the frames. Both arms call the
// same two internal/slate entry points the sink's own Conceal does — Generate
// for splice, RepeatAVC for pad — so the bytes these tests assert on are the
// bytes a channel publishes. What is not covered here is the sink's half of the
// wiring: which track is fillable, which parameter sets are live, and what a
// generator's refusal does. internal/channel/fill_test.go owns that.
type slateConcealer struct {
	generator *slate.Generator
	grid      api.GridConfig
	sets      map[api.TrackID]api.ParamSets
	timescale map[api.TrackID]int64
}

func newSlateConcealer(t *testing.T) *slateConcealer {
	t.Helper()
	return newSlateConcealerFor(t, damagedFixture)
}

// newSlateConcealerFor is the same dispatch over another capture's parameter
// sets, for the runs whose fixture is not the damaged one.
func newSlateConcealerFor(t *testing.T, fixture string) *slateConcealer {
	t.Helper()

	c := &slateConcealer{
		generator: slate.New(slate.Options{}),
		grid:      fixtureGrid(t).Config(),
		sets:      map[api.TrackID]api.ParamSets{},
		timescale: map[api.TrackID]int64{"v720": timing.VideoTimescale, "a-main": timing.AudioTimescale},
	}
	for _, unit := range readUnitFixture(t, fixture) {
		if unit.ParamSets != nil {
			c.sets[unit.TrackID] = *unit.ParamSets
		}
	}
	return c
}

func (c *slateConcealer) Conceal(request Concealment) ([]api.MediaUnit, error) {
	sets, described := c.sets[request.Track]
	if !described {
		return nil, nil
	}
	target := api.SlateTarget{
		Track:     request.Track,
		Timescale: c.timescale[request.Track],
		Grid:      c.grid,
		ParamSets: sets,
	}

	if request.Policy == PolicySplice {
		return c.generator.Generate(target, api.SlateSpan{FirstSegment: request.Segment, Segments: 1})
	}

	count := int((request.To - request.From + request.Step - 1) / request.Step)
	repeats, err := slate.RepeatAVC(sets, request.Last, request.Latest, count)
	if err != nil {
		return nil, nil
	}
	units := make([]api.MediaUnit, 0, len(repeats))
	at := request.From
	for _, payload := range repeats {
		units = append(units, api.MediaUnit{TrackID: request.Track, Payload: payload, PTS: at, DTS: at})
		at += request.Step
	}
	return units, nil
}

// steppingClock is frozenClock with a settable instant, for the one test that
// has to move past a deadline.
type steppingClock struct{ at time.Time }

func (c *steppingClock) Now() time.Time                  { return c.at }
func (c *steppingClock) Since(t time.Time) time.Duration { return c.at.Sub(t) }

var _ timing.Clock = (*steppingClock)(nil)

// coveredTicks is how much of a segment its samples actually cover: the latest
// instant any of them is still being presented at, minus the earliest instant
// any of them is first shown. It is the presentation reading and not a sum of
// durations, because those are two different numbers as soon as anything
// reorders and the segment is a presentation interval.
func coveredTicks(t *testing.T, body []byte) int64 {
	t.Helper()

	var lo, hi int64
	for i, fragment := range mustParseSegment(t, body).Segments[0].Fragments {
		fragLo, fragHi, _ := presentationSpan(fragment)
		if i == 0 || fragLo < lo {
			lo = fragLo
		}
		if i == 0 || fragHi > hi {
			hi = fragHi
		}
	}
	return hi - lo
}

// allSamples is every sample of a segment, in decode order across its fragments.
func allSamples(t *testing.T, body []byte) []mp4.FullSample {
	t.Helper()

	var samples []mp4.FullSample
	for _, fragment := range mustParseSegment(t, body).Segments[0].Fragments {
		decode := fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime()
		for i, sample := range fragment.Moof.Traf.Trun.Samples {
			samples = append(samples, mp4.FullSample{
				Sample:     sample,
				DecodeTime: decode,
				Data:       fragment.Mdat.Data[sampleOffset(fragment, i):sampleOffset(fragment, i+1)],
			})
			decode += uint64(sample.Dur)
		}
	}
	return samples
}

// sampleOffset is where sample i begins in a fragment's mdat: the sizes before
// it, which is the only index a trun carries.
func sampleOffset(fragment *mp4.Fragment, i int) uint32 {
	var offset uint32
	for _, sample := range fragment.Moof.Traf.Trun.Samples[:i] {
		offset += sample.Size
	}
	return offset
}

// videoPayloads is the damaged fixture's video access units keyed by their frame
// number, which is what a published sample is compared against.
//
// Keyed by the frame number derived from the timestamp rather than by position
// in the stream, because the stream is missing thirty-one of its frames: an
// index into what survived is not a frame number, and a test that used one would
// be comparing segment 1's opening sample against frame 50 by calling frame 55
// frame 50.
func videoPayloads(t *testing.T) map[int64][]byte {
	t.Helper()

	payloads := map[int64][]byte{}
	var base int64
	for _, unit := range readUnitFixture(t, damagedFixture) {
		if unit.TrackID != "v720" {
			continue
		}
		if len(payloads) == 0 {
			base = unit.DTS
		}
		payloads[(unit.DTS-base)/mpeg2TSFrameStep] = unit.Payload
	}
	return payloads
}

// fixtureParameterSets parses the capture's own SPS and PPS, which every slice
// header below is read against.
func fixtureParameterSets(t *testing.T) (*avc.SPS, *avc.PPS) {
	t.Helper()

	for _, unit := range readUnitFixture(t, damagedFixture) {
		if unit.TrackID != "v720" || unit.ParamSets == nil {
			continue
		}
		sps, err := avc.ParseSPSNALUnit(unit.ParamSets.Records[0], true)
		if err != nil {
			t.Fatalf("parsing the fixture's SPS: %v", err)
		}
		pps, err := avc.ParsePPSNALUnit(unit.ParamSets.Records[1], map[uint32]*avc.SPS{sps.ParameterID: sps})
		if err != nil {
			t.Fatalf("parsing the fixture's PPS: %v", err)
		}
		return sps, pps
	}
	t.Fatal("the damaged fixture carries no video parameter sets")
	return nil, nil
}

// lastSliceHeader reads the header of the last coded slice in a sample. The last
// one rather than the first because an IDR sample carries its parameter sets in
// front of the picture, exactly as the encoder sent them.
func lastSliceHeader(t *testing.T, sample []byte, sps *avc.SPS, pps *avc.PPS) *avc.SliceHeader {
	t.Helper()

	var header *avc.SliceHeader
	for offset := 0; offset+4 <= len(sample); {
		size := int(binary.BigEndian.Uint32(sample[offset:]))
		offset += 4
		if size <= 0 || offset+size > len(sample) {
			break
		}
		nalu := sample[offset : offset+size]
		offset += size
		switch avc.GetNaluType(nalu[0]) {
		case avc.NALU_IDR, avc.NALU_NON_IDR:
			parsed, err := avc.ParseSliceHeader(nalu,
				map[uint32]*avc.SPS{sps.ParameterID: sps}, map[uint32]*avc.PPS{pps.PicParameterSetID: pps})
			if err != nil {
				t.Fatalf("parsing a slice header: %v", err)
			}
			header = parsed
		}
	}
	if header == nil {
		t.Fatal("a published sample carries no coded slice at all")
	}
	return header
}

// readUnitFixture parses one of internal/channel's derivations into the units
// the pipeline sees.
func readUnitFixture(t *testing.T, path string) []api.MediaUnit {
	t.Helper()

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("reading %s: %v (run `make fixtures`)", path, err)
	}
	defer func() { _ = file.Close() }()

	// wire mirrors internal/channel/gen.go's unit record; gob matches the
	// fields by name, so a format change is a decode error naming the field
	// rather than a garbled parse.
	var wire []struct {
		Track         string
		PTS, DTS      int64
		ArrivalOffset time.Duration
		RandomAccess  bool
		Codec         string
		ParamSets     [][]byte
		Payload       []byte
	}
	if err := gob.NewDecoder(file).Decode(&wire); err != nil {
		t.Fatalf("parsing %s: %v; regenerate it with `make fixtures`", path, err)
	}

	units := make([]api.MediaUnit, 0, len(wire))
	for _, u := range wire {
		unit := api.MediaUnit{
			TrackID:      api.TrackID(u.Track),
			PTS:          u.PTS,
			DTS:          u.DTS,
			ArrivalTS:    packagerEpoch.Add(u.ArrivalOffset),
			RandomAccess: u.RandomAccess,
			Payload:      u.Payload,
		}
		if u.Codec != "" {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecID(u.Codec), Records: u.ParamSets}
		}
		units = append(units, unit)
	}
	return units
}

// TestEveryConcealedPositionIsOnTheTimeline is GEN-8's visibility clause: the
// choice made at a truncation boundary is a row, not only a counter.
//
// It runs under all three policies because `short` is the one the clause is
// really about. Under pad and splice there are bytes covering the remainder and
// an operator can hear the fault; under short there is nothing to see at all,
// and before this row the only trace a concealed position left was a metric a
// scrape window later cannot answer for (which is what StateChange's own doc
// comment says about a channel's condition, for the same reason).
//
// The shortfall asserted is what the *media* left uncovered and never what the
// concealment then put there: it is stated from damagedFrames, so a row that
// reported the covered remainder as zero under pad would fail here while the
// bytes it describes stayed correct.
func TestEveryConcealedPositionIsOnTheTimeline(t *testing.T) {
	for _, policy := range []Policy{PolicyShort, PolicyPad, PolicySplice} {
		t.Run(string(policy), func(t *testing.T) {
			written, first := packageDamaged(t, policy)

			rows := written.concealedOn("v720")
			if len(rows) != len(damagedFrames) {
				t.Fatalf("%d rows for v720, want the capture's %d damaged positions: %+v",
					len(rows), len(damagedFrames), rows)
			}
			for position, surviving := range damagedFrames {
				row := rows[position]
				if want := first + int64(position); row.Position != want {
					t.Errorf("row %d names position %d, want %d", position, row.Position, want)
				}
				if row.Policy != api.ConcealPolicy(policy) {
					t.Errorf("position %d recorded policy %q, want %q — the row states"+
						" what covered the remainder", row.Position, row.Policy, policy)
				}
				uncovered := videoSegment - surviving*videoFrame
				want := time.Duration(uncovered) * time.Second / time.Duration(timing.VideoTimescale)
				if row.Shortfall != want {
					t.Errorf("position %d recorded a shortfall of %v, want %v — %d of the"+
						" position's frames arrived", row.Position, row.Shortfall, want, surviving)
				}
			}
		})
	}
}

// TestAHealthyPositionIsNotRecordedConcealed is the negative half, and without
// it the row above could be one per segment on every channel in the tree.
//
// The reordered capture is the fixture that would produce exactly that: a
// shortfall read in decode time calls every position of a B-frame stream short
// by the reorder depth (see TestAHealthyReorderedPositionIsNeverJudgedShort,
// which asserts the same reading through the bytes). The trailing position is
// excluded for that test's reason — a capture ends mid-position, and a partial
// segment at a boundary is the row working rather than a false one.
func TestAHealthyPositionIsNotRecordedConcealed(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Concealed: written,
		GOPPolicy: PolicyPad,
		Conceal:   newSlateConcealer(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, placed := range placeOnTheGrid(t, readUnitFixture(t, bframeFixture)) {
		if err := media.Push(placed); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	produced := written.completed("v720")
	if len(produced) < 3 {
		t.Fatalf("the reordered fixture completed %d video positions, want at least three", len(produced))
	}
	trailing := produced[len(produced)-1]
	for _, row := range written.concealedOn("v720") {
		if row.Position != trailing {
			t.Errorf("healthy position %d was recorded concealed by %v; only the"+
				" position the capture ends inside falls short", row.Position, row.Shortfall)
		}
	}
}

// TestTheRecordedPolicyIsTheOneApplied: a channel configured for pad or splice
// on a Configuration nothing can conceal publishes short, and the row has to
// say short.
//
// It is the one assertion the damaged-capture runs above cannot make. All three
// of them are wired to a concealer, so the configured answer and the applied
// one are the same string and a row that reported the configured one would pass
// every check there — while telling an operator that the last decodable picture
// was held to the boundary on a position that carries nothing after the hole.
func TestTheRecordedPolicyIsTheOneApplied(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Concealed: written,
		GOPPolicy: PolicyPad,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range placeOnTheGrid(t, readUnitFixture(t, damagedFixture)) {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rows := written.concealedOn("v720")
	if len(rows) != len(damagedFrames) {
		t.Fatalf("%d rows for v720, want the capture's %d damaged positions", len(rows), len(damagedFrames))
	}
	for _, row := range rows {
		if row.Policy != api.ConcealShort {
			t.Errorf("position %d recorded policy %q with no concealer wired;"+
				" nothing covered the remainder, so the answer applied was %q",
				row.Position, row.Policy, api.ConcealShort)
		}
	}
}

// --- the head of a position (dev-70) -------------------------------------------
//
// Every capture above loses frames *inside* a position. dev-70 lost the frames at
// the front of one: under a 500 ms flap the boundary IDR and the eleven frames
// behind it fell in a closed window, the first surviving unit was a P-frame at
// .48, and the packager opened the position on it — eleven frames referencing a
// picture that was not there, ahead of the slate's IDR, a 0.52 s hole at every
// boundary, and a shortfall of 1.08 s recorded for a position with nothing
// decodable in it. hls.js and dash.js both stalled. No committed capture has
// that shape, so it is cut from the healthy one rather than recorded into a
// fifth fixture: position 1's frames [50, 62) are removed and nothing else is,
// which leaves a run carrying dev-70's damage class and no other.

// healthyFixture is the undamaged capture; see gop_test.go's opening comment.
const healthyFixture = "../channel/testdata/units.fixture"

// The cut: position 1's boundary IDR and the eleven frames behind it.
const (
	lostHeadFrom = 50
	lostHeadTo   = 62
)

// loseTheHead is the healthy capture with position 1's head cut out, together
// with the payloads of the frames that *did* arrive for that position keyed by
// frame number — every one of them references the lost IDR, and no policy may
// publish any of them. It guards what it cuts: the first frame removed has to be
// a sync sample, or this is a hole and not a lost head.
func loseTheHead(t *testing.T) ([]api.MediaUnit, map[string]int64) {
	t.Helper()

	var (
		units     []api.MediaUnit
		survivors = map[string]int64{}
		base      int64
		seen      bool
		cutIDR    bool
	)
	for _, unit := range readUnitFixture(t, healthyFixture) {
		if unit.TrackID == "v720" {
			if !seen {
				base, seen = unit.DTS, true
			}
			frame := (unit.DTS - base) / mpeg2TSFrameStep
			switch {
			case frame >= lostHeadFrom && frame < lostHeadTo:
				cutIDR = cutIDR || (frame == lostHeadFrom && unit.RandomAccess)
				continue
			case frame >= lostHeadTo && frame < 2*lostHeadFrom:
				survivors[string(unit.Payload)] = frame
			}
		}
		units = append(units, unit)
	}
	if !cutIDR {
		t.Fatalf("frame %d of the healthy capture is not a sync sample; the cut is a hole, not a lost head", lostHeadFrom)
	}
	if len(survivors) == 0 {
		t.Fatal("no frame survived the cut; there is nothing for the packager to wrongly publish")
	}
	return units, survivors
}

// packageLostHead runs the cut capture through the real anchoring stage and a
// packager on one policy, the way packageDamaged does, and returns the writer,
// the first video position produced and the surviving frames of the damaged one.
func packageLostHead(t *testing.T, policy Policy) (*recordingWriter, int64, map[string]int64) {
	t.Helper()

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Missing:   written,
		Concealed: written,
		GOPPolicy: policy,
		Conceal:   newSlateConcealer(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	units, survivors := loseTheHead(t)
	for _, unit := range placeOnTheGrid(t, units) {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The capture is three positions exactly — IDRs at frames 0, 50 and 100,
	// nothing left open at Close — so the run's first position is the one before
	// the lost head under every policy.
	produced := written.completed("v720")
	if len(produced) < 2 {
		t.Fatalf("the cut run completed %d video positions, want at least the two either side of the cut", len(produced))
	}
	return written, produced[0], survivors
}

// TestNoPolicyOpensAPositionOnANonSyncHead is "never a corrupt segment" at the
// one place TestNoPolicyPublishesAFrameFromAfterAHole cannot see: the head.
//
// Every published video position opens on a sync sample; none of the frames
// that arrived for the damaged position is published anywhere; and the position
// *before* it ends where its own media ended — its last frame at its nominal
// duration rather than stretched across the hole, which is truncate's rule
// applied at a boundary. Audio is untouched, and that is the whole of "the rule
// is video-only in effect": every audio unit is a sync sample, so it never fires.
func TestNoPolicyOpensAPositionOnANonSyncHead(t *testing.T) {
	for _, policy := range []Policy{PolicyShort, PolicyPad, PolicySplice} {
		t.Run(string(policy), func(t *testing.T) {
			written, first, survivors := packageLostHead(t, policy)

			for _, seg := range written.completed("v720") {
				body, _ := written.segment("v720", seg)
				samples := allSamples(t, body)
				if samples[0].Flags != mp4.SyncSampleFlags {
					t.Errorf("segment %d opens on a non-sync sample; a client decoding"+
						" from its first sample has no picture to reference", seg)
				}
				for i, sample := range samples {
					if frame, arrived := survivors[string(sample.Data)]; arrived {
						t.Errorf("segment %d sample %d is the capture's frame %d, which arrived"+
							" behind a lost IDR and cannot decode", seg, i, frame)
					}
				}
			}

			body, _ := written.segment("v720", first)
			if got := coveredTicks(t, body); got != videoSegment {
				t.Errorf("the position before the lost head covers %d ticks, want its whole %d",
					got, videoSegment)
			}
			samples := allSamples(t, body)
			if last := samples[len(samples)-1]; int64(last.Dur) != videoFrame {
				t.Errorf("the position before the lost head ends on a frame %d ticks long, want %d"+
					" — a frame stretched across the hole is the concealed tail ADR-0008 forbids",
					last.Dur, videoFrame)
			}

			for _, seg := range []int64{first, first + 1, first + 2} {
				audio, complete := written.segment("a-main", seg)
				if !complete {
					t.Fatalf("audio position %d was never completed; only video lost its head", seg)
				}
				if got := len(allSamples(t, audio)); got < 93 {
					t.Errorf("audio position %d holds %d frames, want a full 93 or 94", seg, got)
				}
			}
		})
	}
}

// TestSpliceCoversAPositionWhoseHeadWasLostFromItsStart is GEN-8's own words
// applied to the head: the whole position from the generator, from the
// position's start. One segment whose tfdt is d·N, opening on the generator's
// IDR and covering the full nominal duration; one row whose shortfall is the
// whole position — dev-70 recorded 1.08 s for a position with nothing decodable in
// it, because eleven undecodable frames were counted as coverage.
func TestSpliceCoversAPositionWhoseHeadWasLostFromItsStart(t *testing.T) {
	written, first, _ := packageLostHead(t, PolicySplice)
	sps, pps := fixtureParameterSets(t)
	seg := first + 1

	body, complete := written.segment("v720", seg)
	if !complete {
		t.Fatalf("segment %d was never completed; splice covers the position", seg)
	}
	if got := coveredTicks(t, body); got != videoSegment {
		t.Errorf("segment %d covers %d ticks, want the whole %d", seg, got, videoSegment)
	}
	samples := allSamples(t, body)
	trackGrid, err := fixtureGrid(t).Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := int64(samples[0].DecodeTime), trackGrid.PresentationStart(seg); got != want {
		t.Errorf("segment %d's tfdt is %d, want the position's own start %d — the slate is"+
			" laid from .00, not from wherever the first surviving frame fell", seg, got, want)
	}
	if samples[0].Flags != mp4.SyncSampleFlags {
		t.Errorf("segment %d opens on a non-sync sample", seg)
	}
	if got := lastSliceHeader(t, samples[0].Data, sps, pps).SliceType; got != avc.SLICE_I {
		t.Errorf("segment %d opens on slice type %v, want the generator's I slice", seg, got)
	}
	for i, sample := range samples[1:] {
		if sample.Flags == mp4.SyncSampleFlags {
			t.Errorf("segment %d: frame %d is a second random access point; a slate"+
				" position is one IDR and a run of P_Skips", seg, i+1)
		}
	}

	var rows []api.SegmentConcealed
	for _, row := range written.concealedOn("v720") {
		if row.Position == seg {
			rows = append(rows, row)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("position %d has %d segment.concealed rows, want one: %+v", seg, len(rows), rows)
	}
	if rows[0].Policy != api.ConcealSplice {
		t.Errorf("position %d recorded policy %q, want %q", seg, rows[0].Policy, api.ConcealSplice)
	}
	if want := 2 * time.Second; rows[0].Shortfall != want {
		t.Errorf("position %d recorded a shortfall of %v, want the whole %v — nothing"+
			" that arrived for it was coverage", seg, rows[0].Shortfall, want)
	}
	for _, span := range written.missing {
		t.Errorf("a missing span [%d, %d) was recorded on %s; a spliced position is"+
			" published, not missing", span.From, span.To, span.Track)
	}
	if got, want := written.completed("v720"), []int64{first, first + 1, first + 2}; !slices.Equal(got, want) {
		t.Errorf("completed video positions %v, want %v", got, want)
	}
}

// TestSpliceLaysALostHeadsSlateFromThePreviousPositionsMediaToTheBoundary: a
// position whose head was lost follows one that decodes past d·N. On dev-1477's
// shape, a rendition stepped 43 ms early, past the band, from frame 88, the
// stage puts its IDR at frame 100, and the frame after it, in the position
// before the boundary, which then ends 10,646 ticks past d·N. On dev-1384's named
// shape, inside the contract, it ends 4,797 ticks past. The slate starts where
// that media ends, not at d·N under it, and ends at d·(N+1), where the next
// position's media starts, not a frame's remainder past it. Its row states the
// span between (dev-70), and the media before it is kept as short publishes it.
func TestSpliceLaysALostHeadsSlateFromThePreviousPositionsMediaToTheBoundary(t *testing.T) {
	feeds := map[string]timingshapes.Feed{"dev-1477": {
		Family: "ladder", Source: 90000, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
		GOP: 25, Segment: 2 * time.Second, Frames: 250,
		Legs:  []timingshapes.Leg{{ID: "v1080"}, {ID: "v720", Skew: -695, Stepped: true}},
		Audio: true, StepAt: 88, Step: -3208, Phase: 1456 * time.Millisecond,
		Order: []api.TrackID{"v720", "v1080"},
	}}
	for _, f := range timingshapes.Named() {
		if f.Name == "dev-1384 step -1801 from frame 150 at GOP 50, next IDR +0" {
			feeds["dev-1384"] = f
		}
	}
	if len(feeds) != 2 {
		t.Fatalf("the named shape dev-1384 step -1801 at GOP 50 is gone")
	}
	for name, f := range feeds {
		t.Run(name, func(t *testing.T) {
			placed := identityPlace(t, f)
			spliced := identityPackage(t, f, placed, PolicySplice)
			short := identityPackage(t, f, placed, PolicyShort)
			trackGrid, err := placed[0].Grid.Track(timing.VideoTimescale)
			if err != nil {
				t.Fatal(err)
			}
			rows := map[int64]api.SegmentConcealed{}
			for _, row := range spliced.concealedOn("v720") {
				rows[row.Position] = row
			}

			checked := 0
			var prevSeg, prevEnd int64
			var prevSamples int
			for i, seg := range spliced.completed("v720") {
				body, _ := spliced.segment("v720", seg)
				samples := allSamples(t, body)
				tfdt := int64(samples[0].DecodeTime)
				end := tfdt
				for _, sample := range samples {
					end += int64(sample.Dur)
				}
				if row, lost := rows[seg]; lost && i > 0 && seg == prevSeg+1 && prevEnd > trackGrid.PresentationStart(seg) {
					checked++
					if tfdt != prevEnd {
						t.Errorf("v720 position %d's slate decodes from %d, %d ticks off position %d's end %d; it"+
							" starts where that media ends", seg, tfdt, tfdt-prevEnd, prevSeg, prevEnd)
					}
					if boundary := trackGrid.PresentationStart(seg + 1); end != boundary {
						t.Errorf("v720 position %d's slate ends at %d, %d ticks off d·(N+1) %d; it ends where"+
							" the next position's media starts", seg, end, end-boundary, boundary)
					}
					want := time.Duration(trackGrid.PresentationStart(seg+1)-prevEnd) * time.Second / time.Duration(timing.VideoTimescale)
					if row.Shortfall != want {
						t.Errorf("v720 position %d records a shortfall of %v, want %v: the position less what"+
							" position %d's media already covers", seg, row.Shortfall, want, prevSeg)
					}
					kept, _ := short.segment("v720", prevSeg)
					if want := len(allSamples(t, kept)); prevSamples != want {
						t.Errorf("v720 position %d holds %d samples under splice and %d under short: no media is"+
							" dropped for the slate", prevSeg, prevSamples, want)
					}
				}
				prevSeg, prevEnd, prevSamples = seg, end, len(samples)
			}
			if checked == 0 {
				t.Fatalf("no lost head followed a position decoding past its boundary; the shape no longer reaches dev-1477's case")
			}
		})
	}
}

// TestSpliceLaysALostHeadsSlateFromMediaReanchoredInsideItsPosition: dev-1477's
// late open, when the position before the lost head opened on one anchor and
// ended on another. On three ladder shapes ORACLE_SEED=1820 draws, the v1080
// step re-anchors v720 inside position N, whose last frame, held across the
// lost head that opens N+1 on the new anchor, ends 720 to 1,037 ticks past
// d·(N+1). The slate starts where that media ends, as on one anchor, and not
// at d·(N+1) under it (dev-1831). The slate runs on the shape's own grid.
func TestSpliceLaysALostHeadsSlateFromMediaReanchoredInsideItsPosition(t *testing.T) {
	ladder := func(rate api.Rational, clock int64, round bool, gop int, d time.Duration, frames int, legs []timingshapes.Leg,
		stepAt int, step int64, phase time.Duration, order ...api.TrackID) timingshapes.Feed {
		return timingshapes.Feed{
			Family: "ladder", Source: 90000, Clock: clock, Round: round, Rate: rate, Declared: true,
			GOP: gop, Segment: d, Frames: frames, Legs: legs, Audio: true,
			StepAt: stepAt, Step: step, StepAudio: true, Phase: phase, Order: order,
		}
	}
	feeds := []timingshapes.Feed{
		ladder(api.Rational{Num: 30, Den: 1}, 90, false, 60, 2*time.Second, 600, []timingshapes.Leg{{ID: "v1080", Stepped: true},
			{ID: "v720", Skew: 2193}, {ID: "v540", Double: true, Skew: 29}}, 270, -1120, 241*time.Millisecond, "v720", "v540", "v1080"),
		ladder(api.Rational{Num: 50, Den: 1}, 90, true, 25, 500*time.Millisecond, 250, []timingshapes.Leg{{ID: "v1080", Stepped: true},
			{ID: "v720", Skew: 1225}}, 125, -840, 367*time.Millisecond, "v1080", "v720"),
		ladder(api.Rational{Num: 60000, Den: 1001}, 0, false, 120, 2002*time.Millisecond, 1200, []timingshapes.Leg{{ID: "v1080", Stepped: true},
			{ID: "v720", Skew: 824}, {ID: "v540", Skew: 18}}, 480, -1067, 413*time.Millisecond, "v720", "v1080", "v540"),
	}
	for _, f := range feeds {
		placed := identityPlace(t, f)
		written := newRecordingWriter()
		var specs []TrackSpec
		for _, leg := range f.Legs {
			spec := videoSpec()
			spec.ID = leg.ID
			specs = append(specs, spec)
		}
		specs = append(specs, audioSpec())
		conceal := newSlateConcealer(t)
		conceal.grid = placed[0].Grid.Config()
		media, err := New(Options{
			Writer: written, Tracks: specs, Clock: frozenClock{at: packagerEpoch},
			Missing: written, Concealed: written, GOPPolicy: PolicySplice, Conceal: conceal,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, gu := range placed {
			if err := media.Push(gu); err != nil {
				t.Fatalf("%s: Push: %v", f, err)
			}
		}
		if err := media.Close(); err != nil {
			t.Fatalf("%s: Close: %v", f, err)
		}
		trackGrid, err := placed[0].Grid.Track(timing.VideoTimescale)
		if err != nil {
			t.Fatal(err)
		}
		span := func(seg int64) (tfdt, end int64, ok bool) {
			body, ok := written.segment("v720", seg)
			if !ok || len(body) == 0 {
				return 0, 0, false
			}
			samples := allSamples(t, body)
			tfdt = int64(samples[0].DecodeTime)
			end = tfdt
			for _, sample := range samples {
				end += int64(sample.Dur)
			}
			return tfdt, end, true
		}
		checked := 0
		for _, row := range written.concealedOn("v720") {
			_, prevEnd, before := span(row.Position - 1)
			tfdt, _, ok := span(row.Position)
			start := trackGrid.PresentationStart(row.Position)
			if row.Policy != api.ConcealSplice || !before || !ok || prevEnd <= start {
				continue
			}
			checked++
			if tfdt != prevEnd {
				t.Errorf("%s: v720 position %d's slate decodes from d·N%+d, under position %d's media, which ends at"+
					" d·N%+d; it starts where that media ends", f, row.Position, tfdt-start, row.Position-1, prevEnd-start)
			}
		}
		if checked == 0 {
			t.Fatalf("%s: no spliced v720 position follows media decoding past its d·N; the shape no longer reaches dev-1831's case", f)
		}
	}
}

// TestSpliceEndsALostHeadsSlateWhereTheNextPositionsMediaStarts: a lost head's
// slate, closed by push on the next position's first unit, ends where that
// unit starts when it starts within a frame past d·(N+1), not at d·(N+1) with
// a hole before it (dev-1799). On dev-1799's shape, the oracle's in-contract ladder
// whose v720 starts every position 7,085 ticks past d·N, the late slate's
// whole frames reach it. On the 100,000 draw's two shapes, a slate opened at
// d·N and a late one whose run ends 4,504 ticks short, the last frame
// stretches to it. Closed by the deadline, with no next unit in hand, the
// slate ends at d·(N+1) and the hole stays.
func TestSpliceEndsALostHeadsSlateWhereTheNextPositionsMediaStarts(t *testing.T) {
	ladder := func(phase time.Duration, legs []timingshapes.Leg, at int, step int64, order ...api.TrackID) timingshapes.Feed {
		return timingshapes.Feed{
			Family: "ladder", Source: 90000, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
			GOP: 25, Segment: 2 * time.Second, Frames: 250, Phase: phase, Legs: legs,
			Audio: true, StepAt: at, Step: step, StepAudio: true, Order: order,
		}
	}
	for _, tc := range []struct {
		name        string
		f           timingshapes.Feed
		lost, phase int64
	}{
		{"dev-1799", ladder(1240*time.Millisecond, []timingshapes.Leg{{ID: "v1080", Stepped: true},
			{ID: "v720", Skew: 2657, Stepped: true}}, 82, -39600, "v720", "v1080"), 893352602, 7085},
		{"opened at d·N", ladder(1500*time.Millisecond, []timingshapes.Leg{{ID: "v1080", Stepped: true},
			{ID: "v720", Skew: -679}}, 113, -2575, "v720", "v1080"), 893352604, 5056},
		{"run short of it", ladder(1619*time.Millisecond, []timingshapes.Leg{{ID: "v1080", Stepped: true},
			{ID: "v720", Skew: 2349, Stepped: true}, {ID: "v540", Skew: 1802, Stepped: true}}, 88, 1911,
			"v540", "v720", "v1080"), 893352602, 6264},
	} {
		t.Run(tc.name, func(t *testing.T) { testSlateEndsWhereTheNextPositionsMediaStarts(t, tc.f, tc.lost, tc.phase) })
	}
}

func testSlateEndsWhereTheNextPositionsMediaStarts(t *testing.T, f timingshapes.Feed, lost, phase int64) {
	t.Helper()
	placed := identityPlace(t, f)
	trackGrid, err := placed[0].Grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for i, gu := range placed {
		if gu.Unit.TrackID == "v720" && gu.Segment == lost {
			if last < 0 && gu.Unit.RandomAccess {
				t.Fatalf("v720 position %d opens on a sync sample; the shape no longer loses its head", lost)
			}
			last = i
		}
	}
	if last < 0 {
		t.Fatalf("v720 places nothing in position %d; the shape is gone", lost)
	}
	span := func(w *recordingWriter, seg int64) (tfdt, end int64) {
		body, ok := w.segment("v720", seg)
		if !ok {
			t.Fatalf("v720 position %d was not written", seg)
		}
		samples := allSamples(t, body)
		tfdt = int64(samples[0].DecodeTime)
		end = tfdt
		for _, sample := range samples {
			end += int64(sample.Dur)
		}
		return tfdt, end
	}
	boundary := trackGrid.PresentationStart(lost + 1)

	for _, deadline := range []bool{false, true} {
		written := newRecordingWriter()
		var specs []TrackSpec
		for _, leg := range f.Legs {
			spec := videoSpec()
			spec.ID = leg.ID
			specs = append(specs, spec)
		}
		media, err := New(Options{
			Writer: written, Tracks: append(specs, audioSpec()), Clock: frozenClock{at: packagerEpoch},
			Missing: written, Concealed: written, GOPPolicy: PolicySplice, Conceal: newSlateConcealer(t),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for i, gu := range placed {
			if err := media.Push(gu); err != nil {
				t.Fatalf("Push: %v", err)
			}
			if deadline && i == last {
				if _, err := media.tracks["v720"].completeOverdue(lost); err != nil {
					t.Fatalf("completeOverdue: %v", err)
				}
			}
		}
		if err := media.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		next, _ := span(written, lost+1)
		if next != boundary+phase {
			t.Fatalf("v720 position %d opens at d·(N+1)%+d, want %+d: the shape no longer starts its positions past d·N",
				lost+1, next-boundary, phase)
		}
		want, why := next, "push closed it on that position's first unit"
		if deadline {
			want, why = boundary, "the deadline closed it with no next unit in hand"
		}
		if _, end := span(written, lost); end != want {
			t.Errorf("deadline %t: v720 position %d's slate ends at d·(N+1)%+d, want %+d, as %s; position %d's media starts at %+d",
				deadline, lost, end-boundary, want-boundary, why, lost+1, next-boundary)
		}
	}
}

// TestSpliceEndsADoubleRateTailsSlateAtTheBoundary: a spliced tail, a position
// that opened on its sync sample and whose media stopped one to four 50 fps
// frames in, lays its slate at 25 fps from there and ends it at d·(N+1), where
// the next position's media starts. The run's 9,600-tick cadence is a lost
// head's alone (dev-1799): kept on a one-frame tail's last unit it ran 4,800 ticks
// over that media. After an odd count of three or more, the run crosses d·(N+1)
// on a unit that is not its last, and that frame ran 4,800 ticks over (dev-1820).
func TestSpliceEndsADoubleRateTailsSlateAtTheBoundary(t *testing.T) {
	f := timingshapes.Feed{
		Family: "ladder", Source: 90000, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
		GOP: 25, Segment: 2 * time.Second, Frames: 250, Phase: 500 * time.Millisecond,
		Legs: []timingshapes.Leg{{ID: "v1080"}, {ID: "v720", Double: true}},
	}
	placed := identityPlace(t, f)
	trackGrid, err := placed[0].Grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	var positions []int64
	for _, gu := range placed {
		if gu.Unit.TrackID == "v720" && (len(positions) == 0 || positions[len(positions)-1] != gu.Segment) {
			positions = append(positions, gu.Segment)
		}
	}
	if len(positions) < 4 {
		t.Fatalf("v720 places %d positions, want 4 or more; the shape is gone", len(positions))
	}
	tail := positions[2]
	boundary := trackGrid.PresentationStart(tail + 1)
	for keep := 1; keep <= 4; keep++ {
		var kept []timing.GridUnit
		seen := 0
		for _, gu := range placed {
			if gu.Unit.TrackID == "v720" && gu.Segment == tail {
				if seen++; seen > keep {
					continue
				}
				if seen == 1 && !gu.Unit.RandomAccess {
					t.Fatalf("v720 position %d opens on a non-sync sample; the shape no longer splices a tail", tail)
				}
			}
			kept = append(kept, gu)
		}
		written := identityPackage(t, f, kept, PolicySplice)
		span := func(seg int64) (tfdt, end int64, durs []uint32) {
			body, ok := written.segment("v720", seg)
			if !ok {
				t.Fatalf("keep %d: v720 position %d was not written", keep, seg)
			}
			samples := allSamples(t, body)
			tfdt = int64(samples[0].DecodeTime)
			end = tfdt
			for _, sample := range samples {
				end += int64(sample.Dur)
				durs = append(durs, sample.Dur)
			}
			return tfdt, end, durs
		}
		if next, _, _ := span(tail + 1); next != boundary {
			t.Fatalf("keep %d: v720 position %d opens at d·(N+1)%+d, want +0: the shape no longer starts its positions on d·N",
				keep, tail+1, next-boundary)
		}
		if _, end, durs := span(tail); end != boundary {
			t.Errorf("keep %d: v720 position %d's slate ends at d·(N+1)%+d, want +0, where position %d's media starts; its last"+
				" frames last %v", keep, tail, end-boundary, tail+1, durs[len(durs)-3:])
		}
	}
}

// TestSpliceEndsAMillisecondClocksTailAtTheNextPositionsMedia: a spliced tail
// on a clock coarser than the frame, 29.97 fps stamped in whole milliseconds,
// whose position lost its last one to three frames, lays its slate at the
// grid's rate, as the sink does, and ends it where the next position's media
// starts. The held frame keeps frameDuration, the first step, which is not the
// cadence on this clock (dev-1737), so the run reached d·(N+1) mid-frame and laid
// that whole frame over the next media, by 7,704 to 7,856 ticks (dev-1827).
func TestSpliceEndsAMillisecondClocksTailAtTheNextPositionsMedia(t *testing.T) {
	f := timingshapes.Feed{
		Family: "named", Source: 1000, Rate: api.Rational{Num: 30000, Den: 1001}, Declared: true,
		GOP: 150, Segment: 5005 * time.Millisecond, Frames: 900, Legs: []timingshapes.Leg{{ID: "v720"}},
		StepAt: -1, Phase: 600 * time.Millisecond,
	}
	placed := identityPlace(t, f)
	trackGrid, err := placed[0].Grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	var positions []int64
	frames := map[int64]int{}
	for _, gu := range placed {
		if len(positions) == 0 || positions[len(positions)-1] != gu.Segment {
			positions = append(positions, gu.Segment)
		}
		frames[gu.Segment]++
	}
	if len(positions) < 5 {
		t.Fatalf("v720 places %d positions, want 5 or more; the shape is gone", len(positions))
	}
	tail := positions[3]
	boundary := trackGrid.PresentationStart(tail + 1)
	for drop := 1; drop <= 3; drop++ {
		var kept []timing.GridUnit
		seen := 0
		for _, gu := range placed {
			if gu.Segment == tail {
				if seen++; seen > frames[tail]-drop {
					continue
				}
			}
			kept = append(kept, gu)
		}
		written := newRecordingWriter()
		conceal := newSlateConcealer(t)
		conceal.grid = placed[0].Grid.Config()
		media, err := New(Options{
			Writer: written, Tracks: []TrackSpec{videoSpec()}, Clock: frozenClock{at: packagerEpoch},
			Missing: written, Concealed: written, GOPPolicy: PolicySplice, Conceal: conceal,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, gu := range kept {
			if err := media.Push(gu); err != nil {
				t.Fatalf("Push: %v", err)
			}
		}
		if err := media.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		span := func(seg int64) (tfdt, end int64, durs []uint32) {
			body, ok := written.segment("v720", seg)
			if !ok {
				t.Fatalf("drop %d: v720 position %d was not written", drop, seg)
			}
			samples := allSamples(t, body)
			tfdt = int64(samples[0].DecodeTime)
			end = tfdt
			for _, sample := range samples {
				end += int64(sample.Dur)
				durs = append(durs, sample.Dur)
			}
			return tfdt, end, durs
		}
		next, _, _ := span(tail + 1)
		if next != boundary {
			t.Fatalf("drop %d: v720 position %d opens at d·(N+1)%+d, want +0: the shape no longer starts its positions on d·N",
				drop, tail+1, next-boundary)
		}
		if _, end, durs := span(tail); end != next {
			t.Errorf("drop %d: v720 position %d's slate ends at d·(N+1)%+d, want +0, where position %d's media starts; its last frames last %v",
				drop, tail, end-boundary, tail+1, durs[len(durs)-3:])
		}
	}
}

// TestSpliceEndsAnExactClocksTailAtTheNextUnitInHand: on an exact clock, a
// spliced tail whose next position's first unit is in hand ends its slate
// where that unit starts. The cap that ends the run where the track's cadence
// from its media first reaches d·(N+1) (dev-1820) is a prediction of where the next
// media starts; it ran a whole frame past the unit already in hand, by 640
// ticks on dev-1467 seed 1's video and by 184 on a stepped feed's audio (dev-1830).
// The slate runs on the shape's own grid, as the sink's does.
func TestSpliceEndsAnExactClocksTailAtTheNextUnitInHand(t *testing.T) {
	var stepped, quarter timingshapes.Feed
	for _, f := range timingshapes.Named() {
		if f.Name == "dev-1467 rate undeclared, every frame within a quarter frame, seed 1" {
			quarter = f
		}
	}
	stepped = timingshapes.Feed{
		Family: "step", Source: 90000, Rate: api.Rational{Num: 24000, Den: 1001}, Declared: true,
		GOP: 24, Segment: 1001 * time.Millisecond, Frames: 240, Phase: 535 * time.Millisecond,
		Legs:  []timingshapes.Leg{{ID: "v720", Stepped: true, Jitter: map[int]int64{120: 1330, 121: 938}}},
		Audio: true, StepAt: 84, Step: 15015, StepAudio: true,
	}
	for _, c := range []struct {
		f     timingshapes.Feed
		track api.TrackID
		frame int64
	}{{quarter, "v720", 8000}, {stepped, timingshapes.Audio, 1024}} {
		if c.f.Name == "" && c.f.Family == "" {
			t.Fatal("dev-1467 seed 1 is no longer a named shape")
		}
		label := c.f.Name
		if label == "" {
			label = c.f.String()
		}
		placed := identityPlace(t, c.f)
		written := newRecordingWriter()
		var specs []TrackSpec
		for _, leg := range c.f.Legs {
			spec := videoSpec()
			spec.ID = leg.ID
			specs = append(specs, spec)
		}
		if c.f.Audio {
			specs = append(specs, audioSpec())
		}
		timescale := timing.VideoTimescale
		if c.track == timingshapes.Audio {
			timescale = timing.AudioTimescale
		}
		conceal := newSlateConcealer(t)
		conceal.grid = placed[0].Grid.Config()
		media, err := New(Options{
			Writer: written, Tracks: specs, Clock: frozenClock{at: packagerEpoch},
			Missing: written, Concealed: written, GOPPolicy: PolicySplice, Conceal: conceal,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, gu := range placed {
			if err := media.Push(gu); err != nil {
				t.Fatalf("%s: Push: %v", label, err)
			}
		}
		if err := media.Close(); err != nil {
			t.Fatalf("%s: Close: %v", label, err)
		}
		trackGrid, err := placed[0].Grid.Track(timescale)
		if err != nil {
			t.Fatal(err)
		}
		span := func(seg int64) (tfdt, end int64, durs []uint32, ok bool) {
			body, ok := written.segment(c.track, seg)
			if !ok || len(body) == 0 {
				return 0, 0, nil, false
			}
			samples := allSamples(t, body)
			tfdt = int64(samples[0].DecodeTime)
			end = tfdt
			for _, sample := range samples {
				end += int64(sample.Dur)
				durs = append(durs, sample.Dur)
			}
			return tfdt, end, durs, true
		}
		tails := 0
		for _, row := range written.concealedOn(c.track) {
			_, end, durs, ok := span(row.Position)
			next, _, _, more := span(row.Position + 1)
			boundary := trackGrid.PresentationStart(row.Position + 1)
			if row.Policy != api.ConcealSplice || !ok || !more || next < boundary || next >= boundary+c.frame {
				continue
			}
			tails++
			if end != next {
				t.Errorf("%s: %s position %d's slate ends at d·(N+1)%+d, want %+d, where position %d's media starts; its last frames last %v",
					label, c.track, row.Position, end-boundary, next-boundary, row.Position+1, durs[max(0, len(durs)-3):])
			}
		}
		if tails == 0 {
			t.Fatalf("%s: no spliced %s position is followed by media within a frame of d·(N+1); the shape is gone", label, c.track)
		}
	}
}

// TestShortAndPadPublishNothingForAPositionWhoseHeadWasLost: nothing in the
// position decodes — short has nothing to publish and pad has no picture *from
// this position* to hold — so the position is never opened and is recorded
// missing like any position nothing was produced for (EXT-X-GAP and a 404,
// PKG-5), and the next position opens on its own IDR. Under short this was dev-70's
// first run: a quarter-second segment advertised as 2 s, and a stall.
func TestShortAndPadPublishNothingForAPositionWhoseHeadWasLost(t *testing.T) {
	for _, policy := range []Policy{PolicyShort, PolicyPad} {
		t.Run(string(policy), func(t *testing.T) {
			written, first, _ := packageLostHead(t, policy)
			seg := first + 1

			if written.began("v720", seg) {
				t.Errorf("segment %d was opened; a position with nothing decodable is not a segment", seg)
			}
			if got, want := written.completed("v720"), []int64{first, first + 2}; !slices.Equal(got, want) {
				t.Errorf("completed video positions %v, want %v — the position after the"+
					" lost head opens normally on its IDR", got, want)
			}
			for _, row := range written.concealedOn("v720") {
				if row.Position == seg {
					t.Errorf("position %d recorded concealed by %q; nothing was published to conceal",
						seg, row.Policy)
				}
			}

			var spans []api.SegmentsMissing
			for _, span := range written.missing {
				if span.Track == "v720" {
					spans = append(spans, span)
				}
			}
			if len(spans) == 0 {
				t.Fatalf("no missing span was recorded for position %d; a renderer would list"+
					" it bare, which is the 404 hls.js escalates to fatal", seg)
			}
			for _, span := range spans {
				if span.From != seg || span.To != seg+1 {
					t.Errorf("missing span [%d, %d) recorded, want exactly [%d, %d)",
						span.From, span.To, seg, seg+1)
				}
			}
		})
	}
}

// TestTheBackstopRecordsAPositionWhoseHeadWasLostAsMissing is the second road
// to the same row. The track goes dead after the lost head, so no later unit
// arrives to close anything, and PKG-5's deadline backstop finds a position that
// was never opened: completeOverdue produces nothing, the miss is reported and
// the span recorded. When the input comes back on an IDR the next position opens
// normally and closes the span at its own number.
func TestTheBackstopRecordsAPositionWhoseHeadWasLostAsMissing(t *testing.T) {
	written := newRecordingWriter()
	reporter := &recordingReporter{}
	clock := &steppingClock{at: packagerEpoch}
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     clock,
		Report:    reporter,
		Missing:   written,
		Concealed: written,
		GOPPolicy: PolicyShort,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	units, _ := loseTheHead(t)
	placed := placeOnTheGrid(t, units)
	first := int64(noSegment)
	for _, unit := range placed {
		if unit.Unit.TrackID == "v720" {
			first = unit.Segment
			break
		}
	}
	if first == noSegment {
		t.Fatal("the stage placed no video unit")
	}
	seg := first + 1

	// Everything up to the damaged position, then silence.
	var resumed []timing.GridUnit
	for _, unit := range placed {
		if unit.Segment >= seg+1 {
			resumed = append(resumed, unit)
			continue
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if written.began("v720", seg) {
		t.Fatalf("segment %d was opened on its surviving frames", seg)
	}

	// Past the damaged position's deadline — d·(N+1) plus checkDeadline's grace
	// — and short of the next position's.
	grid := fixtureGrid(t).Config()
	grace := time.Duration(timing.DeadlineGraceSegments) * 2 * time.Second
	clock.at = timing.InstantOfSegment(grid, seg+1).Add(grace + time.Second)
	if err := media.CheckDeadlines(clock.at); err != nil {
		t.Fatalf("CheckDeadlines: %v", err)
	}
	if want := fmt.Sprintf("v720/%d", seg); !slices.Contains(reporter.missed, want) {
		t.Errorf("the backstop reported %v missed, want %s among them", reporter.missed, want)
	}
	if written.began("v720", seg) {
		t.Errorf("the backstop opened segment %d; a position nothing was produced for stays absent", seg)
	}
	spans := 0
	for _, span := range written.missing {
		if span.Track != "v720" {
			continue
		}
		spans++
		if span.From != seg || span.To != seg+1 {
			t.Errorf("missing span [%d, %d) recorded, want [%d, %d)", span.From, span.To, seg, seg+1)
		}
	}
	if spans == 0 {
		t.Fatalf("the backstop recorded no missing span for position %d", seg)
	}

	// The input comes back on the next position's IDR.
	for _, unit := range resumed {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	body, complete := written.segment("v720", seg+1)
	if !complete {
		t.Fatalf("segment %d was never completed; the position after a lost head opens normally", seg+1)
	}
	if allSamples(t, body)[0].Flags != mp4.SyncSampleFlags {
		t.Errorf("segment %d opens on a non-sync sample", seg+1)
	}
	// Close settles what the Configuration leaves unruled past the clock too,
	// which is its own span; the one that matters here is the one from seg.
	for _, span := range written.missing {
		if span.Track == "v720" && span.From == seg && span.To != seg+1 {
			t.Errorf("recovery amended the span to [%d, %d), want [%d, %d)", span.From, span.To, seg, seg+1)
		}
	}
}

// refusingConcealer declines every request — a Configuration whose parameter
// sets are not stated yet, a codec with no backend — which the seam's contract
// says means "publish it short".
type refusingConcealer struct{}

func (refusingConcealer) Conceal(Concealment) ([]api.MediaUnit, error) { return nil, nil }

// TestAPadOrSpliceTheGeneratorReturnsNothingForIsRecordedShort (dev-1412): a
// generator that returns nothing for an audio tail leaves the position published
// short. Pad: the slate cannot repeat an AAC frame (RepeatAVC refuses it).
// Splice: a track the slate cannot fill, which refusingConcealer stands for. The
// row states the answer actually applied, short, as pkg/api's
// SegmentConcealed.Policy says, with the shortfall the media left: internal/hls
// lists the position at nominal less it, and a pad or splice row would list it
// whole over media that stops at the shortfall.
func TestAPadOrSpliceTheGeneratorReturnsNothingForIsRecordedShort(t *testing.T) {
	for _, tc := range []struct {
		policy  Policy
		conceal func(*testing.T) Concealer
	}{
		{PolicyPad, func(t *testing.T) Concealer { return newSlateConcealer(t) }},
		{PolicySplice, func(*testing.T) Concealer { return refusingConcealer{} }},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			written := newRecordingWriter()
			media, err := New(Options{
				Writer:    written,
				Tracks:    []TrackSpec{videoSpec(), audioSpec()},
				Clock:     frozenClock{at: packagerEpoch},
				Concealed: written,
				GOPPolicy: tc.policy,
				Conceal:   tc.conceal(t),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			placed := placeOnTheGrid(t, readUnitFixture(t, healthyFixture))
			for _, unit := range placed {
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			audio, err := placed[0].Grid.Track(timing.AudioTimescale)
			if err != nil {
				t.Fatalf("Track: %v", err)
			}
			rows := written.concealedOn("a-main")
			if len(rows) == 0 {
				t.Fatal("no audio position was concealed; the capture no longer leaves an audio tail")
			}
			for _, row := range rows {
				body, complete := written.segment("a-main", row.Position)
				if !complete {
					t.Errorf("position %d has a row and was not completed", row.Position)
					continue
				}
				samples := allSamples(t, body)
				last := samples[len(samples)-1]
				end := audio.PresentationStart(row.Position) + audio.SegmentDuration
				tail := end - int64(last.DecodeTime) - int64(last.Dur)
				if row.Policy != api.ConcealShort {
					t.Errorf("position %d: policy %q over a tail the generator returned nothing for, want %q",
						row.Position, row.Policy, api.ConcealShort)
				}
				want := time.Duration(tail) * time.Second / time.Duration(timing.AudioTimescale)
				if row.Shortfall != want {
					t.Errorf("position %d: shortfall %v, want the uncovered tail's %v (%d ticks)",
						row.Position, row.Shortfall, want, tail)
				}
			}
		})
	}
}

// TestALostHeadTheGeneratorDeclinesIsMissingNotEmpty: under splice the position
// is opened for the generator to fill, and "publish it short" of a position that
// holds nothing is to publish nothing. The writer's BeginSegment created nothing
// in the store and completing nothing is ErrNotFound — which would have failed
// the push, and the channel with it — so the position is released unpublished
// and recorded missing, the answer short and pad give. The row already appended
// states the shortfall the arithmetic measured, the whole position; what covered
// it is the missing span.
func TestALostHeadTheGeneratorDeclinesIsMissingNotEmpty(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Missing:   written,
		Concealed: written,
		GOPPolicy: PolicySplice,
		Conceal:   refusingConcealer{},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	units, _ := loseTheHead(t)
	for _, unit := range placeOnTheGrid(t, units) {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	produced := written.completed("v720")
	if len(produced) == 0 {
		t.Fatal("no video position completed")
	}
	first := produced[0]
	seg := first + 1
	if got, want := produced, []int64{first, first + 2}; !slices.Equal(got, want) {
		t.Errorf("completed video positions %v, want %v", got, want)
	}
	if body, complete := written.segment("v720", seg); complete || len(body) > 0 {
		t.Errorf("segment %d was published with %d bytes; nothing covered it", seg, len(body))
	}
	spans := 0
	for _, span := range written.missing {
		if span.Track != "v720" {
			continue
		}
		spans++
		if span.From != seg || span.To != seg+1 {
			t.Errorf("missing span [%d, %d) recorded, want [%d, %d)", span.From, span.To, seg, seg+1)
		}
	}
	if spans == 0 {
		t.Fatalf("no missing span was recorded for position %d", seg)
	}
}

// TestALateOpenedPositionsShortfallCountsItsHead is the half of a shortfall the
// tail arithmetic could not see. Every audio unit is a sync sample, so an audio
// position whose first frames fell to datagram loss opens late and legitimately
// — and dev-70's flap lane then read a row saying 0.72 s was missing over a segment
// holding 0.47 s of media, because the row measured only end − segEnd. The
// shortfall is how much of the position the real media did not cover, and a
// head it never had is part of that.
func TestALateOpenedPositionsShortfallCountsItsHead(t *testing.T) {
	const cut = 45_000 // half a second of MPEG-TS ticks
	var (
		units    []api.MediaUnit
		base     int64
		posStart int64
		seen     bool
	)
	for _, unit := range readUnitFixture(t, healthyFixture) {
		if unit.TrackID == "v720" {
			if !seen {
				base, seen = unit.DTS, true
			}
			if (unit.DTS-base)/mpeg2TSFrameStep == lostHeadFrom {
				posStart = unit.PTS
			}
		}
		units = append(units, unit)
	}
	if posStart == 0 {
		t.Fatal("the capture has no frame at position 1's boundary")
	}
	var kept []api.MediaUnit
	for _, unit := range units {
		if unit.TrackID == "a-main" && unit.PTS >= posStart && unit.PTS < posStart+cut {
			continue
		}
		kept = append(kept, unit)
	}

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Concealed: written,
		GOPPolicy: PolicyShort,
		Conceal:   newSlateConcealer(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range placeOnTheGrid(t, kept) {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	produced := written.completed("a-main")
	if len(produced) < 2 {
		t.Fatalf("the run completed %d audio positions, want at least two", len(produced))
	}
	seg := produced[1]
	var rows []api.SegmentConcealed
	for _, row := range written.concealedOn("a-main") {
		if row.Position == seg {
			rows = append(rows, row)
		}
	}
	if len(rows) != 1 || rows[0].Policy != api.ConcealShort {
		t.Fatalf("audio position %d opened half a second late and its rows are %+v; want one short row", seg, rows)
	}
	frame := time.Second * 1024 / 48000
	if drift := (rows[0].Shortfall - 500*time.Millisecond).Abs(); drift > frame {
		t.Errorf("the row's shortfall is %s, want the half-second head within one frame (%s)", rows[0].Shortfall, frame)
	}
	body, _ := written.segment("a-main", seg)
	covered := time.Duration(coveredTicks(t, body)) * time.Second / 48000
	if drift := (covered + rows[0].Shortfall - 2*time.Second).Abs(); drift > frame {
		t.Errorf("segment %d holds %s and the row says %s is missing; together they are %s off the 2 s position",
			seg, covered, rows[0].Shortfall, drift)
	}
}

// TestARefusedCompletionLeavesNoConcealedRow: the row describes bytes the origin
// serves, or it describes nothing. dev-70's flap lane read short rows over two
// positions whose bytes were the fill's full two seconds of slate — a real
// flicker had completed short behind a position the fill had already published,
// the row was appended, and only then did the archive refuse the completion.
// Under short the truncated samples sit in the open chunk until the close, so
// refusing the append is exactly that shape.
func TestARefusedCompletionLeavesNoConcealedRow(t *testing.T) {
	written := newRecordingWriter()
	written.refuse = func(track api.TrackID, _ int64, op string) error {
		if track == "v720" && op == "append" {
			return api.ErrUnwritable
		}
		return nil
	}
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Concealed: written,
		GOPPolicy: PolicyShort,
		Conceal:   newSlateConcealer(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range placeOnTheGrid(t, readUnitFixture(t, damagedFixture)) {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := written.completed("v720"); len(got) != 0 {
		t.Fatalf("the archive refused every video append and yet %v completed", got)
	}
	if rows := written.concealedOn("v720"); len(rows) != 0 {
		t.Errorf("%d concealed rows describe video positions the archive refused: %+v", len(rows), rows)
	}
}

// TestALoneAnomalousTimestampStepDoesNotSilenceTheTrack is dev-84, and the
// invariant it asserts is the one whose absence let dev-84 run a whole soak
// unnoticed.
//
// Both fixtures are the ordinary audio cadence with a single anomalous step in
// it, and in neither does anything go missing: no frame was lost, so no position
// is short and none needs concealing. What used to happen is that the anomalous
// step became the remembered frame duration, and from then on every *nominal*
// step was at least twice it — so lostFrames called every position a hole,
// truncate ended each one after a single sample, and truncate's own emitHeld(0)
// wrote the contaminated duration back as the nominal one. Each position held
// one frame of a 96000-tick span, the playlist honestly advertised the 0.011 s
// it really had, and the track never recovered.
//
// Every channel-level signal stayed green throughout — positions were still
// produced, still concealed, still on the timeline, and track_missing was zero
// because something was always produced. What reached the operator was silence
// behind a healthy channel.
//
// The assertion is therefore about coverage rather than about the classifier: a
// position nothing was lost from holds its whole span. No existing test said
// that, which is why assertShortPositionsHoldTheirEXTINF — EXTINF equals the
// media actually present — was satisfied by 0.011 s of it.
//
// Fixture claim: audio-timestamp-jitter.
func TestALoneAnomalousTimestampStepDoesNotSilenceTheTrack(t *testing.T) {
	nominal := func() []int64 {
		var out []int64
		for frame := range fixtureAudioFrames {
			out = append(out, int64(frame)*audioStep)
		}
		return out
	}

	for _, test := range []struct {
		name       string
		timestamps func() []int64
	}{
		{
			// An extra unit half a frame after its neighbour: two units closer
			// together than one frame decodes, which is what a seam produces and
			// what ADR-0008 calls a small timestamp-step fluctuation. It arrives
			// past the first position so that a cadence has been measured before
			// it.
			name: "an overlapping frame mid-run",
			timestamps: func() []int64 {
				var out []int64
				for frame, pts := range nominal() {
					out = append(out, pts)
					if frame == 100 {
						out = append(out, pts+audioStep/2)
					}
				}
				return out
			},
		},
		{
			// The other door into the same silence, and the wider one: a step that
			// measures as zero on the track's *first* pair, where there is no
			// previous duration to carry. emitHeld used to invent 1 to keep the
			// sample, and a cadence of 1 tick made every real frame a hole.
			// Measured before dev-84's fix: one sample of one tick per position, for
			// good. Since dev-1474 the repeat is dropped at the first pair, so the
			// row proves that drop and no longer reaches emitHeld's zero step.
			name: "a repeated decode time on the first step",
			timestamps: func() []int64 {
				return append([]int64{0}, nominal()...)
			},
		},
		{
			// Video and audio stepped back by one AAC frame: the stepped frame
			// lands on its predecessor's decode time, and kept at its nominal
			// duration it held the position one frame past its span (dev-1474).
			name: "a repeated decode time mid-run",
			timestamps: func() []int64 {
				out := nominal()
				return slices.Insert(out, 101, out[100])
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			grid := fixtureGrid(t)
			audio, err := grid.Track(timing.AudioTimescale)
			if err != nil {
				t.Fatalf("the audio track's grid: %v", err)
			}

			written := newRecordingWriter()
			media := mustPackager(t, written, nil)
			for _, unit := range audioAnomalyUnits(grid, test.timestamps()) {
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}

			for i := range int64(wholeSegments) {
				seg := firstSegment + i
				body, complete := written.segment("a-main", seg)
				if !complete {
					t.Errorf("audio segment %d was never completed", seg)
					continue
				}

				var samples, covered uint64
				for _, fragment := range mustParseSegment(t, body).Segments[0].Fragments {
					for _, sample := range fragment.Moof.Traf.Trun.Samples {
						samples++
						covered += uint64(sample.Dur)
					}
				}

				// A 2 s position at 48 kHz is 93.75 AAC frames, so a whole position
				// covers its span to within one frame and not exactly: the 94/94/94/93
				// pattern is what brings four of them back to a whole number of
				// seconds. One frame is therefore the tolerance, and it is still three
				// orders of magnitude away from the 512 ticks dev-84 left behind. The
				// sample count is asserted beside the span because the span alone
				// would also be satisfied by one absurdly long sample.
				if span := uint64(audio.SegmentDuration); covered+aacFrameTicks <= span {
					t.Errorf("audio segment %d covers %d ticks of its %d-tick span with %d samples;\n"+
						"  a position nothing was lost from holds all of it but its last frame —\n"+
						"  one anomalous step is not a lost frame (dev-84)", seg, covered, span, samples)
				}
				if span := uint64(audio.SegmentDuration); covered >= span+aacFrameTicks {
					t.Errorf("audio segment %d covers %d ticks of its %d-tick span with %d samples;\n"+
						"  a frame repeating its predecessor's decode time is presented once (dev-1474)",
						seg, covered, span, samples)
				}
				if samples < 93 {
					t.Errorf("audio segment %d holds %d samples, want at least 93 — a 2 s position is 93.75 AAC frames",
						seg, samples)
				}
			}

			if rows := written.concealedOn("a-main"); len(rows) != 0 {
				t.Errorf("%d audio positions were concealed, want none: %+v\n"+
					"  no frame went missing here, so there is nothing to conceal", len(rows), rows)
			}
		})
	}
}

// TestAnAudioSeamThatStepsBackIsNotPresentedTwice is dev-264: the audio of a
// failover lands inside one position under two maps — the standby's per-track
// anchor, then the channel anchor its video breaks — and the second placed the
// track 1873 ticks (1.83 frames) behind where the first had reached. Each unit
// behind the held one used to be given a nominal duration, so the position held
// 96 frames over a 2 s span, the overlap presented twice.
//
// Built without audioAnomalyUnits' sort, which would interleave the two runs by
// decode time and hide the backward step this test exists for.
func TestAnAudioSeamThatStepsBackIsNotPresentedTwice(t *testing.T) {
	const seam, behind = 100, 3512 // the step measured live, on a 90 kHz clock
	grid := fixtureGrid(t)
	audio, err := grid.Track(timing.AudioTimescale)
	if err != nil {
		t.Fatalf("the audio track's grid: %v", err)
	}
	var nominal []int64
	for frame := range fixtureAudioFrames {
		nominal = append(nominal, int64(frame)*audioStep)
	}
	units, frame := audioAnomalyUnits(grid, nominal), 0
	for i := range units {
		if units[i].Unit.TrackID != "a-main" {
			continue
		}
		if frame > seam {
			units[i].Unit.PTS -= behind
			units[i].Unit.DTS -= behind
			units[i].Segment = audio.Segment(units[i].Anchor.GridTime(grid, units[i].Unit.PTS, timing.AudioTimescale))
		}
		frame++
	}

	written := newRecordingWriter()
	media := mustPackager(t, written, nil)
	for _, unit := range units {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	for i := range int64(wholeSegments) {
		seg := firstSegment + i
		body, complete := written.segment("a-main", seg)
		if !complete {
			t.Errorf("audio segment %d was never completed", seg)
			continue
		}
		var samples, covered int64
		for _, fragment := range mustParseSegment(t, body).Segments[0].Fragments {
			for _, sample := range fragment.Moof.Traf.Trun.Samples {
				samples++
				covered += int64(sample.Dur)
			}
		}
		// Within one frame either way, for the reason the dev-84 test above gives.
		if drift := covered - audio.SegmentDuration; drift >= aacFrameTicks || drift <= -aacFrameTicks {
			t.Errorf("audio segment %d covers %d ticks of its %d-tick span in %d samples; "+
				"a seam that steps back must not present the overlap twice (dev-264)",
				seg, covered, audio.SegmentDuration, samples)
		}
	}
}

// TestAFilledPositionEndsOnTheSlatesCadence is dev-693: the audio that opens the
// next position decodes a quarter of a frame later than the cadence would
// put it, as a feed returning after slate does, so the step from the position's
// last sample to it is 1280 ticks, not 1024. A position of real media keeps the
// measured 1280: its duration is exact, as it always was. A position the slate
// generator filled (MarkFilled) ends on the nominal 1024 instead, the duration
// a node regenerating that position alone gives it, so live and regenerated
// bytes agree.
func TestAFilledPositionEndsOnTheSlatesCadence(t *testing.T) {
	const ahead = audioStep / 4 // 256 ticks at 48 kHz
	grid := fixtureGrid(t)
	audio, err := grid.Track(timing.AudioTimescale)
	if err != nil {
		t.Fatalf("the audio track's grid: %v", err)
	}
	var nominal []int64
	for frame := range fixtureAudioFrames {
		nominal = append(nominal, int64(frame)*audioStep)
	}
	units := audioAnomalyUnits(grid, nominal)
	for i := range units {
		if units[i].Unit.TrackID != "a-main" || units[i].Segment <= firstSegment {
			continue
		}
		units[i].Unit.PTS += ahead
		units[i].Unit.DTS += ahead
		units[i].Segment = audio.Segment(units[i].Anchor.GridTime(grid, units[i].Unit.PTS, timing.AudioTimescale))
	}

	for _, filled := range []bool{false, true} {
		written := newRecordingWriter()
		media := mustPackager(t, written, nil)
		if filled {
			media.MarkFilled("a-main", firstSegment)
		}
		for _, unit := range units {
			if err := media.Push(unit); err != nil {
				t.Fatalf("Push: %v", err)
			}
		}
		body, complete := written.segment("a-main", firstSegment)
		if !complete {
			t.Fatalf("audio segment %d was never completed", firstSegment)
		}
		fragments := mustParseSegment(t, body).Segments[0].Fragments
		samples := fragments[len(fragments)-1].Moof.Traf.Trun.Samples
		got := samples[len(samples)-1].Dur
		want := uint32(aacFrameTicks + aacFrameTicks/4)
		if filled {
			want = aacFrameTicks
		}
		if got != want {
			t.Errorf("filled=%v: position %d's last sample lasts %d ticks, want %d", filled, firstSegment, got, want)
		}
	}
}

// TestAVideoIDRBehindTheHeldSampleEndsThePosition is dev-271, the video half of
// dev-264's seam: an encoder that restarts inside the position its predecessor's
// tail is still open in re-anchors into that position, so the new GOP's IDR
// decodes behind the held picture. Appending it wrote the new GOP behind the
// old frames — 74 frames under a 2 s EXTINF on SRT, the last 0.92 s of them
// presented again by the next position. The shape is the pilot's f10: 24
// frames of the old run, then the new run's IDR at the position's own start.
//
// The position ends on the old frames and the next one opens on the new run's
// next IDR. Dropping the IDR alone would not be the repair: every frame after
// it references it.
//
// The second shape is dev-323's: only the old run's IDR reached the position
// before the cut, so the new run's IDR decodes not behind the held picture but
// at its very decode time. Appended, the new GOP lay one frame late behind the
// old IDR — 51 samples under EXTINF:2.000, whose last frame the next position
// presented again — measured on SRT with libx264 -bf 3 in about two input
// losses of five.
func TestAVideoIDRBehindTheHeldSampleEndsThePosition(t *testing.T) {
	for _, shape := range []struct {
		name   string
		seam   int
		behind int64
	}{
		{"24 frames of the old run (dev-271)", 73, 24 * videoStep},
		{"the old run's IDR alone (dev-323)", 50, videoStep},
	} {
		t.Run(shape.name, func(t *testing.T) {
			aVideoIDRBehindTheHeldSampleEndsThePosition(t, shape.seam, shape.behind)
		})
	}
}

func aVideoIDRBehindTheHeldSampleEndsThePosition(t *testing.T, seam int, behind int64) {
	grid := fixtureGrid(t)
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the video track's grid: %v", err)
	}
	var nominal []int64
	for frame := range fixtureAudioFrames {
		nominal = append(nominal, int64(frame)*audioStep)
	}
	units, frame := audioAnomalyUnits(grid, nominal), 0
	for i := range units {
		if units[i].Unit.TrackID != "v720" {
			continue
		}
		if frame > seam {
			units[i].Unit.PTS -= behind
			units[i].Unit.DTS -= behind
			// The new run's GOPs start on its own frame 0, which is frame 74
			// here, and it keeps the fixture's fifty-frame cadence from there.
			units[i].Unit.RandomAccess = (frame-seam-1)%50 == 0
			units[i].Segment = video.Segment(units[i].Anchor.GridTime(grid, units[i].Unit.PTS, timing.VideoTimescale))
		}
		frame++
	}

	written, report := newRecordingWriter(), &recordingReporter{}
	media := mustPackager(t, written, report)
	for _, unit := range units {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	seamSeg, nextSeg := firstSegment+1, firstSegment+2

	// The new run's media for the seam position is what goes, and it is counted
	// on StageEdge (dev-658's e1): every unit of the new run the grid places in the
	// seam position, the IDR that showed the seam included.
	newRun, frame := 0, 0
	for _, unit := range units {
		if unit.Unit.TrackID != "v720" {
			continue
		}
		if frame > seam && unit.Segment == seamSeg {
			newRun++
		}
		frame++
	}
	if newRun == 0 {
		t.Fatal("no unit of the new run lands in the seam position, so the truncation is untested")
	}
	if got := report.dropped[StageEdge]; got != newRun {
		t.Errorf("the re-anchored run put %d units in the closed run's position and %d were counted "+
			"dropped on %q, want all of them", newRun, got, StageEdge)
	}
	// On the video track's own series (dev-768).
	if got := report.droppedTracks; len(got) != 1 || got["v720"] != newRun {
		t.Errorf("the seam's drops were counted per track as %v, want all %d on v720", got, newRun)
	}
	body, complete := written.segment("v720", seamSeg)
	if !complete {
		t.Fatalf("video segment %d was never completed", seamSeg)
	}
	samples := allSamples(t, body)
	first, last := samples[0], samples[len(samples)-1]
	end := last.DecodeTime + uint64(last.Dur)
	if held := end - first.DecodeTime; held > uint64(video.SegmentDuration+videoStep) {
		t.Errorf("video segment %d holds %d samples over %d ticks, more than its %d-tick position: "+
			"the re-anchored GOP was appended behind the closed run's frames (dev-271)",
			seamSeg, len(samples), held, video.SegmentDuration)
	}
	for i, sample := range samples[1:] {
		if sample.Flags == mp4.SyncSampleFlags {
			t.Errorf("video segment %d holds a second sync sample at sample %d: the IDR behind the "+
				"held picture was appended into the closed run's position (dev-271)", seamSeg, i+1)
		}
	}

	next, complete := written.segment("v720", nextSeg)
	if !complete {
		t.Fatalf("video segment %d was never completed", nextSeg)
	}
	opening := allSamples(t, next)
	if opening[0].Flags != mp4.SyncSampleFlags || len(opening) != 50 {
		t.Errorf("video segment %d opens on flags %#x with %d samples, want the new run's own IDR "+
			"and its whole GOP", nextSeg, opening[0].Flags, len(opening))
	}
	if end > opening[0].DecodeTime {
		t.Errorf("video segment %d decodes to %d, past segment %d's first sample at %d: the overlap "+
			"is presented twice (dev-271)", seamSeg, end, nextSeg, opening[0].DecodeTime)
	}
}

// TestAReorderedTruncatedTailDecodesToTheBoundary is dev-327: a truncated tail that
// stops mid-reorder. The GOP is libx264 -bf 3 with B-pyramid (I0 P4 B2 B1 B3 …,
// ending P45 P49 B47 B46 B48, a lead of two frames), and the input dies inside
// the second position after `kept` of its pictures.
//
// Cut after I, P4, B2, the tail decodes to 3 frames and presents to 5, because
// P4 presents at frame 4 and B1 and B3 are the pictures that were lost. The
// shortfall was measured from the presentation end and the pad appended on the
// decode timeline, so the position got 45 pad frames, decoded to d·(N+1) less two
// frames, and presented its second pad frame in P4's slot — measured live on SRT
// with ffmpeg -bf 3. Cut before the GOP's last one to three B-frames, P49
// presents to the boundary, nothing is concealed, and the position decodes that
// many frames short of it: the gap dev-271's live check, extended, found on the same
// cells (9,600, 19,200 and 28,800 ticks).
//
// The position must decode over exactly [d·N, d·(N+1)), so the next position's
// IDR decodes where it ends (TIME-3); no two of its pictures may present in one
// frame slot or past d·(N+1); and no pad frame may present before a picture that
// decodes ahead of it. The cut after I alone and the cut after a whole mini-GOP
// present as far as they decode, and are the controls.
//
// The concealment request must also name the tail's two ends: Last, the picture
// decoded last, and Latest, the one shown last. After I, P4, B2 they are B2 and
// P4, and pad continues P4's picture order count (dev-340).
func TestAReorderedTruncatedTailDecodesToTheBoundary(t *testing.T) {
	for _, shape := range []struct {
		name string
		kept int
	}{
		{"after I alone", 1},
		{"after I, P4", 2},
		{"after I, P4, B2 (dev-327)", 3},
		{"after a whole mini-GOP", 5},
		{"all but the last B-frame", 49},
		{"all but the last two B-frames", 48},
		{"all but the last three B-frames", 47},
	} {
		t.Run(shape.name, func(t *testing.T) { aReorderedTruncatedTail(t, shape.kept) })
	}
}

func aReorderedTruncatedTail(t *testing.T, kept int) {
	grid := fixtureGrid(t)
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the video track's grid: %v", err)
	}
	const frames, lead = 50, 2
	order := []int{0}
	for g := 0; g+4 < frames-5; g += 4 {
		order = append(order, g+4, g+2, g+1, g+3)
	}
	order = append(order, frames-5, frames-1, frames-3, frames-4, frames-2)

	written, asked := newRecordingWriter(), &recordingConcealer{}
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		GOPPolicy: PolicyPad,
		Conceal:   asked,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: packagerEpoch}
	for position := range int64(4) {
		for k, shown := range order {
			if position == 1 && k >= kept {
				break
			}
			base := position * frames * mpeg2TSFrameStep
			pts := base + int64(shown)*mpeg2TSFrameStep
			if err := media.Push(timing.GridUnit{
				Unit: api.MediaUnit{
					TrackID:      "v720",
					Payload:      payload(0x21, 64+k),
					PTS:          pts,
					DTS:          base + int64(k-lead)*mpeg2TSFrameStep,
					RandomAccess: k == 0,
				},
				Grid:    grid,
				Anchor:  anchor,
				Segment: video.Segment(anchor.GridTime(grid, pts, timing.VideoTimescale)),
			}); err != nil {
				t.Fatalf("Push position %d unit %d: %v", position, k, err)
			}
		}
	}

	cut := firstSegment + 1
	shownLast := 0
	for k := range kept {
		if order[k] > order[shownLast] {
			shownLast = k
		}
	}
	for _, request := range asked.requests {
		if request.Segment != cut {
			continue
		}
		if !slices.Equal(request.Last, payload(0x21, 64+kept-1)) {
			t.Errorf("segment %d, cut after %d pictures, asked pad to continue a Last of %d bytes, "+
				"want picture %d, the one decoded last", cut, kept, len(request.Last), kept-1)
		}
		if !slices.Equal(request.Latest, payload(0x21, 64+shownLast)) {
			t.Errorf("segment %d, cut after %d pictures, asked pad to continue a Latest of %d bytes, "+
				"want picture %d, the one shown last (dev-340)", cut, kept, len(request.Latest), shownLast)
		}
	}

	body, complete := written.segment("v720", cut)
	if !complete {
		t.Fatalf("video segment %d was never completed", cut)
	}
	start, end := video.PresentationStart(cut), video.PresentationStart(cut+1)
	samples := allSamples(t, body)
	first, last := samples[0], samples[len(samples)-1]
	if decodeEnd := int64(last.DecodeTime) + int64(last.Dur); int64(first.DecodeTime) != start || decodeEnd != end {
		t.Errorf("video segment %d, cut after %d pictures, holds %d samples decoding over [%d, %d), "+
			"want exactly [d·N, d·(N+1)) = [%d, %d): %d ticks short of the next IDR",
			cut, kept, len(samples), first.DecodeTime, decodeEnd, start, end, end-decodeEnd)
	}
	shownAt, latest := map[int64]int{}, int64(math.MinInt64)
	for i, sample := range samples {
		presents := int64(sample.DecodeTime) + int64(sample.CompositionTimeOffset)
		if i >= kept && presents <= latest {
			// A concealing frame shown between the tail's pictures would be
			// shown before a picture that decodes ahead of it: a splice's IDR
			// ahead of the closed GOP's P-frame.
			t.Errorf("video segment %d concealing sample %d presents at %d, not after the tail's "+
				"latest picture at %d", cut, i, presents, latest)
		}
		latest = max(latest, presents)
		if presents < start || presents >= end {
			t.Errorf("video segment %d sample %d presents at %d, outside [%d, %d)", cut, i, presents, start, end)
			continue
		}
		slot := (presents - start) / videoFrameTicks
		if other, taken := shownAt[slot]; taken {
			t.Errorf("video segment %d samples %d and %d both present in frame slot %d", cut, other, i, slot)
		}
		shownAt[slot] = i
	}

	next, complete := written.segment("v720", cut+1)
	if !complete {
		t.Fatalf("video segment %d was never completed", cut+1)
	}
	if opening := allSamples(t, next)[0]; int64(opening.DecodeTime) != end || opening.Flags != mp4.SyncSampleFlags {
		t.Errorf("video segment %d opens on flags %#x decoding at %d, want its IDR at d·(N+1) = %d",
			cut+1, opening.Flags, opening.DecodeTime, end)
	}
}

// repeatingConcealer answers pad with the last sample's bytes repeated at the
// requested cadence, which is all the packager's half of the seam reads: how
// many units, and the steps between them. Their bytes are internal/slate's.
type repeatingConcealer struct{}

func (repeatingConcealer) Conceal(request Concealment) ([]api.MediaUnit, error) {
	var units []api.MediaUnit
	for at := request.From; at < request.To; at += request.Step {
		units = append(units, api.MediaUnit{TrackID: request.Track, Payload: request.Last, PTS: at, DTS: at})
	}
	return units, nil
}

// recordingConcealer is repeatingConcealer keeping every request it answered.
type recordingConcealer struct{ requests []Concealment }

func (c *recordingConcealer) Conceal(request Concealment) ([]api.MediaUnit, error) {
	c.requests = append(c.requests, request)
	return repeatingConcealer{}.Conceal(request)
}

// aacFrameTicks is one AAC-LC frame in the audio track's own timescale: 1024
// samples, and that timescale is the sample rate, so it is 1024 ticks exactly.
const aacFrameTicks = 1024

// audioAnomalyUnits places the given audio decode times on the grid beside the
// fixture's video, which is carried along unchanged because the packager is
// built with both tracks and the interleaving is what a transport delivers. The
// anomaly under test is audio-only.
func audioAnomalyUnits(grid timing.Grid, timestamps []int64) []timing.GridUnit {
	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: packagerEpoch}
	video, _ := grid.Track(timing.VideoTimescale)
	audio, _ := grid.Track(timing.AudioTimescale)

	arrivalOf := func(pts int64) time.Time {
		return packagerEpoch.Add(time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale))
	}

	var units []timing.GridUnit
	for frame := range fixtureVideoFrames {
		pts := int64(frame) * videoStep
		units = append(units, timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      "v720",
				Payload:      payload(0x21, 64+frame),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    arrivalOf(pts),
				RandomAccess: frame%50 == 0,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: video.Segment(anchor.GridTime(grid, pts, timing.VideoTimescale)),
		})
	}
	for i, pts := range timestamps {
		units = append(units, timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      "a-main",
				Payload:      payload(0x01, 96+i%8),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    arrivalOf(pts),
				RandomAccess: true,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: audio.Segment(anchor.GridTime(grid, pts, timing.AudioTimescale)),
		})
	}

	for i := 1; i < len(units); i++ {
		for j := i; j > 0 && units[j].Unit.DTS < units[j-1].Unit.DTS; j-- {
			units[j], units[j-1] = units[j-1], units[j]
		}
	}
	return units
}

// TestAnInputThatDiesMidPositionDoesNotStretchItsLastFrameToTheBoundary is the
// half of GEN-8's truncation rule that only a hole *crossing* a grid position
// can see (dev-86).
//
// A sample's duration is the step to the next sample, so an input that dies
// inside a position has its last picture's duration decided by whatever arrives
// next — and what arrives next is the first unit of a later position: the
// filler's slate, or the resumed encoder's IDR. Measured, that step stretches
// one real picture from where the input stopped to the grid boundary, which is
// ADR-0008's concealed tail written the long way round. The position then
// covers its whole nominal span, conceal finds no tail to be short of, no
// segment.concealed row is written, and HLS lists a full EXTINF over a position
// holding three frames of the fifty it claims.
//
// Measured live as Apple's `Framerate change without discontinuity tag` — a MUST
// — on the two segments either side of every re-anchor in `make macos-soak`: the
// dying position read as 1.5 fps against 25 on both its neighbours.
//
// The hole here is video-only and ends on the next position's own IDR, which is
// what tells this apart from dev-70's lost head: nothing about the position after
// it is damaged, and it must be published whole.
func TestAnInputThatDiesMidPositionDoesNotStretchItsLastFrameToTheBoundary(t *testing.T) {
	// Frames of position 1 the input delivered before it stopped. Three, for
	// the reason the soak measured three: a count far below the position's
	// fifty is what makes a stretched last frame visible as a frame rate.
	const surviving = 3

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Concealed: written,
		GOPPolicy: PolicyShort,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range fixtureUnits() {
		if unit.Unit.TrackID == "v720" {
			if frame := unit.Unit.DTS / videoStep; frame >= 50+surviving && frame < 100 {
				continue
			}
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	damaged := firstSegment + 1
	body, complete := written.segment("v720", damaged)
	if !complete {
		t.Fatalf("segment %d was never completed; short publishes what decodes"+
			" rather than nothing", damaged)
	}
	if got, want := int64(len(allSamples(t, body))), int64(surviving); got != want {
		t.Errorf("segment %d holds %d samples, want the %d frames that arrived", damaged, got, want)
	}
	if got, want := coveredTicks(t, body), surviving*videoFrame; got != want {
		t.Errorf("segment %d covers %d ticks with %d frames, want %d — the last picture\n"+
			"  before the input died is stretched to the grid boundary, which is the\n"+
			"  concealed tail ADR-0008 forbids and the frame rate Apple reads (dev-86)",
			damaged, got, surviving, want)
	}

	rows := written.concealedOn("v720")
	if len(rows) != 1 || rows[0].Position != damaged {
		t.Fatalf("video was recorded concealed on %+v, want one row for position %d —\n"+
			"  a position whose media stopped inside it is short, and the row is what\n"+
			"  HLS states the shortened EXTINF from (dev-70)", rows, damaged)
	}
	if got, want := rows[0].Shortfall, videoShortfall(videoSegment-surviving*videoFrame); got != want {
		t.Errorf("position %d was recorded %s short, want %s", damaged, got, want)
	}

	// The position after the hole is the encoder's own next IDR and nothing
	// about it is damaged: a truncation that renumbered or shortened it would
	// spend one position's damage on two.
	after := damaged + 1
	body, complete = written.segment("v720", after)
	if !complete {
		t.Fatalf("segment %d was never completed", after)
	}
	if got := coveredTicks(t, body); got != videoSegment {
		t.Errorf("segment %d covers %d ticks, want its whole %d — the position after"+
			" the hole is undamaged", after, got, videoSegment)
	}
}

// The cut that stands in for an input dying: position 1 keeps its head and
// twenty frames, and everything from there to position 2's own IDR is gone.
// Twenty rather than three because the real capture's frames have to be enough
// for pad to have a picture worth continuing and for the position to look, in
// bytes, like the ones the soak measured.
const (
	diedAfter = 20
	diedFrom  = 50 + diedAfter
	diedTo    = 100
)

// dieMidPosition is the healthy capture with position 1's tail cut out, so the
// hole runs from inside that position to the first unit of the one after it.
//
// It guards what it cuts, the way loseTheHead does and for the opposite reason:
// the unit the stream resumes on has to *be* a sync sample, or this is dev-70's
// lost head and not an input that stopped. That is the whole difference between
// the two fixtures, and it is the difference the packager was blind to.
func dieMidPosition(t *testing.T) []api.MediaUnit {
	t.Helper()

	var (
		units  []api.MediaUnit
		base   int64
		seen   bool
		resync bool
	)
	for _, unit := range readUnitFixture(t, healthyFixture) {
		if unit.TrackID == "v720" {
			if !seen {
				base, seen = unit.DTS, true
			}
			frame := (unit.DTS - base) / mpeg2TSFrameStep
			if frame >= diedFrom && frame < diedTo {
				continue
			}
			if frame == diedTo {
				resync = unit.RandomAccess
			}
		}
		units = append(units, unit)
	}
	if !resync {
		t.Fatalf("frame %d of the healthy capture is not a sync sample; this cut is a lost head, not an input that died", diedTo)
	}
	return units
}

// TestACoveringPolicyCoversAPositionItsInputDiedInside is dev-89, and
// the reason `pad` is the default rather than `short`.
//
// The wall-clock grid puts position N at [d·N, d·(N+1)) and the next position's
// tfdt at d·(N+1) whatever this one holds, so a position covered to a fraction
// of itself leaves a hole neither manifest view can state: EXTINF honest about
// the media contradicts the timeline the segments are laid on, and EXTINF
// nominal lies about the media. Apple names both a MUST. So the covering
// policies have to actually cover *this* shape — an input that stopped inside a
// position and resumed in a later one — and not only the in-position hole
// gop_test's damaged capture carries.
//
// short is asserted beside them, because the short reading is still legal and
// still exactly what it says: the media stops where the input did.
//
// Fixture claim: input-dies-mid-position-resumes-on-sync.
func TestACoveringPolicyCoversAPositionItsInputDiedInside(t *testing.T) {
	for _, test := range []struct {
		policy  Policy
		covered int64
		samples int
	}{
		{PolicyPad, videoSegment, 50},
		{PolicySplice, videoSegment, 50},
		{PolicyShort, diedAfter * videoFrame, diedAfter},
	} {
		t.Run(string(test.policy), func(t *testing.T) {
			written := newRecordingWriter()
			media, err := New(Options{
				Writer:    written,
				Tracks:    []TrackSpec{videoSpec(), audioSpec()},
				Clock:     frozenClock{at: packagerEpoch},
				Missing:   written,
				Concealed: written,
				GOPPolicy: test.policy,
				Conceal:   newSlateConcealer(t),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			for _, unit := range placeOnTheGrid(t, dieMidPosition(t)) {
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			produced := written.completed("v720")
			if len(produced) < 2 {
				t.Fatalf("the cut run completed %d video positions, want at least the two either side of the hole", len(produced))
			}
			died := produced[0] + 1

			body, complete := written.segment("v720", died)
			if !complete {
				t.Fatalf("segment %d was never completed", died)
			}
			if got := coveredTicks(t, body); got != test.covered {
				t.Errorf("segment %d covers %d ticks of its %d, want %d —\n"+
					"  a position its input died inside is the covering policies' to cover (dev-89),\n"+
					"  and an uncovered one leaves a hole no HLS tag states",
					died, got, videoSegment, test.covered)
			}
			if got := len(allSamples(t, body)); got != test.samples {
				t.Errorf("segment %d holds %d samples, want %d", died, got, test.samples)
			}

			rows := written.concealedOn("v720")
			if len(rows) != 1 || rows[0].Position != died {
				t.Fatalf("video was recorded concealed on %+v, want one row for position %d", rows, died)
			}
			if got, want := rows[0].Policy, api.ConcealPolicy(test.policy); got != want {
				t.Errorf("position %d was recorded %q, want the policy actually applied, %q", died, got, want)
			}

			// The position the stream resumed in opened on the encoder's own
			// IDR and is undamaged under every policy: this is not dev-70's lost
			// head, and nothing may spend one position's damage on two.
			after := died + 1
			body, complete = written.segment("v720", after)
			if !complete {
				t.Fatalf("segment %d was never completed", after)
			}
			if got := coveredTicks(t, body); got != videoSegment {
				t.Errorf("segment %d covers %d ticks, want its whole %d", after, got, videoSegment)
			}
		})
	}
}

// videoShortfall restates a span of the video track's own timescale as the
// duration a segment.concealed row carries.
func videoShortfall(ticks int64) time.Duration {
	return time.Duration(ticks) * time.Second / time.Duration(timing.VideoTimescale)
}

// --- the positive space (dev-84, dev-86, dev-89) --------------------------------------
//
// Everything above this line asks what the packager does with media that is
// damaged, and every one of those assertions is satisfied by a position whose
// damage is *stated honestly*. dev-84's track published one 11 ms audio frame per
// position for an hour and satisfied the EXTINF-honesty assertion; dev-86 stretched
// one picture to the grid boundary, so conceal found no tail, wrote no row, and
// satisfied the no-row assertion. What none of them says is that a position
// nothing happened to is whole. That is what the table below says, over the
// three undamaged captures and all three policies, so that a change which
// silences a healthy channel is red here rather than in a soak.

// monoFixture is internal/channel's third derivation; see bframeFixture for why
// it is read from where it lives rather than copied.
const monoFixture = "../channel/testdata/units-mono.fixture"

// wholeTolerance is one frame, and it is one frame rather than zero for a reason
// that is a fact about AAC and not a slack: a 2 s position at 48 kHz is 93.75
// frames of 1024 samples, so an audio position covers 93 or 94 of them and the
// 94/94/94/93 pattern is what brings four of them back to a whole second. Video
// at 25 fps on TIME-2's 240000 divides exactly, so the same tolerance is dead
// slack there — and it is still three orders of magnitude away from the single
// frame dev-84 left behind.
type cadence struct {
	track api.TrackID
	frame int64
}

// TestEveryHealthyPositionIsWholeUnderEveryPolicy is the wholeness table: every
// completed position of an undamaged capture covers its span, holds its
// cadence's samples, and is described by no row at all.
//
// The three captures are the three shapes a healthy stream comes in — decode
// order equals presentation order, reordered, and mono — because the reading
// that goes wrong is arithmetic over sample durations and each of them counts
// differently. The three policies are all of them, because a covering policy
// that reached for a healthy position would cover something already there.
//
// The trailing position is excluded the way TestAHealthyPositionIsNotRecorded
// Concealed excludes it: a capture ends mid-position, so the last one the run
// completes is partial by construction and being short is the truncation rule
// working rather than a defect.
func TestEveryHealthyPositionIsWholeUnderEveryPolicy(t *testing.T) {
	cadences := []cadence{
		{track: "v720", frame: videoFrame},
		{track: "a-main", frame: aacFrameTicks},
	}

	for _, fixture := range []string{healthyFixture, bframeFixture, monoFixture} {
		for _, policy := range []Policy{PolicyShort, PolicyPad, PolicySplice} {
			t.Run(fmt.Sprintf("%s/%s", pathTail(fixture), policy), func(t *testing.T) {
				units := readUnitFixture(t, fixture)
				written := newRecordingWriter()
				reported := &recordingReporter{}
				media, err := New(Options{
					Writer:    written,
					Tracks:    fixtureSpecs(t, units),
					Clock:     frozenClock{at: packagerEpoch},
					Missing:   written,
					Concealed: written,
					Report:    reported,
					GOPPolicy: policy,
					Conceal:   newSlateConcealerFor(t, fixture),
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				for _, unit := range placeOnTheGrid(t, units) {
					if err := media.Push(unit); err != nil {
						t.Fatalf("Push: %v", err)
					}
				}
				if err := media.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				grid := fixtureGrid(t)
				for _, c := range cadences {
					track, err := grid.Track(specFor(t, units, c.track).Timescale)
					if err != nil {
						t.Fatalf("the grid for %s: %v", c.track, err)
					}
					span := track.SegmentDuration

					produced := written.completed(c.track)
					if len(produced) < 3 {
						t.Fatalf("%s completed %d positions, want at least the capture's three",
							c.track, len(produced))
					}
					// The trailing position is the capture's own truncation
					// boundary, on this track's numbering rather than another's:
					// video and audio do not stop in the same position.
					trailing := produced[len(produced)-1]
					for _, seg := range produced[:len(produced)-1] {
						body, complete := written.segment(c.track, seg)
						if !complete {
							t.Fatalf("%s position %d is listed complete and is not", c.track, seg)
						}
						if covered := coveredTicks(t, body); ticksApart(covered, span) > c.frame {
							t.Errorf("%s position %d covers %d of its %d ticks;\n"+
								"  a position nothing was lost from holds all of it but its last frame (dev-84, dev-86)",
								c.track, seg, covered, span)
						}
						held := int64(len(allSamples(t, body)))
						if ticksApart(held*c.frame, span) >= c.frame {
							t.Errorf("%s position %d holds %d samples of %d ticks each, which is not"+
								" the %d-tick position's cadence;\n"+
								"  the span alone would also be satisfied by one absurdly long sample",
								c.track, seg, held, c.frame, span)
						}
					}

					for _, row := range written.concealedOn(c.track) {
						if row.Position != trailing {
							t.Errorf("%s position %d was recorded %s short; nothing was lost from"+
								" this capture, and only the position it ends inside falls short",
								c.track, row.Position, row.Shortfall)
						}
					}
				}

				for _, span := range written.missing {
					t.Errorf("%s was recorded missing over [%d, %d); an undamaged capture leaves no hole",
						span.Track, span.From, span.To)
				}
				if len(reported.refused) != 0 {
					t.Errorf("the archive refused %v; an undamaged capture contradicts no key",
						reported.refused)
				}
			})
		}
	}
}

// ticksApart is the distance between two tick counts, which is what a tolerance
// is stated against.
func ticksApart(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

// pathTail names a fixture in a subtest without its directory.
func pathTail(path string) string {
	return path[strings.LastIndexByte(path, '/')+1:]
}

// fixtureSpecs declares the tracks a capture actually carries, with the capture's
// own parameter sets rather than the package's typed-in pair.
//
// The sets have to come from the fixture because one of the three captures is
// mono: an init built from the stereo AudioSpecificConfig above would describe a
// channel count the samples do not have, which is the propagation
// TestTheMonoCaptureKeepsOneChannelThroughThePipeline exists to hold.
func fixtureSpecs(t *testing.T, units []api.MediaUnit) []TrackSpec {
	t.Helper()
	return []TrackSpec{specFor(t, units, "v720"), specFor(t, units, "a-main")}
}

func specFor(t *testing.T, units []api.MediaUnit, track api.TrackID) TrackSpec {
	t.Helper()

	spec := TrackSpec{ID: track, Kind: paramsets.KindVideo, Timescale: timing.VideoTimescale}
	if track == "a-main" {
		spec.Kind, spec.Timescale = paramsets.KindAudio, timing.AudioTimescale
	}
	for _, unit := range units {
		if unit.TrackID == track && unit.ParamSets != nil {
			spec.ParamSets = *unit.ParamSets
			return spec
		}
	}
	t.Fatalf("no unit of %s carries parameter sets", track)
	return spec
}

// TestADriftingClockGivesEveryPositionItsWholeContent is dev-560 seen from the
// packager: a source clock 50 ppm fast or slow, placed by a paced stage,
// packages into positions that each hold every frame they were owed and cover
// exactly d.
//
// It is the shape of the measurement dev-560 was filed on, kept as the guard. The
// stage used to withhold one unit per frame of accumulated drift, and a
// withheld unit is a two-frame decode step: lostFrames reads that as a hole
// and the GEN-8 policy truncated the rest of the position at it — measured as
// 25 samples covering 297 600 ticks where 50 covering 480 000 were owed, with a
// SegmentConcealed row on the timeline. The pad on a slow clock was the other
// half: 51 samples covering 489 600, a position running past its successor's
// tfdt. Neither moved a position or a reading, so neither bought anything.
//
// An hour at 25 fps, because that is what owes the stage something: at 50 ppm
// one frame of drift accrues every 20 000 frames.
func TestADriftingClockGivesEveryPositionItsWholeContent(t *testing.T) {
	for _, ppm := range []float64{+50, -50} {
		t.Run(fmt.Sprintf("%+.0fppm", ppm), func(t *testing.T) { packageADriftingClock(t, ppm) })
	}
}

// packageADriftingClock is TestADriftingClockGivesEveryPositionItsWholeContent
// at one clock rate.
func packageADriftingClock(t *testing.T, ppm float64) {
	const (
		frames          = 25 * 3600
		framesPerPeriod = 50
	)

	wallPerFrame := float64(videoStep) * float64(time.Second) / float64(timing.MPEG2TSTimescale) / (1 + ppm/1e6)
	in := make(chan api.MediaUnit)
	out, err := timing.Stage(t.Context(), in, timing.StageOptions{
		Classification:    api.ClassificationPolicy{JudgeFrames: 1},
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		ChunkDuration:     500 * time.Millisecond,
		AvailabilityStart: timing.Epoch(),
		PaceToArrival:     true,
		Tracks:            map[api.TrackID]timing.Track{"v720": {Timescale: timing.VideoTimescale, Video: true}},
	})
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	go func() {
		defer close(in)
		for frame := range frames {
			dts := int64(frame) * videoStep
			in <- api.MediaUnit{
				TrackID: "v720", PTS: dts, DTS: dts, Payload: []byte{0x00},
				ArrivalTS:    packagerEpoch.Add(time.Duration(float64(frame) * wallPerFrame)),
				RandomAccess: frame%framesPerPeriod == 0,
			}
		}
	}()

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		GOPPolicy: PolicyShort,
		// A concealer, because the pad a slow clock used to be paid with came
		// from one: without it the pad was a silent no-op and this arm would
		// pass for the wrong reason.
		Conceal:   repeatingConcealer{},
		Concealed: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for unit := range out {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	// Before Close, so every position counted is one the next position's first
	// unit closed: the open one at the end of the run is not a position the feed
	// finished.
	completed := written.completed("v720")
	if len(completed) < frames/framesPerPeriod-30 {
		t.Fatalf("the run completed %d positions of the %d it carried", len(completed), frames/framesPerPeriod)
	}
	short := 0
	for _, position := range completed {
		body, _ := written.segment("v720", position)
		samples, covered := len(allSamples(t, body)), coveredTicks(t, body)
		if samples != framesPerPeriod || covered != 2*timing.VideoTimescale {
			if short < 3 {
				t.Errorf("position %d holds %d samples covering %d ticks, want %d covering exactly d = %d:"+
					" a drifting clock costs no position any content", position, samples, covered,
					framesPerPeriod, 2*timing.VideoTimescale)
			}
			short++
		}
	}
	if short > 0 {
		t.Errorf("%d of %d positions were not whole on a %+.0f ppm clock", short, len(completed), ppm)
	}
	if rows := written.concealedOn("v720"); len(rows) != 0 {
		t.Errorf("a %+.0f ppm clock concealed %d positions, the first %+v; a clock that is merely"+
			" fast or slow leaves no SegmentConcealed row", ppm, len(rows), rows[0])
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestEveryPolicyReachesTheTimelineUnderItsOwnName is the assertion GEN-8's own
// path does not make (dev-258).
//
// A policy crosses three independently-declared constant blocks on its way from
// the operator's document to a stored event — the schema's `gopPolicy` enum,
// this package's Policy, and pkg/api's ConcealPolicy — and each join is a
// conversion rather than a mapping: internal/channel writes
// packager.Policy(...) and stageConcealed above writes api.ConcealPolicy(...).
// A conversion agrees with its destination only for as long as the two
// spellings do, and this destination is persisted: the SegmentConcealed row
// carries the policy into the timeline, where a dashboard that never linked
// against this package reads it back.
//
// So renaming one literal on either side leaves both packages compiling and
// says nothing. What noticed before this test was the end-to-end comparisons
// further up this file, which report a rename as a wrong payload three layers
// from where it happened.
//
// The types stay separate — doc.go's firewall is why Policy exists at all
// rather than this package consuming api.ConcealPolicy — so the agreement is
// what gets asserted, not the duplication removed.
//
// What it does not catch, stated rather than implied: a fourth policy added
// here and not to pkg/api. Neither constant block can be enumerated at run
// time, so the table below *is* the enumeration, and a policy added to
// validPolicy's switch without a row here is invisible to it. Add the row with
// the constant.
func TestEveryPolicyReachesTheTimelineUnderItsOwnName(t *testing.T) {
	for _, pair := range []struct {
		policy   Policy
		recorded api.ConcealPolicy
	}{
		{PolicyShort, api.ConcealShort},
		{PolicyPad, api.ConcealPad},
		{PolicySplice, api.ConcealSplice},
	} {
		if !validPolicy(pair.policy) {
			t.Errorf("this package refuses %q, so the table below is not its own vocabulary", pair.policy)
		}
		if got := api.ConcealPolicy(pair.policy); got != pair.recorded {
			t.Errorf("a position concealed by %q is recorded in the timeline as %q, want %q: the "+
				"two constant blocks have drifted and it is the stored row that is wrong",
				pair.policy, got, pair.recorded)
		}
	}
}
