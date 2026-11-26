package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"cuelang.org/go/cue/ast"
	"cuelang.org/go/cue/literal"
	"cuelang.org/go/cue/token"

	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// configHashLength is how much of the digest a ChannelConfig's hash keeps. It is
// short because its readers are humans reading a reconcile trace and an
// /api/streams body, and long enough that two of an operator's channel
// configurations colliding is not something anyone will meet.
const configHashLength = 8

// ChannelConfig is the operator-authored, declarative setup of one channel — the
// control plane, ADR-0011's naming guard included. It is never a
// "Configuration": that word names the media-plane packaging identity of
// ADR-0004, which is derived from the stream and lives in pkg/api as ConfigID.
//
// The M0 field set is what the shell consumes. Later milestones add ingest, DRM,
// ad and FAST fields under the same schema, precedence, and transactionality
// rules — and, because of Hash below, under the same restart semantics.
type ChannelConfig struct {
	// Template names the #ChannelTemplate this channel was built from, or is
	// empty. It survives into the snapshot rather than being consumed at load
	// time so an operator reading /api/config can see where a value came from.
	Template string `json:"template,omitempty"`

	// FirstRead says the composition root has applied the first read of this
	// channel's hls-pull inputs (ADR-0015, #1248): the source's segment
	// duration where the document left it to the source, and the declared
	// tracks the cap and the AUDIO groups leave out dropped from Inputs. It is
	// never the document's: Load leaves it false, and a channel with an
	// hls-pull input is held out of admission until it is true
	// (AwaitingFirstRead).
	FirstRead bool `json:"-"`

	// SourceSegmentDuration is the source's segment duration the first read
	// found (the EXTINF of its selected video renditions), set beside FirstRead
	// and never the document's. It sizes the silence threshold of a source
	// whose segments are longer than d: d/2 + 2·k·d with k = ceil(EXTINF / d)
	// (ADR-0015, #1285). Zero on every channel without an hls-pull input.
	SourceSegmentDuration Duration `json:"-"`

	// HeartbeatInterval is the cadence the channel's source reports liveness at.
	HeartbeatInterval Duration `json:"heartbeatInterval"`

	// Inputs are the single-program transport streams the channel binds, keyed by
	// the name the operator chose (ADR-0012).
	Inputs map[string]Input `json:"inputs,omitempty"`

	// SegmentDuration is the grid's d (TIME-1). Editing it is a new
	// Configuration and a restart.
	SegmentDuration Duration `json:"segmentDuration"`

	// FrameRate is the exact ratio the grid's frame rate is declared as —
	// "25", "30000/1001" — or empty. Empty is the ordinary case: a Configuration
	// is what the stream said it was. A channel that states it, and states a
	// resolution or a channel count on every track beside it, is a channel that
	// may open a Configuration before its first ingest and be on air on slate
	// (GEN-5); one that states none of it still fails by name at its start
	// deadline.
	FrameRate string `json:"frameRate,omitempty"`

	// ChunkDuration is the CMAF chunk target, delivery-only (PKG-2).
	ChunkDuration Duration `json:"chunkDuration"`

	// Window is the depth the node keeps and the most any manifest advertises:
	// DASH's timeShiftBufferDepth, and the number that sizes the ring behind it.
	Window Duration `json:"window"`

	// HLSWindow is how much of Window the HLS media and I-frame playlists list,
	// or zero for the default EffectiveHLSWindow derives (#1018).
	HLSWindow Duration `json:"hlsWindow,omitempty"`

	// PresentationDelay is the DASH documents' @suggestedPresentationDelay, or
	// zero for the derived one: 2·d, plus the playlists' T on an
	// hls-program-date-time channel (ADR-0015's 2026-10-31 amendment).
	PresentationDelay Duration `json:"presentationDelay,omitempty"`

	// Thumbnails opts the channel into PKG-12's tiled-JPEG image track
	// (ADR-0010). False is the default and the ordinary case.
	Thumbnails bool `json:"thumbnails"`

	// StartPolicy is what a declared track whose input never arrives does to the
	// channel at start.
	StartPolicy string `json:"startPolicy"`

	// PeriodPolicy is where a DASH MPD starts a Period: api.PeriodPerConfiguration
	// (the default) or api.PeriodPerInterval. It is live, and the writer records
	// the value in force on each Interval as it opens (api.IntervalOpened).
	PeriodPolicy string `json:"periodPolicy"`

	// AnchorSource is how the channel establishes its PTS-to-grid map
	// (ADR-0002).
	AnchorSource string `json:"anchorSource"`

	// Carriage is where this channel's video parameter sets travel: PKG-1's
	// codec-choice policy, per channel. See CarriageOutOfBand and
	// CarriageInband.
	Carriage string `json:"carriage"`

	// Filler is the always-on-channel policy: when slate stands in for a lost
	// input, what it looks like, and what a broken GOP does (GEN-7, GEN-1,
	// GEN-8). It is a struct and not a pointer because the block is never
	// absent — the schema defaults it whole, so every channel has one.
	Filler Filler `json:"filler"`

	// SwitchBack is what the redundancy arbiter does once a failed active input
	// is healthy again: SwitchBackManual or SwitchBackPreferred. The window a
	// preferred return is believed on is Filler.Hysteresis and not a field of
	// its own (ING-13, m3-contribution AD-5).
	SwitchBack string `json:"switchBack"`

	// Schedule is where the channel's planned Programmes come from
	// (DEMUX-12, internal/schedule), or nil for the generated hourly
	// schedule every channel without one has.
	Schedule *Schedule `json:"schedule,omitempty"`
}

// Schedule is one channel's planned-schedule source, decoded from the
// schema's #Schedule. One source per channel and no fallback chain: XMLTV is
// the only kind today, and an absent block is the hourly default.
type Schedule struct {
	XMLTV XMLTVSchedule `json:"xmltv"`
}

// XMLTVSchedule is an XMLTV file an operator's converter keeps rewritten.
type XMLTVSchedule struct {
	// File is the XMLTV document's absolute path.
	File string `json:"file"`

	// Channel is the XMLTV channel id whose <programme> entries are this
	// channel's: a file may carry several channels.
	Channel string `json:"channel"`

	// Refresh is how often the converter rewrites File. It has no default,
	// because the node cannot know it, and the schedule's staleness is judged
	// against it.
	Refresh Duration `json:"refresh"`
}

// Filler is one channel's slate policy, decoded from the schema's #Filler.
type Filler struct {
	// LossTimeout is how long a track may deliver nothing before it is filled.
	// Per track, not per channel: video present with audio gone fills audio only.
	LossTimeout Duration `json:"lossTimeout"`

	// Hysteresis is how long a recovered track must keep delivering before the
	// fill ends. Zero is legal and means no debounce.
	Hysteresis Duration `json:"hysteresis"`

	// MaxDuration is how long the channel may stay on filler before it is
	// declared dead and alarms (MON-11). Zero means never, which is the default:
	// a 24/7 channel with no deadline is the case this feature exists for.
	MaxDuration Duration `json:"maxDuration"`

	// Appearance is what the slate looks like (GEN-1).
	Appearance FillerAppearance `json:"appearance"`

	// GOPPolicy is what the packager does with a segment whose GOP arrived
	// broken (GEN-8): "short", "pad" or "splice". It is spelt GOPPolicy rather
	// than GopPolicy because the initialism is one the codebase capitalises
	// everywhere else it appears.
	GOPPolicy string `json:"gopPolicy"`
}

// FillerAppearance is the picture the slate carries. Everything that decides how
// the picture is *encoded* — resolution, framerate, codec — comes from the live
// Configuration instead, so that slate and live share one init segment (GEN-4).
type FillerAppearance struct {
	// Pattern is "bars" (SMPTE colour bars) or "color" (a flat fill).
	Pattern string `json:"pattern"`

	// Color is the flat fill as a six-digit RGB hex triple. It is read only when
	// Pattern is "color", and validated either way.
	Color string `json:"color"`

	// Overlay is the "No input HH:MM:SS" text and clock burnt into the slate.
	Overlay bool `json:"overlay"`
}

// Input is one single-program transport stream and the tracks it contributes.
type Input struct {
	Address Address `json:"address"`

	// Role is "active" or "standby" (ING-13, m3-contribution AD-5). The schema
	// defaults it to "active", so every input a document said nothing about is
	// one — which is why a channel that predates redundancy decodes to exactly
	// what it decoded to before.
	Role string `json:"role"`

	Tracks []Track `json:"tracks"`
}

// Standby reports whether this input is the passive half of a hot/standby pair.
//
// Stated as a predicate over the string rather than as a bool field, because
// the schema's vocabulary is open at the CUE layer's own edge: ING-7's hot/hot
// would be a third value, and a bool would have to be replaced rather than
// extended.
func (i Input) Standby() bool { return i.Role == InputStandby }

// The two roles, as the schema spells them.
const (
	InputActive  = "active"
	InputStandby = "standby"
)

// The two switch-back policies, as the schema spells them.
const (
	SwitchBackManual    = "manual"
	SwitchBackPreferred = "preferred"
)

// Address is where an input is read from. It is structured fields rather than a
// URL for the reason the schema states: a URL is one opaque leaf CUE cannot
// constrain.
//
// It is one struct against a schema that is a disjunction discriminated on
// Transport, so the fields of the transports a document did not declare are
// zero. That asymmetry is deliberate and is the same one TLSConfig carries: CUE
// holds the shape, so a field that belongs to another transport never reaches
// here at all, and a reader of this struct therefore only has to know which
// fields its own transport uses. Which transport a field belongs to is stated on
// the field.
type Address struct {
	Transport string `json:"transport"`

	// Host and Port are udp, rtp and SRT caller mode. A listener-mode SRT
	// input, an eRTMP publish and a CMAF-Ingest POST have no configured address
	// at all: the listener is node-level and the peer is learnt at connect.
	Host string `json:"host"`
	Port int    `json:"port"`

	// Interface is the interface the IGMP join happens on (ING-3).
	Interface string `json:"interface,omitempty"`

	// AllowSources is an optional SSM or ACL allowlist.
	AllowSources []string `json:"allowSources,omitempty"`

	// Mode is SRT's direction: "listener" or "caller" (ING-4).
	Mode string `json:"mode,omitempty"`

	// Latency is SRT's TSBPD delay.
	Latency Duration `json:"latency,omitempty"`

	// StreamID is SRT's routing key, matched exactly.
	StreamID string `json:"streamid,omitempty"`

	// PassphraseRef is this SRT input's own pre-shared key, and never carries
	// it (OPS-5).
	PassphraseRef *SecretRef `json:"passphraseRef,omitempty"`

	// App and StreamKeyRef are Enhanced RTMP's routing pair (ING-5): the
	// application name, which is not a secret, and the stream key, which is a
	// bearer credential and therefore a reference.
	App          string     `json:"app,omitempty"`
	StreamKeyRef *SecretRef `json:"streamKeyRef,omitempty"`

	// Republish is what a second publisher on one routing key does: "refuse"
	// keeps the incumbent, "replace" hands the channel over (MEDIA-2).
	Republish string `json:"republish,omitempty"`

	// Path is the CMAF-Ingest URL path prefix this input receives on (ING-14).
	Path string `json:"path,omitempty"`

	// URL, MaxBandwidth and AllowHosts are hls-pull's (ING-15, ADR-0015): the
	// master playlist the node pulls, the cap on a video rendition's BANDWIDTH
	// in b/s (0 is no cap), and the hosts besides the master's own that a
	// playlist may send a request to.
	URL          string   `json:"url,omitempty"`
	MaxBandwidth int      `json:"maxBandwidth,omitempty"`
	AllowHosts   []string `json:"allowHosts,omitempty"`
}

// SRT modes, as #Address.mode spells them. They are what checkRouting compares
// an input's declared direction against, so the loader's refusals name the word
// once rather than repeating it as a literal per branch.
//
// They are not shared with internal/ingest, which this comment used to claim.
// That package declares its own pair with the same two values (SRTModeListener
// and SRTModeCaller, srt.go) and compares a bare "listener" in Address.String
// (udp.go), so the vocabulary is held identical across three artifacts — the
// CUE enum, these constants, and that pair — by convention. Two more vocabularies
// have the same shape: the switch-back policies (redundancy.go) and the
// CMAF-Ingest auth modes (cmafingest.go).
//
// The duplication is structural and not an oversight to delete: this package
// imports internal/ingest for the transport registry, so the reverse import is
// a cycle, which limits.go's header and redundancy.go both state from the other
// side. The way out this tree has taken once is a leaf both sides import —
// internal/loss.Policy — and it was weighed for these three vocabularies and
// declined (#256): one package and one import edge buys the removal of one
// constant per family, which does not pay while the families are this small.
// Reconsider it at the fourth.
//
// What may not drift either way is the values. They are the CUE schema's enum
// and appear in every operator's document, so the names below are ours to move
// and the strings are not.
const (
	// SRTListener waits on the node's SRT door and routes by streamid.
	SRTListener = "listener"

	// SRTCaller dials out from this node and needs a peer of its own.
	SRTCaller = "caller"
)

// Track is one declared elementary stream: the name it is stored and served
// under, what it carries, and the bandwidth a manifest states for it.
type Track struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Bandwidth int    `json:"bandwidth"`

	// Language is the RFC 5646 tag a manifest states for this track, or empty.
	// Empty is rendered by omitting the attribute rather than by substituting
	// one: HLS's LANGUAGE and DASH's @lang are both optional, and a placeholder
	// standing in for a fact nobody has is what made a conformance run fail.
	Language string `json:"language,omitempty"`

	// PID disambiguates two streams of one kind within one input.
	PID *int `json:"pid,omitempty"`

	// Codec is an optional expectation, validated and never required. A
	// cold-started channel is the one reader that uses it rather than alarming
	// on it, because slate has to be coded as something (GEN-5).
	Codec string `json:"codec,omitempty"`

	// Resolution is a video track's declared coded size as "WIDTHxHEIGHT", and
	// Channels an audio track's declared channel count. Both are empty in the
	// ordinary case and are read only by the cold start, which has no stream to
	// discover them from.
	Resolution string `json:"resolution,omitempty"`
	Channels   int    `json:"channels,omitempty"`

	// Rendition binds a track of an hls-pull input to the rendition whose URI
	// contains it (ADR-0015). It is required there and refused anywhere else.
	Rendition string `json:"rendition,omitempty"`

	// Reference marks the video track whose IDR alone opens an Interval (TIME-8,
	// #1664). Unset on every track, the reference is the first video track the
	// channel declares, its inputs in name order. The loader refuses it on more
	// than one track name and on an audio track.
	Reference bool `json:"reference,omitempty"`
}

// ReferenceVideo is the name of the track this channel declared `reference:
// true`, or empty when it declared none. A standby input redeclares the actives'
// tracks, so a name marked on any input's declaration of it is the reference.
func (c ChannelConfig) ReferenceVideo() string {
	for _, name := range c.InputNames() {
		for _, track := range c.Inputs[name].Tracks {
			if track.Reference {
				return track.Name
			}
		}
	}
	return ""
}

// Codecs lists the codecs a track may declare an expectation of, in schema order,
// paired with the kind each one carries. The pairing is what makes a declaration
// checkable: an operator who writes kind "video" and codec "aac" has made a typo,
// and a build that accepted it would alarm at runtime about a mismatch the
// document itself already contradicts.
//
// It is a function rather than a map variable because a package-level map is
// one any caller can write to.
func Codecs() map[string]string {
	return map[string]string{
		"avc":  "video",
		"hevc": "video",
		"aac":  "audio",
		"ac3":  "audio",
		"eac3": "audio",
	}
}

// ColdStartCodecs are the codecs this build can synthesise a Configuration for
// before any media has arrived, keyed by the track kind each one carries: AVC
// and HEVC video, and AAC audio, which are exactly the backends internal/slate
// has. Each list is in the schema's own order, because it is also the order an
// operator is offered the alternatives in when a declaration is refused.
//
// It is stated here for the reason SupportedAnchorSource is. The schema ships
// the whole codec vocabulary and this build implements three of it, so a channel
// that declared AC-3 and quietly got an AAC slate under a Configuration nothing
// could decode is refused at load rather than discovered at three in the
// morning. When hiav1 lands (GEN-9), these lists grow and the schema is
// untouched.
//
// A list per kind rather than a single codec, since GEN-2's hi265 landed and
// video has two of them. That is the whole of the shape change: the two readers
// below test membership where they tested equality, and a kind this build could
// synthesise nothing for would be an empty list rather than a missing key, so
// neither reader has to tell those apart.
//
// What it is not is a statement about what this build can *package*. Every
// codec in the schema is ingested, demuxed and served; these are only the ones a
// channel can be on air with before anything has arrived to be served.
func ColdStartCodecs() map[string][]string {
	return map[string][]string{
		"video": {"avc", "hevc"},
		"audio": {"aac"},
	}
}

// Rate is the frame rate this channel declared, as the exact ratio it wrote, and
// false for a channel that declared none.
//
// It parses rather than validates: the schema's pattern has already refused
// anything but a ratio of positive digit strings, so a value that does not parse
// here either overflows int64, which checkFrameRate refuses (#1738), or came from
// a document that did not pass through Load — the case the second return is for.
//
// It is a method on the document because two packages need the same number out of
// the same string — the loader, to judge the grid the rate and segmentDuration
// imply, and internal/channel, to build that grid at a cold start — and a rate
// parsed twice is two answers to what one field says.
func (c ChannelConfig) Rate() (api.Rational, bool) {
	if c.FrameRate == "" {
		return api.Rational{}, false
	}
	num, den, ratio := strings.Cut(c.FrameRate, "/")
	if !ratio {
		den = "1"
	}
	numerator, numErr := strconv.ParseInt(num, 10, 64)
	denominator, denErr := strconv.ParseInt(den, 10, 64)
	if numErr != nil || denErr != nil || numerator <= 0 || denominator <= 0 {
		return api.Rational{}, false
	}
	return api.Rational{Num: numerator, Den: denominator}, true
}

// DeclaresFormat reports whether this channel declared the whole of its media
// format: the grid's frame rate, and for every track it declares, the coded size
// or the channel count its parameter sets are built from.
//
// It is the distinction between a channel that may go on air before its first
// ingest and one that must still fail by name at its start deadline (GEN-5), and
// it is deliberately a property of the document rather than of a policy field.
// The start deadline exists because a node started before media arrives cannot
// know what ladder it would be serving; a channel that wrote the ladder down has
// answered that, and one that did not has not.
//
// Whole, because half a declaration is not one — the loader refuses a partial
// one by name, so a channel reaching here either declared all of it or none.
func (c ChannelConfig) DeclaresFormat() bool {
	stated, missing := c.formatLeaves("")
	if len(stated) == 0 || len(missing) > 0 {
		return false
	}
	synthesisable := ColdStartCodecs()
	for _, name := range c.InputNames() {
		for _, track := range c.Inputs[name].Tracks {
			if track.Codec != "" && !slices.Contains(synthesisable[track.Kind], track.Codec) {
				return false
			}
		}
	}
	return true
}

// formatLeaves splits the cold-start declaration into the leaves this channel
// stated and the ones it left out, both as configuration paths under prefix.
//
// The codec is not one of them, in either list. It is an expectation every
// channel may already carry for its own reasons, so counting it as evidence of
// a cold-start declaration would turn today's ordinary "codec: avc" into a
// channel that suddenly owes a resolution.
func (c ChannelConfig) formatLeaves(prefix string) (stated, missing []string) {
	record := func(path string, declared bool) {
		if declared {
			stated = append(stated, path)
			return
		}
		missing = append(missing, path)
	}

	record(prefix+"frameRate", c.FrameRate != "")
	for _, name := range c.InputNames() {
		for i, track := range c.Inputs[name].Tracks {
			path := fmt.Sprintf("%sinputs.%s.tracks[%d]", prefix, name, i)
			if track.Kind == "audio" {
				record(path+".channels", track.Channels != 0)
				continue
			}
			record(path+".resolution", track.Resolution != "")
		}
	}
	return stated, missing
}

// AnchorArrivalTime is ADR-0002's fallback: the anchor is a GOP-start IDR's
// wall-clock arrival, snapped to a grid boundary. It is the only source in the
// hierarchy that is not reproducible on another node — two NTP-synced packagers
// agree unless their arrival of the same IDR straddles a boundary, and then they
// differ by exactly one segment for the life of the anchor.
const AnchorArrivalTime = "arrival-time"

// AnchorCMAFIngestTfdt is ADR-0002's deterministic source, and the one this
// build implements beside the fallback: the anchor is the fragment's own tfdt
// divided by the segment duration, exactly (ING-14, m3-contribution AD-6).
//
// It is reproducible on another node because the position is a division of two
// integers the encoder chose — its own tfdt, and the segment duration the
// operator configured it against — so two packagers reading the same
// contribution feed number the same fragment identically with nothing to
// synchronise (HA-4). That is what the nondeterminism series reading 0 on such
// a channel states.
//
// It requires a declared media format: the grid is built from frameRate before
// the first fragment arrives and nothing on this path estimates a rate, so
// checkChannels refuses a channel that asked for it without one.
const AnchorCMAFIngestTfdt = "cmaf-ingest-tfdt"

// AnchorHLSProgramDateTime is the deterministic source of a pulled input
// (ING-15, ADR-0015): a segment's position is its tfdt shifted by the playlist's
// EXT-X-PROGRAM-DATE-TIME. checkChannels admits it only on a channel whose
// inputs are all hls-pull, with a declared media format, as the inherited
// timeline it shares with AnchorCMAFIngestTfdt needs.
//
// On it, segmentDuration may be left to the source: see
// SegmentDurationUnresolved.
const AnchorHLSProgramDateTime = "hls-program-date-time"

// CarriageOutOfBand is PKG-1's encrypted/FairPlay/Safari path: avc1 and hvc1,
// with the parameter sets in the avcC and hvcC of the sample entry and never
// between the access units. It is the default, and it is the carriage every
// Configuration this project opened before the field existed was built with.
const CarriageOutOfBand = "out-of-band"

// CarriageInband is PKG-1's resilient-live path: avc3 and hev1, with no
// parameter sets required in the decoder configuration and the sets riding in
// every sync sample instead.
//
// It is what makes a parameter-set change absorbable. Under out-of-band
// carriage the sets are in the init, so any change to them is a change to the
// init and therefore a Configuration (TIME-6); under inband carriage the init
// does not carry them, so a change that alters no init-defining field alters
// no byte the player has to re-initialise for (ADR-0004,
// m3-contribution AD-8).
//
// What is *not* enforced here: PKG-1 reserves out-of-band for encrypted
// content, and this configuration has no content-encryption field to refuse
// the combination against. The rule is in the schema comment beside the field
// and the refusal is owed to the DRM epic.
const CarriageInband = "inband"

// SupportedAnchorSources are the anchor sources this build implements, in the
// schema's own order. The rest of ADR-0002's hierarchy is declared, validated
// and refused — a channel that asked for TEMI and silently got arrival-time
// anchoring would be a channel whose determinism claim is false.
//
// It is three now, and the two after the fallback are deterministic: the metric
// ADR-0002 asks for exists to say which channels stop carrying the ±1-segment
// straddle risk as the in-stream sources land, and cmaf-ingest-tfdt (ING-14) and
// hls-program-date-time (ING-15) are the first of them to land. A channel is
// offered all three by name when it asks for another, in this order, because it
// is the order the schema lists them in and an operator reading the message is
// reading their own document's vocabulary.
//
// A slice rather than a constant, and it is deliberately not exported as a
// membership test: the one caller is checkChannels, and a predicate here would
// be a second place for "this build implements it" to be decided.
var SupportedAnchorSources = []string{AnchorArrivalTime, AnchorCMAFIngestTfdt, AnchorHLSProgramDateTime}

// SegmentDurationUnresolved reports whether this channel's d is still the
// source's to state: the hls-program-date-time anchor, or arrival-time with an
// hls-pull input (#2362), with no segmentDuration written, before the first
// playlist read (ADR-0015). The schema gives d no default there, so it decodes
// as zero; a written zero is refused at load.
//
// The first read resolves it by loading the document again with one more layer,
// channels.<id>.segmentDuration, which every load-time check reading d then runs
// on. Until then those checks are skipped and Hash refuses the channel: its
// digest would change at the read.
func (c ChannelConfig) SegmentDurationUnresolved() bool {
	if c.SegmentDuration != 0 {
		return false
	}
	return c.AnchorSource == AnchorHLSProgramDateTime || c.AnchorSource == AnchorArrivalTime && c.pulled()
}

// pulled reports whether the channel has an hls-pull input.
func (c ChannelConfig) pulled() bool {
	for _, input := range c.Inputs {
		if input.Address.Transport == ingest.TransportHLSPull {
			return true
		}
	}
	return false
}

// AwaitingFirstRead reports whether this channel has an hls-pull input whose
// first read has not been applied yet. Until it has, the channel's d may be
// unresolved and its track set is the declared one, not the selected one, so
// admission holds it out before taking its digest (#1248, decision 1 and 2 of
// the lead on that issue).
func (c ChannelConfig) AwaitingFirstRead() bool {
	return !c.FirstRead && c.pulled()
}

// CheckSelection is the loader's track-name rule run on a channel whose first
// read has dropped the tracks its caps leave out: a standby left with part of
// its actives' video set is refused by name, as Load refuses that shape written
// by hand (#1248, B2 of its review).
func (c ChannelConfig) CheckSelection(id string) error {
	if fields := checkTrackNames(c, "channels."+id+"."); len(fields) > 0 {
		return &Error{Fields: fields}
	}
	return nil
}

// InputNames lists a channel's inputs in a stable order, so a track set, a trace
// and a log line all agree about which input comes first.
func (c ChannelConfig) InputNames() []string {
	names := make([]string, 0, len(c.Inputs))
	for name := range c.Inputs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// ProjectedWindowBytes is roughly how much media one window of this channel is,
// summed over every declared track: the ladder's declared bandwidth times the
// window. It is what turns "a large window on a RAM-only node" from a mystery
// OOM into a startup warning (OPS-7).
//
// It is a projection and not a measurement, and the distinction is the reason it
// is safe to compute here at all. bandwidth is what the operator who built the
// ladder declared, not what the encoder is sending — the manifest already treats
// it that way — so this number is wrong by however wrong that declaration is.
// That is fine for the one thing it is for: an operator who has asked a node
// with 8 GiB to hold 40 GiB of ring does not need the estimate to be within 10%
// to want to know.
//
// Zero is returned for a channel with no declared tracks, which is a channel
// whose ring size nothing can be said about rather than a channel that needs no
// RAM.
func (c ChannelConfig) ProjectedWindowBytes() int64 {
	var bitsPerSecond int64
	for _, name := range c.InputNames() {
		for _, track := range c.Inputs[name].Tracks {
			bitsPerSecond += int64(track.Bandwidth)
		}
	}
	if bitsPerSecond <= 0 {
		return 0
	}
	return bitsPerSecond / 8 * int64(c.Window.Duration().Seconds())
}

// Hash is the whole restart decision. Reconcile compares the hash of a channel's
// old and new configuration: equal means untouched and unnotified, different
// means restart that channel and only that channel — which is how NFR-4's
// isolation claim becomes a diff rather than care. A channel with an hls-pull
// input has a decision before this one: an edit of its anchorSource,
// segmentDuration, window or pulled input is rejected, not restarted (see
// LiveFields).
//
// Every field is folded in explicitly, with its name, so that adding a field and
// forgetting to hash it is caught by the reflective test beside this file rather
// than by a channel that quietly ignores a configuration change.
func (c ChannelConfig) Hash() string {
	return c.hash(true)
}

// RestartHash is the same digest with the fields a running channel reads *live*
// left out, so that reconcile can tell "this edit needs the pipeline rebuilt"
// from "this edit is already in effect". Equal RestartHash with a changed Hash
// is the update case: nothing is torn down, and the channel's own record picks
// up the new snapshot. A channel with an hls-pull input has one exception,
// stated at LiveFields.
//
// LiveFields is the whole difference and it is five fields today — window,
// hlsWindow, presentationDelay, periodPolicy and schedule. A field belongs there only if every consumer
// resolves it from config.Store per use; window qualifies because all of its
// consumers do, except on a channel with an hls-pull input (internal/output's
// channelWindow per request, internal/store's Retention per sweep, the
// thumbnail stage's floor on each jump; the pulled source's playlist bound,
// internal/channel's playlistEntries, is built when the pipeline is) and it is
// the knob Phase 5 exists to make turnable,
// hlsWindow and presentationDelay because their one consumer each, internal/output's
// HLS window and DASH delay lookups, does too, periodPolicy because its one consumer, the writer, reads it as each
// Interval opens, and schedule because the channel's poll loop reads it at each
// poll and /api/streams per request (internal/schedule's Followed; the
// user's decision on #1423 that an EPG edit interrupts no media).
//
// **The name is not MediaHash**, which is what the structure outline asked for,
// and the rename is the point rather than a preference. The question this
// answers is "does this edit need the pipeline rebuilt", and heartbeatInterval
// is not a media property but does need one — internal/channel's stages capture
// it at construction (stages.go), so an edit treated as an update would be an
// edit that silently did nothing. A hash named for media invites exactly that
// mistake, the same way ProducedThrough invited it against SegmentProduced: one
// word for two facts is how the next reader derives the wrong conclusion. What
// keeps this honest is not the name, though — it is that a new field is
// *restart-affecting by default*, because hash() folds everything in unless it
// is named in LiveFields, and the reflective test beside this file fails on a
// field neither hash covers.
func (c ChannelConfig) RestartHash() string {
	return c.hash(false)
}

// DefaultHLSWindowSegments is the number of segments an HLS media playlist lists
// when hlsWindow is unset: the user's decision on #1018 (2026-10-14), in the
// shape of MediaLive's "Num segments" beside "Keep segments".
const DefaultHLSWindowSegments = 15

// EffectiveHLSWindow is the span the HLS media and I-frame playlists list:
// HLSWindow when set, otherwise DefaultHLSWindowSegments × SegmentDuration,
// clamped to Window either way, since no manifest lists more than the node
// keeps. The loader refuses an explicit value above Window, so the clamp only
// ever shortens the default. Unset on an unresolved d it is zero, which nothing
// reads: the channel is not built before its first playlist read.
func (c ChannelConfig) EffectiveHLSWindow() time.Duration {
	hls := time.Duration(c.HLSWindow)
	if hls <= 0 {
		hls = DefaultHLSWindowSegments * time.Duration(c.SegmentDuration)
	}
	return min(hls, time.Duration(c.Window))
}

// LiveFields names the ChannelConfig fields a running channel re-reads from the
// live snapshot, in the JSON spelling an operator sees. It is exported so the
// test that pins RestartHash against Hash can state the difference as data
// rather than as a second copy of the list.
//
// Being in it makes an edit in effect without a rebuild on every channel but one
// with an hls-pull input. There the first read depends on window, anchorSource,
// segmentDuration and the pulled input, so an edit of any of them (window is the
// only live field among them) loads the channel awaiting a first read, and
// reconcile rejects it before either hash is compared (AwaitingFirstRead; hub's
// awaitingFirstRead; cmd/open-origin's pulledKey). The running channel is stopped
// and is off air until its read applies and a reapply starts it again. The other
// four live fields stay updates on such a channel.
func LiveFields() []string {
	return []string{"window", "hlsWindow", "presentationDelay", "periodPolicy", "schedule"}
}

func (c ChannelConfig) hash(includeLive bool) string {
	if c.SegmentDurationUnresolved() {
		// ADR-0015: the source's d is written into the resolved configuration
		// before the digest is taken. A digest of the unresolved channel would
		// change at the first read, so taking one is a caller's defect.
		panic("config: the digest of a channel whose segmentDuration is its source's was taken before " +
			"its first playlist read resolved it")
	}
	digest := sha256.New()
	// A hash.Hash never fails a write; the results are discarded explicitly
	// rather than silently.
	_, _ = fmt.Fprintf(digest, "template=%s\n", c.Template)
	// Folded only when set, so every channel without an hls-pull input keeps
	// the hash it had before the first read existed.
	if c.FirstRead {
		_, _ = fmt.Fprintf(digest, "firstRead\n")
	}
	if c.SourceSegmentDuration != 0 {
		_, _ = fmt.Fprintf(digest, "sourceSegmentDuration=%s\n", c.SourceSegmentDuration)
	}
	_, _ = fmt.Fprintf(digest, "heartbeatInterval=%s\n", c.HeartbeatInterval)
	_, _ = fmt.Fprintf(digest, "segmentDuration=%s\n", c.SegmentDuration)
	_, _ = fmt.Fprintf(digest, "chunkDuration=%s\n", c.ChunkDuration)
	_, _ = fmt.Fprintf(digest, "frameRate=%s\n", c.FrameRate)
	if includeLive {
		_, _ = fmt.Fprintf(digest, "window=%s\n", c.Window)
		// Folded only when set, as thumbnails is below, so a channel that does
		// not write it keeps the hash it had before the field existed.
		if c.HLSWindow != 0 {
			_, _ = fmt.Fprintf(digest, "hlsWindow=%s\n", c.HLSWindow)
		}
		if c.PresentationDelay != 0 {
			_, _ = fmt.Fprintf(digest, "presentationDelay=%s\n", c.PresentationDelay)
		}
		// The same, for a value other than the default.
		if c.PeriodPolicy != "" && c.PeriodPolicy != api.PeriodPerConfiguration {
			_, _ = fmt.Fprintf(digest, "periodPolicy=%s\n", c.PeriodPolicy)
		}
	}
	_, _ = fmt.Fprintf(digest, "startPolicy=%s\n", c.StartPolicy)
	_, _ = fmt.Fprintf(digest, "anchorSource=%s\n", c.AnchorSource)
	_, _ = fmt.Fprintf(digest, "carriage=%s\n", c.Carriage)
	_, _ = fmt.Fprintf(digest, "filler.lossTimeout=%s\n", c.Filler.LossTimeout)
	_, _ = fmt.Fprintf(digest, "filler.hysteresis=%s\n", c.Filler.Hysteresis)
	_, _ = fmt.Fprintf(digest, "filler.maxDuration=%s\n", c.Filler.MaxDuration)
	_, _ = fmt.Fprintf(digest, "filler.appearance.pattern=%s\n", c.Filler.Appearance.Pattern)
	_, _ = fmt.Fprintf(digest, "filler.appearance.color=%s\n", c.Filler.Appearance.Color)
	_, _ = fmt.Fprintf(digest, "filler.appearance.overlay=%t\n", c.Filler.Appearance.Overlay)
	_, _ = fmt.Fprintf(digest, "filler.gopPolicy=%s\n", c.Filler.GOPPolicy)
	_, _ = fmt.Fprintf(digest, "switchBack=%s\n", c.SwitchBack)
	// Folded only when set, so a channel that does not opt in keeps the hash it
	// had before the field existed.
	if c.Thumbnails {
		_, _ = fmt.Fprintf(digest, "thumbnails=%t\n", c.Thumbnails)
	}
	// The same for schedule: a channel on the hourly default keeps its hash. It
	// is a live field (#1423), folded here rather than in the block above so
	// that Hash keeps the value it had before it was one.
	if includeLive && c.Schedule != nil {
		_, _ = fmt.Fprintf(digest, "schedule=%s\n", c.Schedule.leaf())
	}

	// The inputs are folded in name order, and every leaf of every one of them:
	// an address the hash ignored would be an operator moving a channel to a new
	// multicast group and watching nothing happen.
	for _, name := range c.InputNames() {
		input := c.Inputs[name]
		_, _ = fmt.Fprintf(digest, "input=%s role=%s transport=%s host=%s port=%d interface=%s sources=%v\n",
			name, input.Role, input.Address.Transport, input.Address.Host, input.Address.Port,
			input.Address.Interface, input.Address.AllowSources)
		// The M3 leaves (#449). A reference is folded as the reference and never
		// as what it resolves to: this hash is in /api/config and the ETag, and a
		// secret leaves the process in no form (OPS-5). A value rotated behind an
		// unchanged reference is the per-generation resolve's to pick up (the
		// keyrings in cmd/open-origin), not a restart's.
		address := input.Address
		_, _ = fmt.Fprintf(digest,
			"  mode=%s latency=%s streamid=%q passphraseRef=%s app=%q streamKeyRef=%s republish=%s path=%q\n",
			address.Mode, address.Latency, address.StreamID, secretRefLeaf(address.PassphraseRef),
			address.App, secretRefLeaf(address.StreamKeyRef), address.Republish, address.Path)
		// The hls-pull leaves (ING-15), folded only when set, so every other
		// input keeps the hash it had before they existed.
		if address.URL != "" || address.MaxBandwidth != 0 || len(address.AllowHosts) > 0 {
			_, _ = fmt.Fprintf(digest, "  url=%q maxBandwidth=%d allowHosts=%q\n",
				address.URL, address.MaxBandwidth, address.AllowHosts)
		}
		for _, track := range input.Tracks {
			pid := "any"
			if track.PID != nil {
				pid = fmt.Sprintf("%d", *track.PID)
			}
			_, _ = fmt.Fprintf(digest,
				"  track=%s kind=%s bandwidth=%d pid=%s codec=%s language=%s resolution=%s channels=%d\n",
				track.Name, track.Kind, track.Bandwidth, pid, track.Codec, track.Language,
				track.Resolution, track.Channels)
			if track.Rendition != "" {
				_, _ = fmt.Fprintf(digest, "    rendition=%q\n", track.Rendition)
			}
			// Folded only when set, so a channel that declares no reference
			// keeps the hash it had before the field existed (#1664).
			if track.Reference {
				_, _ = fmt.Fprintf(digest, "    reference\n")
			}
		}
	}
	return hex.EncodeToString(digest.Sum(nil))[:configHashLength]
}

// leaf is a #Schedule as the config hash folds it: every field, by name.
func (s *Schedule) leaf() string {
	return fmt.Sprintf("xmltv{file=%q channel=%q refresh=%s}", s.XMLTV.File, s.XMLTV.Channel, s.XMLTV.Refresh)
}

// secretRefLeaf is a #SecretRef as the config hash folds it: both of its fields,
// by name, and nothing a resolution would read.
func secretRefLeaf(ref *SecretRef) string {
	if ref == nil {
		return "none"
	}
	return fmt.Sprintf("{env=%q file=%q}", ref.Env, ref.File)
}

// ChannelIDs lists the configured channels in a stable order, so that a
// snapshot, a trace, and an API body all agree about which channel comes first.
func (c *Config) ChannelIDs() []api.ChannelID {
	ids := make([]api.ChannelID, 0, len(c.Channels))
	for id := range c.Channels {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// applyTemplates resolves ADR-0011's template layer, in place, on the merged
// document and before validation: a channel that names a template gets the
// template's fields underneath its own.
//
// This is the same leaf-wise merge the precedence chain uses, one layer lower,
// rather than a CUE unification — for the same reason. Unification is
// commutative, so a template saying heartbeatInterval: "2s" and a channel saying
// "1s" would be a conflict instead of an override, and "a ChannelConfig is a
// template with overrides" would be false for every field a template made
// concrete. Resolving precedence first leaves CUE the job it is good at:
// checking one finished document.
func applyTemplates(document *ast.File) error {
	channels, ok := structAt(document.Decls, "channels")
	if !ok {
		return nil
	}
	templates, _ := structAt(document.Decls, "templates")

	var missing []FieldError
	for _, decl := range channels.Elts {
		field, ok := decl.(*ast.Field)
		if !ok {
			continue
		}
		name, ok := fieldKey(field)
		if !ok {
			continue
		}
		body, ok := field.Value.(*ast.StructLit)
		if !ok {
			continue
		}
		template, ok := templateName(body)
		if !ok {
			continue
		}

		definition, found := structAt(templates.Elts, template)
		if !found {
			missing = append(missing, FieldError{
				Path: "channels." + name + ".template",
				Msg:  fmt.Sprintf("no template named %q is defined", template),
			})
			continue
		}
		body.Elts = mergeDecls(definition.Elts, body.Elts)
	}

	if len(missing) > 0 {
		return &Error{Fields: missing}
	}
	return nil
}

// structAt finds the struct value of a named field among decls. A missing field,
// or one whose value is not a struct, reports false — the schema will say so far
// more clearly than this function could.
func structAt(decls []ast.Decl, name string) (*ast.StructLit, bool) {
	idx := indexOfField(decls, name)
	if idx < 0 {
		return &ast.StructLit{}, false
	}
	field, ok := decls[idx].(*ast.Field)
	if !ok {
		return &ast.StructLit{}, false
	}
	body, ok := field.Value.(*ast.StructLit)
	if !ok {
		return &ast.StructLit{}, false
	}
	return body, true
}

// templateName reads a channel's template: field, if it names one literally.
// Anything else — an expression, an interpolation — is left to the schema, which
// requires a concrete string.
func templateName(body *ast.StructLit) (string, bool) {
	idx := indexOfField(body.Elts, "template")
	if idx < 0 {
		return "", false
	}
	field, ok := body.Elts[idx].(*ast.Field)
	if !ok {
		return "", false
	}
	value, ok := field.Value.(*ast.BasicLit)
	if !ok || value.Kind != token.STRING {
		return "", false
	}
	name, err := literal.Unquote(value.Value)
	if err != nil {
		return "", false
	}
	return name, true
}
