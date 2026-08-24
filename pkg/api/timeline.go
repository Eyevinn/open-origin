package api

import (
	"context"
	"time"
)

// The timeline is the log ARC-3 makes manifests regenerable from: every
// occurrence a manifest depends on — a Configuration opening, an Interval
// opening or closing, a filler span, a key period, a discontinuity, an SCTE-35
// cue, an EPG entry, a channel-state change, a missing span — is an appended
// row, and nothing a renderer needs lives anywhere else.
//
// Two shape decisions in this file carry most of that weight.
//
// The taxonomy is sealed. TimelineEvent has an unexported marker method, so one
// concrete type per event is the whole set and no package outside this one can
// add a variant. That is what lets pkg/api own the wire codec (eventcodec.go)
// instead of asking every backend to write a discriminated unmarshaler: an
// external Postgres adapter stores three columns and knows nothing of the
// taxonomy. The rejected alternative — one wide struct with a Kind field and
// eight optional payload pointers — marshals with no help from us, but makes
// every illegal combination representable and puts the burden of rejecting them
// on Validate() calls that are easy to forget.
//
// Spans are closed by appending, never by mutating a row. The log stays
// append-only, which is what makes a follower's adoption of the leader's
// timeline a replay rather than a merge (HA-4), and what lets a view service
// read the same rows the leader wrote without a locking protocol between them.

// IntervalID is an Interval's version within a Configuration: a monotonically
// increasing number stamped on the span held together by one timing anchor and
// one at-rest key.
//
// It is timeline metadata and never part of a storage key — a segment is
// addressed by its grid position under a configID, and an Interval is what the
// timeline says was true at that position. Keeping it out of the key is what
// lets a re-anchor start a new Interval without moving a single byte.
//
// Stability: frozen
//
// Designed against: MEDIA-4 (every segment is attributable to {configID,
// intervalID} through the timeline), ARC-3 (the interval is the unit a manifest
// is regenerated over), TIME-8 (a re-anchor opens an Interval, not a
// Configuration), DRM-13 (the at-rest key period is the Interval).
type IntervalID uint64

// ProgramID identifies an EPG entry — a titled span on the channel wall clock,
// ingested from EIT or XMLTV. It is the unit recording rules target.
//
// Stability: frozen
//
// Designed against: ARC-5 (rule-based recordings are program-scoped), DEMUX-12
// (EIT/XMLTV ingest produces these), ARC-3 (a Program is a timeline overlay, not
// a media boundary).
type ProgramID string

// KeyID is a DRM key's identifier — the KID, never the key. Key bytes must not
// reach the timeline, a log, or an API body: the timeline records which key
// period was in force, and a compromised timeline must not be a compromised
// channel.
//
// Stability: frozen
//
// Designed against: DRM-13 (the timeline records {intervalID, KID, scheme,
// range} and is as durability-critical as the media), DRM-6 (key rotation is a
// new key period), DRM-8 (secrets travel by reference, never as values).
type KeyID string

// ChannelState is a channel's published condition as the timeline records it.
// It is a string because it is a wire value read by dashboards and by a view
// service that never linked against internal/hub.
//
// The supervision lifecycle in internal/hub is the authority on what values
// occur; this type is where they cross the process boundary.
//
// Stability: frozen
//
// Designed against: ARC-3 (channel state change is one of the nine event
// kinds a manifest regeneration depends on), MON-11 (state transitions are
// observable), GEN-7 (input-loss switchover is a state change a view has to be
// able to read).
type ChannelState string

// IntervalReason says why an Interval ended. Each value is one of ADR-0004's
// three boundary causes, and a manifest renderer treats them differently: a
// re-anchor is a discontinuity within one grid, a configuration change starts a
// new one, and a key rotation is contiguous with no gap at all.
//
// Stability: frozen
//
// Designed against: MEDIA-4 (the Interval boundary set), TIME-8 (re-anchor after
// an encoder restart ends an Interval), DRM-6 (deliberate key rotation ends one
// contiguously), TIME-6 (format adoption ends every Interval of the old
// Configuration).
type IntervalReason string

// The reasons an Interval ends.
const (
	// IntervalAnchorBroken is a timestamp discontinuity the anchor could not
	// absorb — an encoder restart, a PTS wrap, a PCR break.
	IntervalAnchorBroken IntervalReason = "anchor-broken"

	// IntervalReconfigured is a Configuration change: the grid and the storage
	// namespace both move, so every Interval of the old one ends.
	IntervalReconfigured IntervalReason = "reconfigured"

	// IntervalKeyRotated is a deliberate at-rest key rotation, which is
	// contiguous — the next Interval starts where this one stopped, with no
	// filler between them.
	IntervalKeyRotated IntervalReason = "key-rotated"

	// IntervalChannelStopped is the channel itself ending, which closes whatever
	// span was open rather than leaving the log with an unterminated interval.
	IntervalChannelStopped IntervalReason = "channel-stopped"
)

// DiscontinuityClass is ADR-0008's classification of a timeline break: what the
// packager decided to do about it, recorded so that a second node replaying the
// log reaches the same decision instead of re-classifying from thresholds it
// might not share.
//
// Stability: frozen
//
// Designed against: DEMUX-10 (discontinuity detection), TIME-8 (re-anchor is one
// of the three outcomes), MEDIA-4 (a reconfigure is a Configuration boundary),
// HA-4 (two nodes must classify identically, so the decision is adopted rather
// than recomputed).
type DiscontinuityClass string

// The three outcomes of classifying a discontinuity (ADR-0008).
const (
	// DiscontinuityConcealed is a break small enough to hide inside a segment:
	// the grid does not move and no Interval ends.
	DiscontinuityConcealed DiscontinuityClass = "conceal"

	// DiscontinuityReanchored is a break that invalidates the timing anchor: the
	// Interval ends and the next one anchors afresh onto the same grid.
	DiscontinuityReanchored DiscontinuityClass = "re-anchor"

	// DiscontinuityReconfigured is a break that changes the packaging identity:
	// a new Configuration, a new grid, a new storage namespace.
	DiscontinuityReconfigured DiscontinuityClass = "reconfigure"
)

// Rational is an exact ratio — a frame rate, above all. Frame rates are carried
// as a ratio rather than a float because 30000/1001 is not representable in
// binary floating point, and a grid computed from a rounded 29.97 drifts by a
// frame roughly every half hour. Two nodes rounding differently would produce
// different bytes, which is exactly what HA-4 forbids.
//
// Stability: frozen
//
// Designed against: TIME-1 (the grid arithmetic is exact), TIME-3 (drop-frame
// and 1001-denominator rates are first-class), HA-4 (byte-identical output
// across nodes requires identical grid arithmetic).
type Rational struct {
	// Num and Den are the ratio's numerator and denominator — 30000 and 1001 for
	// 29.97 fps. A zero Den means "not stated".
	Num int64 `json:"num"`
	Den int64 `json:"den"`
}

// GridConfig is the wall-clock grid a Configuration defines: the arithmetic that
// turns a presentation time into a segment number, and therefore into a storage
// key and a MoQ group ID.
//
// Every field is part of what a follower adopts verbatim (HA-4) and part of what
// a manifest is regenerated from (ARC-3). A grid is immutable for the life of a
// Configuration — a change to any field here is a new configID, a new namespace,
// and a new grid.
//
// Stability: frozen
//
// Designed against: TIME-1 (segment N covers [d·N, d·(N+1)) with a constant
// $Number$ template and an immutable availabilityStartTime), TIME-2 (audio
// alignment is derived from these values plus the audio track's parameter sets),
// TIME-3 (exact rational frame rates), MEDIA-4 (a grid belongs to exactly one
// Configuration), ARC-3 (the manifest is a pure function of this and the
// events), HA-4 (this is the adopted half of the Timing lock).
type GridConfig struct {
	// SegmentDuration is d, in Timescale units: segment N covers presentation
	// time [d·N, d·(N+1)) since the epoch.
	SegmentDuration int64 `json:"segmentDuration"`

	// Timescale is the number of units per second the grid counts in — 240000
	// for video, per TIME-1, chosen so that every broadcast frame rate divides
	// it exactly.
	Timescale int64 `json:"timescale"`

	// FrameRate is the video frame rate as an exact ratio.
	FrameRate Rational `json:"frameRate"`

	// AvailabilityStart is the grid's origin — DASH's availabilityStartTime. It
	// never moves: not across a re-anchor, a restart, a key rotation, or a new
	// Configuration (TIME-1).
	AvailabilityStart time.Time `json:"availabilityStart"`
}

// InitRef identifies one track's init segment within a Configuration, and
// describes it well enough that a manifest can be rendered from the timeline
// alone.
//
// It carries the parameter sets rather than a codec string because the string is
// derivable and the records are not: internal/dash builds an RFC 6381 codec
// string and a resolution from them, and pkg/api parses nothing (see the package
// charter). Storing the derivation instead of its input would mean a renderer
// improvement could not be applied to an archived Configuration.
//
// A bandwidth is not among those derivations and never was, and that has not
// changed. An AVC SPS states no bitrate unless it carries VUI HRD parameters,
// which broadcast encoders usually omit; an AudioSpecificConfig states none at
// all; and the esds avgBitrate is a number the packager writes rather than one
// it reads. Nothing here or in any init segment carries a bitrate.
//
// What changed is where else a bitrate can come from. The conclusion drawn from
// the paragraph above used to be "so the bitrate a manifest states is the
// operator's declaration", and that is one step too far: the parameter sets are
// not the only evidence, the packaged bytes are evidence too, and HLS defines
// BANDWIDTH as the peak bit rate the variant actually delivers rather than the
// one its author intended. A real feed measured 10.58% above its declaration and
// mediastreamvalidator called it a MUST-fix. So Bandwidth below is a floor and a
// first answer rather than the whole one, and ManifestInput.MeasuredPeak is what
// raises it once bytes exist. Deriving is still impossible; measuring is not.
//
// Stability: frozen
//
// Designed against: ARC-3 (a manifest is a pure function of grid, inits, events
// and window — so the inits have to be in the log), MEDIA-3 (per-track codec and
// bandwidth metadata feeds AdaptationSets and rendition groups), PKG-7
// (multi-rendition ladders need per-track descriptions), TIME-6 (an init version
// changes within a Configuration only in ways that do not require a new one),
// GEN-1 (slate generation compares against these records to share one init).
type InitRef struct {
	// Track is the track this init belongs to.
	Track TrackID `json:"track"`

	// Version is the init's version within the Configuration, and the version
	// SegmentWriteSession.PutInit stored it under.
	Version int `json:"version"`

	// ParamSets are the codec identity and the raw records the init was built
	// from.
	ParamSets ParamSets `json:"paramSets"`

	// Bandwidth is the operator's declared bitrate for this track, in bits per
	// second — @bandwidth in DASH, BANDWIDTH in HLS. Zero means undeclared.
	//
	// A renderer states the larger of this and ManifestInput.MeasuredPeak: the
	// declaration is the only answer a manifest has before a segment exists, and
	// it is the only one a stateless view over an archive ever has, while the
	// measurement is what corrects it once the bytes are there. Over-declaring
	// therefore survives on purpose — an operator who left headroom keeps it —
	// and under-declaring does not, because under-declaring is the direction
	// that stalls a player.
	Bandwidth int `json:"bandwidth,omitempty"`

	// Language is the RFC 5646 tag for what this track carries — LANGUAGE on an
	// HLS EXT-X-MEDIA, @lang on a DASH AdaptationSet. Empty means the operator
	// did not state one, and a renderer then omits the attribute rather than
	// substituting a value.
	//
	// It is here and not derived because nothing in the media states it. An
	// MPEG-2 transport stream can carry an ISO 639 language descriptor in its
	// PMT, but it is optional, routinely absent, and a Configuration is
	// announced from parameter sets rather than from PSI — so the operator is
	// the only source there is, exactly as for Bandwidth above.
	//
	// Both attributes are OPTIONAL in their protocols, and omitting is the whole
	// point of the field: this exists because every audio rendition carried a
	// hardcoded LANGUAGE="und" standing in for a fact nobody had, and Apple's
	// mediastreamvalidator refuses "und" as an unrecognized primary subtag. A
	// placeholder for an unknown fact fails a gate that silence passes.
	Language string `json:"language,omitempty"`
}

// ClassificationPolicy is ADR-0008's discontinuity thresholds — the numbers that
// decide whether a break is concealed, re-anchored, or reconfigured.
//
// It rides on ConfigurationOpened rather than living in each node's local
// configuration because a follower must classify identically to the leader
// (HA-4). Thresholds that were local config would let two correctly configured
// nodes disagree about whether an Interval ended, and there would be nothing to
// arbitrate the disagreement with.
//
// Stability: frozen
//
// Designed against: DEMUX-10 (the detection this parameterizes), TIME-8
// (re-anchor threshold), HA-4 (the policy is adopted, not locally configured),
// MEDIA-4 (a reconfigure decision is a Configuration boundary).
type ClassificationPolicy struct {
	// DriftTolerance is how far inbound timing may drift from the grid before
	// the break stops being concealable.
	DriftTolerance time.Duration `json:"driftTolerance"`

	// Debounce is how many consecutive observations past DriftTolerance are
	// required before the break is acted on, so one late packet does not end an
	// Interval.
	Debounce int `json:"debounce"`
}

// TimingAnchor is the map from an Interval's inbound media PTS onto the
// wall-clock grid: established when the Interval starts, re-established after
// each outage, and never by moving the grid's origin.
//
// It is two numbers because that is all the map is — the grid is arithmetic, and
// an anchor is the one point that pins the encoder's relative timeline to it.
//
// Stability: frozen
//
// Designed against: TIME-8 (snap a GOP-start IDR's wall-clock arrival to the
// grid; never count IDRs), TIME-1 (the anchor moves, availabilityStartTime does
// not), HA-4 (the anchor is the per-Interval half of the Timing lock a follower
// adopts), ING-14 (a CMAF-Ingest source arrives with an anchor rather than
// establishing one).
type TimingAnchor struct {
	// PTS is the media presentation timestamp being pinned, in the
	// Configuration's timescale.
	PTS int64 `json:"pts"`

	// At is the wall-clock grid instant PTS is pinned to.
	At time.Time `json:"at"`
}

// EventType is a timeline event's wire discriminator: the string an external
// adapter stores in a column and hands back to UnmarshalEvent. The values are
// stable — renaming one is a breaking change to every stored row, not just to a
// Go constant.
//
// Stability: frozen
//
// Designed against: ARC-3 (the externalized event log), ARC-1 (an external
// archive/timeline adapter stores this as a text column), HA-4 (a follower
// replays rows written by another process, possibly another version).
type EventType string

// The complete event taxonomy. One constant per concrete type below; the codec
// table in eventcodec.go maps each to its payload, and a test walks this
// package's AST to prove no sealed variant is missing from it.
const (
	// EventConfigurationOpened is a new packaging identity: a new grid, a new
	// storage namespace, a new configID (ADR-0004).
	EventConfigurationOpened EventType = "configuration.opened"

	// EventIntervalOpened is a span of real content beginning under one timing
	// anchor and one at-rest key.
	EventIntervalOpened EventType = "interval.opened"

	// EventIntervalClosed ends that span, by appending rather than by mutating
	// the row that opened it.
	EventIntervalClosed EventType = "interval.closed"

	// EventFillerOpened is dead air beginning: the span between two Intervals of
	// one Configuration, materialised live as slate and never archived.
	EventFillerOpened EventType = "filler.opened"

	// EventFillerClosed is the input coming back.
	EventFillerClosed EventType = "filler.closed"

	// EventKeyPeriodOpened is a new at-rest key period — a KID and a range,
	// never key bytes (DRM-13).
	EventKeyPeriodOpened EventType = "key-period.opened"

	// EventDiscontinuity is a break the packager observed and classified.
	EventDiscontinuity EventType = "discontinuity"

	// EventScte35Cue is an SCTE-35 splice message as it arrived, unparsed.
	EventScte35Cue EventType = "scte35.cue"

	// EventProgramEntry is an EPG entry: a titled span on the channel wall
	// clock, which is schedule metadata rather than a media boundary.
	EventProgramEntry EventType = "program.entry"

	// EventStateChange is the channel's published condition changing.
	EventStateChange EventType = "state.change"

	// EventSegmentsMissing is a span the packager could not produce.
	EventSegmentsMissing EventType = "segments.missing"
)

// EventKind is the coarse ARC-3 taxonomy: the nine families the eleven event
// types fall into, for a consumer that wants "every key event" without
// enumerating which types those are.
//
// It is derived from the type rather than stored beside it (see KindOf), so a
// row cannot carry a kind that disagrees with its type.
//
// Stability: frozen
//
// Designed against: ARC-3 (the nine occurrence families a manifest
// regeneration depends on), ARC-4 (a view service filters the log before
// rendering), MON-11 (a monitor subscribes to one family).
type EventKind string

// The nine event families.
const (
	// KindConfiguration is the packaging-identity family.
	KindConfiguration EventKind = "configuration"

	// KindInterval is the real-content-span family.
	KindInterval EventKind = "interval"

	// KindFiller is the dead-air family.
	KindFiller EventKind = "filler"

	// KindKey is the at-rest key-period family.
	KindKey EventKind = "key"

	// KindDiscontinuity is the classified-break family.
	KindDiscontinuity EventKind = "discontinuity"

	// KindCue is the SCTE-35 family.
	KindCue EventKind = "cue"

	// KindProgram is the EPG family.
	KindProgram EventKind = "program"

	// KindState is the channel-state family.
	KindState EventKind = "state"

	// KindMissing is the missing-span family: a stalled track's deadline firing.
	KindMissing EventKind = "missing"
)

// TimelineEvent is one occurrence on a channel's timeline, and the taxonomy is
// sealed: the unexported marker method means only this package can add a
// variant, so the type table in eventcodec.go is provably complete and a
// renderer's type switch can treat an unhandled case as a bug rather than as
// something a plugin might have introduced.
//
// Stability: frozen
//
// Designed against: ARC-3 (externalized timeline events as the regenerability
// substrate), ARC-4 (a stateless view renders from these and nothing else),
// MEDIA-4 (the Configuration/Interval model these encode), DRM-13 (the key
// period history is one of these), HA-4 (publishing the Timing lock is
// appending these; adopting it is replaying them).
type TimelineEvent interface {
	// Type is the wire discriminator.
	Type() EventType

	// At is when the occurrence happened, on the writer's wall clock. Query and
	// every projection order on this.
	At() time.Time

	// isTimelineEvent seals the interface. Only pkg/api implements it.
	isTimelineEvent()
}

// ConfigurationOpened is a new packaging identity taking effect: a new grid, a
// new track set, a new storage namespace (ADR-0004).
//
// It carries the classification policy because ADR-0008's thresholds have to be
// adopted rather than locally configured — two nodes that classify a
// discontinuity differently produce different Intervals and therefore different
// bytes (HA-4).
//
// Stability: frozen
//
// Designed against: MEDIA-4 (the Configuration model), TIME-6 (format adoption
// opens a new configID namespace), ARC-1 (configID is the storage namespace),
// ARC-3 (a manifest is regenerated from this plus the events under it), HA-4
// (the grid half of the adopted Timing lock).
type ConfigurationOpened struct {
	// ConfigID is the new packaging identity, and the new storage namespace.
	ConfigID ConfigID `json:"configID"`

	// Grid is the wall-clock grid this Configuration defines.
	Grid GridConfig `json:"grid"`

	// Tracks are the tracks the Configuration carries, in a stable order.
	Tracks []TrackID `json:"tracks"`

	// Inits describe each track's init segment.
	Inits []InitRef `json:"inits"`

	// Classification is ADR-0008's threshold set, adopted with the grid.
	Classification ClassificationPolicy `json:"classification"`

	// Opened is when the Configuration took effect.
	Opened time.Time `json:"opened"`
}

// Type implements TimelineEvent.
func (e ConfigurationOpened) Type() EventType { return EventConfigurationOpened }

// At implements TimelineEvent.
func (e ConfigurationOpened) At() time.Time { return e.Opened }

func (e ConfigurationOpened) isTimelineEvent() {}

// IntervalOpened is a span of real content beginning: one timing anchor, one
// at-rest key, one Configuration.
//
// Stability: frozen
//
// Designed against: MEDIA-4 (the Interval model), TIME-8 (the anchor this
// records is established by snapping an IDR's arrival to the grid), ARC-3 (an
// Interval is the span a manifest is regenerated over), HA-4 (the per-Interval
// half of the adopted Timing lock).
type IntervalOpened struct {
	// ConfigID is the Configuration this Interval runs under.
	ConfigID ConfigID `json:"configID"`

	// IntervalID is the new Interval.
	IntervalID IntervalID `json:"intervalID"`

	// Anchor is the PTS-to-grid map established at the Interval's start.
	Anchor TimingAnchor `json:"anchor"`

	// Opened is when the Interval began.
	Opened time.Time `json:"opened"`
}

// Type implements TimelineEvent.
func (e IntervalOpened) Type() EventType { return EventIntervalOpened }

// At implements TimelineEvent.
func (e IntervalOpened) At() time.Time { return e.Opened }

func (e IntervalOpened) isTimelineEvent() {}

// IntervalClosed ends an Interval. It is a new row rather than an update to the
// row that opened it: the log is append-only, which is what makes a follower's
// adoption a replay instead of a merge.
//
// Stability: frozen
//
// Designed against: MEDIA-4 (an Interval has a stop time once ended), ARC-3
// (the closed span is what a catch-up window renders), DEMUX-10 (an anchor break
// ends one), DRM-6 (a key rotation ends one contiguously).
type IntervalClosed struct {
	// ConfigID and IntervalID name the Interval that ended.
	ConfigID   ConfigID   `json:"configID"`
	IntervalID IntervalID `json:"intervalID"`

	// Reason is why it ended.
	Reason IntervalReason `json:"reason"`

	// Closed is when it ended.
	Closed time.Time `json:"closed"`
}

// Type implements TimelineEvent.
func (e IntervalClosed) Type() EventType { return EventIntervalClosed }

// At implements TimelineEvent.
func (e IntervalClosed) At() time.Time { return e.Closed }

func (e IntervalClosed) isTimelineEvent() {}

// FillerOpened is dead air beginning — the span between two Intervals of one
// Configuration. In live it is materialised as slate on the continuous grid, so
// the timeline is unbroken; it is never archived, being a deterministic function
// of the Configuration.
//
// Stability: frozen
//
// Designed against: GEN-7 (input-loss switchover opens one), MEDIA-4 (a filler
// span lies between Intervals of one Configuration), ARC-3 (a view regenerates
// filler rather than reading it), ARC-2 (the archive stores real content only).
type FillerOpened struct {
	// ConfigID is the Configuration whose grid the filler continues.
	ConfigID ConfigID `json:"configID"`

	// From is when the dead air started.
	From time.Time `json:"from"`
}

// Type implements TimelineEvent.
func (e FillerOpened) Type() EventType { return EventFillerOpened }

// At implements TimelineEvent.
func (e FillerOpened) At() time.Time { return e.From }

func (e FillerOpened) isTimelineEvent() {}

// FillerClosed is the input coming back, ending the filler span.
//
// Stability: frozen
//
// Designed against: GEN-7 (switchover back to live), MEDIA-4 (the span ends
// where the next Interval begins), ARC-3 (a catch-up view elides what a live
// view materialised).
type FillerClosed struct {
	// ConfigID is the Configuration the filler ran under.
	ConfigID ConfigID `json:"configID"`

	// To is when the dead air ended.
	To time.Time `json:"to"`
}

// Type implements TimelineEvent.
func (e FillerClosed) Type() EventType { return EventFillerClosed }

// At implements TimelineEvent.
func (e FillerClosed) At() time.Time { return e.To }

func (e FillerClosed) isTimelineEvent() {}

// KeyPeriodOpened records a new at-rest key period — which, per ADR-0005, is the
// Interval. It carries the KID and the scheme and never the key: losing this
// history bricks the archive, so it is as durability-critical as the media, and
// a timeline that also carried key bytes would make a leaked backup a leaked
// channel.
//
// Stability: frozen
//
// Designed against: DRM-13 (per-Interval KID history in the timeline), DRM-6
// (key rotation aligned to segment boundaries), DRM-8 (keys travel by reference,
// never as values), ARC-3 (decryption of an archived range is regenerable from
// this).
type KeyPeriodOpened struct {
	// ConfigID and IntervalID name the span this key covers.
	ConfigID   ConfigID   `json:"configID"`
	IntervalID IntervalID `json:"intervalID"`

	// KID is the key's identifier.
	KID KeyID `json:"kid"`

	// Scheme is the encryption scheme in force — "cenc", "cbcs".
	Scheme string `json:"scheme"`

	// Opened is when the key period began.
	Opened time.Time `json:"opened"`
}

// Type implements TimelineEvent.
func (e KeyPeriodOpened) Type() EventType { return EventKeyPeriodOpened }

// At implements TimelineEvent.
func (e KeyPeriodOpened) At() time.Time { return e.Opened }

func (e KeyPeriodOpened) isTimelineEvent() {}

// Discontinuity records a break the packager observed and, crucially, how it
// classified it. The decision is stored rather than the raw observation so that
// a follower or a view service reaches the same conclusion by replay instead of
// by re-running thresholds it may not share.
//
// Stability: frozen
//
// Designed against: DEMUX-10 (discontinuity detection), TIME-8 (a re-anchor is
// one outcome), MEDIA-4 (a reconfigure is another), ARC-3 (a manifest renders
// the break the way it was classified), HA-4 (the classification is adopted).
type Discontinuity struct {
	// ConfigID and IntervalID name where the break was observed.
	ConfigID   ConfigID   `json:"configID"`
	IntervalID IntervalID `json:"intervalID"`

	// Class is what the packager decided to do about it.
	Class DiscontinuityClass `json:"class"`

	// Detail is a short human-readable note for logs and operators. It is never
	// control flow.
	Detail string `json:"detail,omitempty"`

	// Detected is when the break was observed.
	Detected time.Time `json:"detected"`
}

// Type implements TimelineEvent.
func (e Discontinuity) Type() EventType { return EventDiscontinuity }

// At implements TimelineEvent.
func (e Discontinuity) At() time.Time { return e.Detected }

func (e Discontinuity) isTimelineEvent() {}

// Scte35Cue is a splice message as it arrived: the raw section bytes, unparsed.
//
// The bytes are stored rather than a parsed structure for the same reason
// InitRef stores parameter sets — the parse is derivable and improvable, the
// bytes are not, and a manifest that emits the base64 section (AD-3) needs
// exactly what arrived.
//
// Stability: frozen
//
// Designed against: AD-3 (DASH EventStream carries the section verbatim), AD-12
// (blackout and program-boundary flags are read from it), AD-1 (SCTE-35 is the
// break signal), ARC-3 (an ad break is a timeline occurrence a manifest depends
// on).
type Scte35Cue struct {
	// ConfigID is the Configuration the cue arrived under.
	ConfigID ConfigID `json:"configID"`

	// Cue is the raw SCTE-35 section.
	Cue []byte `json:"cue"`

	// Signalled is when the cue's splice point falls on the wall clock — the
	// instant a manifest schedules the break at, not the instant the bytes
	// arrived.
	Signalled time.Time `json:"signalled"`
}

// Type implements TimelineEvent.
func (e Scte35Cue) Type() EventType { return EventScte35Cue }

// At implements TimelineEvent.
func (e Scte35Cue) At() time.Time { return e.Signalled }

func (e Scte35Cue) isTimelineEvent() {}

// ProgramEntry is an EPG entry: a titled span on the channel wall clock. It is a
// schedule overlay, distinct from a Configuration or an Interval, and it is the
// unit recording rules target and recordings are trimmed to.
//
// Its At is the program's start, not the instant the entry was learned, because
// every consumer of the log orders by media time — an entry announced hours in
// advance belongs where the program is, not where the announcement was.
//
// Stability: frozen
//
// Designed against: ARC-5 (rule-based recordings target Programs), DEMUX-12
// (EIT and XMLTV ingest), ARC-3 (program boundaries are timeline occurrences),
// AD-12 (program start/end drive blackout enforcement).
type ProgramEntry struct {
	// ProgramID identifies the entry.
	ProgramID ProgramID `json:"programID"`

	// From and To bound the program on the channel wall clock.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`

	// Title is the program's title as the schedule gave it.
	Title string `json:"title"`
}

// Type implements TimelineEvent.
func (e ProgramEntry) Type() EventType { return EventProgramEntry }

// At implements TimelineEvent.
func (e ProgramEntry) At() time.Time { return e.From }

func (e ProgramEntry) isTimelineEvent() {}

// StateChange records the channel's published condition changing. It is on the
// timeline rather than only in the metrics because a view service rendering a
// past window has to know the channel was down then, and a Prometheus series
// that has since been scraped away cannot tell it.
//
// Stability: frozen
//
// Designed against: ARC-3 (channel state change is one of the nine occurrence
// families), MON-11 (state transitions are observable), MON-14 (a view or load
// balancer reads channel state), GEN-7 (a switchover is a state change).
type StateChange struct {
	// ChannelID is the channel whose state changed.
	ChannelID ChannelID `json:"channelID"`

	// State is the condition it entered.
	State ChannelState `json:"state"`

	// Reason is why, when there is a why — an admission refusal, a restart
	// cause. It is empty otherwise.
	Reason string `json:"reason,omitempty"`

	// Changed is when the transition happened.
	Changed time.Time `json:"changed"`
}

// Type implements TimelineEvent.
func (e StateChange) Type() EventType { return EventStateChange }

// At implements TimelineEvent.
func (e StateChange) At() time.Time { return e.Changed }

func (e StateChange) isTimelineEvent() {}

// SegmentsMissing records a span the packager could not produce: a track that
// stalled past its deadline while its siblings kept completing on time.
//
// It is per-*span* rather than per-segment: a stalled track's whole outage is
// one row when the span opens, and — because the row's own To cannot grow
// once appended — one further row amending it with the true final extent
// once the track recovers or the Configuration ends, never one row per
// missed number in between. A track dead for an hour is two rows, not
// eighteen hundred, which is ADR-0004's "a few rows per channel per day,
// never per-segment" budget holding for a long stall rather than only for a
// short one. From, To are grid positions in the track's own timescale,
// half-open like every other range in this package: [From, To) — and while a
// span is still open, a renderer reading only the one row appended so far
// must treat To as a lower bound, not the current truth (see
// internal/hls.missingSegments and internal/dash.missingTimelineSegments,
// which extend it to their own window's live edge for exactly that reason).
//
// A DASH $Number$ document needs nothing from this event — a segment nobody
// wrote is simply absent, and the client 404s and falls back (ADR-0012). HLS has
// no equivalent silence: a playlist enumerates, so a media playlist renders the
// span as EXT-X-GAP, and a SegmentTimeline document renders it as an explicit
// break in the S-element run. Both derive it from here and nowhere else, which
// is what keeps "the origin knows a rendition died" and "the manifest says so"
// one fact instead of two that can drift apart.
//
// Stability: frozen
//
// Designed against: PKG-5 (a stalled track's deadline is recorded rather than
// silently absorbed), OUT-1 (DASH and HLS both derive their missing-segment
// treatment from one packaging fact).
type SegmentsMissing struct {
	// ConfigID and Track name which track's namespace the span belongs to.
	ConfigID ConfigID `json:"configID"`
	Track    TrackID  `json:"track"`

	// From and To bound the span, in the track's own timescale: [From, To).
	From int64 `json:"from"`
	To   int64 `json:"to"`

	// Detected is when the deadline actually fired. It is an honest reading of a
	// timer rather than a value derived after the fact.
	Detected time.Time `json:"detected"`
}

// Type implements TimelineEvent.
func (e SegmentsMissing) Type() EventType { return EventSegmentsMissing }

// At implements TimelineEvent.
func (e SegmentsMissing) At() time.Time { return e.Detected }

func (e SegmentsMissing) isTimelineEvent() {}

// Timeline is the event log's seam: an in-process sink at M0, a Postgres table
// in Milestone HA, and — because the codec lives here rather than in each
// backend — an adapter an external team can write against three columns.
//
// Writes go through a fenced session for the same reason segment writes do (see
// WriteScope): the term is a property of a leadership, not of a row.
//
// Stability: frozen
//
// Designed against: ARC-3 (externalized timeline events), ARC-4 (a stateless
// view caches with Query and follows with Watch), MEDIA-4 (the
// Configuration/Interval model this records), HA-3 (appends carry the writer's
// term), HA-4 (publishing the Timing lock is appending; adopting it is
// replaying), DRM-13 (the key-period history is as durability-critical as the
// media).
type Timeline interface {
	// OpenAppend begins a fenced append session. It fails with ErrStaleTerm if
	// the scope's term is already superseded.
	OpenAppend(ctx context.Context, scope WriteScope) (TimelineAppender, error)

	// Query returns the events in [from, to), ordered by their At.
	Query(from, to time.Time) ([]TimelineEvent, error)

	// Watch follows the log from now on. The channel is closed when ctx is done
	// or when the watcher can no longer be kept current, so a consumer that
	// wants completeness re-Queries after the channel closes.
	Watch(ctx context.Context) (<-chan TimelineEvent, error)
}

// TimelineAppender is one writer's append session on the timeline. Every append
// re-checks the session's term, so a leader that loses its lease mid-Interval is
// fenced at its next event rather than at its next session.
//
// Stability: frozen
//
// Designed against: HA-3 (write fencing on every append), HA-4 (the leader
// publishes by appending), ARC-3 (spans are closed by appending, never by
// mutating), DRM-13 (the key history is written here).
type TimelineAppender interface {
	// Append adds one event to the log. It returns ErrStaleTerm once the
	// session's term has been superseded.
	Append(event TimelineEvent) error

	// Close ends the session. It does not close the timeline.
	Close() error
}
