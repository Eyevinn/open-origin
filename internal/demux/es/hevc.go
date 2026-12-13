package es

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/pkg/api"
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

	// hevcNALSEIPrefix is PREFIX_SEI. Only the prefix form is read for the two
	// init-defining payload types avc.go's const block describes, because both
	// the mastering display colour volume and the content light level are
	// prefix SEI messages: a suffix one would be describing a picture the
	// decoder has already produced.
	hevcNALSEIPrefix = 39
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

	vps, sps, pps    [][]byte
	mastering, light []byte
	announced        bool
}

// NewHEVC returns an HEVC parser bounded by maxNALU bytes per NAL unit.
func NewHEVC(maxNALU int) *HEVC {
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
		vps, sps, pps    [][]byte
		mastering, light []byte
		irap             bool
		size             int
	)
	// Sized once, as the AVC path does, rather than grown NAL by NAL. It is an
	// upper bound: the parameter sets are counted and then left out.
	for _, nalu := range nalus {
		size += lengthPrefix + len(nalu)
	}
	payload := make([]byte, 0, size)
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
		case naluType == hevcNALSEIPrefix:
			// No continue, unlike the three above: a copy of two payload types
			// goes into the epoch and the NAL unit still travels in the sample.
			mastering, light = hdrSEI(api.CodecHEVC, nalu, mastering, light)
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

	sets, err := p.epoch(vps, sps, pps, mastering, light)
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
// failing here names the bitstream.
//
// Unlike the AVC path there is no bounds pre-walk in front of the parse, and the
// reason is narrower than this comment used to claim. It is not that mp4ff's HEVC
// parameter-set parsers are careful as a family: at the v0.55.0 floor
// hevc.ParseVPSNALUnit allocated one HrdParameters per vps_num_hrd_parameters
// straight off the bitstream, which is 30 GiB from a 33-byte VPS, and v0.56.0 is
// what bounded it. The claim that holds is about the one parser this file calls:
// hevc.ParseSPSNALUnit narrows every count it allocates from to a byte or uint8
// — NumShortTermRefPicSets, NumLongTermRefPics, NumNegativePics,
// NumPositivePics — so no allocation it reaches can exceed 255 entries however
// the bitstream lies. A VPS and a PPS cross this package unparsed, so the parser
// that was unbounded was never on this path.
func (p *HEVC) epoch(vps, sps, pps [][]byte, mastering, light []byte) (*api.ParamSets, error) {
	if len(vps) == 0 && len(sps) == 0 && len(pps) == 0 && mastering == nil && light == nil {
		return nil, nil
	}
	// The AVC epoch's bound, on the access unit's own sets.
	if err := boundRecords(vps, sps, pps); err != nil {
		return nil, err
	}

	// A change to any one set is a change, but a first epoch needs all three:
	// an hvc1 sample entry cannot be written without a VPS, an SPS and a PPS.
	// The two HDR records are held to the same rule the AVC epoch states, and
	// with the same AD-5 consequence: a mastering display that changes
	// mid-stream is a new Configuration.
	next := struct {
		vps, sps, pps    [][]byte
		mastering, light []byte
	}{vps: vps, sps: sps, pps: pps, mastering: mastering, light: light}
	if len(next.vps) == 0 {
		next.vps = p.vps
	}
	if len(next.sps) == 0 {
		next.sps = p.sps
	}
	if len(next.pps) == 0 {
		next.pps = p.pps
	}
	if next.mastering == nil {
		next.mastering = p.mastering
	}
	if next.light == nil {
		next.light = p.light
	}
	if len(next.vps) == 0 || len(next.sps) == 0 || len(next.pps) == 0 {
		return nil, nil
	}
	if withdrawnHDR(sps, p.sps, api.ParamSets{Codec: api.CodecHEVC, Records: slices.Concat(next.vps, next.sps, next.pps)}) {
		next.mastering, next.light = mastering, light
	}
	if p.announced &&
		slices.EqualFunc(next.vps, p.vps, bytes.Equal) &&
		slices.EqualFunc(next.sps, p.sps, bytes.Equal) &&
		slices.EqualFunc(next.pps, p.pps, bytes.Equal) &&
		bytes.Equal(next.mastering, p.mastering) &&
		bytes.Equal(next.light, p.light) {
		return nil, nil
	}

	for _, record := range next.sps {
		if _, err := hevc.ParseSPSNALUnit(record); err != nil {
			return nil, fmt.Errorf("es: the HEVC sequence parameter set does not parse: %w", err)
		}
	}

	// Copied for the AVC epoch's reason: the sets are views into the frame.
	next.vps, next.sps, next.pps = cloneRecords(next.vps), cloneRecords(next.sps), cloneRecords(next.pps)
	p.vps, p.sps, p.pps, p.announced = next.vps, next.sps, next.pps, true
	p.mastering, p.light = next.mastering, next.light

	// 137 then 144, after every parameter set: the order the AVC epoch fixes
	// and for its reason — two epochs are compared as ordered raw records.
	records := make([][]byte, 0, len(next.vps)+len(next.sps)+len(next.pps)+2)
	records = append(records, next.vps...)
	records = append(records, next.sps...)
	records = append(records, next.pps...)
	records = hdrRecords(records, next.mastering, next.light)
	return &api.ParamSets{Codec: api.CodecHEVC, Records: records}, nil
}
