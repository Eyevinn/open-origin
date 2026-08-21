package packager

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The packager's output is bytes, so its tests are byte goldens plus a box-level
// reading of them. The two halves answer different questions: the golden catches a
// change nobody meant to make, and the box reading catches a change that is wrong
// — a tfdt that is not d·N, a segment that is one big moof instead of one per
// chunk, a timescale that drifted off 240000.
//
// testgolden's binary hex-window diff path exists for exactly this, which is why an
// fMP4 golden is a plain Assert rather than a hand-rolled comparison.

// packagerEpoch is the wall clock the fixture's units arrive on. It is a grid
// boundary, so the anchoring is not what these tests are about.
var packagerEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

func TestTheInitSegmentIsAGolden(t *testing.T) {
	video, err := InitSegment(videoSpec())
	if err != nil {
		t.Fatalf("the video init: %v", err)
	}
	testgolden.Assert(t, "video-init", video)

	audio, err := InitSegment(audioSpec())
	if err != nil {
		t.Fatalf("the audio init: %v", err)
	}
	testgolden.Assert(t, "audio-init", audio)
}

// TestTheInitSegmentSaysWhatTIME2Requires reads the boxes back rather than trusting
// the golden: a golden that was regenerated from wrong output is a golden that
// passes.
func TestTheInitSegmentSaysWhatTIME2Requires(t *testing.T) {
	video := mustInit(t, videoSpec())

	trak := video.Moov.Traks[0]
	if got, want := trak.Mdia.Mdhd.Timescale, uint32(timing.VideoTimescale); got != want {
		t.Errorf("the video track's timescale is %d, want TIME-2's %d", got, want)
	}
	if video.Moov.Mvex == nil || len(video.Moov.Mvex.Trexs) != 1 {
		t.Fatal("the init has no mvex/trex, so no fragment can reference it")
	}

	stsd := trak.Mdia.Minf.Stbl.Stsd
	if stsd.AvcX == nil {
		t.Fatal("the video sample entry is not an AVC one")
	}
	// avc1, not avc3: M1 carries parameter sets out of band only (PKG-1), because
	// unified output means one set of bytes has to satisfy Safari and
	// mediastreamvalidator.
	if got := stsd.AvcX.Type(); got != "avc1" {
		t.Errorf("the sample entry is %s, want avc1 — M1 is out-of-band only (PKG-1)", got)
	}
	if got := len(stsd.AvcX.AvcC.SPSnalus); got != 1 {
		t.Errorf("the avcC carries %d SPS records, want 1", got)
	}

	audio := mustInit(t, audioSpec())
	if got, want := audio.Moov.Traks[0].Mdia.Mdhd.Timescale, uint32(timing.AudioTimescale); got != want {
		t.Errorf("the audio track's timescale is %d, want %d — audio keeps its own (TIME-2)", got, want)
	}
}

// TestACodecThatIsDetectedButNotPackagedIsRefusedByName is DEMUX-2's posture: the
// stream-type table is broader than what M1 packages, so an HEVC track reaching the
// packager is reported rather than approximated.
func TestACodecThatIsDetectedButNotPackagedIsRefusedByName(t *testing.T) {
	spec := videoSpec()
	spec.ParamSets.Codec = api.CodecHEVC

	_, err := InitSegment(spec)
	if err == nil {
		t.Fatal("an HEVC track was given an avc1 init")
	}
	if !strings.Contains(err.Error(), "hevc") {
		t.Errorf("the error does not name the codec it refused: %v", err)
	}
}

func TestAMediaSegmentIsAGolden(t *testing.T) {
	written := packageFixture(t)

	video, complete := written.segment("v720", firstSegment)
	if !complete {
		t.Fatal("the first video segment was never completed")
	}
	testgolden.Assert(t, "video-segment", video)

	audio, complete := written.segment("a-main", firstSegment)
	if !complete {
		t.Fatal("the first audio segment was never completed")
	}
	testgolden.Assert(t, "audio-segment", audio)
}

// TestASegmentIsOneMoofAndMdatPerChunk is PKG-2, read off the bytes. A segment that
// was one big moof would play, which is why nothing but a box reading catches it.
func TestASegmentIsOneMoofAndMdatPerChunk(t *testing.T) {
	written := packageFixture(t)

	var out strings.Builder
	out.WriteString("# every completed segment, by the boxes it holds\n")
	out.WriteString("# track    segment  styp  fragments  samples  tfdt  duration\n")

	for _, track := range []api.TrackID{"a-main", "v720"} {
		for _, seg := range []int64{firstSegment, firstSegment + 1} {
			bytesWritten, complete := written.segment(track, seg)
			if !complete {
				continue
			}
			parsed := mustParseSegment(t, bytesWritten)

			var samples, duration int
			for _, fragment := range parsed.Segments[0].Fragments {
				samples += int(fragment.Moof.Traf.Trun.SampleCount())
				for _, sample := range fragment.Moof.Traf.Trun.Samples {
					duration += int(sample.Dur)
				}
			}
			fmt.Fprintf(&out, "%-8s %9d %5t %10d %8d %6d %9d\n",
				track, seg, parsed.Segments[0].Styp != nil,
				len(parsed.Segments[0].Fragments), samples,
				parsed.Segments[0].Fragments[0].Moof.Traf.Tfdt.BaseMediaDecodeTime(), duration)

			if len(parsed.Segments[0].Fragments) < 2 {
				t.Errorf("%s segment %d is %d fragment(s); a segment is one moof+mdat per chunk (PKG-2)",
					track, seg, len(parsed.Segments[0].Fragments))
			}
			if parsed.Segments[0].Styp == nil {
				t.Errorf("%s segment %d has no styp", track, seg)
			}
		}
	}
	testgolden.Assert(t, "segment-boxes", []byte(out.String()))
}

// TestTheVideoTfdtIsTheGridPresentationStart is TIME-3's number: d·N, not a running
// decode-time sum. For a GOP-aligned video track the two are the same by
// construction, which is what makes this assertable rather than approximate.
func TestTheVideoTfdtIsTheGridPresentationStart(t *testing.T) {
	written := packageFixture(t)
	grid := fixtureGrid(t)

	for _, seg := range []int64{firstSegment, firstSegment + 1} {
		bytesWritten, complete := written.segment("v720", seg)
		if !complete {
			t.Fatalf("video segment %d was never completed", seg)
		}
		parsed := mustParseSegment(t, bytesWritten)

		got := parsed.Segments[0].Fragments[0].Moof.Traf.Tfdt.BaseMediaDecodeTime()
		if want := uint64(grid.PresentationStart(seg)); got != want {
			t.Errorf("video segment %d's tfdt is %d, want d·N = %d (TIME-3)", seg, got, want)
		}
	}
}

// TestTheAudioTfdtIsTheFirstSamplesDecodeTime is the fix this test exists for, and
// the reason it needs four segments to see it.
//
// Samples are assigned to segments by their own presentation time, and a 2 s segment
// at 48 kHz is 93.75 AAC frames — so segment N's first frame decodes up to one frame
// after d·N. Declaring tfdt = d·N flat is right for the first segment and wrong for
// every one after it, which is why a fixture that stopped at two segments passed
// against the bug: the offset only appears once the fractional part has accumulated.
//
// What is asserted is the relation DASH-IF cross-checks, not the individual numbers:
// tfdt(N+1) equals tfdt(N) plus the durations between them. That identity is what a
// player uses to know a segment continues the one before it, and it holds only if
// the tfdt is the real decode time.
func TestTheAudioTfdtIsTheFirstSamplesDecodeTime(t *testing.T) {
	written := packageFixture(t)
	grid := fixtureGrid(t)

	audio, err := grid.Track(timing.AudioTimescale)
	if err != nil {
		t.Fatalf("the audio track's grid: %v", err)
	}

	var (
		frames     []int
		totalDur   uint64
		previous   uint64
		havePrev   bool
		firstStart uint64
	)
	for i := range int64(wholeSegments) {
		seg := firstSegment + i
		bytesWritten, complete := written.segment("a-main", seg)
		if !complete {
			t.Fatalf("audio segment %d was never completed", seg)
		}
		parsed := mustParseSegment(t, bytesWritten)

		tfdt := parsed.Segments[0].Fragments[0].Moof.Traf.Tfdt.BaseMediaDecodeTime()
		var samples, duration uint64
		for _, fragment := range parsed.Segments[0].Fragments {
			for _, sample := range fragment.Moof.Traf.Trun.Samples {
				samples++
				duration += uint64(sample.Dur)
			}
		}

		// The declared start is at or after the grid's, and inside the segment: the
		// first frame at or after d·N is TIME-4's rule, and one frame is the most it
		// can be past it.
		start := uint64(audio.PresentationStart(seg))
		if tfdt < start || tfdt >= start+uint64(audio.SegmentDuration) {
			t.Errorf("audio segment %d declares tfdt %d, outside its own [%d, %d)",
				seg, tfdt, start, start+uint64(audio.SegmentDuration))
		}

		// The identity: this segment continues the previous one exactly.
		if havePrev && tfdt != previous {
			t.Errorf("audio segment %d declares tfdt %d, but the previous segment ended at %d;\n"+
				"  tfdt(N+1) must equal tfdt(N) + the durations between them", seg, tfdt, previous)
		}
		if !havePrev {
			firstStart = tfdt
		}
		previous, havePrev = tfdt+duration, true

		frames = append(frames, int(samples))
		totalDur += duration
	}

	// 94/94/94/93 is not a curiosity: it is what makes four segments come back to a
	// whole number of seconds, and a fixture that did not span it could not see the
	// bug this test exists for.
	if got, want := frames, []int{94, 94, 94, 93}; !equalInts(got, want) {
		t.Errorf("the audio frames per segment are %v, want %v", got, want)
	}
	if got, want := totalDur, uint64(8*timing.AudioTimescale); got != want {
		t.Errorf("%d segments hold %d ticks of audio, want exactly %d (8 s)",
			wholeSegments, got, want)
	}
	if firstStart != uint64(audio.PresentationStart(firstSegment)) {
		t.Errorf("the first audio segment starts at %d, want the grid's %d — the anchor is on a boundary",
			firstStart, audio.PresentationStart(firstSegment))
	}
}

// TestASampleOutsideItsSegmentIsRefusedByName turns TIME-4 from a comment into a
// checked invariant: a unit whose presentation time is not inside the segment it was
// assigned to is an anchoring error, and a packager that shipped it would produce a
// segment whose tfdt says it belongs somewhere else.
func TestASampleOutsideItsSegmentIsRefusedByName(t *testing.T) {
	written := newRecordingWriter()
	media := mustPackager(t, written, nil)

	units := fixtureUnits()
	// Claim the first unit belongs two segments further on than its timestamps say.
	units[0].Segment += 2

	err := media.Push(units[0])
	if err == nil {
		t.Fatal("a unit was packaged into a segment its own timestamps are not in")
	}
	if !strings.Contains(err.Error(), "TIME-4") {
		t.Errorf("the error does not name the rule it enforces: %v", err)
	}
}

// TestASegmentClosesOnTheNextSegmentsFirstUnit: the only closer in this phase. The
// last segment stays open, and that is the honest state — nothing has told the
// packager the stream ended, and completing it early would publish a segment short.
func TestASegmentClosesOnTheNextSegmentsFirstUnit(t *testing.T) {
	written := packageFixture(t)

	open := firstSegment + wholeSegments
	if _, complete := written.segment("v720", open); complete {
		t.Error("the last segment was completed with no unit after it to close it")
	}
	if !written.began("v720", open) {
		t.Error("the last segment was never opened at all")
	}
	if _, complete := written.segment("v720", open-1); !complete {
		t.Error("the segment before the last was not closed by the last one's first unit")
	}
}

// TestClosingThePackagerCompletesWhatItHas: a Configuration that ends leaves no
// segment open. The bytes are already readable at the live edge (OUT-7), so
// abandoning them would take back what a client may have fetched.
func TestClosingThePackagerCompletesWhatItHas(t *testing.T) {
	written := newRecordingWriter()
	media := mustPackager(t, written, nil)

	for _, unit := range fixtureUnits() {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	for _, track := range []api.TrackID{"v720", "a-main"} {
		if _, complete := written.segment(track, firstSegment+wholeSegments); !complete {
			t.Errorf("%s's last segment is still open after Close", track)
		}
	}
}

// TestTheFreshnessSLIIsReportedOnCompletion is MON-11's primary liveness signal,
// reported from the one place that knows a segment reached the store.
func TestTheFreshnessSLIIsReportedOnCompletion(t *testing.T) {
	produced := &recordingReporter{}
	written := newRecordingWriter()
	media := mustPackager(t, written, produced)

	for _, unit := range fixtureUnits() {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	// Four segments per track completed, and the fifth is still open.
	if got, want := len(produced.segments), 2*wholeSegments; got != want {
		t.Errorf("reported %d completions, want %d: %v", got, want, produced.segments)
	}
	for _, at := range produced.instants {
		if !at.Equal(packagerEpoch) {
			t.Errorf("a completion was stamped %s, want the injected clock's %s", at, packagerEpoch)
		}
	}
}

// --- fixtures -------------------------------------------------------------

// firstSegment is the grid position the fixture's units land on: packagerEpoch over
// d. It is spelled as arithmetic rather than as a literal so that moving the epoch
// does not silently move the expectation.
var firstSegment = packagerEpoch.Unix() / 2

const (
	videoStep = 3600 // 25 fps on a 90 kHz clock
	audioStep = 1920 // one 1024-sample AAC frame at 48 kHz, on a 90 kHz clock

	// The fixture is a little over eight seconds, which is four whole segments at
	// the default d. Four is the number that matters rather than a round one: a 2 s
	// segment is 93.75 AAC frames, so it takes exactly four of them for the
	// 94/94/94/93 pattern to close and the frame count to come back to a whole
	// number of seconds. A shorter fixture cannot see that, which is how a tfdt
	// declared flat at d·N stayed invisible.
	fixtureVideoFrames = 210
	fixtureAudioFrames = 390

	// wholeSegments is how many segments of each track the fixture completes. The
	// one after it is opened and left open, because the only closer in this phase is
	// the next segment's first unit.
	wholeSegments = 4
)

func videoSpec() TrackSpec {
	return TrackSpec{
		ID:        "v720",
		Kind:      KindVideo,
		Timescale: timing.VideoTimescale,
		ParamSets: api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{testSPS, testPPS}},
	}
}

func audioSpec() TrackSpec {
	return TrackSpec{
		ID:        "a-main",
		Kind:      KindAudio,
		Timescale: timing.AudioTimescale,
		ParamSets: api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{testASC}},
	}
}

// testSPS and testPPS are a real AVC High profile parameter set pair, carried as
// bytes because that is how they travel everywhere else in this system.
var (
	testSPS = []byte{
		0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x41, 0xe0, 0x8f, 0xeb, 0x01, 0x10,
		0x00, 0x00, 0x03, 0xe9, 0x00, 0x00, 0xbb, 0x80, 0xf1, 0x83, 0x19, 0x60,
	}
	testPPS = []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}
)

// testASC is an AAC-LC AudioSpecificConfig for 48 kHz stereo, built rather than
// typed so a reader can see which three numbers it is.
var testASC = func() []byte {
	var out bytes.Buffer
	config := aac.AudioSpecificConfig{
		ObjectType:           aac.AAClc,
		ChannelConfiguration: 2,
		SamplingFrequency:    48000,
	}
	if err := config.Encode(&out); err != nil {
		panic("packager: the test's AudioSpecificConfig does not encode: " + err.Error())
	}
	return out.Bytes()
}()

func fixtureGrid(t *testing.T) timing.Grid {
	t.Helper()
	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("the fixture's grid: %v", err)
	}
	return grid
}

// fixtureUnits is a little over five seconds of video and audio, placed on the grid
// the way the anchoring stage places them. It goes through the real stage rather
// than computing segment numbers here, so this test cannot disagree with that one
// about where a boundary is.
func fixtureUnits() []timing.GridUnit {
	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		panic("packager: the fixture's grid: " + err.Error())
	}

	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: packagerEpoch}
	video, _ := grid.Track(timing.VideoTimescale)
	audio, _ := grid.Track(timing.AudioTimescale)

	var units []timing.GridUnit
	for frame := 0; frame < fixtureVideoFrames; frame++ {
		pts := int64(frame) * videoStep
		units = append(units, timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      "v720",
				Payload:      payload(0x21, 64+frame),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    packagerEpoch.Add(time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
				RandomAccess: frame%50 == 0,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: video.Segment(anchor.GridTime(grid, pts, timing.VideoTimescale)),
		})
	}
	for frame := 0; frame < fixtureAudioFrames; frame++ {
		pts := int64(frame) * audioStep
		units = append(units, timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      "a-main",
				Payload:      payload(0x01, 96+frame%8),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    packagerEpoch.Add(time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
				RandomAccess: true,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: audio.Segment(anchor.GridTime(grid, pts, timing.AudioTimescale)),
		})
	}

	// Interleaved by decode time, the way a transport delivers them, so the
	// packager's per-track independence is exercised rather than assumed.
	for i := 1; i < len(units); i++ {
		for j := i; j > 0 && units[j].Unit.DTS < units[j-1].Unit.DTS; j-- {
			units[j], units[j-1] = units[j-1], units[j]
		}
	}
	return units
}

// payload is a deterministic sample body: a byte pattern, not media. What the
// packager does with a payload is copy it, so its contents only have to be stable.
func payload(seed byte, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = seed + byte(i%251)
	}
	return out
}

// packageFixture runs the fixture through a packager and returns what the writer
// received.
func packageFixture(t *testing.T) *recordingWriter {
	t.Helper()

	written := newRecordingWriter()
	media := mustPackager(t, written, nil)
	for _, unit := range fixtureUnits() {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	return written
}

// equalInts compares two int slices, which is all the comparison these tests need.
func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mustPackager(t *testing.T, writer api.OutputWriter, report Reporter) *Packager {
	t.Helper()
	media, err := New(Options{
		Writer: writer,
		Tracks: []TrackSpec{videoSpec(), audioSpec()},
		Clock:  frozenClock{at: packagerEpoch},
		Report: report,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return media
}

func mustInit(t *testing.T, spec TrackSpec) *mp4.InitSegment {
	t.Helper()
	data, err := InitSegment(spec)
	if err != nil {
		t.Fatalf("the init for %s: %v", spec.ID, err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("re-parsing the init for %s: %v", spec.ID, err)
	}
	if parsed.Init == nil {
		t.Fatalf("the init for %s does not parse as one", spec.ID)
	}
	return parsed.Init
}

func mustParseSegment(t *testing.T, data []byte) *mp4.File {
	t.Helper()
	parsed, err := mp4.DecodeFile(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("re-parsing a media segment: %v", err)
	}
	if len(parsed.Segments) != 1 {
		t.Fatalf("a media segment parsed as %d segments", len(parsed.Segments))
	}
	return parsed
}

// frozenClock is the injected clock these tests run on. It never moves, so a
// completion instant is the one the test chose rather than however long the test
// took.
type frozenClock struct{ at time.Time }

func (c frozenClock) Now() time.Time                  { return c.at }
func (c frozenClock) Since(t time.Time) time.Duration { return c.at.Sub(t) }

var _ timing.Clock = frozenClock{}

// recordingWriter is the api.OutputWriter these tests write through: it keeps the
// bytes per segment and whether the segment was completed.
//
// Hand-written, like every other double in this tree. What makes it useful is that
// it records the two facts the packager's contract is about — which segments were
// opened and which were completed — and nothing else.
type recordingWriter struct {
	segments map[segmentKey]*recordedSegment

	// refuse, when set, is consulted before a segment is opened and before a
	// chunk is appended. A non-nil return makes the archive refuse that write,
	// which is how these tests reproduce a corrupt unit reaching the store
	// without a store in the loop.
	refuse func(track api.TrackID, seg int64, op string) error
}

type segmentKey struct {
	track api.TrackID
	seg   int64
}

type recordedSegment struct {
	body     bytes.Buffer
	appends  int
	complete bool
}

func newRecordingWriter() *recordingWriter {
	return &recordingWriter{segments: map[segmentKey]*recordedSegment{}}
}

var _ api.OutputWriter = (*recordingWriter)(nil)

func (w *recordingWriter) segment(track api.TrackID, seg int64) ([]byte, bool) {
	recorded, known := w.segments[segmentKey{track: track, seg: seg}]
	if !known {
		return nil, false
	}
	return recorded.body.Bytes(), recorded.complete
}

// completed lists the segment numbers a track completed, in order. It is the
// per-track view the degraded-operation test reads: which segments this track
// finished, independently of what any other track did.
func (w *recordingWriter) completed(track api.TrackID) []int64 {
	var out []int64
	for key, recorded := range w.segments {
		if key.track == track && recorded.complete {
			out = append(out, key.seg)
		}
	}
	slices.Sort(out)
	return out
}

// began reports whether BeginSegment was called for a segment. It is a different
// question from whether anything was appended: a segment that holds fewer samples
// than a chunk is open with nothing flushed yet, which is the ordinary state of the
// live edge.
func (w *recordingWriter) began(track api.TrackID, seg int64) bool {
	_, known := w.segments[segmentKey{track: track, seg: seg}]
	return known
}

func (w *recordingWriter) WriteInit(api.TrackID, int, []byte) error { return nil }

func (w *recordingWriter) BeginSegment(track api.TrackID, seg int64) (api.SegmentWriter, error) {
	if w.refuse != nil {
		if err := w.refuse(track, seg, "begin"); err != nil {
			return nil, err
		}
	}
	key := segmentKey{track: track, seg: seg}
	recorded := &recordedSegment{}
	w.segments[key] = recorded
	return &recordingSegmentWriter{recorded: recorded, writer: w, track: track, seg: seg}, nil
}

func (w *recordingWriter) StartPeriod(api.PeriodBoundary) error   { return nil }
func (w *recordingWriter) RemoveSegment(api.TrackID, int64) error { return nil }
func (w *recordingWriter) Close() error                           { return nil }
func (w *recordingWriter) Manifest(api.Protocol, int64) ([]byte, string, error) {
	return nil, "", nil
}

type recordingSegmentWriter struct {
	recorded *recordedSegment
	writer   *recordingWriter
	track    api.TrackID
	seg      int64
}

func (s *recordingSegmentWriter) Append(chunk []byte) error {
	if s.writer != nil && s.writer.refuse != nil {
		if err := s.writer.refuse(s.track, s.seg, "append"); err != nil {
			return err
		}
	}
	s.recorded.appends++
	s.recorded.body.Write(chunk)
	return nil
}

func (s *recordingSegmentWriter) Complete() error {
	s.recorded.complete = true
	return nil
}

// recordingReporter keeps what the packager reported, so a test can assert on the
// SLI without a Prometheus registry in the loop.
type recordingReporter struct {
	segments []string
	instants []time.Time
	refused  []string
}

func (r *recordingReporter) SegmentRefused(track api.TrackID, seg int64, _ error) {
	r.refused = append(r.refused, fmt.Sprintf("%s/%d", track, seg))
}

func (r *recordingReporter) SegmentProduced(track api.TrackID, seg int64, at time.Time) {
	r.segments = append(r.segments, fmt.Sprintf("%s/%d", track, seg))
	r.instants = append(r.instants, at)
}

// --- the archive refusing a unit -------------------------------------------

// TestAnArchiveRefusalDropsTheSegmentRatherThanTheChannel is the regression test
// for the Phase 2 manual verification (Test 4, the corrupted stream).
//
// A bitflip in a PES header moves a unit's PTS, the grid places it wherever that
// timestamp says, and the store refuses it — either because the number regressed
// or because it rewrites a completed segment with different bytes. Both are
// statements about the unit. Failing the stage for them turns one corrupt
// timestamp into a supervised channel restart, which is exactly what ING-12 says
// hostile input must not be able to do.
func TestAnArchiveRefusalDropsTheSegmentRatherThanTheChannel(t *testing.T) {
	t.Parallel()

	// The second video segment the fixture opens. Refusing the first would test
	// a packager that never got started.
	refusedSeg := firstSegment + 1

	for _, tc := range []struct {
		name string
		op   string
		err  error
	}{
		{"a segment number that regressed", "begin", fmt.Errorf(
			"store: demo/1/v720 segment %d follows %d: %w", refusedSeg, refusedSeg+9000, api.ErrUnwritable)},
		{"a chunk that rewrites completed bytes", "append", fmt.Errorf(
			"store: replayed bytes differ from the completed segment at offset 0: %w", api.ErrUnwritable)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reported := &recordingReporter{}
			written := newRecordingWriter()
			written.refuse = func(track api.TrackID, seg int64, op string) error {
				if track == "v720" && seg == refusedSeg && op == tc.op {
					return tc.err
				}
				return nil
			}
			media := mustPackager(t, written, reported)

			for _, unit := range fixtureUnits() {
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push failed the stage on a refused unit: %v", err)
				}
			}
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if got := reported.refused; len(got) != 1 || got[0] != fmt.Sprintf("v720/%d", refusedSeg) {
				t.Errorf("reported refusals %v, want exactly [v720/%d]", got, refusedSeg)
			}
			if _, complete := written.segment("v720", refusedSeg); complete {
				t.Error("the refused segment was completed anyway")
			}

			// The point of dropping rather than failing: the track keeps
			// producing. Every later segment still lands.
			for seg := refusedSeg + 1; seg <= firstSegment+wholeSegments; seg++ {
				if _, complete := written.segment("v720", seg); !complete {
					t.Errorf("v720 segment %d never completed after the refusal", seg)
				}
			}

			// And the refusal is one track's business. Audio never saw it.
			for _, name := range reported.refused {
				if strings.HasPrefix(name, "a-main/") {
					t.Errorf("the refusal reached a-main: %v", reported.refused)
				}
			}
			if _, complete := written.segment("a-main", firstSegment+wholeSegments-1); !complete {
				t.Error("a-main stopped producing because v720's unit was refused")
			}
		})
	}
}

// TestADemotionStillFailsTheStage is the other half of the distinction: a fenced-out
// writer must stop, and must not be mistaken for a wrong unit and dropped.
func TestADemotionStillFailsTheStage(t *testing.T) {
	t.Parallel()

	written := newRecordingWriter()
	written.refuse = func(track api.TrackID, seg int64, op string) error {
		if track == "v720" && seg == firstSegment+1 && op == "begin" {
			return fmt.Errorf("store: demo is held by term 4, not 3: %w", api.ErrStaleTerm)
		}
		return nil
	}
	media := mustPackager(t, written, nil)

	var failed error
	for _, unit := range fixtureUnits() {
		if err := media.Push(unit); err != nil {
			failed = err
			break
		}
	}
	if failed == nil {
		t.Fatal("a demotion was swallowed; the writer kept running after being fenced out")
	}
	if !errors.Is(failed, api.ErrStaleTerm) {
		t.Errorf("Push failed with %v, want an error that is api.ErrStaleTerm", failed)
	}
}

// TestADeadRenditionStopsProducingWhileHealthyOnesKeepCompleting is the property
// the whole per-track fragmenter design exists for, and it is worth asserting
// rather than assuming: nothing in this package synchronizes the tracks, so
// degraded operation is supposed to fall out for free. "For free" and "by accident"
// look identical until something is holding one track's completion behind another's,
// which is exactly what a shared segment closer or a global watermark would do.
//
// Four tracks, three of which run for the whole fixture while the fourth stops a
// third of the way in. The healthy ones must complete every segment the fixture
// covers, at their own boundaries, with the dead one contributing nothing.
func TestADeadRenditionStopsProducingWhileHealthyOnesKeepCompleting(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer: written,
		Tracks: []TrackSpec{
			renditionSpec("v1080"), renditionSpec("v720"), renditionSpec("v540"), audioSpec(),
		},
		Clock: frozenClock{at: packagerEpoch},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// v540 goes silent after the first segment; the others run the whole fixture.
	dead := api.TrackID("v540")
	deadUntil := int64(0)
	for _, unit := range ladderUnits() {
		if unit.Unit.TrackID == dead {
			if deadUntil == 0 {
				deadUntil = unit.Segment + 1
			}
			if unit.Segment >= deadUntil {
				continue
			}
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push(%s, %d): %v", unit.Unit.TrackID, unit.Segment, err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	healthy := written.completed("v1080")
	if len(healthy) < 2 {
		t.Fatalf("v1080 completed %d segments, want the fixture's several", len(healthy))
	}
	for _, track := range []api.TrackID{"v720", "a-main"} {
		if got := written.completed(track); !equalInt64Slices(got, healthy) {
			t.Errorf("%s completed %v while v1080 completed %v; a dead rendition held a healthy one back",
				track, got, healthy)
		}
	}

	// The dead rendition completed what it had and then nothing. It is not an
	// error and it is not a gap in anyone else's numbering.
	stalled := written.completed(dead)
	if len(stalled) == 0 {
		t.Error("the rendition that stopped completed nothing at all, not even what it had")
	}
	if len(stalled) >= len(healthy) {
		t.Errorf("the rendition that stopped completed %v, as many as the healthy %v",
			stalled, healthy)
	}
	for _, seg := range stalled {
		if seg >= deadUntil {
			t.Errorf("the dead rendition completed segment %d, past where its units stopped", seg)
		}
	}
}

// renditionSpec is one video rendition of a ladder. The parameter sets are shared
// because a pre-encoded ladder's renditions differ in bitrate and resolution and
// this test is about neither: what it exercises is that four fragmenters advance
// independently.
func renditionSpec(id api.TrackID) TrackSpec {
	spec := videoSpec()
	spec.ID = id
	return spec
}

// ladderUnits is the fixture with its video units replayed under three rendition
// names, interleaved in arrival order the way a merge delivers them.
func ladderUnits() []timing.GridUnit {
	renditions := []api.TrackID{"v1080", "v720", "v540"}

	var out []timing.GridUnit
	for _, unit := range fixtureUnits() {
		if unit.Unit.TrackID != "v720" {
			out = append(out, unit)
			continue
		}
		for _, rendition := range renditions {
			copied := unit
			copied.Unit.TrackID = rendition
			out = append(out, copied)
		}
	}
	return out
}

func equalInt64Slices(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
