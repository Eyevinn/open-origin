package api

import (
	"context"
	"time"
)

// IngestSource is the transport seam: UDP, RTP, SRT, enhanced RTMP, CMAF-Ingest
// and later MoQ all normalize into one media model behind it.
//
// The load-bearing part is Events. A source that reports only a startup error
// cannot express the things that actually happen to a live contribution feed —
// the encoder went away, it came back, someone republished over the top, the
// timeline jumped. Those are runtime facts a channel reacts to (filler
// switchover, redundancy failover, metrics), so they need a channel of their
// own rather than a return value nobody is waiting on any more.
//
// Ownership is explicit: Start creates both channels and is the only thing that
// closes them, and it closes both when it stops for any reason — a consumer that
// ranges over Events therefore terminates without needing the context.
//
// Stability: frozen
//
// Designed against: ING-8 (one media model for every transport, events channel
// not just a startup error), MEDIA-1 (the normalized unit), MEDIA-2 (runtime
// loss/reconnect/republish/discontinuity), ING-13 (input redundancy switches
// between sources on these events), ING-14 (CMAF-Ingest inherits a timeline, so
// Describe has to be able to say so).
type IngestSource interface {
	// Start begins producing media. The returned channel is closed when the
	// source stops.
	Start(ctx context.Context) (<-chan MediaUnit, error)

	// Events reports what happens to the source while it runs. It is valid
	// before Start, so a caller can subscribe without racing the first event.
	Events() <-chan SourceEvent

	// Describe reports what this source is, for /api/streams and for logs. It
	// never carries a credential (OPS-5).
	Describe() SourceInfo

	// Close stops the source and releases its transport.
	Close() error
}

// SourceEventKind is the discriminator on SourceEvent. It is a string because it
// is a wire value: it reaches logs, metrics labels, and /api/streams, and a
// number there would need a translation table in every consumer.
//
// Stability: frozen
//
// Designed against: MEDIA-2 (the runtime event taxonomy), ING-8 (the events
// channel's payload), MON-11 (channel state changes are driven by these).
type SourceEventKind string

// The event kinds M0 through M2 need. A later transport adds a kind rather than
// a field, so a consumer that switches on this value keeps compiling.
const (
	// SourceHeartbeat says the source is alive and has nothing else to report.
	// It is what makes "the channel is running but silent" distinguishable from
	// "the channel is wedged" without waiting for media (MON-6).
	SourceHeartbeat SourceEventKind = "heartbeat"

	// SourceConnected is the transport coming up.
	SourceConnected SourceEventKind = "connected"

	// SourceLost is the transport going away — the input-loss detector's trigger
	// for filler switchover (GEN-7).
	SourceLost SourceEventKind = "lost"

	// SourceReconnected is the transport coming back after a loss.
	SourceReconnected SourceEventKind = "reconnected"

	// SourceRepublished is a new publisher taking over the same endpoint, which
	// is not the same thing as a reconnect: the timeline usually restarts.
	SourceRepublished SourceEventKind = "republished"

	// SourceDiscontinuity is a timestamp break the transport itself observed.
	// Classifying it into conceal / re-anchor / reconfigure is ADR-0008's job.
	SourceDiscontinuity SourceEventKind = "discontinuity"
)

// SourceEvent is one runtime fact about a source.
//
// It is a struct with a Kind rather than a sealed interface, unlike
// TimelineEvent: these events carry no per-variant payload worth modeling, they
// are not persisted, and nothing regenerates a manifest from them. Where a
// variant does grow a payload, it grows a field here — an event a consumer does
// not recognize is one it ignores, which is the right default for a signal
// channel and the wrong one for an event log.
//
// Stability: frozen
//
// Designed against: MEDIA-2 (loss/reconnect/republish/discontinuity as runtime
// signals), ING-8 (the channel these travel on), ING-13 (redundancy failover
// reads them), GEN-7 (the input-loss detector reads them), ADR-0012 (missing
// data and multi-input policy attach here).
type SourceEvent struct {
	// Kind is what happened.
	Kind SourceEventKind

	// At is when it happened, on the source's injected clock. It is a value
	// rather than a call so that a consumer reading the event late still reports
	// the instant it occurred (NFR-5).
	At time.Time

	// Detail is a short human-readable note — a peer address, a codec name, a
	// reason. It is for logs and /api/streams, never for control flow, and it
	// never carries a credential (OPS-5).
	Detail string

	// Err is the underlying failure for the kinds that have one, and nil
	// otherwise.
	Err error
}

// SourceInfo is what a source says about itself.
//
// Stability: frozen
//
// Designed against: ING-8 (Describe on the transport seam), MON-14 (/api/streams
// reports what a channel is ingesting), OPS-5 (a description is logged and
// served, so it carries references and endpoints, never credentials).
type SourceInfo struct {
	// Transport is the transport's own name — "udp", "rtp", "srt", "ertmp",
	// "cmaf-ingest", "null".
	Transport string

	// Endpoint is the human-readable address this source reads from, with any
	// credential already stripped: an SRT passphrase or a signed URL must not
	// reach here (OPS-5, DRM-8).
	Endpoint string

	// Tracks are the tracks the source expects to produce, when it knows before
	// it starts. It is empty for transports that only learn from the stream.
	Tracks []TrackID
}
