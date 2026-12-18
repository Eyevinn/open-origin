package es

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The parameter sets are internal/demux/testdata/capture-hevc.ts's own,
// extracted through the independent route the AVC literals came by (ffmpeg
// remux, mp4ff readback), so an init built from them is one a real decoder
// configuration carried and the epoch assertions below are about this parser
// rather than about hand-typed sets.
var (
	hevcVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x94, 0x09,
	}
	hevcSPS = []byte{
		0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x16,
		0x59, 0x59, 0x64, 0x93, 0x2B, 0xC0, 0x5A, 0x02, 0x00, 0x00, 0x03, 0x00,
		0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
	}
	hevcPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}

	// NAL header bytes: the type is the first byte's high six bits after the
	// forbidden-zero bit, so IDR_W_RADL (19) is 0x26, TRAIL_R (1) is 0x02, and
	// an access-unit delimiter (35) is 0x46.
	hevcAUD   = []byte{0x46, 0x01, 0x50}
	hevcIDR   = []byte{0x26, 0x01, 0x88, 0x84, 0x00}
	hevcTrail = []byte{0x02, 0x01, 0x9A, 0x00, 0x01}
)

func TestAnHVC1AccessUnitMovesParameterSetsOutOfBand(t *testing.T) {
	parser := NewHEVC(1 << 20)

	var units []api.MediaUnit
	sets, err := parser.Parse(videoFrame(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS, hevcIDR)), &units)
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}
	if len(units) != 1 {
		t.Fatalf("one video PES payload produced %d access units, want 1", len(units))
	}

	want := []byte{}
	for _, nalu := range [][]byte{hevcAUD, hevcIDR} {
		want = binary.BigEndian.AppendUint32(want, uint32(len(nalu)))
		want = append(want, nalu...)
	}
	if !bytes.Equal(units[0].Payload, want) {
		t.Errorf("the hvc1 access unit is\n %x\nwant parameter sets excluded:\n %x", units[0].Payload, want)
	}
	if !units[0].RandomAccess {
		t.Error("an access unit carrying an IDR slice is not marked random access")
	}
	if sets == nil || units[0].ParamSets == nil {
		t.Fatal("the first access unit opened no parameter-set epoch")
	}
	if len(sets.Records) != 3 ||
		!bytes.Equal(sets.Records[0], hevcVPS) ||
		!bytes.Equal(sets.Records[1], hevcSPS) ||
		!bytes.Equal(sets.Records[2], hevcPPS) {
		t.Errorf("the epoch carries %d records, want the VPS, the SPS, then the PPS", len(sets.Records))
	}
	if sets.Codec != api.CodecHEVC {
		t.Errorf("the epoch names codec %q, want hevc", sets.Codec)
	}
}

// TestACRAOpensASegmentTheWayAnIDRDoes is what open-GOP HEVC ladders rest on:
// the IRAP range is wider than IDR, and a parser that marked only IDR would
// refuse a legal encoder a grid boundary it can in fact serve (TIME-1).
func TestACRAOpensASegmentTheWayAnIDRDoes(t *testing.T) {
	parser := NewHEVC(1 << 20)

	cra := []byte{0x2A, 0x01, 0x88, 0x84, 0x00} // CRA_NUT is type 21: 21<<1 = 0x2A
	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(hevcAUD, cra)), &units); err != nil {
		t.Fatalf("parsing: %v", err)
	}
	if !units[0].RandomAccess {
		t.Error("a CRA picture is not marked random access; open-GOP ladders start segments on them")
	}

	units = units[:0]
	if _, err := parser.Parse(videoFrame(annexB(hevcAUD, hevcTrail)), &units); err != nil {
		t.Fatalf("parsing the trailing picture: %v", err)
	}
	if units[0].RandomAccess {
		t.Error("a trailing picture is marked random access")
	}
}

func TestRepeatedHEVCParameterSetsDoNotOpenASecondEpoch(t *testing.T) {
	parser := NewHEVC(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(hevcVPS, hevcSPS, hevcPPS, hevcIDR)), &units); err != nil {
		t.Fatalf("the first access unit: %v", err)
	}
	sets, err := parser.Parse(videoFrame(annexB(hevcVPS, hevcSPS, hevcPPS, hevcIDR)), &units)
	if err != nil {
		t.Fatalf("the second access unit: %v", err)
	}
	if sets != nil {
		t.Error("the same parameter sets a second time opened a new epoch; only a change is a change")
	}
	if units[1].ParamSets != nil {
		t.Error("an access unit that opened no epoch carries parameter sets")
	}
}

func TestARepeatedHEVCParameterSetSubsetDoesNotOpenASecondEpoch(t *testing.T) {
	parser := NewHEVC(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(hevcVPS, hevcSPS, hevcPPS, hevcIDR)), &units); err != nil {
		t.Fatalf("the first access unit: %v", err)
	}
	sets, err := parser.Parse(videoFrame(annexB(hevcSPS, hevcIDR)), &units)
	if err != nil {
		t.Fatalf("the access unit repeating only the SPS: %v", err)
	}
	if sets != nil || units[1].ParamSets != nil {
		t.Error("an unchanged SPS repeated without the VPS and PPS opened a new epoch")
	}
}

func TestAChangedHEVCSequenceParameterSetOpensANewEpoch(t *testing.T) {
	parser := NewHEVC(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(hevcVPS, hevcSPS, hevcPPS, hevcIDR)), &units); err != nil {
		t.Fatalf("the first access unit: %v", err)
	}

	// The same SPS with its level byte moved: an init-requiring change, so a
	// new Configuration (ADR-0004).
	changed := bytes.Clone(hevcSPS)
	changed[17] = 0x78
	sets, err := parser.Parse(videoFrame(annexB(hevcVPS, changed, hevcPPS, hevcIDR)), &units)
	if err != nil {
		t.Fatalf("the changed access unit: %v", err)
	}
	if sets == nil {
		t.Fatal("a changed sequence parameter set opened no epoch")
	}
	if !bytes.Equal(sets.Records[1], changed) {
		t.Error("the new epoch carries the old sequence parameter set")
	}
}

// TestAFirstEpochNeedsAllThreeParameterSets is the hvc1 constraint stated as
// parser behavior: an init cannot be written from a VPS and SPS with no PPS,
// so an incomplete first sighting opens no epoch — the same rule the AVC
// parser applies to an SPS with no PPS. Real IRAP access units carry all three
// together (the committed capture's do), so the complete triple arriving later
// is the ordinary next sighting, and that one opens it.
func TestAFirstEpochNeedsAllThreeParameterSets(t *testing.T) {
	parser := NewHEVC(1 << 20)

	var units []api.MediaUnit
	sets, err := parser.Parse(videoFrame(annexB(hevcVPS, hevcSPS, hevcIDR)), &units)
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}
	if sets != nil {
		t.Fatal("a VPS and SPS with no PPS opened an epoch an init cannot be built from")
	}

	sets, err = parser.Parse(videoFrame(annexB(hevcVPS, hevcSPS, hevcPPS, hevcIDR)), &units)
	if err != nil {
		t.Fatalf("parsing the complete access unit: %v", err)
	}
	if sets == nil {
		t.Fatal("a complete VPS+SPS+PPS access unit opened no epoch")
	}
	if len(sets.Records) != 3 {
		t.Fatalf("the epoch carries %d records, want the VPS, SPS and PPS", len(sets.Records))
	}
}

func TestAMalformedHEVCSequenceParameterSetIsRefused(t *testing.T) {
	parser := NewHEVC(1 << 20)

	broken := []byte{0x42, 0x01} // an SPS header with nothing behind it
	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(hevcVPS, broken, hevcPPS, hevcIDR)), &units); err == nil {
		t.Fatal("a sequence parameter set mp4ff cannot read was accepted; the packager would fail three stages later")
	}
	if len(units) != 0 {
		t.Errorf("a refused parameter set produced %d access units", len(units))
	}
}

func TestAnHEVCNALOverItsBoundIsRefused(t *testing.T) {
	parser := NewHEVC(64)

	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(hevcAUD, make([]byte, 4096))), &units); err == nil {
		t.Fatal("a 4 KiB NAL passed a 64-byte bound")
	}
	if len(units) != 0 {
		t.Errorf("a refused access unit produced %d units", len(units))
	}
}

// The two malformed video parameter sets below are the vectors mp4ff v0.56.0's
// own HEVC range checks were written against (hevc/vps_test.go's
// TestVPSOutOfRangeCounts), carried byte for byte for the reason the AVC pair in
// es_test.go is: the identical input is what makes a downgrade or a vendoring
// accident visible here. Both share a valid single-layer prologue — vps_id 0,
// one layer, one sub-layer, Main profile, level 4.0 — and diverge only at the
// count each one lies about. Neither contains 00 00 01.
var (
	// vps_num_layer_sets_minus1 = 1048576, where ISO/IEC 23008-2 Section 7.4.3.1
	// allows [0, 1023]. The cost of this one is time rather than memory: mp4ff
	// v0.55.0 entered the layer_id_included_flag loop and read up to 64 flags per
	// signalled layer set, which is 67 million reads that all fail after the
	// first, from twenty-five bytes. v0.56.0 refuses it as
	// "vps_num_layer_sets_minus1 1048576 out of range [0, 1023]".
	layerSetsVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x78, 0xFF, 0xC0, 0x00, 0x02, 0x00, 0x00,
		0x30,
	}

	// vps_num_hrd_parameters = 1048576 against a legal maximum of
	// vps_num_layer_sets_minus1 + 1, which this set puts at 1 (same clause). This
	// is the allocating half of the pair: mp4ff v0.55.0 sized a slice from the
	// raw field and then allocated one HRD parameter structure per iteration,
	// 125863368 bytes from these thirty-three bytes on this machine. The v0.56.0
	// changelog reports 30 GiB for the shape, which is a larger figure than the
	// vector reproduces here — the number worth quoting is that the input is
	// thirty-three bytes and the bound was absent, not either measurement.
	// v0.56.0 refuses it as "vps_num_hrd_parameters 1048576 out of range [0, 1]".
	hrdParametersVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x78, 0xF0, 0x3F, 0xFF, 0xFF, 0xFF, 0xFF,
		0xFF, 0xFF, 0xFF, 0xF0, 0x00, 0x00, 0x40, 0x00, 0x06,
	}
)

// FuzzHEVCAccessUnit drives the annex-B splitter and the HEVC epoch tracker
// together, the way FuzzAVCAccessUnit drives the AVC pair: the splitter is
// shared, but the NAL classification, the three-set epoch rule, and the parse
// that guards it are this parser's own.
//
// Its two malformed-VPS seeds fence a shape no code in this repository reads.
// hevc.ParseVPSNALUnit is called nowhere in open-origin, and nowhere in mp4ff's
// own library code either — only in its command-line tools — because a video
// parameter set reaches CreateHEVCDecConfRec as bytes for an hvcC NALU array
// and no further. So what the seeds hold this parser to is the epoch rule
// rather than a parse: a VPS whose contents are nonsense must still open the
// hvcC epoch, because the sample entry needs the encoder's bytes and not this
// packager's opinion of them, and it must still be kept out of the sample.
//
// Its three SEI seeds are the shape the AVC target's are, over the two-byte NAL
// header this codec puts in front of the same messages — the offset a reader
// that shared code between the codecs would get wrong in exactly one direction.
func FuzzHEVCAccessUnit(f *testing.F) {
	f.Add(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS, hevcIDR))
	f.Add(annexB(hevcAUD, hevcTrail))
	f.Add(annexB(hevcVPS, hevcSPS))
	// The capture's real SPS and PPS ride along, because a first epoch needs all
	// three sets: with a malformed VPS alone nothing would be announced and the
	// seed would exercise only the splitter.
	f.Add(annexB(hevcAUD, layerSetsVPS, hevcSPS, hevcPPS, hevcIDR))
	f.Add(annexB(hevcAUD, hrdParametersVPS, hevcSPS, hevcPPS, hevcIDR))
	// The SEI extraction, seeded the way the AVC target seeds it: a well-formed
	// HDR pair, a message declaring far more payload than the NAL unit holds,
	// and one whose payload is the wrong length for its type.
	f.Add(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS,
		seiNALU(hevcSEIHeader, mastering137, light144), hevcIDR))
	f.Add(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS,
		append(append([]byte{0x4E, 0x01, 0x89}, bytes.Repeat([]byte{0xFF}, 64)...), 0x00, 0x80),
		hevcIDR))
	f.Add(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS,
		seiNALU(hevcSEIHeader, []byte{0x90, 0x08, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}),
		hevcIDR))
	f.Add([]byte{0x00, 0x00, 0x01})
	f.Add([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x42})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, payload []byte) {
		const bound = 256

		parser := NewHEVC(bound)
		var units []api.MediaUnit
		if _, err := parser.Parse(pes.Frame{PTS: 1, DTS: 1, HasPTS: true, Payload: payload}, &units); err != nil {
			return
		}
		for _, unit := range units {
			assertRecordsFitTheBound(t, unit.ParamSets, bound)
			// Every NAL is length-prefixed, so the payload has to walk exactly
			// to its end — the same invariant the AVC target holds, over the
			// same framing an hvcC with lengthSizeMinusOne=3 declares.
			for off := 0; off < len(unit.Payload); {
				if off+4 > len(unit.Payload) {
					t.Fatalf("a %d-byte access unit ends inside a length prefix at %d", len(unit.Payload), off)
				}
				length := int(binary.BigEndian.Uint32(unit.Payload[off:]))
				if length == 0 || length > bound {
					t.Fatalf("a NAL of %d bytes came out of a %d-byte bound", length, bound)
				}
				off += 4 + length
				if off > len(unit.Payload) {
					t.Fatalf("a length prefix overruns the access unit by %d bytes", off-len(unit.Payload))
				}
			}
		}
	})
}

func TestTheHEVCHDRSEIBecomesRecordsAfterTheParameterSets(t *testing.T) {
	parser := NewHEVC(1 << 20)
	sei := seiNALU(hevcSEIHeader, unregistered5, mastering137, light144)

	var units []api.MediaUnit
	sets, err := parser.Parse(videoFrame(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS, sei, hevcIDR)), &units)
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}
	if sets == nil {
		t.Fatal("the first access unit opened no parameter-set epoch")
	}

	want := [][]byte{hevcVPS, hevcSPS, hevcPPS,
		seiNALU(hevcSEIHeader, mastering137),
		seiNALU(hevcSEIHeader, light144)}
	if len(sets.Records) != len(want) {
		t.Fatalf("the epoch carries %d records, want %d", len(sets.Records), len(want))
	}
	for i := range want {
		if !bytes.Equal(sets.Records[i], want[i]) {
			t.Errorf("record %d is\n %x\nwant\n %x", i, sets.Records[i], want[i])
		}
	}

	// The parameter sets are out of the sample and the SEI is not, which is the
	// one place the two carriage rules meet in a single access unit.
	sample := []byte{}
	for _, nalu := range [][]byte{hevcAUD, sei, hevcIDR} {
		sample = binary.BigEndian.AppendUint32(sample, uint32(len(nalu)))
		sample = append(sample, nalu...)
	}
	if !bytes.Equal(units[0].Payload, sample) {
		t.Errorf("the hvc1 access unit is\n %x\nwant the sets excluded and the SEI kept\n %x",
			units[0].Payload, sample)
	}
}

// TestAChangedMasteringDisplayOpensANewConfiguration is the consequence of AD-5
// this task is required to state rather than discover, measured over two
// synthetic epochs.
//
// The mastering display colour volume describes the init, so a stream that
// changes it mid-flight opens a new Configuration: a new init segment, a new
// period, and a discontinuity every player watching has to absorb. That is the
// right answer — the mdcv box describing the old colour volume is in the old
// init and no player re-reads one — but it is a real cost, and an encoder that
// jitters its master-display string pays it on every change.
//
// The second half is the other side of the same rule and the more dangerous
// one: repeating the identical message must not open anything. x265's
// repeat-headers=1 puts both messages on every key frame, so a parser that
// compared anything but the bytes would mint a Configuration every two seconds.
func TestAChangedMasteringDisplayOpensANewConfiguration(t *testing.T) {
	// The same message with its green primary moved from BT.2020's (0.265,
	// 0.690) to BT.709's (0.300, 0.600), which is what a switch of mastering
	// monitor looks like on the wire. Those four bytes carry no zero run, so
	// the message needs no emulation prevention that this test would then have
	// to keep in step with.
	regraded := append([]byte{}, mastering137...)
	copy(regraded[2:6], []byte{0x3A, 0x98, 0x75, 0x30})

	parser := NewHEVC(1 << 20)
	var units []api.MediaUnit

	first, err := parser.Parse(videoFrame(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS,
		seiNALU(hevcSEIHeader, mastering137, light144), hevcIDR)), &units)
	if err != nil {
		t.Fatalf("parsing the first access unit: %v", err)
	}
	if first == nil {
		t.Fatal("the first access unit opened no epoch")
	}

	// The parameter sets are re-sent unchanged beside the changed message,
	// which is what repeat-headers=1 does and what makes this a test of the
	// records rather than of the sets.
	repeated, err := parser.Parse(videoFrame(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS,
		seiNALU(hevcSEIHeader, mastering137, light144), hevcIDR)), &units)
	if err != nil {
		t.Fatalf("parsing the repeated access unit: %v", err)
	}
	if repeated != nil {
		t.Errorf("an access unit repeating the identical HDR messages opened epoch %+v; "+
			"repeat-headers=1 would mint a Configuration every key frame", repeated)
	}

	second, err := parser.Parse(videoFrame(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS,
		seiNALU(hevcSEIHeader, regraded, light144), hevcIDR)), &units)
	if err != nil {
		t.Fatalf("parsing the changed access unit: %v", err)
	}
	if second == nil {
		t.Fatal("a changed mastering display opened no new epoch; SEI 137 is init-defining (DEMUX-13)")
	}

	// Only the mastering record moved. internal/channel compares two epochs as
	// ordered raw records, so what makes this a new Configuration is that one
	// record differs and the rest are in the same places.
	if len(second.Records) != len(first.Records) {
		t.Fatalf("the second epoch carries %d records against the first's %d",
			len(second.Records), len(first.Records))
	}
	for i := range first.Records {
		same := bytes.Equal(first.Records[i], second.Records[i])
		if want := i != 3; same != want {
			t.Errorf("record %d is %v across the change, want same=%v", i, same, want)
		}
	}
}

// hdrHEVCVPS and hdrHEVCSPS are internal/demux/testdata/capture-hevc-hdr10.ts's
// (internal/paramsets' testHEVCHDRVPS and testHEVCHDRSPS): x265 Main 10 at
// 9/16/9, its colour description starting at bit 253. Its PPS is hevcPPS's
// bytes.
var (
	hdrHEVCVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x98, 0x09,
	}
	hdrHEVCSPS = []byte{
		0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
		0x65, 0x95, 0x9A, 0x49, 0x32, 0xBC, 0x05, 0xA8, 0x48, 0x80, 0x48, 0x20,
		0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
	}
)

// TestANewHEVCSPSThatIsNotPQOrHLGWithdrawsTheHDRRecords is #557's HEVC half,
// on the rule the AVC test states: an HDR10 epoch from the capture's own sets,
// then a new SPS and no SEI. The carried records go when the new SPS names
// neither PQ nor HLG, stay when it names either, and a record the access unit
// carries itself is kept.
func TestANewHEVCSPSThatIsNotPQOrHLGWithdrawsTheHDRRecords(t *testing.T) {
	carried := [][]byte{seiNALU(hevcSEIHeader, mastering137), seiNALU(hevcSEIHeader, light144)}
	colour := func(primaries, transfer, matrix byte) []byte {
		return recolour(hdrHEVCSPS, 253, primaries, transfer, matrix)
	}
	for name, tc := range map[string]struct {
		next     []byte
		transfer uint16
		sei      [][]byte
		want     [][]byte
	}{
		"SDR, transfer 1":                 {next: colour(1, 1, 1), transfer: 1, want: nil},
		"an SPS that states no colour":    {next: hevcSPS, transfer: 2, want: nil},
		"PQ at P3 primaries, transfer 16": {next: colour(12, 16, 9), transfer: 16, want: carried},
		"HLG, transfer 18":                {next: colour(9, 18, 9), transfer: 18, want: carried},
		"SDR with its own content light": {next: colour(1, 1, 1), transfer: 1,
			sei: [][]byte{light144}, want: carried[1:]},
	} {
		t.Run(name, func(t *testing.T) {
			assertTransfer(t, api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{hdrHEVCVPS, hdrHEVCSPS, hevcPPS}}, 16)
			assertTransfer(t, api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{hdrHEVCVPS, tc.next, hevcPPS}}, tc.transfer)
			parser := NewHEVC(1 << 20)
			var units []api.MediaUnit
			first, err := parser.Parse(videoFrame(annexB(hevcAUD, hdrHEVCVPS, hdrHEVCSPS, hevcPPS,
				seiNALU(hevcSEIHeader, mastering137, light144), hevcIDR)), &units)
			if err != nil || first == nil || len(first.Records) != 5 {
				t.Fatalf("the HDR10 access unit opened %+v (%v), want its three sets and two HDR records", first, err)
			}
			nalus := [][]byte{hevcAUD, hdrHEVCVPS, tc.next, hevcPPS}
			if tc.sei != nil {
				nalus = append(nalus, seiNALU(hevcSEIHeader, tc.sei...))
			}
			second, err := parser.Parse(videoFrame(annexB(append(nalus, hevcIDR)...)), &units)
			if err != nil || second == nil {
				t.Fatalf("the new SPS opened %+v (%v), want a new epoch", second, err)
			}
			got := second.Records[3:]
			if len(got) != len(tc.want) {
				t.Fatalf("the new epoch holds %d HDR records, want %d", len(got), len(tc.want))
			}
			for i := range tc.want {
				if !bytes.Equal(got[i], tc.want[i]) {
					t.Errorf("HDR record %d is\n %x\nwant\n %x", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestAnHDRMessageIsCarriedForwardLikeAParameterSet: x265 writes the two
// messages on key frames only, so the twenty-four access units between them
// carry none — and an epoch that read that as a withdrawal would drop the mdcv
// box from the next init the moment anything else changed.
func TestAnHDRMessageIsCarriedForwardLikeAParameterSet(t *testing.T) {
	parser := NewHEVC(1 << 20)
	var units []api.MediaUnit

	if _, err := parser.Parse(videoFrame(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS,
		seiNALU(hevcSEIHeader, mastering137, light144), hevcIDR)), &units); err != nil {
		t.Fatalf("parsing the first access unit: %v", err)
	}
	// A picture with nothing in it but a slice: no sets, no SEI.
	if sets, err := parser.Parse(videoFrame(annexB(hevcAUD, hevcTrail)), &units); err != nil {
		t.Fatalf("parsing a trailing picture: %v", err)
	} else if sets != nil {
		t.Fatalf("a picture carrying nothing opened epoch %+v", sets)
	}

	// Now one set changes and nothing else does. The HDR records have to come
	// forward with the epoch.
	changedPPS := append([]byte{}, hevcPPS...)
	changedPPS[len(changedPPS)-1] ^= 0x01
	sets, err := parser.Parse(videoFrame(annexB(hevcAUD, changedPPS, hevcIDR)), &units)
	if err != nil {
		t.Fatalf("parsing the changed access unit: %v", err)
	}
	if sets == nil {
		t.Fatal("a changed picture parameter set opened no epoch")
	}
	if len(sets.Records) != 5 {
		t.Fatalf("the new epoch carries %d records, want the three sets and the two HDR messages carried forward",
			len(sets.Records))
	}
	if !bytes.Equal(sets.Records[3], seiNALU(hevcSEIHeader, mastering137)) {
		t.Errorf("the carried-forward mastering record is\n %x\nwant\n %x",
			sets.Records[3], seiNALU(hevcSEIHeader, mastering137))
	}
}
