package es

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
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
// SPS that made mp4ff v0.55.0's unbounded
// num_ref_frames_in_pic_order_cnt_cycle read allocate ~105 TB, reachable from
// any multicast group on the segment. v0.56.0 bounds it too; this walk is now
// defence in depth, and sps.go says why it was kept.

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

// assertRecordsFitTheBound is the property both fuzz targets hold an epoch to.
//
// Every record is either a parameter set the bitstream carried, which the
// annex-B splitter already refused above the bound, or an SEI message this
// package re-encoded from one it decoded — so a record larger than the bound
// would mean something read past the access unit it was handed. An empty
// record is caught for the same reason: it is what a truncated re-encode would
// leave behind, and internal/packager would carry it into an init.
func assertRecordsFitTheBound(t *testing.T, sets *api.ParamSets, bound int) {
	t.Helper()
	if sets == nil {
		return
	}
	for i, record := range sets.Records {
		if len(record) == 0 || len(record) > bound {
			t.Fatalf("record %d of the epoch is %d bytes against a %d-byte bound",
				i, len(record), bound)
		}
	}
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

// TestATransportStreamParameterSetIsBoundByWhatAnAvcCCanCarry is #2677's group
// D: a parameter set in an AVC or HEVC access unit is held to
// paramsets.MaxRecord, the bound eRTMP holds one to, far under the NAL bound a
// slice gets. At the bound the epoch opens; one byte past it the access unit is
// refused and no unit is produced. Each set is one the readers take, padded with
// 0xFF so the annex-B splitter keeps every byte, so only the bound decides.
func TestATransportStreamParameterSetIsBoundByWhatAnAvcCCanCarry(t *testing.T) {
	padded := func(record []byte, size int) []byte {
		return append(bytes.Clone(record), bytes.Repeat([]byte{0xFF}, size-len(record))...)
	}
	for _, size := range []int{paramsets.MaxRecord, paramsets.MaxRecord + 1} {
		taken := size <= paramsets.MaxRecord
		for _, each := range []struct {
			what   string
			parser interface {
				Parse(pes.Frame, *[]api.MediaUnit) (*api.ParamSets, error)
			}
			payload []byte
		}{
			{"an AVC SPS", NewAVC(1 << 20), annexB(aud, padded(sps, size), pps, idr)},
			{"an AVC PPS", NewAVC(1 << 20), annexB(aud, sps, padded(pps, size), idr)},
			{"an HEVC VPS", NewHEVC(1 << 20), annexB(hevcAUD, padded(hevcVPS, size), hevcSPS, hevcPPS, hevcIDR)},
			{"an HEVC PPS", NewHEVC(1 << 20), annexB(hevcAUD, hevcVPS, hevcSPS, padded(hevcPPS, size), hevcIDR)},
		} {
			var units []api.MediaUnit
			sets, err := each.parser.Parse(videoFrame(each.payload), &units)
			if got := err == nil && sets != nil && len(units) == 1; got != taken {
				t.Errorf("%s of %d bytes: opened an epoch %t (%v, %d units), want %t under the %d-byte bound",
					each.what, size, got, err, len(units), taken, paramsets.MaxRecord)
			}
		}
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

// adtsFrameChannels builds one ADTS frame carrying a given
// channel_configuration, which is the one field adtsFrame fixes at stereo. The
// value is three bits split across two bytes — the low bit of byte 2 and the top
// two of byte 3 — so it is written here rather than poked at each call site.
func adtsFrameChannels(payload []byte, channels int) []byte {
	frame := adtsFrame(payload)
	frame[2] = frame[2]&^0x01 | byte(channels>>2)&0x01
	frame[3] = frame[3]&^0xC0 | byte(channels&0x03)<<6
	return frame
}

// TestAnADTSChannelConfigurationM1CannotFillIsRefusedBeforeOpeningAnEpoch is
// #148's regression. A corrupted header read as six channels passed validation,
// was copied into the AudioSpecificConfig verbatim, and — differing from the
// announced one — opened an epoch describing a 5.1 track the slate has no
// silence frame for, so the WARN arrived later and somewhere else, as a missing
// feature rather than as the malformed header it was.
//
// The two admitted arms state 1 and 2 as literals rather than reading the
// constants they bound, so they are a measurement and not a restatement:
// widening the ceiling to 7 turns every refusal arm red, and tightening it to 1
// turns the stereo arm red.
func TestAnADTSChannelConfigurationM1CannotFillIsRefusedBeforeOpeningAnEpoch(t *testing.T) {
	// 0 is not a count — it defers the layout to a program_config_element inside
	// the raw data block — and 3 through 7 are the multichannel layouts the slate
	// has committed no silence frame for. 6 is the value the committed corruption
	// plan actually produced.
	for _, channels := range []int{0, 3, 4, 5, 6, 7} {
		parser := NewADTS(1 << 20)
		var units []api.MediaUnit
		sets, err := parser.Parse(pes.Frame{
			PTS: 900000, DTS: 900000, HasPTS: true,
			Payload: adtsFrameChannels(bytes.Repeat([]byte{0x11}, 20), channels),
		}, &units)
		if err == nil {
			t.Errorf("an ADTS header declaring channel_configuration %d was admitted", channels)
		}
		if sets != nil || len(units) != 0 {
			t.Errorf("channel_configuration %d opened epoch %v and emitted %d units", channels, sets, len(units))
		}

		// And the refusal left no epoch behind for the next frame to be compared
		// against, which is what makes it a refusal rather than a deferral.
		var after []api.MediaUnit
		sets, err = parser.Parse(pes.Frame{
			PTS: 900000, DTS: 900000, HasPTS: true,
			Payload: adtsFrameChannels(bytes.Repeat([]byte{0x22}, 20), 2),
		}, &after)
		if err != nil {
			t.Errorf("a stereo frame after the channel_configuration %d refusal: %v", channels, err)
		}
		if sets == nil || len(after) != 1 || after[0].ParamSets == nil {
			t.Errorf("channel_configuration %d advanced the parser's epoch before a stereo frame arrived", channels)
		}
	}

	// Mono and stereo are the two internal/slate commits a silence frame for, and
	// the AudioSpecificConfig each opens carries the count the header declared —
	// AAC-LC at 48 kHz is 1188 for one channel and 1190 for two.
	for _, arm := range []struct {
		channels int
		asc      []byte
	}{
		{channels: 1, asc: []byte{0x11, 0x88}},
		{channels: 2, asc: []byte{0x11, 0x90}},
	} {
		parser := NewADTS(1 << 20)
		var units []api.MediaUnit
		sets, err := parser.Parse(pes.Frame{
			PTS: 900000, DTS: 900000, HasPTS: true,
			Payload: adtsFrameChannels(bytes.Repeat([]byte{0x11}, 20), arm.channels),
		}, &units)
		if err != nil {
			t.Fatalf("a %d-channel ADTS header was refused: %v", arm.channels, err)
		}
		if len(units) != 1 {
			t.Fatalf("a %d-channel ADTS frame produced %d access units", arm.channels, len(units))
		}
		if sets == nil || len(sets.Records) != 1 || !bytes.Equal(sets.Records[0], arm.asc) {
			t.Errorf("a %d-channel header opened %x, want an AudioSpecificConfig of %x",
				arm.channels, sets.Records, arm.asc)
		}
	}
}

// The two malformed sets below are the vectors mp4ff v0.56.0's own AVC range
// checks were written against — avc/pps_test.go's
// TestPPSParserNumSliceGroupsOutOfRange and avc/sps_test.go's
// TestSPSParserNumRefFramesInPicOrderCntCycle — carried here byte for byte
// rather than re-typed into something similar, so that a downgrade, a replace
// directive or a vendoring accident is caught by the identical input the
// upstream fix was proved against. Neither contains 00 00 01, so both survive
// annex-B encapsulation unchanged.
var (
	// A picture parameter set claiming 1048576 slice groups. Annex A of ISO/IEC
	// 14496-10 allows num_slice_groups_minus1 in [0, 7] for Baseline and
	// Extended and requires 0 in every other profile, so no bitstream can carry
	// this. mp4ff v0.55.0 read the field without bounding it and appended one
	// run_length_minus1 entry per signalled group, which turns these seven bytes
	// into 41689168 bytes of allocation before the read runs off the end;
	// v0.56.0 refuses it as "num_slice_groups_minus1 1048576 out of range
	// [0, 7]". After the 0x28 NAL header the bits are pic_parameter_set_id 0 and
	// seq_parameter_set_id 0 (one 1 bit each), two zero flags, and then twenty
	// zeros and a one — the exponential-Golomb prefix of 2^20.
	sliceGroupsPPS = []byte{0x28, 0xC0, 0x00, 0x00, 0x80, 0x00, 0x0E}

	// A sequence parameter set claiming 1212696098 entries in the picture-order
	// count cycle, where ISO/IEC 14496-10 Section 7.4.2.1.1 allows [0, 255]. It
	// is the same class of input as the crasher committed at
	// testdata/fuzz/FuzzAVCAccessUnit/706a43f10995be73 and asks for less — 9
	// gigabytes against that one's 105 terabytes — which makes it the more
	// dangerous of the two, because it is an allocation a machine may actually
	// serve before it dies. v0.56.0 refuses it as
	// "num_ref_frames_in_pic_order_cnt_cycle 1212696098 out of range [0, 255]".
	refFrameCycleSPS = []byte{
		0x27, 0x30, 0x30, 0x30, 0x03, 0x25, 0x27, 0x00, 0x00, 0x00, 0x02, 0x42,
		0x42, 0x31, 0x1F, 0x30, 0x31, 0x30, 0x30, 0x30, 0x30, 0x30,
	}
)

// FuzzAVCAccessUnit drives the in-house annex-B splitter and the AVC epoch
// tracker behind it — the allocation-heavy in-house pieces. It once also stood
// in for the AC-3 target the technical design lists, back when this build
// registered no AC-3 parser; FuzzAC3Frames in ac3_test.go is that target now.
//
// Two of its seeds are the malformed parameter sets mp4ff v0.56.0 learned to
// refuse, and they are fences rather than claims about this parser. The picture
// parameter set is never parsed here at all — epoch() reads only the sequence
// sets and carries everything else through as opaque records — so on this path
// the slice-group field is not read. It is read in internal/slate, whose
// prepareAVC hands the live records to avc.ParsePPSNALUnit to decide whether it
// can stand in for the track, and that is where a crafted PPS off a multicast
// group would have met the unbounded append. The sequence set does reach a
// parse here, but checkSPSBounds (sps.go) refuses the out-of-range count before
// mp4ff sees it, so that seed exercises this repository's own walk and fences
// both bounds at once — which is why it is worth keeping now that v0.56.0 has
// made the walk defence in depth rather than the only defence.
//
// Three more seeds drive the SEI extraction, and the property they hold it to
// is assertRecordsFitTheBound's: a malformed payload type 137 or 144 must
// produce no record rather than a record nobody can read, and no reading of
// one may allocate past MaxNALU. mp4ff's own sei.ExtractSEIData would, which is
// why internal/paramsets walks the messages itself.
func FuzzAVCAccessUnit(f *testing.F) {
	f.Add(annexB(aud, sps, pps, idr))
	f.Add(annexB(aud, nonIDR))
	// Each malformed set is paired with the capture's valid other half, because
	// a first epoch needs a sequence set and a picture set both: a lone
	// malformed record would be held without being ruled on and prove nothing.
	f.Add(annexB(aud, sps, sliceGroupsPPS, idr))
	f.Add(annexB(aud, refFrameCycleSPS, pps, idr))
	// The same set leading a valid SDR one, so it is the one the HDR
	// withdrawal check reads first (#652).
	f.Add(annexB(aud, refFrameCycleSPS, sps, pps, idr))
	// The SEI extraction, which is the other allocation-shaped read on this
	// path: a well-formed HDR pair, a message declaring far more payload than
	// the NAL unit holds — 64 bytes of 0xFF is 16320 bytes of declared payload
	// — and one whose payload is the wrong length for the type it names.
	f.Add(annexB(aud, sps, pps, seiNALU(avcSEIHeader, mastering137, light144), idr))
	f.Add(annexB(aud, sps, pps,
		append(append([]byte{0x06, 0x89}, bytes.Repeat([]byte{0xFF}, 64)...), 0x00, 0x80), idr))
	f.Add(annexB(aud, sps, pps, seiNALU(avcSEIHeader, []byte{0x89, 0x04, 0x01, 0x02, 0x03, 0x04}), idr))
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
			assertRecordsFitTheBound(t, unit.ParamSets, bound)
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

	// #148's vector and the admitted configuration the seeds above do not reach.
	// 6 is the channel_configuration the committed corruption plan produced, and
	// every frame above it here is stereo, so 1 is the other end of the bound —
	// between them the mutator starts from a frame on each side of a field three
	// bits wide split across two bytes.
	f.Add(adtsFrameChannels(bytes.Repeat([]byte{0x11}, 20), 6))
	f.Add(adtsFrameChannels(bytes.Repeat([]byte{0x11}, 20), 1))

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
// mp4ff v0.55.0 read num_ref_frames_in_pic_order_cnt_cycle without bounding it
// and allocated a slice of that many words, so a thirty-byte parameter set was an
// out-of-memory kill of the whole process — from any multicast group anyone on the
// segment can reach. Measured at that version while raising the floor: a fatal
// out-of-memory on a 105967052128256-byte block, which is the number sps.go's head
// comment states. v0.56.0 bounds the field upstream, so what this test now pins is
// the refusal being *ours* — it must not start passing because a dependency
// happens to be careful. The named test sits beside the seed because a corpus file
// says what input broke and a test says what the rule is.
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

// TestAChangedSPSIsBoundedBeforeTheHDRCheckReadsIt is #652. A changed SPS is
// read through mp4ff by the HDR withdrawal check (withdrawnHDR, #557) as well as
// by the parse that opens the epoch, and sps.go's bound exists so that no SPS
// reaches mp4ff unbounded whichever mp4ff go.mod names. So the access unit that
// changes the SDR epoch to an SPS whose poc-cycle count is out of range is
// refused by this package's own bound, by name, and the HDR check never sees it.
func TestAChangedSPSIsBoundedBeforeTheHDRCheckReadsIt(t *testing.T) {
	bound := checkSPSBounds(refFrameCycleSPS)
	if bound == nil {
		t.Fatal("the crafted SPS passes the bound, so this asserts nothing")
	}
	var reached [][]byte
	hdrTransfer = func(sets api.ParamSets) bool {
		reached = append(reached, sets.Records[0])
		return paramsets.HDRTransfer(sets)
	}
	t.Cleanup(func() { hdrTransfer = paramsets.HDRTransfer })

	parser := NewAVC(1 << 20)
	var units []api.MediaUnit
	if first, err := parser.Parse(videoFrame(annexB(aud, sps, pps, idr)), &units); err != nil || first == nil {
		t.Fatalf("the SDR access unit opened %+v (%v), want an epoch", first, err)
	}
	reached = nil
	_, err := parser.Parse(videoFrame(annexB(aud, refFrameCycleSPS, pps, idr)), &units)
	if err == nil || !strings.Contains(err.Error(), bound.Error()) {
		t.Errorf("the changed SPS was refused with %v, want this package's own %q", err, bound)
	}
	for _, record := range reached {
		if bytes.Equal(record, refFrameCycleSPS) {
			t.Error("the HDR check read the changed SPS before the bound refused it")
		}
	}
}

// The two SEI messages internal/demux/testdata/capture-hevc-hdr10.ts carries,
// as bytes on the wire: a payload type, a payload size, and a payload with its
// emulation prevention already in it. They are literals rather than something
// mp4ff encoded here, because the records this parser produces are checked
// against them — a test that wrote its expectation with the writer under test
// would only prove the writer agrees with itself.
//
// The values are x265's own command line, verbatim (docs/internal/ffmpeg-references.md):
// master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1)
// and max-cll=1000,400. Index 0 is green (ISO/IEC 23008-2 D.3.28).
var (
	mastering137 = []byte{
		0x89, 0x18, // payload type 137, 24 bytes
		0x33, 0xC2, 0x86, 0xC4, // G (13250, 34500)
		0x1D, 0x4C, 0x0B, 0xB8, // B (7500, 3000)
		0x84, 0xD0, 0x3E, 0x80, // R (34000, 16000)
		0x3D, 0x13, 0x40, 0x42, // white point D65 (15635, 16450)
		0x00, 0x98, 0x96, 0x80, // max mastering luminance 10000000
		// Min mastering luminance 1, which is 00 00 00 01 and therefore the one
		// field in either message that needs an emulation prevention byte: a
		// reader that walked the raw bytes rather than the escaped ones would
		// read this as 0x00000300 and be out by three orders of magnitude.
		0x00, 0x00, 0x03, 0x00, 0x01,
	}
	light144 = []byte{
		0x90, 0x04, // payload type 144, 4 bytes
		0x03, 0xE8, // MaxCLL 1000
		0x01, 0x90, // MaxFALL 400
	}

	// An unregistered message (payload type 5) of the shape x265 writes beside
	// the other two: a 16-byte UUID and then free text. It is in the composed
	// NAL below so that what the parser lifts out is measured against a NAL
	// carrying something it must leave alone.
	unregistered5 = append([]byte{0x05, 0x14},
		[]byte("0123456789abcdefx265")...)
)

// seiNALU frames a run of SEI messages as one NAL unit, the way an encoder
// does: the codec's NAL header, the messages back to back, and the rbsp
// trailing bits at the end (ISO/IEC 14496-10 7.3.2.3 and ISO/IEC 23008-2 7.3.5).
func seiNALU(header []byte, messages ...[]byte) []byte {
	nalu := append([]byte{}, header...)
	for _, message := range messages {
		nalu = append(nalu, message...)
	}
	return append(nalu, 0x80)
}

// The single-message NAL units the two parsers are expected to append to an
// epoch: the same messages, one per NAL, behind a minted header. AVC's SEI
// header is one byte and HEVC's is two.
var (
	avcSEIHeader  = []byte{0x06}
	hevcSEIHeader = []byte{0x4E, 0x01}
)

// recolour returns sps with its colour description — colour_primaries,
// transfer_characteristics and matrix_coeffs, three u(8) fields back to back
// from bit offset at — rewritten, and nothing else: an encoder that switched
// its transfer and kept every other field. The offsets the callers pass were
// found by searching each SPS for its own triple and checked by re-reading it
// through internal/paramsets (dimensions, sampling and range unchanged); the
// tests re-assert the transfer they rely on.
func recolour(sps []byte, at int, primaries, transfer, matrix byte) []byte {
	out := append([]byte{}, sps...)
	colour := uint32(primaries)<<16 | uint32(transfer)<<8 | uint32(matrix)
	for i := range 24 {
		bit, pos := byte(colour>>(23-i))&1, at+i
		out[pos/8] = out[pos/8]&^(0x80>>(pos%8)) | bit<<(7-pos%8)
	}
	return out
}

// bt709AVCSPS and its PPS are x264's BT.709 full-range pair, internal/paramsets'
// testBT709SPS under the command its comment records. Its colour description
// starts at bit 77.
var (
	bt709AVCSPS = []byte{
		0x67, 0x42, 0xC0, 0x0D, 0xDA, 0x05, 0x07, 0xEC, 0x05, 0xB8, 0x08, 0x08,
		0x0A, 0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x64, 0x1E,
		0x28, 0x55, 0x40,
	}
	bt709AVCPPS = []byte{0x68, 0xCE, 0x0F, 0xC8}
)

func colourAVCSPS(primaries, transfer, matrix byte) []byte {
	return recolour(bt709AVCSPS, 77, primaries, transfer, matrix)
}

// assertTransfer is the fixture guard: the SPS a row is about names the
// transfer the row says it does.
func assertTransfer(t *testing.T, sets api.ParamSets, want uint16) {
	t.Helper()
	colour, err := paramsets.VideoColour(sets)
	if err != nil || colour.Transfer != want {
		t.Fatalf("the fixture SPS reads as %+v (%v), want transfer %d", colour, err, want)
	}
}

// TestANewAVCSPSThatIsNotPQOrHLGWithdrawsTheHDRRecords is #557's AVC half, the
// user's decision of 2026-10-01: an HDR10 epoch, then a new SPS and no SEI. The
// carried mdcv and clli are dropped when the new SPS names neither PQ nor HLG,
// and kept when it names either. Before the fix every row carried them, so an
// HDR10-to-SDR switch wrote the old mastering display into the SDR init.
func TestANewAVCSPSThatIsNotPQOrHLGWithdrawsTheHDRRecords(t *testing.T) {
	pq := colourAVCSPS(9, 16, 9)
	carried := [][]byte{seiNALU(avcSEIHeader, mastering137), seiNALU(avcSEIHeader, light144)}
	for name, tc := range map[string]struct {
		next     []byte   // the new SPS
		transfer uint16   // what it names, guarded
		sei      [][]byte // what the new access unit itself carries
		want     [][]byte // the HDR records the new epoch holds
	}{
		"SDR, transfer 1":                 {next: colourAVCSPS(1, 1, 1), transfer: 1, want: nil},
		"an SPS that states no colour":    {next: sps, transfer: 2, want: nil},
		"PQ at P3 primaries, transfer 16": {next: colourAVCSPS(12, 16, 9), transfer: 16, want: carried},
		"HLG, transfer 18":                {next: colourAVCSPS(9, 18, 9), transfer: 18, want: carried},
		"SDR with its own content light": {next: colourAVCSPS(1, 1, 1), transfer: 1,
			sei: [][]byte{light144}, want: carried[1:]},
	} {
		t.Run(name, func(t *testing.T) {
			assertTransfer(t, api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{pq, bt709AVCPPS}}, 16)
			assertTransfer(t, api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{tc.next, bt709AVCPPS}}, tc.transfer)
			parser := NewAVC(1 << 20)
			var units []api.MediaUnit
			first, err := parser.Parse(videoFrame(annexB(aud, pq, bt709AVCPPS,
				seiNALU(avcSEIHeader, mastering137, light144), idr)), &units)
			if err != nil || first == nil || len(first.Records) != 4 {
				t.Fatalf("the HDR10 access unit opened %+v (%v), want its two sets and two HDR records", first, err)
			}
			nalus := [][]byte{aud, tc.next, bt709AVCPPS}
			if tc.sei != nil {
				nalus = append(nalus, seiNALU(avcSEIHeader, tc.sei...))
			}
			second, err := parser.Parse(videoFrame(annexB(append(nalus, idr)...)), &units)
			if err != nil || second == nil {
				t.Fatalf("the new SPS opened %+v (%v), want a new epoch", second, err)
			}
			got := second.Records[2:]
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

func TestTheAVCHDRSEIBecomesRecordsAndStillTravelsInTheSample(t *testing.T) {
	parser := NewAVC(1 << 20)
	sei := seiNALU(avcSEIHeader, unregistered5, mastering137, light144)

	var units []api.MediaUnit
	sets, err := parser.Parse(videoFrame(annexB(aud, sps, pps, sei, idr)), &units)
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}
	if sets == nil {
		t.Fatal("the first access unit opened no parameter-set epoch")
	}

	// After the picture parameter sets, 137 and then 144, each on its own — the
	// unregistered message is not in either record, so an encoder's build
	// string cannot move the epoch.
	want := [][]byte{sps, pps,
		seiNALU(avcSEIHeader, mastering137),
		seiNALU(avcSEIHeader, light144)}
	if len(sets.Records) != len(want) {
		t.Fatalf("the epoch carries %d records, want %d: the sets and the two HDR messages",
			len(sets.Records), len(want))
	}
	for i := range want {
		if !bytes.Equal(sets.Records[i], want[i]) {
			t.Errorf("record %d is\n %x\nwant\n %x", i, sets.Records[i], want[i])
		}
	}

	// And the access unit is the one the encoder framed. Two payload types are
	// copied into the epoch, not moved out of the sample: rewriting an SEI NAL
	// to drop a message a decoder already accepted would be a change to every
	// key frame's bytes for the sake of forty of them.
	sample := []byte{}
	for _, nalu := range [][]byte{aud, sps, pps, sei, idr} {
		sample = binary.BigEndian.AppendUint32(sample, uint32(len(nalu)))
		sample = append(sample, nalu...)
	}
	if !bytes.Equal(units[0].Payload, sample) {
		t.Errorf("the access unit is\n %x\nwant the bitstream's own\n %x", units[0].Payload, sample)
	}
}

// adtsFrameObjectType builds one ADTS frame declaring a given AAC object type.
// ADTS carries it as a two-bit profile that is the object type minus one, so
// the types it can state are 1 through 4. HE-AAC is object type 5, which this
// header cannot spell: an ADTS HE-AAC stream signals SBR implicitly behind an
// AAC-LC profile, and the framer sees an LC stream. The non-LC types an ADTS
// header can reach are Main, SSR and LTP.
func adtsFrameObjectType(payload []byte, objectType int) []byte {
	frame := adtsFrame(payload)
	frame[2] = frame[2]&^0xC0 | byte(objectType-1)<<6
	return frame
}

// TestAnADTSObjectTypeThatIsNotAACLCIsRefusedByNameBeforeOpeningAnEpoch is
// TIME-4's refusal at the demux, which no test asserted (#2175): disabling
// validateADTSForM1's object-type guard failed nothing, because Parse still
// refused the frame one step later, when mp4ff's AudioSpecificConfig encoder
// declined the type as "audioObjectType N not supported". That is a refusal,
// but not one an operator can act on: it never says AAC-LC. The assertion is
// on the name, so it holds only while validateADTSForM1 speaks first.
func TestAnADTSObjectTypeThatIsNotAACLCIsRefusedByNameBeforeOpeningAnEpoch(t *testing.T) {
	for _, objectType := range []int{1, 3, 4} {
		parser := NewADTS(1 << 20)
		var units []api.MediaUnit
		sets, err := parser.Parse(pes.Frame{
			PTS: 900000, DTS: 900000, HasPTS: true,
			Payload: adtsFrameObjectType(bytes.Repeat([]byte{0x11}, 20), objectType),
		}, &units)
		want := fmt.Sprintf("es: AAC object type %d is not AAC-LC", objectType)
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("an ADTS header declaring object type %d: err = %v, want one beginning %q", objectType, err, want)
		}
		if sets != nil || len(units) != 0 {
			t.Errorf("object type %d opened epoch %v and emitted %d units", objectType, sets, len(units))
		}
	}

	// AAC-LC is the one type admitted, so the refusal above is the guard and not
	// a framer that refuses every profile.
	parser := NewADTS(1 << 20)
	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{
		PTS: 900000, DTS: 900000, HasPTS: true,
		Payload: adtsFrameObjectType(bytes.Repeat([]byte{0x11}, 20), 2),
	}, &units); err != nil || len(units) != 1 {
		t.Errorf("an AAC-LC ADTS frame: err = %v, %d units", err, len(units))
	}
}

// TestAPictureOrderCycleOf255IsTakenAndOf256IsRefused pins
// maxRefFramesInPicOrderCntCycle at ISO/IEC 14496-10 Section 7.4.2.1.1's [0, 255].
// Each set is Baseline (profile_idc 0x42, so no chroma or scaling fields) with
// pic_order_cnt_type 1, written bit by bit after the 0x67 NAL header:
//
//	0x42 0x00 0x1F  profile_idc 66, no constraint flags, level_idc 31
//	0xD3            1 seq_parameter_set_id 0, 1 log2_max_frame_num_minus4 0, 010 pic_order_cnt_type 1,
//	                0 delta_pic_order_always_zero_flag, 1 offset_for_non_ref_pic 0, 1 offset_for_top_to_bottom_field 0
//	0x00 0x80 0x40  num_ref_frames_in_pic_order_cnt_cycle as exp-Golomb: 255 is codeNum+1 = 256 =
//	                eight zeros, a one, 00000000; 256 is eight zeros, a one, 00000001 (0xC0 ends it)
func TestAPictureOrderCycleOf255IsTakenAndOf256IsRefused(t *testing.T) {
	at255 := []byte{0x67, 0x42, 0x00, 0x1F, 0xD3, 0x00, 0x80, 0x40}
	at256 := []byte{0x67, 0x42, 0x00, 0x1F, 0xD3, 0x00, 0x80, 0xC0}

	if err := checkSPSBounds(at255); err != nil {
		t.Errorf("a cycle of 255 was refused: %v", err)
	}
	err := checkSPSBounds(at256)
	if err == nil || !strings.Contains(err.Error(), "asks for 256 reference frames") {
		t.Errorf("a cycle of 256 was refused with %v, want the count named", err)
	}
}

// TestAnADTSFrameWithACRCIsStrippedOfNineBytes is ISO/IEC 14496-3
// Section 1.A.3.2: protection_absent 0 puts a 16-bit crc_check after the 7-byte
// header, so the raw data block starts at byte 9 and frame_length counts them.
//
//	FF F0  sync, MPEG-4, layer 0, protection_absent 0
//	4C 80  AAC-LC, 48 kHz, stereo
//	01 A0  frame_length 13 = 9 + 4 payload bytes
//	FC     one raw data block
//	AB CD  crc_check
func TestAnADTSFrameWithACRCIsStrippedOfNineBytes(t *testing.T) {
	frame := []byte{0xFF, 0xF0, 0x4C, 0x80, 0x01, 0xA0, 0xFC, 0xAB, 0xCD, 0x11, 0x22, 0x33, 0x44}

	var units []api.MediaUnit
	if _, err := NewADTS(1<<20).Parse(pes.Frame{PTS: 900000, DTS: 900000, HasPTS: true, Payload: frame}, &units); err != nil {
		t.Fatalf("framing: %v", err)
	}
	if len(units) != 1 || !bytes.Equal(units[0].Payload, []byte{0x11, 0x22, 0x33, 0x44}) {
		t.Errorf("a CRC frame produced %+v, want one unit carrying 11223344", units)
	}
}
