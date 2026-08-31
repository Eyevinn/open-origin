package es

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/fluxpackr/internal/demux/pes"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The HEVC NAL unit types this parser has an opinion about. The type sits in
// the high six bits of the first header byte — HEVC's NAL header is two bytes
// where AVC's is one, but only the type is read here, so one byte is enough to
// classify. Everything else is copied through untouched, for the same reason
// the AVC parser copies SEI and slices through: a parser that dropped what it
// did not recognize would be deciding what a decoder needs.
const (
	// hevcNALIRAPFirst..Last is the IRAP range, BLA_W_LP (16) through
	// RSV_IRAP_VCL23 (23): every picture a decoder can start at, which is what
	// the grid's segment boundary needs (TIME-1). IDR is the middle of the
	// range (19, 20); CRA and BLA open GOPs are random access too, and marking
	// only IDR would refuse a legal open-GOP ladder a boundary it can serve.
	hevcNALIRAPFirst = 16
	hevcNALIRAPLast  = 23

	hevcNALVPS = 32
	hevcNALSPS = 33
	hevcNALPPS = 34
)

// HEVC parses an H.265 elementary stream.
//
// The shape is the AVC parser's — one PES payload is one access unit, annex-B
// split, length-prefixed, parameter sets tracked as an epoch — with one more
// record kind: HEVC has a video parameter set above the sequence one, and an
// hvc1 sample entry carries all three out of band (PKG-1), so a first epoch
// needs VPS, SPS and PPS before it can be announced.
type HEVC struct {
	maxNALU int

	vps, sps, pps [][]byte
	announced     bool
}

// NewHEVC returns an HEVC parser bounded by maxNALU bytes per NAL unit.
func NewHEVC(maxNALU int) *HEVC {
	if maxNALU <= 0 {
		maxNALU = defaultMaxNALU
	}
	return &HEVC{maxNALU: maxNALU}
}

// Parse turns one PES payload into one access unit, exactly as the AVC parser
// does: every NAL the frame carried, in order, each behind a four-byte length
// prefix. VPS, SPS and PPS NALs open the out-of-band hvcC epoch but are omitted
// from the hvc1 sample; all other NALs retain their bitstream order. The returned
// ParamSets is non-nil exactly when the epoch changed, and rides on the appended
// unit (api.MediaUnit's rule).
func (p *HEVC) Parse(frame pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error) {
	if !frame.HasPTS {
		return nil, errors.New("es: an HEVC access unit arrived with no presentation timestamp")
	}

	nalus, err := splitAnnexB(frame.Payload, p.maxNALU)
	if err != nil {
		return nil, fmt.Errorf("es: splitting an HEVC access unit: %w", err)
	}
	if len(nalus) == 0 {
		return nil, nil
	}

	var (
		vps, sps, pps [][]byte
		irap          bool
		payload       []byte
	)
	for _, nalu := range nalus {
		switch naluType := nalu[0] >> 1 & 0x3F; {
		case naluType == hevcNALVPS:
			vps = append(vps, nalu)
			continue
		case naluType == hevcNALSPS:
			sps = append(sps, nalu)
			continue
		case naluType == hevcNALPPS:
			pps = append(pps, nalu)
			continue
		case naluType >= hevcNALIRAPFirst && naluType <= hevcNALIRAPLast:
			irap = true
		}
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
		payload = append(payload, nalu...)
	}

	unit := api.MediaUnit{
		Payload:      payload,
		PTS:          frame.PTS,
		DTS:          frame.DTS,
		RandomAccess: irap,
	}

	sets, err := p.epoch(vps, sps, pps)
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
// The SPS is parsed rather than merely stored, for the AVC epoch's reason: a
// set mp4ff cannot read is a set the packager cannot build an init from, and
// failing here names the bitstream. Unlike the AVC path there is no bounds
// pre-walk in front of the parse — mp4ff's HEVC parameter-set parsers cast
// every count they allocate from down to a byte and bound the reference-picture
// loops explicitly (its own ps_dos regression suite is the evidence), so the
// class of allocation checkSPSBounds exists for has no HEVC sibling to check.
func (p *HEVC) epoch(vps, sps, pps [][]byte) (*api.ParamSets, error) {
	if len(vps) == 0 && len(sps) == 0 && len(pps) == 0 {
		return nil, nil
	}

	// A change to any one set is a change, but a first epoch needs all three:
	// an hvc1 sample entry cannot be written without a VPS, an SPS and a PPS.
	next := struct{ vps, sps, pps [][]byte }{vps: vps, sps: sps, pps: pps}
	if len(next.vps) == 0 {
		next.vps = p.vps
	}
	if len(next.sps) == 0 {
		next.sps = p.sps
	}
	if len(next.pps) == 0 {
		next.pps = p.pps
	}
	if len(next.vps) == 0 || len(next.sps) == 0 || len(next.pps) == 0 {
		return nil, nil
	}
	if p.announced &&
		slices.EqualFunc(next.vps, p.vps, bytes.Equal) &&
		slices.EqualFunc(next.sps, p.sps, bytes.Equal) &&
		slices.EqualFunc(next.pps, p.pps, bytes.Equal) {
		return nil, nil
	}

	for _, record := range next.sps {
		if _, err := hevc.ParseSPSNALUnit(record); err != nil {
			return nil, fmt.Errorf("es: the HEVC sequence parameter set does not parse: %w", err)
		}
	}

	p.vps, p.sps, p.pps, p.announced = next.vps, next.sps, next.pps, true

	records := make([][]byte, 0, len(next.vps)+len(next.sps)+len(next.pps))
	records = append(records, next.vps...)
	records = append(records, next.sps...)
	records = append(records, next.pps...)
	return &api.ParamSets{Codec: api.CodecHEVC, Records: records}, nil
}
