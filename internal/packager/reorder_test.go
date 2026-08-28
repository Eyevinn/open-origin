package packager

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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

// bframeMagic is the header internal/channel/gen.go writes. It is checked rather
// than skipped so that a format change is a sentence rather than a garbled parse —
// the same reason internal/channel/synthetic_test.go checks it.
var bframeMagic = []byte("FLUXUNIT1")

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

// TestAReorderedSegmentsTfdtIsItsFirstSamplesDecodeTime is the claim the oracle
// settled, kept here so that changing it is a decision rather than an edit.
//
// A reordered segment's baseMediaDecodeTime is *below* its earliest presentation
// time, by the leading composition offset — the IDR presents at d·N and decodes two
// frame durations earlier. That looks wrong beside TIME-3's "tfdt is d·N", and the
// tempting alternative is to declare the earliest presentation time instead and
// normalise the composition offsets around zero, which signed trun v1 exists for
// and which this packager already emits.
//
// It was not adopted, and the reason is a measurement rather than a reading. GPAC's
// own CMAF writer, run over a B-frame capture as `MP4Box -dash 2000 -rap
// --cmaf=cmf2`, writes tfdt = 126000 with a leading composition offset of +7200 on
// a stream whose first picture presents at 133200 — the decode time, positive
// offsets, no edit list — and states 133200 in the manifest's
// @presentationTimeOffset instead. internal/dash does the same thing by a different
// route: S@t is d·N, which is the earliest presentation time, and the boxes and the
// manifest therefore agree about when a segment is shown while disagreeing, exactly
// as CMAF's own tools do, about what a decode time is.
//
// So what is asserted is the pair, because either number alone is satisfiable by a
// bug: the earliest presentation time is on the grid, and the tfdt is that minus
// the leading offset.
func TestAReorderedSegmentsTfdtIsItsFirstSamplesDecodeTime(t *testing.T) {
	written, first := packageBFrameFixture(t)
	grid := fixtureGrid(t)
	video, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatalf("the video track's grid: %v", err)
	}

	reordered := 0
	for seg := first; ; seg++ {
		bytesWritten, complete := written.segment("v720", seg)
		if !complete {
			break
		}
		parsed := mustParseSegment(t, bytesWritten)
		opening := parsed.Segments[0].Fragments[0]
		tfdt := int64(opening.Moof.Traf.Tfdt.BaseMediaDecodeTime())
		leading := int64(opening.Moof.Traf.Trun.Samples[0].CompositionTimeOffset)

		if got, want := tfdt+leading, video.PresentationStart(seg); got != want {
			t.Errorf("segment %d presents first at tfdt %d + cto %d = %d, want the grid's d·N = %d",
				seg, tfdt, leading, got, want)
		}
		if leading > 0 {
			reordered++
		}

		// A duration that is not one frame is what the DTS == 0 sentinel used to
		// produce here, and it produced fifty of them: the opening sample was given
		// its presentation time as its decode time, so the next sample's genuine
		// decode time measured as a negative step and every duration collapsed to
		// the one-tick floor. Nothing about the segment's own arithmetic said so.
		for _, fragment := range parsed.Segments[0].Fragments {
			for i, sample := range fragment.Moof.Traf.Trun.Samples {
				if int64(sample.Dur) != video.SegmentDuration/50 {
					t.Fatalf("segment %d sample %d lasts %d ticks, want one 25 fps frame of %d",
						seg, i, sample.Dur, video.SegmentDuration/50)
				}
			}
		}
	}
	if reordered == 0 {
		t.Error("no packaged segment opens on a sample with a composition offset;" +
			" this test asserts nothing about a stream that does not reorder")
	}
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

	raw, err := os.ReadFile(bframeFixture)
	if err != nil {
		t.Fatalf("reading %s: %v (run `make fixtures`)", bframeFixture, err)
	}
	if !bytes.HasPrefix(raw, bframeMagic) {
		t.Fatalf("%s does not start with %q; regenerate it with `make fixtures`", bframeFixture, bframeMagic)
	}

	reader := &bframeReader{data: raw[len(bframeMagic):]}
	count := reader.uint()

	units := make([]api.MediaUnit, 0, count)
	for range count {
		unit := api.MediaUnit{TrackID: api.TrackID(reader.text())}
		unit.PTS, unit.DTS = reader.int(), reader.int()
		arrival := time.Duration(reader.int())
		unit.ArrivalTS = packagerEpoch.Add(arrival)
		unit.RandomAccess = reader.byteValue()&1 == 1

		codec := reader.text()
		records := make([][]byte, 0, reader.uint())
		for i := 0; i < cap(records); i++ {
			records = append(records, reader.bytes())
		}
		if codec != "" {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecID(codec), Records: records}
		}
		unit.Payload = reader.bytes()

		if reader.err != nil {
			t.Fatalf("parsing %s: %v", bframeFixture, reader.err)
		}
		units = append(units, unit)
	}
	return units
}

// bframeReader is the fixture format's reader: fixed-width big-endian fields and
// length-prefixed bytes, in the order internal/channel/gen.go writes them. Errors
// are accumulated rather than returned per field, so a truncated file is one
// message instead of a cascade.
type bframeReader struct {
	data []byte
	err  error
}

func (r *bframeReader) uint() uint64 {
	if r.err != nil {
		return 0
	}
	if len(r.data) < 8 {
		r.err = fmt.Errorf("the fixture ends mid-field, %d bytes short of a uint64", 8-len(r.data))
		return 0
	}
	value := binary.BigEndian.Uint64(r.data[:8])
	r.data = r.data[8:]
	return value
}

func (r *bframeReader) int() int64 { return int64(r.uint()) }

func (r *bframeReader) bytes() []byte {
	length := r.uint()
	if r.err != nil {
		return nil
	}
	if uint64(len(r.data)) < length {
		r.err = fmt.Errorf("the fixture declares a %d-byte field with %d bytes left", length, len(r.data))
		return nil
	}
	value := bytes.Clone(r.data[:length])
	r.data = r.data[length:]
	return value
}

func (r *bframeReader) text() string { return string(r.bytes()) }

func (r *bframeReader) byteValue() byte {
	if r.err != nil {
		return 0
	}
	if len(r.data) == 0 {
		r.err = fmt.Errorf("the fixture ends where a flag byte should be")
		return 0
	}
	value := r.data[0]
	r.data = r.data[1:]
	return value
}
