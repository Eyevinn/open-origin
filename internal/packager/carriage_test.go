package packager

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testgolden"
)

// PKG-1's codec-choice policy as bytes. The two questions the init surface is
// always tested with, once per carriage per codec: the goldens catch a change
// nobody meant to make, and the box readings catch a change that is wrong — an
// avc3 whose avcC still carries the sets, an hev1 that lost its colr.

// TestAnInitIsAGoldenPerCarriagePerCodec is four inits: AVC and HEVC, each
// under both carriages. The two out-of-band goldens are the bytes
// TestTheInitSegmentIsAGolden and TestTheHEVCAndDolbyInitSegmentsAreGoldens
// already pin, written again here so the four sit side by side and a diff
// between two of them is one field.
func TestAnInitIsAGoldenPerCarriagePerCodec(t *testing.T) {
	for name, spec := range carriageSpecs() {
		data, err := InitSegment(spec)
		if err != nil {
			t.Fatalf("the %s init: %v", name, err)
		}
		testgolden.Assert(t, name, data)
	}
}

// TestInbandCarriageWritesAvc3AndHev1WithNoSetsInTheConfiguration reads the
// boxes back rather than trusting the goldens, because the two halves of the
// inband promise are separable and a build that changed only one would still
// produce a valid file. The entry name is the decoder's instruction about where
// to look; the empty configuration record is what makes the instruction true.
func TestInbandCarriageWritesAvc3AndHev1WithNoSetsInTheConfiguration(t *testing.T) {
	avcStsd := mustInit(t, inbandSpec(videoSpec())).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if avcStsd.AvcX == nil {
		t.Fatal("the inband AVC init carries no visual sample entry at all")
	}
	if got, want := avcStsd.AvcX.Type(), "avc3"; got != want {
		t.Errorf("the inband AVC sample entry is %q, want %q", got, want)
	}
	if avcStsd.AvcX.AvcC == nil {
		t.Fatal("the avc3 entry has no avcC; ISO 14496-15 still requires the record, only not the sets")
	}
	if n := len(avcStsd.AvcX.AvcC.SPSnalus) + len(avcStsd.AvcX.AvcC.PPSnalus); n != 0 {
		t.Errorf("the avc3's avcC carries %d parameter-set records, want none — "+
			"avc3 says the sets are in the band, and a configuration that also holds them "+
			"means \"look in both places\", which this build has no policy for", n)
	}

	hevcStsd := mustInit(t, inbandSpec(hevcSpec())).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if hevcStsd.HvcX == nil {
		t.Fatal("the inband HEVC init carries no visual sample entry at all")
	}
	if got, want := hevcStsd.HvcX.Type(), "hev1"; got != want {
		t.Errorf("the inband HEVC sample entry is %q, want %q", got, want)
	}
	if hevcStsd.HvcX.HvcC == nil {
		t.Fatal("the hev1 entry has no hvcC")
	}
	for _, naluType := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
		if nalus := hevcStsd.HvcX.HvcC.GetNalusForType(naluType); len(nalus) != 0 {
			t.Errorf("the hev1's hvcC carries %d %s records, want none", len(nalus), naluType)
		}
	}
}

// TestOutOfBandCarriageIsUnchangedByTheCarriageSwitch is the negative half, and
// it is the one that matters most: every channel that says nothing about
// carriage must get exactly the entry and the records it got before the field
// existed.
func TestOutOfBandCarriageIsUnchangedByTheCarriageSwitch(t *testing.T) {
	avcStsd := mustInit(t, videoSpec()).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if got, want := avcStsd.AvcX.Type(), "avc1"; got != want {
		t.Errorf("the default AVC sample entry is %q, want %q", got, want)
	}
	if got := avcStsd.AvcX.AvcC.SPSnalus; len(got) != 1 || !bytes.Equal(got[0], testSPS) {
		t.Errorf("the avc1's avcC carries %d SPS records; the out-of-band set is the bitstream's, verbatim",
			len(got))
	}
	if got := avcStsd.AvcX.AvcC.PPSnalus; len(got) != 1 || !bytes.Equal(got[0], testPPS) {
		t.Errorf("the avc1's avcC carries %d PPS records, want the bitstream's one", len(got))
	}

	hevcStsd := mustInit(t, hevcSpec()).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if got, want := hevcStsd.HvcX.Type(), "hvc1"; got != want {
		t.Errorf("the default HEVC sample entry is %q, want %q", got, want)
	}
}

// TestTheColourBoxesAreWrittenUnderBothCarriages is the assertion the task
// asked for by name rather than the assumption it replaces. describeColour
// reads Stsd.AvcX and Stsd.HvcX, and mp4ff populating those fields for the
// inband entry names is a property of mp4ff rather than of this file — if
// SetAVCDescriptor("avc3", …) ever left AvcX nil, describeColour would be
// handed a nil entry and every init in this tree would silently lose its colr,
// mdcv and clli. So the boxes are read back on all four combinations.
//
// colr is the one written unconditionally, SDR included, which is what makes it
// the right box to key this on: an init without it is an init whose colour a
// player has to infer from the resolution.
func TestTheColourBoxesAreWrittenUnderBothCarriages(t *testing.T) {
	for name, spec := range carriageSpecs() {
		stsd := mustInit(t, spec).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
		entry := stsd.AvcX
		if entry == nil {
			entry = stsd.HvcX
		}
		if entry == nil {
			t.Errorf("the %s init has no visual sample entry, so describeColour had nothing to write into", name)
			continue
		}
		var colr *mp4.ColrBox
		for _, child := range entry.Children {
			if box, is := child.(*mp4.ColrBox); is {
				colr = box
			}
		}
		if colr == nil {
			t.Errorf("the %s init's %s entry carries no colr", name, entry.Type())
			continue
		}
		if colr.ColorType != mp4.ColorTypeOnScreenColors {
			t.Errorf("the %s init's colr is %q, want on-screen colours", name, colr.ColorType)
		}
	}
}

// TestAnInbandAvcInitStillStatesItsCodedSize is the field the sets were the
// only source of. mp4ff reads the SPS to fill the sample entry's width and
// height whether or not it then stores the record, and a player that got a
// 0x0 avc3 would have nothing to lay out — so this is asserted rather than
// assumed to survive includePS false.
func TestAnInbandAvcInitStillStatesItsCodedSize(t *testing.T) {
	entry := mustInit(t, inbandSpec(videoSpec())).Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AvcX
	out := mustInit(t, videoSpec()).Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AvcX
	if w, h := entry.Width, entry.Height; w != out.Width || h != out.Height {
		t.Errorf("the avc3 entry says %dx%d, want the avc1 entry's %dx%d — "+
			"mp4ff reads the coded size out of the SPS whether or not it then stores the record",
			w, h, out.Width, out.Height)
	}
	if entry.Width == 0 || entry.Height == 0 {
		t.Error("the avc3 entry declares a zero coded size; a player would have nothing to lay out")
	}
	// And the record itself is still a parseable SPS, which is what the
	// prepend in fragment.go and the field comparison in internal/channel both
	// read: the sets do not stop existing under inband carriage, they stop
	// being in the init.
	if _, err := avc.ParseSPSNALUnit(testSPS, true); err != nil {
		t.Errorf("the fixture SPS does not parse: %v", err)
	}
}

// carriageSpecs is the four combinations, named by the sample entry each one
// produces. The names end in "init" deliberately: internal/packager's oracle
// finds its inputs by that substring, so naming them this way is what makes
// the avc3 and hev1 inits read by GPAC and Shaka rather than only diffed
// against themselves — "a new golden joins the conformance lane by existing"
// (oracle.go's packagerGoldens). The two out-of-band readings duplicate
// video-init and hevc-init, which is the independent statement that the
// default carriage still produces exactly the bytes it always did.
func carriageSpecs() map[string]TrackSpec {
	return map[string]TrackSpec{
		"avc1-init": videoSpec(),
		"avc3-init": inbandSpec(videoSpec()),
		"hvc1-init": hevcSpec(),
		"hev1-init": inbandSpec(hevcSpec()),
	}
}

// inbandSpec is one spec with its carriage flipped, so every test above varies
// exactly the one field.
func inbandSpec(spec TrackSpec) TrackSpec {
	spec.InbandParamSets = true
	return spec
}

// TestInbandParameterSetsRideOnEverySyncSampleAndOnNoOther decodes the samples
// rather than the boxes, because the prepend's whole content is which sample
// gets it and in what order.
//
// The NAL types are read out of the framed payload the same way a decoder
// would: a four-byte length, then the unit, then the next. That is the framing
// internal/demux/es produced and the packager wrote verbatim, so reading it
// back here is the round trip and not a second parser.
func TestInbandParameterSetsRideOnEverySyncSampleAndOnNoOther(t *testing.T) {
	data, complete := packageFramedVideo(t, inbandSpec(videoSpec())).segment("v720", firstSegment)
	if !complete {
		t.Fatal("the first video segment was never completed")
	}

	syncSamples, others := 0, 0
	for _, sample := range videoSamples(t, data) {
		types := nalTypes(t, sample.Data)
		sync := sample.Flags == mp4.SyncSampleFlags
		switch sync {
		case true:
			syncSamples++
			// SPS, then PPS, then whatever the access unit itself carried, and
			// the order is the assertion: a decoder reads each parameter set
			// forwards and a PPS that arrived before its SPS refers to nothing.
			if len(types) < 3 {
				t.Fatalf("a sync sample carries %d NAL units (%v); want the two sets plus the picture",
					len(types), types)
			}
			if types[0] != avcNALSPS || types[1] != avcNALPPS {
				t.Errorf("a sync sample opens with NAL types %v; want SPS (%d) then PPS (%d) first",
					types[:2], avcNALSPS, avcNALPPS)
			}
			for _, kind := range types[2:] {
				if kind == avcNALSPS || kind == avcNALPPS {
					t.Errorf("a sync sample restates a parameter set after the picture: %v", types)
				}
			}
		case false:
			others++
			for _, kind := range types {
				if kind == avcNALSPS || kind == avcNALPPS {
					t.Errorf("a non-sync sample carries a parameter set (%v); "+
						"one prepend per IDR is the rule, and a decoder cannot start here anyway",
						types)
				}
			}
		}
	}
	if syncSamples == 0 {
		t.Fatal("the segment carries no sync sample, so nothing was asserted")
	}
	if others == 0 {
		t.Fatal("the segment carries no non-sync sample, so the negative half asserted nothing")
	}
}

// TestInbandParameterSetsAreFramedWithAFourByteBigEndianLength reads the framing
// off the bytes the prepend produced and off the sync sample that carries it,
// with the width and the byte order written out. nalTypes above walks a sample
// with nalLengthPrefix, so a width moved in the constant moves the parser with it;
// the width the packager writes is AppendUint32's, which the constant only sizes a
// buffer for, so it is the written width that is asserted here (ISO/IEC 14496-15
// lengthSizeMinusOne = 3, which the init states once for every sample).
func TestInbandParameterSetsAreFramedWithAFourByteBigEndianLength(t *testing.T) {
	spec := inbandSpec(videoSpec())
	sps, pps, err := paramsets.SplitAVC(spec.ParamSets.Records)
	if err != nil {
		t.Fatal(err)
	}
	if len(sps) != 1 || len(pps) != 1 {
		t.Fatalf("the fixture carries %d SPS and %d PPS, want one each", len(sps), len(pps))
	}
	// Each set is shorter than 64 kB, so a length is two zero bytes and two more.
	var want []byte
	for _, record := range [][]byte{sps[0], pps[0]} {
		want = append(want, 0x00, 0x00, byte(len(record)>>8), byte(len(record)))
		want = append(want, record...)
	}

	got, err := inbandParamSetNALs(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the prepend is %x, want %x", got, want)
	}

	data, complete := packageFramedVideo(t, spec).segment("v720", firstSegment)
	if !complete {
		t.Fatal("the first video segment was never completed")
	}
	for _, sample := range videoSamples(t, data) {
		if sample.Flags == mp4.SyncSampleFlags && !bytes.HasPrefix(sample.Data, want) {
			t.Errorf("a sync sample opens with %x, want the prepend %x", sample.Data[:len(want)], want)
		}
	}
}

// TestOutOfBandSamplesCarryNoParameterSet is the same reading on the default
// carriage: the sets are in the avcC and the samples are exactly the access
// units the demux framed. It is what makes the assertion above about inband
// rather than about the fixture.
func TestOutOfBandSamplesCarryNoParameterSet(t *testing.T) {
	data, complete := packageFramedVideo(t, videoSpec()).segment("v720", firstSegment)
	if !complete {
		t.Fatal("the first video segment was never completed")
	}
	for _, sample := range videoSamples(t, data) {
		for _, kind := range nalTypes(t, sample.Data) {
			if kind == avcNALSPS || kind == avcNALPPS {
				t.Errorf("an out-of-band sample carries a parameter set; " +
					"the avcC is the only place they belong under avc1")
			}
		}
	}
}

// TestAnInbandTrackWithUnframeableSetsIsRefusedAtConstruction: the prepend is
// built once, when the packager is built, so a record set it cannot frame has
// to fail there rather than produce samples with nothing in front of them —
// an avc3 init over sets-free samples is undecodable from any point.
func TestAnInbandTrackWithUnframeableSetsIsRefusedAtConstruction(t *testing.T) {
	spec := inbandSpec(videoSpec())
	spec.ParamSets.Records = [][]byte{testSPS} // an SPS and no PPS

	if _, err := New(Options{
		Writer: newRecordingWriter(),
		Tracks: []TrackSpec{spec},
		Clock:  frozenClock{at: packagerEpoch},
	}); err == nil {
		t.Error("a packager was built for an inband track whose sets cannot be framed")
	}
}

// packageFramedVideo packages the video half of the shared fixture with each
// payload replaced by a properly framed access unit.
//
// fragment_test.go's fixture payloads are filler bytes — every golden in this
// package is a statement about the container and none of them looks inside a
// sample — which is exactly what a test that reads NAL types cannot use. So the
// timing, the segment numbers and the sync-sample cadence stay the fixture's
// and only the bytes change, which keeps this about the prepend.
func packageFramedVideo(t *testing.T, spec TrackSpec) *recordingWriter {
	t.Helper()

	written := newRecordingWriter()
	media, err := New(Options{
		Writer: written,
		Tracks: []TrackSpec{spec},
		Clock:  frozenClock{at: packagerEpoch},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range fixtureUnits() {
		if unit.Unit.TrackID != spec.ID {
			continue
		}
		kind := byte(avcNALSliceNonIDR)
		if unit.Unit.RandomAccess {
			kind = avcNALSliceIDR
		}
		unit.Unit.Payload = framedNAL(kind, len(unit.Unit.Payload))
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	return written
}

// framedNAL is one NAL unit of the given type and length, in the four-byte
// length-prefixed framing internal/demux/es produces. The body past the header
// byte is filler: nothing in this package decodes a slice.
func framedNAL(kind byte, size int) []byte {
	if size < 1 {
		size = 1
	}
	out := binary.BigEndian.AppendUint32(nil, uint32(size))
	out = append(out, kind)
	for len(out) < nalLengthPrefix+size {
		out = append(out, 0x21)
	}
	return out
}

// videoSamples reads every sample of every fragment of one media segment.
func videoSamples(t *testing.T, data []byte) []mp4.FullSample {
	t.Helper()
	var out []mp4.FullSample
	for _, frag := range mustParseSegment(t, data).Segments[0].Fragments {
		samples, err := frag.GetFullSamples(nil)
		if err != nil {
			t.Fatalf("reading a fragment's samples: %v", err)
		}
		out = append(out, samples...)
	}
	return out
}

// nalTypes walks one sample's length-prefixed NAL units and returns each one's
// type. It refuses a truncated prefix rather than guessing, so a prepend that
// wrote a wrong length fails here instead of reading as a shorter list.
func nalTypes(t *testing.T, data []byte) []byte {
	t.Helper()
	var types []byte
	for offset := 0; offset < len(data); {
		if offset+nalLengthPrefix > len(data) {
			t.Fatalf("a sample ends inside a NAL length prefix at offset %d of %d", offset, len(data))
		}
		size := int(binary.BigEndian.Uint32(data[offset : offset+nalLengthPrefix]))
		offset += nalLengthPrefix
		if size <= 0 || offset+size > len(data) {
			t.Fatalf("a sample declares a %d-byte NAL at offset %d of %d", size, offset, len(data))
		}
		types = append(types, data[offset]&0x1f)
		offset += size
	}
	return types
}

// The two AVC NAL unit types this file reads, spelt here rather than imported:
// internal/demux/es has the same two constants unexported, and a test that
// imported a parser to check a packager's output would be asserting the two
// agree rather than asserting the bytes (ISO/IEC 14496-10 Table 7-1).
const (
	avcNALSliceNonIDR = 1
	avcNALSliceIDR    = 5
	avcNALSPS         = 7
	avcNALPPS         = 8
)

// TestTheDefaultCarriageProducesTheBytesThatWereAlreadyCommitted is the first
// criterion of this task restated as an assertion instead of as a gate.
//
// `make golden` reporting an empty diffstat says it for the whole tree, and it
// is the real evidence; this says it for the two inits in a form that survives
// a regeneration. It reads the goldens the *pre-existing* tests pin — video-init
// from TestTheInitSegmentIsAGolden and hevc-init from
// TestTheHEVCAndDolbyInitSegmentsAreGoldens — and compares the default
// carriage's output against those bytes. Reaching into another test's testdata
// directory is deliberate: regenerating this file's four goldens cannot make
// this test pass, because the bytes it compares against are the ones that were
// committed before carriage existed.
func TestTheDefaultCarriageProducesTheBytesThatWereAlreadyCommitted(t *testing.T) {
	for _, tc := range []struct {
		golden string
		spec   TrackSpec
	}{
		{filepath.Join("testdata", "TestTheInitSegmentIsAGolden", "video-init.golden"), videoSpec()},
		{filepath.Join("testdata", "TestTheHEVCAndDolbyInitSegmentsAreGoldens", "hevc-init.golden"), hevcSpec()},
	} {
		t.Run(filepath.Base(tc.golden), func(t *testing.T) {
			want, err := os.ReadFile(tc.golden)
			if err != nil {
				t.Fatalf("reading the committed golden: %v", err)
			}
			got, err := InitSegment(tc.spec)
			if err != nil {
				t.Fatalf("InitSegment: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("the default carriage produces %d bytes and %s holds %d; "+
					"a channel that says nothing about carriage must be byte-identical to one "+
					"built before the field existed", len(got), tc.golden, len(want))
			}
		})
	}
}
