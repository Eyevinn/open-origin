package es

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/demux/pes"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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

// FuzzHEVCAccessUnit drives the annex-B splitter and the HEVC epoch tracker
// together, the way FuzzAVCAccessUnit drives the AVC pair: the splitter is
// shared, but the NAL classification, the three-set epoch rule, and the parse
// that guards it are this parser's own.
func FuzzHEVCAccessUnit(f *testing.F) {
	f.Add(annexB(hevcAUD, hevcVPS, hevcSPS, hevcPPS, hevcIDR))
	f.Add(annexB(hevcAUD, hevcTrail))
	f.Add(annexB(hevcVPS, hevcSPS))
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
