package es

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/fluxpackr/internal/demux/pes"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// defaultMaxNALU mirrors internal/demux's MaxNALU default, restated because
// internal/demux imports this package.
const defaultMaxNALU = 8 << 20

// The NAL unit types this parser has an opinion about. Everything else is copied
// through untouched: an access unit delimiter, an SEI message and a slice all
// belong in the mdat, and a parser that dropped what it did not recognize would
// be deciding what a decoder needs.
const (
	nalSliceIDR = 5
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

	sps, pps  [][]byte
	announced bool
}

// NewAVC returns an AVC parser bounded by maxNALU bytes per NAL unit.
func NewAVC(maxNALU int) *AVC {
	if maxNALU <= 0 {
		maxNALU = defaultMaxNALU
	}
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
		sps, pps [][]byte
		idr      bool
		size     int
	)
	for _, nalu := range nalus {
		switch nalu[0] & 0x1F {
		case nalSPS:
			sps = append(sps, nalu)
		case nalPPS:
			pps = append(pps, nalu)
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

	sets, err := p.epoch(sps, pps)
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
func (p *AVC) epoch(sps, pps [][]byte) (*api.ParamSets, error) {
	if len(sps) == 0 && len(pps) == 0 {
		return nil, nil
	}

	// A change to one half is still a change, but a first epoch needs both: an
	// init segment cannot be written from an SPS with no PPS.
	next := struct{ sps, pps [][]byte }{sps: sps, pps: pps}
	if len(next.sps) == 0 {
		next.sps = p.sps
	}
	if len(next.pps) == 0 {
		next.pps = p.pps
	}
	if len(next.sps) == 0 || len(next.pps) == 0 {
		return nil, nil
	}

	// Compared after the carry-forward, not before: an access unit repeating one
	// unchanged half is the epoch in force restated, not a change. The HEVC path
	// orders it the same way.
	if p.announced &&
		slices.EqualFunc(next.sps, p.sps, bytes.Equal) &&
		slices.EqualFunc(next.pps, p.pps, bytes.Equal) {
		return nil, nil
	}

	for _, record := range next.sps {
		// The bound comes first, and it is not a redundant check: mp4ff's parser
		// allocates from a length field in the set without bounding it, so a
		// crafted 30-byte set is an out-of-memory kill. See sps.go.
		if err := checkSPSBounds(record); err != nil {
			return nil, err
		}
		if _, err := avc.ParseSPSNALUnit(record, false); err != nil {
			return nil, fmt.Errorf("es: the AVC sequence parameter set does not parse: %w", err)
		}
	}

	p.sps, p.pps, p.announced = next.sps, next.pps, true

	records := make([][]byte, 0, len(next.sps)+len(next.pps))
	records = append(records, next.sps...)
	records = append(records, next.pps...)
	return &api.ParamSets{Codec: api.CodecAVC, Records: records}, nil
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
