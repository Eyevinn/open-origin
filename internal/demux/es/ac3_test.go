package es

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// ac3Frame builds one AC-3 syncframe: 48 kHz, stereo, 192 kbps, bsid 8 — the
// shape ffmpeg's own encoder produced for internal/demux/testdata/capture-ac3.ts,
// so what these tests accept is what a real feed carries. The frame length is
// the table's, not a parameter: 192 kbps at 48 kHz is 768 bytes, always.
func ac3Frame(fill byte) []byte {
	frame := make([]byte, 768)
	copy(frame, []byte{
		0x0B, 0x77, // syncword
		0x00, 0x00, // crc1, not verified by the framer
		0x14, // fscod 0 (48 kHz), frmsizecod 20 (192 kbps, even row)
		0x40, // bsid 8, bsmod 0
		0x40, // acmod 2 (L/R), dsurmod 0, lfeon 0
	})
	for i := 7; i < len(frame); i++ {
		frame[i] = fill
	}
	return frame
}

// eac3Frame builds one E-AC-3 syncframe: 48 kHz, 3/2+LFE, six blocks, 1536
// bytes (384 kbps), bsid 16 — capture-eac3.ts's shape by the same reasoning.
func eac3Frame(fill byte) []byte {
	frame := make([]byte, 1536)
	copy(frame, []byte{
		0x0B, 0x77, // syncword
		0x02, 0xFF, // strmtyp 0, substreamid 0, frmsiz 767 (1536 bytes)
		0x3F, // fscod 0 (48 kHz), numblkscod 3 (six blocks), acmod 7 (3/2), lfeon 1
		0x80, // bsid 16
	})
	for i := 6; i < len(frame); i++ {
		frame[i] = fill
	}
	return frame
}

func ac3Frame44100(fill byte, padded bool) []byte {
	frameSizeCode := byte(20)
	if padded {
		frameSizeCode++
	}
	frame := make([]byte, 2*ac3FrameWords(1, uint(frameSizeCode)))
	copy(frame, []byte{
		0x0B, 0x77,
		0x00, 0x00,
		0x40 | frameSizeCode, // fscod 1 (44.1 kHz), 192 kbps alternating table row
		0x40,
		0x40,
	})
	for i := 7; i < len(frame); i++ {
		frame[i] = fill
	}
	return frame
}

// assertUnitOwnsItsBytes fails when a unit's bytes changed after its input was
// cleared: it starts with the syncword and ends in its frame's fill byte.
func assertUnitOwnsItsBytes(t *testing.T, unit api.MediaUnit, fill byte) {
	t.Helper()
	if len(unit.Payload) < 8 || unit.Payload[0] != 0x0B || unit.Payload[1] != 0x77 ||
		unit.Payload[len(unit.Payload)-1] != fill {
		t.Errorf("a unit changed with its input: it must be a copy (pes.Frame.Payload is reused)")
	}
}

func TestAnAC3PESPayloadFramesEverySyncframeItCarries(t *testing.T) {
	parser := NewAC3(1 << 20)

	payload := append(ac3Frame(0x11), ac3Frame(0x22)...)
	payload = append(payload, ac3Frame(0x33)...)

	var units []api.MediaUnit
	sets, err := parser.Parse(pes.Frame{PTS: 900000, DTS: 900000, HasPTS: true, Payload: payload}, &units)
	if err != nil {
		t.Fatalf("framing: %v", err)
	}
	if len(units) != 3 {
		t.Fatalf("a payload of three syncframes produced %d access units", len(units))
	}

	// The assembler hands its buffer back for the frame after next (pes.go), so
	// a unit that still views the payload is overwritten. Clear it as that would.
	clear(payload)
	for i, fill := range []byte{0x11, 0x22, 0x33} {
		assertUnitOwnsItsBytes(t, units[i], fill)
	}

	// One six-block syncframe is 1536 samples: 2880 ticks of the 90 kHz clock
	// at 48 kHz, exactly.
	for i, unit := range units {
		if want := int64(900000 + i*2880); unit.PTS != want {
			t.Errorf("frame %d is at %d, want %d", i, unit.PTS, want)
		}
		if unit.DTS != unit.PTS {
			t.Errorf("frame %d has a decode time apart from its presentation time", i)
		}
		if !unit.RandomAccess {
			t.Errorf("syncframe %d is not a random-access point, but every syncframe is", i)
		}
		// Unlike ADTS, the header stays: an AC-3 sample in an mp4 is the whole
		// syncframe, syncword included (ETSI TS 102 366 Annex F).
		if len(unit.Payload) != 768 || unit.Payload[0] != 0x0B || unit.Payload[1] != 0x77 {
			t.Errorf("frame %d is %d bytes starting %x; a sample is the complete syncframe",
				i, len(unit.Payload), unit.Payload[:2])
		}
	}
	if sets == nil || sets.Codec != api.CodecAC3 {
		t.Fatalf("the first frame opened epoch %v, want an ac3 one", sets)
	}
	assertDac3(t, sets.Records, dac3Want{fscod: 0, bsid: 8, acmod: 2, lfeon: 0, bitRateCode: 10})
}

func TestAnEAC3PESPayloadIsFramedAndDescribedAsEAC3(t *testing.T) {
	parser := NewAC3(1 << 20)

	payload := append(eac3Frame(0x11), eac3Frame(0x22)...)

	var units []api.MediaUnit
	sets, err := parser.Parse(pes.Frame{PTS: 90000, DTS: 90000, HasPTS: true, Payload: payload}, &units)
	if err != nil {
		t.Fatalf("framing: %v", err)
	}
	if len(units) != 2 {
		t.Fatalf("a payload of two syncframes produced %d access units", len(units))
	}
	clear(payload)
	for i, fill := range []byte{0x11, 0x22} {
		assertUnitOwnsItsBytes(t, units[i], fill)
	}
	if want := int64(90000 + 2880); units[1].PTS != want {
		t.Errorf("the second frame is at %d, want %d", units[1].PTS, want)
	}
	if sets == nil || sets.Codec != api.CodecEAC3 {
		t.Fatalf("the first frame opened epoch %v, want an eac3 one", sets)
	}
	if len(sets.Records) != 1 {
		t.Fatalf("the epoch carries %d records, want one dec3 box", len(sets.Records))
	}
	decoded, err := mp4.DecodeBox(0, bytes.NewReader(sets.Records[0]))
	if err != nil {
		t.Fatalf("the record does not decode as a box: %v", err)
	}
	dec3, isDec3 := decoded.(*mp4.Dec3Box)
	if !isDec3 {
		t.Fatalf("the record decodes as %q, want dec3", decoded.Type())
	}
	if dec3.DataRate != 384 {
		t.Errorf("the dec3 states %d kbps, want the 384 the frame size and rate imply", dec3.DataRate)
	}
	if len(dec3.EC3Subs) != 1 || dec3.EC3Subs[0].ACMod != 7 || dec3.EC3Subs[0].LFEOn != 1 {
		t.Errorf("the dec3 substreams are %+v, want one 3/2+LFE substream", dec3.EC3Subs)
	}
	if channels, _ := dec3.ChannelInfo(); channels != 6 {
		t.Errorf("the dec3 describes %d channels, want 6", channels)
	}
}

func TestEAC3TimestampsAccumulateEachFramesDeclaredBlockCount(t *testing.T) {
	parser := NewAC3(1 << 20)

	oneBlock := eac3Frame(0x11)
	oneBlock[4] &^= 0x30 // numblkscod 0: one 256-sample block
	payload := append(eac3Frame(0x22), oneBlock...)
	payload = append(payload, eac3Frame(0x33)...)

	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{PTS: 90000, DTS: 90000, HasPTS: true, Payload: payload}, &units); err != nil {
		t.Fatalf("framing mixed-block-count syncframes: %v", err)
	}
	if len(units) != 3 {
		t.Fatalf("three syncframes produced %d access units", len(units))
	}
	// Six blocks are 2880 ticks and one block is 480 ticks. The third
	// frame's timestamp therefore depends on both preceding headers, not on
	// its own block count multiplied by its index.
	if want := int64(92880); units[1].PTS != want {
		t.Errorf("the one-block frame is at %d, want %d after the first frame's six blocks", units[1].PTS, want)
	}
	if want := int64(93360); units[2].PTS != want {
		t.Errorf("the third frame is at %d, want %d after six blocks then one", units[2].PTS, want)
	}
}

func TestA44KHzPESDistributesFractionalTransportTicksWithoutCumulativeLoss(t *testing.T) {
	const frames = 200
	payload := make([]byte, 0, frames*836)
	for i := 0; i < frames; i++ {
		payload = append(payload, ac3Frame44100(byte(i), i%2 != 0)...)
	}

	var units []api.MediaUnit
	if _, err := NewAC3(1<<20).Parse(pes.Frame{PTS: 90000, HasPTS: true, Payload: payload}, &units); err != nil {
		t.Fatalf("framing a long 44.1 kHz PES: %v", err)
	}
	if len(units) != frames {
		t.Fatalf("%d syncframes produced %d units", frames, len(units))
	}
	for i, unit := range units {
		want := int64(90000) + int64(i)*6*ac3SamplesPerBlock*mpegTSTimescale/44100
		if unit.PTS != want {
			t.Fatalf("frame %d is at %d, want cumulative-sample timestamp %d", i, unit.PTS, want)
		}
	}
	if got := units[len(units)-1].PTS - units[0].PTS; got <= int64(frames-1)*3134 {
		t.Fatalf("the long PES advanced only %d ticks; independently truncated steps were not corrected", got)
	}
}

func TestAMixedRateDolbyPESProducesNoPartialUnitsOrEpoch(t *testing.T) {
	parser := NewAC3(1 << 20)
	payload := append(ac3Frame(0x11), ac3Frame44100(0x22, false)...)

	var units []api.MediaUnit
	sets, err := parser.Parse(pes.Frame{PTS: 90000, HasPTS: true, Payload: payload}, &units)
	if err == nil {
		t.Fatal("a Dolby PES that changes sample rate was accepted")
	}
	if sets != nil || len(units) != 0 {
		t.Fatalf("the refused mixed-rate PES opened epoch %v and emitted %d units", sets, len(units))
	}

	sets, err = parser.Parse(pes.Frame{PTS: 90000, HasPTS: true, Payload: ac3Frame(0x33)}, &units)
	if err != nil {
		t.Fatalf("a valid frame after the refusal: %v", err)
	}
	if sets == nil || len(units) != 1 || units[0].ParamSets == nil {
		t.Fatal("the mixed-rate refusal advanced the parser epoch before valid input arrived")
	}
}

func TestRepeatedSyncframeConfigurationOpensNoSecondEpoch(t *testing.T) {
	parser := NewAC3(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: ac3Frame(0x11)}, &units); err != nil {
		t.Fatalf("the first payload: %v", err)
	}
	sets, err := parser.Parse(pes.Frame{PTS: 2881, HasPTS: true, Payload: ac3Frame(0x22)}, &units)
	if err != nil {
		t.Fatalf("the second payload: %v", err)
	}
	if sets != nil {
		t.Error("the same bit stream information a second time opened a new epoch; only a change is a change")
	}
	if units[1].ParamSets != nil {
		t.Error("a frame that opened no epoch carries parameter sets")
	}
}

func TestASyntaxChangeOnOnePIDOpensANewEpochWithTheNewCodec(t *testing.T) {
	parser := NewAC3(1 << 20)

	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: ac3Frame(0x11)}, &units); err != nil {
		t.Fatalf("the AC-3 payload: %v", err)
	}
	sets, err := parser.Parse(pes.Frame{PTS: 2881, HasPTS: true, Payload: eac3Frame(0x22)}, &units)
	if err != nil {
		t.Fatalf("the E-AC-3 payload: %v", err)
	}
	if sets == nil || sets.Codec != api.CodecEAC3 {
		t.Fatalf("an E-AC-3 frame after AC-3 opened epoch %v, want an eac3 one", sets)
	}
}

func TestASyncframeLengthThatOverrunsThePayloadIsRefused(t *testing.T) {
	parser := NewAC3(1 << 20)

	var units []api.MediaUnit
	truncated := ac3Frame(0x11)[:512] // the header claims 768 bytes
	if _, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: truncated}, &units); err == nil {
		t.Fatal("a frame length overrunning the payload was accepted")
	}
}

func TestASyncframeOverItsBoundIsRefused(t *testing.T) {
	parser := NewAC3(512)

	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: ac3Frame(0x11)}, &units); err == nil {
		t.Fatal("a 768-byte syncframe passed a 512-byte bound")
	}
}

func TestAMalformedTailProducesNoPartialSyncframesOrEpoch(t *testing.T) {
	parser := NewAC3(1 << 20)

	payload := append(ac3Frame(0x11), []byte{0x0B, 0x77}...)
	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: payload}, &units); err == nil {
		t.Fatal("a valid syncframe followed by a truncated one was accepted")
	}
	if len(units) != 0 {
		t.Fatalf("a malformed PES payload produced %d partial units", len(units))
	}

	sets, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: ac3Frame(0x22)}, &units)
	if err != nil {
		t.Fatalf("a valid payload after the malformed one: %v", err)
	}
	if sets == nil {
		t.Error("the malformed payload advanced the parameter-set epoch before it was refused")
	}
}

func TestASampleRateChangeWithinOnePESProducesNoPartialUnitsOrEpoch(t *testing.T) {
	parser := NewAC3(1 << 20)
	payload := append(ac3Frame(0x11), ac3Frame44100(0x22, false)...)

	var units []api.MediaUnit
	if _, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: payload}, &units); err == nil {
		t.Fatal("one PES containing two sample rates was accepted")
	}
	if len(units) != 0 {
		t.Fatalf("the mixed-rate PES produced %d partial units", len(units))
	}

	sets, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: ac3Frame(0x33)}, &units)
	if err != nil {
		t.Fatalf("a valid payload after the mixed-rate one: %v", err)
	}
	if sets == nil {
		t.Error("the mixed-rate PES advanced the parameter-set epoch before it was refused")
	}
}

func TestTheSyncframesThisBuildDoesNotPackageAreRefusedByName(t *testing.T) {
	dependent := eac3Frame(0x11)
	dependent[2] |= 0x40 // strmtyp 1: a dependent substream

	secondProgram := eac3Frame(0x11)
	secondProgram[2] |= 0x08 // substreamid 1: a second program

	reservedRate := ac3Frame(0x11)
	reservedRate[4] |= 0xC0 // fscod 3: reserved in AC-3

	betweenSyntaxes := ac3Frame(0x11)
	betweenSyntaxes[5] = 9 << 3 // bsid 9: neither AC-3 nor E-AC-3

	for name, tc := range map[string]struct {
		payload []byte
		names   string
	}{
		"a dependent substream":   {dependent, "dependent"},
		"a second program":        {secondProgram, "second program"},
		"a reserved sample rate":  {reservedRate, "reserved"},
		"a bsid between syntaxes": {betweenSyntaxes, "neither AC-3"},
	} {
		parser := NewAC3(1 << 20)
		var units []api.MediaUnit
		_, err := parser.Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: tc.payload}, &units)
		if err == nil {
			t.Errorf("%s was framed rather than refused", name)
			continue
		}
		if !strings.Contains(err.Error(), tc.names) {
			t.Errorf("%s failed with %q, which does not say %q", name, err, tc.names)
		}
		if len(units) != 0 {
			t.Errorf("%s produced %d units besides its error", name, len(units))
		}
	}
}

// dac3Want is what a dac3 record must say, field by field, so a failure names
// the field rather than diffing box bytes.
type dac3Want struct {
	fscod, bsid, acmod, lfeon, bitRateCode byte
}

func assertDac3(t *testing.T, records [][]byte, want dac3Want) {
	t.Helper()
	if len(records) != 1 {
		t.Fatalf("the epoch carries %d records, want one dac3 box", len(records))
	}
	decoded, err := mp4.DecodeBox(0, bytes.NewReader(records[0]))
	if err != nil {
		t.Fatalf("the record does not decode as a box: %v", err)
	}
	dac3, isDac3 := decoded.(*mp4.Dac3Box)
	if !isDac3 {
		t.Fatalf("the record decodes as %q, want dac3", decoded.Type())
	}
	if dac3.FSCod != want.fscod || dac3.BSID != want.bsid || dac3.ACMod != want.acmod ||
		dac3.LFEOn != want.lfeon || dac3.BitRateCode != want.bitRateCode {
		t.Errorf("the dac3 says fscod=%d bsid=%d acmod=%d lfeon=%d brc=%d, want %+v",
			dac3.FSCod, dac3.BSID, dac3.ACMod, dac3.LFEOn, dac3.BitRateCode, want)
	}
}

// FuzzAC3Frames drives the in-house syncframe framer (reuse risk R-3) — the
// target the technical design's fuzz list names, landed with the framer it
// fuzzes. As with ADTS, a sync word appearing inside coded audio is the input
// that matters, and both syntaxes hang off one bsid field the fuzzer will
// happily set to all sixteen values.
func FuzzAC3Frames(f *testing.F) {
	f.Add(ac3Frame(0x11))
	f.Add(eac3Frame(0x22))
	f.Add(append(ac3Frame(0x01), eac3Frame(0x02)...))
	f.Add([]byte{0x0B, 0x77, 0x00, 0x00, 0x14, 0x40, 0x40})
	f.Add([]byte{0x0B, 0x77})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, payload []byte) {
		const bound = 2048

		parser := NewAC3(bound)
		var units []api.MediaUnit
		if _, err := parser.Parse(pes.Frame{PTS: 1, DTS: 1, HasPTS: true, Payload: payload}, &units); err != nil {
			return
		}
		total := 0
		for _, unit := range units {
			if len(unit.Payload) == 0 {
				t.Fatal("an audio access unit with no payload was framed")
			}
			if len(unit.Payload) > bound {
				t.Fatalf("a %d-byte syncframe came out of a %d-byte bound", len(unit.Payload), bound)
			}
			total += len(unit.Payload)
		}
		if total > len(payload) {
			t.Fatalf("%d bytes were framed out of a %d-byte payload", total, len(payload))
		}
	})
}

// TestTheBsidBoundariesSelectTheSyntax pins ETSI TS 102 366 Annex E's split: bsid
// 8 and below is AC-3, 11 through 16 is E-AC-3, and 9, 10 and 17 are neither.
// Each bsid is written into the five bits at byte 5 of a frame whose other
// fields are valid in the syntax that bsid selects, so only the bsid decides.
func TestTheBsidBoundariesSelectTheSyntax(t *testing.T) {
	for _, tc := range []struct {
		bsid  byte
		frame func(byte) []byte
		codec api.CodecID
		bad   bool
	}{
		{bsid: 6, frame: ac3Frame, codec: api.CodecAC3},
		{bsid: 8, frame: ac3Frame, codec: api.CodecAC3},
		{bsid: 9, frame: ac3Frame, bad: true},
		{bsid: 10, frame: ac3Frame, bad: true},
		{bsid: 11, frame: eac3Frame, codec: api.CodecEAC3},
		{bsid: 16, frame: eac3Frame, codec: api.CodecEAC3},
		{bsid: 17, frame: eac3Frame, bad: true},
	} {
		frame := tc.frame(0x11)
		frame[5] = tc.bsid << 3
		var units []api.MediaUnit
		sets, err := NewAC3(1<<20).Parse(pes.Frame{PTS: 1, HasPTS: true, Payload: frame}, &units)
		if tc.bad {
			if err == nil || !strings.Contains(err.Error(), "neither AC-3") {
				t.Errorf("bsid %d was %v, want refused as neither syntax", tc.bsid, err)
			}
			continue
		}
		if err != nil || sets == nil || sets.Codec != tc.codec {
			t.Errorf("bsid %d gave %+v (%v), want a %s epoch", tc.bsid, sets, err, tc.codec)
		}
	}
}
