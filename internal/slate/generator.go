package slate

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Pattern is the picture a slate carries under its overlay.
type Pattern string

// The patterns GEN-1 names. A pattern nobody asked for is the zero value's
// problem, and the zero value is bars: an operator who configured nothing gets
// the picture an engineer recognises across a monitor wall from ten metres.
const (
	PatternBars  Pattern = "bars"
	PatternSolid Pattern = "solid"
)

// Overlay is what a slate burns over its picture.
type Overlay string

// The two overlays GEN-1 states. The zero value is the clock, because the schema
// defaults filler.appearance.overlay to true and this type's convention is that
// Options{} is what an operator who configured nothing gets: a representation
// whose zero value meant "no legend" would take the clock away from every caller
// that passes Options{} and from every future field added beside it.
//
// A named "off" rather than a bool for the reason Pattern is a named string: the
// picture's vocabulary is what an operator authored, and "none" is a value in it
// rather than the absence of one.
const (
	OverlayClock Overlay = "clock"
	OverlayNone  Overlay = "none"
)

// Colour is an 8-bit RGB triple, in the operator's vocabulary rather than the
// encoder's. It is converted to Y'CbCr against the colour space the live SPS
// declares, so a solid grey on a BT.709 channel and the same grey on a BT.601
// one are the same grey to a viewer rather than the same three numbers to a
// decoder.
type Colour struct {
	R, G, B uint8
}

// Options is the appearance an operator authored. It is a plain struct rather
// than a configuration type because this package must not depend on the config
// plane: internal/config builds one of these from a ChannelConfig's filler
// block, and every field's zero value is the default that block also states, so
// a caller that has nothing to say passes Options{} and gets SMPTE bars with a
// clock on them.
type Options struct {
	// Pattern is the background. The zero value is PatternBars.
	Pattern Pattern

	// Colour is the background for PatternSolid, ignored otherwise. The zero
	// value is black, which is the right default for the pattern an operator
	// chooses when they want the screen to say nothing.
	Colour Colour

	// Overlay is the legend burnt over the picture: the label and the elapsed
	// clock, or nothing at all. The zero value is OverlayClock (GEN-1, #13).
	Overlay Overlay

	// Label is what precedes the clock — "NO INPUT" when empty. The glyph set
	// is upper case, so the text is upper-cased before it is rendered and a
	// lower-case label is not an error.
	Label string

	// TextScale is the glyph magnification. Zero means "as large as fits",
	// which is what a slate wants on every frame size from 320x180 to UHD
	// without an operator computing anything.
	TextScale int

	// QP is the quantizer the flat picture is coded at. Zero takes hi264's own
	// default of 26. It exists because a filler span's wire cost is the one
	// thing an operator might reasonably want to trade against sharpness on a
	// stream nobody is watching.
	QP int
}

// label is the overlay's prefix, defaulted.
func (o Options) label() string {
	if o.Label == "" {
		return "NO INPUT"
	}
	return o.Label
}

// maxBackends bounds the frame cache. A channel fills one track of one
// Configuration at a time, so the working set is one entry and a handful covers
// a reconfiguration and a shared generator; past that the whole map is dropped
// rather than walked. The cache is a convenience and never a correctness
// requirement — losing it costs one re-encode, which is why the crudest possible
// eviction is the right one here.
const maxBackends = 8

// backend is one prepared codec's answer for one Configuration. It is an
// interface with a single unexported method because the dispatch below is the
// only thing that ever holds one: a slate backend is not a plug-in point —
// api.SlateGenerator is, and that is where M3's hi265 and hiav1 and TRANS-2's
// subprocess fallback arrive. This is the seam between "which codec" and "how
// many frames, and where", and it exists so the caching, the fingerprinting and
// the empty-span rule are written once for video and audio rather than twice.
type backend interface {
	units(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error)
}

// Generator is the in-process implementation of api.SlateGenerator. The zero
// value is not usable; call New.
//
// It is safe for concurrent use, and it is the frame cache as much as it is the
// dispatcher: a Configuration's IDR and its run of P_Skips are encoded once and
// handed back for every segment that repeats them, which is what makes a
// sixty-second fill cost one frame's work rather than sixty seconds of it. The
// audio backend needs nothing of the sort — a silence frame is committed rather
// than encoded — and is cached beside it anyway, because what the cache holds is
// a prepared answer to "can this track be filled, and how", which the audio side
// also pays a parse for.
type Generator struct {
	opts Options

	mu       sync.Mutex
	backends map[string]backend
}

// New returns a generator that renders o's appearance.
func New(o Options) *Generator {
	return &Generator{opts: o, backends: map[string]backend{}}
}

// Supports implements api.SlateGenerator.
//
// It is answered by preparing the backend rather than by matching the codec
// alone, because "AVC" is not the whole question: an interlaced stream, a 10-bit
// one, or a segment duration that holds a fractional number of frames is a
// target this generator cannot fill even though its codec is one it knows.
// Preparing costs a parse and some arithmetic, never an encode, and the prepared
// backend is kept — so the Supports call a Configuration makes when it opens is
// also the work its first outage would otherwise have done.
func (g *Generator) Supports(target api.SlateTarget) bool {
	_, err := g.backendFor(target)
	return err == nil
}

// Generate implements api.SlateGenerator.
func (g *Generator) Generate(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error) {
	if span.Segments <= 0 {
		// Nothing to fill is not a failure: a caller that has just decided no
		// segments are missing should not have to special-case the call.
		return nil, nil
	}

	backend, err := g.backendFor(target)
	if err != nil {
		return nil, err
	}
	return backend.units(target, span)
}

// backendFor returns the prepared backend for a target, preparing it on first
// sight. Every refusal wraps api.ErrUnsupportedCodec so that a caller has one
// categorical test for "nothing here can fill this", and still reads a sentence
// saying which part of the target was the problem.
func (g *Generator) backendFor(target api.SlateTarget) (backend, error) {
	key := fingerprint(target)

	g.mu.Lock()
	defer g.mu.Unlock()

	if prepared, ok := g.backends[key]; ok {
		return prepared, nil
	}

	prepared, err := g.prepare(target)
	if err != nil {
		return nil, err
	}

	if len(g.backends) >= maxBackends {
		clear(g.backends)
	}
	g.backends[key] = prepared
	return prepared, nil
}

// prepare is the codec dispatch: one arm per backend, and a refusal by name for
// everything else.
//
// The two arms are peers rather than a video path with an audio special case,
// because AD-5 makes the fill decisions per track: a channel whose video is live
// and whose audio is filled asks only this second arm, and one that has lost
// both asks each of them once.
func (g *Generator) prepare(target api.SlateTarget) (backend, error) {
	switch target.ParamSets.Codec {
	case api.CodecAVC:
		return prepareAVC(g.opts, target)
	case api.CodecAAC:
		// Appearance is video's vocabulary, so Options does not reach here:
		// there is nothing to author about silence, and a filler-block field
		// that changed what a muted track sounds like would be a setting an
		// operator could get wrong.
		return prepareAAC(target)
	default:
		// HEVC and AV1 are detected, named and refused rather than approximated.
		// M3 puts hi265 and hiav1 behind api.SlateGenerator (GEN-2, GEN-9), and
		// a deployment that needs one before then falls back to the subprocess
		// backend (TRANS-2) — both of which are a new arm here and no change
		// anywhere else. So are AC-3 and E-AC-3, which the demux already
		// detects and the packager already muxes.
		return nil, fmt.Errorf("slate: %s has no slate backend yet: %w",
			target.ParamSets.Codec, api.ErrUnsupportedCodec)
	}
}

// fingerprint is the cache key: everything about a target that changes a byte of
// output. It is the parameter-set records themselves rather than a ConfigID
// because the bytes are a function of the records, and a key that stood in for
// them would be an alias that can go stale — a synthesised cold-start
// Configuration and the real one that replaces it are two different pictures
// under one number if the number is what you key on.
func fingerprint(target api.SlateTarget) string {
	var key strings.Builder
	key.WriteString(string(target.ParamSets.Codec))
	key.WriteByte('|')
	key.WriteString(string(target.Track))
	key.WriteByte('|')
	key.WriteString(strconv.FormatInt(target.Timescale, 10))
	key.WriteByte('|')
	key.WriteString(strconv.FormatInt(target.Grid.SegmentDuration, 10))
	key.WriteByte('|')
	key.WriteString(strconv.FormatInt(target.Grid.Timescale, 10))
	key.WriteByte('|')
	key.WriteString(strconv.FormatInt(target.Grid.FrameRate.Num, 10))
	key.WriteByte('/')
	key.WriteString(strconv.FormatInt(target.Grid.FrameRate.Den, 10))
	for _, record := range target.ParamSets.Records {
		// The length is written too: two records concatenated must not key the
		// same as one record that happens to be their concatenation.
		key.WriteByte('|')
		key.WriteString(strconv.Itoa(len(record)))
		key.WriteByte(':')
		key.Write(record)
	}
	return key.String()
}
