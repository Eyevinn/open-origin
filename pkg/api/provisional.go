package api

import (
	"context"
	"image/color"
	"time"
)

// These are the seams whose real consumers arrive milestones from now: OCR in
// Milestone 6, keys in Milestone 4, ads in Milestone 5, transcode in Milestone
// 9, slate and thumbnails in Milestone 2. They ship here rather than later
// because downstream code needs something to name and because the corpus
// already fixed their rough shape — but they ship marked, because freezing a
// seam against a consumer that does not exist yet is fake certainty, and fake
// certainty devalues the four freezes that are real.
//
// "Provisional" is a specific promise, not a hedge: the type is visible,
// compilable, and referenceable, and changing it is planned work in a named
// milestone rather than a broken promise. Nobody has to guess which of the two
// postures a type is under, which is the whole point of the marker.
//
// One thing is not provisional even here. Every signature exchanges bytes,
// stdlib values, and this package's own types — no third-party struct, no
// subprocess handle, no C-backed value. The interfaces most likely to be
// implemented over a subprocess (OCR, transcode) are exactly the ones where a
// leaked library type would put someone else's release cadence in our public
// surface (NFR-10).

// SubBitmap is one DVB-subtitle bitmap handed to an OCR engine: a paletted image
// and the presentation time it belongs to. It is raw pixels rather than an
// encoded image because the engine's preprocessing — crop-to-text, invert to
// black-on-white, colour reduction — works on pixels, and because an encode/
// decode round trip on the way to a subprocess is loss for nothing.
//
// Stability: provisional
//
// Refactor budget: Milestone 6 — the preprocessing split between fluxpackr and
// the engine is unsettled until a real engine exists (SUB-6), and it decides
// whether this carries pixels, a PNG, or a file path to a shared tmpfs.
type SubBitmap struct {
	// Width and Height are the bitmap's dimensions in pixels.
	Width, Height int

	// Pixels are palette indices, row-major, Width*Height bytes.
	Pixels []byte

	// Palette maps each index to a colour. DVB subtitles are paletted with
	// transparency, which the OCR preprocessing flattens.
	Palette color.Palette

	// PTS is the cue's presentation time, so the recognized text can be placed
	// on the canonical cue model's timeline (SUB-2).
	PTS int64

	// Region is where on the video canvas the bitmap sits, in pixels.
	Region [4]int
}

// OCRResult is what an engine recognized: the text, a confidence the caller may
// threshold on, and the language it believes it read.
//
// Stability: provisional
//
// Refactor budget: Milestone 6 — per-line geometry and per-word confidence may
// be needed for styling and for the bitmap-hash cache's invalidation rules
// (SUB-6, SUB-2); a real engine's output decides.
type OCRResult struct {
	// Text is the recognized text, newline-separated per line.
	Text string

	// Confidence is the engine's own score in [0,1]. It is advisory: SUB-6's
	// fail-soft rule is to emit an empty or last cue and alarm, never to drop the
	// track.
	Confidence float64

	// Lang is the language the engine reports, which may differ from the hint.
	Lang string
}

// OCREngine turns a subtitle bitmap into text. Every implementation runs behind
// a process boundary — Tesseract via subprocess, a cloud API, a future ML model
// — because the plausible engines are cgo, network, or both, and a supervised
// subprocess that dies must degrade the subtitle track rather than the channel
// (OPS-2).
//
// Stability: provisional
//
// Refactor budget: Milestone 6 — the batching and caching shape (SUB-6 caches by
// bitmap hash) and whether recognition is per-bitmap or per-cue-group are
// unsettled until a real engine is wired; the process-boundary decision is not.
type OCREngine interface {
	// Name identifies the engine in logs, metrics, and the config that selected
	// it.
	Name() string

	// Recognize reads one bitmap. hintLang is the language the stream claims, and
	// an engine may disagree.
	Recognize(ctx context.Context, bitmap SubBitmap, hintLang string) (OCRResult, error)
}

// EncryptionScheme names a Common Encryption scheme — cbcs or cenc.
//
// Stability: provisional
//
// Refactor budget: Milestone 4 — it may become a richer descriptor once CPIX
// drives per-track scheme selection and the FairPlay-cbcs-on-HLS constraint is
// enforced in code (DRM-1, DRM-2, DRM-8).
type EncryptionScheme string

// The Common Encryption schemes fluxpackr signals.
const (
	// SchemeCBCS is AES-CBC with pattern encryption — the scheme FairPlay
	// requires on HLS and the default for a unified DASH+HLS set (DRM-1).
	SchemeCBCS EncryptionScheme = "cbcs"

	// SchemeCENC is AES-CTR full-sample encryption.
	SchemeCENC EncryptionScheme = "cenc"
)

// KeyMaterial is one key period's secrets and the signalling derived from them.
// It is memory-only by contract: DRM-10 forbids persisting any of it to the
// ring, the spill directory, the segment store, or a thumbnail, and it is
// zeroized on channel teardown.
//
// Stability: provisional
//
// Refactor budget: Milestone 4 — CPIX returns per-track keys and multi-DRM PSSH
// sets, so this likely becomes per-track rather than per-period (DRM-4, DRM-7);
// what will not change is that the timeline records the KID and never this
// (DRM-13).
type KeyMaterial struct {
	// KID identifies the key. It is the only part of this struct that may be
	// written to the timeline (DRM-13).
	KID KeyID

	// Key is the content key. It never leaves memory.
	Key []byte

	// IVSeed seeds the deterministic IV derivation two nodes must agree on to
	// produce byte-identical encrypted output (DRM-9, HA-4).
	IVSeed []byte

	// PSSH are the per-system initialization boxes to signal, already built.
	PSSH [][]byte

	// Scheme is the Common Encryption scheme the key is used under.
	Scheme EncryptionScheme
}

// KeyProvider supplies key material for a channel's key period. CPIX/SPEKE,
// static keys, and Clear Key are the three implementations the DRM milestone
// plans for, and the interface is deliberately a pull rather than a push: the
// packager asks when it opens a key period, so a fetch failure is a
// fail-closed decision at a known point rather than a race against a
// background refresh (DRM-10).
//
// Stability: provisional
//
// Refactor budget: Milestone 4 — key rotation with clear-lead (DRM-6, Milestone
// 7) may require a pre-fetch method, and CPIX's per-track model may replace the
// per-interval argument. The fail-closed semantics will not move.
type KeyProvider interface {
	// Keys returns the material for one channel's key period. An error means the
	// channel must not serve cleartext (DRM-10).
	Keys(ctx context.Context, channel ChannelID, period IntervalID) (KeyMaterial, error)
}

// AdRequest is one ad-decision call: which channel, which cue, and the session
// and trace identity the response has to be attributable to.
//
// Stability: provisional
//
// Refactor budget: Milestone 5 — the session and targeting fields depend on the
// SGAI session model and on NFR-12's retention/PII rules, neither of which is
// settled (AD-6, AD-7, MON-13).
type AdRequest struct {
	// Channel is the channel the break is on.
	Channel ChannelID

	// Cue is the SCTE-35 message that signalled the break, unparsed — the same
	// bytes Scte35Cue carries on the timeline.
	Cue []byte

	// At and Duration are the break's placement and length.
	At       time.Time
	Duration time.Duration

	// SessionID is the delivery session the decision is for, and TraceID
	// correlates it across the ad server boundary (MON-13).
	SessionID string
	TraceID   string
}

// AdCreative is one resolved creative: where its media is and how long it runs.
//
// Stability: provisional
//
// Refactor budget: Milestone 5 — creative normalization (Milestone 7) decides
// whether this names a source URI or an already-conditioned rendition set
// (AD-8, AD-9).
type AdCreative struct {
	// ID is the creative's identity, for beacons and for deduplication.
	ID string

	// URI is where its media lives.
	URI string

	// Duration is how long it runs.
	Duration time.Duration

	// Beacons are the tracking URLs to fire, keyed by event name.
	Beacons map[string][]string
}

// AdResponse is a break filled: the creatives in play order, and how long they
// actually cover.
//
// Stability: provisional
//
// Refactor budget: Milestone 5 — pod steering and the underfill policy (slate
// versus early return to content) decide what an unfilled break looks like here
// (AD-4, AD-11).
type AdResponse struct {
	// Creatives are the pod's creatives, in play order.
	Creatives []AdCreative

	// Filled is the duration the creatives cover, which may be less than the
	// break.
	Filled time.Duration
}

// AdProvider resolves a break into creatives. VAST/VMAP over HTTP is the
// expected implementation, and the interface is per-break rather than
// per-session because SGAI decisions are made at the break, not at the request
// (AD-3, PKG-14).
//
// Stability: provisional
//
// Refactor budget: Milestone 5 — the caching and pre-fetch shape depends on the
// ad server's latency budget, and per-session personalization may push the
// session identity out of the request and into the implementation (AD-6, AD-7).
type AdProvider interface {
	// Resolve fills one break. An error is a break that must be handled by the
	// underfill policy rather than by failing the channel.
	Resolve(ctx context.Context, request AdRequest) (AdResponse, error)
}

// TranscodeCaps describes what a transcode backend can do, so the ladder builder
// can route around a backend that cannot take a stream rather than discovering
// it mid-channel.
//
// Stability: provisional
//
// Refactor budget: Milestone 9 — the capability vocabulary is guesswork until a
// real backend reports one (TRANS-1, TRANS-2).
type TranscodeCaps struct {
	// Inputs and Outputs are the codecs the backend accepts and emits.
	Inputs, Outputs []CodecID

	// Passthrough reports whether the backend can forward units untouched, which
	// is the default implementation's whole behaviour.
	Passthrough bool

	// Hardware reports whether the backend uses a hardware encoder, which
	// changes the concurrency budget rather than the output contract.
	Hardware bool
}

// Transcoder converts MediaUnits. The default implementation is passthrough, and
// packager-side ABR (PKG-7) does not use this at all — it packages renditions
// that arrive already encoded. This seam exists for transcode-generated ladders
// and for the slate fallback path.
//
// Stability: provisional
//
// Refactor budget: Milestone 9 — the byte/raw-frame boundary for subprocess
// backends is unresolved until a real backend exists (TRANS-1), and it decides
// whether a MediaUnit channel is the right currency at all or whether the seam
// moves to frames.
type Transcoder interface {
	// Process consumes units and produces converted ones. It owns and closes the
	// channel it returns, and closes it when in closes or ctx is done.
	Process(ctx context.Context, in <-chan MediaUnit) (<-chan MediaUnit, error)

	// Capabilities describes what this backend can do.
	Capabilities() TranscodeCaps
}

// SlatePattern is what a slate frame shows.
//
// Stability: provisional
//
// Refactor budget: Milestone 2 — the pattern set is whatever the generators can
// actually produce; hiav1 adds SMPTE bars, hi264 and hi265 lead with flat colour
// (GEN-1, GEN-9, ADR-0014).
type SlatePattern string

// The slate patterns the generators produce.
const (
	// SlateFlat is a flat colour field — the cheapest frame to generate and the
	// smallest to encode.
	SlateFlat SlatePattern = "flat"

	// SlateBars is a SMPTE colour-bar field.
	SlateBars SlatePattern = "bars"
)

// SlateContent is what a filler span shows: a pattern, optional text, and
// optionally a running clock so an operator can see that the filler is live
// rather than frozen.
//
// Stability: provisional
//
// Refactor budget: Milestone 2 — branding requirements (a station logo, or
// per-channel imagery) will decide whether this stays a description or becomes
// a reference to an asset (GEN-3, GEN-4).
type SlateContent struct {
	// Pattern is the background.
	Pattern SlatePattern

	// Text is overlaid on it, empty for none.
	Text string

	// ShowClock overlays the wall-clock time of each generated frame.
	ShowClock bool
}

// SlateGenerator produces filler frames that match a Configuration's parameter
// sets, so live content and slate share one init segment and a switchover needs
// no new Configuration (GEN-1). hi264, hi265 and hiav1 are the in-process
// implementations; Supports reporting false is the routing decision that sends a
// channel to the ffmpeg-subprocess fallback instead (TRANS-2).
//
// Stability: provisional
//
// Refactor budget: Milestone 2 — the grid-position/count argument shape assumes
// video; audio silence generation (GEN-5) may or may not belong behind the same
// seam, and Milestone 3's HDR and AV1 work (GEN-9, ADR-0014) will test whether
// ParamSets is enough to describe what a generator must match.
type SlateGenerator interface {
	// Frames generates n frames covering grid positions [from, from+n) under the
	// given parameter sets. Generation is deterministic: the same arguments
	// produce the same bytes, which is what lets filler be regenerated on demand
	// instead of archived (ARC-2).
	Frames(grid GridConfig, sets ParamSets, content SlateContent, from int64, n int) ([]MediaUnit, error)

	// Supports reports whether this generator can match the parameter sets —
	// codec, bit depth, chroma. False routes the channel to the subprocess
	// fallback rather than to a mismatched init.
	Supports(sets ParamSets) bool
}

// ThumbnailOptions bounds a thumbnail decode. The limits are part of the
// contract because MON-4 requires the decode to run under a hard budget: it
// operates on attacker-controlled bitstreams, and a malformed IDR must not be
// able to spin or exhaust the monitor.
//
// Stability: provisional
//
// Refactor budget: Milestone 2 — the tiled-thumbnail work of Milestone 6 adds a
// grid and a cadence, which may make this two option sets rather than one
// (PKG-12).
type ThumbnailOptions struct {
	// MaxWidth and MaxHeight bound the output image.
	MaxWidth, MaxHeight int

	// Quality is the JPEG quality in [1,100].
	Quality int

	// Budget is the wall-clock ceiling for one decode. Exceeding it is a
	// skip-on-error, never a retry loop (MON-4).
	Budget time.Duration
}

// Thumbnail is one decoded preview image.
//
// Stability: provisional
//
// Refactor budget: Milestone 2 — Milestone 6's tiled image track publishes these
// as a real media track with its own init, at which point the encoded bytes may
// need to carry tile geometry (PKG-12, ADR-0010).
type Thumbnail struct {
	// JPEG is the encoded image.
	JPEG []byte

	// Width and Height are its dimensions.
	Width, Height int

	// PTS is the presentation time of the keyframe it was decoded from.
	PTS int64
}

// ThumbnailGenerator intra-decodes a keyframe into a preview image. hi264 and
// hi265 are the in-process implementations; AV1 has no in-process decoder at
// all, so an AV1 channel's thumbnails require the external avcodec subprocess
// and degrade — the channel does not — when it is unavailable (ADR-0014).
//
// Stability: provisional
//
// Refactor budget: Milestone 2 — the seam is shaped for MON-4's single preview
// image; Milestone 6's tiled thumbnails (PKG-12) generate on a cadence into a
// published track, which is a different call shape and may replace this one.
type ThumbnailGenerator interface {
	// Decode renders one keyframe. It must respect the options' budget and
	// return an error rather than retrying: a malformed bitstream is skipped, not
	// re-attempted (MON-4).
	Decode(ctx context.Context, keyframe MediaUnit, sets ParamSets, o ThumbnailOptions) (Thumbnail, error)

	// Supports reports whether this generator can decode the parameter sets.
	// False means the channel's thumbnails come from the subprocess backend or
	// not at all.
	Supports(sets ParamSets) bool
}
