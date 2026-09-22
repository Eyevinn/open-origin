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
// Designed against: MEDIA-2 (the runtime event taxonomy, which is why a
// republish and a source switch are kinds here rather than fields on
// SourceEvent — a consumer that switches on this value keeps compiling, and
// the two that were added for M3's contribution transports cost nothing to a
// consumer that ignores them), ING-8 (the events channel's payload), ING-13
// (input redundancy is observable only if the switch is an event the channel
// can see), MON-11 (channel state changes are driven by these).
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

	// SourceRepublished is a second publisher having replaced the first on the
	// same routing key — an eRTMP app and stream key, a CMAF-Ingest path, an
	// SRT streamid. It is a kind of its own and not a reconnect because the
	// stream on the far side is a different encoder's: its timestamps are a
	// different clock, so the channel treats it as a re-anchor rather than as
	// the same feed resuming (MEDIA-2's republish signal).
	//
	// Whether a republish is accepted at all is the door's policy and not this
	// event's: the event reports what happened after the decision.
	SourceRepublished SourceEventKind = "republished"

	// SourceSwitched is the arbiter having moved the channel from one declared
	// input to another — the active leg failed and its standby took over, or an
	// operator asked for the switch back. Detail names both inputs.
	//
	// It is the event ING-13's redundancy is observable through, and like a
	// republish it is a re-anchor: two encoders feeding one channel are two
	// clocks, and a switch is the instant the channel starts believing the
	// other one (MEDIA-2, ING-13).
	SourceSwitched SourceEventKind = "switched"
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
// served, so it carries references and endpoints, never credentials), ING-14
// (a channel anchored on the encoder's timeline inherits it, and this is the
// interface ING-14 says Describe exists for: whether the grid is read or
// estimated is settled before the source starts, and a field here is what lets
// an operator read it without inferring it from the transport's name).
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

	// TimelineInherited says this node reads the source's grid position from
	// the media's own timestamps rather than deriving one from arrival
	// (ING-14). It is the channel's anchor as a fact — true exactly when the
	// channel declared `anchorSource: cmaf-ingest-tfdt`, false on the default
	// arrival-time anchor — and not the transport's capability. CMAF-Ingest is
	// the one transport in this build whose fragments state the position
	// exactly, but a cmaf-ingest source on a channel that declared no anchor is
	// anchored from arrival like any other and says so here (ADR-0002).
	//
	// Whether a transport *could* carry a timeline is not a second field
	// because it is not a second fact: Transport is stated beside this, and
	// which transports can carry one is a property of the build rather than of
	// the channel.
	//
	// It is a property of the source and not of a unit, which is why it is
	// here: an anchor source is static channel configuration, so this is known
	// before the first fragment and does not change while the source runs. A
	// false reading on a channel that does read its timeline is a grid that is
	// reproducible and does not say so; a true one on a channel that does not
	// is an operator told the plausibility clamp is off when it is on, which is
	// the wrong half of a timestamp investigation to start from (#248).
	TimelineInherited bool
}
