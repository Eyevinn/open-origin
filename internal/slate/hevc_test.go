package slate

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/yuv"
	hi265 "github.com/Eyevinn/hi265/pkg/decoder"
	h265 "github.com/Eyevinn/hi265/pkg/encode"
	hi265frame "github.com/Eyevinn/hi265/pkg/frame"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The HEVC parameter sets every assertion below is made against, as hexadecimal
// records rather than as byte arrays: an HEVC sequence parameter set is forty-odd
// bytes where AVC's is twenty-six, and four lines of 0x literals hide which
// fixture is which. Each one is a real x265 stream's sets, lifted with
//
//	ffmpeg -f lavfi -i "color=c=gray:s=1280x720:d=1:r=25,format=<pix>" \
//	  -c:v libx265 -profile:v <profile> \
//	  -x265-params "keyint=50:min-keyint=50:no-open-gop=1:<extra>:log-level=none" \
//	  -f hevc out.265
//
// and read back with mp4ff. They are real because the whole subject here is
// slate coded against sets it did not choose, and hi265's own generator writes
// sets no broadcast encoder does: 16-sample coding tree units, where x265 writes
// 64 at every preset.
//
// weightp=0 is in the recipe for two of them. x265 enables weighted prediction
// from the veryfast preset upward — only ultrafast escapes it, and ffmpeg's own
// default medium has it set — and hi265 v0.5.0 could code no P-skip against it
// (#111). v0.6.0 can, and TestAWeightedPredictionStreamIsFilled holds that over
// the third fixture, x265 at its defaults.
const (
	// 8-bit 4:2:0, weightp=0. Fillable, and grey, because the coding tree unit
	// is 64 samples and hi265's pattern encoder codes 16.
	x265VPS8 = "40010c01ffff01600000030090000003000003005d959809"
	x265SPS8 = "42010101600000030090000003000003005da00280802d165959a4932bc05a020000030002000003003210"
	x265PPS8 = "4401c172b06240"

	// 10-bit 4:2:0 Main 10, weightp=0. This is the fixture behind the epic's one
	// open question, and the answer is in the test that uses it.
	x265VPS10 = "40010c01ffff02200000030090000003000003005d959809"
	x265SPS10 = "42010102200000030090000003000003005da00280802d1365959a4932bc05a02000000300200000030321"
	x265PPS10 = "4401c172b06240"

	// x265 at its own defaults, which is what internal/demux/testdata's HEVC
	// capture carries: weighted prediction on.
	x265DefaultVPS = "40010c01ffff01600000030090000003000003005d959409"
	x265DefaultSPS = "42010101600000030090000003000003005da00280802d16595964932bc05a020000030002000003003210"
	x265DefaultPPS = "4401c172b46240"

	// interlace=tff: field_seq_flag set, general_progressive_source_flag clear.
	x265InterlacedVPS = "40010c01ffff01600000030040000003000003005d959809"
	x265InterlacedSPS = "42010101600000030040000003000003005da00280802d165959a4932bc05a1a0000030002000003003210"
	x265InterlacedPPS = "4401c172b06240"
)

// hevcRecords decodes the fixtures above into an epoch's records.
func hevcRecords(t *testing.T, encoded ...string) api.ParamSets {
	t.Helper()
	records := make([][]byte, 0, len(encoded))
	for _, one := range encoded {
		record, err := hex.DecodeString(one)
		if err != nil {
			t.Fatalf("the fixture %q is not hexadecimal: %v", one, err)
		}
		records = append(records, record)
	}
	return api.ParamSets{Codec: api.CodecHEVC, Records: records}
}

// synthesisedHEVC is hi265's own VPS/SPS/PPS triple for a picture size: the one
// shape whose coding tree unit is 16 samples, so the one shape the bars, the
// operator's colour and the overlay are actually drawn on.
//
// It is generated rather than committed because it is what GEN-5's cold start
// will open a Configuration on (#107), and a committed copy would be a second
// statement of the same bytes that can go stale against the pinned library.
func synthesisedHEVC(t *testing.T, width, height int) api.ParamSets {
	t.Helper()
	blob, err := h265.GenerateVPSSPSPPS(h265.EncodeParams{
		Width: width, Height: height, QP: 26,
		ColorSpace: yuv.BT709, Range: yuv.LimitedRange,
	})
	if err != nil {
		t.Fatalf("synthesising a %dx%d HEVC triple: %v", width, height, err)
	}
	var records [][]byte
	for _, want := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
		got := hevc.ExtractNalusOfTypeFromByteStream(want, blob, true)
		if len(got) != 1 {
			t.Fatalf("hi265's triple carries %d NAL units of type %s, want 1", len(got), want)
		}
		records = append(records, got...)
	}
	return api.ParamSets{Codec: api.CodecHEVC, Records: records}
}

// hevcTarget is liveTarget's HEVC twin: the same 25 fps, 2 s-segment grid on
// TIME-1's 240000 timescale, so a filled HEVC segment and a filled AVC one are
// compared on the same arithmetic.
func hevcTarget(sets api.ParamSets) api.SlateTarget {
	return api.SlateTarget{
		Track:     "video",
		Timescale: 240000,
		Grid: api.GridConfig{
			SegmentDuration: 480000,
			Timescale:       240000,
			FrameRate:       api.Rational{Num: 25, Den: 1},
		},
		ParamSets: sets,
	}
}

// splitSample walks a length-prefixed sample into its NAL units, which is what
// every assertion about the framing below needs and what internal/packager does
// with the same bytes.
func splitSample(t *testing.T, sample []byte) [][]byte {
	t.Helper()
	var out [][]byte
	for offset := 0; offset+lengthPrefix <= len(sample); {
		size := int(binary.BigEndian.Uint32(sample[offset:]))
		offset += lengthPrefix
		if size <= 0 || offset+size > len(sample) {
			t.Fatalf("a sample of %d bytes declares a %d-byte NAL unit at offset %d",
				len(sample), size, offset-lengthPrefix)
		}
		out = append(out, sample[offset:offset+size])
		offset += size
	}
	return out
}

// decodeSpan decodes a span's units with hi265's own decoder, prepending the
// target's records because the samples deliberately carry none.
func decodeSpan(t *testing.T, sets api.ParamSets, units []api.MediaUnit) []*hi265frame.Frame {
	t.Helper()
	stream := append([][]byte{}, sets.Records...)
	for _, unit := range units {
		stream = append(stream, splitSample(t, unit.Payload)...)
	}
	decoded, err := hi265.New().DecodeNALUs(stream)
	if err != nil {
		t.Fatalf("decoding the filled span: %v", err)
	}
	return decoded
}

// lumaHistogram counts the distinct luma values a decoded frame carries, which
// is how a flat picture, a bar pattern and a bar pattern with text on it are
// told apart without committing a reference image.
func lumaHistogram(f *hi265frame.Frame) map[uint8]int {
	seen := map[uint8]int{}
	for y := range f.Height {
		for x := range f.Width {
			seen[f.GetLumaPixel(x, y)]++
		}
	}
	return seen
}

// TestAnHEVCSlateOnlySpanBuildsTheLiveInit is GEN-4 for HEVC, stated exactly as
// the AVC test states it: the init segment a slate-only channel produces is the
// one live media of the same Configuration produces, and the frames it coded
// decode under those very sets.
//
// The second half is the one an init comparison cannot see. A generator could
// carry the records through faithfully and still emit a slice referencing
// parameters nobody sent — and for HEVC there are three sets rather than two, so
// there is one more way for the slice to reference the wrong thing.
func TestAnHEVCSlateOnlySpanBuildsTheLiveInit(t *testing.T) {
	target := hevcTarget(synthesisedHEVC(t, 1280, 720))

	live, err := packager.InitSegment(packager.TrackSpec{
		ID: target.Track, Kind: paramsets.KindVideo,
		Timescale: target.Timescale, ParamSets: target.ParamSets,
	})
	if err != nil {
		t.Fatalf("building the live init: %v", err)
	}

	units, err := New(Options{}).Generate(target, api.SlateSpan{
		FirstSegment: 900, Segments: 1, Elapsed: 12 * time.Second,
	})
	if err != nil {
		t.Fatalf("generating HEVC slate: %v", err)
	}
	if units[0].ParamSets == nil {
		t.Fatal("the unit that opens the span carries no parameter sets, so nothing downstream can build an init from it")
	}

	filler, err := packager.InitSegment(packager.TrackSpec{
		ID: target.Track, Kind: paramsets.KindVideo,
		Timescale: target.Timescale, ParamSets: *units[0].ParamSets,
	})
	if err != nil {
		t.Fatalf("building the filler init: %v", err)
	}
	if !bytes.Equal(live, filler) {
		t.Errorf("the init built from an HEVC slate-only span is %d bytes and the live one is %d;\n"+
			"a player crossing live to filler would be handed a second init (GEN-4)",
			len(filler), len(live))
	}

	frames := decodeSpan(t, target.ParamSets, units)
	if len(frames) != 50 {
		t.Fatalf("decoded %d frames from a 2 s segment at 25 fps, want 50", len(frames))
	}

	// The bars are there and the legend is on them. Seven bars plus the two
	// overlay colours is nine distinct luma values at the very least, and a flat
	// picture is one — so this separates "it decoded" from "it decoded to the
	// picture GEN-1 asks for" without committing a reference image.
	if got := len(lumaHistogram(frames[0])); got < 9 {
		t.Errorf("the IDR decodes to %d distinct luma values; SMPTE bars under a legend are more", got)
	}

	// And the P-skip run held that picture for the rest of the segment. This is
	// also the picture order count wrapping: hi265's own sequence parameter set
	// declares the minimum 16-picture count, so a 50-frame segment crosses the
	// wrap three times, and a decoder that lost the reference there would return
	// a frame that is not this one.
	for i, frame := range frames[1:] {
		if !sameLuma(frames[0], frame) {
			t.Fatalf("frame %d is not the picture the IDR opened with; the P-skip run lost its reference", i+1)
		}
	}
}

// sameLuma reports whether two decoded frames carry the same luma plane.
func sameLuma(a, b *hi265frame.Frame) bool {
	if a.Width != b.Width || a.Height != b.Height {
		return false
	}
	for y := range a.Height {
		for x := range a.Width {
			if a.GetLumaPixel(x, y) != b.GetLumaPixel(x, y) {
				return false
			}
		}
	}
	return true
}

// TestAnHEVCSampleCarriesNoParameterSets is the half of GEN-4 that is about
// framing rather than about bytes matching.
//
// internal/demux omits VPS, SPS and PPS from the hvc1 sample it builds from a
// live access unit (es/hevc.go) and internal/packager promises complete
// parameter-set arrays in the hvcC (init.go's describeVideo, includePS true), so
// a filled sample carrying them would be the one sample in the track that did.
// It would still decode; it would differ from a live sample in a way any tool
// that walks NAL units can see, which is the thing GEN-4 exists to prevent.
//
// It is the exact opposite of the AVC backend's rule, and that asymmetry is not
// an inconsistency: the AVC parser leaves the sets where the encoder put them,
// so an AVC filled sample matches a live one by carrying them.
func TestAnHEVCSampleCarriesNoParameterSets(t *testing.T) {
	target := hevcTarget(synthesisedHEVC(t, 1280, 720))
	units, err := New(Options{}).Generate(target, api.SlateSpan{
		FirstSegment: 4, Segments: 2, Elapsed: time.Minute,
	})
	if err != nil {
		t.Fatalf("generating HEVC slate: %v", err)
	}

	for i, unit := range units {
		for _, nalu := range splitSample(t, unit.Payload) {
			switch got := hevc.GetNaluType(nalu[0]); got {
			case hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS:
				t.Fatalf("unit %d carries an inband %s; hvc1 promises the sets out of band (PKG-1)", i, got)
			}
		}
	}
}

// TestHEVCSlateIsAPureFunctionOfItsArguments is AD-3 for the HEVC backend, held
// down by a golden the way #4's is for AVC.
//
// Two goldens rather than one, because the two appearances are two different
// claims. The first is the picture GEN-1 describes, on the one parameter-set
// shape hi265 can draw it against. The second is what a real encoder's stream
// gets — a flat mid-grey IDR with no legend — and it is committed for exactly
// the reason the first is: a change to it is a change to what every HEVC channel
// on this build actually shows, and it should cost a reviewed diff.
func TestHEVCSlateIsAPureFunctionOfItsArguments(t *testing.T) {
	span := api.SlateSpan{
		FirstSegment: 812345,
		Segments:     2,
		Elapsed:      3*time.Hour + 25*time.Minute + 45*time.Second,
	}
	for name, sets := range map[string]api.ParamSets{
		"hevc-720p25-bars": synthesisedHEVC(t, 1280, 720),
		"hevc-720p25-grey": hevcRecords(t, x265VPS8, x265SPS8, x265PPS8),
	} {
		t.Run(name, func(t *testing.T) {
			target := hevcTarget(sets)
			units, err := New(Options{}).Generate(target, span)
			if err != nil {
				t.Fatalf("generating slate: %v", err)
			}
			testgolden.Assert(t, "span", render(units))

			// A second generator, built independently and asked the same
			// question, is the closest a unit test gets to a second process. If
			// any state leaked between the two — a counter, a clock, a map walk
			// over the colour map — this is where it shows.
			second, err := New(Options{}).Generate(target, span)
			if err != nil {
				t.Fatalf("generating slate a second time: %v", err)
			}
			for i := range units {
				if !bytes.Equal(units[i].Payload, second[i].Payload) {
					t.Fatalf("unit %d differs between two generators asked the same question", i)
				}
			}
		})
	}
}

// TestTheHEVCAppearanceDegradesBeforeTheCapability is AD-3 stated as behaviour.
//
// A real encoder's stream reaches this path on every axis at once — 64-sample
// coding tree units always, ten-bit samples on an HDR ladder — and the answer is
// the same in each case: the picture becomes flat mid-grey with no legend, the
// track stays fillable, and one line says why. The alternative AD-3 rejects is
// refusing the track, which would make a 10-bit HEVC channel publish nothing at
// all through an outage rather than publish something plain.
func TestTheHEVCAppearanceDegradesBeforeTheCapability(t *testing.T) {
	for name, degraded := range map[string]struct {
		sets   api.ParamSets
		reason string
	}{
		"a 64-sample coding tree unit": {
			sets:   hevcRecords(t, x265VPS8, x265SPS8, x265PPS8),
			reason: "64-sample coding tree unit",
		},
		"ten-bit samples": {
			sets:   hevcRecords(t, x265VPS10, x265SPS10, x265PPS10),
			reason: "10-bit luma",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var lines strings.Builder
			options := Options{Logger: slog.New(slog.NewTextHandler(&lines, nil))}
			target := hevcTarget(degraded.sets)

			generator := New(options)
			if !generator.Supports(target) {
				t.Fatal("the track is refused rather than degraded; a plain picture on the grid " +
					"is a filled position and an unfillable track publishes nothing (AD-3)")
			}
			units, err := generator.Generate(target, api.SlateSpan{
				FirstSegment: 7, Segments: 1, Elapsed: 90 * time.Second,
			})
			if err != nil {
				t.Fatalf("filling a degraded Configuration: %v", err)
			}
			if len(units) != 50 {
				t.Errorf("a 2 s segment at 25 fps holds %d units, want 50", len(units))
			}

			// One line, naming the field of the sequence parameter set that took
			// the bars away. An operator looking at grey where they configured
			// bars has to be able to find out why without reading this file.
			logged := lines.String()
			if got := strings.Count(logged, "degraded to flat grey"); got != 1 {
				t.Errorf("the degrade logged %d lines, want exactly one per Configuration:\n%s", got, logged)
			}
			if !strings.Contains(logged, degraded.reason) {
				t.Errorf("the line does not name %q:\n%s", degraded.reason, logged)
			}

			// A second span on the same generator must not log again: the fact
			// is a property of the Configuration and the backend is cached.
			if _, err := generator.Generate(target, api.SlateSpan{FirstSegment: 8, Segments: 1}); err != nil {
				t.Fatalf("filling the same Configuration again: %v", err)
			}
			if got := strings.Count(lines.String(), "degraded to flat grey"); got != 1 {
				t.Errorf("a second span logged the degrade again (%d lines); it is once per Configuration", got)
			}
		})
	}
}

// TestTheDegradedHEVCPictureIsFlatMidGrey decodes the degraded appearance and
// looks at it, which the golden above cannot do.
//
// Eight-bit only, and the reason is worth stating: hi265's decoder is 8-bit
// 4:2:0 by design, so the ten-bit half of this claim cannot be checked in
// process. It was checked against ffmpeg's decoder instead and the run is
// recorded in docs/internal/archive/m3-codecs-hdr-verification.md — fifty frames from
// the ten-bit fixture above, zero decode errors, every sample of every frame
// exactly 512.
func TestTheDegradedHEVCPictureIsFlatMidGrey(t *testing.T) {
	target := hevcTarget(hevcRecords(t, x265VPS8, x265SPS8, x265PPS8))
	units, err := New(Options{}).Generate(target, api.SlateSpan{
		FirstSegment: 3, Segments: 1, Elapsed: time.Minute,
	})
	if err != nil {
		t.Fatalf("generating a degraded HEVC slate: %v", err)
	}

	frames := decodeSpan(t, target.ParamSets, units)
	if len(frames) != 50 {
		t.Fatalf("decoded %d frames, want 50", len(frames))
	}
	for i, frame := range frames {
		histogram := lumaHistogram(frame)
		if len(histogram) != 1 {
			t.Fatalf("frame %d carries %d distinct luma values; the degraded picture is flat", i, len(histogram))
		}
		for value := range histogram {
			if value != 128 {
				t.Errorf("frame %d is flat %d rather than mid-grey 128", i, value)
			}
		}
	}
}

// TestAWeightedPredictionStreamIsFilled is #111 closed: x265 at its defaults
// sets weighted_pred_flag, a P slice against it owes a pred_weight_table
// (ISO/IEC 23008-2 7.3.6.1), and hi265 v0.6.0 writes one. The decode is the
// proof, since a P-skip that omitted the table would desynchronise the decoder
// at the first coding unit rather than look slightly wrong.
func TestAWeightedPredictionStreamIsFilled(t *testing.T) {
	target := hevcTarget(hevcRecords(t, x265DefaultVPS, x265DefaultSPS, x265DefaultPPS))
	units, err := New(Options{}).Generate(target, api.SlateSpan{
		FirstSegment: 3, Segments: 1, Elapsed: time.Minute,
	})
	if err != nil {
		t.Fatalf("filling against x265's default parameter sets: %v", err)
	}

	frames := decodeSpan(t, target.ParamSets, units)
	if len(frames) != 50 {
		t.Fatalf("decoded %d frames, want 50", len(frames))
	}
	for i, frame := range frames {
		if histogram := lumaHistogram(frame); len(histogram) != 1 || histogram[128] == 0 {
			t.Fatalf("frame %d decoded to luma %v; the 64-sample coding tree makes this slate flat mid-grey",
				i, histogram)
		}
	}
}

// TestAnHEVCStreamSlateCannotMatchIsRefusedByName covers the refusals the codec
// name does not reach. Each of these is a real stream somewhere, and each of
// them would otherwise become a wrong picture or a failed fill several stages
// downstream — where the honest answer is that the track is DEGRADED and never
// FILLER (#24).
func TestAnHEVCStreamSlateCannotMatchIsRefusedByName(t *testing.T) {
	cases := map[string]struct {
		target api.SlateTarget
		names  string
	}{
		"interlaced field coding": {
			target: hevcTarget(hevcRecords(t, x265InterlacedVPS, x265InterlacedSPS, x265InterlacedPPS)),
			names:  "interlaced",
		},
		"no video parameter set": {
			target: hevcTarget(hevcRecords(t, x265SPS8, x265PPS8)),
			names:  "VPS",
		},
		"no picture parameter set": {
			target: hevcTarget(hevcRecords(t, x265VPS8, x265SPS8)),
			names:  "PPS",
		},
		"an unparseable sequence parameter set": {
			target: hevcTarget(api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{
				mustHex(t, x265VPS8), {0x42, 0x01, 0xff}, mustHex(t, x265PPS8),
			}}),
			names: "SPS",
		},
	}
	// The grid refusals are the AVC ones and are shared code, so one is enough
	// to show the arm reaches them rather than skipping to the encoder.
	fractional := hevcTarget(synthesisedHEVC(t, 1280, 720))
	fractional.Grid.SegmentDuration = 480001
	cases["a segment that does not hold whole frames"] = struct {
		target api.SlateTarget
		names  string
	}{target: fractional, names: "whole"}

	for name, refused := range cases {
		t.Run(name, func(t *testing.T) {
			generator := New(Options{})
			if generator.Supports(refused.target) {
				t.Fatal("claimed as supported")
			}
			units, err := generator.Generate(refused.target, api.SlateSpan{FirstSegment: 1, Segments: 1})
			if units != nil {
				t.Errorf("produced %d units alongside its refusal", len(units))
			}
			if !errors.Is(err, api.ErrUnsupportedCodec) {
				t.Fatalf("error = %v, want it to match api.ErrUnsupportedCodec", err)
			}
			if !strings.Contains(err.Error(), refused.names) {
				t.Errorf("error = %q, want it to name %q", err, refused.names)
			}
		})
	}
}

func mustHex(t *testing.T, encoded string) []byte {
	t.Helper()
	record, err := hex.DecodeString(encoded)
	if err != nil {
		t.Fatalf("the fixture %q is not hexadecimal: %v", encoded, err)
	}
	return record
}

// TestTheHEVCRefusalsAreTheOnesHi265Makes is the guard on a mirror.
//
// supportedHEVC and patternRefusal restate hi265's own validateSPSPPS,
// validateGraySPSPPS and validateSPSPPSForIDR, because those are reached only by
// encoding a frame and both decisions have to be taken before one is encoded —
// Supports must not cost a frame, and a degrade that was discovered by a failed
// encode would be a failed fill. A restatement drifts, so this puts the same
// parameter sets through the mirror and through the library and fails when they
// disagree in either direction.
//
// The two directions mean different things. A stream this package refuses that
// hi265 would have coded is filler nobody gets for no reason. A stream this
// package accepts that hi265 refuses is a fill that fails at the moment a
// channel is concealing an input loss, which is the worse of the two.
func TestTheHEVCRefusalsAreTheOnesHi265Makes(t *testing.T) {
	sets := synthesisedHEVC(t, 320, 240)
	_, spsRecords, ppsRecords, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("splitting hi265's own triple: %v", err)
	}

	base := func(t *testing.T) (*hevc.SPS, *hevc.PPS) {
		t.Helper()
		sps, err := hevc.ParseSPSNALUnit(spsRecords[0])
		if err != nil {
			t.Fatalf("parsing the SPS: %v", err)
		}
		pps, err := hevc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*hevc.SPS{uint32(sps.SpsID): sps})
		if err != nil {
			t.Fatalf("parsing the PPS: %v", err)
		}
		return sps, pps
	}

	// One mutation per field either decision reads. The values are the ones a
	// real stream carries rather than arbitrary ones, so a case that stopped
	// mattering would be obvious.
	mutations := map[string]func(*hevc.SPS, *hevc.PPS){
		"unmodified":          nil,
		"weighted prediction": func(_ *hevc.SPS, p *hevc.PPS) { p.WeightedPredFlag = true },
		"transquant bypass":   func(_ *hevc.SPS, p *hevc.PPS) { p.TransquantBypassEnabledFlag = true },
		"pcm":                 func(s *hevc.SPS, _ *hevc.PPS) { s.PCMEnabledFlag = true },
		"tiles and wavefront": func(_ *hevc.SPS, p *hevc.PPS) { p.TilesEnabledFlag, p.EntropyCodingSyncEnabledFlag = true, true },
		"tiles alone":         func(_ *hevc.SPS, p *hevc.PPS) { p.TilesEnabledFlag = true },
		"wavefront alone":     func(_ *hevc.SPS, p *hevc.PPS) { p.EntropyCodingSyncEnabledFlag = true },
		"a chroma QP offset list": func(_ *hevc.SPS, p *hevc.PPS) {
			p.RangeExtension = &hevc.RangeExtension{ChromaQpOffsetListEnabledFlag: true}
		},
		"ten-bit luma":   func(s *hevc.SPS, _ *hevc.PPS) { s.BitDepthLumaMinus8 = 2 },
		"ten-bit chroma": func(s *hevc.SPS, _ *hevc.PPS) { s.BitDepthChromaMinus8 = 2 },
		"4:2:2 chroma":   func(s *hevc.SPS, _ *hevc.PPS) { s.ChromaFormatIDC = 2 },
		"scaling lists":  func(s *hevc.SPS, _ *hevc.PPS) { s.ScalingListEnabledFlag = true },
		"persistent Rice": func(s *hevc.SPS, _ *hevc.PPS) {
			s.RangeExtension = &hevc.SPSRangeExtension{PersistentRiceAdaptationEnabledFlag: true}
		},
		"extended precision": func(s *hevc.SPS, _ *hevc.PPS) {
			s.RangeExtension = &hevc.SPSRangeExtension{ExtendedPrecisionProcessingFlag: true}
		},
		"a 64-sample coding tree": func(s *hevc.SPS, _ *hevc.PPS) { s.Log2DiffMaxMinLumaCodingBlockSize = 2 },
		"a 32-sample coding tree": func(s *hevc.SPS, _ *hevc.PPS) { s.Log2DiffMaxMinLumaCodingBlockSize = 1 },
	}

	grid, colours := uniformGrid(20, 15, yuv.Color{Y: 128, Cb: 128, Cr: 128})
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			sps, pps := base(t)
			if mutate != nil {
				mutate(sps, pps)
			}

			// The capability: a slate needs a grey IDR and a P-skip, so hi265
			// refusing either is a track this package must refuse.
			_, greyErr := h265.EncodeGrayIDRSliceFromSPSPPS(sps, pps)
			_, skipErr := h265.EncodePSkipSliceFromSPSPPS(sps, pps, 1)
			library := greyErr != nil || skipErr != nil
			mirror := supportedHEVC(sps, pps) != nil
			if library != mirror {
				t.Fatalf("hi265 refuses=%v (grey %v, P-skip %v) but supportedHEVC refuses=%v",
					library, greyErr, skipErr, mirror)
			}
			if library {
				return
			}

			// The appearance: hi265 refusing the pattern IDR is a Configuration
			// that has to fall back to grey.
			_, patternErr := h265.EncodeIDRSliceFromSPSPPS(sps, pps, grid, colours)
			if why := patternRefusal(sps); (patternErr != nil) != (why != "") {
				t.Errorf("hi265's pattern encoder says %v but patternRefusal says %q", patternErr, why)
			}
		})
	}
}

// TestAnHEVCSpanReusesOneSegmentOfFrames is the O(1) claim for HEVC: a filler
// span's coded pictures are a property of the Configuration and not of how long
// the input has been gone.
//
// It is stated over the coded pictures where the AVC twin states it over the
// payload buffers, and the difference is GEN-6. Every HEVC sample now opens with
// its own Time Code SEI, so every payload genuinely is a distinct buffer and
// pointer identity across a span would be false for a reason that has nothing to
// do with encoding. What must stay constant is the work — one segment of coded
// slices, whatever the span's length — so the assertion is that the picture at
// frame f of every segment is the very picture the cache holds for frame f, plus
// the part a byte comparison cannot see, because a re-encode produces the same
// bytes: pointer identity of what the cache still holds at the end.
//
// Counting *distinct* pictures would be the wrong measure and it is worth saying
// why, because it is the obvious thing to write. A segment of fifty holds
// seventeen distinct coded slices here, not fifty: hi265 masks the picture order
// count to the width log2_max_pic_order_cnt_lsb_minus4 declares, and a sequence
// parameter set with the minimum sixteen-picture count wraps three times inside
// a two-second segment at 25 fps, so most P-skips are byte-identical to one
// earlier in the same segment. That is correct — the standard derives the high
// bits from the picture before (8.3.1) — and it means a distinct count measures
// the parameter sets rather than the cache.
func TestAnHEVCSpanReusesOneSegmentOfFrames(t *testing.T) {
	target := hevcTarget(synthesisedHEVC(t, 1280, 720))
	backend, err := prepareHEVC(Options{}, target)
	if err != nil {
		t.Fatalf("preparing the HEVC backend: %v", err)
	}
	const elapsed = 90 * time.Second
	idr, pskip, err := backend.frames(elapsed)
	if err != nil {
		t.Fatalf("encoding the segment's frames: %v", err)
	}

	const framesPerSegment = 50
	for _, segments := range []int64{1, 30, 300} {
		units, err := backend.units(target, api.SlateSpan{
			FirstSegment: 4, Segments: segments, Elapsed: elapsed,
		})
		if err != nil {
			t.Fatalf("generating %d segments: %v", segments, err)
		}
		if int64(len(units)) != segments*framesPerSegment {
			t.Fatalf("a %d-segment span holds %d units, want %d",
				segments, len(units), segments*framesPerSegment)
		}
		for i, unit := range units {
			coded := idr
			if frame := i % framesPerSegment; frame > 0 {
				coded = pskip[frame-1]
			}
			// The cache holds each picture already framed as a sample, so the
			// comparison is against the tail of the payload the timecode was
			// prepended to.
			if !bytes.HasSuffix(unit.Payload, coded) {
				t.Fatalf("frame %d of a %d-segment span is not the picture the cache holds for its position",
					i, segments)
			}
		}
	}

	again, againSkips, err := backend.frames(elapsed)
	if err != nil {
		t.Fatalf("re-reading the cached frames: %v", err)
	}
	if &again[0] != &idr[0] || &againSkips[0][0] != &pskip[0][0] {
		t.Error("three hundred segments re-encoded the pictures they were supposed to repeat")
	}
}

// TestRepeatHEVCContinuesTheLastPicturesOrderCount is GEN-8's pad for HEVC.
//
// The picture order count is the whole assertion. A run that restarted it would
// put two pictures with the same count in the decoded picture buffer, which is
// the HEVC shape of the gap_in_frame_num RepeatAVC exists to avoid, and the
// symptom would be a decoder rejecting a frame rather than an error anyone here
// could see. So the count is read back out of the coded slice headers.
func TestRepeatHEVCContinuesTheLastPicturesOrderCount(t *testing.T) {
	sets := synthesisedHEVC(t, 320, 240)
	_, spsRecords, ppsRecords, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("splitting the triple: %v", err)
	}
	sps, err := hevc.ParseSPSNALUnit(spsRecords[0])
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}
	pps, err := hevc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*hevc.SPS{uint32(sps.SpsID): sps})
	if err != nil {
		t.Fatalf("parsing the PPS: %v", err)
	}

	// The frame to continue: the fifth picture of a run, so its count is five
	// and a repeat that restarted at zero would be visible rather than lucky.
	slice, err := h265.EncodePSkipSliceFromSPSPPS(sps, pps, 5)
	if err != nil {
		t.Fatalf("coding the picture to repeat: %v", err)
	}
	last := avc.ConvertByteStreamToNaluSample(slice)

	repeats, err := RepeatHEVC(sets, last, 3)
	if err != nil {
		t.Fatalf("repeating it: %v", err)
	}
	if len(repeats) != 3 {
		t.Fatalf("asked for 3 repeats and got %d", len(repeats))
	}

	spsMap := map[uint32]*hevc.SPS{uint32(sps.SpsID): sps}
	ppsMap := map[uint32]*hevc.PPS{pps.PicParameterSetID: pps}
	for i, repeat := range repeats {
		nalus := splitSample(t, repeat)
		if len(nalus) != 1 {
			t.Fatalf("repeat %d carries %d NAL units, want one coded slice", i, len(nalus))
		}
		if got := hevc.GetNaluType(nalus[0][0]); got != hevc.NALU_TRAIL_R {
			t.Errorf("repeat %d is a %s, want %s", i, got, hevc.NALU_TRAIL_R)
		}
		header, err := hevc.ParseSliceHeader(nalus[0], spsMap, ppsMap)
		if err != nil {
			t.Fatalf("parsing repeat %d: %v", i, err)
		}
		// HEVC counts pictures, so the stride is one. AVC's is two on
		// pic_order_cnt_lsb, and reading that across is the mistake this
		// assertion exists for.
		if want := uint16(6 + i); header.PicOrderCntLsb != want {
			t.Errorf("repeat %d has picture order count %d, want %d",
				i, header.PicOrderCntLsb, want)
		}
	}

	// Nothing to repeat is not a failure, for Generate's empty-span reason.
	if got, err := RepeatHEVC(sets, last, 0); got != nil || err != nil {
		t.Errorf("RepeatHEVC over zero frames = %d payloads, %v; want none and no error", len(got), err)
	}
	// And a sample carrying no coded slice is refused rather than guessed at.
	if _, err := RepeatHEVC(sets, []byte{0x00, 0x00, 0x00, 0x02, 0x40, 0x01}, 2); !errors.Is(err, api.ErrUnsupportedCodec) {
		t.Errorf("a sample with no coded slice returned %v, want api.ErrUnsupportedCodec", err)
	}
}

// TestARefusedTrackSaysWhyOnce covers the half of #111 this repository could
// fix while hi265 v0.5.0 coded no P-skip against a weighted-pred PPS.
//
// api.SlateGenerator answers Supports with a bool, so the refusal sentence
// backendFor composes — which names the interlaced flag, or the missing
// parameter set — died at the interface boundary. What reached the operator was
// a DEGRADED track and a run of EXT-X-GAP with nothing anywhere saying that one
// bit in one parameter set is the cause, or that it is fixable at the encoder.
// hi265 v0.6.0 closed the upstream half, so the refusal here is interlacing.
func TestARefusedTrackSaysWhyOnce(t *testing.T) {
	var lines strings.Builder
	generator := New(Options{Logger: slog.New(slog.NewTextHandler(&lines, nil))})
	target := hevcTarget(hevcRecords(t, x265InterlacedVPS, x265InterlacedSPS, x265InterlacedPPS))

	if generator.Supports(target) {
		t.Fatal("x265's interlaced parameter sets have no progressive slate: this target is the refusal, not a fill")
	}

	logged := lines.String()
	for _, want := range []string{"no filler", string(target.Track), "interlaced"} {
		if !strings.Contains(logged, want) {
			t.Errorf("the refusal logged %q, which does not name %q. An operator reading the log "+
				"during an outage has only this line to tell a configuration they can fix from a "+
				"fault they cannot (#111)", logged, want)
		}
	}

	// Asked again, as a second Configuration opening the same track would, it
	// says so again — and says it once each time, not once per position.
	before := strings.Count(logged, "no filler")
	generator.Supports(target)
	if after := strings.Count(lines.String(), "no filler"); after != before+1 {
		t.Errorf("a second Supports call logged %d lines in total, want %d: the refusal is one line "+
			"per ask, and adoptFills asks once per track per Configuration", after, before+1)
	}
}
