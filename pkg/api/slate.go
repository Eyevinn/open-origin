package api

import (
	"errors"
	"time"
)

// ErrUnsupportedCodec reports that no slate can be generated for a track,
// because the codec the Configuration is packaged in has no backend behind this
// seam yet.
//
// It is a sentinel rather than a formatted error because the caller's response
// is categorical: a channel whose video codec has no slate backend does not fill
// that track at all, and the honest thing to do is hold the last frame and alarm
// (GEN-7, TRANS-2) rather than retry. internal/slate has backends for AVC and
// HEVC, so AV1 arrives here; a backend added behind this same seam makes the
// sentinel unreachable for its codec without any caller changing.
//
// A generator returns it from Generate exactly when Supports would have returned
// false, so a caller that skipped the Supports call still gets a refusal it can
// match on rather than a panic.
var ErrUnsupportedCodec = errors.New("api: no slate generator supports this codec")

// SlateTarget is the Configuration a slate has to match, for one track of it:
// the parameter sets the frames must decode under, the grid they sit on, and the
// timescale their timestamps are counted in.
//
// It is per-track rather than per-Configuration because a Configuration has
// several tracks and they do not share a codec. An AVC video track and an AAC
// audio track are filled by different backends (GEN-1 and GEN-3), and a channel
// whose video is AVC and whose audio is something nothing generates has no
// single true answer to "is this Configuration supported" — but it has one per
// track, which is also the granularity the loss detector decides at (GEN-7's
// partial loss: fill the track that is missing, leave the one that is not).
//
// ParamSets is the load-bearing field, and it carries the *live* records rather
// than a description of them. That is what makes GEN-4's seamless switchover a
// property of the design instead of a feature: the generated units carry these
// same records back out, so the init segment a slate-only span produces is the
// one the live media produced, byte for byte, and a player crossing
// live→filler→live is never handed a second init. A generator that invented its
// own parameter sets would be correct in isolation and wrong at the boundary.
// Only cold start has no live records to match (GEN-5), and there the caller
// synthesises a Configuration first and hands it here like any other.
//
// What is deliberately absent is appearance — bars or a solid colour, which
// colour, how large the text is. That is operator-authored ChannelConfig
// (ADR-0011), it belongs to the backend that renders it, and putting it in a
// frozen contract would freeze one generator's vocabulary of pictures into the
// surface every other generator has to speak.
//
// Stability: frozen
//
// Designed against: GEN-1 (slate matching the live SPS/PPS), GEN-2 and GEN-9
// (the HEVC and AV1 backends select on the same records without a signature
// change), GEN-4 (slate and live share one init because the records travel
// through unchanged), GEN-5 (cold start hands synthesised records here), GEN-7
// (fill decisions are per track), MEDIA-1 (the one normalized media model),
// TIME-1 (the grid the frames are laid on), TRANS-2 (the subprocess fallback
// implements the same seam from the same facts).
type SlateTarget struct {
	// Track names the track being filled. It is stamped on every unit the
	// generator returns, because the sink accepts units, not tracks.
	Track TrackID

	// Timescale is the track's media timescale — the Configuration's 240000 for
	// video, 48000 for audio (TIME-2). It is stated rather than taken from Grid
	// because the grid counts in the video timescale and an audio track does
	// not.
	Timescale int64

	// Grid is the wall-clock grid the frames are laid on: the segment duration
	// and the exact frame rate a generator needs to know how many frames a
	// segment holds and where each one starts.
	Grid GridConfig

	// ParamSets are the codec identity and the raw records the live init was
	// built from. A generator selects its backend on the codec and encodes
	// against the records; it returns them on the unit that opens the span, so
	// what reaches the packager is what the live media would have carried.
	ParamSets ParamSets
}

// SlateSpan is what to fill: a run of grid segments, and the one value the
// picture is allowed to vary with.
//
// The span is stated in segment numbers because the grid position is the
// storage key and the MoQ group ID as well as the time (TIME-1), so a caller
// that has decided which segments are missing has already said everything the
// generator needs; converting that decision to a time range and back would be
// two chances to disagree about a boundary.
//
// Elapsed is the whole of the reason this type exists. GEN-1's overlay reads
// "No input HH:MM:SS", and a generator that computed those digits from its own
// clock would make slate a function of when it ran — which breaks ARC-3's
// regenerability (a catch-up view rendering the same span next week must produce
// the same bytes) and HA-4's byte-identity (two nodes filling the same segment
// must not disagree by the millisecond that separated their clock reads). So the
// elapsed time is an argument, the generator holds no clock, and that slate is a
// pure function is enforced by there being nothing else to read.
//
// Stability: frozen
//
// Designed against: GEN-1 (the "No input HH:MM:SS" overlay), GEN-4 (the filled
// segments continue the live numbering rather than starting their own), ARC-3
// (a filler span is regenerated on read rather than archived, so it must
// regenerate identically), ARC-2 (nothing durable stores these bytes), HA-4
// (two nodes filling the same segment produce the same bytes), TIME-1 (segment
// numbers are grid positions).
type SlateSpan struct {
	// FirstSegment is the first grid segment number to fill.
	FirstSegment int64

	// Segments is how many consecutive segments to fill, starting at
	// FirstSegment. Zero produces no units and is not an error: a caller that
	// has nothing to fill should not have to special-case the call.
	Segments int64

	// Elapsed is how long the input has been gone, which is what the overlay
	// clock renders. It is a value the caller computed from its own injected
	// clock (NFR-5), never something the generator reads, and the same value
	// over the same target always produces the same bytes.
	Elapsed time.Duration
}

// SlateGenerator is the filler seam: it turns a Configuration and a run of empty
// grid segments into the media units that fill them.
//
// The return type is the point. Filler enters the pipeline as MediaUnits at the
// same place live media does, so segment numbering, tfdt, init sharing,
// chunking, spill and both manifest views are inherited rather than
// re-implemented under a second code path — the sink cannot tell a filled
// segment from a live one except by having asked for it. The rejected
// alternative was a generator that produced finished segments, which would have
// doubled every conformance surface in the packager for no gain.
//
// An implementation is a pure function of its arguments and its own
// construction-time appearance options. It reads no clock, does no I/O, and
// takes no context: there is nothing here to cancel, and a context parameter on
// a call that cannot block is a promise the seam cannot keep. Two calls with
// equal arguments return byte-identical payloads, in this process and in any
// other, which is what lets a filler span be regenerated on read (ARC-3) instead
// of stored (ARC-2), and what lets a golden test hold the whole property down.
//
// Payloads are read-only. A generator is expected to encode each distinct frame
// once per Configuration and hand the same bytes back for every segment that
// repeats it — that is what keeps a sixty-second fill from being a
// sixty-second encode — so a caller that wrote into a returned payload would be
// editing every other unit that shares it.
//
// Stability: frozen
//
// Designed against: GEN-1 (the hi264 AVC backend), GEN-2 and GEN-9 (hi265 and
// hiav1 join behind the same two methods), GEN-3 (silent AAC is a generator
// like any other), GEN-4 (filler and live share one init and one numbering),
// GEN-5 (cold start fills before any input has arrived), GEN-7 (the loss
// detector decides when to call this and for which tracks), TRANS-2 (the
// ffmpeg-subprocess fallback is an implementation of this, not a second path),
// MEDIA-1 (filler is the same normalized unit as live media), ARC-3
// (regenerability rests on this being a pure function).
type SlateGenerator interface {
	// Supports reports whether this generator can fill the target's track. It
	// is answered from the codec and the parameter sets alone, so a caller can
	// ask once when a Configuration opens rather than once per outage.
	Supports(target SlateTarget) bool

	// Generate returns the units that fill the span, in presentation order,
	// with the target's parameter sets on the first unit so the span is
	// self-describing the way live media is.
	//
	// It returns ErrUnsupportedCodec when Supports would have said no.
	Generate(target SlateTarget, span SlateSpan) ([]MediaUnit, error)
}
