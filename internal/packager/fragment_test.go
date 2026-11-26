package packager

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

// TestTheAudioInitDescribesTheChannelsTheStreamActuallyHas is a regression test
// with a manual verification behind it: Safari stalled on a ladder whose audio leg
// was mono, because every audio init this packager wrote claimed stereo.
//
// mp4ff's SetAACDescriptor hardcodes ChannelConfiguration: 2 and re-encodes the
// AudioSpecificConfig from an object type and a rate, so the channel count never
// reached the boxes. Every fixture in this tree is 48 kHz stereo — the committed
// capture is `-ac 2 -ar 48000` and testASC is stereo — so at stereo the hardcoded
// value is accidentally right and no golden could see it. The mono case is the
// whole test.
func TestTheAudioInitDescribesTheChannelsTheStreamActuallyHas(t *testing.T) {
	for _, channels := range []byte{1, 2, 6} {
		spec := audioSpec()
		spec.ParamSets.Records = [][]byte{ascWithChannels(t, channels)}

		init := mustInit(t, spec)
		stsd := init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd
		if stsd.Mp4a == nil {
			t.Fatalf("%d channels: the audio sample entry is not an mp4a one", channels)
		}
		if got := stsd.Mp4a.ChannelCount; got != uint16(channels) {
			t.Errorf("the mp4a sample entry declares %d channels, want %d", got, channels)
		}
		// The esds has to agree with the sample entry, because a decoder configures
		// itself from the AudioSpecificConfig and not from the box around it.
		if stsd.Mp4a.Esds == nil {
			t.Fatalf("%d channels: the mp4a carries no esds, so no decoder can configure itself", channels)
		}
		config, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(stsd.Mp4a.Esds.DecConfigDescriptor.DecSpecificInfo.DecConfig))
		if err != nil {
			t.Fatalf("%d channels: decoding the esds AudioSpecificConfig: %v", channels, err)
		}
		if got := config.ChannelConfiguration; got != channels {
			t.Errorf("the esds AudioSpecificConfig declares %d channels, want %d", got, channels)
		}
	}
}

// TestTheInitAcrossAReconfigurationDescribesTheNewResolution is the boundary
// artifact, and it is a golden so that the conformance lane reads it too.
//
// A reconfiguration changes exactly one kind of byte: the init. The media segments
// either side of the boundary are the same moof-and-mdat shape — what makes the
// second Configuration a different stream is that its init declares a different
// picture. So the thing an independent reader has to agree about is this file, and
// until it existed `make oracle-check` read one 480x270 init and called the lane
// covered.
//
// The reading below is deliberately of three places, because the resolution is
// written three times and mp4ff derives all three from the SPS: tkhd's display
// size, the visual sample entry's coded size, and the avcC's copy of the SPS
// itself. A packager that updated the avcC and left the sample entry behind would
// hand a player an init that contradicts its own parameter sets, and the golden
// alone could not say which of the two was wrong.
func TestTheInitAcrossAReconfigurationDescribesTheNewResolution(t *testing.T) {
	before := mustInit(t, videoSpec())
	if got, want := visualSize(t, before), [2]uint16{480, 270}; got != want {
		t.Fatalf("the fixture's own init is %dx%d, want %dx%d — the rest of this test reads against it",
			got[0], got[1], want[0], want[1])
	}

	spec := videoSpec()
	spec.ParamSets = api.ParamSets{
		Codec:   api.CodecAVC,
		Records: [][]byte{reconfiguredSPS, testPPS},
	}

	data, err := InitSegment(spec)
	if err != nil {
		t.Fatalf("the init after a reconfiguration: %v", err)
	}
	testgolden.Assert(t, "video-init-reconfigured", data)

	after := mustInit(t, spec)
	if got, want := visualSize(t, after), [2]uint16{1920, 1080}; got != want {
		t.Errorf("the reconfigured avc1 sample entry is %dx%d, want %dx%d",
			got[0], got[1], want[0], want[1])
	}
	// tkhd is a Fixed32, so the display size is the top 16 bits.
	trak := after.Moov.Traks[0]
	if got, want := uint32(trak.Tkhd.Width)>>16, uint32(1920); got != want {
		t.Errorf("the reconfigured tkhd declares a display width of %d, want %d", got, want)
	}
	if got, want := uint32(trak.Tkhd.Height)>>16, uint32(1080); got != want {
		t.Errorf("the reconfigured tkhd declares a display height of %d, want %d", got, want)
	}

	// The avcC has to carry the new SPS verbatim: PKG-1 is out-of-band-only
	// carriage, so this record is the only place a decoder can read the new
	// picture from.
	avcC := after.Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AvcX.AvcC
	if len(avcC.SPSnalus) != 1 || !bytes.Equal(avcC.SPSnalus[0], reconfiguredSPS) {
		t.Error("the reconfigured avcC does not carry the new SPS")
	}

	// A level that did not move would mean the ladder advertised the same
	// RFC 6381 codecs string across a boundary that changed the picture.
	codec, err := paramsets.VideoCodecString(spec.ParamSets)
	if err != nil {
		t.Fatalf("the reconfigured codec string: %v", err)
	}
	if want := "avc1.640028"; !strings.EqualFold(codec, want) {
		t.Errorf("the reconfigured codec string is %s, want %s", codec, want)
	}

	// And the whole file must differ, or the golden pair proves nothing.
	beforeBytes, err := InitSegment(videoSpec())
	if err != nil {
		t.Fatalf("re-encoding the fixture's init: %v", err)
	}
	if bytes.Equal(beforeBytes, data) {
		t.Error("the init either side of a reconfiguration is byte-identical")
	}
}

// reconfiguredSPS is a real 1920x1080 High profile SPS at level 4.0 — the same
// bytes internal/channel's reconfiguration fixture restates mid-stream, copied
// rather than imported because each package in this tree keeps its own literal
// fixture bytes.
var reconfiguredSPS = []byte{
	0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0xc0,
	0x44, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xc8, 0x3c,
	0x60, 0xc6, 0x58,
}

// visualSize is the coded picture size the avc1 sample entry declares.
func visualSize(t *testing.T, init *mp4.InitSegment) [2]uint16 {
	t.Helper()
	stsd := init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if stsd.AvcX == nil {
		t.Fatal("the video sample entry is not an AVC one")
	}
	return [2]uint16{stsd.AvcX.Width, stsd.AvcX.Height}
}

// TestASamplingFrequencyTooLargeForTheBoxIsRefused guards the one conversion in
// describeAudio that could silently describe a different stream: the sample entry's
// rate field is 16 bits and the ADTS table reaches 96 kHz.
func TestASamplingFrequencyTooLargeForTheBoxIsRefused(t *testing.T) {
	var out bytes.Buffer
	config := aac.AudioSpecificConfig{
		ObjectType:           aac.AAClc,
		ChannelConfiguration: 2,
		SamplingFrequency:    96000,
	}
	if err := config.Encode(&out); err != nil {
		t.Fatalf("encoding a 96 kHz AudioSpecificConfig: %v", err)
	}
	spec := audioSpec()
	spec.ParamSets.Records = [][]byte{out.Bytes()}

	if _, err := InitSegment(spec); err == nil {
		t.Fatal("a 96 kHz track was truncated into an mp4a sample entry rather than refused")
	}
}

// ascWithChannels builds an AAC-LC AudioSpecificConfig that differs from testASC in
// the channel count alone.
func ascWithChannels(t *testing.T, channels byte) []byte {
	t.Helper()

	var out bytes.Buffer
	config := aac.AudioSpecificConfig{
		ObjectType:           aac.AAClc,
		ChannelConfiguration: channels,
		SamplingFrequency:    48000,
	}
	if err := config.Encode(&out); err != nil {
		t.Fatalf("encoding an AudioSpecificConfig for %d channels: %v", channels, err)
	}
	return out.Bytes()
}

// TestA441kHzTrackIsDescribedAt44100AndCountedIn48000 is TIME-4's 44.1 kHz note on
// the packager: the track is accepted and not resampled, so its sample entry and
// its esds state 44100, while its mdhd and its decode times count in 48000, the
// timescale every audio track is written in. One 1024-sample frame is then about
// 1114.6 ticks, which no sample can carry, so each lasts 1114 or 1115
// (ADR-0002, "44.1 kHz AAC steps 1114 or 1115 ticks"). A sample entry that said
// 48000 would tell a player to play the samples about 9% fast.
func TestA441kHzTrackIsDescribedAt44100AndCountedIn48000(t *testing.T) {
	spec := audioSpec()
	spec.ParamSets.Records = [][]byte{ascAt44100(t)}

	init := mustInit(t, spec)
	trak := init.Moov.Traks[0]
	if got, want := trak.Mdia.Mdhd.Timescale, uint32(timing.AudioTimescale); got != want {
		t.Errorf("the 44.1 kHz track's mdhd counts in %d, want TIME-4's %d", got, want)
	}
	mp4a := trak.Mdia.Minf.Stbl.Stsd.Mp4a
	if mp4a == nil {
		t.Fatal("the 44.1 kHz track's sample entry is not an mp4a one")
	}
	if got := mp4a.SampleRate; got != 44100 {
		t.Errorf("the mp4a sample entry states %d Hz for a 44.1 kHz track, want 44100: "+
			"the track is not resampled", got)
	}
	if mp4a.Esds == nil {
		t.Fatal("the mp4a carries no esds, so no decoder can configure itself")
	}
	config, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(mp4a.Esds.DecConfigDescriptor.DecSpecificInfo.DecConfig))
	if err != nil {
		t.Fatalf("decoding the esds AudioSpecificConfig: %v", err)
	}
	if config.SamplingFrequency != 44100 {
		t.Errorf("the esds AudioSpecificConfig states %d Hz, want 44100", config.SamplingFrequency)
	}

	grid := fixtureGrid(t)
	audio, err := grid.Track(timing.AudioTimescale)
	if err != nil {
		t.Fatalf("the audio track's grid: %v", err)
	}
	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: packagerEpoch}
	written := newRecordingWriter()
	media, err := New(Options{
		Writer: written,
		Tracks: []TrackSpec{spec},
		Clock:  frozenClock{at: packagerEpoch},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// A little over five seconds of 44.1 kHz frames, stamped in the demux's 90 kHz
	// clock the way a transport stream carries them: 1024 samples is 2089.8 ticks
	// of 90000, floored, so the 48000 decode times inherit no whole step either.
	const frames = 230
	for frame := range int64(frames) {
		pts := frame * 1024 * timing.MPEG2TSTimescale / 44100
		unit := timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      spec.ID,
				Payload:      payload(0x01, 96+int(frame%8)),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    anchor.At.Add(time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
				RandomAccess: true,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: audio.Segment(anchor.GridTime(grid, pts, timing.AudioTimescale)),
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push, frame %d: %v", frame, err)
		}
	}

	durations := map[uint32]int{}
	for seg := firstSegment; seg < firstSegment+2; seg++ {
		body, complete := written.segment(spec.ID, seg)
		if !complete {
			t.Fatalf("the 44.1 kHz track's segment %d was never completed", seg)
		}
		for _, fragment := range mustParseSegment(t, body).Segments[0].Fragments {
			for _, sample := range fragment.Moof.Traf.Trun.Samples {
				durations[sample.Dur]++
			}
		}
	}
	for duration, count := range durations {
		if duration != 1114 && duration != 1115 {
			t.Errorf("%d samples last %d ticks of 48000; a 44.1 kHz frame is about 1114.6, "+
				"so each lasts 1114 or 1115", count, duration)
		}
	}
	if durations[1114] == 0 || durations[1115] == 0 {
		t.Errorf("the samples' durations are %v; a frame of about 1114.6 ticks steps by both "+
			"1114 and 1115, and one alone is a whole-number frame the track does not have", durations)
	}
}

// ascAt44100 is an AAC-LC AudioSpecificConfig for 44.1 kHz stereo: testASC at
// the one rate TIME-4 accepts beside TIME-2's own.
func ascAt44100(t *testing.T) []byte {
	t.Helper()

	var out bytes.Buffer
	config := aac.AudioSpecificConfig{
		ObjectType:           aac.AAClc,
		ChannelConfiguration: 2,
		SamplingFrequency:    44100,
	}
	if err := config.Encode(&out); err != nil {
		t.Fatalf("encoding a 44.1 kHz AudioSpecificConfig: %v", err)
	}
	return out.Bytes()
}

// TestACodecThatIsDetectedButNotPackagedIsRefusedByName is DEMUX-2's posture: the
// stream-type table is broader than what M1 packages, so an AV1 track reaching the
// packager is reported rather than approximated. AV1 is the specimen now that
// HEVC is packaged — it is detected and named upstream and stays unpackaged per
// ADR-0014 (P2/best-effort, out of M1's scope).
func TestACodecThatIsDetectedButNotPackagedIsRefusedByName(t *testing.T) {
	spec := videoSpec()
	spec.ParamSets.Codec = api.CodecAV1

	_, err := InitSegment(spec)
	if err == nil {
		t.Fatal("an AV1 track was given a video init")
	}
	if !strings.Contains(err.Error(), "av1") {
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

// TestAPositionIsNumberedTheSameWhateverThePackagerHasWrittenBefore is the
// two-node property PKG-15 and HA-8 want, measured on one node by giving the
// second packager a different past instead of a different host.
//
// The fragment sequence number was a running counter, so the same position
// packaged by a fragmenter that had already written two segments carried
// different bytes from one packaged by a fragmenter that had written none —
// four bytes per fragment, in a field nothing else in the segment depends on,
// which is why it survived every golden in this tree. Everything else the two
// runs compute is already a function of the grid: the tfdt, the durations, the
// composition offsets, the payloads. This asserts the whole segment is.
func TestAPositionIsNumberedTheSameWhateverThePackagerHasWrittenBefore(t *testing.T) {
	warm := packageFixture(t)

	from := firstSegment + 2
	cold := newRecordingWriter()
	media := mustPackager(t, cold, nil)
	for _, unit := range fixtureUnits() {
		if unit.Segment < from {
			continue
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	for _, track := range []api.TrackID{"v720", "a-main"} {
		for seg := from; seg < firstSegment+wholeSegments; seg++ {
			after, complete := warm.segment(track, seg)
			if !complete {
				t.Fatalf("%s segment %d never completed on the run that starts before it", track, seg)
			}
			first, complete := cold.segment(track, seg)
			if !complete {
				t.Fatalf("%s segment %d never completed on the run that starts at it", track, seg)
			}
			if !bytes.Equal(after, first) {
				t.Errorf("%s segment %d: %d bytes packaged after two segments, %d packaged as the first, "+
					"and they differ — the position's bytes depend on the packager's uptime (PKG-15, HA-8)",
					track, seg, len(after), len(first))
			}
		}
	}
}

// TestASegmentsFragmentsAreNumberedInOrderWithinIt is the chunked half of the
// same derivation, and the half a grid-position-only number would get wrong: a
// segment is many fragments, so the position fixes where a segment's numbers
// start and the fragment index has to carry the rest.
//
// Both directions are asserted, because each one alone has a wrong answer that
// satisfies it. Numbering every fragment of a position alike is monotonic across
// positions; restarting the count inside each position is monotonic within one.
func TestASegmentsFragmentsAreNumberedInOrderWithinIt(t *testing.T) {
	written := packageFixture(t)

	for _, track := range []api.TrackID{"v720", "a-main"} {
		previous := uint32(0)
		for seg := firstSegment; seg < firstSegment+wholeSegments; seg++ {
			bytesWritten, complete := written.segment(track, seg)
			if !complete {
				t.Fatalf("%s segment %d never completed", track, seg)
			}
			fragments := mustParseSegment(t, bytesWritten).Segments[0].Fragments
			if len(fragments) < 2 {
				t.Fatalf("%s segment %d is %d fragment(s); this test needs a chunked one", track, seg, len(fragments))
			}

			for i, fragment := range fragments {
				got := fragment.Moof.Mfhd.SequenceNumber
				if i > 0 && got != previous+1 {
					t.Errorf("%s segment %d fragment %d is numbered %d, want %d — the numbers inside "+
						"a position must step by one (PKG-2)", track, seg, i, got, previous+1)
				}
				if i == 0 && seg > firstSegment && got <= previous {
					t.Errorf("%s segment %d opens at %d, which the previous position had already "+
						"reached (%d) — a position's numbers reach into the next one", track, seg, got, previous)
				}
				previous = got
			}
		}
	}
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

// TestASampleOutsideItsSegmentIsRefusedByName turns TIME-1 from a comment into a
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
	if !strings.Contains(err.Error(), "TIME-1") {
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
		Kind:      paramsets.KindVideo,
		Timescale: timing.VideoTimescale,
		ParamSets: api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{testSPS, testPPS}},
	}
}

func audioSpec() TrackSpec {
	return TrackSpec{
		ID:        "a-main",
		Kind:      paramsets.KindAudio,
		Timescale: timing.AudioTimescale,
		ParamSets: api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{testASC}},
	}
}

// testSPS and testPPS are a real AVC High profile parameter set pair, carried as
// bytes because that is how they travel everywhere else in this system.
var (
	testSPS = []byte{
		0x67, 0x64, 0x00, 0x15, 0xac, 0xd9, 0x41, 0xe0, 0x8f, 0xeb, 0x01, 0x10,
		0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x62,
		0xd9, 0x60,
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
	return fixtureUnitsOn(grid, timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: packagerEpoch})
}

// fixtureUnitsOn is fixtureUnits placed on another grid by another anchor.
func fixtureUnitsOn(grid timing.Grid, anchor timing.Anchor) []timing.GridUnit {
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
				ArrivalTS:    anchor.At.Add(time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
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
				ArrivalTS:    anchor.At.Add(time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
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

	// missing is every span RecordMissing was asked to keep.
	missing []api.SegmentsMissing

	// concealed is every position RecordConcealed was asked to keep.
	concealed []api.SegmentConcealed

	// advances is every call that moves a track's packaged-through watermark in
	// the real writer — an Append or a Complete — in the order the packager made
	// them. internal/output's segmentWriter advances on both, so this double
	// records both, and a test about which of two tracks is advertised first can
	// be written against the writer rather than against a live run.
	advances []advance
}

// advance is one watermark-moving call: which track, and which grid position.
type advance struct {
	track api.TrackID
	seg   int64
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

var (
	_ api.OutputWriter = (*recordingWriter)(nil)
	_ MissingRecorder  = (*recordingWriter)(nil)
	_ ConcealRecorder  = (*recordingWriter)(nil)
)

// RecordMissing keeps every span CheckDeadlines reported, in the order it fired
// — the same double as the writer's, because *output.Writer is the one
// concrete type that satisfies both api.OutputWriter and MissingRecorder in
// the real tree.
func (w *recordingWriter) RecordMissing(event api.SegmentsMissing) error {
	w.missing = append(w.missing, event)
	return nil
}

// RecordConcealed keeps every position GEN-8 completed short, for the same
// reason and on the same double: *output.Writer satisfies both recorders.
func (w *recordingWriter) RecordConcealed(event api.SegmentConcealed) error {
	w.concealed = append(w.concealed, event)
	return nil
}

// concealedOn lists what was recorded for one track, in the order it was
// recorded.
func (w *recordingWriter) concealedOn(track api.TrackID) []api.SegmentConcealed {
	var out []api.SegmentConcealed
	for _, event := range w.concealed {
		if event.Track == track {
			out = append(out, event)
		}
	}
	return out
}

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

func (w *recordingWriter) StartInterval(api.IntervalBoundary) error { return nil }
func (w *recordingWriter) RemoveSegment(api.TrackID, int64) error   { return nil }
func (w *recordingWriter) Close() error                             { return nil }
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
	s.writer.advances = append(s.writer.advances, advance{track: s.track, seg: s.seg})
	return nil
}

func (s *recordingSegmentWriter) Complete() error {
	s.recorded.complete = true
	s.writer.advances = append(s.writer.advances, advance{track: s.track, seg: s.seg})
	return nil
}

// recordingReporter keeps what the packager reported, so a test can assert on the
// SLI without a Prometheus registry in the loop.
type recordingReporter struct {
	segments []string
	instants []time.Time
	refused  []string
	missed   []string
	dropped  map[string]int

	// droppedTracks is what was dropped per track, on the one edge this stage
	// reports on (#768).
	droppedTracks map[api.TrackID]int

	// violations is every output identity a position broke (identity_test.go).
	violations []string
}

func (r *recordingReporter) OutputIdentityViolated(track api.TrackID, identity string) {
	r.violations = append(r.violations, fmt.Sprintf("%s/%s", track, identity))
}

func (r *recordingReporter) DroppedOn(edge string, track api.TrackID, n int) {
	if r.dropped == nil {
		r.dropped = map[string]int{}
		r.droppedTracks = map[api.TrackID]int{}
	}
	r.dropped[edge] += n
	r.droppedTracks[track] += n
}

func (r *recordingReporter) SegmentRefused(track api.TrackID, seg int64, _ error) {
	r.refused = append(r.refused, fmt.Sprintf("%s/%d", track, seg))
}

func (r *recordingReporter) SegmentProduced(track api.TrackID, seg int64, at time.Time) {
	r.segments = append(r.segments, fmt.Sprintf("%s/%d", track, seg))
	r.instants = append(r.instants, at)
}

func (r *recordingReporter) SegmentMissed(track api.TrackID, seg int64) {
	r.missed = append(r.missed, fmt.Sprintf("%s/%d", track, seg))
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

// --- the deadline backstop --------------------------------------------------

// TestCheckDeadlinesCompletesAStalledSegmentAndRecordsWhatFollowsIt is PKG-5:
// the only closer before this phase was the next segment's first unit, so a
// track that stalls mid-segment left it open forever. The deadline backstop
// closes it short, reports the miss, and records a span on the timeline — the
// fact EXT-X-GAP and SegmentTimeline both render from.
//
// The span begins at the position *after* the stalled one, and that is the
// assertion with teeth here. The stalled position was completed with the media
// that did arrive in it: it is in the store and the origin serves it, so a span
// covering it would be an EXT-X-GAP over bytes a client can fetch — the shape
// closeSegment's own comment records as fatal to hls.js (#21). Its deadline was
// still missed, and SegmentMissed still says so.
func TestCheckDeadlinesCompletesAStalledSegmentAndRecordsWhatFollowsIt(t *testing.T) {
	written := newRecordingWriter()
	reported := &recordingReporter{}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Report:  reported,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, unit := range fixtureUnits() {
		unit.ConfigID = 9
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	// The fixture's last video segment is open by design (the only ordinary
	// closer is the next segment's first unit, which the fixture never sends).
	openSeg := firstSegment + wholeSegments
	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	ordinaryClose := grid.InstantOf(videoGrid.PresentationStart(openSeg+1), timing.VideoTimescale)

	if err := media.CheckDeadlines(ordinaryClose); err != nil {
		t.Fatalf("CheckDeadlines before the deadline: %v", err)
	}
	if _, complete := written.segment("v720", openSeg); complete {
		t.Fatal("the open segment completed before its own deadline")
	}
	if len(reported.missed) != 0 {
		t.Fatalf("CheckDeadlines reported a miss before the deadline: %v", reported.missed)
	}

	// Past the deadline: d·(N+1) plus ADR-0002's snap residual plus grace, which
	// is two segment durations past the ordinary close at the defaults.
	past := ordinaryClose.Add(5 * time.Second)
	if err := media.CheckDeadlines(past); err != nil {
		t.Fatalf("CheckDeadlines past the deadline: %v", err)
	}

	if _, complete := written.segment("v720", openSeg); !complete {
		t.Fatal("the stalled segment was not completed by the deadline")
	}

	foundMissed := false
	for _, m := range reported.missed {
		if m == fmt.Sprintf("v720/%d", openSeg) {
			foundMissed = true
		}
	}
	if !foundMissed {
		t.Errorf("SegmentMissed was not reported for v720/%d, saw %v", openSeg, reported.missed)
	}

	if _, complete := written.segment("v720", openSeg); !complete {
		t.Fatal("the stalled position is not in the store, so what follows is not what this test measures")
	}
	if len(written.missing) != 0 {
		t.Errorf("closing the stalled position recorded %+v; it is in the store and the origin serves "+
			"it, so nothing may call it missing", written.missing)
	}

	// Calling it again before the *next* position's own deadline must not
	// re-report anything: v720's segment is closed now, and the position
	// after it is not yet due.
	before := len(reported.missed)
	if err := media.CheckDeadlines(past.Add(500 * time.Millisecond)); err != nil {
		t.Fatalf("CheckDeadlines shortly after: %v", err)
	}
	if len(reported.missed) != before {
		t.Errorf("a call before the next position's deadline reported something new: %v", reported.missed)
	}

	// The first position with nothing in it at all is where the span belongs,
	// and it becomes due one d plus the grace after the stalled one did.
	absent := openSeg + 1
	dueForAbsent := past.Add(2 * time.Second)
	if err := media.CheckDeadlines(dueForAbsent); err != nil {
		t.Fatalf("CheckDeadlines past the next position's deadline: %v", err)
	}

	foundEvent := false
	for _, event := range written.missing {
		if event.Track == "v720" && event.From == absent && event.To == absent+1 {
			foundEvent = true
			if event.ConfigID != 9 {
				t.Errorf("the recorded span carries ConfigID %d, want 9 (the unit's own)", event.ConfigID)
			}
			if !event.Detected.Equal(dueForAbsent) {
				t.Errorf("Detected = %s, want the instant the deadline actually fired (%s)",
					event.Detected, dueForAbsent)
			}
		}
	}
	if !foundEvent {
		t.Errorf("no SegmentsMissing{Track: v720, From: %d, To: %d} was recorded; got %+v",
			absent, absent+1, written.missing)
	}
	for _, event := range written.missing {
		if event.Track == "v720" && event.From <= openSeg && openSeg < event.To {
			t.Errorf("the recorded span %+v covers position %d, which the backstop completed short "+
				"and the origin serves 200 for", event, openSeg)
		}
	}

	// But the track never actually recovers, so calling it much later must
	// keep discovering that every later position missed its deadline too —
	// PKG-5's whole point for a track that stops rather than merely stalls
	// once. SegmentMissed keeps counting per position; the timeline does not
	// grow a second row for it, because the span already opened and nothing
	// has closed it yet (ADR-0004's row budget — see
	// TestASpanDeadForManyPositionsIsOneRowUntilItCloses for the count this
	// pins).
	if err := media.CheckDeadlines(past.Add(time.Hour)); err != nil {
		t.Fatalf("CheckDeadlines an hour later: %v", err)
	}
	if len(reported.missed) <= before {
		t.Errorf("an hour of continued silence reported no further misses for v720")
	}

	v720Rows := 0
	for _, event := range written.missing {
		if event.Track == "v720" && event.From == absent {
			v720Rows++
		}
	}
	if v720Rows != 1 {
		t.Errorf("v720's still-open span is recorded as %d rows, want exactly 1 until it closes", v720Rows)
	}
}

// TestCheckDeadlinesNeverTouchesATrackThatIsStillWithinItsDeadline: calling the
// backstop must not itself become a way to close a segment early. A track that
// has not yet reached its deadline is left exactly as it was.
func TestCheckDeadlinesFiresOnlyForTheStalledTrack(t *testing.T) {
	written := newRecordingWriter()
	reported := &recordingReporter{}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Report:  reported,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Audio goes silent after its very first unit; video runs the whole fixture
	// and is still well inside its own final segment's deadline when the check
	// below fires for audio.
	audioSeen := false
	for _, unit := range fixtureUnits() {
		if unit.Unit.TrackID == "a-main" {
			if audioSeen {
				continue
			}
			audioSeen = true
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	videoBefore := written.completed("v720")
	if len(videoBefore) < wholeSegments {
		t.Fatalf("video completed %d segments before any deadline check, want at least %d",
			len(videoBefore), wholeSegments)
	}

	// Comfortably past audio's one-frame segment's deadline (packagerEpoch+6s at
	// the default grace, once ADR-0002's snap residual is allowed for) and
	// comfortably before video's final open segment's (packagerEpoch+14s) — the
	// window this test exists to find.
	at := packagerEpoch.Add(7 * time.Second)

	if err := media.CheckDeadlines(at); err != nil {
		t.Fatalf("CheckDeadlines: %v", err)
	}

	if got := written.completed("v720"); !equalInt64Slices(got, videoBefore) {
		t.Errorf("CheckDeadlines changed video's completions from %v to %v", videoBefore, got)
	}
	if _, complete := written.segment("a-main", firstSegment); !complete {
		t.Fatal("the stalled audio segment was not completed")
	}

	sawVideoMissed, sawAudioMissed := false, false
	for _, m := range reported.missed {
		if strings.HasPrefix(m, "v720/") {
			sawVideoMissed = true
		}
		if strings.HasPrefix(m, "a-main/") {
			sawAudioMissed = true
		}
	}
	if sawVideoMissed {
		t.Errorf("the healthy track was reported as missed: %v", reported.missed)
	}
	if !sawAudioMissed {
		t.Errorf("the stalled track was never reported as missed: %v", reported.missed)
	}
}

// TestCheckDeadlinesKeepsReportingATrackThatStopsEntirely is the regression
// test for the gap a live run against the real binary found: a track whose
// segment happened to be open when it died gets one deadline and one
// SegmentsMissing span, but a track that stops between segments never has
// anything open again — nothing arrives to open it — so an
// openSeg-only backstop fires exactly once and then never again, even though
// the track never comes back. Every position after that is a listed segment
// that 404s with no EXT-X-GAP and no SegmentTimeline break, which is what
// left both hls.js and dash.js retrying a dead rendition forever
// (12-manual-verification-players.md).
//
// This drives the sink's own ticker cadence directly: repeated
// CheckDeadlines calls, one segment duration apart, simulating the track
// staying dead for five more segments after the one that was open when it
// died.
func TestCheckDeadlinesKeepsReportingATrackThatStopsEntirely(t *testing.T) {
	written := newRecordingWriter()
	reported := &recordingReporter{}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Report:  reported,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, unit := range fixtureUnits() {
		unit.ConfigID = 3
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	openSeg := firstSegment + wholeSegments
	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	segmentDuration := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)
	ordinaryClose := grid.InstantOf(videoGrid.PresentationStart(openSeg+1), timing.VideoTimescale)

	// Nothing else ever arrives for v720. Poll the backstop the way the sink's
	// own ticker does — every half segment duration — for five more segment
	// durations past the point openSeg's own deadline already fired.
	const morePolls = 10                         // five segment durations at the sink's half-segment cadence
	at := ordinaryClose.Add(2 * segmentDuration) // openSeg's own deadline has fired by here
	for i := 0; i < morePolls; i++ {
		if err := media.CheckDeadlines(at); err != nil {
			t.Fatalf("CheckDeadlines poll %d at %s: %v", i, at, err)
		}
		at = at.Add(segmentDuration / 2)
	}

	// Nothing beyond openSeg was ever opened, so nothing beyond it exists in
	// the store either — a position that never opened stays absent, which is
	// $Number$'s own mechanism (ADR-0012).
	completed := written.completed("v720")
	if len(completed) == 0 || completed[len(completed)-1] != openSeg {
		t.Fatalf("v720 completed %v, want the run to end at openSeg=%d and nothing later", completed, openSeg)
	}

	// The track kept being judged overdue: SegmentMissed fired for several
	// positions after openSeg, not just for openSeg itself.
	missedBeyondOpenSeg := 0
	for _, m := range reported.missed {
		track, segText, found := strings.Cut(m, "/")
		if !found || track != "v720" {
			continue
		}
		seg, err := strconv.ParseInt(segText, 10, 64)
		if err == nil && seg > openSeg {
			missedBeyondOpenSeg++
		}
	}
	if missedBeyondOpenSeg == 0 {
		t.Fatalf("SegmentMissed never fired for v720 past openSeg=%d; the track only ever got credit for the "+
			"segment that was open when it died, not for staying dead: %v", openSeg, reported.missed)
	}

	// And it is one logical span, coalesced — a single From for v720, recorded
	// exactly once. The span is still open (the track never recovers and the
	// Configuration never closes in this test), so nothing amends it further:
	// SegmentMissed above is what proves the backstop kept discovering later
	// positions, and this is what proves the timeline never grew a second row
	// for finding them (ADR-0004's row budget: coalesce, do not enumerate).
	rows := 0
	var recorded api.SegmentsMissing
	for _, event := range written.missing {
		if event.Track != "v720" {
			continue
		}
		rows++
		recorded = event
	}
	if rows != 1 {
		t.Errorf("v720's missing span was recorded as %d rows, want exactly 1 while it stays open", rows)
	}
	if recorded.From != openSeg+1 {
		t.Errorf("the span starts at %d, want the first position with nothing in it, %d: openSeg "+
			"itself was completed short with the media that had arrived in it", recorded.From, openSeg+1)
	}
}

// TestASpanDeadForManyPositionsIsOneRowUntilItCloses pins the budget rather
// than the shape, since nothing else fails when it regresses: SegmentsMissing's
// own doc comment promises one row per outage, not one per missed number
// (ADR-0004 — "a few rows per channel per day, never per-segment"). A track
// dead across a couple of dozen positions must still be exactly one recorded
// row for as long as it stays dead.
func TestASpanDeadForManyPositionsIsOneRowUntilItCloses(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, unit := range fixtureUnits() {
		unit.ConfigID = 4
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	openSeg := firstSegment + wholeSegments
	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	segmentDuration := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)
	ordinaryClose := grid.InstantOf(videoGrid.PresentationStart(openSeg+1), timing.VideoTimescale)

	// Twenty-five more segment durations of silence, polled the way the
	// sink's own ticker does — every half segment duration.
	const positions = 25
	at := ordinaryClose.Add(2 * segmentDuration)
	for i := 0; i < positions*2; i++ {
		if err := media.CheckDeadlines(at); err != nil {
			t.Fatalf("CheckDeadlines poll %d at %s: %v", i, at, err)
		}
		at = at.Add(segmentDuration / 2)
	}

	v720Rows := 0
	for _, event := range written.missing {
		if event.Track == "v720" {
			v720Rows++
		}
	}
	if v720Rows != 1 {
		t.Errorf("v720 dead across %d positions was recorded as %d rows, want exactly 1 while it stays open",
			positions, v720Rows)
	}
}

// TestRecoveringAmendsTheSpanExactlyOnce: the track comes back after a real
// outage, and the close is one row, not a second growing series.
func TestRecoveringAmendsTheSpanExactlyOnce(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, unit := range fixtureUnits() {
		unit.ConfigID = 5
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	openSeg := firstSegment + wholeSegments
	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	segmentDuration := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)
	ordinaryClose := grid.InstantOf(videoGrid.PresentationStart(openSeg+1), timing.VideoTimescale)

	// Three more segment durations of silence before it comes back.
	at := ordinaryClose.Add(2 * segmentDuration)
	for i := 0; i < 6; i++ {
		if err := media.CheckDeadlines(at); err != nil {
			t.Fatalf("CheckDeadlines poll %d: %v", i, err)
		}
		at = at.Add(segmentDuration / 2)
	}

	// A real unit for the fourth position after openSeg — recovery. Its PTS
	// is built the same way fixtureUnits' own video frames are: frame*videoStep
	// on the 90 kHz clock, landing exactly on the grid segment it opens, the
	// way an IDR-aligned encoder's frames do.
	recovered := openSeg + 4
	frame := int64(wholeSegments+4) * 50 // 50 frames/segment at 25 fps, 2 s d
	pts := frame * videoStep
	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: packagerEpoch}
	closer := timing.GridUnit{
		Unit: api.MediaUnit{
			TrackID: "v720", PTS: pts, DTS: pts, RandomAccess: true,
			Payload: []byte{0x00}, ArrivalTS: at,
		},
		Grid:    grid,
		Anchor:  anchor,
		Segment: videoGrid.Segment(anchor.GridTime(grid, pts, timing.VideoTimescale)),
	}
	if closer.Segment != recovered {
		t.Fatalf("the fixture's recovering unit landed on segment %d, want %d", closer.Segment, recovered)
	}
	closer.ConfigID = 5
	if err := media.Push(closer); err != nil {
		t.Fatalf("Push (recovery): %v", err)
	}

	// The span closes when the recovering segment *completes*, not when its
	// first unit arrives — a unit that has only been accepted for writing can
	// still be refused, and a close on the attempt is what left a refused
	// segment listed, absent and unmarked (see
	// TestARefusedSegmentStaysInsideTheMissingSpan). So one more unit, in the
	// segment after it, to close it the ordinary way. The recorded extent is
	// unchanged by this: it is still [openSeg, recovered).
	frame = int64(wholeSegments+5) * 50
	pts = frame * videoStep
	next := timing.GridUnit{
		Unit: api.MediaUnit{
			TrackID: "v720", PTS: pts, DTS: pts, RandomAccess: true,
			Payload: []byte{0x00}, ArrivalTS: at.Add(segmentDuration),
		},
		Grid:    grid,
		Anchor:  anchor,
		Segment: videoGrid.Segment(anchor.GridTime(grid, pts, timing.VideoTimescale)),
	}
	if next.Segment != recovered+1 {
		t.Fatalf("the fixture's closing unit landed on segment %d, want %d", next.Segment, recovered+1)
	}
	next.ConfigID = 5
	if err := media.Push(next); err != nil {
		t.Fatalf("Push (completing the recovering segment): %v", err)
	}

	var rows []api.SegmentsMissing
	for _, event := range written.missing {
		if event.Track == "v720" {
			rows = append(rows, event)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("v720's outage was recorded as %d rows, want exactly 2 (open, then close): %+v", len(rows), rows)
	}
	// openSeg+1 and not openSeg: the backstop completed openSeg short with the
	// media it held, so the span begins at the first position that has nothing.
	if rows[0].From != openSeg+1 || rows[1].From != openSeg+1 {
		t.Errorf("the open and close rows want From=%d and are %+v", openSeg+1, rows)
	}
	if rows[1].To != recovered {
		t.Errorf("the close row's To is %d, want the recovering segment %d", rows[1].To, recovered)
	}
}

// TestTheConfigurationEndingAmendsAStillOpenSpanOnce: a Configuration that
// ends while a track is still dead has no recovery to bound the span
// against, so Close is what gets the final amendment instead — still exactly
// one more row, not zero and not a third growing series.
func TestTheConfigurationEndingAmendsAStillOpenSpanOnce(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, unit := range fixtureUnits() {
		unit.ConfigID = 6
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	openSeg := firstSegment + wholeSegments
	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	segmentDuration := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)
	ordinaryClose := grid.InstantOf(videoGrid.PresentationStart(openSeg+1), timing.VideoTimescale)

	at := ordinaryClose.Add(2 * segmentDuration)
	for i := 0; i < 6; i++ {
		if err := media.CheckDeadlines(at); err != nil {
			t.Fatalf("CheckDeadlines poll %d: %v", i, err)
		}
		at = at.Add(segmentDuration / 2)
	}

	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var rows []api.SegmentsMissing
	for _, event := range written.missing {
		if event.Track == "v720" {
			rows = append(rows, event)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("v720's outage was recorded as %d rows across the Configuration's end, want exactly 2: %+v",
			len(rows), rows)
	}
	if rows[1].To <= rows[0].To {
		t.Errorf("Close's amendment did not extend the span: %+v", rows)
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

// TestARefusedSegmentStaysInsideTheMissingSpan is the regression test for the
// defect a live encoder restart found, with the manifests measured rather than
// the events inspected: a segment the archive refuses must not be left listed,
// absent, and unmarked.
//
// The mechanism is an ordering one. openSegment used to record the missing
// span's close as soon as BeginSegment succeeded, on the reasoning that a unit
// reaching it means the track is producing again. A unit reaching it means the
// track is *attempting* again. If those bytes are then refused, the span has
// been closed at a position that is itself missing — so that position, and
// every later one until the track truly recovers, renders as an ordinary
// segment that 404s.
//
// Measured live at 84c04b0 on a single-rendition channel: three segments 404ed
// with no EXT-X-GAP, hls.js retried them and then raised a *fatal*
// networkError, and playback never resumed. The audio track of the same
// channel, which had no refusal, closed its span correctly — which is what
// identified the refusal as the trigger.
func TestARefusedSegmentStaysInsideTheMissingSpan(t *testing.T) {
	t.Parallel()

	// The third segment the fixture opens: late enough that the track is
	// established and a span can already be open when it begins.
	refusedSeg := firstSegment + 2

	written := newRecordingWriter()
	// Refused on append, not on begin. That is the whole point: BeginSegment
	// has to succeed, because it is BeginSegment that used to be read as
	// evidence of recovery.
	written.refuse = func(track api.TrackID, seg int64, op string) error {
		if track == "v720" && seg == refusedSeg && op == "append" {
			return fmt.Errorf(
				"store: replayed bytes differ from the completed segment at offset 0: %w", api.ErrUnwritable)
		}
		return nil
	}
	reported := &recordingReporter{}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Report:  reported,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	segmentDuration := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)
	// One position's deadline is d·(N+1) plus ADR-0002's snap residual plus
	// grace, both of which are one d at the defaults. Poll just past the deadline
	// of the segment before the refused one, so exactly that one position is
	// judged overdue and the span opens there.
	openSpanAt := grid.InstantOf(videoGrid.PresentationStart(refusedSeg), timing.VideoTimescale).
		Add(2 * segmentDuration).Add(time.Millisecond)

	polled := false
	for _, unit := range fixtureUnits() {
		// The poll goes in immediately before the refused segment's first unit,
		// which is the live ordering: the encoder stalled, the backstop noticed,
		// and then bytes started arriving again.
		if !polled && unit.Unit.TrackID == "v720" && unit.Segment == refusedSeg {
			if err := media.CheckDeadlines(openSpanAt); err != nil {
				t.Fatalf("CheckDeadlines: %v", err)
			}
			polled = true
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push failed the stage on a refused unit: %v", err)
		}
	}
	if !polled {
		t.Fatalf("the fixture never opened segment %d, so this test drove nothing", refusedSeg)
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The premise: the segment really was refused and really is absent.
	if got := reported.refused; len(got) != 1 || got[0] != fmt.Sprintf("v720/%d", refusedSeg) {
		t.Fatalf("reported refusals %v, want exactly [v720/%d] — the test's own premise", got, refusedSeg)
	}
	if _, complete := written.segment("v720", refusedSeg); complete {
		t.Fatalf("segment %d completed despite the refusal — the test's own premise", refusedSeg)
	}

	// And the claim: it is inside a recorded span, so a renderer marks it. The
	// union over every recorded row is what a renderer computes for a closed
	// span; for one still open it extends further, so this is a lower bound.
	covered := false
	var rows []string
	for _, event := range written.missing {
		if event.Track != "v720" {
			continue
		}
		rows = append(rows, fmt.Sprintf("[%d,%d)", event.From, event.To))
		if event.From <= refusedSeg && refusedSeg < event.To {
			covered = true
		}
	}
	if !covered {
		t.Errorf("segment %d was refused, is absent, and no recorded span covers it — it renders as an "+
			"ordinary listed segment that 404s, which is fatal to hls.js on a single-rendition channel.\n"+
			"v720's recorded spans: %v", refusedSeg, rows)
	}

	// And the span reads as *closed*, which is a second row and not a detail of
	// the log. Every renderer tells a growing span from a settled one by the row
	// count and extends the growing one to the backstop's frontier
	// (timing.MissingSegments), so this span — which opened and closed inside one
	// completion — stated once would be extended over the positions written
	// above it. Measured live as fourteen consecutive filled audio positions
	// behind an EXT-X-GAP.
	if len(rows) < 2 {
		t.Errorf("v720's span is recorded in %d row(s) (%v); a span whose extent is final needs the "+
			"second row, or a renderer extends it past the segments this completion wrote",
			len(rows), rows)
	}
}

// TestTheBackstopDoesNotRejudgeProducedPositions pins the cursor the deadline
// backstop walks. It advances on an ordinary completion, not only inside
// CheckDeadlines — and the difference is the whole of a live defect.
//
// Before this, expected was written in exactly one place: CheckDeadlines' own
// loop. So the first firing pinned it, ordinary production never moved it, and
// every later poll that found nothing open — the instant between one segment
// closing and the next opening, or the rest of a segment the archive refused —
// judged a position whose deadline had passed minutes ago. Each such poll
// marked one more position missing and advanced by one, so the cursor stayed
// exactly two behind the live edge and re-fired every d, for the life of the
// Configuration.
//
// Measured on a healthy channel with a real feed: 82 recorded spans in five
// minutes, every one exactly one position wide, every one exactly two positions
// behind the live edge, over an audio track whose every marked position
// returned a complete segment. EXT-X-GAP on segments a client can fetch is
// worse than a plain absence: HLS says a client MUST NOT load one.
//
// The drive here is the same shape in miniature. One firing plants the cursor,
// three positions then complete the ordinary way, and a second refusal makes
// the track judgeable again with nothing open. The span that opens must be the
// refused position, not the first of the three the store is holding.
func TestTheBackstopDoesNotRejudgeProducedPositions(t *testing.T) {
	t.Parallel()

	// The last position the fixture completes. Refusing it leaves nothing open
	// for the rest of its units, which is the live state a poll lands in — and
	// the two positions between the two events complete the ordinary way, so
	// the store is holding them when the second poll runs.
	refusedSeg := firstSegment + wholeSegments - 1

	written := newRecordingWriter()
	written.refuse = func(track api.TrackID, seg int64, op string) error {
		if track == "v720" && seg == refusedSeg && op == "append" {
			return fmt.Errorf(
				"store: replayed bytes differ from the completed segment at offset 0: %w", api.ErrUnwritable)
		}
		return nil
	}
	reported := &recordingReporter{}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Report:  reported,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	segmentDuration := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)
	deadlineOf := func(seg int64) time.Time {
		return grid.InstantOf(videoGrid.PresentationStart(seg+1), timing.VideoTimescale).
			Add(2 * segmentDuration).Add(time.Millisecond)
	}

	// The planting firing: a poll immediately before the second segment's first
	// unit, past the first segment's deadline. It completes that one short and
	// writes the cursor — which is the only way the cursor was ever written.
	planted, judged := false, false
	for _, unit := range fixtureUnits() {
		if !planted && unit.Unit.TrackID == "v720" && unit.Segment == firstSegment+1 {
			if err := media.CheckDeadlines(deadlineOf(firstSegment)); err != nil {
				t.Fatalf("CheckDeadlines (planting): %v", err)
			}
			planted = true
		}
		// The second poll goes in the moment the refusal has landed and before
		// the next segment's first unit reopens anything — the window in which
		// the cursor, and only the cursor, decides what is overdue.
		if planted && !judged && len(reported.refused) > 0 {
			if err := media.CheckDeadlines(deadlineOf(refusedSeg)); err != nil {
				t.Fatalf("CheckDeadlines (after the refusal): %v", err)
			}
			judged = true
		}
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if !planted || !judged {
		t.Fatalf("the drive never reached both events (planted=%v judged=%v)", planted, judged)
	}

	// The premise, twice over: the three positions between the two events are
	// in the store, complete, and the refused one is not.
	for seg := firstSegment + 1; seg < refusedSeg; seg++ {
		if _, complete := written.segment("v720", seg); !complete {
			t.Fatalf("segment %d did not complete the ordinary way — the test's own premise", seg)
		}
	}
	if got := reported.refused; len(got) != 1 || got[0] != fmt.Sprintf("v720/%d", refusedSeg) {
		t.Fatalf("reported refusals %v, want exactly [v720/%d] — the test's own premise", got, refusedSeg)
	}

	var opens []int64
	for _, row := range written.missing {
		if row.Track != "v720" {
			continue
		}
		if len(opens) == 0 || opens[len(opens)-1] != row.From {
			opens = append(opens, row.From)
		}
	}
	// One span, not two. The planting firing completed firstSegment short with
	// the media it held, so that position is in the store and the origin serves
	// it — a span there is an EXT-X-GAP over fetchable bytes (#21). The refusal
	// is the only event that leaves a position absent.
	if len(opens) != 1 {
		t.Fatalf("v720 opened %d spans (%v), want one — the refused position", len(opens), opens)
	}
	if opens[0] != refusedSeg {
		t.Errorf("the span opened at %d, want the refused position %d: positions %d..%d completed "+
			"the ordinary way and the store is holding them, so nothing may call them missing",
			opens[0], refusedSeg, firstSegment, refusedSeg-1)
	}
	for _, row := range written.missing {
		if row.Track == "v720" && row.From <= firstSegment && firstSegment < row.To {
			t.Errorf("the recorded span %+v covers position %d, which the backstop completed short "+
				"and the store holds", row, firstSegment)
		}
	}
	for _, missed := range reported.missed {
		for seg := firstSegment + 1; seg < refusedSeg; seg++ {
			if missed == fmt.Sprintf("v720/%d", seg) {
				t.Errorf("segment %d was reported missed while the store holds it complete", seg)
			}
		}
	}
}

// TestTheBackstopAllowsForTheAnchorsSnapResidual is the case every other fixture
// in this file is blind to by construction: an anchor that snapped down.
//
// ADR-0002 pins an Interval to the grid boundary *containing* its anchoring IDR's
// arrival, so the offset between a unit's grid position and the wall clock it
// arrives on is a uniform draw over [0, d), taken once at channel start and fixed
// for the Interval's whole life. fixtureUnits builds Anchor.At equal to the epoch
// its arrival stamps count from, so it draws zero — and a deadline measured from
// the grid alone therefore looked exact in this suite while giving a real channel
// only `grace − residual` of room for actual lateness.
//
// What the losing side of that draw looks like was measured live, on an unchanged
// binary and an unchanged config: 120 of 120 audio positions marked EXT-X-GAP,
// every one of them serving a complete segment, segments_missed_deadline_total at
// 392 and 351 on the two tracks, `health: ok`, `lifecycle: running` — and hls.js
// unable to start the channel at all.
//
// The feed here is healthy: every unit present, arriving 300 ms after its own grid
// instant, on an anchor that snapped down nine tenths of a segment. It is polled
// on the sink's own cadence, twice a segment. Nothing may be reported missed and
// nothing may be refused.
func TestTheBackstopAllowsForTheAnchorsSnapResidual(t *testing.T) {
	t.Parallel()

	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	segmentDuration := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)

	// Nine tenths of a segment of snap residual, and 300 ms of ordinary pipeline
	// latency on top of it. The residual is what an encoder whose IDR landed late
	// in a grid cell hands every channel that starts on it; the latency is a
	// loaded box.
	residual := segmentDuration * 9 / 10
	const latency = 300 * time.Millisecond

	written := newRecordingWriter()
	reported := &recordingReporter{}
	clk := &steppedClock{at: packagerEpoch}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   clk,
		Report:  reported,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// The sink polls the backstop every half segment duration, and the poll is
	// what makes this a test of the deadline rather than of the push path.
	poll := packagerEpoch.Add(segmentDuration / 2)
	for _, unit := range fixtureUnits() {
		arrival := unit.Unit.ArrivalTS.Add(residual).Add(latency)
		unit.Unit.ArrivalTS = arrival
		for !poll.After(arrival) {
			clk.at = poll
			if err := media.CheckDeadlines(poll); err != nil {
				t.Fatalf("CheckDeadlines at %s: %v", poll, err)
			}
			poll = poll.Add(segmentDuration / 2)
		}
		clk.at = arrival
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	// The premise: the feed really did produce, so an empty miss list is not an
	// empty run.
	if got := len(written.completed("v720")); got < wholeSegments {
		t.Fatalf("the fixture completed %d video segments, want at least %d — the test's own premise",
			got, wholeSegments)
	}

	if len(reported.missed) != 0 {
		t.Errorf("a healthy feed on an anchor that snapped down %v was reported missing %d positions: %v",
			residual, len(reported.missed), reported.missed)
	}
	if len(reported.refused) != 0 {
		t.Errorf("a healthy feed had %d segments refused: %v — the backstop completed them short and "+
			"the real bytes then contradicted what the store already held",
			len(reported.refused), reported.refused)
	}
	if len(written.missing) != 0 {
		t.Errorf("a healthy feed recorded %d missing spans: %+v", len(written.missing), written.missing)
	}
}

// TestAConfigurationEndingMidOutageSettlesThePositionsTheGraceWithheld is the
// tail of a reconfiguration, and it is a defect that could not be seen until a
// manifest spanned two Configurations.
//
// The grace exists so that a *late* segment is not called missing, and it costs
// two positions: a deadline fires at d·(N+1) plus grace plus ADR-0002's snap
// residual, which is three positions after N begins. On a live channel that
// lag is invisible, because internal/hls trims the unadjudicated head of the
// window against the packaged-through watermark and internal/dash's timeline
// stops at the same place.
//
// A Configuration that ends mid-outage has no such trim: its run is bounded
// above by the handover, which is where the next Configuration's numbering
// takes over, and every renderer now lists all of it. So the last two positions
// of the ending Configuration are advertised with nobody having ruled on them —
// a positive claim in an S run, and a bare 404 in a media playlist, which is
// what hls.js escalates to a fatal error on a rendition with no alternate.
//
// The rule that closes it is that a Configuration which is ending has no late
// segments left, so at that instant the grace is protecting nothing.
func TestAConfigurationEndingMidOutageSettlesThePositionsTheGraceWithheld(t *testing.T) {
	t.Parallel()

	written := newRecordingWriter()
	reported := &recordingReporter{}
	clk := &steppedClock{at: packagerEpoch}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   clk,
		Report:  reported,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	segmentDuration := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)

	for _, unit := range fixtureUnits() {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	// The feed stops here and nothing else ever arrives, which is what killing
	// an encoder to restart it at another size looks like from inside. The sink
	// goes on polling the backstop on its own cadence right up to the instant
	// the Configuration is replaced.
	openSeg := firstSegment + wholeSegments
	endsAt := grid.InstantOf(videoGrid.PresentationStart(openSeg+5), timing.VideoTimescale)
	for poll := packagerEpoch; !poll.After(endsAt); poll = poll.Add(segmentDuration / 2) {
		clk.at = poll
		if err := media.CheckDeadlines(poll); err != nil {
			t.Fatalf("CheckDeadlines at %s: %v", poll, err)
		}
	}

	// What the backstop reached, measured rather than assumed. It is read off
	// the reporter and not off the recorded rows, because the rows deliberately
	// do not grow with the span (ADR-0004's budget) — the opening row states
	// where it began and nothing restates it while it widens.
	judged := int64(-1)
	for _, m := range reported.missed {
		track, segText, found := strings.Cut(m, "/")
		if !found || track != "v720" {
			continue
		}
		seg, parseErr := strconv.ParseInt(segText, 10, 64)
		if parseErr != nil {
			t.Fatalf("the reporter recorded %q, which is not a position", m)
		}
		if seg > judged {
			judged = seg
		}
	}
	if judged < openSeg {
		t.Fatalf("the backstop judged nothing past %d on v720 — the test's own premise", judged)
	}
	handover := openSeg + 5
	if got, want := handover-1-judged, int64(2); got != want {
		t.Fatalf("the grace withheld %d positions at the end of the Configuration, want %d — "+
			"the arithmetic this test is about has moved", got, want)
	}

	clk.at = endsAt
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Every position the Configuration owns and did not produce is inside a
	// recorded span. The union over the recorded rows is what a renderer
	// computes for a closed span, so this is the same set a playlist marks.
	covered := map[int64]bool{}
	var rows []string
	for _, event := range written.missing {
		if event.Track != "v720" {
			continue
		}
		rows = append(rows, fmt.Sprintf("[%d,%d)", event.From, event.To))
		for seg := event.From; seg < event.To; seg++ {
			covered[seg] = true
		}
	}
	for seg := openSeg + 1; seg < handover; seg++ {
		if !covered[seg] {
			t.Errorf("position %d is inside the ending Configuration's run, was never produced, and no "+
				"recorded span covers it — a playlist lists it bare, which is fatal to hls.js on a "+
				"rendition with no alternate.\nv720's recorded spans: %v", seg, rows)
		}
	}

	// And not openSeg, which is the other half of the same rule. The backstop
	// completed it short with the media that had arrived in it, so it is in the
	// store and the origin serves it: marking it would be an EXT-X-GAP over
	// bytes a client can fetch (#21).
	if _, complete := written.segment("v720", openSeg); !complete {
		t.Fatalf("position %d is not in the store — the test's own premise", openSeg)
	}
	if covered[openSeg] {
		t.Errorf("the ending Configuration called position %d missing while the store holds it "+
			"complete:\n%v", openSeg, rows)
	}

	// And not one position further. The cell the Configuration ends in belongs
	// to whatever takes over: ADR-0002 snaps the successor's anchor down to a
	// grid boundary, so its first Interval opens in that very cell and writes it
	// under its own ConfigID.
	if covered[handover] {
		t.Errorf("the ending Configuration claimed position %d missing, which its successor owns:\n%v",
			handover, rows)
	}
}

// TestAConfigurationEndingWithNothingOutstandingRecordsNothing is the other side
// of the rule, and the one that keeps it from becoming a per-close row.
//
// A Configuration whose last cell is the cell it ends in produced right up to
// its own handover — the ordinary case, and the one every golden in this tree
// is. Its open segment is completed short by Close, which resolves it, so there
// is no position left for anybody to rule on and nothing to record.
func TestAConfigurationEndingWithNothingOutstandingRecordsNothing(t *testing.T) {
	t.Parallel()

	written := newRecordingWriter()
	clk := &steppedClock{at: packagerEpoch}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   clk,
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

	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	// Inside the cell the fixture left open, which is where a live
	// reconfiguration lands: the successor's anchor snaps down into it.
	clk.at = grid.InstantOf(videoGrid.PresentationStart(firstSegment+wholeSegments), timing.VideoTimescale).
		Add(time.Second)
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if len(written.missing) != 0 {
		t.Errorf("a Configuration that produced up to its own end recorded %d missing spans: %+v",
			len(written.missing), written.missing)
	}
}

// steppedClock is a clock a test moves by hand, for the one test that needs the
// backstop's own "now" to advance while units arrive. Every other test in this
// file wants frozenClock, which is why this is a second double rather than a
// setter on the first.
type steppedClock struct{ at time.Time }

func (c *steppedClock) Now() time.Time                  { return c.at }
func (c *steppedClock) Since(t time.Time) time.Duration { return c.at.Sub(t) }

var _ timing.Clock = (*steppedClock)(nil)

// TestAPositionsNumbersNeverReachTheNextPositions is the layout's own claim,
// asserted where the prediction it rests on is false.
//
// sequenceNumber lays each position's fragments out on a stride frozen from the
// first sample duration the track measured. That is a claim about how many
// fragments a position will hold, and the default grid leaves it twenty per cent
// of headroom — plenty for jitter, and not for a stream whose frame rate actually
// changes without a new parameter set behind it. When the claim is wrong the
// index runs past its block, and the two ways to be wrong are not equally wrong:
// a number repeated inside one segment is visible in one fragment run, while a
// number that reached into the next position is two different segments claiming
// one fragment — invisible to anything assembling them, and the exact collision
// the stride exists to prevent.
//
// The fixture doubles the frame rate mid-Configuration, which puts a hundred
// samples where the stride budgeted for sixty. The assertion is the containment
// and not the repeat: no number is allowed to appear under two positions.
func TestAPositionsNumbersNeverReachTheNextPositions(t *testing.T) {
	written := newRecordingWriter()
	media := mustPackager(t, written, nil)
	for _, unit := range acceleratingUnits() {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	owner := map[uint32]int64{}
	fragments := 0
	for seg := firstSegment; seg < firstSegment+wholeSegments; seg++ {
		bytesWritten, complete := written.segment("v720", seg)
		if !complete {
			t.Fatalf("v720 segment %d never completed", seg)
		}
		for _, fragment := range mustParseSegment(t, bytesWritten).Segments[0].Fragments {
			fragments++
			number := fragment.Moof.Mfhd.SequenceNumber
			if previous, taken := owner[number]; taken && previous != seg {
				t.Fatalf("sequence number %d is carried by both position %d and position %d: two "+
					"different segments claim one fragment, which is the collision the stride is "+
					"laid out to make impossible (PKG-15, HA-8)", number, previous, seg)
			}
			owner[number] = seg
		}
	}

	// The scenario has to have overrun the stride, or it is asserting nothing:
	// four positions of five fragments would fit inside it and pass either way.
	if want := wholeSegments * 5; fragments <= want {
		t.Fatalf("the fixture produced %d fragments over %d positions, which the frozen stride still "+
			"has room for; this test only means something past %d", fragments, wholeSegments, want)
	}
}

// acceleratingUnits is one video track whose frame rate doubles after its first
// two samples: long enough for emitHeld to freeze framesPer and chunksPer off the
// slow rate, and then a hundred samples per position where sixty were budgeted.
//
// The grid stays the declared 25 fps one, because a grid is a Configuration's and
// this is deliberately a stream that changed under it — which is what makes the
// frozen stride a prediction rather than a measurement.
func acceleratingUnits() []timing.GridUnit {
	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		panic("packager: the accelerating fixture's grid: " + err.Error())
	}

	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: packagerEpoch}
	video, _ := grid.Track(timing.VideoTimescale)

	var units []timing.GridUnit
	for pts, frame, opened := int64(0), 0, int64(noSegment); pts < int64(wholeSegments+1)*2*timing.VideoTimescale; frame++ {
		// A sync sample on every frame that opens a position, whatever the rate
		// did: that is the closed-GOP contract the sink enforces and the packager
		// relies on (#70). A position opened on anything else is a lost head, and
		// is not published.
		seg := video.Segment(anchor.GridTime(grid, pts, timing.VideoTimescale))
		units = append(units, timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      "v720",
				Payload:      payload(0x21, 64+frame),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    packagerEpoch.Add(time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
				RandomAccess: seg != opened,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: seg,
		})
		opened = seg
		if frame < 2 {
			pts += videoStep
			continue
		}
		pts += videoStep / 2
	}
	return units
}

// TestAUnitForASettledPositionIsRefused covers #121.
//
// push acted on any unit whose position differed from the open one, in either
// direction. A unit arriving for a position at or below the open one therefore
// got a second ruling on a position that was already settled — completed, or
// ruled on by the deadline backstop — and the effect depended on whether it
// happened to be a sync sample:
//
//   - a sync sample reopened the lower position, walking the fragmenter's open
//     position backwards;
//   - a non-sync sample latched the lower position as damaged through loseHead,
//     which closed the in-flight position above it short and left nothing open.
//
// Neither is a second ruling anyone asked for, and TIME-1's guard cannot see
// either: a unit whose own timestamps sit inside its own position is well-formed.
// What is wrong with it is only visible against what this fragmenter has already
// done, which is what push now checks.
//
// The refusal is a WARN once per position and each unit is counted on the
// packager edge (DroppedOn, #869). It was a log line only when #121 wrote this,
// before Reporter had a method for a dropped unit. internal/channel's
// TestARestartedAudioReturningInsideDIsCountedAndSaidOnce holds the count and
// the once (#2443).
func TestAUnitForASettledPositionIsRefused(t *testing.T) {
	units := fixtureUnits()
	var video []timing.GridUnit
	for _, unit := range units {
		if unit.Unit.TrackID == "v720" {
			video = append(video, unit)
		}
	}
	if len(video) < 60 {
		t.Fatalf("the fixture holds %d video units, too few to cross a position", len(video))
	}

	// The position the late unit names, and one above it, so the lower one is
	// settled and the higher one is open when the late unit arrives.
	settled := video[0].Segment
	for _, late := range []struct {
		name  string
		frame int
	}{
		{"a sync sample, which reopened the settled position", 0},
		{"a non-sync sample, which damaged it and truncated the position above", 10},
		{"the last non-sync sample of the position", 49},
	} {
		t.Run(late.name, func(t *testing.T) {
			writer := newRecordingWriter()
			media := mustPackager(t, writer, nil)

			for _, unit := range video {
				if unit.Segment > settled+1 {
					break
				}
				if err := media.Push(unit); err != nil {
					t.Fatalf("pushing %s frame at position %d: %v", unit.Unit.TrackID, unit.Segment, err)
				}
			}

			completedBefore := slices.Clone(writer.completed("v720"))
			if !slices.Contains(completedBefore, settled) {
				t.Fatalf("position %d is not complete before the late unit (%v); the premise of this "+
					"test is that it was already settled", settled, completedBefore)
			}

			if err := media.Push(video[late.frame]); err != nil {
				t.Fatalf("pushing the late unit: %v", err)
			}

			if after := writer.completed("v720"); !slices.Equal(after, completedBefore) {
				t.Errorf("a late unit for settled position %d changed what is complete: %v before, %v "+
					"after. The position had already been ruled on, and a unit arriving for it now is "+
					"an upstream defect, not a second ruling (#121)", settled, completedBefore, after)
			}
		})
	}
}
