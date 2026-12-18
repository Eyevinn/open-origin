package packager

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The reordering half of this package's coverage, and it is a separate file
// because it is a separate fixture with a separate reason to exist.
//
// Every other fixture in this tree carries PTS == DTS. internal/channel's capture
// is `-bf 0` on purpose — the fixture every trunk test runs first should test one
// thing at a time — and the cost of that choice was invisible until it was paid
// four times: timing.classify read a reordered PTS step as a frame duration,
// timing.observeRate did the same thing a phase later, and the packager cut chunks
// on a frame count that is only a presentation boundary when nothing is reordered.
// None of the three could be seen by a golden here, because none of the goldens
// here had a composition offset in them.
//
// internal/channel/testdata/capture-bframes.ts is the answer: the same six seconds
// with `-bf 3 -b_strategy 1`, so the reorder depth varies inside the clip rather
// than being one constant a fixture could accidentally satisfy. What it feeds is
// one more golden — which is also one more input to `make oracle-check`, because
// that lane finds its inputs by walking testdata rather than by being told.
//
// internal/ingest's reorder_test.go (same basename) is a false friend: it drives
// the UDP jitter-window that reorders datagrams arriving out of sequence, a
// network-layer concern with no encoder GOP and no composition offset. This file
// is entirely about the encoder side — B-frames reordering presentation relative
// to decode within one already-in-order stream.

// bframeFixture is internal/channel's second derivation, read from where it lives
// rather than copied here. internal/demux/capture_test.go reads the same directory
// for the same reason: a second copy of a megabyte fixture is a second thing to
// keep in step, and the whole value of a derived fixture is that there is exactly
// one of it.
const bframeFixture = "../channel/testdata/units-bframes.fixture"

// TestTheReorderedFixtureActuallyReorders is the guard on every test below it. A
// fixture that quietly stopped carrying B-frames — a regenerated capture, an
// encoder default that moved — would make all of them pass by having nothing to
// find, which is exactly how the blind spot they exist to close was created in the
// first place.
//
// Fixture claim: adaptive-composition-offsets.
func TestTheReorderedFixtureActuallyReorders(t *testing.T) {
	var reordered, depth int64
	for _, unit := range readBFrameFixture(t) {
		if unit.TrackID != "v720" {
			continue
		}
		if offset := unit.PTS - unit.DTS; offset > 0 {
			reordered++
			if offset > depth {
				depth = offset
			}
		}
	}
	if reordered == 0 {
		t.Fatalf("no video unit in %s has PTS > DTS; this fixture is the un-reordered one", bframeFixture)
	}
	// Adaptive B-frames, not a constant delay: a fixture whose every offset was
	// the same number would not exercise a chunk boundary landing in the middle of
	// a group, which is the defect this file was written for.
	if depth <= 2*mpeg2TSFrameStep {
		t.Errorf("the deepest composition offset in the fixture is %d ticks (%.1f frames);"+
			" a fixture that never reorders more than two frames deep is not adaptive",
			depth, float64(depth)/mpeg2TSFrameStep)
	}
}

// mpeg2TSFrameStep is one 25 fps frame in the 90 kHz clock the fixture states its
// timestamps in.
const mpeg2TSFrameStep = 3600

// TestAReorderedMediaSegmentIsAGolden pins the bytes, and — because
// internal/packager/oracle.go finds its inputs by walking this directory — puts a
// segment with composition offsets in it in front of GPAC's MP4Box as well. Until
// this golden existed, every file `make oracle-check` read had every composition
// offset at zero, so the lane that exists to catch "a tfdt, a composition offset or
// an edit list" getting it wrong had never been shown one.
func TestAReorderedMediaSegmentIsAGolden(t *testing.T) {
	written, first := packageBFrameFixture(t)

	video, complete := written.segment("v720", first)
	if !complete {
		t.Fatalf("reordered video segment %d was never completed", first)
	}
	testgolden.Assert(t, "video-segment-reordered", video)
}

// TestAReorderedSegmentsFragmentsDoNotOverlapInPresentation is the invariant the
// chunk boundary exists to hold, stated as the arithmetic that caught it failing.
//
// A segment's fragments partition its samples in decode order. They must also
// partition its *presentation* interval: fragment k finishes being shown before
// fragment k+1 starts being shown, so the fragments' presentation spans sum to the
// segment's duration. With PTS == DTS that is true of any cut whatsoever, which is
// why nothing in this tree noticed it was not being maintained. With reordering it
// is true only of a cut that does not fall inside a reorder group.
//
// The sum is the assertion rather than the pairwise comparison because the sum is
// what Apple's mediastreamvalidator computes, and dividing the sample count by it
// is how it derives a frame rate: 50 samples over a sum of 54 frame durations reads
// as 23.148 fps, and 23.148 following 25.000 is a "framerate change without
// discontinuity tag", errorStatusCode -50041, MUST fix. Nothing else in the segment
// is wrong when that fires — the durations are exact, the tfdt steps by exactly d,
// the frame count is right — so the sum is the only number that says so.
func TestAReorderedSegmentsFragmentsDoNotOverlapInPresentation(t *testing.T) {
	written, first := packageBFrameFixture(t)
	grid := fixtureGrid(t)
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the video track's grid: %v", err)
	}

	checked := 0
	for seg := first; ; seg++ {
		bytesWritten, complete := written.segment("v720", seg)
		if !complete {
			break
		}
		parsed := mustParseSegment(t, bytesWritten)
		fragments := parsed.Segments[0].Fragments
		if len(fragments) < 2 {
			t.Fatalf("segment %d is %d fragment(s); this assertion is about the boundaries between them",
				seg, len(fragments))
		}

		var (
			spans      int64
			samples    int
			previousHi int64
			havePrev   bool
		)
		for i, fragment := range fragments {
			lo, hi, count := presentationSpan(fragment)
			samples += count
			spans += hi - lo
			if havePrev && lo < previousHi {
				t.Errorf("segment %d: fragment %d starts presenting at %d, %d ticks before fragment %d"+
					" has finished at %d — two fragments of one segment overlap in presentation",
					seg, i, lo, previousHi-lo, i-1, previousHi)
			}
			previousHi, havePrev = hi, true
		}

		if want := video.SegmentDuration; spans != want {
			t.Errorf("segment %d: its %d fragments span %d ticks of presentation between them, want d = %d;"+
				" %d samples over that span reads as %.3f fps rather than 25.000",
				seg, len(fragments), spans, want, samples,
				float64(samples)*float64(timing.VideoTimescale)/float64(spans))
		}
		checked++
	}
	if checked < 2 {
		t.Fatalf("only %d complete reordered segments were packaged; this needs at least two", checked)
	}
}

// TestAReorderedSegmentsTfdtIsItsGridStart is TIME-3 as written, on the one kind of
// stream where it takes a choice: a reordered segment's baseMediaDecodeTime is
// d·N, its opening IDR decodes and presents at d·N with a composition offset of
// zero, and the pictures reordered around it carry signed trun v1 offsets.
//
// This reverses a decision this test used to record, and it is a decision rather
// than an edit (user decision 2026-09-24, #304). The packager used to write the
// first sample's decode time, d·N less the reorder depth, following GPAC's CMAF
// writer, which on a B-frame capture writes tfdt 126000 with a +7200 leading
// offset and states the 133200 it presents at in @presentationTimeOffset. Slate
// is laid PTS == DTS from d·N, so on a B-frame feed every slate↔live seam
// overlapped by the reorder depth: an SRT restart's fill (#297), a cold start
// and a regenerated filler position (#304). TIME-3 says tfdt is d·N; moving live
// onto that rule leaves no lead anywhere for slate to match.
//
// What is asserted is the pair, because either number alone is satisfiable by a
// bug: the tfdt is the grid's d·N, and it is also the earliest presentation time
// in the segment, so the IDR's offset is zero and no picture presents before it.
func TestAReorderedSegmentsTfdtIsItsGridStart(t *testing.T) {
	written, first := packageBFrameFixture(t)
	grid := fixtureGrid(t)
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the video track's grid: %v", err)
	}

	signed := 0
	for seg := first; ; seg++ {
		bytesWritten, complete := written.segment("v720", seg)
		if !complete {
			break
		}
		parsed := mustParseSegment(t, bytesWritten)
		fragments := parsed.Segments[0].Fragments
		opening := fragments[0]
		tfdt := int64(opening.Moof.Traf.Tfdt.BaseMediaDecodeTime())
		leading := int64(opening.Moof.Traf.Trun.Samples[0].CompositionTimeOffset)

		if want := video.PresentationStart(seg); tfdt != want || leading != 0 {
			t.Errorf("segment %d opens at tfdt %d with a composition offset of %d, want tfdt = d·N = %d"+
				" and an offset of 0", seg, tfdt, leading, want)
		}
		earliest := tfdt
		for _, fragment := range fragments {
			if lo, _, _ := presentationSpan(fragment); lo < earliest {
				earliest = lo
			}
			if trun := fragment.Moof.Traf.Trun; trun.Version != 1 {
				t.Errorf("segment %d carries a version %d trun; a negative composition offset needs version 1",
					seg, trun.Version)
			}
		}
		if earliest != tfdt {
			t.Errorf("segment %d presents first at %d, before its tfdt %d", seg, earliest, tfdt)
		}

		// A duration that is not one frame is what the DTS == 0 sentinel used to
		// produce here, and it produced fifty of them: the opening sample was given
		// its presentation time as its decode time, so the next sample's genuine
		// decode time measured as a negative step and every duration collapsed to
		// the one-tick floor. Nothing about the segment's own arithmetic said so.
		for _, fragment := range fragments {
			for i, sample := range fragment.Moof.Traf.Trun.Samples {
				if int64(sample.Dur) != video.SegmentDuration/50 {
					t.Fatalf("segment %d sample %d lasts %d ticks, want one 25 fps frame of %d",
						seg, i, sample.Dur, video.SegmentDuration/50)
				}
				if sample.CompositionTimeOffset < 0 {
					signed++
				}
			}
		}
	}
	if signed == 0 {
		t.Error("no packaged sample carries a negative composition offset;" +
			" this test asserts nothing about a stream that does not reorder")
	}
}

// TestALeadThatChangesAtABoundaryKeepsDecodeTimeMonotonic is what a lead that
// changes between two positions does: slate handing over to a reordered feed, or
// an encoder restarting with other settings. Each position here is its own
// Interval with its own anchor, as a restart is, and the lead goes two frames →
// none → two frames, so it both shrinks and grows.
//
// Every position's decode times are laid in its own frame, the one its IDR
// decodes at d·N in, and the step into a position is measured in that position's
// frame. A position's last sample therefore ends where the next one's IDR
// decodes, whichever way the lead moved: no overlap when it shrinks, which is
// where the previous position's tail would otherwise decode past d·N, and no gap
// when it grows. Neither a Configuration boundary nor a clamp is needed.
func TestALeadThatChangesAtABoundaryKeepsDecodeTimeMonotonic(t *testing.T) {
	grid := fixtureGrid(t)
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the video track's grid: %v", err)
	}
	const frames = 50
	leads := []int64{2, 0, 2, 2} // in frames; the last position only closes the one before it

	written := newRecordingWriter()
	media := mustPackager(t, written, nil)
	for position, lead := range leads {
		anchor := timing.Anchor{
			PTS:       0,
			Timescale: timing.MPEG2TSTimescale,
			At:        packagerEpoch.Add(time.Duration(position) * 2 * time.Second),
		}
		for k, shown := range reorderedGOP(frames, lead) {
			pts := int64(shown) * mpeg2TSFrameStep
			dts := (int64(k) - lead) * mpeg2TSFrameStep
			unit := timing.GridUnit{
				Unit: api.MediaUnit{
					TrackID:      "v720",
					Payload:      payload(0x21, 64+k),
					PTS:          pts,
					DTS:          dts,
					RandomAccess: k == 0,
				},
				Grid:    grid,
				Anchor:  anchor,
				Segment: video.Segment(anchor.GridTime(grid, pts, timing.VideoTimescale)),
			}
			if err := media.Push(unit); err != nil {
				t.Fatalf("Push position %d unit %d: %v", position, k, err)
			}
		}
	}

	var previousEnd uint64
	for position := range leads[:len(leads)-1] {
		seg := firstSegment + int64(position)
		body, complete := written.segment("v720", seg)
		if !complete {
			t.Fatalf("video segment %d was never completed", seg)
		}
		samples := allSamples(t, body)
		if want := uint64(video.PresentationStart(seg)); samples[0].DecodeTime != want ||
			samples[0].CompositionTimeOffset != 0 {
			t.Errorf("segment %d (lead %d frames) opens decoding at %d with offset %d, want d·N = %d and 0",
				seg, leads[position], samples[0].DecodeTime, samples[0].CompositionTimeOffset, want)
		}
		if position > 0 && samples[0].DecodeTime != previousEnd {
			t.Errorf("segment %d (lead %d frames) opens decoding at %d, but segment %d (lead %d frames) "+
				"decodes to %d: a lead change left %d ticks between them",
				seg, leads[position], samples[0].DecodeTime, seg-1, leads[position-1], previousEnd,
				int64(samples[0].DecodeTime)-int64(previousEnd))
		}
		for i, sample := range samples {
			if presents := int64(sample.DecodeTime) + int64(sample.CompositionTimeOffset); presents <
				video.PresentationStart(seg) || presents >= video.PresentationStart(seg+1) {
				t.Errorf("segment %d sample %d presents at %d, outside its position", seg, i, presents)
			}
		}
		last := samples[len(samples)-1]
		previousEnd = last.DecodeTime + uint64(last.Dur)
		if len(samples) != frames || previousEnd != uint64(video.PresentationStart(seg+1)) {
			t.Errorf("segment %d holds %d samples decoding to %d, want %d samples ending at d·(N+1) = %d",
				seg, len(samples), previousEnd, frames, video.PresentationStart(seg+1))
		}
	}
}

// TestAnInheritedTimelinesDecodeTimesAreKeptVerbatim is the other anchor. A
// CMAF-Ingest channel anchored on the encoder's own tfdt (InheritTimeline) has its
// IDR decode at d·N already — the door refuses a video fragment that does not —
// so its lead is zero and no decode time is shifted: every tfdt and sample decode
// time is the encoder's.
//
// Its composition offsets are normalised to the IDR's instead (normOf): every
// offset in a position is written the opening IDR's offset smaller, so the IDR
// presents at d·N with offset 0 and the reordered pictures carry signed trun v1
// offsets. That is the user decision of 2026-09-24 on #317, and it is TIME-3's
// first picture at d·N. Kept verbatim, a positive IDR offset o presented every
// position over [d·N + o, d·(N+1) + o), which the packager read as a head lost by
// o (a SegmentConcealed row and an EXTINF short by o on every position), which
// put every segment o after where the manifest starts it, and which overlapped a
// slate position after it by o and left a gap of o before one.
//
// Two encoders. One follows TIME-3 itself: IDR offset zero, reordered pictures
// negative, and nothing to normalise. The other gives its IDR a positive offset
// of two frames, as a GPAC-style writer does; its tfdt stays d·N rather than
// moving two frames off the grid, and its offsets come out as the first one's.
//
// Units are placed by decode time, as the stage places them on this anchor
// (#317): that encoder's last pictures of a GOP present past d·(N+1), and placed
// by presentation time they opened the next position as a lost head (loseHead).
func TestAnInheritedTimelinesDecodeTimesAreKeptVerbatim(t *testing.T) {
	for _, encoder := range []struct {
		name      string
		idrOffset int64 // in frames
	}{
		{"an IDR offset of zero", 0},
		{"a positive IDR offset", 2},
	} {
		t.Run(encoder.name, func(t *testing.T) {
			offsets := []int64{encoder.idrOffset, encoder.idrOffset, encoder.idrOffset}
			video, written := packageInheritedGOPs(t, offsets)
			order := reorderedGOP(inheritedFrames, 1)
			for position := range int64(2) {
				seg := firstSegment + position
				body, complete := written.segment("v720", seg)
				if !complete {
					t.Fatalf("video segment %d was never completed", seg)
				}
				for k, sample := range allSamples(t, body) {
					wantDTS := video.PresentationStart(seg) + int64(k)*videoFrameTicks
					wantCTO := int64(order[k]-k) * videoFrameTicks
					if int64(sample.DecodeTime) != wantDTS || int64(sample.CompositionTimeOffset) != wantCTO {
						t.Errorf("segment %d sample %d decodes at %d with offset %d, want the encoder's "+
							"decode time %d and its offset normalised to the IDR's, %d",
							seg, k, sample.DecodeTime, sample.CompositionTimeOffset, wantDTS, wantCTO)
					}
				}
			}
		})
	}
}

// TestAnInheritedIDROffsetThatChangesAtABoundaryKeepsBothTimelinesMonotonic is
// #315's lead-change test on the other anchor: consecutive positions whose IDRs
// carry different composition offsets (two frames, none, one, two), as an
// encoder restarting with other settings produces. The offset is measured per
// position, so each position presents over exactly [d·N, d·(N+1)) whatever its
// neighbour's offset was: no picture is presented twice where the offset shrinks
// and none is missing where it grows. Decode times are the encoder's, so they
// meet at every boundary with no rule of this package's.
func TestAnInheritedIDROffsetThatChangesAtABoundaryKeepsBothTimelinesMonotonic(t *testing.T) {
	offsets := []int64{2, 0, 1, 2, 2} // in frames; the last position only closes the one before it
	video, written := packageInheritedGOPs(t, offsets)

	var decodeEnd, presentEnd int64
	for position := range offsets[:len(offsets)-1] {
		seg := firstSegment + int64(position)
		body, complete := written.segment("v720", seg)
		if !complete {
			t.Fatalf("video segment %d was never completed", seg)
		}
		samples := allSamples(t, body)
		start, end := video.PresentationStart(seg), video.PresentationStart(seg+1)
		if len(samples) != inheritedFrames || int64(samples[0].DecodeTime) != start ||
			samples[0].CompositionTimeOffset != 0 {
			t.Errorf("segment %d (IDR offset %d frames) holds %d samples opening at %d with offset %d, "+
				"want %d samples, tfdt d·N = %d and offset 0", seg, offsets[position], len(samples),
				samples[0].DecodeTime, samples[0].CompositionTimeOffset, inheritedFrames, start)
		}
		earliest, latest := int64(math.MaxInt64), int64(math.MinInt64)
		for _, sample := range samples {
			presents := int64(sample.DecodeTime) + int64(sample.CompositionTimeOffset)
			earliest, latest = min(earliest, presents), max(latest, presents+int64(sample.Dur))
		}
		if earliest != start || latest != end {
			t.Errorf("segment %d (IDR offset %d frames) presents over [%d, %d), want [d·N, d·(N+1)) = [%d, %d)",
				seg, offsets[position], earliest, latest, start, end)
		}
		if position > 0 && (int64(samples[0].DecodeTime) != decodeEnd || earliest != presentEnd) {
			t.Errorf("segment %d (IDR offset %d frames) opens decoding at %d and presenting at %d, but "+
				"segment %d (IDR offset %d frames) ends them at %d and %d", seg, offsets[position],
				samples[0].DecodeTime, earliest, seg-1, offsets[position-1], decodeEnd, presentEnd)
		}
		last := samples[len(samples)-1]
		decodeEnd, presentEnd = int64(last.DecodeTime)+int64(last.Dur), latest
	}
}

// inheritedFrames is one 2 s GOP at 25 fps.
const inheritedFrames = 50

// packageInheritedGOPs packages one I P B B GOP per position on an inherited
// timeline, each IDR decoding at d·N and presenting idrOffsets[position] frames
// later, placed by decode time as the stage places units on that anchor.
func packageInheritedGOPs(t *testing.T, idrOffsets []int64) (timing.TrackGrid, *recordingWriter) {
	t.Helper()
	grid := fixtureGrid(t)
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the video track's grid: %v", err)
	}
	d := int64(2 * timing.MPEG2TSTimescale)
	order := reorderedGOP(inheritedFrames, 1)

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:            written,
		Tracks:            []TrackSpec{videoSpec(), audioSpec()},
		Clock:             frozenClock{at: packagerEpoch},
		InheritedTimeline: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var anchor timing.Anchor
	for position, offset := range idrOffsets {
		base := (firstSegment + int64(position)) * d
		for k, shown := range order {
			unit := api.MediaUnit{
				TrackID:      "v720",
				Payload:      payload(0x21, 64+k),
				PTS:          base + (int64(shown)+offset)*mpeg2TSFrameStep,
				DTS:          base + int64(k)*mpeg2TSFrameStep,
				RandomAccess: k == 0,
			}
			if position == 0 && k == 0 {
				if anchor, err = timing.InheritTimeline(grid, unit, timing.MPEG2TSTimescale); err != nil {
					t.Fatalf("InheritTimeline: %v", err)
				}
			}
			if err := media.Push(timing.GridUnit{
				Unit:    unit,
				Grid:    grid,
				Anchor:  anchor,
				Segment: video.Segment(anchor.GridTime(grid, unit.DTS, timing.VideoTimescale)),
			}); err != nil {
				t.Fatalf("Push position %d unit %d: %v", position, k, err)
			}
		}
	}
	return video, written
}

// videoFrameTicks is one 25 fps frame in the 240 kHz video timescale.
const videoFrameTicks = timing.VideoTimescale / 25

// reorderedGOP is the presentation index of each of a GOP's frames in decode
// order. A lead of zero is PTS == DTS; any other lead is an I P B B pattern,
// whose deepest reorder needs a decode delay of one frame and which is given the
// lead asked for, as libx264 gives a stream of any reorder depth its has_b_frames.
func reorderedGOP(frames int, lead int64) []int {
	order := make([]int, 0, frames)
	if lead == 0 {
		for i := range frames {
			order = append(order, i)
		}
		return order
	}
	order = append(order, 0)
	for p := 3; p < frames; p += 3 {
		order = append(order, p, p-2, p-1)
	}
	for i := len(order); i < frames; i++ {
		order = append(order, i)
	}
	return order
}

// TestTheReorderRuleLeavesAudioAlone is the other half, and it is asserted rather
// than reasoned about because the reasoning is one line long and the consequence of
// it being wrong is A/V sync.
//
// Audio does not reorder: every composition offset is zero, so a chunk's
// presentation end is its decode end and the next sample presents exactly there.
// cutsCleanlyBefore is therefore true at every sample and the frame count decides
// alone — which is what this asserts, by packaging the reordered fixture and
// finding audio cut into the same fragments the un-reordered fixture produces.
func TestTheReorderRuleLeavesAudioAlone(t *testing.T) {
	written, first := packageBFrameFixture(t)

	for _, unit := range readBFrameFixture(t) {
		if unit.TrackID == "a-main" && unit.PTS != unit.DTS {
			t.Fatalf("an audio unit carries PTS %d and DTS %d; this test's premise is that audio does not reorder",
				unit.PTS, unit.DTS)
		}
	}

	checked := 0
	for seg := first; ; seg++ {
		bytesWritten, complete := written.segment("a-main", seg)
		if !complete {
			break
		}
		parsed := mustParseSegment(t, bytesWritten)
		fragments := parsed.Segments[0].Fragments

		// 23 frames is 500 ms of 1024-sample AAC at 48 kHz — the chunk target
		// restated in this track's own frame duration, so a full 94-frame segment
		// is 23/23/23/23/2 and nothing about reordering may change that. The
		// counts are asserted rather than the fragment total because a rule that
		// held every chunk open to the end of the segment would produce one
		// fragment and pass anything phrased as "no fragment is too big".
		var counts []int
		for _, fragment := range fragments {
			lo, hi, count := presentationSpan(fragment)
			counts = append(counts, count)

			duration := int64(0)
			for _, sample := range fragment.Moof.Traf.Trun.Samples {
				duration += int64(sample.Dur)
			}
			if hi-lo != duration {
				t.Errorf("audio segment %d fragment %d spans %d ticks over %d samples of %d ticks;"+
					" audio has no composition offsets and the two must be the same number",
					seg, len(counts)-1, hi-lo, count, duration)
			}
		}
		for i, count := range counts[:len(counts)-1] {
			if count != framesPerAudioChunk {
				t.Errorf("audio segment %d is cut %v; every fragment but the last holds %d frames,"+
					" and fragment %d holds %d", seg, counts, framesPerAudioChunk, i, count)
			}
		}
		if len(counts) < 2 {
			t.Errorf("audio segment %d is one fragment of %v; 500 ms chunks of a 2 s segment are at least four",
				seg, counts)
		}
		checked++
	}
	if checked < 2 {
		t.Fatalf("only %d complete audio segments were packaged; this needs at least two", checked)
	}
}

// framesPerAudioChunk is the 500 ms chunk target in 1024-sample AAC frames at
// 48 kHz, rounded down the way the packager's exact ratio does: 24000 ticks over
// 1024 is 23 frames and a bit.
const framesPerAudioChunk = 23

// presentationSpan is one fragment's presentation interval and its sample count:
// the earliest instant any of its samples is shown, and the latest instant any of
// them is still being shown. Neither is the first or the last sample in decode
// order once anything is reordered, which is the whole point.
func presentationSpan(fragment *mp4.Fragment) (lo, hi int64, samples int) {
	decode := int64(fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime())
	for i, sample := range fragment.Moof.Traf.Trun.Samples {
		start := decode + int64(sample.CompositionTimeOffset)
		end := start + int64(sample.Dur)
		if i == 0 || start < lo {
			lo = start
		}
		if i == 0 || end > hi {
			hi = end
		}
		decode += int64(sample.Dur)
		samples++
	}
	return lo, hi, samples
}

// packageBFrameFixture runs the reordered fixture through the real anchoring stage
// and then through a packager, and returns what the writer received together with
// the first segment that is complete on both tracks.
//
// The real stage rather than arithmetic here, unlike fixtureUnits: the fixture's
// first video unit is an IDR whose PTS is two frames ahead of its DTS, so where the
// grid's origin falls relative to it is exactly the question the anchoring stage
// answers (ADR-0002) and exactly the question a test that answered it itself would
// be asserting against its own answer.
func packageBFrameFixture(t *testing.T) (*recordingWriter, int64) {
	t.Helper()

	units := readBFrameFixture(t)
	placed := placeOnTheGrid(t, units)

	written := newRecordingWriter()
	media := mustPackager(t, written, nil)
	for _, unit := range placed {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The first segment either track produced may be a partial one — the fixture
	// starts wherever the capture's first IDR landed — so the first segment both
	// tracks completed is where the assertions start. The numbers themselves are
	// grid positions counted from the epoch, so they are found rather than
	// guessed at.
	audio := written.completed("a-main")
	for _, seg := range written.completed("v720") {
		if slices.Contains(audio, seg) {
			return written, seg
		}
	}
	t.Fatal("the reordered fixture produced no segment complete on both tracks")
	return nil, 0
}

// placeOnTheGrid runs the units through internal/timing's anchoring stage, which
// is the same code path a live channel uses.
func placeOnTheGrid(t *testing.T, units []api.MediaUnit) []timing.GridUnit {
	t.Helper()

	in := make(chan api.MediaUnit)
	out, err := timing.Stage(t.Context(), in, timing.StageOptions{
		Classification:    api.ClassificationPolicy{JudgeFrames: 1},
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		ChunkDuration:     500 * time.Millisecond,
		AvailabilityStart: timing.Epoch(),
		Tracks: map[api.TrackID]timing.Track{
			"v720":   {Timescale: timing.VideoTimescale, Video: true},
			"a-main": {Timescale: timing.AudioTimescale},
		},
	})
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}

	go func() {
		defer close(in)
		for _, unit := range units {
			in <- unit
		}
	}()

	var placed []timing.GridUnit
	for unit := range out {
		placed = append(placed, unit)
	}
	if len(placed) == 0 {
		t.Fatal("the anchoring stage placed no unit of the reordered fixture")
	}
	return placed
}

// readBFrameFixture parses internal/channel's reordered derivation into the units
// the pipeline sees.
func readBFrameFixture(t *testing.T) []api.MediaUnit {
	t.Helper()
	return readUnitFixture(t, bframeFixture)
}
