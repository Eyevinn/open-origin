package paramsets

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// FuzzParamSets is ING-12's continuous lane over the mp4ff wrap itself.
//
// It exists because dev-158 found that this package is where the allocations
// mp4ff v0.56.0 bounded are actually reached, and that nothing fuzzed it. Every
// init in this system — from a transport stream, from an FLV sequence header,
// from a posted CMAF header — arrives here as api.ParamSets.Records and leaves
// as integers and strings a manifest renderer writes down. So the records this
// file reads are attacker-influenced on every door, and the readers below are
// the last place a malformed one is still a []byte rather than an MPD @width.
//
// The property is that the wrap is **total**: every exported reader either
// refuses by name or returns values that have been through this package's own
// bounds. Nothing here may panic, and nothing may return a dimension outside
// boundedDimensions — which is the one contract VideoDimensions' own doc comment
// states, asserted here against inputs nobody wrote by hand.
//
// It is one target over the whole surface rather than one per reader because the
// input is the same value for all of them and a caller runs them together: a
// renderer asks for the codec string, the dimensions and the colour off one
// epoch, and the packager asks for the sampling beside them. Splitting them
// would multiply the corpus by eight and explore the same records.
//
// **Every exported reader is called, and that is the rule rather than the
// current list.** A reader added to this package and not added here is a reader
// over hostile bytes that nothing fuzzes, which is exactly the state
// internal/paramsets was in when dev-171 — an unbounded allocation reachable from
// every door — sat undiscovered behind VideoColour.
func FuzzParamSets(f *testing.F) {
	// The seeds are the real parameter sets this package's own tests carry,
	// and the three malformed shapes the v0.56.0 bump bounded. dev-158 recorded
	// that the PPS and VPS parsers mp4ff bounded are reached by nothing else
	// in this tree, so those two seeds are the only cover they have.
	for _, seed := range []struct {
		codec   string
		a, b, c []byte
	}{
		{string(api.CodecAVC), testSPS, testPPS, nil},
		{string(api.CodecHEVC), testHEVCVPS, testHEVCSPS, testHEVCPPS},
		{string(api.CodecAAC), testASC, nil, nil},
		// The v0.56.0 shapes: an SPS, a PPS and a VPS each cut short of what its
		// own headers declare, which is the shape whose declared length the
		// bump bounded. Each is the real fixture truncated, because a parser's
		// bound is only reached from a record that got far enough to be parsed.
		{string(api.CodecAVC), testSPS[:8], testPPS, nil},
		{string(api.CodecAVC), testSPS, testPPS[:3], nil},
		{string(api.CodecHEVC), testHEVCVPS[:12], testHEVCSPS, testHEVCPPS},
		{string(api.CodecHEVC), testHEVCVPS, testHEVCSPS[:12], testHEVCPPS},
		{string(api.CodecHEVC), testHEVCVPS, testHEVCSPS, testHEVCPPS[:2]},
		// An epoch with no records at all, and one whose records are the SEI
		// this splitter skips rather than the sets it wants.
		{string(api.CodecAVC), nil, nil, nil},
		{string(api.CodecAVC), []byte{0x06, 0x89}, []byte{0x06, 0x8a}, nil},
		// dev-552's HRD shapes: x264 --nal-hrd at a bit_rate_scale of 0 and of 8,
		// a NAL and a VCL HRD both in spec, and a VCL HRD declaring 1000 CPBs
		// behind a NAL one, plain and behind a chroma_format_idc mp4ff reads
		// as 3. They are what the property below is held over, so a walk that
		// lost its place in the VUI is red here before a fuzzer finds it.
		{string(api.CodecAVC), craftHRDSPS(1, &avcHRD{bitRateValueMinus1: 62499, cpbSizeValueMinus1: 249999}, nil), testPPS, nil},
		{string(api.CodecAVC), craftHRDSPS(1, &avcHRD{bitRateScale: 8, cpbSizeScale: 1, bitRateValueMinus1: 124, cpbSizeValueMinus1: 46874}, nil), testPPS, nil},
		{string(api.CodecAVC), craftHRDSPS(1, &avcHRD{bitRateScale: 8, cpbSizeScale: 1, bitRateValueMinus1: 124, cpbSizeValueMinus1: 46874},
			&avcHRD{cpbCntMinus1: 1, bitRateScale: 10, cpbSizeScale: 2, bitRateValueMinus1: 30, cpbSizeValueMinus1: 93749}), testPPS, nil},
		{string(api.CodecAVC), craftHRDSPS(1, &avcHRD{bitRateValueMinus1: 62499, cpbSizeValueMinus1: 249999},
			&avcHRD{cpbCntMinus1: 1000, bitRateValueMinus1: 1, cpbSizeValueMinus1: 1}), testPPS, nil},
		{string(api.CodecAVC), craftHRDSPS(259, &avcHRD{bitRateValueMinus1: 62499, cpbSizeValueMinus1: 249999},
			&avcHRD{cpbCntMinus1: 1000, bitRateValueMinus1: 1, cpbSizeValueMinus1: 1}), testPPS, nil},
		// A codec identity this package refuses by name.
		{string(api.CodecAV1), testSPS, nil, nil},
		{"", testSPS, testPPS, nil},
	} {
		f.Add(seed.codec, seed.a, seed.b, seed.c)
	}

	f.Fuzz(func(t *testing.T, codec string, a, b, c []byte) {
		records := [][]byte{}
		for _, record := range [][]byte{a, b, c} {
			if record != nil {
				records = append(records, record)
			}
		}
		sets := api.ParamSets{Codec: api.CodecID(codec), Records: records}

		// The splitters. Either an error or a non-empty slice of each kind they
		// promise — a splitter that returned no error and no SPS would hand
		// internal/packager an avcC with nothing in it.
		if sps, pps, err := SplitAVC(records); err == nil {
			if len(sps) == 0 || len(pps) == 0 {
				t.Fatalf("SplitAVC(%d records) returned no error with %d SPS and %d PPS",
					len(records), len(sps), len(pps))
			}
		}
		if vps, sps, pps, err := SplitHEVC(records); err == nil {
			if len(vps) == 0 || len(sps) == 0 || len(pps) == 0 {
				t.Fatalf("SplitHEVC(%d records) returned no error with %d VPS, %d SPS and %d PPS",
					len(records), len(vps), len(sps), len(pps))
			}
		}

		// The readers a manifest is rendered from. The dimensions are the ones
		// that reach an @width, so their bound is asserted and not assumed.
		if width, height, err := VideoDimensions(sets); err == nil {
			if width <= 0 || height <= 0 || width > maxCodedDimension || height > maxCodedDimension {
				t.Fatalf("VideoDimensions(%s) = %dx%d, which is outside the bound this package promises",
					codec, width, height)
			}
		}
		// The sample aspect ratio divides a tile's size (dev-1160), so a zero
		// would be a divide by zero in every renderer.
		if sarWidth, sarHeight, err := SampleAspectRatio(sets); err == nil && (sarWidth <= 0 || sarHeight <= 0) {
			t.Fatalf("SampleAspectRatio(%s) = %d:%d with no error", codec, sarWidth, sarHeight)
		}
		if codecString, err := VideoCodecString(sets); err == nil && codecString == "" {
			t.Fatalf("VideoCodecString(%s) returned no error and no codec string", codec)
		}
		if name, rate, channels, err := AudioCodecString(sets); err == nil {
			if name == "" || rate <= 0 || channels <= 0 {
				t.Fatalf("AudioCodecString(%s) = %q, %d Hz, %d channels with no error",
					codec, name, rate, channels)
			}
		}
		_, _ = VideoColour(sets)
		// The dev-171 bound, held against mp4ff rather than against itself: an
		// SPS the HRD walk lets through is one mp4ff parses with both counts
		// inside the bound. A walk that reads a different bit than mp4ff for
		// any field before an HRD count is what fails this (dev-552).
		if sps, _, err := SplitAVC(records); err == nil && refuseUnboundedHRD(sps[0]) == nil {
			if parsed, _ := avc.ParseSPSNALUnit(sps[0], true); parsed != nil && parsed.VUI != nil {
				for _, hrd := range []*avc.HrdParameters{parsed.VUI.NalHrdParameters, parsed.VUI.VclHrdParameters} {
					if hrd != nil && hrd.CpbCountMinus1 > maxHRDCpbCount {
						t.Fatalf("the HRD bound let through an SPS mp4ff reads cpb_cnt_minus1 = %d in; "+
							"the walk and mp4ff disagree on where the count is (dev-171, dev-552)", hrd.CpbCountMinus1)
					}
				}
			}
		}
		_ = HDRTransfer(sets)
		// VideoSampling beside it, and named rather than folded into the list
		// below: it is the reader dev-161-A added for the init-defining comparison
		// (chroma format and the two bit depths), so it is reached from every
		// init this system builds and it reads the same hostile records
		// VideoColour does. Its AVC arm passes parseVUIBeyondAspectRatio=false
		// and is therefore off the HRD path dev-171 bounded — which is a reason to
		// cover it, not a reason to skip it: a target over this package that
		// skipped one of its readers is the gap the target exists to close, and
		// dev-171 was found in twelve seconds by covering a reader nothing else
		// reached.
		_, _ = VideoSampling(sets)
		_, _ = HDRMetadata(sets)
		_, _ = DolbyOf(sets)
		_ = KindOf(sets)
		for _, record := range records {
			_, _ = HDRSEIIn(api.CodecID(codec), record)
		}
	})
}

// TestFuzzParamSetsCallsEveryExportedReader turns this file's own rule into a
// gate.
//
// The rule is stated in FuzzParamSets' header — every exported reader is called,
// because a reader added to this package and not added there is a reader over
// hostile bytes that nothing fuzzes. Prose does not survive the next reader: the
// state internal/paramsets was in when dev-171 sat undiscovered behind VideoColour
// is precisely the state a stale list here would restore, one function at a
// time.
//
// So the list is read off the package rather than written down. Both halves come
// out of go/ast over this directory — the exported functions from the
// non-test files, the called names from the target's own body — which means a
// reader added in one commit and not covered in the same one is red, and there
// is no third place to keep in step.
func TestFuzzParamSetsCallsEveryExportedReader(t *testing.T) {
	t.Parallel()

	fileSet := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading the package directory: %v", err)
	}

	exported := map[string]bool{}
	var target *ast.FuncDecl
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		parsed, err := parser.ParseFile(fileSet, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		for _, declaration := range parsed.Decls {
			function, isFunction := declaration.(*ast.FuncDecl)
			if !isFunction || function.Recv != nil || !function.Name.IsExported() {
				continue
			}
			if function.Name.Name == "FuzzParamSets" {
				target = function
				continue
			}
			// A reader and not a constructor: everything exported from this
			// package takes the epoch, or its records, and reports something
			// about them. Test files declare no exported functions here, and
			// the guard below fails rather than trusting that.
			if !strings.HasSuffix(name, "_test.go") {
				exported[function.Name.Name] = true
			}
		}
	}
	if target == nil {
		t.Fatal("FuzzParamSets is not in this package, so this gate is reading the wrong directory")
	}
	if len(exported) == 0 {
		t.Fatal("this gate found no exported function to check")
	}

	called := map[string]bool{}
	ast.Inspect(target, func(node ast.Node) bool {
		call, isCall := node.(*ast.CallExpr)
		if !isCall {
			return true
		}
		if name, isIdentifier := call.Fun.(*ast.Ident); isIdentifier {
			called[name.Name] = true
		}
		return true
	})

	missing := make([]string, 0, len(exported))
	for reader := range exported {
		if !called[reader] {
			missing = append(missing, reader)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("FuzzParamSets does not call %v;\n"+
			"  every exported reader here is called from one target, because a reader over hostile\n"+
			"  bytes that nothing fuzzes is how dev-171 stayed hidden behind VideoColour", missing)
	}
}
