package es

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The NAL unit types this parser has an opinion about. Everything else is copied
// through untouched: an access unit delimiter, an SEI message and a slice all
// belong in the mdat, and a parser that dropped what it did not recognize would
// be deciding what a decoder needs.
//
// SEI is the one type that is both read and copied. Two of its payload types
// describe the init rather than the picture — the mastering display colour
// volume and the content light level (DEMUX-13) — so a copy of each is lifted
// into the epoch's records, while the NAL unit itself travels in the sample
// exactly as the encoder framed it. That is a copy and not a move on purpose:
// re-emitting an SEI NAL without one of its messages would rewrite bytes a
// decoder has already accepted, to save forty of them per key frame.
const (
	nalSliceIDR = 5
	nalSEI      = 6
	nalSPS      = 7
	nalPPS      = 8
)

// lengthPrefix is the four-byte NAL length an avcC with lengthSizeMinusOne=3
// declares. Four rather than the two a small frame would fit in, because the
// prefix size is stated once in the init segment and every sample in the
// Configuration has to use it.
const lengthPrefix = 4

// AVC parses an H.264 elementary stream.
//
// It holds the parameter sets it has seen, because that is the whole of a
// parameter-set epoch: the epoch opens when the SPS or PPS bytes differ from the
// ones in force, and out-of-band carriage (avc1, PKG-1) makes any such change
// definitive — a new init, a new Configuration.
type AVC struct {
	maxNALU int

	sps, pps         [][]byte
	mastering, light []byte
	announced        bool
}

// NewAVC returns an AVC parser bounded by maxNALU bytes per NAL unit.
func NewAVC(maxNALU int) *AVC {
	return &AVC{maxNALU: maxNALU}
}

// Parse turns one PES payload into one access unit.
//
// A video PES packet is one access unit — that is what the payload-unit start
// indicator delimits — so exactly one unit is appended, and its payload is every
// NAL the frame carried, in order, each with a four-byte length prefix. Nothing is
// filtered out: in-band parameter sets stay in the sample where the encoder put
// them, which costs a few bytes a segment and keeps the bytes this packager writes
// the bytes it was given.
//
// The returned ParamSets is non-nil exactly when the epoch changed, and it is also
// stamped on the appended unit — api.MediaUnit's rule is that the sets ride on the
// one unit that opens the epoch, and this is the only place that knows which unit
// that is.
func (p *AVC) Parse(frame pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error) {
	if !frame.HasPTS {
		// An access unit with no timestamp cannot be placed on a grid, and
		// inventing one from the previous frame's rate would be re-timing —
		// which this packager does not do (PKG-6).
		return nil, errors.New("es: an AVC access unit arrived with no presentation timestamp")
	}

	nalus, err := splitAnnexB(frame.Payload, p.maxNALU)
	if err != nil {
		return nil, fmt.Errorf("es: splitting an AVC access unit: %w", err)
	}
	if len(nalus) == 0 {
		return nil, nil
	}

	var (
		sps, pps         [][]byte
		mastering, light []byte
		idr              bool
		size             int
	)
	for _, nalu := range nalus {
		switch nalu[0] & 0x1F {
		case nalSPS:
			sps = append(sps, nalu)
		case nalPPS:
			pps = append(pps, nalu)
		case nalSEI:
			mastering, light = hdrSEI(api.CodecAVC, nalu, mastering, light)
		case nalSliceIDR:
			idr = true
		}
		size += lengthPrefix + len(nalu)
	}

	payload := make([]byte, 0, size)
	for _, nalu := range nalus {
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
		payload = append(payload, nalu...)
	}

	unit := api.MediaUnit{
		Payload:      payload,
		PTS:          frame.PTS,
		DTS:          frame.DTS,
		RandomAccess: idr,
	}

	sets, err := p.epoch(sps, pps, mastering, light)
	if err != nil {
		return nil, err
	}
	unit.ParamSets = sets

	*out = append(*out, unit)
	return sets, nil
}

// epoch decides whether the parameter sets this access unit carried open a new
// epoch, and validates them before saying so.
//
// The SPS is parsed rather than merely stored. A set that mp4ff cannot read is a
// set the packager cannot build an init from, and finding that out here — where
// the failure names the bitstream — beats finding it out three stages later where
// it names an init segment.
//
// The two HDR records are held to exactly the parameter sets' rule, which has a
// consequence worth stating rather than discovering: they are init-defining, so
// a stream that changes its mastering display mid-flight opens a new
// Configuration — a new init, a new period, a discontinuity for every player
// watching. That is the right answer, because the boxes describing the old
// colour volume are in the old init and no player re-reads one, but it is a
// real cost and an encoder that jitters its max-cll pays it.
func (p *AVC) epoch(sps, pps [][]byte, mastering, light []byte) (*api.ParamSets, error) {
	if len(sps) == 0 && len(pps) == 0 && mastering == nil && light == nil {
		return nil, nil
	}
	// The access unit's own sets: a carried-forward one was bounded when it came.
	if err := boundRecords(sps, pps); err != nil {
		return nil, err
	}

	// A change to one half is still a change, but a first epoch needs both: an
	// init segment cannot be written from an SPS with no PPS.
	next := struct {
		sps, pps         [][]byte
		mastering, light []byte
	}{sps: sps, pps: pps, mastering: mastering, light: light}
	if len(next.sps) == 0 {
		next.sps = p.sps
	}
	if len(next.pps) == 0 {
		next.pps = p.pps
	}
	// The HDR records carry forward on the same rule and for the same reason: an
	// encoder writes them on key frames only, so an access unit that carries
	// none has not withdrawn them any more than one carrying no PPS has
	// withdrawn the picture parameter set. withdrawnHDR is the one exception.
	if next.mastering == nil {
		next.mastering = p.mastering
	}
	if next.light == nil {
		next.light = p.light
	}
	if len(next.sps) == 0 || len(next.pps) == 0 {
		return nil, nil
	}
	// The bound comes first, and at the v0.55.0 floor it was the only thing
	// standing between a crafted 30-byte set and an out-of-memory kill. v0.56.0
	// bounds the same field upstream, so it is now this package's own refusal
	// rather than the only one; sps.go says why that is worth keeping. Ahead of
	// withdrawnHDR and not only of the parse below, because that reads a changed
	// SPS through mp4ff too (dev-652). The access unit's own sets are the ones to
	// bound: a carried-forward one was bounded when it arrived.
	for _, record := range sps {
		if err := checkSPSBounds(record); err != nil {
			return nil, err
		}
	}
	if withdrawnHDR(sps, p.sps, api.ParamSets{Codec: api.CodecAVC, Records: slices.Concat(next.sps, next.pps)}) {
		next.mastering, next.light = mastering, light
	}

	// Compared after the carry-forward, not before: an access unit repeating one
	// unchanged half is the epoch in force restated, not a change. The HEVC path
	// orders it the same way.
	if p.announced &&
		slices.EqualFunc(next.sps, p.sps, bytes.Equal) &&
		slices.EqualFunc(next.pps, p.pps, bytes.Equal) &&
		bytes.Equal(next.mastering, p.mastering) &&
		bytes.Equal(next.light, p.light) {
		return nil, nil
	}

	for _, record := range next.sps {
		if _, err := avc.ParseSPSNALUnit(record, false); err != nil {
			return nil, fmt.Errorf("es: the AVC sequence parameter set does not parse: %w", err)
		}
	}

	// The sets are views into the frame, whose buffer the assembler reuses, and
	// they are kept for the next comparison and handed out in the ParamSets.
	next.sps, next.pps = cloneRecords(next.sps), cloneRecords(next.pps)
	p.sps, p.pps, p.announced = next.sps, next.pps, true
	p.mastering, p.light = next.mastering, next.light

	// The order is fixed and the fixed order is the point: internal/channel
	// compares two epochs as ordered raw records (sameParamSets), so appending
	// the HDR pair anywhere but after the picture parameter sets, or 144 before
	// 137, would mint a Configuration on a stream that had not changed.
	records := make([][]byte, 0, len(next.sps)+len(next.pps)+2)
	records = append(records, next.sps...)
	records = append(records, next.pps...)
	records = hdrRecords(records, next.mastering, next.light)
	return &api.ParamSets{Codec: api.CodecAVC, Records: records}, nil
}

// hdrSEI keeps the mastering display and content light level messages one SEI
// NAL unit carries, letting a later NAL in the same access unit replace what an
// earlier one said. Last wins rather than first, because that is what a decoder
// does with two of the same message in one access unit, and because an encoder
// that writes one twice means the second.
//
// It is in this file rather than beside the HEVC parser for splitAnnexB's
// reason: the shared pieces of the two parsers live here, and the difference
// between them is one argument.
func hdrSEI(codec api.CodecID, nalu, mastering, light []byte) ([]byte, []byte) {
	nextMastering, nextLight := paramsets.HDRSEIIn(codec, nalu)
	if nextMastering != nil {
		mastering = nextMastering
	}
	if nextLight != nil {
		light = nextLight
	}
	return mastering, light
}

// withdrawnHDR reports whether the HDR records in force stop carrying forward:
// the access unit carried a sequence parameter set that differs from the one in
// force, and next — the epoch it forms — names neither PQ nor HLG
// (paramsets.HDRTransfer, dev-557). An encoder that switches from HDR10 to SDR
// sends a new SPS and no SEI 137 or 144, and the absence is the only sign it
// gives; without this the SDR init would keep the old mdcv and clli beside an
// SDR colr, and a display that honours them tone-maps SDR as HDR10.
//
// It asks only on a changed SPS, so a restated one costs nothing and opens
// nothing, and a withdrawal happens only where a new Configuration was opening
// anyway. A record the same access unit carries is the encoder's word and is
// kept: the caller restores what the unit itself carried.
func withdrawnHDR(sps, inForce [][]byte, next api.ParamSets) bool {
	return len(sps) > 0 && !slices.EqualFunc(sps, inForce, bytes.Equal) && !hdrTransfer(next)
}

// hdrTransfer is paramsets.HDRTransfer, held in a variable so a test can see
// what reaches it: an SPS mp4ff parses there must already be inside this
// package's own bound (dev-652).
var hdrTransfer = paramsets.HDRTransfer

// hdrRecords appends whichever of the two HDR records an epoch has, in the one
// order both parsers use: 137 and then 144, after every parameter set.
func hdrRecords(records [][]byte, mastering, light []byte) [][]byte {
	if mastering != nil {
		records = append(records, mastering)
	}
	if light != nil {
		records = append(records, light)
	}
	return records
}

// boundRecords refuses the first parameter set longer than paramsets.MaxRecord,
// the most an avcC or hvcC can carry, which eRTMP holds a record to as well
// (dev-2677). The NAL bound is a slice's and far above it.
func boundRecords(kinds ...[][]byte) error {
	for _, records := range kinds {
		for _, record := range records {
			if len(record) > paramsets.MaxRecord {
				return fmt.Errorf("es: a parameter set of %d bytes exceeds the %d an avcC or hvcC can carry",
					len(record), paramsets.MaxRecord)
			}
		}
	}
	return nil
}

// cloneRecords copies parameter-set records out of the frame they were split
// from. It runs once per epoch, not once per access unit.
func cloneRecords(records [][]byte) [][]byte {
	out := make([][]byte, len(records))
	for i, record := range records {
		out[i] = bytes.Clone(record)
	}
	return out
}

// splitAnnexB splits a byte-stream-format access unit into its NAL units.
//
// A NAL runs from just after its start code to just before the next one, with one
// trailing zero given back to a four-byte start code — which is the same rule
// ffmpeg's own annex-B-to-length-prefix conversion uses, and matching it is what
// makes the committed golden unit stream a cross-check rather than a coincidence.
// Trailing zero bytes beyond that one stay inside the NAL, because that is where
// the format puts them and a decoder ignores them either way.
func splitAnnexB(payload []byte, maxNALU int) ([][]byte, error) {
	var nalus [][]byte

	start := findStartCode(payload, 0)
	if start < 0 {
		return nil, errors.New("no start code prefix")
	}

	for start < len(payload) {
		// Step over the start code: the zeros, then the one.
		body := start
		for body < len(payload) && payload[body] == 0x00 {
			body++
		}
		if body >= len(payload) || payload[body] != 0x01 {
			break
		}
		body++
		if body >= len(payload) {
			break
		}

		next := findStartCode(payload, body)
		end := len(payload)
		if next >= 0 {
			end = next
		}
		if end-body > maxNALU {
			return nil, fmt.Errorf("a NAL unit of %d bytes exceeds the %d-byte bound", end-body, maxNALU)
		}
		if end > body {
			nalus = append(nalus, payload[body:end])
		}
		if next < 0 {
			break
		}
		start = next
	}
	return nalus, nil
}

// startCodePrefix is the three-byte annex-B start code prefix.
var startCodePrefix = []byte{0x00, 0x00, 0x01}

// findStartCode returns the index of the next start code prefix at or after from,
// or -1. A prefix is 00 00 01, extended backwards over one preceding zero so that
// the four-byte form is reported at its own first byte.
func findStartCode(payload []byte, from int) int {
	i := bytes.Index(payload[from:], startCodePrefix)
	if i < 0 {
		return -1
	}
	i += from
	if i > from && payload[i-1] == 0x00 {
		return i - 1
	}
	return i
}
