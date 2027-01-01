package api

import "time"

// ChannelID names one channel: the operator's identity for a stream, the first
// element of every storage key, and the key /api/streams reports state under.
//
// Stability: frozen
//
// Designed against: ARC-1 (keys are channel/{configID}/{track}/$Number$), HA-3
// (a fenced write session is scoped to one channel), MON-14 (per-channel state
// for load-balancer steering), ADR-0011 (the operator names it in a
// ChannelConfig, and that name is the one used everywhere else).
type ChannelID string

// ConfigID is the media Configuration's version: a monotonically increasing
// number that is also the storage namespace (ADR-0004). A new Configuration
// begins on any change that cannot be absorbed inband — a framerate or segment
// duration change, a track added or removed, an init-requiring codec change —
// and starts a new grid and a new namespace.
//
// It is deliberately not the operator's ChannelConfig: this is derived from the
// stream at runtime, and ADR-0011's naming guard keeps the two words apart.
//
// Stability: frozen
//
// Designed against: MEDIA-4 (every segment tagged {configID, intervalID}),
// ARC-1 (configID is the key namespace and the monotonicity scope), TIME-6
// (format adoption's versioned URL space is this number).
type ConfigID uint64

// TrackID names one track within a Configuration — a video rendition, an audio
// language, a subtitle track. It is a name rather than an index because it
// appears in URLs and storage keys, where a renumbering would move bytes.
//
// Stability: frozen
//
// Designed against: MEDIA-1 (one normalized media model across stages), ARC-1
// (the {track} element of the storage key), PKG-7 (multi-track grouping within
// one segment addresses tracks by name).
type TrackID string

// TrackRef is a track's absolute address: which channel, which Configuration,
// which track. It exists on the read side only — a write happens inside a
// session that already carries the channel and the ConfigID, so a write call
// names a bare TrackID (see WriteScope when the store contracts land).
//
// Stability: frozen
//
// Designed against: ARC-1 (read across tiers resolves through one address),
// ARC-2 (harvest reads ranges over a channel/config/track), OUT-7 (a reader
// addresses a segment that a writer may still be appending to).
type TrackRef struct {
	Channel  ChannelID
	ConfigID ConfigID
	Track    TrackID
}

// CodecID identifies a codec in open-origin's own vocabulary rather than a
// library's. That indirection is the point: a parsed third-party codec struct in
// this package would put its upstream's release cadence on our public surface
// (NFR-10), so a Configuration's codec identity travels as one of the constants
// below and the raw bytes travel in ParamSets.
//
// Stability: frozen
//
// Designed against: MEDIA-1 (the shared media model names codecs itself), NFR-10
// (volatile upstream types stay behind internal adapters), GEN-1 (slate
// selection is a comparison on this value), ADR-0014 (av1 joins the set without
// a signature change).
type CodecID string

// The codec identities the node needs. The strings are stable: they appear
// in timeline events, in effective-config renderings, and in storage keys, so
// renaming one is a breaking change even though the type is just a string.
const (
	CodecAVC  CodecID = "avc"
	CodecHEVC CodecID = "hevc"
	CodecAV1  CodecID = "av1"
	CodecAAC  CodecID = "aac"
	CodecAC3  CodecID = "ac3"
	CodecEAC3 CodecID = "eac3"
)

// ParamSets is a parameter-set epoch: the codec, and the raw unparsed records
// that open it — SPS/PPS/VPS, an AudioSpecificConfig, an AV1 sequence header.
//
// "Parameter set" names what opens an epoch rather than what every record is.
// A video epoch also carries the two SEI messages that describe the init rather
// than a picture — mastering display colour volume and content light level
// (DEMUX-13) — because those decide the boxes an init segment holds and
// therefore decide, exactly as an SPS does, whether the Configuration in force
// is still the one the stream is sending.
//
// Records are bytes because this package parses nothing (see the package
// charter). The packager hands them to mp4ff; nothing in between has to
// understand them.
//
// Stability: frozen
//
// Designed against: MEDIA-1 (the one normalized media model), DEMUX-3
// (parameter-set state machine, inband vs adoption), GEN-1 (slate and live share
// one init because the slate is generated from these records), DEMUX-13 (a
// video epoch's records carry the MDCV and CLL SEI, since they decide the
// init's mdcv and clli boxes), ADR-0004 (an init-requiring change is what
// starts a new Configuration), ADR-0014 (AV1 sequence headers ride the same
// field).
type ParamSets struct {
	// Codec is the epoch's codec identity.
	Codec CodecID `json:"codec"`

	// Records are the init-defining records themselves, in the order the
	// bitstream carried them, each one raw and unparsed. The order is part of
	// the value: two epochs are the same epoch when their records are equal as
	// an ordered sequence of byte strings, so a producer that emitted the same
	// records in a different order would open a Configuration for nothing.
	Records [][]byte `json:"records"`
}

// MediaUnit is the single normalized unit every stage exchanges: one access unit
// or PES payload, with the timing and framing facts the pipeline needs and
// nothing else.
//
// Parameter sets ride inline, on the one unit that opens their epoch, and are
// nil on every other unit. That is what makes the stream self-describing: the
// ADR-0004 "init-requiring change starts a new Configuration" test is a
// comparison between the incoming ParamSets and the active one, evaluated at
// exactly one point, with no second channel to correlate and no window in which
// a fetched snapshot has already advanced. The corpus sketch's ParamSetChange
// bool is deliberately absent — ParamSets != nil carries the same signal, and
// one field cannot disagree with another.
//
// Stability: frozen
//
// Designed against: MEDIA-1 (five interfaces depend on this shape), ING-6
// (arrival time carried separately from media decode times), ING-8 (every
// transport normalizes into this), DEMUX-3 (parameter-set epochs), TIME-8 (the
// timing anchor is a map from PTS onto the grid, so PTS stays the source's own),
// ADR-0004 (Configuration boundaries are decided from these fields), DEMUX-1 and
// DEMUX-10 (the encoder's signalled discontinuity carried apart from the
// transport's detected ones).
type MediaUnit struct {
	// TrackID names the track this unit belongs to.
	TrackID TrackID

	// Payload is the access unit or PES payload, unparsed.
	//
	// It is handed over with the unit: once the unit is sent, its producer
	// neither writes into these bytes nor reuses their storage, and whoever
	// receives the unit only reads them. That is what lets the packager put a
	// payload into a fragment as it is rather than copying it, and the bytes may
	// be shared — a SlateGenerator returns the same payload for every repeat of
	// a frame.
	Payload []byte

	// PTS and DTS are the source's own presentation and decode timestamps, in
	// the track's timescale. They are never rewritten to grid time: the timing
	// anchor maps them onto the grid, and that map belongs to the interval, not
	// to the unit (TIME-8).
	PTS, DTS int64

	// ArrivalTS is when the unit reached the process, on the wall clock. It is
	// kept apart from PTS/DTS because anchoring snaps arrival to the grid while
	// media time stays the encoder's (TIME-8, ING-6).
	ArrivalTS time.Time

	// RandomAccess marks a unit a decoder can start at — an IDR, an audio frame.
	RandomAccess bool

	// Discontinuity marks a break in the source's timeline that the demuxer
	// detected. Classification into conceal / re-anchor / reconfigure is
	// ADR-0008's job downstream, not this flag's.
	Discontinuity bool

	// SignalledDiscontinuity marks a unit whose source said its timeline
	// breaks here: a transport stream's discontinuity_indicator on the PCR
	// PID, latched from whichever of its packets carries it, adaptation-only
	// ones included, and set on the next unit every declared track opens, since
	// a time base is the program's (dev-1124). The indicator on any other PID,
	// which only lets that PID's continuity counter jump, sets nothing, and
	// neither does anything the demuxer only detected (a lost packet, a
	// silence). Discontinuity is set too, so it stays every break; this is the
	// one an encoder vouches for, which the stage can act on at a step loss
	// alone would be concealed at.
	//
	// Designed against: DEMUX-1 (the discontinuity_indicator is read), DEMUX-10
	// (the encoder's signal kept apart from the transport's detected breaks).
	SignalledDiscontinuity bool

	// Duration is how long the unit decodes for, in DTS's timescale, when its
	// source states it, and zero when it does not. A CMAF fragment's trun
	// states every sample's; a transport stream states none, so its units
	// learn theirs only from the next unit's DTS. On an inherited timeline the
	// packager completes a position on the unit whose stated end reaches the
	// next position, rather than waiting for that position's first unit: a
	// source that delivers whole segments would otherwise give each one only
	// d past its end before the deadline (dev-1266).
	//
	// Designed against: ING-14 (the CMAF-Ingest door's timeline is the
	// encoder's), PKG-5 (the deadline backstop counts from a position's end).
	Duration int64

	// ParamSets is non-nil exactly on the unit that opens a new parameter-set
	// epoch, and nil on every other unit.
	ParamSets *ParamSets

	// Cues are the SCTE-35 splice_info_sections that reached the demuxer since
	// this track's previous unit, each whole from its table_id through its
	// CRC_32, in arrival order, and nil on almost every unit.
	//
	// They ride on a unit because a cue's splice time is a PTS on the unit's own
	// 33-bit clock: whatever maps the unit's PTS onto the grid maps the cue's,
	// so the two cannot be placed by different anchors. A track that shares no
	// clock with its cues carries none.
	//
	// Designed against: DEMUX-7 (the raw section is delivered), AD-2 (the splice
	// time is mapped relative to the running media clock).
	Cues [][]byte
}
