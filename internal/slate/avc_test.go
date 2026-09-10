package slate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/decoder"
	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/bits"

	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// live720SPS/PPS are real, parseable AVC parameter sets for a 1280x720 High
// profile stream — the same bytes internal/channel's reconfigure fixture
// carries, copied rather than imported: each package in this tree keeps its own
// literal fixture bytes rather than coupling to another's test file.
//
// They stand in for a live encoder's sets throughout, which is the whole point:
// every assertion below is about slate matching bytes it did not choose.
var (
	live720SPS = []byte{
		0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x40, 0x50, 0x05, 0xbb, 0x01, 0x10,
		0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83,
		0x19, 0x60,
	}
	live720PPS = []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}
)

// liveTarget is a 25 fps, 2 s-segment Configuration on TIME-1's 240000
// timescale — the grid the rest of the pipeline is tested on.
func liveTarget() api.SlateTarget {
	return api.SlateTarget{
		Track:     "video",
		Timescale: 240000,
		Grid: api.GridConfig{
			SegmentDuration: 480000,
			Timescale:       240000,
			FrameRate:       api.Rational{Num: 25, Den: 1},
		},
		ParamSets: api.ParamSets{
			Codec:   api.CodecAVC,
			Records: [][]byte{live720SPS, live720PPS},
		},
	}
}

// TestASlateOnlySpanBuildsTheLiveInit is GEN-4's requirement stated as an
// assertion on bytes: the init segment a slate-only channel produces is the one
// live media of the same Configuration produces, with nothing to compare beyond
// "are these the same bytes".
//
// It is two claims, and both are needed. The first is that the generator carries
// the live parameter sets out rather than inventing its own, which is what makes
// the two inits the same object rather than two objects that happen to agree.
// The second is that the frames it coded actually decode under those sets — a
// generator could pass the records through faithfully and still emit a slice
// that referenced parameters nobody sent, and the init would match while the
// picture did not.
func TestASlateOnlySpanBuildsTheLiveInit(t *testing.T) {
	target := liveTarget()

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
		t.Fatalf("generating slate: %v", err)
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
		t.Errorf("the init built from a slate-only span is %d bytes and the live one is %d;\n"+
			"a player crossing live to filler would be handed a second init (GEN-4)",
			len(filler), len(live))
	}

	// And the frames decode under exactly those sets, which is the half an init
	// comparison cannot see.
	var span bytes.Buffer
	for _, unit := range units {
		span.Write(unit.Payload)
	}
	frames, err := decoder.New().DecodeAllAVC(span.Bytes())
	if err != nil {
		t.Fatalf("decoding the filled segment: %v", err)
	}
	if len(frames) != 50 {
		t.Errorf("decoded %d frames from a 2 s segment at 25 fps, want 50", len(frames))
	}
}

// TestSlateIsAPureFunctionOfItsArguments is AD-3, held down by a golden.
//
// The fixture records every unit's grid position, framing flags and payload
// digest, so a change to one frame's bytes is a one-line diff naming the frame
// rather than a hexdump. What it asserts is regenerability: a catch-up view
// rendering this span next week, or a second node rendering it now, must produce
// these bytes and not merely equivalent ones (ARC-3, HA-4).
func TestSlateIsAPureFunctionOfItsArguments(t *testing.T) {
	target := liveTarget()
	span := api.SlateSpan{FirstSegment: 812345, Segments: 2, Elapsed: 3*time.Hour + 25*time.Minute + 45*time.Second}

	units, err := New(Options{}).Generate(target, span)
	if err != nil {
		t.Fatalf("generating slate: %v", err)
	}
	testgolden.Assert(t, "avc-720p25-bars", render(units))

	// A second generator, built independently and asked the same question, is
	// the closest a unit test gets to a second process. If any state leaked
	// between the two — a counter, a clock, a map walk — this is where it shows.
	second, err := New(Options{}).Generate(target, span)
	if err != nil {
		t.Fatalf("generating slate a second time: %v", err)
	}
	for i := range units {
		if !bytes.Equal(units[i].Payload, second[i].Payload) {
			t.Fatalf("unit %d differs between two generators asked the same question", i)
		}
	}
}

// TestTheOverlayClockIsTheParameterAndNothingElse is the other half of AD-3: the
// only thing that may change the picture is the value the caller passed.
func TestTheOverlayClockIsTheParameterAndNothingElse(t *testing.T) {
	target := liveTarget()
	generator := New(Options{})

	frameAt := func(elapsed time.Duration) []byte {
		t.Helper()
		units, err := generator.Generate(target, api.SlateSpan{FirstSegment: 1, Segments: 1, Elapsed: elapsed})
		if err != nil {
			t.Fatalf("generating slate at %s: %v", elapsed, err)
		}
		return units[0].Payload
	}

	first := frameAt(59 * time.Second)
	if !bytes.Equal(first, frameAt(59*time.Second+900*time.Millisecond)) {
		t.Error("two instants inside the same second drew different pictures; the overlay reads seconds")
	}
	if bytes.Equal(first, frameAt(60*time.Second)) {
		t.Error("the clock did not advance across a second boundary, so the overlay is not being drawn")
	}

	// The P_Skips carry no picture, so a ticking clock must not re-encode them.
	// This is why an hour of dead air costs an hour of seconds rather than an
	// hour of frames.
	before, err := generator.Generate(target, api.SlateSpan{FirstSegment: 1, Segments: 1, Elapsed: time.Second})
	if err != nil {
		t.Fatalf("generating slate: %v", err)
	}
	after, err := generator.Generate(target, api.SlateSpan{FirstSegment: 1, Segments: 1, Elapsed: time.Hour})
	if err != nil {
		t.Fatalf("generating slate: %v", err)
	}
	if &before[1].Payload[0] != &after[1].Payload[0] {
		t.Error("a P_Skip was re-encoded when only the clock changed")
	}
}

// TestASpanReusesOneSegmentOfFrames is the O(1) claim: a filler span's frame
// buffers are a property of the Configuration, not of how long the input has
// been gone.
//
// The count is asserted by pointer identity rather than by an allocation
// benchmark, because what matters is that the same bytes are handed out, not
// that some allocation counter stayed flat — a generator that copied each frame
// would allocate per unit and still be correct, and one that re-encoded each
// frame would allocate per unit and not be.
func TestASpanReusesOneSegmentOfFrames(t *testing.T) {
	target := liveTarget()
	generator := New(Options{})

	distinct := func(segments int64) int {
		t.Helper()
		units, err := generator.Generate(target, api.SlateSpan{
			FirstSegment: 4, Segments: segments, Elapsed: 90 * time.Second,
		})
		if err != nil {
			t.Fatalf("generating %d segments: %v", segments, err)
		}
		seen := map[*byte]bool{}
		for _, unit := range units {
			seen[&unit.Payload[0]] = true
		}
		return len(seen)
	}

	// 2 s segments at 25 fps: one IDR and forty-nine P_Skips.
	const framesPerSegment = 50

	if got := distinct(1); got != framesPerSegment {
		t.Errorf("one segment holds %d distinct frame buffers, want %d", got, framesPerSegment)
	}
	// Thirty segments is the sixty seconds the acceptance criterion names.
	if got := distinct(30); got != framesPerSegment {
		t.Errorf("a 60 s span holds %d distinct frame buffers, want the same %d one segment holds",
			got, framesPerSegment)
	}
	if got := distinct(300); got != framesPerSegment {
		t.Errorf("a 600 s span holds %d distinct frame buffers, want %d — the span's cost is growing with its length",
			got, framesPerSegment)
	}
}

// TestACodecWithNoBackendIsRefusedByName is the unsupported-codec path.
//
// It is a shorter list than it was. HEVC left it when GEN-2's backend landed
// (hevc.go), which is what the seam was for; AV1 is still named in the corpus as
// GEN-9 and still refused with a sentence and a sentinel, and nothing panics.
// AAC and the nonsense codec are here for a second reason: the records handed
// over are an AVC SPS and PPS, so what each arm refuses is a target whose codec
// and whose bytes disagree, which is the shape a mislabelled Configuration takes.
func TestACodecWithNoBackendIsRefusedByName(t *testing.T) {
	generator := New(Options{})

	for _, codec := range []api.CodecID{api.CodecAV1, api.CodecAAC, "something-else"} {
		t.Run(string(codec), func(t *testing.T) {
			target := liveTarget()
			target.ParamSets.Codec = codec

			if generator.Supports(target) {
				t.Fatalf("%s is claimed as supported over an AVC stream's records", codec)
			}
			units, err := generator.Generate(target, api.SlateSpan{FirstSegment: 1, Segments: 1})
			if units != nil {
				t.Errorf("%s produced %d units alongside its refusal", codec, len(units))
			}
			if !errors.Is(err, api.ErrUnsupportedCodec) {
				t.Errorf("error = %v, want it to match api.ErrUnsupportedCodec", err)
			}
			if !strings.Contains(err.Error(), string(codec)) {
				t.Errorf("error = %q, want it to name the codec it refused", err)
			}
		})
	}
}

// TestAnAVCStreamSlateCannotMatchIsAlsoRefused covers the refusals the codec name
// does not reach. Each of these is a real stream somewhere, and each of them
// would otherwise become a panic or a wrong picture several stages downstream.
func TestAnAVCStreamSlateCannotMatchIsAlsoRefused(t *testing.T) {
	cases := map[string]func(*api.SlateTarget){
		"no records": func(target *api.SlateTarget) {
			target.ParamSets.Records = nil
		},
		"no pps": func(target *api.SlateTarget) {
			target.ParamSets.Records = [][]byte{live720SPS}
		},
		"unparseable sps": func(target *api.SlateTarget) {
			target.ParamSets.Records = [][]byte{{0x67, 0xff}, live720PPS}
		},
		"a frame rate that does not divide the timescale": func(target *api.SlateTarget) {
			target.Grid.FrameRate = api.Rational{Num: 7, Den: 1}
		},
		"a segment that does not hold whole frames": func(target *api.SlateTarget) {
			target.Grid.SegmentDuration = 480001
		},
		"no frame rate": func(target *api.SlateTarget) {
			target.Grid.FrameRate = api.Rational{}
		},
		"no timescale": func(target *api.SlateTarget) {
			target.Timescale = 0
		},
	}

	for name, break_ := range cases {
		t.Run(name, func(t *testing.T) {
			generator := New(Options{})
			target := liveTarget()
			break_(&target)

			if generator.Supports(target) {
				t.Fatal("claimed as supported")
			}
			if _, err := generator.Generate(target, api.SlateSpan{FirstSegment: 1, Segments: 1}); !errors.Is(err, api.ErrUnsupportedCodec) {
				t.Errorf("error = %v, want it to match api.ErrUnsupportedCodec", err)
			}
		})
	}
}

// TestAnEmptySpanIsNotAFailure: a caller that has just decided nothing is
// missing should not have to special-case the call.
func TestAnEmptySpanIsNotAFailure(t *testing.T) {
	units, err := New(Options{}).Generate(liveTarget(), api.SlateSpan{FirstSegment: 5, Segments: 0})
	if err != nil || units != nil {
		t.Errorf("Generate over an empty span = %d units, %v; want none and no error", len(units), err)
	}
}

// TestASolidSlateIsAlsoDecodable exercises the other pattern and the operator's
// own colour, which reach the encoder through a different path than the bars do.
func TestASolidSlateIsAlsoDecodable(t *testing.T) {
	units, err := New(Options{Pattern: PatternSolid, Colour: Colour{R: 32, G: 32, B: 48}, Label: "off air"}).
		Generate(liveTarget(), api.SlateSpan{FirstSegment: 2, Segments: 1, Elapsed: time.Minute})
	if err != nil {
		t.Fatalf("generating a solid slate: %v", err)
	}

	var span bytes.Buffer
	for _, unit := range units {
		span.Write(unit.Payload)
	}
	if _, err := decoder.New().DecodeAllAVC(span.Bytes()); err != nil {
		t.Fatalf("decoding a solid slate: %v", err)
	}
}

// BenchmarkIDR720p records what a slate frame costs against ADR-0014's ~9 ms
// hi264 datum for 1280x720. It is a benchmark rather than an assertion on
// purpose: a wall-clock threshold in a unit test fails on a loaded CI machine
// and says nothing about the code.
//
// Measured at ~13 ms on an M3 Pro, which is the datum's order and above its
// number, and the difference is accounted for rather than mysterious: the datum
// is a flat timecode frame, and this is a CABAC High-profile frame carrying an
// 8x8-granularity overlay over SMPTE bars, coded against a live encoder's
// parameter sets rather than hi264's own. It is also paid once per second of an
// outage rather than once per frame — thirteen milliseconds against a two-second
// segment is two thirds of one percent of a core, which is the number that
// matters operationally and is what BenchmarkFilledMinute below reports.
func BenchmarkIDR720p(b *testing.B) {
	target := liveTarget()
	generator := New(Options{})
	span := api.SlateSpan{FirstSegment: 1, Segments: 1}

	// The generator is warmed first, so what is measured is one IDR: the clock
	// advances a second every iteration, which is the only thing that makes the
	// cache miss. The P_Skips behind it are encoded once and never again, which
	// is the point the number would hide if they were re-encoded here.
	if _, err := generator.Generate(target, span); err != nil {
		b.Fatal(err)
	}

	for i := 0; b.Loop(); i++ {
		span.Elapsed = time.Duration(i) * time.Second
		if _, err := generator.Generate(target, span); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFilledMinute is the number that matters operationally: a whole
// sixty-second filler span, generated the way the sink asks for it.
func BenchmarkFilledMinute(b *testing.B) {
	target := liveTarget()
	generator := New(Options{})

	for b.Loop() {
		for segment := range int64(30) {
			_, err := generator.Generate(target, api.SlateSpan{
				FirstSegment: segment, Segments: 1,
				Elapsed: time.Duration(segment*2) * time.Second,
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

// render describes a span of units the way a golden should read: one line per
// unit, the payload as a digest rather than a hexdump, and a digest over the
// whole span so a change nobody looked at still fails.
func render(units []api.MediaUnit) []byte {
	var out strings.Builder
	whole := sha256.New()

	fmt.Fprintf(&out, "%d units\n\n%4s  %-13s  %-13s  %-5s  %6s  %s\n",
		len(units), "unit", "pts", "dts", "ra", "bytes", "sha256")

	for i, unit := range units {
		whole.Write(unit.Payload)
		digest := sha256.Sum256(unit.Payload)

		sets := ""
		if unit.ParamSets != nil {
			sets = fmt.Sprintf("  paramsets: %s, %d records", unit.ParamSets.Codec, len(unit.ParamSets.Records))
		}
		fmt.Fprintf(&out, "%4d  %-13d  %-13d  %-5v  %6d  %s%s\n",
			i, unit.PTS, unit.DTS, unit.RandomAccess, len(unit.Payload),
			hex.EncodeToString(digest[:8]), sets)
	}

	fmt.Fprintf(&out, "\nspan sha256: %s\n", hex.EncodeToString(whole.Sum(nil)))
	return []byte(out.String())
}

// TestTheOverlayCanBeTurnedOff is #13: filler.appearance.overlay reached
// config.Filler and was translated nowhere, so an operator who turned the clock
// off kept looking at one.
//
// Two assertions, and the second is the one that makes the first safe. The first
// says the option changes the picture at all — without it a field that is read
// and dropped passes every test that only looks at the default path. The second
// says the default path did not move: the overlay-on rendering is compared
// against #4's committed determinism golden byte for byte, because a knob whose
// "off" works by changing what "on" produces would have broken ARC-3's
// regenerability for every channel that never set it.
//
// The golden belongs to TestSlateIsAPureFunctionOfItsArguments and is read from
// its directory rather than copied into this one: two files claiming to pin one
// span's bytes are two files that can disagree, and the point here is that this
// is the same fixture and not an equivalent one.
func TestTheOverlayCanBeTurnedOff(t *testing.T) {
	target := liveTarget()
	span := api.SlateSpan{
		FirstSegment: 812345,
		Segments:     2,
		Elapsed:      3*time.Hour + 25*time.Minute + 45*time.Second,
	}

	with, err := New(Options{}).Generate(target, span)
	if err != nil {
		t.Fatalf("generating slate with the overlay: %v", err)
	}
	without, err := New(Options{Overlay: OverlayNone}).Generate(target, span)
	if err != nil {
		t.Fatalf("generating slate without the overlay: %v", err)
	}

	if bytes.Equal(with[0].Payload, without[0].Payload) {
		t.Error("overlay: none drew the same IDR as the default, so the option is still translated nowhere")
	}
	// The P_Skips carry no picture, so only the IDRs may move. A difference in
	// one of them would mean the option had reached the coding of frames it has
	// nothing to say about.
	for i := range with {
		if with[i].RandomAccess || bytes.Equal(with[i].Payload, without[i].Payload) {
			continue
		}
		t.Errorf("unit %d differs with the overlay off; it is a P_Skip and carries no picture", i)
	}

	golden := filepath.Join("testdata", "TestSlateIsAPureFunctionOfItsArguments", "avc-720p25-bars.golden")
	committed, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("reading #4's determinism golden: %v", err)
	}
	if !bytes.Equal(committed, render(with)) {
		t.Errorf("the overlay-on rendering no longer matches %s; a channel that configured "+
			"nothing draws a different picture than the one that span was committed as", golden)
	}
}

// TestASynthesisedConfigurationIsOneThisPackageCanFill is GEN-5's video half.
//
// A cold-started channel opens its Configuration on records nothing sent it, and
// three things have to be true of them or the channel is on air serving nothing:
// the sets describe the size the operator declared, this package can fill a
// track that carries them, and the frames it produces decode under them.
//
// The fourth assertion is the one GEN-5 states outright — the records are stable
// across restarts. Nothing here reads a clock or a counter, so two calls are
// byte-identical, which is what makes the ConfigID a restart projects the same
// ConfigID it opened with (ADR-0004 compares the records) and the init unchanged.
func TestASynthesisedConfigurationIsOneThisPackageCanFill(t *testing.T) {
	const width, height = 1280, 720
	rate := api.Rational{Num: 25, Den: 1}

	sets, err := SynthesiseAVC(width, height, rate)
	if err != nil {
		t.Fatalf("synthesising %dx%d at %d/%d: %v", width, height, rate.Num, rate.Den, err)
	}

	spsRecords, _, err := paramsets.SplitAVC(sets.Records)
	if err != nil {
		t.Fatalf("the synthesised records are not an SPS and a PPS: %v", err)
	}
	sps, err := avc.ParseSPSNALUnit(spsRecords[0], true)
	if err != nil {
		t.Fatalf("parsing the synthesised SPS: %v", err)
	}
	if int(sps.Width) != width || int(sps.Height) != height {
		t.Errorf("the synthesised SPS declares %dx%d, want the declared %dx%d — a cold start "+
			"derives its Configuration from the configuration and never from a default",
			sps.Width, sps.Height, width, height)
	}

	target := liveTarget()
	target.ParamSets = sets
	generator := New(Options{})
	if !generator.Supports(target) {
		t.Fatal("a track carrying the synthesised sets cannot be filled, so the channel would " +
			"open a Configuration in order to serve nothing")
	}

	units, err := generator.Generate(target, api.SlateSpan{FirstSegment: 900, Segments: 1})
	if err != nil {
		t.Fatalf("filling the synthesised Configuration: %v", err)
	}
	var span bytes.Buffer
	for _, unit := range units {
		span.Write(unit.Payload)
	}
	frames, err := decoder.New().DecodeAllAVC(span.Bytes())
	if err != nil {
		t.Fatalf("decoding the filled segment: %v", err)
	}
	if len(frames) != 50 {
		t.Errorf("decoded %d frames from a 2 s segment at 25 fps, want 50", len(frames))
	}

	again, err := SynthesiseAVC(width, height, rate)
	if err != nil {
		t.Fatalf("synthesising the same Configuration a second time: %v", err)
	}
	for i := range sets.Records {
		if !bytes.Equal(sets.Records[i], again.Records[i]) {
			t.Fatalf("record %d differs between two syntheses of one declaration; a restart "+
				"would mint a new ConfigID and hand every player a new init", i)
		}
	}
}

// TestASynthesisedConfigurationRefusesWhatItCannotCode: an operator's declared
// size that hi264 cannot code is refused here, by name and categorically, rather
// than becoming a channel that opens and never fills.
func TestASynthesisedConfigurationRefusesWhatItCannotCode(t *testing.T) {
	for _, unfillable := range []struct {
		reason        string
		width, height int
		rate          api.Rational
	}{
		{reason: "an odd coded width", width: 1281, height: 720, rate: api.Rational{Num: 25, Den: 1}},
		{reason: "no frame rate", width: 1280, height: 720, rate: api.Rational{}},
	} {
		t.Run(unfillable.reason, func(t *testing.T) {
			_, err := SynthesiseAVC(unfillable.width, unfillable.height, unfillable.rate)
			if !errors.Is(err, api.ErrUnsupportedCodec) {
				t.Errorf("SynthesiseAVC returned %v, want it to carry api.ErrUnsupportedCodec so a "+
					"caller has one categorical test for %q", err, unfillable.reason)
			}
		})
	}
}

// craftAVCSPS writes a Baseline-profile AVC sequence parameter set for a
// 1920x1088 picture cropped by the given bottom offset, through mp4ff's own EBSP
// writer.
//
// It is built rather than transcribed because the point of the fixture is that
// mp4ff *accepts* it: a hand-typed hostile set that mp4ff rejects for some
// unrelated reason makes a test that passes while asserting nothing. The
// assertion below therefore checks mp4ff's own answer first, and only then what
// this package does with it.
func craftAVCSPS(cropBottom uint) []byte {
	var out bytes.Buffer
	w := bits.NewEBSPWriter(&out)
	w.Write(0x67, 8) // nal_ref_idc 3, nal_unit_type 7
	w.Write(66, 8)   // profile_idc, Baseline
	w.Write(0, 8)    // constraint flags and reserved bits
	w.Write(31, 8)   // level_idc
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0)   // log2_max_frame_num_minus4
	w.WriteExpGolomb(2)   // pic_order_cnt_type
	w.WriteExpGolomb(1)   // max_num_ref_frames
	w.Write(0, 1)         // gaps_in_frame_num_value_allowed_flag
	w.WriteExpGolomb(119) // pic_width_in_mbs_minus1, 1920 samples
	w.WriteExpGolomb(67)  // pic_height_in_map_units_minus1, 1088 samples
	w.Write(1, 1)         // frame_mbs_only_flag
	w.Write(1, 1)         // direct_8x8_inference_flag
	w.Write(1, 1)         // frame_cropping_flag
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(cropBottom)
	w.Write(0, 1) // vui_parameters_present_flag
	w.WriteRbspTrailingBits()
	if err := w.AccError(); err != nil {
		panic("slate: the test's AVC SPS does not encode: " + err.Error())
	}
	return out.Bytes()
}

// TestASPSCroppedPastItsOwnSizeIsRefusedRatherThanAllocatedFrom is #48 on this
// path, and it is not a manifest-cosmetics problem here.
//
// A slate target's parameter sets are the live records themselves — internal/channel's
// slateTarget hands over what the demux captured, because sharing the live init
// is the whole of GEN-4 — so these bytes are as attacker-influenced as any other
// part of the transport stream. mp4ff subtracts the frame crop from an unsigned
// width without checking that it fits, so a crop larger than the picture arrives
// here as a negative int, and a negative macroblock count reaches yuv's grid as a
// negative slice length: a panic on the fill path rather than a wrong number in a
// playlist.
func TestASPSCroppedPastItsOwnSizeIsRefusedRatherThanAllocatedFrom(t *testing.T) {
	crafted := craftAVCSPS(1000)

	// Proven hostile before it is used.
	parsed, err := avc.ParseSPSNALUnit(crafted, false)
	if err != nil {
		t.Fatalf("mp4ff refused the crafted SPS, so the fixture proves nothing: %v", err)
	}
	if int(parsed.Height) >= 0 {
		t.Fatalf("the crafted SPS reports a height of %d, which has not underflowed", int(parsed.Height))
	}

	target := liveTarget()
	target.ParamSets.Records = [][]byte{crafted, live720PPS}

	if New(Options{}).Supports(target) {
		t.Error("the generator claims it can fill a track whose SPS declares a negative height")
	}
	units, err := New(Options{}).Generate(target, api.SlateSpan{
		FirstSegment: 900, Segments: 1, Elapsed: 12 * time.Second,
	})
	if err == nil {
		t.Fatalf("a crop past the picture generated %d units instead of a refusal", len(units))
	}
	if !errors.Is(err, api.ErrUnsupportedCodec) {
		t.Errorf("the refusal does not wrap ErrUnsupportedCodec, so the channel errors rather than degrading: %v", err)
	}
}

// bt709FullRangeSPS/PPS are x264's, produced for this test because no capture
// in this tree describes its colour — every one of them is an ffmpeg encode
// with no colour flags, so all of them read as "the stream said nothing" and
// none can tell a reader that consulted colour_description_present_flag from
// one that read the three values behind it. Full range as well as BT.709,
// because video_full_range_flag sits one bit in front of that flag:
//
//	ffmpeg -y -f lavfi -i "testsrc2=size=320x240:rate=25:duration=0.2" \
//	  -c:v libx264 -preset ultrafast -pix_fmt yuv420p \
//	  -x264-params "colorprim=bt709:transfer=bt709:colormatrix=bt709:fullrange=on" \
//	  -f h264 bt709.264
var (
	bt709FullRangeSPS = []byte{
		0x67, 0x42, 0xC0, 0x0D, 0xDA, 0x05, 0x07, 0xEC, 0x05, 0xB8, 0x08, 0x08,
		0x0A, 0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x64, 0x1E,
		0x28, 0x55, 0x40,
	}
	bt709FullRangePPS = []byte{0x68, 0xCE, 0x0F, 0xC8}
)

// TestTheSlateColourComesFromTheOneVUIReader: appearance.go used to be handed
// four VUI values by each backend out of its own parsed sequence parameter set,
// which meant three copies of the rule about which of those values may be
// trusted. It now asks internal/paramsets, the way internal/packager does when
// it writes the colr box and internal/preview does when it encodes a JPEG — so
// a slate cannot be drawn through a colour the init does not describe.
func TestTheSlateColourComesFromTheOneVUIReader(t *testing.T) {
	described := api.ParamSets{
		Codec:   api.CodecAVC,
		Records: [][]byte{bt709FullRangeSPS, bt709FullRangePPS},
	}
	space, valueRange, err := colorimetry(described)
	if err != nil {
		t.Fatalf("reading a BT.709 epoch: %v", err)
	}
	if space != yuv.BT709 || valueRange != yuv.FullRange {
		t.Errorf("a BT.709 full-range stream draws in %v at %v, want BT709 at FullRange", space, valueRange)
	}

	// The live fixture's VUI states no video signal type at all, so it names no
	// colour — and "unspecified" is not a matrix. BT.601 limited is the
	// convention both decoders assume when told nothing, and the only answer
	// that is not a guess from the resolution.
	space, valueRange, err = colorimetry(liveTarget().ParamSets)
	if err != nil {
		t.Fatalf("reading the live epoch: %v", err)
	}
	if space != yuv.BT601 || valueRange != yuv.LimitedRange {
		t.Errorf("a stream that named no colour draws in %v at %v, want BT601 at LimitedRange",
			space, valueRange)
	}

	// An epoch this reader cannot describe is refused rather than drawn through
	// a default, unlike internal/preview's: nothing has been decoded yet, and a
	// slate that guessed here would be a Configuration's worth of wrong colour
	// rather than one wrong picture.
	if _, _, err := colorimetry(api.ParamSets{Codec: api.CodecAVC}); err == nil ||
		!errors.Is(err, api.ErrUnsupportedCodec) {
		t.Errorf("an epoch with no records was described anyway: %v", err)
	}
}
