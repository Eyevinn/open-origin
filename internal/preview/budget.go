package preview

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Reason is a failed decode's cause, and the only label any preview metric
// carries (MON-12).
//
// It is a closed set of four constants rather than an error string because a
// counter's label space has to be bounded by construction: the inputs here are
// attacker-controlled bitstreams, so a label taken from an error message is a
// label an attacker writes, and one crafted stream per request is an unbounded
// series in a scrape nobody can query afterwards. The sentence an operator needs
// still exists — it goes in the HTTP body, and for a panic in the caller's log
// line too, where cardinality costs nothing.
type Reason string

// The four causes MON-4 names, and nothing else may be one.
const (
	// ReasonBudget is a decode refused before it began, or abandoned when the
	// deadline expired.
	ReasonBudget Reason = "budget"

	// ReasonPanic is a panic recovered at the decoding goroutine's boundary.
	ReasonPanic Reason = "panic"

	// ReasonDecode is the decoder returning an error over bytes it accepted.
	ReasonDecode Reason = "decode"

	// ReasonUnsupported is a picture no decoder on this node can reconstruct,
	// and the one refusal that a retry, a restart or a fresher access unit
	// cannot change. Two different things reach it. AV1 has no in-process
	// decoder and never will: hiav1 is generator-only, so ADR-0014's answer is
	// the external avcodec subprocess. AVC and HEVC have one each, and hi264
	// and hi265 reconstruct 8-bit 4:2:0 and nothing else, so a channel at ten
	// bits or at 4:2:2, or an AVC channel coded MBAFF, is refused under this
	// reason too — with a detail that names the depth, the chroma format or
	// MBAFF, because the codec is not what is wrong with it.
	ReasonUnsupported Reason = "unsupported"
)

// ErrNoIDR is a channel that has not produced a random-access video unit yet. It
// is not a failure and increments no failure counter: nothing was decoded, and a
// channel that started four seconds ago is behaving correctly.
var ErrNoIDR = errors.New("preview: the channel has produced no IDR yet")

// Failure is a decode that was refused or that did not finish. The Reason is what
// the metric carries; the Detail is what a person reads.
type Failure struct {
	Reason Reason
	Detail string

	// Codec is the codec of the access unit a recovered panic was decoding, for
	// the caller's log line (dev-1139); it is empty under every other reason.
	Codec api.CodecID
}

func (f *Failure) Error() string { return "preview: " + f.Detail }

func failed(reason Reason, format string, args ...any) *Failure {
	return &Failure{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// supported is the codec gate, checked twice on purpose. The decoder checks it
// before it takes the channel's decode permit, so an AV1 channel scraped every
// ten seconds costs nothing and blocks nobody; admit checks it again because admit
// is the fuzz target's entry point and a hardening claim that depends on a caller
// having checked first is not a hardening claim.
//
// It asks decoderFor rather than keeping a list of its own, so that the gate and
// the work cannot drift apart: a codec is supported here exactly when there is a
// function over there to decode it, and adding a third decoder is one edit.
//
// AVC and HEVC decode in process, through hi264 and hi265. AV1 is what this gate
// is now for, and it is a "never" rather than a "not yet": hiav1 is
// generator-only by design, so ADR-0014's answer for AV1 previews is the
// external avcodec subprocess, and until that exists the preview degrades while
// the channel does not (OPS-2).
//
// A supported codec is not the same claim as a decodable picture, and the gap is
// deliberate rather than an oversight. This gate sees only the codec identity,
// because it runs before the permit and must not parse anything; hi265 decodes
// 8-bit 4:2:0 alone, so a 10-bit HEVC channel passes here and is refused by
// admitHEVCSPS under the same reason once its sequence parameter set has been
// read.
func supported(codec api.CodecID) error {
	if decoderFor(codec) != nil {
		return nil
	}
	return noDecoderFor(codec)
}

// noDecoderFor is the refusal both the gate and the work seam return, written
// once so the two cannot phrase the same fact differently.
func noDecoderFor(codec api.CodecID) *Failure {
	return failed(ReasonUnsupported, "%s has no in-process decoder on this node", codec)
}

// Budget is MON-4's hard limit on one decode: how long it may run and how large a
// picture it may be asked to reconstruct.
//
// Both are checked structurally rather than trusted to a caller. The deadline
// lives on the decoding goroutine's own boundary (see decoder.go), and the pixel
// budget is read off the sequence parameter set *before* any slice is decoded, so
// an oversized bitstream is refused rather than half-reconstructed and then
// noticed.
type Budget struct {
	// Deadline bounds one decode end to end — parse, reconstruct, and JPEG
	// encode — on the decoder's clock, the real one on the node.
	Deadline time.Duration

	// MaxPixels bounds the coded picture the SPS may ask for, in luma samples.
	MaxPixels int
}

// The defaults, and why they are these numbers. defaults.cue's preview block
// holds them; the decoder refuses a zero rather than fill one in.
//
// Reference machine: Apple M3 Pro, Go 1.26, hi264 v0.10.0, measured by
// BenchmarkDecode1080p and BenchmarkJPEG1080p in this package. A 1920x1088
// intra frame — 8160 macroblocks, the coded size of a 1080p channel — costs
//
//	25 ms to decode  +  46 ms to JPEG-encode  =  71 ms end to end
//
// The JPEG half being the larger one is not a typo and is worth knowing before
// anybody tunes this: the decode is hi264's, the encode is image/jpeg over a full
// YUV-to-RGB conversion of the same frame, and it dominates from 720p upward.
//
//   - The deadline is 2 s: twenty-eight times that measured 71 ms, and about
//     seven times what a picture at the pixel ceiling below costs. The multiple is
//     deliberately generous because the deadline exists to stop an *unbounded*
//     decode, not to police a slow one — an operator's node is a contended
//     container on hardware that is not this laptop, and a budget that fires on a
//     busy box turns a working preview into a metric that alarms. It is also well
//     inside the 10 s cadence, so a decode that overruns cannot still be running
//     when the next tick would start another.
//
//   - The pixel ceiling is 4096x2176 = 8,912,896 luma samples: DCI 4K rounded up to
//     whole macroblocks, which covers every channel open-origin packages today with
//     room above UHD and refuses everything past it. The number that matters is
//     what it costs to hold: a frame is 1.5 bytes per luma sample across the three
//     planes, so the ceiling is a 12.75 MiB allocation, and the SPS field it
//     bounds is a variable-length integer that can otherwise ask for a picture
//     larger than addressable memory.

// maxAccessUnitNALUs bounds the walk below: the slices a legal picture of the
// codec may carry at this budget, plus room for one of each parameter set it
// may name (dev-2677). A real access unit carries a handful; a crafted one can
// carry a million four-byte ones, and while each is cheap the walk over them is
// not free and neither is the slice that holds them. It is a bound on this
// package's own work before a decoder sees anything, so it is read before any
// parameter set is.
//
// HEVC: 600 slice segments, MaxSliceSegmentsPerPicture at levels 6 to 6.2 (ISO
// 23008-2 Annex A's general level limits), and 99 of non-VCL room: 16 VPS, 16
// SPS and 64 PPS (the id ranges of 7.4.3.1-7.4.3.3), an access unit delimiter,
// an end of sequence and an end of bitstream. 699.
//
// AVC caps slices only through the level's slice rate (ISO 14496-10 A.3.3),
// thousands at level 6.2, so its ceiling is one slice per 16x16 macroblock of a
// picture of MaxPixels, MaxPixels/256, and 291 of non-VCL room: 32 SPS and 256
// PPS (7.4.2.1.1, 7.4.2.2) and the same three. 35107 at the default 4096x2176.
//
// It is not the most NAL units a legal access unit can carry. The room holds no
// SEI or filler data, and no parameter set twice (framedSample prepends the
// epoch's sets whether or not the access unit repeats them); and fits measures
// the cropped picture, so an AVC picture admitted at MaxPixels can be coded
// over more macroblocks than MaxPixels/256. None of these comes near the bound
// from an encoder, whose access units carry a few slices.
func (b Budget) maxAccessUnitNALUs(codec api.CodecID) int {
	if codec == api.CodecHEVC {
		return 600 + 16 + 16 + 64 + 3
	}
	return b.MaxPixels/256 + 32 + 256 + 3
}

// admit is the whole of "check the budget before the slice decode begins".
//
// It returns the exact bytes the decoder will be handed, having already parsed
// every sequence parameter set inside them and measured the picture each one asks
// for. That identity is the point: measuring the cell's parameter sets and then
// decoding a payload that carries its own, larger SPS would be a budget on bytes
// nobody decodes. Both decoders use the last parameter set they parse before the
// slice, so every SPS in this buffer is one that could decide the allocation, and
// every one of them is checked.
//
// The two returns are the same bytes seen the two ways the two libraries want
// them, and neither is a copy of the other's content: hi264 reads the
// length-prefixed buffer whole, hi265 reads a list of NAL units. Handing each of
// them something derived separately is precisely how a budget stops being a
// budget, so the split happens once, here, in front of both.
//
// A sample with no SPS at all is refused rather than decoded, which is the strong
// form of the rule: the pixel budget is not merely applied when it can be, it is
// required. There is no path here on which a picture is reconstructed without its
// size having been read and admitted first.
func (b Budget) admit(idr *IDR) (sample []byte, nalus [][]byte, err error) {
	if err := supported(idr.Codec); err != nil {
		return nil, nil, err
	}

	sample = framedSample(idr.Records, idr.Payload)
	nalus, err = splitNALUs(sample, b.maxAccessUnitNALUs(idr.Codec))
	if err != nil {
		return nil, nil, failed(ReasonDecode, "%s", err)
	}

	switch idr.Codec {
	case api.CodecAVC:
		err = b.admitAVC(nalus)
	case api.CodecHEVC:
		err = b.admitHEVC(nalus)
	default:
		// A codec with a decoder in decoderFor and no arm here would be a
		// picture reconstructed without its size having been read, which is the
		// one thing this function exists to make impossible. Refusing is the
		// only safe reading of a gate and a measurement that disagree.
		err = failed(ReasonDecode, "%s has a decoder on this node and no pixel budget", idr.Codec)
	}
	if err != nil {
		return nil, nil, err
	}
	return sample, nalus, nil
}

// admitAVC measures every sequence parameter set in an AVC access unit and
// requires the unit to carry one of each thing the decode needs.
func (b Budget) admitAVC(nalus [][]byte) error {
	sets, slices := 0, 0
	for _, nalu := range nalus {
		switch avc.GetNaluType(nalu[0]) {
		case avc.NALU_SPS:
			if err := b.admitAVCSPS(nalu); err != nil {
				return err
			}
			sets++
		case avc.NALU_IDR:
			slices++
		}
	}
	switch {
	case sets == 0:
		return failed(ReasonDecode,
			"the access unit carries no sequence parameter set, so the picture it asks for cannot be measured")
	case slices == 0:
		return failed(ReasonDecode, "the access unit carries no IDR slice")
	}
	return nil
}

// admitHEVC is the same rule over an HEVC access unit, plus the bound hi265's
// entry point does not give this package for free.
//
// hi264 has DecodeAVC, which returns at the first IDR; hi265 has only
// DecodeNALUs, which decodes every picture in the list and appends a frame for
// each. A crafted access unit carrying a thousand pictures would therefore
// allocate a thousand frames inside a budget that measured one — the pixel budget
// bounds a picture, and nothing in hi265 bounds the count. So the count is bound
// here instead: a preview is one picture, and an access unit that declares more
// than one is refused rather than decoded down to its first.
//
// The picture count is the number of slice segments carrying
// first_slice_segment_in_pic_flag, which is what hi265 closes a picture on. It is
// the top bit of the byte after the two-byte NAL unit header, and reading it needs
// no bit reader and no emulation-prevention walk: a prevention byte follows two
// zero bytes, and this one is the first payload byte there can be. A tiled or
// multi-slice picture is several segments and one flag, which is why the flag is
// counted rather than the segments.
//
// It is counted over every segment type hi265 decodes and not only the
// random-access ones, which is the difference between a bound and the appearance
// of one: a trailing picture allocates a frame exactly as an IRAP does, so an
// access unit of one IDR and a thousand trailing segments would be a thousand
// frames past a bound that only looked at the IDR. Whether there is an IRAP to
// decode at all is the separate question below.
//
// The picture parameter sets are measured here too, against the sequence
// parameter sets this same walk has already parsed — which is why the map is
// built rather than each set measured and dropped. hevc.ParsePPSNALUnit needs an
// SPS map to parse a PPS at all, and admitHEVCPPS is where the tile-grid bound
// lives (dev-112).
//
// The map is filled as the walk reaches each set rather than in a pass of its
// own, so a picture parameter set is measured against exactly the sequence
// parameter sets hi265 will have seen when it reaches the same NAL unit:
// DecodeNALUs parses the list in order and fills its own map as it goes, so a PPS
// ahead of its SPS is an error there and a refusal here, and neither one
// allocates.
func (b Budget) admitHEVC(nalus [][]byte) error {
	sets, irap, pictures := 0, 0, 0
	spsMap := map[uint32]*hevc.SPS{}
	for _, nalu := range nalus {
		if len(nalu) < 3 {
			// Two bytes of NAL unit header and nothing to dispatch on. hi265
			// skips anything shorter than its header, and a header with no
			// payload carries no parameter set and no slice.
			continue
		}
		kind := hevc.GetNaluType(nalu[0])
		switch kind {
		case hevc.NALU_SPS:
			sps, err := b.admitHEVCSPS(nalu)
			if err != nil {
				return err
			}
			spsMap[uint32(sps.SpsID)] = sps
			sets++
		case hevc.NALU_PPS:
			if err := admitHEVCPPS(nalu, spsMap); err != nil {
				return err
			}
		case hevc.NALU_IDR_W_RADL, hevc.NALU_IDR_N_LP, hevc.NALU_CRA:
			irap++
		}
		if decodedSegment(kind) && nalu[2]&0x80 != 0 {
			pictures++
		}
	}
	switch {
	case sets == 0:
		return failed(ReasonDecode,
			"the access unit carries no sequence parameter set, so the picture it asks for cannot be measured")
	case irap == 0:
		return failed(ReasonDecode, "the access unit carries no IRAP slice segment")
	case pictures > 1:
		return failed(ReasonBudget,
			"the access unit declares %d pictures; a preview decodes one, and hi265 decodes every picture "+
				"in the list it is given", pictures)
	}
	return nil
}

// decodedSegment reports whether hi265 turns a NAL unit of this type into a
// picture. It is the switch in hi265's DecodeNALUs, written out here rather than
// asked of it, because what the count above bounds is that library's allocations
// and a list that quietly fell behind it would bound nothing.
func decodedSegment(kind hevc.NaluType) bool {
	switch kind {
	case hevc.NALU_IDR_W_RADL, hevc.NALU_IDR_N_LP, hevc.NALU_CRA,
		hevc.NALU_TRAIL_R, hevc.NALU_TRAIL_N:
		return true
	default:
		return false
	}
}

// admitHEVCSPS measures the picture one HEVC sequence parameter set declares, and
// refuses the two properties of it hi265 cannot reconstruct.
//
// There is no pre-parse walk in front of mp4ff here, and the AVC side's boundSPS
// is why that is worth stating rather than leaving to be noticed. That walk exists
// because avc.ParseSPSNALUnit read an unbounded exponential-Golomb count and
// allocated a slice of it before anything could refuse the value. mp4ff v0.56.0's
// HEVC parser has no field of that shape: every count it allocates from is either
// narrowed to a byte on the way in (num_short_term_ref_pic_sets,
// num_long_term_ref_pics, cpb_cnt_minus1), bounded explicitly against a constant
// (num_negative_pics and num_positive_pics, hevc/sps.go:869-870 at v0.61.0), or read three
// bits wide (sps_max_sub_layers_minus1) — and the palette-predictor loops in the
// screen-content extension append one element per read and stop on the reader's
// own error, so they are bounded by the length of the NAL unit. All of that was
// read at the v0.56.0 floor and re-read at v0.59.0 and v0.61.0; a bump is checked
// the same way.
//
// The parse is also where the coding tree block is bounded. hi265 bounds neither
// field CtbLog2SizeY is made of, and walks a prediction unit as large as the
// block, so a set declaring 2^40 pins a core and one declaring 2^64 divides by
// zero (dev-1226). mp4ff v0.61.0 refuses a CtbLog2SizeY outside Annex A's 4 to 6,
// and a picture that is not a multiple of the minimum coding block, before
// returning the set.
//
// The two numbers below are pic_width_in_luma_samples and
// pic_height_in_luma_samples rather than SPS.ImageSize, which is the conformance
// window applied. That is not a rounding difference and it is the whole
// correctness of the budget: hi265 allocates its frame from the coded size
// (pkg/decoder/picture.go:75, frame.NewFrame of exactly these two fields) and
// crops on the way out, so a set declaring a huge coded picture and a crop down to
// a thumbnail would pass a budget read off the cropped size and then allocate the
// coded one. It is also why internal/paramsets.VideoDimensions is not called here:
// that function answers the manifest's question — what size is this picture — and
// this one answers the allocator's.
//
// A frame here costs more per sample than an AVC one, which is worth knowing
// before anybody reasons about MaxPixels from the AVC numbers: hi265's frame
// carries a per-sample LumaDecoded flag beside the three planes, so it is 2.5
// bytes per luma sample against hi264's 1.5, and the cropped copy is taken while
// the coded one is still live.
func (b Budget) admitHEVCSPS(nalu []byte) (*hevc.SPS, error) {
	sps, err := hevc.ParseSPSNALUnit(nalu)
	if err != nil {
		return nil, failed(ReasonDecode, "parsing the sequence parameter set: %s", err)
	}

	// Named refusals, not decode errors, and the distinction is what an operator
	// acts on: hi265 reconstructs 8-bit 4:2:0 alone (pkg/decoder/decoder.go's
	// checkSupported), so these are permanent facts about the channel rather than
	// a bad access unit, and no cadence tick will change either of them. hi265
	// refuses them itself as well; the refusal is taken here so it carries the
	// reason that makes /preview.jpg answer 422 and the operator page say why.
	if depth := 8 + int(sps.BitDepthLumaMinus8); depth != 8 {
		return nil, failed(ReasonUnsupported,
			"the sequence parameter set declares %d-bit luma; this node's HEVC decoder reconstructs 8-bit only",
			depth)
	}
	if depth := 8 + int(sps.BitDepthChromaMinus8); depth != 8 {
		return nil, failed(ReasonUnsupported,
			"the sequence parameter set declares %d-bit chroma; this node's HEVC decoder reconstructs 8-bit only",
			depth)
	}
	if sps.ChromaFormatIDC != 1 {
		return nil, failed(ReasonUnsupported,
			"the sequence parameter set declares chroma_format_idc %d; this node's HEVC decoder reconstructs 4:2:0 only",
			sps.ChromaFormatIDC)
	}

	width, height := uint64(sps.PicWidthInLumaSamples), uint64(sps.PicHeightInLumaSamples)
	switch {
	case width == 0 || height == 0:
		return nil, failed(ReasonDecode, "the sequence parameter set declares a %dx%d picture", width, height)
	}
	if err := b.fits(width, height); err != nil {
		return nil, err
	}
	return sps, nil
}

// admitHEVCPPS bounds the tile grid one HEVC picture parameter set declares.
//
// It is the bound mp4ff's own parse does not need and hi265's decode does.
// hevc.ParsePPSNALUnit reads num_tile_columns_minus1 and num_tile_rows_minus1 as
// unbounded exponential-Golomb values but allocates from neither: the explicit
// column and row lists are appended one element per read and stop on the reader's
// own error, so they are bounded by the length of the NAL unit (hevc/pps.go:225-238).
// hi265 is where the count becomes memory — tiles.FromPPS turns
// NumTileColumnsMinus1+1 into UniformSizes' make([]int, n)
// (internal/tiles/tiles.go:90-91) before tiles.New has a chance to reject the
// geometry — so a thirteen-byte set naming 2^30 columns is an 8 GB allocation
// reached from /preview.jpg. The pixel budget cannot see it, because it is read
// off the SPS and this count is in the PPS; the recover cannot save a process
// from an allocation that *succeeds*; and the deadline cannot either, because a
// large allocation is fast (dev-112).
//
// The value is read through mp4ff rather than by a bit walk of this package's
// own, which is the one place this differs from boundSPS beside it. boundSPS has
// to run in *front* of mp4ff because mp4ff's AVC parser allocated before anything
// could refuse the value; nothing in the HEVC PPS parse allocates, so the parser
// can be allowed to establish the value and the refusal taken on what it returns.
// That costs the spsMap this function takes — ParsePPSNALUnit cannot parse a PPS
// without the sequence parameter set it references — and buys a maintained parser
// instead of a second hand-rolled bit reader.
//
// A parse failure is refused rather than ignored, and it refuses nothing hi265
// would have decoded: hi265 calls this same function on this same NAL unit
// (pkg/decoder/decoder.go:95) and returns its error, so a PPS that does not parse
// here does not decode there either. "The SPS it names is not in the map" is one
// of those failures, which is what makes the ordering above matter.
func admitHEVCPPS(nalu []byte, spsMap map[uint32]*hevc.SPS) error {
	pps, err := hevc.ParsePPSNALUnit(nalu, spsMap)
	if err != nil {
		return failed(ReasonDecode, "parsing the picture parameter set: %s", err)
	}

	// Compared against the minus1 fields rather than the counts they encode,
	// because the counts are what an attacker writes: mp4ff's exponential-Golomb
	// reader can return the largest uint there is, and a `+ 1` taken before the
	// comparison would wrap it to zero and pass.
	if pps.NumTileColumnsMinus1 > maxTileColumns-1 {
		return failed(ReasonBudget,
			"the picture parameter set declares num_tile_columns_minus1 = %d; no HEVC level permits "+
				"more than %d tile columns", pps.NumTileColumnsMinus1, maxTileColumns)
	}
	if pps.NumTileRowsMinus1 > maxTileRows-1 {
		return failed(ReasonBudget,
			"the picture parameter set declares num_tile_rows_minus1 = %d; no HEVC level permits "+
				"more than %d tile rows", pps.NumTileRowsMinus1, maxTileRows)
	}
	return nil
}

// The tile-grid ceiling, and why it is these two numbers.
//
// ISO/IEC 23008-2 Annex A Table A.8 gives MaxTileCols and MaxTileRows per level,
// and both rise monotonically to their maximum at levels 6, 6.1 and 6.2: twenty
// columns and twenty-two rows. A conforming bitstream at any level declares no
// more, so refusing above this refuses nothing legal — and unlike the per-level
// figure, or the picture-size bound of 23008-2 7.4.3.3, it needs neither the
// level nor the picture's dimensions in coding tree blocks to apply. What it
// bounds is hi265's allocation, which is a slice per column and a slice per row
// regardless of whether the geometry that follows makes sense.
//
// Twenty columns of int is a hundred and sixty bytes. The bound is not a budget
// with room in it; it is the legal ceiling, and everything past it is malformed.
const (
	maxTileColumns = 20
	maxTileRows    = 22
)

// admitAVCSPS bounds one sequence parameter set and measures the picture it
// declares.
func (b Budget) admitAVCSPS(nalu []byte) error {
	if err := boundSPS(nalu); err != nil {
		return failed(ReasonBudget, "%s", err)
	}
	// Safe only because boundSPS ran: see its comment.
	sps, err := avc.ParseSPSNALUnit(nalu, false)
	if err != nil {
		return failed(ReasonDecode, "parsing the sequence parameter set: %s", err)
	}

	// Named refusals, for the reason admitHEVCSPS gives: hi264 reconstructs
	// 8-bit 4:2:0 alone, and on real x264 IDRs High 10 panics, 4:2:2 and MBAFF
	// fail (dev-1157). Interlace is refused only as MBAFF: a progressive picture
	// that clears frame_mbs_only_flag without MBAFF (x264 --fake-interlaced)
	// decodes, and refusing it would cost a working channel its pictures.
	if depth := 8 + int(sps.BitDepthLumaMinus8); depth != 8 {
		return failed(ReasonUnsupported,
			"the sequence parameter set declares %d-bit luma; this node's AVC decoder reconstructs 8-bit only",
			depth)
	}
	if depth := 8 + int(sps.BitDepthChromaMinus8); depth != 8 {
		return failed(ReasonUnsupported,
			"the sequence parameter set declares %d-bit chroma; this node's AVC decoder reconstructs 8-bit only",
			depth)
	}
	if sps.ChromaFormatIDC != 1 {
		return failed(ReasonUnsupported,
			"the sequence parameter set declares chroma_format_idc %d; this node's AVC decoder reconstructs 4:2:0 only",
			sps.ChromaFormatIDC)
	}
	if !sps.FrameMbsOnlyFlag && sps.MbAdaptiveFrameFieldFlag {
		return failed(ReasonUnsupported,
			"the sequence parameter set declares MBAFF interlaced coding; this node's AVC decoder does not reconstruct it")
	}

	// These two numbers and not a size of this package's own choosing: hi264
	// builds its macroblock grid and its frame from exactly avc.SPS.Width and
	// avc.SPS.Height, so a budget computed any other way would be a budget on a
	// picture nobody allocates.
	//
	// The arithmetic is unsigned and the dimensions are bounded one at a time
	// before they are multiplied, because both fields are attacker-reachable in
	// two directions at once. picWidthInMbs is an unbounded exponential-Golomb
	// value that mp4ff multiplies by sixteen, and the frame-cropping offsets are
	// then *subtracted* from the result on a uint — so a crop larger than the
	// picture underflows to something near 2^64, and a product taken before the
	// bound would wrap back into a number that passes.
	//
	// internal/paramsets now bounds the same underflow for the two manifest
	// writers and for internal/slate (dev-48), and this stays a separate check
	// rather than a call into it, for two reasons. It is a budget and not a
	// sanity bound: the ceiling is a per-node configuration value, and each of
	// the three outcomes below carries a different MON-12 label — a degenerate
	// picture is a decode failure, an oversized one is a budget refusal —
	// where the manifest side wants one plain refusal naming the codec. And the
	// ceilings honestly differ: this one is a per-node decode budget, small
	// enough to be exceeded by a picture the manifest writers would render
	// happily. What this package does duplicate deliberately is boundSPS
	// below, and that is unchanged — it has to run in front of mp4ff's
	// allocator, not in front of an int conversion, so it could not move even
	// if it wanted to.
	width, height := uint64(sps.Width), uint64(sps.Height)
	switch {
	case width == 0 || height == 0:
		return failed(ReasonDecode, "the sequence parameter set declares a %dx%d picture", width, height)
	}
	return b.fits(width, height)
}

// fits is the budget's refusal of a width x height picture, or nil: a side past
// maxCodedDimension, or a product past MaxPixels. Both admit arms and Admits ask
// it, so the thumbnail stage refuses a tile track by the very bound each of its
// decodes would meet.
func (b Budget) fits(width, height uint64) error {
	switch {
	case width > maxCodedDimension || height > maxCodedDimension:
		return failed(ReasonBudget,
			"the sequence parameter set declares a %dx%d picture, a side past %d, the side of the largest "+
				"budget preview.maxPixels admits", width, height, maxCodedDimension)
	case width*height > uint64(b.MaxPixels):
		return failed(ReasonBudget,
			"the sequence parameter set asks for a %d-sample picture, past this node's %d-sample budget",
			width*height, b.MaxPixels)
	}
	return nil
}

// Admits is the refusal, or nil, of a width x height picture under the budget
// this decoder holds now. The thumbnail stage asks it once per Configuration: a
// tile track every decode would refuse opens no image track, rather than a sheet
// of blank tiles sized by the parameter set alone, up to 32,768 a side (dev-1158).
// A budget SetLimits raises later reaches that stage at its next Configuration.
func (d *Decoder) Admits(width, height int) error {
	return d.limits.Load().budget.fits(uint64(width), uint64(height))
}

// maxCodedDimension bounds one side of the picture before the two are multiplied.
// It is the side of the schema's ceiling on preview.maxPixels, 16384 squared
// (internal/config/schema/preview.cue), so the product of two admitted sides is
// at most 2^28 and cannot wrap. It is not a level bound: at level 6.2 a side
// reaches 16880 samples in AVC (whole macroblocks, ISO 14496-10 A.3.1) and 16888
// in HEVC (ISO 23008-2 A.4.1).
const maxCodedDimension = 16384

// framedSample frames the epoch's parameter sets the way a sample carries them
// and puts the access unit behind them.
//
// The sets are prepended even though a TS-ingested access unit normally repeats
// them inline, because an `avc1` or `hvc1` stream carries them out of band and
// would otherwise reach the decoder with nothing to decode against. It is also
// what gives hi265 the VPS, SPS and PPS its DecodeNALUs requires in the list, so
// nothing in the cell has to be written differently for HEVC. A duplicate is
// harmless — both decoders key their parameter-set maps by id and the second
// parse replaces the first with the same value.
func framedSample(records [][]byte, payload []byte) []byte {
	size := len(payload)
	for _, record := range records {
		size += 4 + len(record)
	}

	out := make([]byte, 0, size)
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(record)))
		out = append(out, record...)
	}
	return append(out, payload...)
}

// splitNALUs walks four-byte-length-prefixed NAL units, which is how
// internal/demux frames an access unit, how hi264 reads one, and — once the walk
// has been done — the list hi265 is handed. The framing is the same for both
// codecs; only the header inside each unit differs, which is the admit arms'
// business rather than this walk's.
//
// It is this package's own walk rather than a library's because the budget has to
// be applied to the same bytes the decoder will read, and hi264's extractor is
// unexported. Empty NAL units are dropped rather than refused: a zero-length one
// carries no header to dispatch on, and both decoders skip it too.
func splitNALUs(sample []byte, bound int) ([][]byte, error) {
	var nalus [][]byte
	for offset := 0; offset < len(sample); {
		if offset+4 > len(sample) {
			return nil, fmt.Errorf("the access unit ends inside a length prefix at byte %d", offset)
		}
		length := int(binary.BigEndian.Uint32(sample[offset:]))
		offset += 4
		if length < 0 || length > len(sample)-offset {
			return nil, fmt.Errorf("a NAL unit of %d bytes overruns the %d bytes left in the access unit",
				length, len(sample)-offset)
		}
		if length > 0 {
			if len(nalus) == bound {
				return nil, fmt.Errorf("the access unit carries more than %d NAL units", bound)
			}
			nalus = append(nalus, sample[offset:offset+length])
		}
		offset += length
	}
	if len(nalus) == 0 {
		return nil, errors.New("the access unit carries no NAL units")
	}
	return nalus, nil
}

// The bound this package puts on a sequence parameter set before mp4ff reads one.
//
// It was written against a defect. mp4ff v0.55.0's avc.ParseSPSNALUnit read
// num_ref_frames_in_pic_order_cnt_cycle as an unbounded exponential-Golomb value
// and immediately allocated a slice of that many words, so a hand-crafted
// thirty-byte SPS asked for a hundred terabytes. mp4ff v0.56.0 bounds the field
// itself (avc/sps.go:184-190, an explicit range error before the allocation), so
// what stands here is defence in depth: these are attacker-controlled bytes, this
// package parses them, and the refusal is this package's own rather than a
// dependency's. ISO 14496-10 7.4.2.1.1 puts the field in [0, 255], so agreeing
// with upstream's bound refuses no legal bitstream. The fuller account of why the
// walk was kept rather than deleted is on the demux's copy.
//
// It is deliberately a second copy of internal/demux/es/sps.go rather than a
// shared one. Sharing would put the MPEG-2 TS elementary-stream demuxer on the
// monitor's import path — a package the control listener has no business
// depending on — to reuse sixty lines of bit walking. If a third caller ever
// needs it, the shared home is internal/paramsets, which already owns every
// mp4ff parse in the tree; two is not yet three.
const maxRefFramesInPicOrderCntCycle = 255

var errMalformedSPS = errors.New("the sequence parameter set does not parse")

func boundSPS(nalu []byte) error {
	if len(nalu) < 4 {
		return fmt.Errorf("%w: %d bytes", errMalformedSPS, len(nalu))
	}

	reader := bits.NewEBSPReader(bytes.NewReader(nalu[1:]))

	profile := reader.Read(8)
	reader.Read(8)         // constraint flags and reserved bits
	reader.Read(8)         // level_idc
	reader.ReadExpGolomb() // seq_parameter_set_id

	if highProfile(profile) {
		chroma := reader.ReadExpGolomb()
		if chroma == 3 {
			reader.Read(1) // separate_colour_plane_flag
		}
		reader.ReadExpGolomb() // bit_depth_luma_minus8
		reader.ReadExpGolomb() // bit_depth_chroma_minus8
		reader.Read(1)         // qpprime_y_zero_transform_bypass_flag
		if reader.Read(1) == 1 {
			lists := 8
			if chroma == 3 {
				lists = 12
			}
			for i := range lists {
				if reader.Read(1) == 0 {
					continue
				}
				size := 16
				if i >= 6 {
					size = 64
				}
				skipScalingList(reader, size)
			}
		}
	}

	reader.ReadExpGolomb() // log2_max_frame_num_minus4
	if reader.ReadExpGolomb() != 1 {
		// Only pic_order_cnt_type 1 reaches the unbounded field.
		return spsError(reader)
	}

	reader.Read(1)            // delta_pic_order_always_zero_flag
	reader.ReadSignedGolomb() // offset_for_non_ref_pic
	reader.ReadSignedGolomb() // offset_for_top_to_bottom_field

	count := reader.ReadExpGolomb()
	if err := spsError(reader); err != nil {
		return err
	}
	if count > maxRefFramesInPicOrderCntCycle {
		return fmt.Errorf(
			"the sequence parameter set asks for %d reference frames in the picture-order cycle, "+
				"more than the %d the format allows", count, maxRefFramesInPicOrderCntCycle)
	}
	return nil
}

func spsError(reader *bits.EBSPReader) error {
	if err := reader.AccError(); err != nil {
		return fmt.Errorf("%w: %w", errMalformedSPS, err)
	}
	return nil
}

func highProfile(profile uint) bool {
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		return true
	default:
		return false
	}
}

func skipScalingList(reader *bits.EBSPReader, size int) {
	last, next := 8, 8
	for range size {
		if next != 0 {
			next = (last + reader.ReadSignedGolomb() + 256) % 256
		}
		if next != 0 {
			last = next
		}
	}
}
