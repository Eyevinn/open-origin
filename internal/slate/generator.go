package slate

import (
	"fmt"
	"log/slog"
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

	// Logger is where the one thing this package has to say goes: an HEVC
	// Configuration whose appearance had to be degraded to flat grey because the
	// live parameter sets describe a picture hi265's pattern encoder cannot draw
	// (AD-3, hevc.go's patternRefusal). It is the only field here that is not an
	// operator's authored appearance, and it is a pointer with a nil meaning
	// rather than a value for that reason.
	//
	// Nil discards, which is what every test that is not about that line wants.
	// Nil and not slog.Default(): nothing under internal/ calls slog.Default —
	// the node has one logger and hands it down (internal/hub's Logger).
	Logger *slog.Logger

	// Targets is how many tracks one Configuration of the channel fills: its
	// declared tracks plus one derived I-frame track per video rendition, 2V+A.
	// It sizes the frame cache (see backends). Zero is read as one.
	Targets int
}

// log is the logger, defaulted to one that discards. A backend calls this rather
// than reading the field, so a caller that passed nothing does not have to be
// checked for at every line that might be written.
func (o Options) log() *slog.Logger {
	if o.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return o.Logger
}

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
// handed back for every segment that repeats them. With the overlay off that
// makes a sixty-second fill cost one frame's work. The P-skips are encoded once
// per Configuration; the IDR carries the clock, so with it on (the default) a
// fill pays one IDR encode per segment, because on a grid of a second or more
// each segment shows a new second: 11.6 ms for AVC 720p (Apple M3 Pro) and
// 27 ms for AVC 1080p (x264, measured live) per track for the whole outage. The
// live fill then never meets its own text again, so the two-entry idrCache
// serves reads: a repeated read of one position, or a read beside the live
// fill, reuses an encode. A real HEVC feed is degraded to flat grey, ignores
// the clock and costs about 9 µs; a cold-started one on synthesised 16-CTU sets
// draws the clock and costs 113 ms per segment at 1080p and 442 ms at 2160p.
// The audio backend needs nothing of the sort — a silence frame is committed rather
// than encoded — and is cached beside it anyway, because what the cache holds is
// a prepared answer to "can this track be filled, and how", which the audio side
// also pays a parse for.
type Generator struct {
	opts Options

	mu sync.Mutex
	// backends is the frame cache, bounded at limit, and an overflow evicts
	// the entry used least recently rather than the whole map (#569).
	//
	// The working set is a channel's fill targets, not one entry: one generator
	// serves the whole channel (internal/channel's Slates), a whole-input
	// outage fills every rendition at once, and the origin regenerates past
	// filler — I-frame tracks included — through the same instance. That is
	// Options.Targets, 2V+A, and twice that while a reconfiguration's retired
	// Configuration is still regenerated beside the live one, so limit is
	// 2·Targets. It was a fixed 64 (#667), and nothing caps a ladder at the
	// size 64 was chosen for: a working set that cycles through more entries
	// than an LRU holds misses on every call, a re-parse and a re-encoded
	// P-skip run per track per segment under mu.
	//
	// The cache is a convenience and never a correctness requirement — a miss
	// costs one prepare — so the eviction scan is linear over at most limit
	// entries, paid only on a miss, which already costs a prepare.
	backends map[string]*cached
	limit    int
	// uses is the cache's clock: it advances on every lookup, and an entry's
	// used is the reading at its last one.
	uses uint64
	// prepares counts the backends prepared, which is what the cache saves;
	// the tests read it.
	prepares int
}

// idrCache is a backend's IDRs, two of them keyed by overlay text and evicted
// least recently used: the backend cannot tell a live fill from a read, so
// "the live fill's text and the one a read last drew" is whichever two were
// asked for last. The caller holds its own lock.
type idrCache struct {
	text    [2]string
	idr     [2][]byte
	recent  int
	encodes int // IDRs encoded, which is what the cache saves; the tests read it
}

// get returns the IDR for text, encoding it on a miss in the older slot.
func (c *idrCache) get(text string, encode func() ([]byte, error)) ([]byte, error) {
	for i := range c.idr {
		if c.idr[i] != nil && c.text[i] == text {
			c.recent = i
			return c.idr[i], nil
		}
	}
	encoded, err := encode()
	if err != nil {
		return nil, err
	}
	c.encodes++
	c.recent = 1 - c.recent
	c.text[c.recent], c.idr[c.recent] = text, encoded
	return encoded, nil
}

// cached is one prepared backend and when the cache last handed it out.
type cached struct {
	backend backend
	used    uint64
}

// New returns a generator that renders o's appearance.
func New(o Options) *Generator {
	return &Generator{opts: o, backends: map[string]*cached{}, limit: 2 * max(o.Targets, 1)}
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
	if err != nil {
		// The refusal sentence exists only here. api.SlateGenerator answers a
		// bool, so the caller that asked has nothing to say beyond "no filler",
		// and the operator sees a DEGRADED track and a run of EXT-X-GAP with
		// nothing naming the cause -- which for the common HEVC case is one bit
		// in one picture parameter set, and is fixable at the encoder (#111).
		//
		// A Configuration asks once per track when it opens, so this is one
		// line per track per reconfiguration and not one per position.
		g.opts.log().Warn("slate: no filler for this track",
			"track", target.Track, "codec", target.ParamSets.Codec, "error", err)
	}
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

	g.uses++
	if hit, ok := g.backends[key]; ok {
		hit.used = g.uses
		return hit.backend, nil
	}

	g.prepares++
	prepared, err := g.prepare(target)
	if err != nil {
		return nil, err
	}

	if len(g.backends) >= g.limit {
		oldest := ""
		for candidate, entry := range g.backends {
			if oldest == "" || entry.used < g.backends[oldest].used {
				oldest = candidate
			}
		}
		delete(g.backends, oldest)
	}
	g.backends[key] = &cached{backend: prepared, used: g.uses}
	return prepared, nil
}

// prepare is the codec dispatch: one arm per backend, and a refusal by name for
// everything else.
//
// The arms are peers rather than a video path with audio special cases, because
// AD-5 makes the fill decisions per track: a channel whose video is live and
// whose audio is filled asks only an audio arm, and one that has lost both asks
// each of them once.
//
// The two audio arms are no longer symmetric, and the asymmetry is the
// interesting thing about this switch now. prepareAAC says yes to any AAC-LC
// track whose channel count it holds a frame for; prepareDolby says yes only
// when the live dac3 or dec3 record matches a committed frame on fscod, acmod,
// lfeon, bsid and the rate code, because a Dolby silence frame of the wrong
// bit_rate_code is a different *byte length* — and a trun that says otherwise is
// a decoder error rather than quiet silence.
func (g *Generator) prepare(target api.SlateTarget) (backend, error) {
	switch target.ParamSets.Codec {
	case api.CodecAVC:
		return prepareAVC(g.opts, target)
	case api.CodecHEVC:
		return prepareHEVC(g.opts, target)
	case api.CodecAAC:
		// Appearance is video's vocabulary, so Options does not reach here:
		// there is nothing to author about silence, and a filler-block field
		// that changed what a muted track sounds like would be a setting an
		// operator could get wrong.
		return prepareAAC(target)
	case api.CodecAC3, api.CodecEAC3:
		return prepareDolby(target)
	default:
		// Two codecs reach here, and both are detected, named and refused rather
		// than approximated. AV1 waits on hiav1, which still has no tagged
		// release (GEN-9, docs/internal/reuse-risks.md); AC-4 is detect-and-alarm
		// this milestone by decision rather than by omission, with no encoder on
		// any build host and no capture obtainable to hold a backend to. Either
		// one is a new arm above and no change anywhere else. Nothing stands in
		// for either meanwhile: the ffmpeg subprocess backend (TRANS-2) that was
		// to be the fallback was deferred past M3 with AV1 slate, so it is not
		// built (docs/runbook.md, "Transcode subprocess crash-loop"), and a
		// track in either codec is not filled.
		//
		// What does *not* reach here is a stream one of the arms above knows the
		// codec of and cannot fill: an interlaced ladder, a picture whose
		// segment holds a fractional number of frames, an HEVC stream with
		// weighted prediction on, a Dolby record no committed frame matches.
		// Each of those is refused inside its own backend, by a sentence naming
		// the field rather than the codec, and every one of them wraps the same
		// sentinel — so a caller has one categorical test for "nothing here can
		// fill this" and still reads which part of the target was the problem.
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
