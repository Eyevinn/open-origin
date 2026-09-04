package es

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/demux/pes"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This file drives the AVC and ADTS elementary-stream parsers directly, below
// the PES layer: AVC's annex-B access-unit splitter and parameter-set epoch
// tracker, and ADTS's audio frame splitter. Their siblings live in their own
// mirror files — hevc_test.go beside hevc.go, ac3_test.go beside ac3.go —
// because those production files exist to mirror, where this one predates
// them. The epoch cases are the load-bearing group — a repeated SPS/PPS must
// not reopen an epoch, a changed one must — because a spurious epoch is a
// spurious Configuration all the way out to the manifest. Both parsers also
// assert their allocation bound is refused rather than honored:
// TestASequenceParameterSetCannotAskForAHundredTerabytes regresses a crafted
// SPS that makes mp4ff v0.55.0's unbounded
// num_ref_frames_in_pic_order_cnt_cycle read allocate ~105 TB, reachable from
// any multicast group on the segment.

// The parameter sets are the capture's own, so an init segment built from them is
// one mp4ff will accept — which is what makes the epoch assertions below about
// this parser rather than about a hand-typed SPS.
var (
	sps = []byte{
		0x67, 0x64, 0x00, 0x1F, 0xAC, 0xB4, 0x02, 0x84, 0x4D, 0xE0, 0x11, 0x1F,
		0x78, 0x0A, 0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x65,
	}
	pps    = []byte{0x68, 0xEF, 0x3C, 0xB0}
	aud    = []byte{0x09, 0x10}
	idr    = []byte{0x65, 0x88, 0x84, 0x00}
	nonIDR = []byte{0x41, 0x9A, 0x00, 0x01}
)

func annexB(nalus ...[]byte) []byte {
	var out []byte
	for _, nalu := range nalus {
		out = append(out, 0x00, 0x00, 0x00, 0x01)
		out = append(out, nalu...)
	}
	return out
}

func videoFrame(payload []byte) pes.Frame {
	return pes.Frame{PTS: 90000, DTS: 90000, HasPTS: true, Payload: payload}
}

func TestAnAccessUnitKeepsEveryNALItCarried(t *testing.T) {
	parser := NewAVC(1 << 20)

	var units []api.MediaUnit
	sets, err := parser.Parse(videoFrame(annexB(aud, sps, pps, idr)), &units)
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}
	if len(units) != 1 {
		t.Fatalf("one video PES payload produced %d access units, want 1", len(units))
	}

	want := []byte{}
	for _, nalu := range [][]byte{aud, sps, pps, idr} {
		want = binary.BigEndian.AppendUint32(want, uint32(len(nalu)))
		want = append(want, nalu...)
	}
	if !bytes.Equal(units[0].Payload, want) {
		t.Errorf("the access unit is\n %x\nwant\n %x", units[0].Payload, want)
	}
	if !units[0].RandomAccess {
		t.Error("an access unit carrying an IDR slice is not marked random access")
	}
	if sets == nil || units[0].ParamSets == nil {
		t.Fatal("the first access unit opened no parameter-set epoch")
	}
	if len(sets.Records) != 2 || !bytes.Equal(sets.Records[0], sps) || !bytes.Equal(sets.Records[1], pps) {
		t.Errorf("the epoch carries %d records, want the SPS then the PPS", len(sets.Records))
	}
	if sets.Codec != api.CodecAVC {
		t.Errorf("the epoch names codec %q, want avc", sets.Codec)
	}
}

func TestRepeatedParameterSetsDoNotOpenASecondEpoch(t *testing.T) {
	parser := NewAVC(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(aud, sps, pps, idr)), &units); err != nil {
		t.Fatalf("the first access unit: %v", err)
	}
	sets, err := parser.Parse(videoFrame(annexB(aud, sps, pps, idr)), &units)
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

func TestARepeatedParameterSetSubsetDoesNotOpenASecondEpoch(t *testing.T) {
	parser := NewAVC(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(aud, sps, pps, idr)), &units); err != nil {
		t.Fatalf("the first access unit: %v", err)
	}
	sets, err := parser.Parse(videoFrame(annexB(aud, sps, idr)), &units)
	if err != nil {
		t.Fatalf("the access unit repeating only the SPS: %v", err)
	}
	if sets != nil || units[1].ParamSets != nil {
		t.Error("an unchanged SPS repeated without the PPS opened a new epoch")
	}
}

func TestAChangedSequenceParameterSetOpensANewEpoch(t *testing.T) {
	parser := NewAVC(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(aud, sps, pps, idr)), &units); err != nil {
		t.Fatalf("the first access unit: %v", err)
	}

	// The same SPS with its level byte moved: a different resolution or level is
	// exactly the change that cannot be absorbed with out-of-band carriage, so it
	// is a new Configuration.
	changed := bytes.Clone(sps)
	changed[3] = 0x28
	sets, err := parser.Parse(videoFrame(annexB(aud, changed, pps, idr)), &units)
	if err != nil {
		t.Fatalf("the changed access unit: %v", err)
	}
	if sets == nil {
		t.Fatal("a changed sequence parameter set opened no epoch")
	}
	if !bytes.Equal(sets.Records[0], changed) {
		t.Error("the new epoch carries the old sequence parameter set")
	}
}

func TestAnAccessUnitWithNoTimestampIsRefused(t *testing.T) {
	parser := NewAVC(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{Payload: annexB(aud, nonIDR)}, &units); err == nil {
		t.Fatal("an access unit with no presentation timestamp was accepted; nothing may invent one")
	}
}

func TestANALOverItsBoundIsRefused(t *testing.T) {
	parser := NewAVC(64)

	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(annexB(aud, make([]byte, 4096))), &units); err == nil {
		t.Fatal("a 4 KiB NAL passed a 64-byte bound")
	}
	if len(units) != 0 {
		t.Errorf("a refused access unit produced %d units", len(units))
	}
}

// adtsFrame builds one ADTS frame: AAC-LC, 48 kHz, stereo, no CRC.
func adtsFrame(payload []byte) []byte {
	length := 7 + len(payload)
	header := []byte{
		0xFF, 0xF1, // sync, MPEG-4, layer 0, no CRC
		0x4C,       // AAC-LC, 48 kHz, channel config high bit
		0x80,       // stereo, then the top two bits of frame_length
		0x00, 0x00, // frame_length
		0xFC, // buffer fullness, one raw data block
	}
	header[3] |= byte(length >> 11 & 0x03)
	header[4] = byte(length >> 3)
	header[5] |= byte(length&0x07) << 5
	return append(header, payload...)
}

func TestAnAudioPESPayloadFramesEveryFrameItCarries(t *testing.T) {
	parser := NewADTS(1 << 20)

	payload := append(adtsFrame(bytes.Repeat([]byte{0x11}, 20)), adtsFrame(bytes.Repeat([]byte{0x22}, 30))...)
	payload = append(payload, adtsFrame(bytes.Repeat([]byte{0x33}, 40))...)

	var units []api.MediaUnit
	sets, err := parser.Parse(pes.Frame{PTS: 900000, DTS: 900000, HasPTS: true, Payload: payload}, &units)
	if err != nil {
		t.Fatalf("framing: %v", err)
	}
	if len(units) != 3 {
		t.Fatalf("a payload of three ADTS frames produced %d access units", len(units))
	}

	// One 1024-sample frame at 48 kHz is 1920 ticks of the 90 kHz clock, exactly.
	for i, unit := range units {
		if want := int64(900000 + i*1920); unit.PTS != want {
			t.Errorf("frame %d is at %d, want %d", i, unit.PTS, want)
		}
		if unit.DTS != unit.PTS {
			t.Errorf("frame %d has a decode time apart from its presentation time", i)
		}
		if !unit.RandomAccess {
			t.Errorf("audio frame %d is not a random-access point, but every audio frame is", i)
		}
		if len(unit.Payload) == 0 || unit.Payload[0] == 0xFF {
			t.Errorf("frame %d still carries its ADTS header", i)
		}
	}
	if sets == nil || sets.Codec != api.CodecAAC {
		t.Fatalf("the first frame opened epoch %v, want an aac one", sets)
	}
	// AAC-LC, 48 kHz, stereo is 0x1190 — two bytes, and the same two the golden
	// unit stream carries.
	if len(sets.Records) != 1 || !bytes.Equal(sets.Records[0], []byte{0x11, 0x90}) {
		t.Errorf("the AudioSpecificConfig is %x, want 1190", sets.Records)
	}
}

func TestAnAACRateThatCannotFitTheM1SampleEntryIsRefusedBeforeOpeningAnEpoch(t *testing.T) {
	parser := NewADTS(1 << 20)
	frame := adtsFrame(bytes.Repeat([]byte{0x11}, 20))
	frame[2] = frame[2]&^0x3C | 1<<2 // sampling_frequency_index 1: 88.2 kHz

	var units []api.MediaUnit
	sets, err := parser.Parse(pes.Frame{PTS: 900000, DTS: 900000, HasPTS: true, Payload: frame}, &units)
	if err == nil {
		t.Fatal("an 88.2 kHz AAC frame reached packaging even though M1 cannot describe its mp4a sample entry")
	}
	if sets != nil || len(units) != 0 {
		t.Fatalf("the refused frame opened epoch %v and emitted %d units", sets, len(units))
	}

	var supported []api.MediaUnit
	sets, err = parser.Parse(pes.Frame{
		PTS: 900000, DTS: 900000, HasPTS: true,
		Payload: adtsFrame(bytes.Repeat([]byte{0x22}, 20)),
	}, &supported)
	if err != nil {
		t.Fatalf("a supported frame after the refusal: %v", err)
	}
	if sets == nil || len(supported) != 1 || supported[0].ParamSets == nil {
		t.Fatal("the refused frame advanced the parser's epoch before a supported frame arrived")
	}
}

func TestAnADTSFrameLengthThatOverrunsThePayloadIsRefused(t *testing.T) {
	parser := NewADTS(1 << 20)

	lying := adtsFrame(bytes.Repeat([]byte{0x11}, 20))
	lying[4] = 0xFF // a frame length far past the bytes that arrived

	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: lying}, &units); err == nil {
		t.Fatal("a frame length overrunning the payload was accepted")
	}
}

// FuzzAVCAccessUnit drives the in-house annex-B splitter and the AVC epoch
// tracker behind it — the allocation-heavy in-house pieces. It once also stood
// in for the AC-3 target the technical design lists, back when this build
// registered no AC-3 parser; FuzzAC3Frames in ac3_test.go is that target now.
func FuzzAVCAccessUnit(f *testing.F) {
	f.Add(annexB(aud, sps, pps, idr))
	f.Add(annexB(aud, nonIDR))
	f.Add([]byte{0x00, 0x00, 0x01})
	f.Add([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x67})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, payload []byte) {
		const bound = 256

		parser := NewAVC(bound)
		var units []api.MediaUnit
		if _, err := parser.Parse(pes.Frame{PTS: 1, DTS: 1, HasPTS: true, Payload: payload}, &units); err != nil {
			return
		}
		for _, unit := range units {
			// Every NAL is length-prefixed, so the payload has to walk exactly to
			// its end: a prefix that overruns would be a sample an mdat cannot
			// carry and a decoder cannot read.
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

// FuzzADTSFrames drives the in-house audio framer (reuse risk R-3), where a sync
// word that appears inside coded audio is the input that matters.
func FuzzADTSFrames(f *testing.F) {
	f.Add(adtsFrame(bytes.Repeat([]byte{0x11}, 20)))
	f.Add(append(adtsFrame([]byte{0x01}), adtsFrame([]byte{0x02})...))
	f.Add([]byte{0xFF, 0xF1, 0x4C, 0x80, 0xFF, 0xFF, 0xFC})
	f.Add([]byte{0xFF, 0xF0})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, payload []byte) {
		const bound = 2048

		parser := NewADTS(bound)
		var units []api.MediaUnit
		if _, err := parser.Parse(pes.Frame{PTS: 1, DTS: 1, HasPTS: true, Payload: payload}, &units); err != nil {
			return
		}
		total := 0
		for _, unit := range units {
			if len(unit.Payload) == 0 {
				t.Fatal("an audio access unit with no payload was framed")
			}
			total += len(unit.Payload)
		}
		if total > len(payload) {
			t.Fatalf("%d bytes were framed out of a %d-byte payload", total, len(payload))
		}
	})
}

// TestASequenceParameterSetCannotAskForAHundredTerabytes is the regression for the
// crasher committed at testdata/fuzz/FuzzAVCAccessUnit/706a43f10995be73.
//
// mp4ff v0.55.0 reads num_ref_frames_in_pic_order_cnt_cycle without bounding it
// and allocates a slice of that many words, so a thirty-byte parameter set is an
// out-of-memory kill of the whole process — from any multicast group anyone on the
// segment can reach. The named test sits beside the seed because a corpus file says
// what input broke and a test says what the rule is.
func TestASequenceParameterSetCannotAskForAHundredTerabytes(t *testing.T) {
	// The seed verbatim: a crafted sequence parameter set and the minimal
	// picture parameter set that makes the pair describable, which is what makes
	// the epoch open and the parse happen.
	crafted := []byte("\x00\x00\x01'z00\x8c\x8c\x8c\x8c\x00\x00/\x00\x00\x00\x00\x00\x00\x0000000000X\x00\x000\x00\x00\x01(")

	parser := NewAVC(1 << 20)
	var units []api.MediaUnit
	if _, err := parser.Parse(videoFrame(crafted), &units); err == nil {
		t.Fatal("a crafted sequence parameter set was accepted; it allocates 105 TB downstream")
	}
	if len(units) != 0 {
		t.Errorf("a refused parameter set produced %d access units", len(units))
	}
}
