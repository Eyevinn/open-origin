package slate

import (
	"fmt"
	"sync"
	"time"

	"github.com/Eyevinn/hi264/pkg/yuv"
	h265 "github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// ctu is the coding tree unit hi265's pattern encoder draws a cell of the
// picture in, and the granularity an HEVC slate's overlay is therefore rendered
// at. HEVC allows 16, 32 and 64; hi265 writes 16 and refuses to code a pattern
// against a sequence parameter set declaring anything else, which is why a real
// encoder's stream reaches the degraded appearance below rather than the bars.
const ctu = 16

// hevcBackend is one Configuration's prepared HEVC slate: the parsed parameter
// sets the frames are coded against, the grid cadence they are laid on, the
// picture they are drawn from, and the encoded frames themselves.
//
// It is avcBackend's twin and not a shared video backend behind a codec
// parameter, which is a decision rather than an omission. The two differ in
// three places a common abstraction would have to know all of: HEVC counts
// pictures where AVC counts frames, so the run below is indexed by picture order
// count and not by frame_num; an hvc1 sample carries no parameter sets where an
// avc1 sample carries the ones the encoder put there; and the appearance
// degrades here in a way it never does for AVC, because hi265's pattern encoder
// accepts one flat colour per CTU at 8-bit 4:2:0 and nothing else.
//
// What is shared is everything that is not the encoder: the cadence arithmetic,
// the background, the overlay layout and the clock all come from cadence() and
// appearance.go, unchanged.
type hevcBackend struct {
	sps *hevc.SPS
	pps *hevc.PPS

	// background is the picture at CTU granularity — one flat colour per 16x16
	// cell — and colours maps its characters. Both are nil on the degraded
	// appearance, where there is no picture to draw.
	background *yuv.Grid
	colours    yuv.ColorMap
	legend

	// grey says the appearance was degraded to a flat mid-grey IDR with no
	// overlay, because the live parameter sets describe a picture hi265's
	// pattern encoder cannot render (AD-3). The capability is unaffected: a grey
	// slate on the grid, sharing the live init, is a filled position, and #24's
	// rule is that a track claims FILLER only when it can deliver one.
	grey bool

	framesPerSegment int64
	frameDuration    int64
	segmentStride    int64

	// clock is the SMPTE counting the grid implies, and it is prepared here for
	// the reason everything else in this struct is: it cannot change within a
	// Configuration, and the one grid it refuses — a counting rate n_frames
	// cannot state — has to be refused while the track can still be reported
	// unfillable rather than halfway through an outage.
	clock timecodeClock

	mu      sync.Mutex
	overlay string
	idr     []byte
	pskip   [][]byte
}

// prepareHEVC parses a target's parameter sets and works out everything about
// its slate that does not depend on the clock. It encodes nothing, for
// prepareAVC's reason: preparing is what Supports does, and a Supports call must
// not cost a frame.
//
// Every refusal wraps api.ErrUnsupportedCodec, and the set of them is wider than
// AVC's because HEVC's parameter sets have more ways to describe a picture hi265
// cannot follow. The refusals and the degrades are two different answers and the
// difference matters at the channel: a refusal makes the track DEGRADED (#24),
// while a degrade fills the position with a plainer picture.
func prepareHEVC(o Options, target api.SlateTarget) (*hevcBackend, error) {
	// The video parameter set is split off and never read again. It codes
	// nothing — a slice references a PPS, which references an SPS — but an hvc1
	// sample entry cannot be written without one, so a Configuration missing it
	// is not one this packager announced and the split is where that is caught.
	_, spsRecords, ppsRecords, err := paramsets.SplitHEVC(target.ParamSets.Records)
	if err != nil {
		return nil, fmt.Errorf("slate: %w: %w", err, api.ErrUnsupportedCodec)
	}

	sps, err := hevc.ParseSPSNALUnit(spsRecords[0])
	if err != nil {
		return nil, fmt.Errorf("slate: parsing the SPS: %w: %w", err, api.ErrUnsupportedCodec)
	}
	pps, err := hevc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*hevc.SPS{uint32(sps.SpsID): sps})
	if err != nil {
		return nil, fmt.Errorf("slate: parsing the PPS: %w: %w", err, api.ErrUnsupportedCodec)
	}
	if err := supportedHEVC(sps, pps); err != nil {
		return nil, err
	}

	frames, frameDuration, stride, err := cadence(target)
	if err != nil {
		return nil, err
	}

	// GEN-6's clock, derived where cadence's answer is still in hand: the frames
	// a segment holds are what turn a grid position into a frame number in the
	// grid's epoch, and this is the only place both are known.
	clock, err := newTimecodeClock(target.Grid.FrameRate, frames)
	if err != nil {
		return nil, err
	}

	// The dimensions come back through paramsets for avc.go's reason: mp4ff
	// subtracts the conformance window from the coded size without checking that
	// it fits, and HEVC has a second door to the same room — the coded width is
	// an unbounded exponential-Golomb value truncated to uint32 — so the two
	// numbers here are as attacker-influenced as anything else the demux
	// captured (#48). What comes back is the *displayed* size.
	width, height, err := paramsets.VideoDimensions(target.ParamSets)
	if err != nil {
		return nil, fmt.Errorf("slate: %w: %w", err, api.ErrUnsupportedCodec)
	}
	cellW, cellH := (width+ctu-1)/ctu, (height+ctu-1)/ctu

	// hi265 codes the whole coded picture and not the part of it the conformance
	// window shows, so the grid has to cover the larger of the two. It always
	// does for a real window, which hides at most a partial CTU; a window that
	// hides more than that is the shape a bounded display size and an unbounded
	// coded one take together, and it is refused rather than drawn from a grid
	// too small for the picture it is handed to.
	codedW, codedH := int64(sps.PicWidthInLumaSamples), int64(sps.PicHeightInLumaSamples)
	if int64(cellW)*ctu < codedW || int64(cellH)*ctu < codedH {
		return nil, fmt.Errorf(
			"slate: a %dx%d coded picture shows %dx%d, which is more conformance window than a slate grid covers: %w",
			codedW, codedH, width, height, api.ErrUnsupportedCodec)
	}

	backend := &hevcBackend{
		sps:              sps,
		pps:              pps,
		framesPerSegment: frames,
		frameDuration:    frameDuration,
		segmentStride:    stride,
		clock:            clock,
	}

	if why := patternRefusal(sps, pps); why != "" {
		// AD-3: the appearance degrades, the capability does not. One line per
		// Configuration, because this is a property of the stream rather than of
		// the outage — an operator looking at flat grey where they configured
		// bars has one sentence saying which field of the sequence parameter set
		// took the bars away.
		backend.grey = true
		o.log().Info("slate: HEVC slate degraded to flat grey with no overlay",
			"track", target.Track, "reason", why)
		return backend, nil
	}

	space, valueRange, err := colorimetry(target.ParamSets)
	if err != nil {
		return nil, err
	}
	backend.background, backend.colours = backgroundGrid(o, cellW, cellH, space, valueRange)
	backend.legend = layOutText(o, ctuFont, cellW, cellH, space, valueRange)
	return backend, nil
}

// supportedHEVC refuses the HEVC streams no slate can be coded against at all —
// the ones where neither the grey IDR nor the P-skip run behind it can be
// written. Each of these is a real broadcast stream somewhere, and each gets a
// sentence naming what it is rather than a generic failure three stages later.
//
// The list mirrors hi265's own validateSPSPPS and validateGraySPSPPS rather than
// delegating to them, because those are reached only by encoding a frame and
// this decision has to be taken before one is encoded. The mirror is held to its
// original by TestTheHEVCRefusalsAreTheOnesHi265Makes, which puts the
// same parameter sets through both and fails if they ever disagree.
func supportedHEVC(sps *hevc.SPS, pps *hevc.PPS) error {
	ptl := sps.ProfileTierLevel
	switch {
	case sps.VUI != nil && sps.VUI.FieldSeqFlag:
		// field_seq_flag says the coded pictures are fields (ISO 23008-2 E.3.1),
		// so a progressive frame coded against these sets is the wrong shape of
		// picture rather than a differently-coloured one. AVC refuses the same
		// stream through frame_mbs_only_flag.
		return fmt.Errorf("slate: an interlaced HEVC stream has no progressive slate: %w",
			api.ErrUnsupportedCodec)
	case ptl.GeneralInterlacedSourceFlag && !ptl.GeneralProgressiveSourceFlag:
		return fmt.Errorf("slate: general_interlaced_source_flag is set and the source is not progressive: %w",
			api.ErrUnsupportedCodec)

	case pps.WeightedPredFlag:
		// A P slice in a stream with weighted_pred_flag set carries a
		// pred_weight_table in its slice header (ISO 23008-2 7.3.6.1), and
		// hi265 v0.5.0 writes no such table — it refuses the slice rather than
		// desynchronise the decoder at the first coding unit. There is no
		// picture without the P-skip run, so this is the capability and not the
		// appearance. It matters more than its one line suggests: x265 enables
		// weighted prediction from the veryfast preset upward -- only ultrafast
		// escapes it, and ffmpeg's own default medium has it set -- so a feed
		// encoded without thinking about it lands here. hi264
		// writes the equivalent AVC table, so this is a gap between the two
		// sister libraries rather than something HEVC makes hard.
		return fmt.Errorf("slate: weighted_pred_flag is set, and a P-skip run cannot carry a pred_weight_table: %w",
			api.ErrUnsupportedCodec)
	case pps.EntropyCodingSyncEnabledFlag && pps.TilesEnabledFlag:
		// No HEVC profile permits both, so a set that claims both describes a
		// stream that does not exist.
		return fmt.Errorf("slate: tiles and wavefront parallel processing are both enabled: %w",
			api.ErrUnsupportedCodec)
	case pps.TransquantBypassEnabledFlag:
		// cu_transquant_bypass_flag precedes cu_skip_flag in every coding unit
		// (7.3.8.5), so a stream that enables it needs the bin written even
		// where nothing is bypassed.
		return fmt.Errorf("slate: transquant_bypass_enabled_flag is set: %w", api.ErrUnsupportedCodec)
	case sps.PCMEnabledFlag:
		// pcm_flag sits in the intra coding unit whenever the block size is in
		// the PCM range, so it reaches the grey IDR as well as the pattern one.
		return fmt.Errorf("slate: pcm_enabled_flag is set: %w", api.ErrUnsupportedCodec)
	}
	if ext := pps.RangeExtension; ext != nil && ext.ChromaQpOffsetListEnabledFlag {
		// A per-CU chroma QP offset is two more syntax elements inside the
		// transform unit, which nothing here writes.
		return fmt.Errorf("slate: chroma_qp_offset_list_enabled_flag is set: %w", api.ErrUnsupportedCodec)
	}
	return nil
}

// patternRefusal reports why hi265's pattern encoder cannot draw this stream's
// picture, or "" when it can. It is the AD-3 boundary: everything named here
// costs the bars, the operator's colour and the overlay, and costs nothing else,
// because the grey IDR is exact at any depth and any chroma format by
// construction — DC prediction on a uniform surface leaves no residual to code.
//
// It reads as a list of the ways a real encoder differs from hi265's own
// generator, and that is what it is. The two that every default x265 stream
// trips are the last two: a 64-sample coding tree unit and a minimum coding
// block of 8, against a pattern writer that codes 16x16 CTUs.
func patternRefusal(sps *hevc.SPS, pps *hevc.PPS) string {
	if d := 8 + int(sps.BitDepthLumaMinus8); d != 8 {
		return fmt.Sprintf("%d-bit luma, and the pattern encoder codes 8-bit samples", d)
	}
	if d := 8 + int(sps.BitDepthChromaMinus8); d != 8 {
		return fmt.Sprintf("%d-bit chroma, and the pattern encoder codes 8-bit samples", d)
	}
	if sps.ChromaFormatIDC != 1 {
		return fmt.Sprintf("chroma_format_idc %d, and the pattern encoder codes 4:2:0", sps.ChromaFormatIDC)
	}
	if sps.ScalingListEnabledFlag {
		// A flat quantizer's coefficients would be dequantized with weights this
		// encoder never applied, which is a wrong picture rather than a refusal.
		return "scaling_list_enabled_flag is set, and the pattern encoder quantizes flat"
	}
	if ext := sps.RangeExtension; ext != nil {
		switch {
		case ext.PersistentRiceAdaptationEnabledFlag:
			return "persistent_rice_adaptation_enabled_flag is set"
		case ext.CabacBypassAlignmentEnabledFlag:
			return "cabac_bypass_alignment_enabled_flag is set"
		case ext.ImplicitRdpcmEnabledFlag:
			return "implicit_rdpcm_enabled_flag is set"
		case ext.ExtendedPrecisionProcessingFlag:
			return "extended_precision_processing_flag is set"
		}
	}
	log2MinCb := int(sps.Log2MinLumaCodingBlockSizeMinus3) + 3
	if size := 1 << (log2MinCb + int(sps.Log2DiffMaxMinLumaCodingBlockSize)); size != ctu {
		return fmt.Sprintf("a %d-sample coding tree unit, and the pattern encoder codes %d", size, ctu)
	}
	if size := 1 << log2MinCb; size != 8 && size != ctu {
		return fmt.Sprintf("a %d-sample minimum coding block", size)
	}
	_ = pps
	return ""
}

// units lays the cached frames on the span's grid positions, each behind the
// Time Code SEI that says which grid position it is (GEN-6).
//
// It is avc.go's units with the same arithmetic and two differences. One is what
// is left out — the parameter-set prefix, see encodeIDR. The other is the
// timecode, and it is why the two are written twice rather than shared: an HEVC
// picture can carry a clock in a prefix SEI of its own that needs nothing
// promised in the sequence parameter set, and an AVC picture cannot — H.264's
// pic_timing rides behind the VUI's pic_struct_present_flag, which a live
// encoder's sets either promised or did not, and no released hi264 builds one
// (GEN-6 names the untagged call).
//
// The timecode is composed here, per frame, and never in encodeIDR or
// encodePSkips. That is the whole shape of the design: the coded pictures are
// the same bytes in every segment of a span — one encode covers a sixty-second
// fill — while the clock has to differ on every one of them, so the varying part
// is prepended to the invariant part rather than coded into it.
func (b *hevcBackend) units(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error) {
	idr, pskip, err := b.frames(span.Elapsed)
	if err != nil {
		return nil, err
	}

	units := make([]api.MediaUnit, 0, span.Segments*b.framesPerSegment)
	for segment := range span.Segments {
		// Every segment opens with its own IDR, for avc.go's reason: it is what
		// makes each filled segment independently decodable, and it is why the
		// P-skip run can be identical in every segment — an IDR resets the
		// picture order count to zero, so the run that follows it always counts
		// from one.
		position := span.FirstSegment + segment
		start := position * b.segmentStride
		for frame := range b.framesPerSegment {
			slice, random := idr, true
			if frame > 0 {
				slice, random = pskip[frame-1], false
			}
			// IDR and P-skip alike: a monitoring probe reading a filler span
			// frame by frame must not find the clock on one picture in fifty.
			payload, tcErr := timecodedSample(b.clock, position, frame, slice)
			if tcErr != nil {
				return nil, tcErr
			}
			presentation := start + frame*b.frameDuration
			units = append(units, api.MediaUnit{
				TrackID: target.Track,
				Payload: payload,
				// There are no B-frames in an IDR-plus-P-skip stream, so decode
				// order is presentation order and the two times are the same
				// number rather than one derived from the other.
				PTS:          presentation,
				DTS:          presentation,
				RandomAccess: random,
			})
		}
	}

	sets := target.ParamSets
	units[0].ParamSets = &sets
	return units, nil
}

// frames returns the segment's worth of encoded samples for an elapsed time,
// encoding only what it does not already have. The two halves are cached the way
// avc.go caches them and for the same reasons: the P-skips never change, and the
// IDR changes once per distinct second of an outage.
func (b *hevcBackend) frames(elapsed time.Duration) (idr []byte, pskip [][]byte, err error) {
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
func (b *hevcBackend) encodePSkips() ([][]byte, error) {
	pskip := make([][]byte, 0, b.framesPerSegment-1)
	for frame := int64(1); frame < b.framesPerSegment; frame++ {
		// The picture order count and nothing else. HEVC counts pictures, so the
		// stride is one — AVC's P_Skip advances frame_num by one and
		// pic_order_cnt_lsb by two, and reading that stride across is the
		// easiest mistake to make here. The IDR reset the count to zero, so the
		// run counts from one, and hi265 masks the value to the width
		// log2_max_pic_order_cnt_lsb_minus4 declared: a sequence parameter set
		// with the minimum 16-picture count wraps four times inside a two-second
		// segment at 25 fps, and wrapping is what the standard says happens
		// there (8.3.1 derives the most significant bits from the picture
		// before).
		slice, err := h265.EncodePSkipSliceFromSPSPPS(b.sps, b.pps, int(frame))
		if err != nil {
			return nil, fmt.Errorf("slate: coding P-skip %d: %w", frame, err)
		}
		pskip = append(pskip, naluSample(slice))
	}
	return pskip, nil
}

// encodeIDR draws the overlay on the background and codes the result against the
// live parameter sets, or codes a flat mid-grey picture where the live sets
// describe something the pattern encoder cannot draw.
//
// EncodeIDRSliceFromSPSPPS rather than GenerateIDR is the whole GEN-4 argument
// in one call, exactly as GenerateIDRWithSPSPPS is for AVC: the frame references
// the sequence and picture parameter sets the live encoder sent, so the init
// built from them is the init the live media had, byte for byte, and a player
// crossing into and out of a filler span is never handed a second one.
//
// What is deliberately absent is the parameter sets themselves. internal/demux's
// HEVC parser omits VPS, SPS and PPS from the hvc1 sample it produces
// (es/hevc.go) and internal/packager promises out-of-band carriage in the hvcC
// (init.go's describeVideo), so a filled sample that carried them would be the
// one sample in the track that did — visible to any tool that walks the NAL
// units, and the opposite of the AVC backend's prefix, which exists because the
// AVC parser leaves the sets where the encoder put them.
func (b *hevcBackend) encodeIDR(overlay string) ([]byte, error) {
	if b.grey {
		slice, err := h265.EncodeGrayIDRSliceFromSPSPPS(b.sps, b.pps)
		if err != nil {
			return nil, fmt.Errorf("slate: coding the grey IDR: %w", err)
		}
		return naluSample(slice), nil
	}

	grid, colours := b.background, b.colours
	if overlay != "" {
		var err error
		grid, colours, err = yuv.OverlayText(grid, colours, overlay, b.scale, b.fg, &b.bg)
		if err != nil {
			return nil, fmt.Errorf("slate: drawing %q: %w", overlay, err)
		}
	}

	slice, err := h265.EncodeIDRSliceFromSPSPPS(b.sps, b.pps, grid, colours)
	if err != nil {
		return nil, fmt.Errorf("slate: coding the IDR: %w", err)
	}
	return naluSample(slice), nil
}

// naluSample reframes hi265's annex-B output as a sample: each NAL unit behind
// its four-byte length, which is what an hvcC with lengthSizeMinusOne=3 declares
// and what internal/demux writes for a live access unit.
//
// mp4ff's converter is in its avc package and there is no hevc twin, which looks
// like the wrong package until you read it: it is start-code arithmetic with no
// AVC semantics in it at all, and hi265 itself reads its own byte streams with
// avc.ExtractNalusFromByteStream for the same reason.
func naluSample(byteStream []byte) []byte {
	return avc.ConvertByteStreamToNaluSample(byteStream)
}

// SynthesiseHEVC is SynthesiseAVC's twin for a channel that declared
// `codec: hevc`: the parameter sets it opens its Configuration on, so that it is
// on air with slate before its first ingest rather than waiting for one to
// describe it.
//
// It lives beside prepareHEVC for the reason SynthesiseAVC lives beside
// prepareAVC: hi265 is wrapped by this package and by nothing else (NFR-10), and
// the sets it returns have to be ones prepareHEVC accepts — a cold start that
// synthesised a Configuration this package cannot fill would be a channel that
// opened in order to serve nothing. What comes back is the one parameter-set
// shape hi265's pattern encoder can draw bars and a clock against, which is the
// happier half of #101's finding: every *live* HEVC stream reaches the grey
// degrade, and a cold-started one does not.
//
// It is a derivation and never a guess. Both inputs are values an operator
// declared, nothing else enters, and no clock or counter is read, so one node
// starting a channel cold and the same node starting it again next week produce
// the same three records, hence the same init and the same ConfigID (ADR-0004's
// projection compares the records).
//
// # What it leaves at a default, and why
//
// The quantizer is hi265's own, which is 26. It is not the operator's
// `filler.appearance` QP and must not become it: init_qp_minus26 is a field of
// the picture parameter set, so a tunable one would put an appearance knob
// inside the Configuration's identity and give a channel a new ConfigID and a
// new init for a cosmetic edit.
//
// The colour is BT.709 limited range, and that is a claim this function makes
// rather than one the operator did — the schema has no colour field. It is the
// deliberate difference from SynthesiseAVC, which leaves hi264 at its BT.601
// default. HEVC's default for an absent colour description is 2, "unspecified"
// (ISO/IEC 23008-2 E.3.1), not BT.601, and hi265 writes no VUI at all for a
// BT.601 request — so the alternative here is not "a BT.601 Configuration" but
// "a Configuration that describes no colour", which gives a renderer nothing to
// render by and gives the `colr` box nothing to carry. BT.709 is what the HD
// coded sizes a `resolution` declaration states are, so it is the honest default
// of the two; an SD or BT.2020 feed differs from it and opens a boundary, which
// it would have done anyway.
//
// # What the frame rate does here, which is nothing
//
// It is validated and then discarded. hi265 v0.5.0's EncodeParams has no frame
// rate, its generator writes no VUI timing information, and TIME-1 keeps the
// rate on the grid rather than in the stream — so unlike SynthesiseAVC, where
// the rate picks a level through hi264's ChooseLevel, nothing about the rate
// reaches these bytes. The argument is kept because the two functions are
// dispatched between by codec and a signature that differed would put the
// asymmetry at every call site, and because a channel declaring no rate is a
// broken declaration whichever codec it names.
//
// The consequence is worth stating plainly rather than leaving to be found:
// hi265 writes general_level_idc = 90 — Level 3.0 — unconditionally, at every
// size and every rate (`pkg/encode/params.go`). Level 3.0 carries 983,040 luma
// samples per picture and 33,177,600 per second (ISO/IEC 23008-2 A.4.1, Table
// A.6), so 1280x720p25 fits and 1920x1080 does not, and neither does 1280x720p50.
// A synthesised Configuration larger or faster than that declares a level below
// the one its own pictures need, and the codec string the manifests carry says
// so: `hvc1.1.6.L90.90`. It is not refused here, because the level is a ceiling
// a decoder negotiates with and not a thing the pictures are coded against, and
// because refusing would deny a 1080p HEVC channel a cold start it can otherwise
// serve — but it is the reason a cold-started HEVC channel above 720p25 should
// be watched on a real decoder before it is relied on, and it goes away at the
// join, where the encoder's own level replaces it.
//
// # What it is not
//
// It is not a description of the encoder that will eventually arrive. 8-bit
// 4:2:0 is all hi265's generator writes, the declaration has no way to ask for
// anything else, and a real x265 encoder differs from these bytes in its VUI,
// its tier and level and its coding-tool flags whatever it is configured with —
// so the join is a Configuration boundary and not an adoption. See
// docs/developer-guide.md section 8.5, which has the sets either side of one.
func SynthesiseHEVC(width, height int, rate api.Rational) (api.ParamSets, error) {
	if rate.Num <= 0 || rate.Den <= 0 {
		return api.ParamSets{}, fmt.Errorf("slate: %d/%d is not a frame rate: %w",
			rate.Num, rate.Den, api.ErrUnsupportedCodec)
	}

	// One annex-B blob carrying all three sets. hi265 validates the size in
	// here — a picture dimension must be a multiple of 8, because the smallest
	// legal MinCbSizeY is 8 and pic_width_in_luma_samples must be a multiple of
	// it (7.4.3.2.1), and the generator emits no conformance window to make up
	// the difference — so a declaration like 1366x768 is refused by this call
	// with the constraint and the nearest usable size named, and never by a
	// sheared picture three stages later.
	blob, err := h265.GenerateVPSSPSPPS(h265.EncodeParams{
		Width:      width,
		Height:     height,
		ColorSpace: yuv.BT709,
		Range:      yuv.LimitedRange,
	})
	if err != nil {
		return api.ParamSets{}, fmt.Errorf("slate: synthesising a VPS/SPS/PPS triple for %dx%d: %w: %w",
			width, height, err, api.ErrUnsupportedCodec)
	}

	// Raw NAL units, not the annex-B stream hi265 frames them in: a record is
	// what an hvcC carries and what internal/paramsets splits, and a start code
	// inside one would be four bytes of the next record's length.
	//
	// Extracted one type at a time rather than with mp4ff's
	// GetParameterSetsFromByteStream, which emits a set only when it meets the
	// *next* start code and so drops the last set of a stream that ends in one —
	// exactly the shape of this blob, whose last unit is the PPS.
	records := make([][]byte, 0, 3)
	for _, want := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
		got := hevc.ExtractNalusOfTypeFromByteStream(want, blob, true)
		if len(got) != 1 {
			return api.ParamSets{}, fmt.Errorf(
				"slate: hi265's %dx%d triple carries %d NAL units of type %s, want 1: %w",
				width, height, len(got), want, api.ErrUnsupportedCodec)
		}
		records = append(records, got...)
	}
	return api.ParamSets{Codec: api.CodecHEVC, Records: records}, nil
}
