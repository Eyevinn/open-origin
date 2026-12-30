package api

import (
	"context"
	"time"
)

// The timeline is the log ARC-3 makes manifests regenerable from: every
// occurrence a manifest depends on — a Configuration opening, an Interval
// opening or closing, a filler span, a key period, a discontinuity, an SCTE-35
// cue, an EPG entry, a channel-state change, a concealed position, a missing
// span — is an appended row, and nothing a renderer needs lives anywhere else.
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

// ProgrammeID identifies an EPG entry — a titled span on the channel wall clock,
// read from a channel's XMLTV file or generated hourly. It is the unit
// recording rules target.
//
// Stability: frozen
//
// Designed against: ARC-5 (rule-based recordings are programme-scoped), DEMUX-12
// (the programme schedule, from an XMLTV file or the hourly default, produces
// these), ARC-3 (a Programme is a timeline overlay, not a media boundary).
type ProgrammeID string

// ChannelState is a channel's published condition as the timeline records it.
// It is a string because it is a wire value read by dashboards and by a view
// service that never linked against internal/hub.
//
// The values are internal/monitor's Channel* constants and internal/channel
// writes them; this type is where they cross the process boundary.
//
// Stability: frozen
//
// Designed against: ARC-3 (channel state change is one of the event kinds a
// manifest regeneration depends on), MON-11 (state transitions are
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
	// absorb — an encoder restart, a PCR break.
	IntervalAnchorBroken IntervalReason = "anchor-broken"

	// IntervalReconfigured is a Configuration change: the grid and the storage
	// namespace both move, so every Interval of the old one ends.
	IntervalReconfigured IntervalReason = "reconfigured"

	// IntervalChannelStopped is the channel itself ending, which closes whatever
	// span was open rather than leaving the log with an unterminated interval.
	IntervalChannelStopped IntervalReason = "channel-stopped"
)

// ConcealPolicy is what covered the remainder of a position whose media stopped
// short of it: nothing (short), the picture already on screen (pad), or the
// generator's slate (splice). It is the operator's GEN-8 choice, in the
// vocabulary the timeline records it in.
//
// It is a string for the reason ChannelState is: it is a wire value read by a
// dashboard and by a view service that never linked against the packager the
// choice was configured for.
//
// Stability: frozen
//
// Designed against: GEN-8 (the three answers to a partial or corrupt GOP),
// ARC-3 (a channel's history records what was published, not only what
// arrived), MON-11 (the operator-visible signal for a concealed position is not
// only a counter).
type ConcealPolicy string

// The three GEN-8 answers.
const (
	// ConcealShort published what decoded and left the position under its
	// nominal duration.
	ConcealShort ConcealPolicy = "short"

	// ConcealPad held the last decodable picture to the boundary.
	ConcealPad ConcealPolicy = "pad"

	// ConcealSplice filled the remainder from the slate generator.
	ConcealSplice ConcealPolicy = "splice"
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
// derivable and the records are not: internal/paramsets builds an RFC 6381 codec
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
// MEDIA-4 (a reconfigure decision is a Configuration boundary), PKG-1 (the
// carriage that decides whether an epoch is definitive at all).
type ClassificationPolicy struct {
	// DriftTolerance is how far inbound timing may drift from the grid before
	// the break stops being concealable.
	DriftTolerance time.Duration `json:"driftTolerance"`

	// Debounce is how many consecutive observations past DriftTolerance are
	// required before the break is acted on, so one late packet does not end an
	// Interval.
	Debounce int `json:"debounce"`

	// InbandParamSets is the channel's parameter-set carriage, and it belongs
	// in this struct rather than beside it because it changes a classification.
	//
	// Under out-of-band carriage — false, the zero value, and every
	// Configuration opened before this field existed — the parameter sets are
	// in the init, so any change to them is a change to the init and therefore
	// a new Configuration, decided the instant an epoch is seen and never
	// debounced. Under inband carriage the init does not carry them, so an
	// epoch is no longer definitive on its own: what decides is whether it
	// altered an init-defining field, and a change that altered none is
	// absorbed (PKG-1's codec-choice policy, TIME-6, ADR-0004).
	//
	// It rides here for the reason the two thresholds do. A verdict has to be
	// the same on every node, and a follower replaying the log has this
	// Configuration's policy and nothing of the leader's local configuration
	// (HA-4) — so a carriage read from each node's own document is precisely
	// the thing that would let two correctly configured nodes disagree about
	// whether a Configuration ended.
	// omitempty, and not for brevity: a false value is the carriage every
	// event this project has ever appended was opened with, so omitting it
	// keeps the serialised bytes of an out-of-band ConfigurationOpened exactly
	// what they were — the timeline is the durable record two nodes compare
	// (HA-4, ARC-3), and a field that appeared in every historical event's JSON
	// would be a change to bytes already on disk.
	InbandParamSets bool `json:"inbandParamSets,omitempty"`

	// JudgeFrames is how many frames after a video keyframe whose offset from
	// its track's lattice moved decide whether the move is a jump, which opens
	// an Interval on that keyframe, or jitter on it alone (dev-1254). Derived as 1,
	// not operator-facing; 1 to the frames left in the GOP, and 0 is refused. A
	// Configuration logged before the field existed carries 0, which
	// TimingLockAt adopts as 1.
	JudgeFrames int `json:"judgeFrames"`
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

	// EventIntervalDriftMeasured is an open Interval's drift read again, under
	// the anchor it opened with.
	EventIntervalDriftMeasured EventType = "interval.drift-measured"

	// EventFillerOpened is dead air beginning: a span of one Configuration
	// served by the generator rather than by an ingest, materialised live as
	// slate and never archived.
	EventFillerOpened EventType = "filler.opened"

	// EventFillerClosed is the last filled track coming back, or the span's
	// Configuration ending under it; or, naming tracks, those tracks coming
	// back while the span stays open for the others.
	EventFillerClosed EventType = "filler.closed"

	// EventProgrammeEntry is an EPG entry: a titled span on the channel wall
	// clock, which is schedule metadata rather than a media boundary.
	EventProgrammeEntry EventType = "programme.entry"

	// EventStateChange is the channel's published condition changing.
	EventStateChange EventType = "state.change"

	// EventSegmentsMissing is a span the packager could not produce.
	EventSegmentsMissing EventType = "segments.missing"

	// EventSegmentConcealed is a position whose media stopped short of it and
	// was concealed in-segment rather than escalated to a boundary.
	EventSegmentConcealed EventType = "segment.concealed"

	// EventPDTOffsetChanged is a pulled track's PDT stepping against its
	// media's own decode times: one segment's offset differing from the
	// offset of the segment before it by more than the PDT text's printed
	// resolution.
	EventPDTOffsetChanged EventType = "pdt.offset-changed"

	// EventPDTMissing is a pulled track's playlist ceasing to carry the PDT
	// its anchor places media by.
	EventPDTMissing EventType = "pdt.missing"

	// EventSpliceCue is an SCTE-35 cue the input announced: a splice point on
	// the channel wall clock, which moves no media boundary.
	EventSpliceCue EventType = "splice.cue"
)

// EventKind is the coarse ARC-3 taxonomy: the families the event types fall
// into, for a consumer that wants "every key event" without enumerating which
// types those are.
//
// It is derived from the type rather than stored beside it (see KindOf), so a
// row cannot carry a kind that disagrees with its type.
//
// Stability: frozen
//
// Designed against: ARC-3 (the occurrence families a manifest regeneration
// depends on), ARC-4 (a view service filters the log before
// rendering), MON-11 (a monitor subscribes to one family).
type EventKind string

// The event families.
const (
	// KindConfiguration is the packaging-identity family.
	KindConfiguration EventKind = "configuration"

	// KindInterval is the real-content-span family.
	KindInterval EventKind = "interval"

	// KindFiller is the dead-air family.
	KindFiller EventKind = "filler"

	// KindProgramme is the EPG family.
	KindProgramme EventKind = "programme"

	// KindState is the channel-state family.
	KindState EventKind = "state"

	// KindMissing is the missing-span family: a stalled track's deadline firing.
	KindMissing EventKind = "missing"

	// KindConcealed is the in-segment-concealment family: a position that fell
	// short of its boundary and was covered rather than broken at.
	//
	// It is its own family and deliberately not KindFiller. A filler span holds
	// no real media and is regenerated from the Configuration on read; a
	// concealed position holds real media up to the damage and is archived
	// whole, so a consumer that read the two as one would regenerate as slate a
	// position the archive already holds.
	KindConcealed EventKind = "concealed"

	// KindPDT is the program-date-time family: what a pulled input's
	// EXT-X-PROGRAM-DATE-TIME did to the positions its media is placed at, on
	// the hls-program-date-time anchor (ADR-0015).
	KindPDT EventKind = "pdt"

	// KindCue is the ad-signalling family: the SCTE-35 cues of the input.
	KindCue EventKind = "cue"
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
// (the grid half of the adopted Timing lock), PKG-2 (the chunk cadence a
// regenerated filler segment is cut at).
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

	// ChunkDuration is the CMAF chunk target the run that wrote this row
	// packages at. It is not part of the Configuration's identity — a change to
	// it resumes the same ConfigID, and the resumed run writes a row of its own
	// — so a position is cut at the cadence of the row in force when it was
	// packaged, and a filler position regenerated on read is cut the same way
	// (ARC-3). Zero is a row that did not record one.
	ChunkDuration time.Duration `json:"chunkDuration,omitempty"`

	// ReferenceVideo is the video track the channel declared `reference: true`,
	// the one whose IDR alone opens an Interval (TIME-8). It is part
	// of the Configuration's identity: a resumption under a different reference
	// is a new Configuration. Empty is a row whose channel declared none, an old
	// row included, and means today's rule: the first video track the channel
	// declares, its inputs in name order (CONTEXT.md, "Reference video").
	ReferenceVideo TrackID `json:"referenceVideo,omitempty"`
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
// half of the adopted Timing lock), DEMUX-10 (the DASH Period a re-anchor opens
// under PeriodPolicy), OUT-8 (a restart keeps the anchor and drift this records
// when its feed continues them).
type IntervalOpened struct {
	// ConfigID is the Configuration this Interval runs under.
	ConfigID ConfigID `json:"configID"`

	// IntervalID is the new Interval.
	IntervalID IntervalID `json:"intervalID"`

	// Anchor is the PTS-to-grid map established at the Interval's start.
	Anchor TimingAnchor `json:"anchor"`

	// Opened is when the Interval began.
	Opened time.Time `json:"opened"`

	// PeriodPolicy is the channel's periodPolicy in force when the Interval
	// opened, and the DASH renderer reads it here rather than from the live
	// configuration (ARC-3): "interval" makes the Interval a Period of its own,
	// and empty, or "configuration", leaves it in the Period it opened inside.
	// An Interval keeps the policy it opened under, so an edit applies from the
	// next Interval and a published Period is never re-split.
	PeriodPolicy string `json:"periodPolicy,omitempty"`

	// Drift is how far the IDR the Anchor was set on sat on the grid from its
	// own arrival, grid time less arrival, in the Configuration's timescale:
	// the Interval's own offset, which a gap in a continuing feed is judged
	// against. A restart keeps the Anchor exactly when its first IDR sits
	// within the drift tolerance of this, or of the IntervalDriftMeasured the
	// Interval recorded since (OUT-8, dev-2260). Nil on a row written
	// before the field existed, or where the anchor was set on no IDR's
	// arrival; a restart then derives its anchor afresh.
	Drift *int64 `json:"drift,omitempty"`
}

// IntervalDriftMeasured records an open Interval's drift read again: a feed
// that came back late on the same map (dev-1421) kept the Interval and its anchor,
// and the node judges its gaps from the drift it read on the return, not the
// one IntervalOpened recorded. A restart is judged against the latest of the
// two for the Interval, so it keeps the anchor exactly when a live gap would
// (OUT-8, dev-2260).
//
// It is its own row, and not a new Interval, because nothing the documents draw
// moved: the anchor, the positions and the Period are the ones the Interval
// opened with.
//
// Stability: frozen
//
// Designed against: OUT-8 (a restart keeps the anchor exactly when its feed
// continues it), ARC-3 (the reference a gap is judged against is explained by
// the log).
type IntervalDriftMeasured struct {
	// ConfigID and IntervalID name the Interval whose drift was read again.
	ConfigID   ConfigID   `json:"configID"`
	IntervalID IntervalID `json:"intervalID"`

	// Drift is the new reading, as IntervalOpened.Drift: grid time less
	// arrival, in the Configuration's timescale.
	Drift int64 `json:"drift"`

	// Measured is when the node placed the unit it read the drift on.
	Measured time.Time `json:"measured"`
}

// Type implements TimelineEvent.
func (e IntervalDriftMeasured) Type() EventType { return EventIntervalDriftMeasured }

// At implements TimelineEvent.
func (e IntervalDriftMeasured) At() time.Time { return e.Measured }

func (e IntervalDriftMeasured) isTimelineEvent() {}

// The values IntervalOpened.PeriodPolicy records: a channel's periodPolicy.
const (
	// PeriodPerConfiguration leaves an Interval in the Period it opened
	// inside, so a Configuration is one Period (PKG-14). It is the default.
	PeriodPerConfiguration = "configuration"

	// PeriodPerInterval makes an Interval a Period of its own.
	PeriodPerInterval = "interval"
)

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

// FillerOpened is dead air beginning: a span served by the generator rather than
// by an ingest. Typically that is the outage between two Intervals of one
// Configuration, but not only that — a span also precedes the *first* Interval
// of a channel that opened before its first ingest (GEN-5), and an outage that
// outlives the Configuration it began under is recorded as one span per
// Configuration, because a span carries the configID it is regenerable from. It
// is open while *any* declared track is filled, so it covers partial loss as
// well as whole loss.
//
// In live it is materialised as slate on the continuous grid, so the timeline is
// unbroken; it is never archived, being a deterministic function of the
// Configuration.
//
// Stability: frozen
//
// Designed against: GEN-7 (input-loss switchover opens one, on partial loss as
// well as whole), GEN-5 (a cold-started channel opens one before it has an
// Interval to lie between), MEDIA-4 (a span belongs to one Configuration, so an
// outage crossing a boundary is recorded once per Configuration), ARC-3 (a view
// regenerates filler rather than reading it, for the tracks the span filled),
// ARC-2 (the archive stores real content only).
type FillerOpened struct {
	// ConfigID is the Configuration whose grid the filler continues.
	ConfigID ConfigID `json:"configID"`

	// From is when the dead air started.
	From time.Time `json:"from"`

	// Tracks is the tracks this row puts on the generator, so a view
	// regenerates slate for those tracks only and answers 404 for a track whose
	// input stayed live (ADR-0012). The set can grow while the span is open —
	// partial loss becoming whole loss — and a track that joins is recorded by a
	// further row of the same ConfigID, written while the span is open, naming
	// the joining tracks with From at the position they joined at. Such a row
	// adds tracks to the open span and leaves its start where the first row put
	// it. Empty is a row written before the field existed, read as every track
	// of the Configuration.
	Tracks []TrackID `json:"tracks,omitempty"`
}

// Type implements TimelineEvent.
func (e FillerOpened) Type() EventType { return EventFillerOpened }

// At implements TimelineEvent.
func (e FillerOpened) At() time.Time { return e.From }

func (e FillerOpened) isTimelineEvent() {}

// FillerClosed is the fill ending: the last filled track taken back by an
// ingest, or the Configuration the span belongs to ending under it — a
// reconfiguration mid-outage closes the span here and the next Configuration
// opens its own, so no span ever crosses a grid. A row naming tracks is those
// tracks leaving a span that stays open for the others.
//
// Stability: frozen
//
// Designed against: GEN-7 (switchover back to live, from partial loss as well as
// whole), MEDIA-4 (a span belongs to one Configuration and closes with it),
// ARC-3 (a catch-up view elides what a live view materialised, for the
// positions each track was filled).
type FillerClosed struct {
	// ConfigID is the Configuration the filler ran under.
	ConfigID ConfigID `json:"configID"`

	// To is when the dead air ended.
	To time.Time `json:"to"`

	// Tracks is the tracks this row takes back off the generator while the
	// span stays open for the others: a track whose ingest returned while
	// another is still lost (dev-664). To is the position after the last one the
	// generator wrote for them in this span, or the span's start for a track a
	// row named that the generator never wrote for (dev-692). A view regenerates
	// none of their positions from it, so a read of their real media that
	// misses the store is a 404 rather than slate. A track that is lost again joins the open span by a
	// further FillerOpened, as any joining track does. Empty is the span
	// closing for every track, which is also every row written before the
	// field existed.
	Tracks []TrackID `json:"tracks,omitempty"`
}

// Type implements TimelineEvent.
func (e FillerClosed) Type() EventType { return EventFillerClosed }

// At implements TimelineEvent.
func (e FillerClosed) At() time.Time { return e.To }

func (e FillerClosed) isTimelineEvent() {}

// ProgrammeEntry is an EPG entry: a titled span on the channel wall clock. It is a
// schedule overlay, distinct from a Configuration or an Interval, and it is the
// unit recording rules target and recordings are trimmed to.
//
// Its At is the programme's start, not the instant the entry was learned, because
// every consumer of the log orders by media time — an entry announced hours in
// advance belongs where the programme is, not where the announcement was.
//
// Stability: frozen
//
// Designed against: ARC-5 (rule-based recordings target Programmes), DEMUX-12
// (EIT and XMLTV ingest), ARC-3 (programme boundaries are timeline occurrences),
// AD-12 (programme start/end drive blackout enforcement).
type ProgrammeEntry struct {
	// ProgrammeID identifies the entry.
	ProgrammeID ProgrammeID `json:"programmeID"`

	// From and To bound the programme on the channel wall clock.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`

	// Title is the programme's title as the schedule gave it.
	Title string `json:"title"`

	// SubTitle, Description and Category are the schedule's episode title,
	// synopsis and genre, and Icon is the URL of an image of the programme, each
	// empty where the schedule gives none and in a row written before they
	// existed. They are on the row, not looked up, so a recording keeps what it
	// aired as after the schedule has moved on.
	SubTitle    string `json:"subTitle,omitempty"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"`
	Icon        string `json:"icon,omitempty"`
}

// Type implements TimelineEvent.
func (e ProgrammeEntry) Type() EventType { return EventProgrammeEntry }

// At implements TimelineEvent.
func (e ProgrammeEntry) At() time.Time { return e.From }

func (e ProgrammeEntry) isTimelineEvent() {}

// StateChange records the channel's published condition changing. It is on the
// timeline rather than only in the metrics because a view service rendering a
// past window has to know the channel was down then, and a Prometheus series
// that has since been scraped away cannot tell it.
//
// Stability: frozen
//
// Designed against: ARC-3 (channel state change is one of the occurrence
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
// An unkept span (Unkept) is the other kind: positions the track produced and
// the volume did not keep, recorded closed, as two identical rows, when the RAM
// ring lets them go, or at the process's last commit for those its ring still
// holds: the drain's seal, or a takeover once the taker answered (dev-2576). While
// the volume refuses every pack that is two rows per track per partition, the
// one exception to the budget above (dev-2523).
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
	// timer rather than a value derived after the fact. For an unkept span it is
	// the instant the ring let the positions go, or the last commit's.
	Detected time.Time `json:"detected"`

	// Unkept says the track produced these positions and the volume did not keep
	// them: it refused them or never wrote them, and the RAM ring served them
	// until it let them go, which is when the span is recorded, closed (dev-2523),
	// or until the process's last commit, when its ring still held them (dev-2576).
	// It is false for a span the packager could not produce.
	Unkept bool `json:"unkept,omitempty"`
}

// Type implements TimelineEvent.
func (e SegmentsMissing) Type() EventType { return EventSegmentsMissing }

// At implements TimelineEvent.
func (e SegmentsMissing) At() time.Time { return e.Detected }

func (e SegmentsMissing) isTimelineEvent() {}

// SegmentConcealed records a position whose media stopped before the position
// did (GEN-8): a missing reference frame, a partial GOP or a PTS gap ended the
// real media early, the packager truncated there rather than running to the
// boundary with a concealed tail, and Policy is what covered the remainder.
//
// It is one row per damaged position, which is the opposite of SegmentsMissing's
// per-span shape and for the opposite reason: a stalled track's outage is one
// fact that goes on being true, while each concealed position is its own damage
// at its own place in the stream. A channel producing one of these per position
// has an input fault, and a log that showed it at any lower rate would be
// hiding it.
//
// It is deliberately neither a filler span nor a missing span, and that is the
// whole reason it exists rather than being expressed as one of them. A
// FillerOpened row would make a catch-up view regenerate as slate a position
// that holds real media, which is ARC-3's regenerability broken; a
// SegmentsMissing row would put EXT-X-GAP over bytes the origin answers 200 for.
// So no marker renders from this event — a short position is legal in both
// manifest views. What HLS does read from it is one number: EXTINF is the
// segment's duration (RFC 8216 §4.3.2.1), so a media playlist lists a position
// concealed short at its nominal duration minus Shortfall rather than at the
// grid's figure, which advertised a quarter second of media as 2 s and starved
// every player (dev-70); pad and splice leave the position full length and change
// nothing, and a pad or splice whose generator returned nothing for the tail is
// recorded as short (Policy). DASH's $Number$ template carries no per-segment
// duration and stays nominal, which is legal for a short segment.
//
// Shortfall is a duration rather than the track-timescale tick count the
// packager measured it as, for that same reason: a reading that needs the
// track's timescale beside it to mean anything is one whoever is reading the row
// does not have.
//
// Stability: frozen
//
// Designed against: GEN-8 (the choice made at a truncation boundary is visible
// in the timeline rather than silent), ARC-3 (a concealed position is archived
// whole, so the log records that it happened rather than how to regenerate it),
// ARC-2 (the archive stores real content, and this position is real content),
// MON-11 (the operator's signal is not only a counter).
type SegmentConcealed struct {
	// ConfigID and Track name which track's namespace the position belongs to.
	ConfigID ConfigID `json:"configID"`
	Track    TrackID  `json:"track"`

	// Position is the grid segment number whose media fell short of it.
	Position int64 `json:"position"`

	// Policy is what covered the remainder: the answer actually applied, which
	// is ConcealShort whenever there was nowhere to get a frame from, rather
	// than the one that was configured.
	Policy ConcealPolicy `json:"policy"`

	// Shortfall is how much of the position the real media did not cover: the
	// tail it stopped before, and the head it opened late on, together. The
	// row is appended once the archive has accepted the completion, so it never
	// describes bytes the origin does not serve (dev-70).
	Shortfall time.Duration `json:"shortfall"`

	// Concealed is when the position was completed.
	Concealed time.Time `json:"concealed"`
}

// Type implements TimelineEvent.
func (e SegmentConcealed) Type() EventType { return EventSegmentConcealed }

// At implements TimelineEvent.
func (e SegmentConcealed) At() time.Time { return e.Concealed }

func (e SegmentConcealed) isTimelineEvent() {}

// PDTOffsetChanged records a pulled track's PDT stepping against the decode
// times of its media (ADR-0015, behaviour 1): the offset PDT − tfdt of the
// segment at Position differs by Step from the offset of the segment before it
// in media-sequence order, by more than the PDT text's printed resolution. Step
// is a whole number of segment durations where it is within that resolution of
// one, and the amount measured otherwise. The row tells and moves nothing: every
// segment is placed by its own PDT, and no state decides a position (dev-1314);
// the previous offset is kept only to tell a step. So a forward step leaves
// Step's worth of positions to the filler and a backward one drops the media
// for positions already offered.
// Neither re-anchors, which is why the step is a row of its own and not an
// Interval boundary.
//
// It is one row per step per track, shaped as SegmentConcealed is: each track
// has its own media playlist and its own PDT, so a step that reached one
// rendition before another is two rows, and later segments that keep the new
// offset add none.
//
// Stability: frozen
//
// Designed against: ING-15 (the hls-program-date-time anchor places a pulled
// segment on its PDT), MEDIA-2 (an input's faults are observable), ARC-3 (the
// gap or the overlap a step caused is explained by the log, not by a counter
// alone).
type PDTOffsetChanged struct {
	// ConfigID and Track name which track's namespace the step belongs to.
	ConfigID ConfigID `json:"configID"`
	Track    TrackID  `json:"track"`

	// Position is the first grid position at the new offset: where the first
	// segment that carries it begins.
	Position int64 `json:"position"`

	// Step is how far the offset moved, signed: positive is the PDT stepping
	// ahead of the media's decode times, a forward step.
	Step time.Duration `json:"step"`

	// Changed is when the node placed the first segment at the new offset.
	Changed time.Time `json:"changed"`
}

// Type implements TimelineEvent.
func (e PDTOffsetChanged) Type() EventType { return EventPDTOffsetChanged }

// At implements TimelineEvent.
func (e PDTOffsetChanged) At() time.Time { return e.Changed }

func (e PDTOffsetChanged) isTimelineEvent() {}

// PDTMissing records a pulled track's media playlist listing a segment with no
// EXT-X-PROGRAM-DATE-TIME on the anchor that places every segment by it
// (ADR-0015, behaviour 3). Each such segment is refused pdt-missing; this row is
// the transition, appended once when the PDT goes missing and again only after
// a segment carrying one was listed in between, so a playlist that dropped its
// PDT for an hour is one row, as a stalled track's span is in SegmentsMissing.
//
// Stability: frozen
//
// Designed against: ING-15 (the hls-program-date-time anchor needs a PDT on
// every segment), MEDIA-2 (an input's faults are observable), ARC-3 (the
// positions the refusals cost are explained by the log, not by a counter
// alone).
type PDTMissing struct {
	// ConfigID and Track name which track's namespace the playlist belongs to.
	ConfigID ConfigID `json:"configID"`
	Track    TrackID  `json:"track"`

	// Detected is when the node refused the first segment with no PDT.
	Detected time.Time `json:"detected"`
}

// Type implements TimelineEvent.
func (e PDTMissing) Type() EventType { return EventPDTMissing }

// At implements TimelineEvent.
func (e PDTMissing) At() time.Time { return e.Detected }

func (e PDTMissing) isTimelineEvent() {}

// SpliceCue records one SCTE-35 cue of the channel's input: the section as it
// was sent, and where its splice point falls on the grid.
//
// The section is stored and not what it says, for InitRef's reason: what a
// manifest states about a cue is derived from it (internal/ads), and a
// derivation can be corrected later for a cue already logged.
//
// The row names no Configuration. A splice point is an instant on the channel
// wall clock, as a Programme's bounds are, and a cue announced before a
// reconfiguration still holds after it. A cue the sender repeats is one row, and
// a cancellation is a row of its own, since the log is never edited.
//
// Stability: frozen
//
// Designed against: AD-1 (the cue model), AD-3 and AD-4 (both manifests signal
// it), ARC-3 (a manifest's cues are a function of the log), HA-4 (two nodes
// render one cue alike), AD-5 and AD-6 (a guided ad break is derived from it).
type SpliceCue struct {
	// Splice is the splice point on the channel wall clock. For a section that
	// states no time, a splice_immediate or a cancellation, it is the
	// presentation instant of the picture the section arrived with.
	Splice time.Time `json:"splice"`

	// Section is the splice_info_section, table_id through CRC_32.
	Section []byte `json:"section"`

	// Announced is when the node logged the cue, before Splice by the sender's
	// pre-roll. A manifest for an earlier instant does not state it.
	Announced time.Time `json:"announced"`
}

// Type implements TimelineEvent.
func (e SpliceCue) Type() EventType { return EventSpliceCue }

// At implements TimelineEvent.
func (e SpliceCue) At() time.Time { return e.Announced }

func (e SpliceCue) isTimelineEvent() {}

// Timeline is the event log's seam: an in-process sink today, a Postgres table
// when HA is built, and — because the codec lives here rather than in each
// backend — an adapter an external team can write against three columns.
//
// Writes go through a fenced session for the same reason segment writes do (see
// WriteScope): the term is a property of a leadership, not of a row.
//
// Stability: frozen
//
// Designed against: ARC-3 (externalized timeline events), MEDIA-4 (the
// Configuration/Interval model this records), HA-3 (appends carry the writer's
// term), HA-4 (publishing the Timing lock is appending; adopting it is
// replaying), DRM-13 (the key-period history is as durability-critical as the
// media), and the checkpoints ride the same seam as the log so an externalized
// backend (HA) cannot supply the events and silently omit the watermark — the
// failure internal/output/origin.go documents. Reading the *events* back is the
// implementation's own surface — internal/timeline's QueryChannel and
// WatchRecords carry each event's scope, which the frozen event variants
// deliberately do not; those read verbs join this interface with the
// externalized backend that needs them (ARC-4).
type Timeline interface {
	// OpenAppend begins a fenced append session. It fails with ErrStaleTerm if
	// the scope's term is already superseded.
	OpenAppend(ctx context.Context, scope WriteScope) (TimelineAppender, error)

	// PublishPackaged advances a track's packaged-through watermark: the
	// newest grid position completed in the store. A lower position is
	// ignored rather than an error — a watermark that regressed would retract
	// what a client has fetched. It is a checkpoint beside the log rather
	// than a row because it moves once per segment per track, the one rate
	// ADR-0004 forbids the log to carry.
	PublishPackaged(scope WriteScope, track TrackID, through int64) error

	// PublishResolved advances a track's resolved-through checkpoint: the
	// newest grid position the packager's deadline backstop has ruled missing,
	// and at least the position the Configuration opened after (the
	// watermark's seed). Positions produced are the watermark's; a renderer
	// reads the newer of the two as what is closed. It is published on an
	// hls-program-date-time channel alone, whose positions are ruled on the
	// origin's live edge rather than the wall clock (ADR-0015), so a renderer
	// lists what was ruled instead of predicting it from a clock.
	// A lower position is ignored, as PublishPackaged's is: a ruling is never
	// taken back, which is what keeps a window and its gap marks from
	// retracting. A checkpoint for PublishPackaged's reason.
	PublishResolved(scope WriteScope, track TrackID, through int64) error

	// PublishBitrate records the peak and mean bit rate a track's segments
	// have actually weighed, in bits per second — the measurement that
	// corrects an operator's declared Bandwidth (see InitRef.Bandwidth). A
	// checkpoint, not a row, for PublishPackaged's reason.
	PublishBitrate(scope WriteScope, track TrackID, peak, average int) error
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
