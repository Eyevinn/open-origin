package api

import "time"

// OutputWriter and SegmentStore have near-identical write verbs, so the split
// between them is by concern rather than by method: the writer decides protocol
// shape, the store decides where bytes live. The writer is composed over the
// store; the packager talks only to the writer.
//
// ADR-0004's two boundary kinds land on opposite sides of that line, which is
// the clearest test that it is cut in the right place. A new Interval — an
// anchor break, a deliberate key rotation — is StartInterval on the writer: same
// grid, same storage namespace, a rendering decision. A new Configuration
// changes the configID and therefore the store's key namespace: a storage
// decision the writer surfaces but does not own, and one that ends its session.
//
// Rejected: making the packager write the store directly with OutputWriter as a
// read-side view only. It matches ARC-4's stateless-view signature, but deletes
// BeginSegment and StartInterval from the write path, leaving protocol boundary
// decisions with no home.

// Protocol names a delivery protocol. It is a string because it appears in
// configuration, in metrics labels, and in the renderer registry's key, and a
// number in those places needs a translation table in every consumer.
//
// Stability: frozen
//
// Designed against: OUT-1 (DASH and HLS from one packaging), OUT-4 (the writer
// abstracts DASH, HLS and later MoQ), ARC-4 (a stateless view renders a named
// protocol), MOQ-1 (a third protocol joins the set without a signature change).
type Protocol string

// The protocols open-origin renders.
const (
	ProtocolDASH Protocol = "dash"
	ProtocolHLS  Protocol = "hls"
)

// IntervalBoundary is what the packager tells the writer when a new Interval
// begins: the new Interval's identity and anchor, and why the previous one
// ended.
//
// The type is named for the span it bounds — CONTEXT.md's Interval — and not
// for any protocol's rendering of it, because the rendering is the writer's
// decision to make per protocol: a boundary may become a DASH Period, an HLS
// discontinuity tag, or nothing visible at all. PKG-14 keeps ad breaks on the
// single-period grid, DRM-6's key rotation does produce a period in DASH, and
// this build's DASH documents mint their Periods at Configuration boundaries —
// which is exactly why the signal cannot be named after one protocol's answer.
//
// Stability: frozen
//
// Designed against: OUT-4 (period/discontinuity boundary signalling on the
// writer), AD-3 (SCTE-35 signalled on the single-period grid), AD-10
// (multi-period SSAI fallback is the one case that does split the timeline),
// AD-12 (programme boundaries and blackout), DRM-6 (key rotation emits a period
// change and a per-period PSSH), TIME-8 (a re-anchor is a boundary with a new
// anchor), MEDIA-4 (the Interval model this signals).
type IntervalBoundary struct {
	// IntervalID is the Interval beginning at this boundary.
	IntervalID IntervalID

	// Anchor is the new Interval's PTS-to-grid map.
	Anchor TimingAnchor

	// Drift is the new Interval's IntervalOpened.Drift.
	Drift *int64

	// Reason is why the previous Interval ended.
	Reason IntervalReason

	// At is the wall-clock instant of the boundary: where one Interval stops and
	// the next starts.
	At time.Time
}

// OutputWriter is the protocol-facing write seam: it decides segment and period
// shape, delegates byte placement to SegmentStore, and appends the boundary
// events the timeline is regenerated from — because it is the component that
// knows a boundary happened.
//
// One writer serves every protocol. Manifest takes the protocol as an argument
// rather than the constructor taking it, because DASH and HLS are two views of
// one packaging (OUT-1): a writer per protocol would mean two writers deciding
// segment boundaries for one channel, and nothing keeping their decisions equal.
//
// Stability: frozen
//
// Designed against: OUT-4 (WriteInit, chunk-append plus segment-complete,
// partial-readable, period/discontinuity boundaries, segment removal, Manifest —
// the full downstream set, so M0 does not freeze a happy-path interface), OUT-3
// (chunked transfer of an in-progress segment needs chunk granularity here),
// AD-3/AD-10/AD-12 (ad-break and programme boundaries), DRM-6 (key-rotation period
// change), PKG-7 (several renditions grouped under one grid and one writer),
// ARC-3 (the writer appends the boundary events), OUT-6 (view time is the nowMS
// argument, never a clock the writer reads).
type OutputWriter interface {
	// WriteInit stores a track's init segment under a version.
	WriteInit(track TrackID, version int, data []byte) error

	// BeginSegment opens a segment for appending. The returned writer owns that
	// segment until it is completed.
	BeginSegment(track TrackID, seg int64) (SegmentWriter, error)

	// StartInterval signals a new Interval: the writer closes the open one on the
	// timeline, opens the new one, and decides what each protocol renders.
	StartInterval(boundary IntervalBoundary) error

	// RemoveSegment drops a segment from what the manifests list and from the
	// store.
	RemoveSegment(track TrackID, seg int64) error

	// Manifest renders the channel's manifest for one protocol at one view
	// instant. nowMS is the caller's view time (OUT-6) — a handler's ?nowMS or
	// its own clock reading. The writer never reads a clock to answer this: that
	// is what keeps a request from being able to move a channel's grid (NFR-5).
	Manifest(protocol Protocol, nowMS int64) (body []byte, contentType string, err error)

	// Close releases the writer's fenced store session and timeline appender.
	// The writer owns both from construction, so it is the only thing that can
	// release them — and a demotion (ErrStaleTerm) is a reason to close, not a
	// reason to retry.
	Close() error
}

// SegmentWriter is one segment being written. It exists as a type rather than as
// chunk methods on OutputWriter so that "this segment is open, and these bytes
// belong to it" is a value the packager holds rather than an invariant it
// maintains across calls.
//
// Stability: frozen
//
// Designed against: OUT-4 (chunk-append plus an explicit segment-complete
// signal), OUT-3 (LL chunked transfer publishes each chunk as it lands), OUT-7
// (single writer per segment; readers see monotonically growing byte ranges,
// never torn), PKG-9 (CMAF chunk cadence within a segment), PKG-10 (the chunk is
// the low-latency publication unit).
type SegmentWriter interface {
	// Append adds a chunk, which becomes readable immediately (OUT-7).
	//
	// The writer does not keep chunk once Append returns, so the caller may
	// encode the next chunk into the same buffer.
	Append(chunk []byte) error

	// Complete says the segment is whole. Appending after it is a replay, and is
	// accepted only if the bytes match.
	Complete() error
}
