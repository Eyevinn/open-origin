package slate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// GEN-5's HEVC half, read as tests: what a channel that declared `codec: hevc`
// and nothing else opens its Configuration on, and what has to be true of those
// three records before a node goes on air with them.
//
// The AVC twin is avc_test.go's TestASynthesisedConfigurationIsOneThisPackageCanFill,
// and the claims are deliberately the same three: the sets describe the size the
// operator declared, this package can fill a track that carries them, and the
// frames it produces decode under them. What is added here is the fourth, which
// AVC states in prose and this states as a committed fixture — the records are
// byte-stable, so a restart projects the ConfigID it opened with rather than
// minting one every time the process comes up.

// TestASynthesisedHEVCConfigurationIsOneThisPackageCanFill is the whole of the
// cold start's contract in one run: synthesise, describe, fill, decode.
//
// The appearance assertion at the end is the one that is not shared with AVC and
// is the happier half of #101's finding. hi265's pattern encoder writes 16-sample
// coding tree blocks and x265 writes 64 at every preset, so every *live* HEVC
// stream degrades to a flat grey IDR — a cold-started one is the single case
// where an HEVC channel shows the bars and the outage clock GEN-1 describes, and
// a change that quietly lost them would otherwise pass every test in this file.
func TestASynthesisedHEVCConfigurationIsOneThisPackageCanFill(t *testing.T) {
	const width, height = 1280, 720
	rate := api.Rational{Num: 25, Den: 1}

	sets, err := SynthesiseHEVC(width, height, rate)
	if err != nil {
		t.Fatalf("synthesising %dx%d at %d/%d: %v", width, height, rate.Num, rate.Den, err)
	}
	if sets.Codec != api.CodecHEVC {
		t.Errorf("the synthesised sets name codec %q, want %q", sets.Codec, api.CodecHEVC)
	}

	// This repository's own splitter, and not hi265's or mp4ff's, because a
	// synthesised epoch takes the ordinary path through the packager: it is
	// stored, an init is built from it, and an arriving epoch is compared
	// against it, all by code that reads records through internal/paramsets.
	vps, sps, pps, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("this repository's splitter refused the synthesised triple: %v", err)
	}
	if len(vps) != 1 || len(sps) != 1 || len(pps) != 1 {
		t.Fatalf("the synthesised triple is %d VPS, %d SPS and %d PPS, want one of each",
			len(vps), len(sps), len(pps))
	}
	w, h, err := paramsets.VideoDimensions(sets)
	if err != nil {
		t.Fatalf("reading the dimensions of the synthesised triple: %v", err)
	}
	if w != width || h != height {
		t.Errorf("the synthesised SPS declares %dx%d, want the declared %dx%d — a cold start "+
			"derives its Configuration from the configuration and never from a default",
			w, h, width, height)
	}

	target := hevcTarget(sets)
	generator := New(Options{})
	if !generator.Supports(target) {
		t.Fatal("a track carrying the synthesised sets cannot be filled, so the channel would " +
			"open a Configuration in order to serve nothing")
	}

	units, err := generator.Generate(target, api.SlateSpan{FirstSegment: 900, Segments: 1})
	if err != nil {
		t.Fatalf("filling the synthesised Configuration: %v", err)
	}
	frames := decodeSpan(t, sets, units)
	if len(frames) != 50 {
		t.Fatalf("decoded %d frames from a 2 s segment at 25 fps, want 50", len(frames))
	}
	if got := len(lumaHistogram(frames[0])); got < 2 {
		t.Errorf("the synthesised Configuration's IDR carries %d distinct luma values, want the "+
			"bars: a cold start is the one HEVC case hi265's pattern encoder can draw, and a "+
			"flat picture here means it stopped drawing them", got)
	}
}

// TestASynthesisedHEVCConfigurationIsStableAcrossRestarts is generation.go's
// documented property (`synthesise`), asserted twice over: two calls in one
// process agree, and both agree with what was committed when this was written.
//
// The second half is why the golden exists. Two calls agreeing catches a clock
// or a counter leaking into the derivation; only a committed fixture catches the
// case that actually costs an operator something, which is a library bump or a
// parameter edit that changes the records for everybody. A node that came up
// after such a change would project a ConfigID against records that no longer
// match, mint a new Configuration, and hand every player a new init segment for
// a restart that changed nothing an operator asked for.
func TestASynthesisedHEVCConfigurationIsStableAcrossRestarts(t *testing.T) {
	const width, height = 1280, 720
	rate := api.Rational{Num: 25, Den: 1}

	sets, err := SynthesiseHEVC(width, height, rate)
	if err != nil {
		t.Fatalf("synthesising %dx%d: %v", width, height, err)
	}
	again, err := SynthesiseHEVC(width, height, rate)
	if err != nil {
		t.Fatalf("synthesising the same Configuration a second time: %v", err)
	}
	for i := range sets.Records {
		if !bytes.Equal(sets.Records[i], again.Records[i]) {
			t.Fatalf("record %d differs between two syntheses of one declaration; a restart "+
				"would mint a new ConfigID and hand every player a new init", i)
		}
	}
	testgolden.Assert(t, "hevc-720p25", renderRecords(sets))
}

// TestASynthesisedHEVCConfigurationRefusesWhatItCannotCode: a declared format
// hi265 cannot code is refused here, by name and categorically, rather than
// becoming a channel that opens and never fills.
//
// The width cases are the constraint hi265 states and this repository's schema
// does not: pic_width_in_luma_samples must be a multiple of MinCbSizeY and the
// smallest legal one is 8 (ISO/IEC 23008-2 7.4.3.2.1), and hi265's generator
// emits no conformance window to make up the difference. 1366x768 is the one an
// operator actually types — it is the panel size of a decade of laptops and the
// only common broadcast-adjacent width that is not a multiple of 8.
func TestASynthesisedHEVCConfigurationRefusesWhatItCannotCode(t *testing.T) {
	for _, unfillable := range []struct {
		reason        string
		width, height int
		rate          api.Rational
	}{
		{reason: "a width that is not a multiple of 8", width: 1366, height: 768,
			rate: api.Rational{Num: 25, Den: 1}},
		{reason: "a height that is not a multiple of 8", width: 1280, height: landscapeOdd,
			rate: api.Rational{Num: 25, Den: 1}},
		{reason: "no declared size at all", width: 0, height: 0,
			rate: api.Rational{Num: 25, Den: 1}},
		{reason: "no frame rate", width: 1280, height: 720, rate: api.Rational{}},
	} {
		t.Run(unfillable.reason, func(t *testing.T) {
			_, err := SynthesiseHEVC(unfillable.width, unfillable.height, unfillable.rate)
			if !errors.Is(err, api.ErrUnsupportedCodec) {
				t.Errorf("SynthesiseHEVC returned %v, want it to carry api.ErrUnsupportedCodec so a "+
					"caller has one categorical test for %q", err, unfillable.reason)
			}
		})
	}
}

// landscapeOdd is a height that is even — so 4:2:0 chroma is happy with it — and
// not a multiple of 8. It exists so the height case above cannot be read as a
// test of oddness, which is a weaker constraint that AVC has and HEVC does not.
const landscapeOdd = 722

// TestTheSynthesisedHEVCSetsAreTheOnesTheGuideDescribes pins the three facts the
// user guide's cold-start section states about an HEVC declaration, so a change
// to any of them fails here rather than in a paragraph nobody re-reads.
//
// Each is a fact an operator plans against. 8-bit 4:2:0 is why a 10-bit HDR
// channel has no cold start to declare. The colour description is the one thing
// this function claims that the operator did not, so the guide names it. And the
// level is the surprise: hi265 writes general_level_idc = 90 at every size and
// every rate, where hi264 computes one, so a cold-started HEVC channel above
// 1280x720p25 advertises a level below the one its own pictures need.
func TestTheSynthesisedHEVCSetsAreTheOnesTheGuideDescribes(t *testing.T) {
	sets, err := SynthesiseHEVC(1280, 720, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising 1280x720: %v", err)
	}
	_, spsRecords, ppsRecords, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("splitting the synthesised triple: %v", err)
	}
	sps, err := hevc.ParseSPSNALUnit(spsRecords[0])
	if err != nil {
		t.Fatalf("parsing the synthesised SPS: %v", err)
	}
	pps, err := hevc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*hevc.SPS{uint32(sps.SpsID): sps})
	if err != nil {
		t.Fatalf("parsing the synthesised PPS: %v", err)
	}

	if sps.BitDepthLumaMinus8 != 0 || sps.BitDepthChromaMinus8 != 0 {
		t.Errorf("the synthesised SPS states %d-bit luma and %d-bit chroma, want 8-bit both: the "+
			"declaration has no way to ask for anything else and the guide says so",
			8+sps.BitDepthLumaMinus8, 8+sps.BitDepthChromaMinus8)
	}
	if sps.ChromaFormatIDC != 1 {
		t.Errorf("the synthesised SPS states chroma_format_idc %d, want 1 (4:2:0)", sps.ChromaFormatIDC)
	}
	if sps.VUI == nil || !sps.VUI.ColourDescriptionFlag {
		t.Fatal("the synthesised SPS carries no colour description; a Configuration that " +
			"describes no colour hands a renderer nothing to render by (ISO/IEC 23008-2 E.3.1 " +
			"defaults an absent description to 2, unspecified, and not to BT.601)")
	}
	if got := [3]byte{sps.VUI.ColourPrimaries, sps.VUI.TransferCharacteristics, sps.VUI.MatrixCoefficients}; got != [3]byte{1, 1, 1} {
		t.Errorf("the synthesised SPS states primaries/transfer/matrix %v, want BT.709 (1, 1, 1)", got)
	}
	if sps.VUI.VideoFullRangeFlag {
		t.Error("the synthesised SPS states full-range video, want limited")
	}

	// The two flags a filler run depends on, asserted here as well as through
	// Supports above, because these are the exact two a real x265 stream trips
	// (#101): weighted prediction makes a P-skip uncodable and costs the
	// capability, and a 64-sample coding tree block costs the picture.
	if pps.WeightedPredFlag {
		t.Error("the synthesised PPS sets weighted_pred_flag, so the Configuration this " +
			"channel opens on could not be filled at all (#111)")
	}
	if got := 1 << (sps.Log2MinLumaCodingBlockSizeMinus3 + 3 + sps.Log2DiffMaxMinLumaCodingBlockSize); got != ctu {
		t.Errorf("the synthesised SPS states a %d-sample coding tree block, want %d — the "+
			"pattern encoder draws bars at %d and nothing else", got, ctu, ctu)
	}

	if got := sps.ProfileTierLevel.GeneralLevelIDC; got != hi265FixedLevel {
		t.Errorf("the synthesised SPS states general_level_idc %d, want %d; hi265 v0.5.0 writes "+
			"one level at every size and rate, and the guide's size ceiling is derived from "+
			"which one", got, hi265FixedLevel)
	}
}

// hi265FixedLevel is the general_level_idc hi265 v0.5.0 writes unconditionally:
// 90, which is Level 3.0 (the value is thirty times the level number, ISO/IEC
// 23008-2 A.4.1). Level 3.0 carries 983,040 luma samples per picture and
// 33,177,600 per second, so 1280x720p25 fits inside it and 1920x1080p25 and
// 1280x720p50 do not.
const hi265FixedLevel = 90

// renderRecords describes a parameter-set triple the way a golden should read:
// the codec, one line per record naming its NAL unit type and its bytes, and a
// digest over the whole thing so a change nobody looked at still fails.
//
// The bytes are in full rather than as a digest, unlike the span goldens beside
// this one. A parameter set is forty bytes and it is the *content* under review
// — a reviewer looking at this diff wants to see which field moved, and can put
// the hex through a parser to find out.
func renderRecords(sets api.ParamSets) []byte {
	var out strings.Builder
	whole := sha256.New()

	fmt.Fprintf(&out, "codec: %s\n%d records\n\n", sets.Codec, len(sets.Records))
	for i, record := range sets.Records {
		whole.Write(record)
		kind := "?"
		if len(record) > 0 {
			kind = hevc.GetNaluType(record[0]).String()
		}
		fmt.Fprintf(&out, "%d  %-16s  %3d bytes  %s\n", i, kind, len(record), hex.EncodeToString(record))
	}

	fmt.Fprintf(&out, "\nrecords sha256: %s\n", hex.EncodeToString(whole.Sum(nil)))
	return []byte(out.String())
}
