package ingest

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// hdrSEI is the HDR half of a video epoch on the two doors whose parameter
// sets arrive out of band: eRTMP and CMAF-Ingest (#381).
//
// On a transport stream an IRAP carries the parameter sets and the
// mastering-display (SEI 137) and content-light-level (SEI 144) messages
// together, and internal/demux/es lifts both into the epoch in one reading.
// These two doors read their parameter sets from a decoder configuration, the
// FLV sequence header's or the CMAF header's, and the SEI is not in it. ffmpeg
// -c copy of an x265 HDR10 stream sends the two messages only inside the
// access units, on every IRAP, and writes no mdcv or clli into its CMAF header
// (measured on 9.0.1). A door that read only the configuration therefore
// minted an epoch with no HDR records. Its init then had no mdcv or clli,
// although the encoder had described both.
//
// So each door keeps what the demuxer keeps: the two records last seen,
// carried forward over access units that restate neither, and appended after
// every parameter set, 137 then 144. That is the order internal/demux/es fixes,
// so an encoder's epoch is the same value whichever door it came in by. The
// records are paramsets.HDRSEIIn's, which is the transport stream path's own
// reader; nothing here is shared with internal/demux (AD-2).
//
// The carry ends where the demuxer's does: on new parameter sets whose SPS
// names neither PQ nor HLG (renew, #557).
type hdrSEI struct{ mastering, light []byte }

// renew drops the records in force when next carries a sequence parameter set
// that differs from inForce's and names neither PQ nor HLG
// (paramsets.HDRTransfer). That is internal/demux/es's rule (withdrawnHDR): an
// encoder that switches from HDR10 to SDR sends a new decoder configuration and
// no SEI 137 or 144, and without this the SDR init would keep the old mdcv and
// clli.
//
// It is called before the access unit that comes with next is observed, so a
// record that unit carries is the encoder's word and joins the new epoch. A
// restated SPS withdraws nothing, and neither does a new HDR one.
func (h *hdrSEI) renew(next, inForce *api.ParamSets) {
	if next == nil || slices.EqualFunc(spsOf(next), spsOf(inForce), bytes.Equal) || paramsets.HDRTransfer(*next) {
		return
	}
	h.mastering, h.light = nil, nil
}

// spsOf is the sequence parameter sets of an epoch, nil for none or for sets
// the splitters refuse.
func spsOf(sets *api.ParamSets) [][]byte {
	if sets == nil {
		return nil
	}
	var sps [][]byte
	switch sets.Codec {
	case api.CodecAVC:
		sps, _, _ = paramsets.SplitAVC(sets.Records)
	case api.CodecHEVC:
		_, sps, _, _ = paramsets.SplitHEVC(sets.Records)
	}
	return sps
}

// observe reads the two messages one access unit's NAL units carry, and
// reports whether either differs from the one in force. The last of each wins
// within the unit, as it does for a decoder and for the demuxer.
func (h *hdrSEI) observe(codec api.CodecID, nalus [][]byte) bool {
	var mastering, light []byte
	for _, nalu := range nalus {
		nextMastering, nextLight := paramsets.HDRSEIIn(codec, nalu)
		if nextMastering != nil {
			mastering = nextMastering
		}
		if nextLight != nil {
			light = nextLight
		}
	}
	changed := false
	if mastering != nil && !bytes.Equal(mastering, h.mastering) {
		h.mastering, changed = mastering, true
	}
	if light != nil && !bytes.Equal(light, h.light) {
		h.light, changed = light, true
	}
	return changed
}

// epoch is sets with the HDR records in force after them, or sets itself when
// none has been seen, so a stream with no HDR SEI keeps exactly the epoch it
// had before this existed.
func (h *hdrSEI) epoch(sets *api.ParamSets) *api.ParamSets {
	if sets == nil || h.mastering == nil && h.light == nil {
		return sets
	}
	records := slices.Clone(sets.Records)
	if h.mastering != nil {
		records = append(records, h.mastering)
	}
	if h.light != nil {
		records = append(records, h.light)
	}
	return &api.ParamSets{Codec: sets.Codec, Records: records}
}

// lengthPrefixedNALs splits a sample into its NAL units, read with the
// four-byte lengths every sample in this pipeline is framed with (an hvcC or
// avcC with lengthSizeMinusOne=3, internal/packager's nalLengthPrefix). A
// length that runs past the sample ends the walk: the sample goes on to the
// packager unchanged, and this reading only looks for SEI in it.
func lengthPrefixedNALs(sample []byte) [][]byte {
	var nalus [][]byte
	for len(sample) >= 4 {
		size := binary.BigEndian.Uint32(sample)
		if uint64(size) > uint64(len(sample)-4) {
			break
		}
		nalus = append(nalus, sample[4:4+size])
		sample = sample[4+size:]
	}
	return nalus
}

// sameParamSets is the epoch comparison, and it is the same one
// internal/demux/es makes: two epochs are the same epoch when their codec
// matches and their records are equal as an *ordered* sequence of byte strings
// (api.ParamSets' own rule), so a header that re-sent the same sets in a
// different order would open a Configuration for nothing.
//
// It is one function for both producer doors rather than one each. A CMAF
// header and an Enhanced RTMP sequence header are the same event — a track
// re-declaring its parameter sets — and the rule that decides whether one of
// them opens a Configuration is ADR-0004's, not the transport's. Two copies of
// it could drift, and a copy that loosened on one door would open an epoch the
// other door would have absorbed.
//
// nil is a track that has no sets yet, so two of them are the same epoch and a
// declared one never matches an undeclared one.
func sameParamSets(a, b *api.ParamSets) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Codec == b.Codec && slices.EqualFunc(a.Records, b.Records, bytes.Equal)
}
