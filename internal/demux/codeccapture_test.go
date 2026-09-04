package demux

import (
	"bytes"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The HEVC and Dolby captures, replayed demux → timing → packager.
//
// Until these landed, every hermetic capture in this tree carried AVC video and
// ADTS AAC audio — a codec monoculture of exactly the kind docs/developer-guide.md's
// fixture-adversity questions exist to name. The five answers for the three captures
// this file owns:
//
//   - What does each fixture make true by accident? The AVC captures make "video
//     paramsets are an SPS and a PPS" and "an epoch has two record kinds" true by
//     accident; the AAC captures make "an audio sample is a frame with its
//     transport header stripped" and "audio is at most stereo" true the same way.
//   - Which fixture disagrees with each accidental property? capture-hevc.ts
//     (three record kinds, hvc1 not avc1, IRAP not nalSliceIDR), capture-ac3.ts
//     (samples keep their syncframe header), capture-eac3.ts (5.1+LFE, so a
//     channel count no AAC fixture ever produced).
//   - Which property is live-only? None here: codec identity, paramset records,
//     frame cadence and sample bytes are all offline facts. The live lanes own
//     player behavior over these codecs (docs/internal/m1-verification.md).
//   - Which external observer could disagree with our parser? ffmpeg and ffprobe:
//     the captures are ffmpeg's own encodes, and the literal expectations below
//     (unit counts, IRAP cadence, dimensions, profile/level, channel layouts,
//     data rates) are what ffprobe reports about the same bytes, recorded at
//     derivation time — so the demux is checked against ffmpeg's reading, not
//     against itself. The packaged inits are additionally readable by ffprobe
//     (the goldens under internal/packager/testdata parse as hevc/eac3 there).
//   - What named regression will land with a live-found defect? The same rule as
//     everywhere: a capture or mutator expressing the enabling property, in the
//     same commit as the fix, registered in internal/fixture-claims.txt.
//
// The captures are committed under this package's own testdata rather than
// internal/channel's generator-owned layout, and that is the README's rule
// rather than an accident: internal/channel/gen.go enumerates its three
// captures and derives cross-package goldens from them, and nothing outside
// this file reads these three — they are test-owned, like a testgolden
// directory. (Joining the generator lane means a gen.go entry and an
// AVC/AAC-only derivation growing two codecs; that is internal/channel's file,
// which this change does not own.) The commands, in docs/internal/ffmpeg-references.md's
// discipline — a fixture derived from a command nobody else has is not
// reproducible (ffmpeg 9.0.1, libx265, same flags baseline as capture.ts):
//
//	ffmpeg -y -f lavfi -i "testsrc2=size=1280x720:rate=25:duration=6" \
//	  -c:v libx265 -preset veryfast -pix_fmt yuv420p \
//	  -b:v 800k -maxrate 800k -bufsize 1600k \
//	  -x265-params "keyint=50:min-keyint=50:scenecut=0:bframes=3:b-adapt=2:open-gop=0:repeat-headers=1:info=0" \
//	  -f mpegts -muxrate 1200k -pcr_period 20 -pat_period 0.1 \
//	  -mpegts_flags +resend_headers -streamid 0:0x100 \
//	  -t 6 internal/demux/testdata/capture-hevc.ts
//
//	ffmpeg -y -f lavfi -i "sine=frequency=1000:sample_rate=48000:duration=6" \
//	  -c:a ac3 -b:a 192k -ac 2 -ar 48000 \
//	  -f mpegts -pcr_period 20 -pat_period 0.1 -mpegts_flags +resend_headers \
//	  -streamid 0:0x101 -t 6 internal/demux/testdata/capture-ac3.ts
//
//	ffmpeg -y -f lavfi -i "sine=frequency=1000:sample_rate=48000:duration=6" \
//	  -c:a eac3 -b:a 384k -ac 6 -ar 48000 \
//	  -f mpegts -pcr_period 20 -pat_period 0.1 -mpegts_flags +resend_headers \
//	  -streamid 0:0x101 -t 6 internal/demux/testdata/capture-eac3.ts
//
// keyint=50 at 25 fps is the same 2 s closed-GOP encoder contract capture.ts
// keeps (TIME-1, PKG-6); bframes=3 keeps composition offsets in the HEVC path
// from day one rather than repeating the `-bf 0` blind spot the reordered AVC
// capture exists to document; open-gop=0 makes every boundary an IDR, so the
// IRAP cadence below is exact rather than a property of where a CRA fell.

const (
	hevcCapturePath = "testdata/capture-hevc.ts"
	ac3CapturePath  = "testdata/capture-ac3.ts"
	eac3CapturePath = "testdata/capture-eac3.ts"
)

// codecCaptureEpoch is the wall clock the replays arrive on: a grid boundary,
// so anchoring is exercised without being what these tests are about — the
// same choice internal/packager's fixtures make.
var codecCaptureEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

// Fixture claim: hevc-video.
func TestTheHEVCCaptureKeepsIRAPAlignmentThroughDemuxAndPackaging(t *testing.T) {
	units := demuxVideoOnly(t, hevcCapturePath)

	// 6 s at 25 fps, counted by ffprobe over the same capture.
	if len(units) != 150 {
		t.Fatalf("the capture demuxed into %d access units, want ffprobe's 150", len(units))
	}

	// keyint=50, open-gop=0: an IDR at decode positions 0, 50 and 100 and
	// nowhere else. This is the cadence the grid's boundaries stand on.
	for i, unit := range units {
		if want := i%50 == 0; unit.RandomAccess != want {
			t.Fatalf("unit %d has RandomAccess %t, want %t — the IRAP cadence is the encoder contract",
				i, unit.RandomAccess, want)
		}
	}

	// bframes=3: the capture reorders (ffprobe: 96 B-frames), so this path
	// carries composition offsets from day one.
	reordered := 0
	for _, unit := range units {
		if unit.PTS != unit.DTS {
			reordered++
		}
	}
	if reordered == 0 {
		t.Fatal("no unit has PTS apart from DTS; this capture exists to keep the HEVC path reordered")
	}

	sets := units[0].ParamSets
	if sets == nil || sets.Codec != api.CodecHEVC || len(sets.Records) != 3 {
		t.Fatalf("the first unit opened epoch %+v, want an hevc one with VPS, SPS and PPS", sets)
	}

	// The manifest-facing descriptions, against ffprobe's independent reading
	// of the same capture: Main profile, level 93, 1280x720.
	codec, err := paramsets.VideoCodecString(*sets)
	if err != nil {
		t.Fatalf("the codec string: %v", err)
	}
	if codec != "hvc1.1.6.L93.90" {
		t.Errorf("the codec string is %q, want hvc1.1.6.L93.90", codec)
	}
	width, height, err := paramsets.VideoDimensions(*sets)
	if err != nil {
		t.Fatalf("the dimensions: %v", err)
	}
	if width != 1280 || height != 720 {
		t.Errorf("the dimensions are %dx%d, want 1280x720", width, height)
	}

	// Through the real anchoring stage and the real packager, exactly the way
	// the AVC captures travel: the fragmenter is codec-agnostic, so what this
	// proves is that nothing on the way flinched at three record kinds or an
	// IRAP flag — and the golden pins the bytes.
	written, first := packageVideoUnits(t, units)
	segment, complete := written.segment(videoTrack, first)
	if !complete {
		t.Fatalf("segment %d was never completed", first)
	}
	testgolden.Assert(t, "hevc-video-segment", segment)

	parsed, err := mp4.DecodeFile(bytes.NewReader(segment))
	if err != nil {
		t.Fatalf("re-parsing the packaged segment: %v", err)
	}
	opening := parsed.Segments[0].Fragments[0].Moof.Traf.Trun.Samples[0]
	if opening.Flags != mp4.SyncSampleFlags {
		t.Errorf("the segment opens on flags %08x, want a sync sample — a segment starts on an IRAP (TIME-1)",
			opening.Flags)
	}
}

// Fixture claim: ac3-audio.
func TestTheAC3CaptureCarriesDolbyAudioEndToEnd(t *testing.T) {
	units := demuxAudioOnly(t, ac3CapturePath)

	// ffprobe counts 188 packets — one per syncframe — over the same capture.
	if len(units) != 188 {
		t.Fatalf("the capture demuxed into %d access units, want ffprobe's 188", len(units))
	}
	for i, unit := range units {
		// Unlike every AAC fixture, the sample keeps its transport framing: an
		// AC-3 sample is the whole syncframe (ETSI TS 102 366 Annex F). 768
		// bytes is 192 kbps at 48 kHz, always.
		if len(unit.Payload) != 768 || unit.Payload[0] != 0x0B || unit.Payload[1] != 0x77 {
			t.Fatalf("unit %d is %d bytes; a sample is the complete 768-byte syncframe", i, len(unit.Payload))
		}
		if !unit.RandomAccess {
			t.Fatalf("unit %d is not a random-access point, but every syncframe is", i)
		}
		if i > 0 {
			// 1536 samples at 48 kHz is 2880 ticks of the 90 kHz clock, exactly.
			if step := unit.PTS - units[i-1].PTS; step != 2880 {
				t.Fatalf("the step into unit %d is %d ticks, want exactly 2880", i, step)
			}
		}
	}

	sets := units[0].ParamSets
	if sets == nil || sets.Codec != api.CodecAC3 {
		t.Fatalf("the first unit opened epoch %+v, want an ac3 one", sets)
	}

	initBytes, err := packager.InitSegment(packager.TrackSpec{
		ID: audioTrack, Kind: paramsets.KindAudio, Timescale: 48000, ParamSets: *sets,
	})
	if err != nil {
		t.Fatalf("packaging the AC-3 init: %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(initBytes))
	if err != nil {
		t.Fatalf("reading the packaged init: %v", err)
	}
	stsd := parsed.Init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if stsd.AC3 == nil || stsd.AC3.Dac3 == nil {
		t.Fatal("the packaged init has no ac-3 sample entry with a dac3 child")
	}
	if stsd.AC3.ChannelCount != 2 || stsd.AC3.SampleRate != 48000 {
		t.Errorf("the ac-3 entry says %d channels at %d Hz, want ffprobe's stereo 48000",
			stsd.AC3.ChannelCount, stsd.AC3.SampleRate)
	}

	codec, rate, channels, err := paramsets.AudioCodecString(*sets)
	if err != nil {
		t.Fatalf("the codec string: %v", err)
	}
	if codec != "ac-3" || rate != 48000 || channels != 2 {
		t.Errorf("the audio description is (%q, %d, %d), want (ac-3, 48000, 2)", codec, rate, channels)
	}
	assertDolbyMediaSegment(t, packageDolbyUnits(t, units, *sets), 768)
}

// Fixture claim: eac3-multichannel-audio.
func TestTheEAC3CaptureCarriesMultichannelAudioEndToEnd(t *testing.T) {
	units := demuxAudioOnly(t, eac3CapturePath)

	if len(units) != 188 {
		t.Fatalf("the capture demuxed into %d access units, want ffprobe's 188", len(units))
	}
	for i, unit := range units {
		// 1536 bytes is 384 kbps over six 256-sample blocks at 48 kHz.
		if len(unit.Payload) != 1536 || unit.Payload[0] != 0x0B || unit.Payload[1] != 0x77 {
			t.Fatalf("unit %d is %d bytes; a sample is the complete 1536-byte syncframe", i, len(unit.Payload))
		}
	}

	sets := units[0].ParamSets
	if sets == nil || sets.Codec != api.CodecEAC3 {
		t.Fatalf("the first unit opened epoch %+v, want an eac3 one", sets)
	}

	initBytes, err := packager.InitSegment(packager.TrackSpec{
		ID: audioTrack, Kind: paramsets.KindAudio, Timescale: 48000, ParamSets: *sets,
	})
	if err != nil {
		t.Fatalf("packaging the E-AC-3 init: %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(initBytes))
	if err != nil {
		t.Fatalf("reading the packaged init: %v", err)
	}
	stsd := parsed.Init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if stsd.EC3 == nil || stsd.EC3.Dec3 == nil {
		t.Fatal("the packaged init has no ec-3 sample entry with a dec3 child")
	}
	// ffprobe reads the capture as 5.1(side): six channels including the LFE —
	// a channel count no AAC fixture in this tree ever produced.
	if stsd.EC3.ChannelCount != 6 {
		t.Errorf("the ec-3 entry says %d channels, want ffprobe's 6", stsd.EC3.ChannelCount)
	}
	if stsd.EC3.Dec3.DataRate != 384 {
		t.Errorf("the dec3 says %d kbps, want the encode's 384", stsd.EC3.Dec3.DataRate)
	}

	codec, rate, channels, err := paramsets.AudioCodecString(*sets)
	if err != nil {
		t.Fatalf("the codec string: %v", err)
	}
	if codec != "ec-3" || rate != 48000 || channels != 6 {
		t.Errorf("the audio description is (%q, %d, %d), want (ec-3, 48000, 6)", codec, rate, channels)
	}
	assertDolbyMediaSegment(t, packageDolbyUnits(t, units, *sets), 1536)
}

// demuxVideoOnly replays a single-video-stream capture through a session, then
// restates each unit's arrival from its decode time the way gen.go's fixtures
// do: the capture was written without -re, so the honest arrival instants are
// the timeline's own, paced from the chosen epoch.
func demuxVideoOnly(t *testing.T, path string) []api.MediaUnit {
	t.Helper()
	return demuxOneTrack(t, path, TrackBinding{ID: videoTrack, Kind: KindVideo})
}

func demuxAudioOnly(t *testing.T, path string) []api.MediaUnit {
	t.Helper()
	return demuxOneTrack(t, path, TrackBinding{ID: audioTrack, Kind: KindAudio})
}

func demuxOneTrack(t *testing.T, path string, binding TrackBinding) []api.MediaUnit {
	t.Helper()

	session, err := New(Options{Input: "codec-capture", Tracks: []TrackBinding{binding}})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	var units []api.MediaUnit
	for i, pkt := range readCaptureAt(t, path) {
		if err := session.Feed(pkt, codecCaptureEpoch, &units); err != nil {
			t.Fatalf("feeding packet %d: %v", i, err)
		}
	}
	if err := session.Flush(&units); err != nil {
		t.Fatalf("flushing: %v", err)
	}
	if len(units) == 0 {
		t.Fatalf("the capture at %s produced no access units", path)
	}

	base := units[0].DTS
	for i := range units {
		units[i].ArrivalTS = codecCaptureEpoch.Add(
			time.Duration(units[i].DTS-base) * time.Second / sourceTimescale)
	}
	return units
}

// packageVideoUnits runs demuxed video units through the real anchoring stage
// and a real packager — the same path internal/packager's reordered fixture
// takes — and returns what the writer received plus the first complete segment.
func packageVideoUnits(t *testing.T, units []api.MediaUnit) (*captureWriter, int64) {
	t.Helper()

	in := make(chan api.MediaUnit)
	out, err := timing.Stage(t.Context(), in, timing.StageOptions{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		ChunkDuration:     500 * time.Millisecond,
		AvailabilityStart: timing.Epoch(),
		Tracks: map[api.TrackID]timing.Track{
			videoTrack: {Timescale: timing.VideoTimescale, Video: true},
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

	written := &captureWriter{segments: map[int64]*capturedSegment{}}
	media, err := packager.New(packager.Options{
		Writer: written,
		Tracks: []packager.TrackSpec{{
			ID: videoTrack, Kind: paramsets.KindVideo,
			Timescale: timing.VideoTimescale, ParamSets: *units[0].ParamSets,
		}},
		Clock: captureClock{at: codecCaptureEpoch},
	})
	if err != nil {
		t.Fatalf("packager.New: %v", err)
	}
	for unit := range out {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	first := int64(-1)
	for seg, captured := range written.segments {
		if captured.complete && (first < 0 || seg < first) {
			first = seg
		}
	}
	if first < 0 {
		t.Fatal("the capture produced no complete segment")
	}
	return written, first
}

// packageDolbyUnits places the demuxed syncframes on a real grid and writes
// them through the real fragmenter. Audio-only captures cannot drive Stage —
// an Interval anchors on a video random-access point — so this supplies the
// same anchor Stage would have published for a track in a video-led channel.
func packageDolbyUnits(t *testing.T, units []api.MediaUnit, sets api.ParamSets) []byte {
	t.Helper()

	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("building the Dolby fixture's grid: %v", err)
	}
	trackGrid, err := grid.Track(timing.AudioTimescale)
	if err != nil {
		t.Fatalf("building the Dolby fixture's audio grid: %v", err)
	}
	anchor := timing.Anchor{PTS: units[0].PTS, Timescale: sourceTimescale, At: codecCaptureEpoch}

	written := &captureWriter{segments: map[int64]*capturedSegment{}}
	media, err := packager.New(packager.Options{
		Writer: written,
		Tracks: []packager.TrackSpec{{
			ID: audioTrack, Kind: paramsets.KindAudio,
			Timescale: timing.AudioTimescale, ParamSets: sets,
		}},
		Clock: captureClock{at: codecCaptureEpoch},
	})
	if err != nil {
		t.Fatalf("building the Dolby packager: %v", err)
	}
	for _, unit := range units {
		placed := timing.GridUnit{
			Unit: unit, Grid: grid, Anchor: anchor,
			Segment: trackGrid.Segment(anchor.GridTime(grid, unit.PTS, timing.AudioTimescale)),
		}
		if err := media.Push(placed); err != nil {
			t.Fatalf("packaging a Dolby syncframe: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("closing the Dolby packager: %v", err)
	}

	first := int64(-1)
	for seg, captured := range written.segments {
		if captured.complete && (first < 0 || seg < first) {
			first = seg
		}
	}
	if first < 0 {
		t.Fatal("the Dolby capture produced no complete media segment")
	}
	segment, complete := written.segment(audioTrack, first)
	if !complete {
		t.Fatalf("Dolby segment %d was never completed", first)
	}
	return segment
}

func assertDolbyMediaSegment(t *testing.T, segment []byte, sampleSize uint32) {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(segment))
	if err != nil {
		t.Fatalf("re-parsing the packaged Dolby segment: %v", err)
	}
	if len(parsed.Segments) != 1 {
		t.Fatalf("the Dolby media parsed as %d segments, want one", len(parsed.Segments))
	}
	if len(parsed.Segments[0].Fragments) < 2 {
		t.Fatalf("the Dolby segment has %d fragments, want multiple chunks",
			len(parsed.Segments[0].Fragments))
	}

	samples := 0
	for _, fragment := range parsed.Segments[0].Fragments {
		for _, sample := range fragment.Moof.Traf.Trun.Samples {
			samples++
			if sample.Size != sampleSize || sample.Dur != 1536 {
				t.Errorf("a Dolby sample is %d bytes for %d ticks, want %d bytes for 1536 ticks",
					sample.Size, sample.Dur, sampleSize)
			}
			if sample.Flags != mp4.SyncSampleFlags {
				t.Errorf("a Dolby sample has flags %08x, want a sync sample", sample.Flags)
			}
		}
	}
	if samples == 0 {
		t.Fatal("the Dolby media segment carries no samples")
	}
	if !bytes.Contains(segment, []byte{0x0B, 0x77}) {
		t.Error("the Dolby media segment carries no complete syncframe syncword")
	}
}

// captureWriter is the minimal api.OutputWriter these replays write through —
// bytes per segment plus a completion bit, the same recording shape
// internal/packager's tests use, cut down to the two methods this file drives.
type captureWriter struct {
	segments map[int64]*capturedSegment
}

type capturedSegment struct {
	body     bytes.Buffer
	complete bool
}

func (w *captureWriter) WriteInit(api.TrackID, int, []byte) error { return nil }

func (w *captureWriter) BeginSegment(_ api.TrackID, seg int64) (api.SegmentWriter, error) {
	captured := &capturedSegment{}
	w.segments[seg] = captured
	return captured, nil
}

func (w *captureWriter) StartInterval(api.IntervalBoundary) error { return nil }
func (w *captureWriter) RemoveSegment(api.TrackID, int64) error {
	return nil
}

func (w *captureWriter) Manifest(api.Protocol, int64) ([]byte, string, error) {
	return nil, "", nil
}
func (w *captureWriter) Close() error { return nil }

func (w *captureWriter) segment(_ api.TrackID, seg int64) ([]byte, bool) {
	captured, held := w.segments[seg]
	if !held {
		return nil, false
	}
	return captured.body.Bytes(), captured.complete
}

func (s *capturedSegment) Append(chunk []byte) error {
	_, err := s.body.Write(chunk)
	return err
}

func (s *capturedSegment) Complete() error {
	s.complete = true
	return nil
}

// captureClock is the frozen clock the replay runs on, so a completion instant
// is the test's rather than however long the test took.
type captureClock struct{ at time.Time }

func (c captureClock) Now() time.Time                  { return c.at }
func (c captureClock) Since(t time.Time) time.Duration { return c.at.Sub(t) }
