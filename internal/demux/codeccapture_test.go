package demux

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/Eyevinn/mp4ff/sei"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The HEVC and Dolby captures, replayed demux → timing → packager.
//
// Until these landed, every hermetic capture in this tree carried AVC video and
// ADTS AAC audio — a codec monoculture of exactly the kind docs/developer-guide.md's
// fixture-adversity questions exist to name. The five answers for the four captures
// this file owns:
//
//   - What does each fixture make true by accident? The AVC captures make "video
//     paramsets are an SPS and a PPS" and "an epoch has two record kinds" true by
//     accident; the AAC captures make "an audio sample is a frame with its
//     transport header stripped" and "audio is at most stereo" true the same way.
//     Every video capture in the tree, this file's 8-bit HEVC one included, makes
//     "a sample is 8 bits deep and the bitstream says nothing about its colour
//     volume" true by accident, because SDR at 8 bits is what an ffmpeg command
//     with no colour flags encodes.
//   - Which fixture disagrees with each accidental property? capture-hevc.ts
//     (three record kinds, hvc1 not avc1, IRAP not nalSliceIDR), capture-ac3.ts
//     (samples keep their syncframe header), capture-eac3.ts (5.1+LFE, so a
//     channel count no AAC fixture ever produced), capture-hevc-hdr10.ts (10 bits
//     per sample, a VUI that names its primaries, transfer and matrix, and HDR
//     metadata a reader has to find in the samples rather than in the parameter
//     sets).
//   - Which property is live-only? None here: codec identity, paramset records,
//     frame cadence and sample bytes are all offline facts. The live lanes own
//     player behavior over these codecs (docs/internal/archive/m1-verification.md).
//   - Which external observer could disagree with our parser? ffmpeg and ffprobe:
//     the captures are ffmpeg's own encodes, and the literal expectations below
//     (unit counts, IRAP cadence, dimensions, profile/level, channel layouts,
//     data rates, and the HDR capture's colour tags and SEI values) are what
//     ffprobe reports about the same bytes, recorded at derivation time — so the
//     demux is checked against ffmpeg's reading, not against itself. The packaged inits are additionally readable by ffprobe
//     (the goldens under internal/packager/testdata parse as hevc/eac3 there),
//     and for the HDR capture ffprobe reads the same colour off the packaged
//     init as it reads off the source: bt2020 / smpte2084 / bt2020nc at tv
//     range, with the mastering display and content light level as stream-level
//     side data rather than per-frame SEI, which is the whole point of carrying
//     them in the init (docs/internal/archive/m3-codecs-hdr-verification.md, #104).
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
//	ffmpeg -y -f lavfi -i "testsrc2=size=1280x720:rate=25:duration=6" \
//	  -c:v libx265 -preset veryfast -pix_fmt yuv420p10le \
//	  -b:v 800k -maxrate 800k -bufsize 1600k \
//	  -x265-params "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400:keyint=50:min-keyint=50:open-gop=0:repeat-headers=1" \
//	  -f mpegts -muxrate 1200k -pcr_period 20 -pat_period 0.1 \
//	  -mpegts_flags +resend_headers -streamid 0:0x100 \
//	  -t 6 internal/demux/testdata/capture-hevc-hdr10.ts
//
// keyint=50 at 25 fps is the same 2 s closed-GOP encoder contract capture.ts
// keeps (TIME-1, PKG-6); bframes=3 keeps composition offsets in the HEVC path
// from day one rather than repeating the `-bf 0` blind spot the reordered AVC
// capture exists to document; open-gop=0 makes every boundary an IDR, so the
// IRAP cadence below is exact rather than a property of where a CRA fell.
//
// The HDR capture keeps that contract and adds the three things a colour-aware
// packager has to read: ten bits per sample, a VUI colour description, and the
// mastering-display and content-light-level SEI. `repeat-headers=1` puts VPS,
// SPS, PPS and both SEI messages on every IDR rather than only the first, which
// is what a broadcast encoder does and what lets a player joining at any segment
// boundary learn the transfer function; the parameter sets it re-sends are
// byte-identical, so the epoch does not churn and the Configuration stays stable
// (AD-5). What the parameter string deliberately omits is `info=0`: x265 writes
// its own build and full option list as an unregistered SEI (type 5, 2472 bytes
// on every IDR) and that is left in, because the only reason this fixture is
// worth having is that libx265 is not us — a capture produced with the
// assumptions we also wrote the parser against would check our decoder against
// our encoder. The cost is that a re-encode on another x265 build differs in
// those bytes, which is affordable here: this capture is test-owned, and
// `make fixtures` neither derives nor checks it.

const (
	hevcCapturePath         = "testdata/capture-hevc.ts"
	hevcFillableCapturePath = "testdata/capture-hevc-fillable.ts"
	hevcHDR10CapturePath    = "testdata/capture-hevc-hdr10.ts"
	ac3CapturePath          = "testdata/capture-ac3.ts"
	eac3CapturePath         = "testdata/capture-eac3.ts"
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

	// The other side of the rule capture-hevc-hdr10.ts stands on: an init built
	// from a bitstream that says nothing about colour carries a colr box saying
	// exactly that, and no mdcv or clli at all. x265 with no colour flags still
	// writes a VUI — video_signal_type is present, video_format 5
	// "unspecified", full range off — and leaves colour_description_present_flag
	// at 0, so there is no primaries/transfer/matrix triple to carry, and it
	// writes no SEI at all.
	//
	// Worth knowing before reading the absent fields: mp4ff leaves
	// ColourPrimaries, TransferCharacteristics and MatrixCoefficients at zero
	// rather than filling in the standard's default of 2, "unspecified"
	// (ISO/IEC 23008-2 E.3.1). A rule keyed on "primaries != 2" would read this
	// capture as a stream that named its colour volume, so the flag is what must
	// be read, never the values behind it.
	_, sdrSPS, _, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("sorting the HEVC records: %v", err)
	}
	parsedSPS, err := hevc.ParseSPSNALUnit(sdrSPS[0])
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}
	if parsedSPS.BitDepthLumaMinus8 != 0 {
		t.Errorf("the SDR capture is %d + 8 bits deep, want the 8 that makes it the HDR capture's opposite",
			parsedSPS.BitDepthLumaMinus8)
	}
	if parsedSPS.VUI == nil || parsedSPS.VUI.ColourDescriptionFlag {
		t.Errorf("the SDR capture's VUI is %+v, want one with colour_description_present_flag clear",
			parsedSPS.VUI)
	}
	for i, unit := range units {
		if mastering, light, _ := hdrSEIIn(t, unit.Payload); mastering != nil || light != nil {
			t.Fatalf("unit %d of the SDR capture carries HDR SEI (%v, %v); this fixture exists to have none",
				i, mastering, light)
		}
	}
	if len(sets.Records) != 3 {
		t.Fatalf("the SDR epoch carries %d records, want the three parameter sets and no SEI",
			len(sets.Records))
	}

	// And the init says so rather than staying silent: 2/2/2 is the CICP's
	// "unspecified", which is an answer HLS's VIDEO-RANGE can be derived from
	// where an absent box is not (PKG-13).
	colour, err := paramsets.VideoColour(*sets)
	if err != nil {
		t.Fatalf("reading the SDR colour: %v", err)
	}
	if colour.Present || colour.Primaries != 2 || colour.Transfer != 2 || colour.Matrix != 2 {
		t.Errorf("the SDR capture's colour reads as %+v, want an unstated 2/2/2", colour)
	}
	sdrColr, sdrMdcv, sdrClli := initColourBoxes(t, *sets)
	if sdrColr == nil || sdrColr.ColorPrimaries != 2 {
		t.Errorf("the SDR init's colr is %+v, want nclx 2/2/2", sdrColr)
	}
	if sdrMdcv != nil || sdrClli != nil {
		t.Errorf("the SDR init carries mdcv %v and clli %v; the capture writes no HDR SEI",
			sdrMdcv, sdrClli)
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

// Fixture claim: hevc-hdr10-video.
func TestTheHDR10CaptureCarriesTenBitColourAndTheHDRSEIOnEveryIRAP(t *testing.T) {
	units := demuxVideoOnly(t, hevcHDR10CapturePath)

	// 6 s at 25 fps, counted by ffprobe over the same capture, with an IRAP at
	// decode positions 0, 50 and 100 and nowhere else: keyint=50 with
	// min-keyint=50 and open-gop=0 is the same 2 s closed-GOP contract every
	// position on the grid stands on (TIME-1, PKG-6).
	if len(units) != 150 {
		t.Fatalf("the capture demuxed into %d access units, want ffprobe's 150", len(units))
	}
	for i, unit := range units {
		if want := i%50 == 0; unit.RandomAccess != want {
			t.Fatalf("unit %d has RandomAccess %t, want %t — every position opens on an IRAP",
				i, unit.RandomAccess, want)
		}
	}

	sets := units[0].ParamSets
	if sets == nil || sets.Codec != api.CodecHEVC || len(sets.Records) != 5 {
		t.Fatalf("the first unit opened epoch %+v, want an hevc one with VPS, SPS, PPS "+
			"and the two HDR SEI records", sets)
	}

	// repeat-headers=1 re-sends VPS, SPS and PPS on every IDR, and they are
	// byte-identical, so no later IDR may open a second epoch: an init
	// republished at every IRAP would move the Configuration under every reader
	// for nothing (AD-5).
	for _, i := range []int{50, 100} {
		if units[i].ParamSets != nil {
			t.Errorf("unit %d opened a second parameter-set epoch; the repeated headers are the same bytes", i)
		}
	}

	_, sps, _, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("sorting the HEVC records: %v", err)
	}
	parsed, err := hevc.ParseSPSNALUnit(sps[0])
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}

	// -pix_fmt yuv420p10le: bit_depth_luma_minus8 is 2, so a sample is ten bits
	// (ISO/IEC 23008-2 7.4.3.2.1). Reading it as eight is how a Main 10 stream
	// ends up behind a sample entry that says Main.
	if parsed.BitDepthLumaMinus8 != 2 || parsed.BitDepthChromaMinus8 != 2 {
		t.Errorf("the SPS says luma %d + 8 and chroma %d + 8 bits, want 10 and 10",
			parsed.BitDepthLumaMinus8, parsed.BitDepthChromaMinus8)
	}

	// colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc reaches the
	// bitstream as VUI colour_description_present_flag = 1 carrying three code
	// points: 9 is BT.2020 primaries, 16 is SMPTE ST 2084 (PQ), 9 again is
	// BT.2020 non-constant luminance (ISO/IEC 23008-2 Tables E.3, E.4 and E.5).
	// The flag is what says the values are there; behind a clear flag mp4ff
	// leaves all three at zero rather than at the standard's default of 2.
	vui := parsed.VUI
	if vui == nil || !vui.VideoSignalTypePresentFlag || !vui.ColourDescriptionFlag {
		t.Fatalf("the SPS carries no VUI colour description: %+v", vui)
	}
	if vui.ColourPrimaries != 9 || vui.TransferCharacteristics != 16 || vui.MatrixCoefficients != 9 {
		t.Errorf("the VUI says primaries %d, transfer %d, matrix %d; want ffprobe's 9 / 16 / 9",
			vui.ColourPrimaries, vui.TransferCharacteristics, vui.MatrixCoefficients)
	}

	// The manifest-facing description separates Main 10 from Main at its second
	// field — profile 2 rather than 1 — so a ladder that mixed the two is caught
	// here rather than by a player refusing an init it was promised it could
	// decode (PKG-15).
	codec, err := paramsets.VideoCodecString(*sets)
	if err != nil {
		t.Fatalf("the codec string: %v", err)
	}
	if codec != "hvc1.2.4.L93.90" {
		t.Errorf("the codec string is %q, want hvc1.2.4.L93.90", codec)
	}
	width, height, err := paramsets.VideoDimensions(*sets)
	if err != nil {
		t.Fatalf("the dimensions: %v", err)
	}
	if width != 1280 || height != 720 {
		t.Errorf("the dimensions are %dx%d, want 1280x720", width, height)
	}

	// The HDR description is not in the parameter sets. It rides in the samples
	// as prefix SEI, so an access unit is the only place to read it from — and
	// x265 writes it on the IDRs and on nothing else, which is what a reader
	// building the mdcv and clli boxes has to know before it goes looking on an
	// arbitrary frame.
	iraps := 0
	for i, unit := range units {
		mastering, light, producer := hdrSEIIn(t, unit.Payload)
		if !unit.RandomAccess {
			if mastering != nil || light != nil {
				t.Fatalf("unit %d is not an IRAP and carries HDR SEI; x265 writes them per IDR", i)
			}
			continue
		}
		iraps++
		if mastering == nil || light == nil {
			t.Fatalf("IRAP %d carries mastering %v and light level %v; repeat-headers=1 puts both on every IDR",
				i, mastering, light)
		}

		// master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450),
		// verbatim. x265's parameter string is already written in SEI 137's own
		// units, so nothing is converted on the way and a mismatch here would be
		// a real disagreement between x265 and mp4ff rather than a rounding
		// argument. Those units are increments of 0.00002 (ISO/IEC 23008-2
		// D.3.28), which reads as BT.2020's green (0.265, 0.690), blue
		// (0.150, 0.060) and red (0.680, 0.320) around a D65 white point at
		// (0.3127, 0.3290). The order is the standard's — index 0 is green — and
		// it is the one thing a writer of an mdcv box has to get right, because a
		// transposed triple is still a well-formed box.
		if mastering.DisplayPrimariesX != [3]uint16{13250, 7500, 34000} ||
			mastering.DisplayPrimariesY != [3]uint16{34500, 3000, 16000} {
			t.Errorf("IRAP %d: the primaries are X=%v Y=%v, want G(13250,34500) B(7500,3000) R(34000,16000)",
				i, mastering.DisplayPrimariesX, mastering.DisplayPrimariesY)
		}
		if mastering.WhitePointX != 15635 || mastering.WhitePointY != 16450 {
			t.Errorf("IRAP %d: the white point is (%d, %d), want D65 at (15635, 16450)",
				i, mastering.WhitePointX, mastering.WhitePointY)
		}
		// L(10000000,1) in increments of 0.0001 cd/m^2: a 1000 cd/m^2 peak over a
		// 0.0001 cd/m^2 floor. The 10^4 is how the standard reads the number, not
		// a scaling x265 applies — the field really does hold 10000000.
		if mastering.MaxDisplayMasteringLuminance != 10000000 ||
			mastering.MinDisplayMasteringLuminance != 1 {
			t.Errorf("IRAP %d: the mastering luminance is %d over %d, want L(10000000,1)",
				i, mastering.MaxDisplayMasteringLuminance, mastering.MinDisplayMasteringLuminance)
		}
		// max-cll=1000,400 is MaxCLL and then MaxFALL (ISO/IEC 23008-2 D.3.35).
		// Two numbers of the same kind in a fixed order are how a transposition
		// survives review, so both are pinned rather than one.
		if light.MaxContentLightLevel != 1000 || light.MaxPicAverageLightLevel != 400 {
			t.Errorf("IRAP %d: the content light level is MaxCLL %d and MaxFALL %d, want 1000 and 400",
				i, light.MaxContentLightLevel, light.MaxPicAverageLightLevel)
		}
		// The capture's own record of who produced it, which is the whole point
		// of the fixture and so is asserted rather than asserted about in prose:
		// a bitstream we generated with the assumptions we also wrote the parser
		// against would prove nothing about either.
		if !strings.Contains(producer, "x265") {
			// Truncated because the string is x265's entire option list, 2.4 kB
			// of it, and a failure should be readable.
			t.Errorf("IRAP %d names its encoder as %q..., want x265's own identification",
				i, producer[:min(len(producer), 64)])
		}
	}
	if iraps != 3 {
		t.Errorf("the capture carried %d IRAPs, want the 3 keyint=50 puts in six seconds", iraps)
	}

	// And the whole point of the two messages being lifted into the epoch: the
	// init this capture packages carries them as boxes, where a player finds
	// them without decoding a frame. The values are x265's command line
	// verbatim, and ffprobe reads the same nine numbers off the packaged init
	// as it reads off the source transport stream — recorded in
	// docs/internal/archive/m3-codecs-hdr-verification.md under #104, because it is an
	// external tool and this suite is hermetic.
	colr, mdcv, clli := initColourBoxes(t, *sets)
	if colr == nil || colr.ColorType != "nclx" ||
		colr.ColorPrimaries != 9 || colr.TransferCharacteristics != 16 ||
		colr.MatrixCoefficients != 9 || colr.FullRangeFlag {
		t.Errorf("the HDR init's colr is %+v, want nclx 9/16/9 limited", colr)
	}
	if mdcv == nil {
		t.Fatal("the HDR init carries no mdcv box; the mastering display is in the epoch's records")
	}
	if mdcv.DisplayPrimariesX != [3]uint16{13250, 7500, 34000} ||
		mdcv.DisplayPrimariesY != [3]uint16{34500, 3000, 16000} ||
		mdcv.WhitePointX != 15635 || mdcv.WhitePointY != 16450 ||
		mdcv.MaxDisplayMasteringLuminance != 10000000 ||
		mdcv.MinDisplayMasteringLuminance != 1 {
		t.Errorf("the mdcv box is %+v, want x265's master-display string verbatim", mdcv)
	}
	if clli == nil || clli.MaxContentLightLevel != 1000 || clli.MaxPicAverageLightLevel != 400 {
		t.Errorf("the HDR init's clli is %+v, want max-cll=1000,400", clli)
	}
}

// initColourBoxes packages one epoch's records as a video init and reads the
// three colour boxes back out of the sample entry.
//
// Through internal/packager rather than by inspecting the records, because the
// claim being made is about the bytes a player receives: the records are this
// repository's own intermediate form and a box is what a decoder configuration
// actually carries. mp4ff gives Mdcv and Clli their own fields on the sample
// entry and gives colr none, so that one is found by walking the children.
func initColourBoxes(t *testing.T, sets api.ParamSets) (*mp4.ColrBox, *mp4.MdcvBox, *mp4.ClliBox) {
	t.Helper()

	initBytes, err := packager.InitSegment(packager.TrackSpec{
		ID: videoTrack, Kind: paramsets.KindVideo, Timescale: timing.VideoTimescale, ParamSets: sets,
	})
	if err != nil {
		t.Fatalf("packaging the init: %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(initBytes))
	if err != nil {
		t.Fatalf("reading the packaged init: %v", err)
	}
	stsd := parsed.Init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	entry := stsd.HvcX
	if entry == nil {
		entry = stsd.AvcX
	}
	if entry == nil {
		t.Fatal("the packaged init carries no visual sample entry")
	}

	var colr *mp4.ColrBox
	for _, child := range entry.Children {
		if box, ok := child.(*mp4.ColrBox); ok {
			colr = box
		}
	}
	return colr, entry.Mdcv, entry.Clli
}

// hdrSEIIn decodes the prefix SEI one access unit carries, returning the two HDR
// messages tasks #104 and #105 read and the unregistered string x265 writes
// beside them.
//
// A sample payload is four-byte length-prefixed NAL units, because that is how
// internal/demux/es framed them for the hvc1 sample entry, and an HEVC NAL unit
// header is two bytes where AVC's is one (ISO/IEC 23008-2 7.3.1.2) — so the SEI
// RBSP begins at offset two. Handing the header to sei.ExtractSEIData instead
// would read the NAL type as a payload type and return a message that decodes to
// something plausible and wrong rather than to an error.
func hdrSEIIn(t *testing.T, payload []byte) (
	*sei.MasteringDisplayColourVolumeSEI, *sei.ContentLightLevelInformationSEI, string,
) {
	t.Helper()

	var (
		mastering *sei.MasteringDisplayColourVolumeSEI
		light     *sei.ContentLightLevelInformationSEI
		producer  string
	)
	for rest := payload; len(rest) >= 4; {
		size := int(binary.BigEndian.Uint32(rest))
		rest = rest[4:]
		if size > len(rest) {
			t.Fatalf("a NAL unit declares %d bytes with %d left in the access unit", size, len(rest))
		}
		nalu := rest[:size]
		rest = rest[size:]
		if len(nalu) < 3 || hevc.GetNaluType(nalu[0]) != hevc.NALU_SEI_PREFIX {
			continue
		}
		messages, err := sei.ExtractSEIData(bytes.NewReader(nalu[2:]))
		if err != nil {
			t.Fatalf("extracting the SEI messages from a prefix SEI NAL unit: %v", err)
		}
		for i := range messages {
			decoded, err := sei.DecodeSEIMessage(&messages[i], sei.HEVC)
			if err != nil {
				t.Fatalf("decoding SEI message %d: %v", messages[i].Type(), err)
			}
			switch typed := decoded.(type) {
			case *sei.MasteringDisplayColourVolumeSEI:
				mastering = typed
			case *sei.ContentLightLevelInformationSEI:
				light = typed
			case *sei.UnregisteredSEI:
				// The payload is a 16-byte UUID and then free text.
				if raw := typed.Payload(); len(raw) > 16 {
					producer = string(raw[16:])
				}
			}
		}
	}
	return mastering, light, producer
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
		Classification:    api.ClassificationPolicy{JudgeFrames: 1},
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

// Fixture claim: hevc-fillable-video.
//
// TestTheFillableHEVCCaptureCanActuallyBeFilled is the capture whose subject is
// one bit, and until hi265 v0.6.0 the bit was the difference between an HEVC
// channel that shows slate during an outage and one that shows nothing.
//
// Both other HEVC captures in this directory are x265 at defaults, and x265
// enables weighted prediction from the `veryfast` preset upward, so its own
// default `medium` has it set and only `ultrafast` escapes. A P slice in such
// a stream owes a `pred_weight_table` (ISO/IEC 23008-2 7.3.6.1); hi265 v0.5.0
// wrote none and refused to code the slice rather than desynchronise a decoder,
// so `internal/slate` could produce no P-skip and there was no filler run at all
// — the track was DEGRADED rather than FILLER (#24, #111). Until this capture
// existed the hermetic tier therefore had **no HEVC stream an outage could be
// filled over**, and every claim in this epic about a filled HEVC position was
// made against parameter sets a test had written down. hi265 v0.6.0 writes the
// table, so both captures now fill.
//
// The proving test is deliberately end to end rather than a read of the PPS bit.
// Reading the bit would pass on a capture nothing could fill, because the bit is
// the cause and the fill is the property; the two are only the same thing while
// hi265 behaves the way #101 measured. So the assertion is that the generator
// says yes to these records and hands back the frames of a whole segment, and
// the PPS reading sits beside it as the *explanation* of that result rather than
// as a substitute for it.
//
// The weighted-prediction half is asserted in the same test, against
// `capture-hevc.ts`: it was the refusal until hi265 v0.6.0 and is now the fill
// #111 asked for, on an encoder's own bytes rather than on sets a test wrote.
func TestTheFillableHEVCCaptureCanActuallyBeFilled(t *testing.T) {
	fillable := demuxVideoOnly(t, hevcFillableCapturePath)

	// 4 s at 25 fps, and keyint=50 with a closed GOP puts an IDR on positions 0
	// and 50 and nowhere else — the cadence a 2 s grid stands on.
	if len(fillable) != 100 {
		t.Fatalf("the capture demuxed into %d access units, want 100", len(fillable))
	}
	for i, unit := range fillable {
		if want := i%50 == 0; unit.RandomAccess != want {
			t.Fatalf("unit %d has RandomAccess %t, want %t — the IRAP cadence is the encoder contract",
				i, unit.RandomAccess, want)
		}
	}

	sets := fillable[0].ParamSets
	if sets == nil || sets.Codec != api.CodecHEVC || len(sets.Records) != 3 {
		t.Fatalf("the first unit opened epoch %+v, want an hevc one with VPS, SPS and PPS", sets)
	}

	// The property, taken from the generator rather than from the bitstream.
	target := api.SlateTarget{
		Track:     videoTrack,
		Timescale: timing.VideoTimescale,
		Grid: api.GridConfig{
			SegmentDuration:   2 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		ParamSets: *sets,
	}
	generator := slate.New(slate.Options{})
	if !generator.Supports(target) {
		t.Fatal("the slate generator refuses this capture's parameter sets, so it is not a fillable " +
			"fixture and the hermetic tier has none")
	}
	units, err := generator.Generate(target, api.SlateSpan{FirstSegment: 1000, Segments: 1, Elapsed: 30 * time.Second})
	if err != nil {
		t.Fatalf("filling one segment against this capture's parameter sets: %v", err)
	}
	if len(units) != 50 {
		t.Fatalf("a 2 s segment at 25 fps filled to %d units, want 50", len(units))
	}

	// And the weighted-prediction half. capture-hevc.ts differs from this
	// capture in weighted prediction and in nothing else that matters here.
	weighted := demuxVideoOnly(t, hevcCapturePath)
	stock := weighted[0].ParamSets
	if stock == nil {
		t.Fatal("capture-hevc.ts opened no parameter-set epoch")
	}
	target.ParamSets = *stock
	units, err = generator.Generate(target, api.SlateSpan{FirstSegment: 1000, Segments: 1, Elapsed: 30 * time.Second})
	if err != nil {
		t.Fatalf("filling one segment against capture-hevc.ts's weighted-prediction parameter sets, "+
			"which hi265 v0.6.0 codes a P-skip against (#111): %v", err)
	}
	if len(units) != 50 {
		t.Fatalf("a 2 s segment at 25 fps filled to %d units against capture-hevc.ts, want 50", len(units))
	}

	// The bit itself, as what tells the two captures apart. The two PPS differ
	// in weighted_pred_flag and the test says which byte it is in, so a future
	// reader diagnosing a refusal has the datum rather than a story.
	_, _, fillablePPS, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("sorting the fillable capture's records: %v", err)
	}
	_, _, stockPPS, err := paramsets.SplitHEVC(stock.Records)
	if err != nil {
		t.Fatalf("sorting capture-hevc.ts's records: %v", err)
	}
	if len(fillablePPS) != 1 || len(stockPPS) != 1 {
		t.Fatalf("expected one PPS each, got %d and %d", len(fillablePPS), len(stockPPS))
	}
	// The SPS map ParsePPSNALUnit needs to resolve the set the PPS refers to.
	fillableSPS := map[uint32]*hevc.SPS{}
	_, spsRecords, _, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("sorting the fillable capture's records: %v", err)
	}
	parsedSPS, err := hevc.ParseSPSNALUnit(spsRecords[0])
	if err != nil {
		t.Fatalf("parsing the fillable SPS: %v", err)
	}
	fillableSPS[uint32(parsedSPS.SpsID)] = parsedSPS
	parsed, err := hevc.ParsePPSNALUnit(fillablePPS[0], fillableSPS)
	if err != nil {
		t.Fatalf("parsing the fillable PPS: %v", err)
	}
	if parsed.WeightedPredFlag {
		t.Errorf("the fillable capture's PPS sets weighted_pred_flag; it was encoded without weightp=0")
	}
	t.Logf("PPS fillable=%x stock=%x", fillablePPS[0], stockPPS[0])
}
