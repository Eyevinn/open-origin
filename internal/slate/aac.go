package slate

import (
	"bytes"
	_ "embed"
	"fmt"
	"math"

	"github.com/Eyevinn/mp4ff/aac"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// samplesPerFrame is AAC-LC's frame length, and the one number this whole file
// turns on. It is a constant of the codec rather than of a stream, which is what
// lets the grid arithmetic below be exact — but only for AAC-LC: SBR doubles it
// to 2048, and HE-AAC is out of the MVP for exactly that reason (TIME-4), so a
// record naming anything but AAC-LC is refused rather than filled at half rate.
const samplesPerFrame = 1024

// aacLC is MPEG-4 audio object type 2. The packager holds the same constant for
// the same reason (internal/packager/init.go): both of them have to recognise
// the one object type M1 packages, and neither may guess at another.
const aacLC = 2

// The committed silence access units, one per channel configuration. They are
// embedded rather than built at init because the bytes are the asset — GEN-3's
// missing dash24_7 frame, derived in-tree — and gen.go is what derives them; see
// its head comment for what makes a four-byte frame silence rather than nearly
// silence.
//
//go:embed silence/aac-lc-silence-1ch.aac
var silence1ch []byte

//go:embed silence/aac-lc-silence-2ch.aac
var silence2ch []byte

// silenceFrames maps a Configuration's channel count onto the frame that fills
// it. The map is the whole of the mono/stereo answer: the count is read off the
// live AudioSpecificConfig, never assumed, because a mono channel filled with a
// stereo frame is a stream whose samples disagree with the init describing them
// — which is the same defect the packager's own hardcoded ChannelConfiguration:
// 2 turned out to be, found by Safari rather than by a golden.
var silenceFrames = map[byte][]byte{1: silence1ch, 2: silence2ch}

// aacBackend is one Configuration's prepared audio silence: the frame that fills
// it and the grid it is laid on.
//
// There is no cache and no mutex here, unlike the AVC backend beside it. Silence
// carries no overlay, so a filler span of any length is one frame's bytes handed
// out repeatedly, and the bytes were decided when the asset was committed rather
// than when the span opened. A sixty-second fill costs the slice headers of its
// units and nothing else.
type aacBackend struct {
	frame []byte

	// grid is the wall-clock grid restated in the track's own timescale. It is
	// the packager's own type, holding the packager's own segment duration,
	// because TIME-4's mapping must be one function: a filled segment and a
	// live one at the same number are compared byte for byte downstream, and
	// two derivations of "where does segment N start" are two chances to
	// disagree about it.
	grid timing.TrackGrid
}

// prepareAAC reads the live AudioSpecificConfig and works out the grid the
// silence sits on. It is the audio half of what Supports answers, and like the
// video half it costs a parse and some arithmetic and never an encode.
//
// Every refusal wraps api.ErrUnsupportedCodec and names "aac", so a caller has
// one categorical test for "nothing here can fill this track" and still reads a
// sentence saying which part of the target was the problem.
func prepareAAC(target api.SlateTarget) (*aacBackend, error) {
	if len(target.ParamSets.Records) == 0 {
		return nil, fmt.Errorf("slate: an aac track needs an AudioSpecificConfig record: %w",
			api.ErrUnsupportedCodec)
	}
	config, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(target.ParamSets.Records[0]))
	if err != nil {
		return nil, fmt.Errorf("slate: decoding the aac AudioSpecificConfig: %w: %w",
			err, api.ErrUnsupportedCodec)
	}
	if config.ObjectType != aacLC {
		return nil, fmt.Errorf("slate: aac object type %d is not AAC-LC; HE-AAC and SBR are out of the MVP (TIME-4): %w",
			config.ObjectType, api.ErrUnsupportedCodec)
	}

	frame, known := silenceFrames[config.ChannelConfiguration]
	if !known {
		// 5.1 and the other multichannel layouts are a different element
		// sequence in the frame rather than a longer one, so they are a new
		// committed asset and a new entry in silenceFrames — named here rather
		// than approximated with a stereo frame the init would contradict.
		return nil, fmt.Errorf("slate: no aac silence frame is committed for %d channels: %w",
			config.ChannelConfiguration, api.ErrUnsupportedCodec)
	}

	// The track's timescale is its sampling rate for AAC — TIME-2's 48000 for a
	// 48 kHz stream — and the sample lattice below is counted in it. A target
	// where the two disagree would put every frame at a position derived from
	// one clock and interpreted under another.
	if int64(config.SamplingFrequency) != target.Timescale {
		return nil, fmt.Errorf("slate: an aac track at %d Hz cannot be counted in a timescale of %d: %w",
			config.SamplingFrequency, target.Timescale, api.ErrUnsupportedCodec)
	}

	duration, err := timing.TrackSegmentDuration(target.Grid, target.Timescale)
	if err != nil {
		return nil, fmt.Errorf("slate: the aac track's grid: %w: %w", err, api.ErrUnsupportedCodec)
	}
	if duration < samplesPerFrame {
		// Below one frame a segment can hold none at all, and a span of empty
		// segments is not a fill. It is unreachable from any configured grid —
		// d has a floor of a second — and refusing it by name is cheaper than
		// leaving the loop below to discover it.
		return nil, fmt.Errorf("slate: a segment of %d ticks is shorter than one %d-sample aac frame: %w",
			duration, samplesPerFrame, api.ErrUnsupportedCodec)
	}

	return &aacBackend{
		frame: frame,
		grid:  timing.TrackGrid{Timescale: target.Timescale, SegmentDuration: duration},
	}, nil
}

// units lays silence frames on the span's grid positions.
func (b *aacBackend) units(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error) {
	first := b.firstFrame(span.FirstSegment)
	past := b.firstFrame(span.FirstSegment + span.Segments)

	units := make([]api.MediaUnit, 0, past-first)
	for frame := first; frame < past; frame++ {
		presentation := frame * samplesPerFrame
		units = append(units, api.MediaUnit{
			TrackID: target.Track,
			Payload: b.frame,
			// An AAC frame decodes from itself, so decode order is presentation
			// order and every frame is a random-access point — the same fact
			// internal/demux stamps on a live ADTS frame (TIME-4).
			PTS:          presentation,
			DTS:          presentation,
			RandomAccess: true,
		})
	}

	// The sets ride on the unit that opens the span, exactly as the video
	// backend does it, so the init a filled audio track builds is the live one.
	sets := target.ParamSets
	units[0].ParamSets = &sets
	return units, nil
}

// firstFrame is TIME-4's rule solved for the frame rather than for the segment:
// the first frame index whose presentation time is at or after segment seg's
// grid start.
//
// The live path states the same rule the other way round — the packager assigns
// a frame to floor(pts / d) and the segment's tfdt is whatever that first frame
// decoded at — and the two agree because ceil is floor's inverse here: frame k
// lands in segment seg exactly when seg·d ≤ 1024·k < (seg+1)·d. Generating from
// the rule instead of packaging into it is what a producer has to do, and the
// test beside this file holds the two forms together by running a filled span
// and a live one through the same packager and comparing the tfdt and the sample
// count of every segment.
//
// The lattice is phase 0 — frame k presents at exactly 1024·k from the grid's
// origin — which is TIME-4's "the stored audio tfdt is a deterministic function
// of the grid" taken literally, and the constant edit-list displacement is what
// absorbs a live encoder's own sub-frame offset into the same lattice. A
// generator that tried to guess that offset would be reading a phase nobody
// gave it; when live media resumes, TIME-8's re-anchor opens a new Interval and
// the offset arrives with it.
func (b *aacBackend) firstFrame(seg int64) int64 {
	return ceilDiv(b.grid.PresentationStart(seg), samplesPerFrame)
}

// ceilDiv divides and rounds towards positive infinity, for a positive divisor.
// Grid positions are non-negative in every reachable configuration — a segment
// number is a wall-clock instant over d — but a generator that produced the
// wrong frame for a negative one would do it silently, so the negative half is
// written rather than assumed away.
func ceilDiv(a, b int64) int64 {
	quotient, remainder := a/b, a%b
	if remainder > 0 {
		return quotient + 1
	}
	return quotient
}

// SynthesiseAAC is the audio half of GEN-5: the AudioSpecificConfig a channel
// that has not been fed yet opens its Configuration on.
//
// It is the peer of SynthesiseAVC beside it and derives from declared values in
// the same way — the track's sampling rate, which TIME-2 fixes at the timescale
// it counts in, and the channel count the operator declared. AAC-LC because that
// is the one object type M1 packages and the one these committed frames are
// silence for, so a synthesised config naming anything else would describe a
// track this file could not then fill.
func SynthesiseAAC(sampleRate, channels int) (api.ParamSets, error) {
	if channels < 1 || channels > math.MaxUint8 || silenceFrames[byte(channels)] == nil {
		return api.ParamSets{}, fmt.Errorf("slate: no aac silence frame is committed for %d channels: %w",
			channels, api.ErrUnsupportedCodec)
	}

	config := aac.AudioSpecificConfig{
		ObjectType:           aacLC,
		SamplingFrequency:    sampleRate,
		ChannelConfiguration: byte(channels),
	}
	var record bytes.Buffer
	if err := config.Encode(&record); err != nil {
		return api.ParamSets{}, fmt.Errorf("slate: synthesising an AudioSpecificConfig at %d Hz: %w: %w",
			sampleRate, err, api.ErrUnsupportedCodec)
	}
	return api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{record.Bytes()}}, nil
}
