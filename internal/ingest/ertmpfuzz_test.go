package ingest

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The two Enhanced RTMP parsers AD-9 makes a fuzz target before it makes them a
// feature: the FLV-tag → api.MediaUnit mapper, and sequence-header
// parameter-set extraction.
//
// Both take the bytes an FLV video tag carries and run them through the library
// call that frames them — h264.AVCC.Unmarshal, which is mediacommon's and is
// the allocation-bounded step — before reaching this package's own code. That
// is deliberate rather than convenient: the mapper's input is *not* a
// well-formed [][]byte in production, it is whatever a publisher sent, and a
// target that started from a valid NAL list would be fuzzing a fixture.
//
// The two targets share the same four seed shapes, because the same four bytes
// mean different things to the two functions: an empty access unit, a declared
// length that exceeds the tag, a sequence header with no SPS, and a sequence
// header whose SPS internal/paramsets refuses. Each is a shape that has broken
// a real parser in this repository before (#148's ADTS seed, #100's four mp4ff
// allocation fixes), and each reaches a different branch here.
//
// The invariants are the ones the rest of the pipeline is entitled to assume,
// and they are asserted rather than the absence of a panic being the whole
// test: a unit that claims to be a sample has a payload, its timestamps are the
// milliseconds the wire carried, and an epoch that is returned at all is one
// internal/paramsets can split and both manifest readers can describe.

// ertmpFuzzSeeds are the four shapes, as raw FLV video-tag payloads.
func ertmpFuzzSeeds() [][]byte {
	// One length-prefixed record, AVCC's own framing.
	record := func(nalu ...byte) []byte {
		out := binary.BigEndian.AppendUint32(nil, uint32(len(nalu)))
		return append(out, nalu...)
	}
	return [][]byte{
		// An empty access unit: no NAL units at all, which h264.AVCC reports
		// as ErrAVCCNoNALUs and the reader swallows rather than failing a
		// publish over.
		{},
		// A declared length that exceeds the tag: sixteen bytes promised, one
		// delivered. The refusal has to come from the framing and not from a
		// slice of the tail.
		{0x00, 0x00, 0x00, 0x10, 0x65},
		// A sequence header with no SPS: a PPS on its own. Well framed, and an
		// epoch cannot be opened from it.
		record(ertmpTestPPS...),
		// A sequence header whose SPS internal/paramsets refuses: three bytes
		// that are a syntactically plausible NAL of type 7 and not an SPS any
		// reader can size a picture from.
		append(record(0x67, 0x00, 0x00), record(ertmpTestPPS...)...),
	}
}

// FuzzERTMPVideoTag fuzzes the FLV-tag → api.MediaUnit mapper.
func FuzzERTMPVideoTag(f *testing.F) {
	for _, seed := range ertmpFuzzSeeds() {
		f.Add(true, int64(0), int64(0), seed)
		f.Add(false, int64(-1), int64(40), seed)
	}

	f.Fuzz(func(t *testing.T, avc bool, ptsMS, dtsMS int64, payload []byte) {
		codec := api.CodecHEVC
		if avc {
			codec = api.CodecAVC
		}
		// The library's own framing first, exactly as gortmplib's reader
		// performs it before it calls our callback. A tag it refuses never
		// reaches the mapper in production and must not reach it here.
		var au h264.AVCC
		if err := au.Unmarshal(payload); err != nil {
			return
		}

		// Bounded so a fuzzer cannot spend the budget on one multiplication:
		// the timestamps are a time.Duration in the library's hands, so a
		// value past what a duration holds is not a shape the wire produces.
		if ptsMS > 1<<40 || ptsMS < -(1<<40) || dtsMS > 1<<40 || dtsMS < -(1<<40) {
			return
		}
		pts := time.Duration(ptsMS) * time.Millisecond
		dts := time.Duration(dtsMS) * time.Millisecond

		unit, coded := ertmpVideoUnit(codec, videoTrack, pts, dts, au)
		if !coded {
			// An access unit with no coded picture is not a sample, and the
			// zero MediaUnit is what says so. A payload here would be a sample
			// with a duration and no picture in it.
			if len(unit.Payload) != 0 || unit.ParamSets != nil {
				t.Fatalf("an access unit with no coded picture produced a unit: %+v", unit)
			}
			return
		}

		if len(unit.Payload) == 0 {
			t.Fatal("a coded access unit produced an empty payload")
		}
		if unit.TrackID != videoTrack {
			t.Fatalf("the unit landed on track %q", unit.TrackID)
		}
		// The producer keeps the publisher's milliseconds and never rescales
		// them, which is the whole of SourceTimescale = 1000.
		if unit.PTS != ptsMS || unit.DTS != dtsMS {
			t.Fatalf("the unit carries PTS %d and DTS %d, want the wire's %d and %d",
				unit.PTS, unit.DTS, ptsMS, dtsMS)
		}
		// The payload is length-prefixed records and the prefixes add up: a
		// walk that ran off the end would be a sample internal/packager writes
		// into an mdat and no decoder can read.
		for off := 0; off < len(unit.Payload); {
			if len(unit.Payload)-off < 4 {
				t.Fatalf("the payload's record at byte %d has no length prefix", off)
			}
			size := int(binary.BigEndian.Uint32(unit.Payload[off:]))
			if size == 0 {
				t.Fatalf("the payload declares a zero-length record at byte %d", off)
			}
			off += 4
			if size > len(unit.Payload)-off {
				t.Fatalf("the payload's record at byte %d declares %d bytes of %d remaining",
					off-4, size, len(unit.Payload)-off)
			}
			off += size
		}
	})
}

// FuzzERTMPSequenceHeader fuzzes sequence-header parameter-set extraction, on
// both doors onto it.
//
// The property is that an epoch is returned only when it is usable: the whole
// point of validating here is that a refusal at the door names the sequence
// header, where a refusal three stages later names an init segment.
//
// Both doors over the same bytes, because #167 added the second one and it is
// the wider of the two. The in-band reading keeps only the NAL units whose own
// first byte says parameter set, so ertmpVideoEpoch sees a filtered list. An
// *extended* sequence start carries its parameter sets in a decoder
// configuration that has already claimed what each record is, and the tap hands
// those over as they came — so a record whose type byte disagrees with the
// array it was listed in reaches the validator, and only the validator stands
// between it and an init segment.
func FuzzERTMPSequenceHeader(f *testing.F) {
	for _, seed := range ertmpFuzzSeeds() {
		f.Add(true, seed)
		f.Add(false, seed)
	}

	f.Fuzz(func(t *testing.T, avc bool, payload []byte) {
		codec := api.CodecHEVC
		if avc {
			codec = api.CodecAVC
		}
		var au h264.AVCC
		if err := au.Unmarshal(payload); err != nil {
			return
		}

		usable := func(door string, sets *api.ParamSets, err error) {
			if err != nil {
				if sets != nil {
					t.Fatalf("%s refused and also returned %v", door, sets.Records)
				}
				return
			}
			if sets == nil {
				// No parameter set in the access unit at all, which is every
				// ordinary picture. Only the in-band reading answers this way;
				// the extended one refuses an empty record list by name.
				return
			}

			if sets.Codec != codec {
				t.Fatalf("%s opened an epoch on codec %q, want %q", door, sets.Codec, codec)
			}
			if len(sets.Records) == 0 {
				t.Fatalf("%s accepted an epoch with no records", door)
			}
			for i, record := range sets.Records {
				if len(record) == 0 {
					t.Fatalf("%s accepted an epoch whose record %d is empty", door, i)
				}
				if len(record) > maxERTMPParamSet {
					t.Fatalf("%s accepted an epoch whose record %d is %d bytes, past the %d-byte bound",
						door, i, len(record), maxERTMPParamSet)
				}
			}
			// Accepted means usable, by the two readers that decide whether a
			// manifest can be written at all.
			if _, _, err := paramsets.VideoDimensions(*sets); err != nil {
				t.Fatalf("%s accepted an epoch that cannot be sized: %v", door, err)
			}
			if _, err := paramsets.VideoCodecString(*sets); err != nil {
				t.Fatalf("%s accepted an epoch that cannot be described: %v", door, err)
			}
		}

		inBand, err := ertmpSequenceHeader(codec, au)
		usable("the in-band sequence header", inBand, err)

		extended, err := ertmpVideoEpoch(codec, au)
		usable("the extended sequence header", extended, err)
	})
}
