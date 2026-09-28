package slate

import (
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// lengthPrefix is the four-byte NAL length an avcC with lengthSizeMinusOne=3
// declares — the same four internal/demux writes, because a filled sample and an
// ingested one are read by the same packager and have to be framed alike.
const lengthPrefix = 4

// macroblock is the granularity an AVC picture is coded at. The overlay is
// drawn finer than this, on appearance.go's textBlock grid.
const macroblock = 16

// deblockOn writes disable_deblocking_filter_idc = 0 — the neutral value. It is
// not a preference: a live PPS may have deblocking_filter_control_present_flag
// clear, in which case the slice header carries no override at all, and 0 is the
// only value that means the same thing whether the field is written or not.
const deblockOn = 0

// avcBackend is one Configuration's prepared AVC slate: the parsed parameter
// sets the frames are coded against, the grid cadence they are laid on, the
// background they are drawn on, and the encoded frames themselves.
//
// The frames are the reason this type exists rather than a function. An IDR of a
// flat 1280x720 picture costs hi264 roughly 9 ms, and a filler span is the same
// picture repeated for as long as the input is gone; encoding it once and
// handing the same bytes to every segment is what turns the span's cost from a
// function of its length into a constant. The P_Skips cost even less to keep:
// they carry no picture at all, only "copy the reference", so their bytes depend
// on the position in the segment and not on the clock, and they survive every
// tick of the overlay.
type avcBackend struct {
	params encode.EncodeParams
	sps    *avc.SPS
	pps    *avc.PPS

	// prefix is the SPS and PPS records, length-prefixed, prepended to every
	// IDR sample. Out-of-band carriage (avc1, PKG-1) means a decoder does not
	// need them there — but internal/demux leaves the sets in the sample where
	// the encoder put them, and a filled segment that dropped them would differ
	// from a live one in a way a downstream tool could see.
	prefix []byte

	background *yuv.PlaneGrid

	// legend is the overlay as appearance.go laid it out, on the 8-pixel block
	// grid rather than on the macroblock grid the picture is coded at.
	legend

	framesPerSegment int64
	frameDuration    int64
	segmentStride    int64
	maxFrameNum      int64

	mu      sync.Mutex
	overlay string
	idr     []byte
	pskip   [][]byte
}

// prepareAVC parses a target's parameter sets and works out everything about its
// slate that does not depend on the clock. It encodes nothing: preparing is what
// Supports does, and a Supports call must not cost a frame.
//
// Every refusal wraps api.ErrUnsupportedCodec. The codec is only the first thing
// that can make a target unfillable — hi264 codes progressive 8-bit 4:2:0 with
// pic_order_cnt_type 0 or 2, and a grid whose segment does not hold a whole
// number of frames has no frame positions to fill — and a caller that has to
// tell those apart by string matching has no test at all.
func prepareAVC(o Options, target api.SlateTarget) (*avcBackend, error) {
	spsRecords, ppsRecords, err := paramsets.SplitAVC(target.ParamSets.Records)
	if err != nil {
		return nil, fmt.Errorf("slate: %w: %w", err, api.ErrUnsupportedCodec)
	}

	// Parsed with the VUI because supportedSPS reads pic_order_cnt_type and the
	// frame-mbs-only flag out of the same parse, and mp4ff stops at the aspect
	// ratio unless it is asked for more. The colour description comes through
	// paramsets.VideoColour below rather than off this struct.
	sps, err := avc.ParseSPSNALUnit(spsRecords[0], true)
	if err != nil {
		return nil, fmt.Errorf("slate: parsing the SPS: %w: %w", err, api.ErrUnsupportedCodec)
	}
	pps, err := avc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*avc.SPS{sps.ParameterID: sps})
	if err != nil {
		return nil, fmt.Errorf("slate: parsing the PPS: %w: %w", err, api.ErrUnsupportedCodec)
	}
	if err := supportedSPS(sps); err != nil {
		return nil, err
	}

	frames, frameDuration, stride, err := cadence(target)
	if err != nil {
		return nil, err
	}

	// The dimensions come back through paramsets rather than off sps.Width and
	// sps.Height directly, because the two mp4ff fields are unsigned and it
	// subtracts the frame crop from them without checking that it fits (#48).
	// A crop larger than the picture converts to a *negative* int here, and a
	// negative macroblock count reaches yuv's grid allocation as a negative
	// slice length — a panic on the fill path, taking the channel with it.
	//
	// This target's parameter sets are the live records themselves and not the
	// operator's declaration (see internal/channel's slateTarget), so they are
	// exactly as attacker-influenced as anything else the demux captured.
	width, height, err := paramsets.VideoDimensions(target.ParamSets)
	if err != nil {
		return nil, fmt.Errorf("slate: %w: %w", err, api.ErrUnsupportedCodec)
	}
	mbWidth := (width + macroblock - 1) / macroblock
	mbHeight := (height + macroblock - 1) / macroblock
	space, valueRange, err := colorimetry(target.ParamSets)
	if err != nil {
		return nil, err
	}

	background, err := backgroundPlane(o, mbWidth*2, mbHeight*2, space, valueRange)
	if err != nil {
		return nil, err
	}

	backend := &avcBackend{
		params: encode.EncodeParams{
			Width:      mbWidth * macroblock,
			Height:     mbHeight * macroblock,
			ColorSpace: space,
			Range:      valueRange,
		},
		sps:              sps,
		pps:              pps,
		prefix:           avccSample(spsRecords, ppsRecords),
		background:       background,
		legend:           layOutText(o, blockFont, mbWidth*2, mbHeight*2, space, valueRange),
		framesPerSegment: frames,
		frameDuration:    frameDuration,
		segmentStride:    stride,
		maxFrameNum:      1 << (sps.Log2MaxFrameNumMinus4 + 4),
	}
	return backend, nil
}

// supportedSPS refuses the AVC streams hi264 cannot code a matching frame for.
// Each of these is a real broadcast stream somewhere, and each of them gets a
// sentence naming what it is rather than a generic failure three stages later.
func supportedSPS(sps *avc.SPS) error {
	switch {
	case !sps.FrameMbsOnlyFlag:
		return fmt.Errorf("slate: an interlaced AVC stream has no progressive slate: %w",
			api.ErrUnsupportedCodec)
	case sps.PicOrderCntType != 0 && sps.PicOrderCntType != 2:
		return fmt.Errorf("slate: pic_order_cnt_type %d is neither 0 nor 2: %w",
			sps.PicOrderCntType, api.ErrUnsupportedCodec)
	case sps.ChromaFormatIDC != 1:
		return fmt.Errorf("slate: chroma_format_idc %d is not 4:2:0: %w",
			sps.ChromaFormatIDC, api.ErrUnsupportedCodec)
	case sps.BitDepthLumaMinus8 != 0 || sps.BitDepthChromaMinus8 != 0:
		// An 8-bit slate cannot share a 10-bit init, so this is a mismatch at
		// the boundary rather than a cosmetic one — the same gap ADR-0014
		// records for HDR AV1. ADR-0014's answer, the ffmpeg subprocess backend
		// (TRANS-2) or holding the last frame, is not built: TRANS-2 was
		// deferred past M3, and the last-frame repeat (RepeatAVC) pads a damaged
		// segment's tail rather than an outage. So a 10-bit AVC track is refused
		// here and not filled.
		return fmt.Errorf("slate: a %d-bit AVC stream cannot share an init with 8-bit slate: %w",
			sps.BitDepthLumaMinus8+8, api.ErrUnsupportedCodec)
	}
	return nil
}

// cadence derives the grid arithmetic: how far apart two frames are, how far
// apart two segments are, and how many frames a segment therefore holds.
//
// Every division has to be exact. TIME-1 chose a timescale of 240000 precisely
// so that every broadcast frame rate divides it, and a Configuration where one
// does not is one whose segments do not hold a whole number of frames — there is
// no honest set of frame positions to fill, and rounding to find one would put
// slate a fraction of a frame off the grid the live media was on.
func cadence(target api.SlateTarget) (frames, frameDuration, stride int64, err error) {
	grid := target.Grid
	rate := grid.FrameRate

	switch {
	case target.Timescale <= 0:
		return 0, 0, 0, fmt.Errorf("slate: track %s has timescale %d: %w",
			target.Track, target.Timescale, api.ErrUnsupportedCodec)
	case grid.Timescale <= 0 || grid.SegmentDuration <= 0:
		return 0, 0, 0, fmt.Errorf("slate: the grid states d=%d at timescale %d: %w",
			grid.SegmentDuration, grid.Timescale, api.ErrUnsupportedCodec)
	case rate.Num <= 0 || rate.Den <= 0:
		return 0, 0, 0, fmt.Errorf("slate: the grid states no frame rate: %w",
			api.ErrUnsupportedCodec)
	}

	if (target.Timescale*rate.Den)%rate.Num != 0 {
		return 0, 0, 0, fmt.Errorf("slate: %d/%d fps does not divide timescale %d: %w",
			rate.Num, rate.Den, target.Timescale, api.ErrUnsupportedCodec)
	}
	frameDuration = target.Timescale * rate.Den / rate.Num

	if (grid.SegmentDuration*target.Timescale)%grid.Timescale != 0 {
		return 0, 0, 0, fmt.Errorf("slate: d=%d at timescale %d is not a whole number of %d-units: %w",
			grid.SegmentDuration, grid.Timescale, target.Timescale, api.ErrUnsupportedCodec)
	}
	stride = grid.SegmentDuration * target.Timescale / grid.Timescale

	// Asked of internal/timing rather than restated here, and asked in the
	// grid's own units rather than the track's, because the fact is the grid's:
	// the same d that leaves this generator no frame positions leaves PKG-6's
	// encoder contract nothing either, and one sentence has to name both. The
	// two readings cannot disagree — stride and frameDuration are d and the
	// frame duration scaled by the same target.Timescale/grid.Timescale, and
	// scaling both by one factor leaves the remainder zero exactly when it was.
	//
	// Kept after #189 made timing.NewGrid refuse such a grid outright, and kept
	// deliberately. A generator is handed an api.SlateTarget, which carries an
	// api.GridConfig — a plain struct anyone can fill in — and not the
	// timing.Grid that constructor is the only source of, so this is the last
	// boundary on the path from a grid nobody built to frames laid on it. It
	// cannot contradict the constructor either: both refusals are this one
	// function, so the sentence is the same string in both places, and the only
	// thing #189 changed here is that in-tree callers now meet it earlier.
	if err := timing.SegmentHoldsWholeFrames(grid); err != nil {
		return 0, 0, 0, fmt.Errorf("slate: %w: %w", err, api.ErrUnsupportedCodec)
	}
	return stride / frameDuration, frameDuration, stride, nil
}

// units lays the cached frames on the span's grid positions.
func (b *avcBackend) units(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error) {
	idr, pskip, err := b.frames(span.Elapsed)
	if err != nil {
		return nil, err
	}

	units := make([]api.MediaUnit, 0, span.Segments*b.framesPerSegment)
	for segment := range span.Segments {
		// Every segment opens with its own IDR. That is not a cost worth
		// avoiding — it is what makes each filled segment independently
		// decodable, which is what a player joining at the live edge during an
		// outage needs, and it is why the P_Skip run can be identical in every
		// segment: each one restarts the frame numbering the IDR reset.
		start := (span.FirstSegment + segment) * b.segmentStride
		for frame := range b.framesPerSegment {
			payload, random := idr, true
			if frame > 0 {
				payload, random = pskip[frame-1], false
			}
			presentation := start + frame*b.frameDuration
			units = append(units, api.MediaUnit{
				TrackID: target.Track,
				Payload: payload,
				// There are no B-frames in an IDR-plus-P_Skip stream, so
				// decode order is presentation order and the two times are
				// the same number rather than one derived from the other.
				PTS:          presentation,
				DTS:          presentation,
				RandomAccess: random,
			})
		}
	}

	// The sets ride on the unit that opens the span, which is api.MediaUnit's
	// rule applied to a producer that is not a demuxer. ArrivalTS is left zero
	// deliberately: it is a wall-clock reading, this generator holds no clock
	// (AD-3), and a caller that needs one stamps the units it asked for.
	sets := target.ParamSets
	units[0].ParamSets = &sets
	return units, nil
}

// frames returns the segment's worth of encoded samples for an elapsed time,
// encoding only what it does not already have.
//
// The two halves are cached differently on purpose. The P_Skips depend on the
// parameter sets and the frame's position in the segment, so they are encoded
// once per Configuration and never again. The IDR carries the clock, so it is
// re-encoded when the digits change — once per distinct second of an outage
// rather than once per frame of it, which is the whole of the CPU argument.
func (b *avcBackend) frames(elapsed time.Duration) (idr []byte, pskip [][]byte, err error) {
	overlay := b.text(elapsed)

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.pskip == nil {
		b.pskip, err = b.encodePSkips()
		if err != nil {
			return nil, nil, err
		}
	}
	if b.idr == nil || b.overlay != overlay {
		encoded, encErr := b.encodeIDR(overlay)
		if encErr != nil {
			return nil, nil, encErr
		}
		b.idr, b.overlay = encoded, overlay
	}
	return b.idr, b.pskip, nil
}

// encodePSkips codes the run of empty frames that follows a segment's IDR.
func (b *avcBackend) encodePSkips() ([][]byte, error) {
	pskip := make([][]byte, 0, b.framesPerSegment-1)
	for frame := int64(1); frame < b.framesPerSegment; frame++ {
		// frame_num counts modulo MaxFrameNum, which a short
		// log2_max_frame_num_minus4 can make smaller than a segment. Wrapping
		// is what the standard says happens there, so it is what happens here;
		// pic_order_cnt_lsb wraps under the same rule and EncodePSkipSlice
		// masks it to the width the SPS declared.
		number := uint32(frame % b.maxFrameNum)
		slice, err := encode.EncodePSkipSlice(b.sps, b.pps, number, uint32(2*frame), deblockOn)
		if err != nil {
			return nil, fmt.Errorf("slate: coding P_Skip %d: %w", frame, err)
		}
		pskip = append(pskip, avc.ConvertByteStreamToNaluSample(slice))
	}
	return pskip, nil
}

// encodeIDR draws the overlay on a copy of the background and codes the result
// against the live parameter sets.
//
// GenerateIDRWithSPSPPS rather than GenerateIDR is the entire GEN-4 argument in
// one call: the frame references the SPS and PPS the live encoder sent, so the
// init built from them is the init the live media had, byte for byte, and a
// player crossing into and out of a filler span is never handed a second one.
func (b *avcBackend) encodeIDR(overlay string) ([]byte, error) {
	plane := clonePlane(b.background)
	if overlay != "" {
		if err := yuv.OverlayTextOnPlane(plane, overlay, b.scale, b.fg, &b.bg); err != nil {
			return nil, fmt.Errorf("slate: drawing %q: %w", overlay, err)
		}
	}

	slice, err := encode.GenerateIDRWithSPSPPS(b.params, b.sps, b.pps, plane, 0)
	if err != nil {
		return nil, fmt.Errorf("slate: coding the IDR: %w", err)
	}

	sample := avc.ConvertByteStreamToNaluSample(slice)
	out := make([]byte, 0, len(b.prefix)+len(sample))
	out = append(out, b.prefix...)
	return append(out, sample...), nil
}

// clonePlane copies a plane grid so the overlay can be drawn without consuming
// the background it was drawn on.
func clonePlane(src *yuv.PlaneGrid) *yuv.PlaneGrid {
	dst := yuv.NewPlaneGrid(src.Width, src.Height, src.BlockSize)
	for y := range src.Height {
		copy(dst.Y[y], src.Y[y])
		copy(dst.Cb[y], src.Cb[y])
		copy(dst.Cr[y], src.Cr[y])
	}
	return dst
}

// avccSample frames raw NAL units the way a sample carries them: each one
// preceded by its length.
func avccSample(groups ...[][]byte) []byte {
	size := 0
	for _, group := range groups {
		for _, nalu := range group {
			size += lengthPrefix + len(nalu)
		}
	}

	out := make([]byte, 0, size)
	for _, group := range groups {
		for _, nalu := range group {
			out = binary.BigEndian.AppendUint32(out, uint32(len(nalu)))
			out = append(out, nalu...)
		}
	}
	return out
}

// SynthesiseAVC is the video half of GEN-5: the parameter sets a channel that
// has not been fed yet opens its Configuration on, so that it is on air with
// slate before its first ingest rather than waiting for one to describe it.
//
// It lives here because hi264 is wrapped by this package and by nothing else
// (NFR-10), and because the sets it returns have to be ones prepareAVC above
// accepts — a cold start that synthesised a Configuration this package cannot
// fill would be a channel that opened in order to serve nothing.
//
// It is a derivation and never a guess. Both inputs are values an operator
// declared — the rendition's coded size and the channel's frame rate — and
// nothing else enters, so one node starting a channel cold and the same node
// starting it again next week produce the same records, hence the same init and
// the same ConfigID (ADR-0004's projection compares the records).
//
// What comes back is ordinary. The packager builds an init from these the way it
// builds one from an encoder's, and the sink compares an arriving epoch against
// them with the same byte comparison it uses for every other Configuration — so
// real media that matches is adopted with no boundary at all, and real media
// that does not is the ordinary reconfiguration rather than a second code path.
func SynthesiseAVC(width, height int, rate api.Rational) (api.ParamSets, error) {
	if rate.Num <= 0 || rate.Den <= 0 {
		return api.ParamSets{}, fmt.Errorf("slate: %d/%d is not a frame rate: %w",
			rate.Num, rate.Den, api.ErrUnsupportedCodec)
	}

	params := encode.EncodeParams{
		Width:  width,
		Height: height,
		// One reference frame. A filled segment is an IDR followed by P_Skips
		// and a P_Skip copies the frame before it, so an SPS declaring no
		// reference frames would describe a stream this file cannot code.
		MaxRefFrames: 1,
		// The deblocking value the slice headers below already assume.
		DisableDeblock: deblockOn,
		// The rate reaches the bitstream only through the level it selects:
		// hi264 writes no VUI timing information, and TIME-1 keeps the frame
		// rate on the grid rather than in the stream. Rounded up, because a
		// level is a ceiling on macroblocks per second.
		FPS: int((rate.Num + rate.Den - 1) / rate.Den),
		// Colour is left at hi264's BT.601 limited-range default, which writes
		// no VUI at all — and is exactly what colorimetry above reads back out
		// of a stream that declares nothing. A synthesised Configuration that
		// declared a colour space the operator never stated would be this
		// function guessing.
	}

	sps, err := encode.GenerateSPS(params)
	if err != nil {
		return api.ParamSets{}, fmt.Errorf("slate: synthesising an SPS for %dx%d: %w: %w",
			width, height, err, api.ErrUnsupportedCodec)
	}
	pps, err := encode.GeneratePPS(params)
	if err != nil {
		return api.ParamSets{}, fmt.Errorf("slate: synthesising a PPS for %dx%d: %w: %w",
			width, height, err, api.ErrUnsupportedCodec)
	}

	// Raw NAL units, not the Annex-B stream hi264 frames them in: a record is
	// what an avcC carries and what internal/paramsets splits, and a start code
	// inside one would be four bytes of the next record's length.
	records := avc.ExtractNalusFromByteStream(sps)
	return api.ParamSets{
		Codec:   api.CodecAVC,
		Records: append(records, avc.ExtractNalusFromByteStream(pps)...),
	}, nil
}
