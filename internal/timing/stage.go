package timing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The anchoring stage is the first half of the channel's write chain, and its
// contract with the second half is GridUnit: one api.MediaUnit carried verbatim,
// plus the grid position it landed on.
//
// Splitting the trunk here is what makes each half testable without the other.
// Anchoring is <-chan api.MediaUnit to <-chan GridUnit, so ADR-0002's arithmetic
// is goldenable as plain text with no fMP4 in the loop; packaging is <-chan
// GridUnit to bytes, so PKG-15's box diff runs off a frozen GridUnit fixture with
// no ingest at all.
//
// api.MediaUnit cannot serve as that contract: it carries no grid position, and
// no source timestamp is rewritten to grid time (the build's choice, dev-1254). So
// the unit travels untouched and the grid position travels beside it.

// MPEG2TSTimescale is the 90 kHz clock every MPEG-2 TS timestamp is counted in
// (DEMUX-4). It is the default source timescale, and naming it beats a 90000 in
// three call sites.
const MPEG2TSTimescale int64 = 90000

// FLVTimescale is the millisecond clock an FLV tag's timestamp is counted in
// (FLV E.4.1), and so Enhanced RTMP's: internal/ingest's ERTMPTimescale is
// this constant, and SourceTimescale is it on that door and on no other
// (internal/config's checkTimescales keeps a channel to one clock).
const FLVTimescale int64 = 1000

// ptsWrap is the modulus of a 33-bit MPEG-2 TS timestamp (DEMUX-4): the clock
// rolls over every 2^33 ticks, 26.5 hours at 90 kHz. internal/demux reads PTS
// and DTS on it and this stage unwinds the rollover (see unwrap).
const ptsWrap int64 = 1 << 33

// Reporter is the slice of monitoring this stage needs: whether a timestamp can
// be trusted, how source time relates to arrival time, and whether the latest
// audio and video presentation instants agree.
//
// It is declared here rather than imported from internal/monitor for the same
// reason internal/packager declares its own — internal/monitor depends on
// internal/hub, which builds this package's stages, so importing it would close
// a cycle.
type Reporter interface {
	// PTSImplausible reports a unit this stage refused to place: its own PTS
	// implied a grid position too far from where its wall-clock arrival says it
	// belongs to be an ordinary jitter or drift, or its two timestamps or its
	// neighbours say its own is corrupt (offsetImplausible, releaseConcealed,
	// dev-727), or it sits on the decode time its track placed last and opens no
	// new parameter-set epoch (dev-1702, dev-1715), on any input but Enhanced RTMP,
	// which passes the repeat on and counts it on
	// open_origin_ingest_dts_repeats_total (dev-1786). A refused unit is dropped
	// rather than packaged, which is what keeps a single corrupted timestamp
	// from becoming the store's high-water mark for the life of the
	// Configuration.
	PTSImplausible(track api.TrackID, seg int64)

	// UnitsUnanchorable reports a unit of a *corroborated* timeline shift this
	// stage would not act on, because the track it arrived on cannot break the
	// channel anchor and could not be given an anchor of its own either, and a
	// unit of a ladder leg outside the band, its keyframes opening no position
	// the channel's map gives them (band, dev-1262).
	//
	// It is not PTSImplausible and the difference is the whole reason it exists
	// (dev-233). That counter says the timestamps disagree with when they arrived,
	// which is a fact about the feed. This one says the timestamps agree with
	// each other, ADR-0008 judged them a real continuing shift, and this node
	// dropped the media anyway — a fact about the node. An operator who reads
	// the two as one series is told to go and look at an encoder that is
	// working.
	UnitsUnanchorable(track api.TrackID, seg int64)

	// IngestClockSkew reports signed PTS-derived grid time minus arrival time.
	IngestClockSkew(track api.TrackID, skew time.Duration)

	// AVDrift reports the absolute distance between the latest reference audio
	// and video units' clock skews, the video's read on its decode time, so a
	// synced feed reads none whatever its picture reorder (dev-2116).
	AVDrift(drift time.Duration)

	// TrackOffset reports how far the track's map places a timestamp from where
	// the reference track's places it, later positive (dev-2356): a map of its own
	// or a follow puts the track that far off its reference, and the reference,
	// on the channel anchor, reads 0. Arrival-time anchors only; on the PDT
	// anchor the hls-pull door reports it (ingest.Reporter.TrackOffset).
	TrackOffset(track api.TrackID, offset time.Duration)

	// PTSResidual reports a placed video frame's distance from its slot on the
	// grid's frame lattice: signed, early negative (dev-1259, residual.go).
	PTSResidual(track api.TrackID, residual time.Duration)

	// FrameNoise reports a video track's frame-to-frame noise σ, estimated from
	// the moving range of its residuals; 0 before its first frame is placed.
	FrameNoise(track api.TrackID, sigma time.Duration)

	// JumpWithinNoise reports a jump the stage judged that the track's noise
	// band, 3σ/√N over the N frames judged, would have absorbed (the shadow
	// counter). The jump stands: the band is measured, never gating.
	JumpWithinNoise(track api.TrackID)

	// DTSRepeated reports a unit on the decode time its track placed last,
	// passed on at the FLV door, where a sender's muxer clamps a late frame's
	// stamp to the last one it wrote (place, dev-1786). Every other door refuses
	// it on PTSImplausible.
	DTSRepeated(track api.TrackID)

	// TimingInvariantViolated adds n to the judgements at which one of the
	// stage's state invariants did not hold (invariants.go, dev-1678): after each
	// unit forward takes, and once when the stage stops (abandon, dev-1763). n is
	// 0 for each invariant as a checking stage starts, so the series exists
	// from then.
	TimingInvariantViolated(invariant string, n int)

	// Dropped reports n units lost on an edge of the pipeline. This stage
	// reports on two: ReanchorEdge, media a re-anchor left with no Interval to
	// place it in (dev-645), and StageEdge, what it discards outside one — the
	// pacer's tail at a stream's end and what a channel's first anchor leaves
	// behind (dev-658). Each is counted on the track the units belonged to (dev-768).
	DroppedOn(edge string, track api.TrackID, n int)
}

// ReanchorEdge is the open_origin_dropped_units_total edge this stage counts a
// re-anchor's discards on (dev-645): the media the pacer was still holding ahead
// of the clock for the abandoned anchor, the units of the anchoring run ahead
// of its IDR, a closed Interval's tail arriving after the new anchor, and
// media mapping below the new anchor's boundary. Every kind of re-anchor
// counts here — an encoder restart, a frame-rate change and a track's own
// re-map (dev-233) — and nothing else does: the units the very first anchor leaves behind are a
// channel starting, not a re-anchor, and are counted on StageEdge (dev-658).
//
// internal/monitor names it in its edge vocabulary from here, so the string
// is spelled once.
const ReanchorEdge = "timing-reanchor"

// ReanchorCause is why a re-anchor opened its Interval, as far as this stage
// can tell at the boundary (dev-759): the verdict that opened it, not whatever
// else the stage knew about the run. It labels open_origin_reanchors_total, so a
// rule can read one cause apart from the rest: a session rebinding over and
// over is a broken path, where one encoder restart is a fact of life.
type ReanchorCause string

const (
	// CauseRebind is a run a session that followed a lost one opened (dev-471,
	// holdingTorn) on the timeline the lost one was on: its first unit steps
	// from the last unit placed by no more than the drift tolerance. A torn
	// session whose encoder began a timeline of its own is CauseTimeline.
	CauseRebind ReanchorCause = "rebind"

	// CauseTimeline is every other corroborated break: an encoder restart,
	// whichever way its timestamps begin again (dev-269's replay included) and
	// over a torn session or not, a PCR break, a switch to an
	// encoder with a clock of its own, a parameter-set epoch, a frame rate that
	// settled anew. The stage sees
	// only that the timeline moved and stayed; which way it moved says nothing
	// an operator acts on differently.
	CauseTimeline ReanchorCause = "timeline"
)

// ReanchorCauses is every cause, in the order a scrape lists them, so a
// channel exports each from zero (MON-11's first-increment rule). A fresh
// slice each call: the set is this package's, and no caller can change it.
func ReanchorCauses() []ReanchorCause {
	return []ReanchorCause{CauseRebind, CauseTimeline}
}

// GridUnit is the contract between anchoring and packaging. It is internal and
// never crosses pkg/api: the frozen surface carries access units, and a grid
// position is this process's arithmetic rather than a transport fact.
type GridUnit struct {
	// Unit is the access unit, carried verbatim. Its PTS and DTS are the
	// source's own and are never rewritten to grid time (the build's choice,
	// dev-1254).
	Unit api.MediaUnit

	// Grid is the Configuration's grid. It travels on the unit because the grid
	// is a stream-derived fact this stage discovers — the frame rate is read off
	// the bitstream — and the sink publishes it as ConfigurationOpened. Carrying
	// it here keeps the trunk one edge with one owner instead of two that can
	// arrive out of order.
	Grid Grid

	// Anchor is the Interval's PTS-to-grid map, for the same reason.
	Anchor Anchor

	// Drift is Anchor's api.IntervalOpened.Drift, for the same reason, and nil
	// where the stage set Anchor on no IDR's arrival (recordDrift). A same-map
	// release reads it again (remeasured), and the units after that carry the
	// new reading.
	Drift *int64

	// OnInterval says Anchor is a map a break set (breakAnchor): the channel's in
	// force after one, or the one a later jump replaced (carriedBy). The
	// channel's first map is set by no break, and a track's own re-map
	// (trackAnchors) opens no Interval, so neither is marked; nor, until the next
	// break, is a track's return from its own re-map onto the map in force,
	// which opens none either, unless it pays that break's owed Boundary
	// (ownSince, dev-1963). It is on every
	// unit, where Boundary is on a track's first only, so the packager tells a
	// re-anchor's seam inside a position from a re-map without remembering
	// anchors (dev-1632).
	OnInterval bool

	// ConfigID and IntervalID are the Configuration and Interval this unit is
	// attributable to. They are zero on the way out of this stage: identity is
	// the generation's, projected from the timeline rather than counted in
	// memory, and the sink stamps them as the unit passes through.
	ConfigID   api.ConfigID
	IntervalID api.IntervalID

	// Segment is the unit's grid position in its own track's timescale:
	// floor(T_grid(unit) / d), ADR-0002's formula and nothing else.
	Segment int64

	// GOP is the measured IDR cadence of *this unit's own track*, in the grid's
	// timescale, or 0 before two consecutive cadences on that track have agreed.
	// It travels here for the same reason Grid does: it is a stream-derived fact
	// this stage discovers, and the check it feeds — that d is an integer multiple
	// of it (PKG-6) — is a decision about whether the channel can run at all,
	// which belongs to whoever owns the channel rather than to the stage that
	// placed a frame.
	//
	// Per track, because a ladder is N encodes and one leg's -g can be wrong on
	// its own. A reader consuming this must judge each track's cadence rather than
	// the first one it sees.
	GOP int64

	// Boundary is whether this unit opens a discontinuity boundary. It is set on
	// the first unit released from an evidence buffer whose run ADR-0008 judged a
	// real break, and false on every other unit — so the boundary lands on the
	// anomaly itself rather than on whichever unit the verdict happened to
	// arrive with.
	//
	// What kind of boundary it is used to be entirely the unit's own ParamSets:
	// a restated parameter-set epoch minted a new Configuration and anything
	// else re-anchored the open one, and the sink decided from the same unit.
	// That was true while every Configuration-opening change carried an epoch,
	// and a *frame-rate* change does not carry one — so under that rule a
	// settled new rate could only ever re-anchor, into a grid that no longer
	// described the stream. Reconfigures is the third answer the sink now needs,
	// and it is set by the stage because only the stage has the evidence:
	// classify's VerdictRerated.
	Boundary bool

	// Reconfigures says this boundary mints a Configuration rather than
	// re-anchoring the open one, on a unit that carries no parameter-set epoch.
	// It is set only with Boundary and only for a run that settled at a new
	// frame rate — the one Configuration-opening change the bitstream states
	// nowhere (TIME-1: the frame rate belongs to the Configuration).
	//
	// A unit carrying ParamSets needs nothing here: the sink's own rule already
	// reconfigures on an epoch, and this discriminator is deliberately not a
	// second way to say that.
	Reconfigures bool

	// Cause is why the boundary opened (ReanchorCause), set only with
	// Boundary: the sink counts the re-anchor under it (dev-759).
	Cause ReanchorCause
}

// Track is what the stage needs to know about one declared track that the
// bitstream does not say: which timescale its samples are counted in.
//
// Video counts in the Configuration's timescale and audio keeps 48000 (TIME-2),
// and which of the two a track is comes from the operator's declaration rather
// than from a stream sniff — a track name is a storage-key component, so its
// mapping cannot be discovered.
type Track struct {
	// Timescale is the track's media timescale.
	Timescale int64

	// Video marks the track the anchor is taken from. An Interval anchors on a
	// GOP-start IDR, which only a video track has.
	Video bool
}

// StageOptions are the anchoring stage's inputs.
type StageOptions struct {
	// SegmentDuration is the grid's d, in Timescale units.
	SegmentDuration int64

	// Timescale is the Configuration's video timescale. Zero means VideoTimescale.
	Timescale int64

	// ChunkDuration is the CMAF chunk target, carried into the grid because the
	// packager derives its chunk boundaries from it (PKG-2).
	ChunkDuration time.Duration

	// AvailabilityStart is the grid's origin. Zero means the Unix epoch, which is
	// what makes a segment number and a wall-clock instant the same number.
	AvailabilityStart time.Time

	// SourceTimescale is the timescale inbound timestamps are counted in. Zero
	// means MPEG2TSTimescale.
	SourceTimescale int64

	// FrameRate is the operator's declared frame rate, and the zero value is a
	// channel that declared none.
	//
	// A declaration is *taken* and *checked*, which is TIME-3's "operator config
	// overrides" in both halves. Taken: the grid is built with it at the first
	// step rather than after the fit, so a declared channel goes on air without
	// waiting for maxRateSteps frames of evidence. Checked: a stream whose steps
	// contradict it past the quantisation tolerance says so once, with both
	// rationals, and the declaration is kept — an operator who stated a rate has
	// stated the one the channel runs on, and a stage that quietly preferred the
	// stream would make the manifest disagree with the document (dev-77's shape).
	FrameRate api.Rational

	// InheritedTimeline says the channel's anchor is the encoder's own timeline
	// rather than an arrival instant: the position of a unit is its own
	// timestamp over d (ING-14, InheritTimeline).
	//
	// It is a bool and not the configuration's vocabulary word because the
	// vocabulary is internal/config's and this package must not import it — the
	// translation is internal/channel's, the way fillerThresholds translates
	// config.Filler rather than sharing the decoded type.
	//
	// What it changes is one thing, and everything else follows from that: the
	// grid is built in newStage from FrameRate, before the first unit. So the
	// whole of ADR-0002's estimation — the rate lock, the IDR cadence and,
	// through observeRate, the arrival snap — lives below a `built` that is
	// already true and is never reached, which is what ING-14's "no framerate
	// estimation and no IDR-alignment work" means here. A declared frame rate
	// is therefore required: NewGrid refuses a zero rate and nothing on this
	// path estimates one (the loader refuses such a channel by name).
	InheritedTimeline bool

	// NoTSFraming says none of the channel's inputs is an MPEG-2 TS framing
	// (UDP, RTP, SRT), so no timestamp reaching the stage is 33 bits and the
	// stage unwraps none (DS2, dev-1954). CMAF-Ingest's and hls-pull's 64-bit
	// tfdt counts at 90 kHz too, and an unwrap there can only stall the stage
	// behind a restarted tfdt epoch. Zero is the timescale's domain alone, which
	// is every stage built without a channel's inputs to ask.
	NoTSFraming bool

	// Tracks is the declared track set.
	Tracks map[api.TrackID]Track

	// ReferenceVideo and ReferenceAudio select the declared pair used by the
	// channel-scoped A/V drift gauge. Selection is explicit so neither map
	// iteration nor rendition arrival order can change its meaning.
	//
	// ReferenceVideo's IDR also takes the channel's first anchor, when it is
	// held within one segment, by arrival, of the first video IDR and while
	// MaxHeld has room for the rate measurement, whichever ends first: about
	// 5.2 s for two renditions and AAC at 25 fps (dev-1390, dev-1416; the fallback
	// is chooseAnchor's). Empty, the first video IDR held anchors.
	//
	// And it alone may move the channel's map once the grid exists, on every
	// node and across restarts, being read from the declaration (dev-1262,
	// decision O1): no other leg's step or departure moves it. Empty, that is
	// the first video track by name.
	ReferenceVideo api.TrackID
	ReferenceAudio api.TrackID

	// MaxHeld bounds the units the stage holds while it waits for the facts it
	// needs to build a grid — one GOP-start IDR and one inter-frame step. Zero
	// means DefaultMaxHeld. A stream that never supplies them fails the channel
	// rather than growing a buffer (ING-12).
	MaxHeld int

	// Fault is called once, before the stage stops, when it stops because it
	// gave up rather than because it was told to.
	//
	// It exists because closing the output cannot carry that difference. This
	// stage ends by closing the channel it owns in three unrelated situations —
	// its source closed, its context was cancelled, and it reached MaxHeld — and
	// a consumer that reads the close alone treats all three as the feed having
	// ended. ING-12 says giving up is "the supervisor's to report", and this is
	// what the supervisor reports it *with*: without it a channel that cannot
	// package its stream is indistinguishable from one that was stopped on
	// purpose, which is dev-75 — LifecycleStopped with an empty reason, no log line
	// and no restart, on a channel that was on air a moment earlier.
	//
	// Optional: a nil Fault is a caller that does not care, not a defect.
	Fault func(error)

	// Classification is ADR-0008's threshold set, adopted with the
	// Configuration so a follower classifying the same run reaches the same
	// verdict (HA-4). DriftTolerance is this stage's entry trigger — how far a
	// unit's own timestamp may sit from the anchor in force before it is
	// evidence rather than content — and Debounce is how much of that evidence
	// classify needs before it will judge it.
	Classification api.ClassificationPolicy

	// MaxSuspect bounds one track's evidence buffer. Zero means
	// defaultMaxSuspect. A run that outgrows it is concealed rather than held
	// on indefinitely: the buffer is the one place a hostile or broken feed
	// could otherwise make this stage grow without limit (ING-12).
	MaxSuspect int

	// PaceToArrival holds a placed unit until the wall clock has passed the grid
	// instant it landed on, so a live ingest's grid can never run ahead of real
	// time — an encoder's opening burst otherwise publishes positions a
	// restart's arrival-snapped anchor (ADR-0002) then collides with. False by
	// default, and the default matters: a capture replayed at socket speed is
	// *meant* to be ahead of the clock
	// (TestABurstDeliveredFeedIsNotADiscontinuity), so the builder of the ingest
	// states this rather than anything deriving it. A held unit is never moved
	// and never dropped: its PTS is never rewritten (the build's choice, dev-1254),
	// and its position is correct — only early. See emit.
	PaceToArrival bool

	// MaxLead bounds the media a paced stage holds ahead of the clock. Zero means
	// defaultMaxLead. It is a *plausibility* bound and it is measured the way this
	// sentence reads: one grid position against the newest arrival this stage has
	// seen. A unit past it is refused and counted, not published early — see
	// overLead.
	MaxLead time.Duration

	// MaxPaced bounds how many units one track's pacing queue may hold. Zero
	// means defaultMaxPaced. It is the *memory* bound MaxLead is not (ING-12) —
	// see pacedFull.
	MaxPaced int

	// Clock is the wall clock a paced stage releases its queue by once a
	// session's arrivals stop (dev-889). While units arrive, their ArrivalTS is the
	// clock (see arrived); after lostAfter with none, the newest arrival has
	// stopped reading anything, and a queue left to it would wait for the next
	// session's arrivals, which come after the fill has written the positions
	// it names. Nil leaves a paced stage on arrivals alone.
	Clock Scheduler

	// Report receives the plausibility clamp's one SLI. Nil reports nothing.
	Report Reporter

	// TimingInvariants judges the stage's state invariants after every unit
	// and once at a stop, at abandon (dev-1763), counting and logging each that
	// breaks and changing nothing else (invariantcheck.go, dev-1678):
	// node.timingInvariants, on in the live lanes and off by default.
	TimingInvariants bool

	// Logger is where the two things this stage has to say go: a frame rate that
	// settled at a new value, and an IDR cadence that changed. Both are facts
	// about the *encoder* that no counter can carry — an operator needs the two
	// numbers, and a metric with a rational in a label is not a metric (MON-12).
	//
	// Nil discards, which is what every golden test in this package wants. Nil
	// and not slog.Default(): nothing under internal/ calls slog.Default — the
	// node has one logger and hands it down, which is internal/packager's rule
	// here for the same reason.
	Logger *slog.Logger

	// Resumed reports whether a unit carrying Discontinuity is the first unit
	// of its track from an ingest session that followed a lost one (dev-471):
	// internal/ingest's Resumptions, asked once per flagged unit. Such a flag
	// has the run it opens judged on the anchor to its end, where every other
	// source of the flag is judged on its own unit. Nil answers no.
	Resumed func(api.MediaUnit) bool

	// Adopt is the map the channel's log last published, and the grid it was
	// published on: the newest Interval of the Configuration in force, open or
	// closed by a stop (OUT-8, dev-2260). The first anchor takes it in place of
	// one derived again when the anchoring IDR continues it (adopt). Zero
	// adopts nothing.
	Adopt Adoptable
}

// Adoptable is a published map and the grid it was published on.
type Adoptable struct {
	Grid   api.GridConfig
	Anchor api.TimingAnchor
	// Drift is the Interval's api.IntervalOpened.Drift. Nil adopts nothing.
	Drift *int64
	// Takeover reports whether the running node this start takes over (dev-2264)
	// still runs. Read once, when the first IDR is adopted: only while the
	// predecessor still runs is the map kept on the half-frame rule alone, with
	// the same-cut gate as the backstop, refusing a taker whose cuts differ from
	// the running node's (dev-2333). Nil is never a takeover.
	Takeover func() bool
	// CatchUp reports whether a unit that arrived at arrival is what a resumed
	// arrival-time channel fetched of its origin's listing from while the node
	// was down (dev-2520): that media arrives a downtime late, so its arrival says
	// nothing of the map. Asked of the first IDR when it is adopted and of each
	// unit while the kept map is in force. Nil is never a catch-up.
	CatchUp func(arrival time.Time) bool
}

// driftTolerance is the evidence buffer's entry trigger: how far a unit's
// PTS-implied grid position may sit from its own wall-clock arrival before the
// unit is held as evidence rather than emitted as content.
//
// Zero means defaultPlausibilityTolerance — the clamp's own bound, so a caller
// that adopted no policy gets a buffer that sees exactly the units the clamp
// would have refused outright anyway, and the stage behaves as it did before
// the buffer existed rather than starting to hold runs on a threshold nobody
// chose. The clamp itself is not configurable: it guards a single corrupt unit
// before any corroboration is possible (a 33-bit PTS is one bitflip from
// landing ~26.5h off the grid), which no operator threshold should weaken.
func (o StageOptions) driftTolerance() time.Duration {
	if o.Classification.DriftTolerance > 0 {
		return o.Classification.DriftTolerance
	}
	return defaultPlausibilityTolerance
}

// maxSuspect is the configured evidence bound, or its default.
func (o StageOptions) maxSuspect() int {
	if o.MaxSuspect > 0 {
		return o.MaxSuspect
	}
	return defaultMaxSuspect
}

// maxLead is the configured pacing bound, or its default.
func (o StageOptions) maxLead() time.Duration {
	if o.MaxLead > 0 {
		return o.MaxLead
	}
	return defaultMaxLead
}

// maxPaced is the configured per-track queue bound, or its default.
func (o StageOptions) maxPaced() int {
	if o.MaxPaced > 0 {
		return o.MaxPaced
	}
	return defaultMaxPaced(o.maxLead())
}

// defaultPlausibilityTolerance is generous against ordinary encoder buffering,
// mux jitter and NTP-class clock skew — all of which stay under a few seconds in
// practice — and tight against the failure this clamp exists for: a corrupt PTS
// routinely lands minutes to hours off the grid, so a bound two orders of
// magnitude past ordinary jitter still catches it while never touching a healthy
// stream.
const defaultPlausibilityTolerance = 60 * time.Second

// DefaultMaxHeld is generous against interleaving and tight against amplification:
// two video frames plus whatever audio rides between them is a handful of units,
// and a stream that has not produced an IDR and a second frame within this many
// units is not a stream this channel can package.
//
// Exported because it is the bound MaxHeld's zero value means, and a caller that
// wants to reach it — a test standing in for a feed that carries no video — can
// only do that by knowing the number.
const DefaultMaxHeld = 512

// ErrHeldBeforeVideo is what a stage's fault matches when its hold reached
// MaxHeld with no video unit in it: every unit held was audio. It is how a reader
// that only holds the wrapped cause tells a feed whose audio merely arrived first
// apart from one whose video states no grid (dev-2528).
var ErrHeldBeforeVideo = errors.New("timing: the hold filled before any video unit arrived")

// heldBeforeVideo marks a fault as ErrHeldBeforeVideo without changing its words.
type heldBeforeVideo struct{ error }

func (heldBeforeVideo) Is(target error) bool { return target == ErrHeldBeforeVideo }
func (h heldBeforeVideo) Unwrap() error      { return h.error }

// defaultMaxSuspect bounds one track's evidence buffer. What has to fit is the
// video side's decision — Debounce units plus at most one GOP's wait for the
// anchoring IDR, ~58 frames at 25 fps — and an audio run must outlast it, since
// ADR-0002 anchors on video. 256 clears both while bounding an anomaly's cost
// to tens of megabytes per track; a frame count rather than a duration because
// a buffer cannot hold itself to a duration without a clock it does not have.
const defaultMaxSuspect = 256

// defaultMaxLead bounds how far ahead of the wall clock a paced stage will carry
// one grid position. Thirty seconds clears the feeds that legitimately get ahead
// (an encoder's opening burst, a post-stall catch-up: seconds, not minutes — the
// delay line's steady-state lead measured on a live eRTMP door is a draw in
// [0, ~1.5 s]) by an order of magnitude, and sits well under the 60 s the
// plausibility clamp allows a unit whose own arrival is the only thing judging
// it.
//
// A sender blasting a file at 100× real time is refused past the bound rather
// than published early (dev-196). Publishing early is what put the live edge in
// 1970 in dev-173 and restart-looped the channel for it: a position the clock has
// not reached is a position a restart's arrival-snapped anchor (ADR-0002) then
// lands behind. Loss on a feed that is already lying about when its media is due
// is the cheaper of the two, and unlike the publication it is counted.
const defaultMaxLead = 30 * time.Second

// defaultMaxPaced bounds how many units one track's pacing queue may hold, and
// it is ING-12's obligation on this buffer rather than MaxLead's.
//
// The two are not the same bound and one does not imply the other. MaxLead is a
// duration, so what it bounds is how stale the queue's contents may be, not how
// much of them there is: a feed can name any number of units inside a thirty
// second window simply by sending them, which is ING-12's amplification shape
// exactly. What makes a count sufficient here rather than a byte budget is that
// the other factor is already bounded — every unit reaching this stage came
// through a demuxer whose length fields are bounds-checked (ING-12) — so a
// bounded count times a bounded unit is a bounded queue, while a byte budget
// would have to be set below a legitimate contribution bitrate's thirty seconds
// (20 Mbps × 30 s is 75 MB) to bound anything at all, and would then refuse
// healthy media for being high quality.
//
// Per track rather than for the stage, because a stage-wide cap would let one
// track's flood evict another track's media — the cross-track coupling dev-199
// exists to remove, reintroduced through the memory bound.
//
// The count is derived from the duration bound rather than set beside it, so
// the duration bound always meets a legal feed first (dev-2677). A unit at t is
// judged once the queue has drained to the clock arrived (drainTrack keeps a
// unit at the clock, and emit refuses t past arrived + maxLead), so on a track
// whose units are at least 1/fastestUnitRate apart the queue then holds them in
// [arrived, t - 1/fastestUnitRate]: at most floor(maxLead × fastestUnitRate),
// under ceil(maxLead × fastestUnitRate) + 1. A video track's B-frames can wait
// behind a head not yet due, but video carries at most 60 units a second, far
// under that rate. At the default 30 s lead the bound is 5626, where a fixed
// 4096 refused a legal E-AC-3 track about 22 s ahead of the clock by count.
func defaultMaxPaced(maxLead time.Duration) int {
	return int(math.Ceil(maxLead.Seconds()*fastestUnitRate)) + 1
}

// fastestUnitRate is the most units a second any track this stage paces
// carries: E-AC-3 at 48 kHz with one block per syncframe, 256 samples a unit,
// the shortest audio frame a door takes (suspectBound's rule in evidence.go).
// Video stays under it: the grid's frame rates reach 60.
const fastestUnitRate = 48000.0 / 256

// Stage runs the anchoring stage. It owns and closes the channel it returns, and
// closes it when its input closes or ctx is cancelled — the same ownership
// contract every pipeline edge has.
//
// The stage holds units until the stream has told it two things it cannot invent:
// where the grid lands, which needs a GOP-start IDR's arrival (ADR-0002), and
// what the frame rate is, which needs one inter-frame step. Units before the
// anchoring IDR are dropped rather than held: a segment can only start on an IDR,
// so a partial leading GOP has no grid position it could be given.
func Stage(ctx context.Context, in <-chan api.MediaUnit, o StageOptions) (<-chan GridUnit, error) {
	state, err := newStage(o)
	if err != nil {
		return nil, err
	}

	// A paced stage on a clock also wakes on it, for releaseLost.
	var ticks <-chan time.Time
	stop := func() {}
	if o.PaceToArrival && o.Clock != nil {
		ticker := o.Clock.NewTicker(state.lostAfter())
		ticks, stop = ticker.Ticks(), ticker.Stop
	}

	out := make(chan GridUnit)
	go func() {
		defer close(out)
		defer stop()
		for {
			select {
			case now := <-ticks:
				if !state.releaseLost(ctx, now, out) {
					state.abandon()
					return
				}
			case <-ctx.Done():
				// Stopped by its context: nothing downstream will take what
				// it still holds, so that is counted, as a stream's end
				// counts it (dev-658).
				state.abandon()
				return
			case unit, open := <-in:
				if !open {
					state.flush(ctx, out)
					return
				}
				if !state.forward(ctx, unit, out) {
					state.abandon()
					return
				}
			}
		}
	}()
	return out, nil
}

// Every field below is either a fact about the *channel* or a fact about one
// *track*, and one field standing in for N is this file's only recurring defect
// — closed four times, always found by a live ladder, never by this suite,
// because a fixture built from one encoder gives every rendition identical
// timestamps.
// Per channel: options, held, anchorIndex/anchored/anchorTrack (one anchor per
// Interval, ADR-0002), grid/built (TIME-1), anchor, reference. Per track, in a
// map: tracks, rates, cadences, suspect, lastPlaced, bands, carried. The
// rate is the one entry that is both — see rates and observeRate.
type stage struct {
	options StageOptions
	tracks  map[api.TrackID]TrackGrid

	latestReferenceVideoSkew time.Duration
	haveReferenceVideo       bool
	latestReferenceAudioSkew time.Duration
	haveReferenceAudio       bool

	// latestReferenceVideoReorder is the latest reference video unit's PTS - DTS
	// on the grid, which A/V drift takes off its skew (dev-2116). intervalReorder
	// is not it: that is the first unit's under an anchor, and a B-pyramid's
	// reorder changes from frame to frame.
	latestReferenceVideoReorder time.Duration

	// held are every unit seen before the grid could be built. They are replayed
	// in arrival order the moment it can, so nothing the anchor covers is dropped —
	// and a paramset epoch that rode on a unit the replay skips is carried onto the
	// next unit of that track rather than lost with it.
	held []api.MediaUnit

	// anchorIndex is where in held the anchoring IDR sits, so the replay knows
	// which video units precede it.
	anchorIndex int
	anchored    bool

	// firstIDR is where in held the first video IDR sits while the stage waits
	// for ReferenceVideo's to anchor on instead (chooseAnchor); waiting says it
	// is set.
	firstIDR int
	waiting  bool

	// named is where the first IDR's track named its rate while the stage
	// waited (observeRate), as the units held after that IDR, and the steps it
	// took: what a reference IDR latched after it still needs (waitEnd). Zero
	// until then.
	named struct{ units, steps int }

	// anchorTrack is the video track whose IDR anchored the first Interval, read
	// by observeRate before the grid exists: ADR-0002 takes the grid's origin from
	// that IDR, and observeRate takes the grid's frame rate from its track for the
	// reason stated there. Nothing reads it once the grid is built.
	anchorTrack api.TrackID

	// rates is the frame-rate detection, one per video track: a step between two
	// renditions' frames is not a frame duration, and the anchoring track is not
	// known until its IDR arrives, so a single field would be written by every
	// video track and then read as one track's. The answer it feeds is still one
	// number — a Grid carries one FrameRate — and observeRate decides whose.
	// Stubbing the map out fails no test in this package (stated here, not as
	// licence to remove it): it protects maxRateSteps' fallback.
	rates map[api.TrackID]*framerate

	// cadences is the IDR-cadence detection, one per video track: a cadence is
	// one encoder's property, one ladder leg can run a different -g from its
	// siblings, and a channel-wide measurement would measure the interleaving of
	// N streams rather than any one stream's cadence.
	cadences map[api.TrackID]*cadence

	// suspect is the evidence buffer: per track, the run of consecutive units
	// whose own timestamps left the anchor in force, held while ADR-0008 decides
	// whether they are one real continuing shift or an anomaly to conceal. Per
	// track for cadences' reason: classify asks whether a run's steps corroborate
	// each other, and only one stream's steps can.
	suspect map[api.TrackID]*suspicion

	// resumed is, per track, the decode timestamp and arrival of the last unit
	// StageOptions.Resumed said began a session after a lost one (dev-471), so a
	// run it opened is told from a run any other flag opened. See holdingTorn.
	//
	// A copy and not a lookup, because the ingest keeps only each track's
	// latest stamp: a second rebind during a held run would overwrite it and
	// release that run on the anchor it failed (dev-501). It is never pruned: one
	// entry per declared track, overwritten in place, and a stale one matches
	// no later run's head, whose DTS and arrival differ.
	resumed map[api.TrackID]resumedUnit

	// unitStep is, per track, the last forward step inside the drift tolerance
	// between two units it placed: its own frame duration on the source clock,
	// which sizes its evidence buffer (suspectBound).
	unitStep map[api.TrackID]int64

	// placed is, per track, the units it placed last, as many as its evidence
	// buffer holds (suspectBound): their decode times tell a unit re-delivered
	// from behind from a corrupt one (duplicates), and their arrivals a skip in
	// a track's timeline its arrival paused for from a step (pausedFor).
	placed map[api.TrackID][]placedUnit

	// lastPlaced is, per track, the source timestamp of the most recent unit this
	// stage emitted. It is what a new unit's step is measured against, which is
	// how a break in the source's timeline is told apart from a feed that is
	// merely early or late — see anomalous.
	lastPlaced map[api.TrackID]int64
	// stepBase is, per track, the unit stepOn last measured or this stage last
	// placed, whichever came later: what stepOn measures a step against, by
	// decode time and by arrival (which tells a timestamp step from lost
	// media). A unit held for a verdict is measured before lastPlaced records
	// it, so lastPlaced would count it again as a step of a frame.
	stepBase map[api.TrackID]api.MediaUnit

	// lastEmitted is, per track, the grid position of the most recent unit this
	// stage emitted, the anchor that placed it and its decode time: what a
	// reordered unit placed behind it is refused against (dev-2019, behindEmitted).
	lastEmitted map[api.TrackID]emittedPosition

	// mappedBelow is, per track, the decode time of the last unit its own map
	// (trackAnchors), or that map carried on the replaced anchor (dev-2106), put
	// below the boundary, and the map: the step baseline sourceStep reads while
	// the track has placed nothing (dev-2078).
	mappedBelow map[api.TrackID]mappedTail

	// openings is, per video track, the last two positions it placed units
	// in and what opened each (misplaced, dev-1073, dev-1077). A re-anchor clears it.
	openings map[api.TrackID]*openings

	// wraps is, per track, how many 33-bit rollovers its timeline has continued
	// across: what unwrap adds, times ptsWrap, to every unit it carries. It
	// outlives a re-anchor, because the anchor it would be measured against is
	// in the unwrapped numbers already.
	wraps map[api.TrackID]int64

	// latestPlaced is the decode time of the newest unit any track placed, and
	// placedAny whether one has: what unwrap measures every track's counter
	// against. Unlike lastPlaced it outlives a break, so every track coming back
	// after one is measured on one clock.
	latestPlaced int64
	placedAny    bool

	// intervalDrift is, per track, the drift of the *first* unit that track
	// placed under the anchor now in force, in that track's own timescale.
	//
	// It is the systematic offset ADR-0002's snap hands the whole Interval:
	// the anchor is snapped *down* to the grid boundary containing the
	// anchoring unit's arrival, so every unit of the Interval sits up to a
	// whole d behind its own arrival, uniformly and by design, and each track
	// carries its own share of it because the mux gives one track a different
	// arrival latency from another.
	//
	// It is written once per track per anchor and never updated, which is what
	// separates it from a running average of drift: what anomalous needs is the
	// offset this Interval *started* with, so that a forward step is measured
	// from where the Interval sits rather than from zero (dev-233). A baseline
	// that tracked the latest reading would move with a drifting clock and the
	// forward arm would never fire at all.
	intervalDrift map[api.TrackID]int64

	// intervalDriftAt is when each track's first intervalDrift reading under the
	// anchor in force arrived, so breakAnchor can tell a reading taken a segment
	// or more before the break from one taken nearer it (abandonedSkew). A
	// re-map's reading keeps it: reanchorTrack puts the track back on that offset.
	intervalDriftAt map[api.TrackID]time.Time

	// intervalReorder is, per track, how far the unit its intervalDrift was read
	// on presents after it decodes, on the track's grid: the reading is on its
	// presentation time and its arrival is in decode order, so it carries this
	// much on reordered video. Written with each reading, so it is the reading's
	// own wherever intervalDrift has one, and read only there (reanchorTrack and
	// invariant C2, dev-2095).
	intervalReorder map[api.TrackID]int64

	// carriedDrift is, per track, the intervalDrift the anchor a realign
	// replaced gave it, moved onto the new map by as far as the realign moved
	// it: the offset, on the new map, of the arrival phase a run held across
	// the realign was read at (settledDrift, dev-2092). Cleared with
	// intervalDrift at every other break.
	carriedDrift map[api.TrackID]int64

	// remeasure is the IDR a same-map release placed on the anchor in force
	// (breakAnchor, dev-1421): while that anchor is in force, intervalDrift is
	// recorded again only from units at or past its PTS, as a re-anchor's new
	// Interval records it only from units at or past its boundary.
	remeasure struct {
		anchor Anchor
		from   int64
	}

	// trackAnchors are per-track overrides of the channel anchor: the map from
	// one track's timestamps onto the grid, when that track's own timeline has
	// moved and the channel's has not.
	//
	// **Why a second anchor exists at all.** ADR-0002 anchors on a GOP-start
	// IDR, so canBreakAnchor will not act on a run from a track that has none:
	// an audio run that corroborates is real evidence, but it is not evidence
	// this stage can act on channel-wide. Until dev-233 the only other answer was
	// to refuse the run, which is right for one leg of a ladder — that leg
	// recovers when its own timestamps come back — and wrong for audio, which
	// has no such recovery: nothing will ever re-anchor for it, so the track
	// was destroyed maxSuspect units at a time for as long as it kept sending.
	//
	// A per-track anchor is the answer that leaves both ADRs intact. The
	// channel anchor does not move, so ADR-0012's blast radius is untouched and
	// no rendition that still agrees with the grid is disturbed; no Interval is
	// opened, so ADR-0002's "an Interval starts on a random-access point" is
	// not weakened; and the grid never bends, which is TIME-1. What moves is
	// one track's map onto it, which is the smallest thing that can fix the
	// track.
	//
	// It is cleared whenever the channel anchor is replaced: an override is an
	// offset *from* the anchor in force, and one measured against an abandoned
	// anchor means nothing. See breakAnchor.
	trackAnchors map[api.TrackID]Anchor

	// ownSince is, per track, breaks as it stood when place last put the track
	// on its own map: equal to breaks, the track is back on the anchor in force
	// after its own override, and its return opens no Interval there, unless
	// the break's Boundary is still owed: the unit that pays it opens one and
	// ends the return (OnInterval, dev-1963).
	ownSince map[api.TrackID]int

	// remapped is what the log was last told about each track's own map, so a
	// timeline that keeps moving is not a line per re-map (noteRemap, dev-351).
	remapped map[api.TrackID]*remapNote

	// heldLate is how late anomalous last found a unit it held by dev-253's
	// backward half, for hold to record on that unit's run (suspicion.late).
	heldLate time.Duration

	// abandoned is lastPlaced as it stood when the most recent break replaced the
	// anchor: per track, the last source timestamp the *closed* Interval placed.
	// abandonedAnchor is the anchor that placed it, unless the track was carried
	// across that break, when carrierOf names the anchor that placed it (dev-2048).
	// Together they are what tells media of that Interval, still arriving, apart
	// from the resuming feed's own — see stranded.
	abandoned       map[api.TrackID]int64
	abandonedAnchor Anchor
	// continuation is the anchor in force moved by a stepped IDR's step, which
	// the most recent break carried that IDR's run on below its lattice IDR's
	// boundary (steppedOffLattice, dev-2149); zero after any other break.
	continuation Anchor

	// abandonedOverrides is trackAnchors as the most recent break found it: a
	// run re-mapped as that break began (remapAwaiting) was placed on one of
	// these, in force for no check (invariant E2, dev-1926).
	abandonedOverrides map[api.TrackID]Anchor

	// follow is, per track the most recent break's video stepped away from, the
	// map that track takes if its first unit after the break continues its own
	// timeline (followItsVideo, dev-2103).
	follow map[api.TrackID]following
	// repeated is, per track, the decode time of the last unit place refused
	// as a repeat of the one before: an audio track stepped back by one frame
	// shows nothing else of its step, since its next unit continues the last
	// placed (continuedSince, dev-2103).
	repeated map[api.TrackID]int64
	// stepped is, per reference video track, the timestamp step its timeline
	// took on the map in force that no track has followed yet (stepOn, dev-2138).
	stepped map[api.TrackID]owedStep

	// abandonedLead is, per track, how far ahead of the anchoring track the
	// closed Interval placed it against its arrival: its intervalDrift less the
	// anchoring track's, kept for the one question stranded asks of it (dev-1137).
	abandonedLead map[api.TrackID]time.Duration

	// abandonedSkew is abandonedLead, at the channel's first break, for the
	// tracks whose reading arrived a segment or more before it: the mux's arrival
	// skew between them and the anchoring track, which reanchorTrack keeps in a
	// re-mapped track's target (dev-1844). Nil until the first break; every later
	// break leaves it empty.
	abandonedSkew map[api.TrackID]time.Duration

	// inFlight names the tracks a judged jump left with the closed Interval's
	// units still arriving: each is placed by its carrier, carrierOf's anchor
	// (abandonedAnchor, the earlier one still carrying it, dev-2048, or the track's
	// own map, dev-2125), while the anchor in force maps it below its own boundary,
	// until the track's first unit it does not (dev-1254). See carriedBy.
	inFlight map[api.TrackID]bool

	// carriedOn is, per track still in flight when a later judged jump came,
	// the anchor that went on carrying it: the one an earlier jump replaced,
	// which placed the track's last unit, not the one this jump replaced,
	// which never placed it (dev-2048); and, per track on a map of its own at a
	// judged jump, that map, for the same reason (dev-2125). See carriedBy.
	carriedOn map[api.TrackID]carrier

	// boundaryOwed is, per track, the Boundary the anchor in force still owes
	// it: breakAnchor owes one to every track as it moves the anchor, and the
	// first unit a track emits on that anchor carries it, whichever run the unit
	// comes from: no anchor moves without one (TIME-8). See place.
	boundaryOwed map[api.TrackID]boundaryKind

	// breaks counts breakAnchor's breaks: a replay whose IDR snaps to the
	// anchor in force builds one equal in value, so the invariant runner tells
	// the two apart by this, not by value (dev-1821). place reads it too: a map
	// a break set is GridUnit.OnInterval's (dev-1632).
	breaks int

	// reference is the one video track whose timeline may move the channel's
	// map (authority, dev-1262): ReferenceVideo, or the first video track by name
	// on a stage given none.
	reference api.TrackID

	// referenceStep is how far the reference's timeline last stepped back
	// inside a GOP, in source ticks past one frame, until the channel anchor
	// next moves (breakAnchor): the span its video is placed on the anchor in
	// force a step off, a concealed IDR inside it included, which an audio run
	// stepped as far is concealed onto with it (dev-1470). Zero is none. Not
	// cleared when the reference's run is released concealed: that release is
	// what places its video the step off, and audio arriving later than its
	// video comes after it. So a lone backward unit of the reference sets it
	// too, and an audio run stepped alone by as much, to within the lip-sync bound,
	// outside the contract, is then concealed rather than given its own map,
	// until the anchor moves or the reference's next backward run replaces it.
	referenceStep int64

	// bands is, per video leg other than reference, where its keyframes stand
	// against the channel's map, on an arrival-time anchor (band, dev-1262).
	bands map[api.TrackID]*legBand

	// carried holds the parameter sets of units this stage decided not to emit,
	// per track, until a unit of that track does go out. See drop.
	carried pendingSets

	// cues holds the SCTE-35 cues of those units, which are handed on as their
	// parameter sets are (cue.go).
	cues pendingCues

	// owed holds, per track, the parameter sets of a unit refused before the
	// grid (forward) until the next unit of its track is held, or, if none is
	// by then, until replay has placed every unit held before it.
	owed pendingSets

	// reanchored says an anchor this stage established has since been replaced
	// or overridden, so a unit place drops below an anchor's boundary is a
	// re-anchor's discard and counted on ReanchorEdge, rather than the leading
	// edge of a channel's first anchor.
	reanchored bool

	// slotted is the channel's first anchor, mapped on its anchoring IDR's
	// lattice slot (observeRate, dev-1793), and stamped the same anchor mapped on
	// that IDR's own stamp, as it was before.
	slotted, stamped Anchor

	// pending is the rate observeRate decided, and whether it fell back, while
	// onSlot waits for the frames that name the anchoring IDR's slot.
	pending struct {
		rate     api.Rational
		fellBack bool
	}

	// judging is, per video track, an IDR held until the frames after it say
	// whether its offset is a jump or jitter (judge). baseline is each video
	// track's IDR offset under the anchor in force, and lastIDR where its last
	// IDR was placed (the cut rule, dev-1254). Arrival-time anchors only: an
	// inherited timeline sets none of them.
	judging  map[api.TrackID]*judgement
	baseline map[api.TrackID]idrOffset
	lastIDR  map[api.TrackID]placedIDR

	// noise is, per video track, the residual noise estimator (residual.go):
	// reported, never read by a decision.
	noise map[api.TrackID]*noise

	// unsent are units a failed send left in flight: the one deliver could not
	// hand on, and the rest of the run or replay it was part of. abandon
	// counts them with what the stage still holds (dev-658).
	unsent []api.MediaUnit

	// parked are the other tracks' units that arrived while the reference
	// waits (waits): for its out-of-band epoch's run to be judged (waitEpoch),
	// or for the next position's first unit after a stepped IDR (waitStep).
	// They are sent once the wait ends, as they were sent after the break the
	// reference used to make at once, so their output is what it was before
	// the wait. The wait is bounded (epochLapsed); past it, endWait judges the
	// run with givenUp set to the wait it gives up.
	parked  []api.MediaUnit
	waits   waitKind
	givenUp waitKind

	grid  Grid
	built bool

	// gridRefusal is the last grid NewGrid would not build for a rate the stream
	// stated, kept so it is said once rather than once per unit and so the MaxHeld
	// fault can name it instead of describing a stream that said nothing.
	//
	// Per channel, like `grid` itself: a segment duration that is not a whole
	// number of frames at a rate is a fact about the Configuration and the rate,
	// not about whichever track carried the step that named the rate.
	gridRefusal error

	// refusedRate is the rate gridRefusal refused: A1's no-grid clause excuses a
	// stage that refused a broadcast rate, whose d the MaxHeld fault names.
	refusedRate api.Rational

	// refusalsSaid is every refusal already logged, so a stream naming two rates
	// in turn says each once rather than once per unit (dev-1467's 102 lines). It
	// holds at most one entry per rate refused, and observeRate and rerate name
	// only broadcast or declared ones.
	refusalsSaid map[string]bool

	// segment is one segment on the source clock for the grid in force
	// (segmentTicks), so a check per unit does not recompute it.
	segment segmentOnSource

	anchor Anchor

	// takeover is Adopt.Takeover as adopt read it (dev-2333).
	takeover bool

	// catchUp is Adopt.CatchUp as adopt read it (dev-2520).
	catchUp bool

	// anchorDrift is the drift the log records for anchor `on`: that of the IDR
	// it was set on, from `track` (recordDrift), the drift an adopted map opened
	// with (kept), or the reading a same-map release took again (remeasured).
	anchorDrift struct {
		on    Anchor
		track api.TrackID
		ticks *int64
		kept  bool
	}

	// arrived is the newest arrival stamp this stage has seen, on any track: the
	// wall clock as the stream itself reports it.
	//
	// Per channel, and it is the one field on this struct that is per channel
	// *because* it is not about any track. A clock is not a property of an
	// elementary stream, and taking the newest of all of them is what keeps one
	// track's silence from stopping the other tracks' pacing — internal/ingest
	// stamps every unit of every branch from the node's single clock as it reads
	// the socket, so any track's newest arrival is as good a reading as another's.
	arrived time.Time

	// paced is the delay line PaceToArrival adds: units placed on grid positions
	// the clock has not reached, released as it does. Empty on an unpaced stage
	// and on a live feed arriving at its own rate — see emit.
	//
	// One queue per track, and that is the whole of dev-199's fix. What each queue
	// claims is that its units are in *insertion* order, which is the order they
	// were placed in, which is decode order — the order the packager needs, and
	// the reason a grid-time sort is not the repair (B-frames). What no queue
	// claims is anything about the instants: `at` does not rise with insertion
	// even within one track, because presentation and decode order differ by the
	// reorder depth, and at a resolution change two lineages on one track are
	// numbered on two anchors and interleave arbitrarily. And nothing at all is
	// claimed *across* tracks, which is the point: a unit whose position the
	// clock has not reached now holds up its own track and no other (dev-184, dev-199).
	paced map[api.TrackID][]pacedUnit

	// pacedOrder is every track that has ever queued a unit, in the order each
	// first did. It exists because Go randomises map iteration and the order the
	// tracks drain in is the order the packager sees units in: iterating `paced`
	// directly would make cross-track delivery order differ run to run, which the
	// goldens and the byte-identity lanes read as a diff. Tracks are never
	// removed from it — it is bounded by the declared track count, and a track
	// whose queue is empty is skipped.
	pacedOrder []api.TrackID

	// invariants is the state invariants' check, nil unless
	// StageOptions.TimingInvariants is on.
	invariants *invariantCheck

	// stopped says abandon ran: what the stage held, the pacer's tail
	// included, is discarded, which B1 (dev-1680) and D2 (dev-1763) read.
	stopped bool

	// counted is every unit this stage declined and counted, Reporter or
	// not: on an edge (discardOn), as unanchorable (refuse) or as implausible
	// (refusePaced). D1 sums it against what came in (dev-1677). Kept with the
	// check off too: one add per declined unit.
	counted int
}

// boundaryKind is what a released run's first emitted unit opens — nothing, a
// new Interval under the open Configuration, or a new Configuration — and, for
// a boundary, why (ReanchorCause, dev-759).
//
// It is named rather than two bools passed down four call sites, because
// "false, false" and "true, false" read as nothing at all at the point of call
// and the difference between the last two is a player-visible discontinuity
// against a whole new init. The cause travels with it from the verdict to the
// unit place stamps, so nothing between the two can change it.
type boundaryKind struct {
	interval, configuration bool
	cause                   ReanchorCause
}

// noBoundary is every ordinary unit.
var noBoundary boundaryKind

// reanchorBoundary opens an Interval under the same Configuration (TIME-8).
func reanchorBoundary(cause ReanchorCause) boundaryKind {
	return boundaryKind{interval: true, cause: cause}
}

// reconfigureBoundary opens a Configuration, for a run that settled at a new
// frame rate (classify's VerdictRerated).
func reconfigureBoundary(cause ReanchorCause) boundaryKind {
	return boundaryKind{interval: true, configuration: true, cause: cause}
}

// pacedUnit is one unit waiting for its own grid position, and the instant it is
// waiting for. The instant is carried rather than recomputed because GridUnit
// holds the segment and not the grid time it was derived from, and because the
// anchor that produced it may be gone by the time this is read.
type pacedUnit struct {
	unit GridUnit

	// at is the wall-clock instant this unit's grid position names.
	at time.Time
}

// suspicion is one track's held run.
type suspicion struct {
	held []api.MediaUnit

	// refused records that ADR-0008 judged this run a real, continuing shift and
	// the channel declined to let it break the anchor. It changes what happens
	// when the run outgrows its bound: a run that never decided is concealed and
	// released, but a run that decided and was refused must not be — see refuse.
	refused bool

	// from is where classify starts reading the run: the unit after the last
	// outlier screenHeld dropped (dev-822). The units either side of a dropped
	// one are a frame apart more than their neighbours, which no equal-step run
	// corroborates, so the run is judged on what follows it.
	from int

	// misplaced records that the run is one IDR misplaced re-anchors on
	// (dev-1073, dev-1077): its timeline continues, so breakAnchor sets nothing aside.
	misplaced bool

	// judged records that the IDR is a jump judge read (the cut rule): its
	// position is the one the cut rule placed it in, so breakAnchor pins it
	// there rather than snapping its arrival.
	judged bool

	// unbroken records that the run corroborated a break and could not make it:
	// a video run with no IDR in it (breakAnchor). Released onto the anchor in
	// force, it clears every override, and only those (releaseConcealed, dev-1429).
	unbroken bool

	// awaits records that the run stepped with its video while the reference
	// still held its replay, so it waits for that run's verdict rather than read
	// it off the timestamps (dev-1926): released concealed when the video is,
	// re-mapped by remapAwaiting when the video breaks the anchor.
	awaits bool
	// restart records that the run awaits instead the verdict on a run its
	// reference holds from an IDR, an encoder begun again (awaitsItsRestart,
	// dev-2496): released on the new anchor when the video breaks it.
	restart bool
	// deadline is the arrival by which that run has to open, for a run that
	// corroborated while its reference held none (awaitsItsRestart, dev-2711).
	deadline time.Time

	// late is how far behind its Interval's offset the run's first unit held
	// by dev-253's backward half sat, and zero for a run no unit of which was:
	// what breakAnchor says when such a run moves the map (dev-1432).
	late time.Duration

	// lost is how many units the run held when a tick last read the session as
	// lost (releaseLost), and zero before one did: the place its track's next
	// unit, the first the session sent back, takes in it (dev-2077).
	lost int
}

// opening is one position a video track placed units in: which, whether its
// first unit was a sync sample, whether it has placed an IDR, and, when its
// first unit is not a sync sample and came more than a frame and a half after
// the track's last, by how much more than a frame (gap), and the frame step
// before it, which the gap itself overwrites in unitStep; and its first
// IDR's PTS (pts), or its first unit's until an IDR comes, where a sync
// opener sits against the anchor's lattice and what the cadence after a
// position's IDR is measured from, and its arrival, since when a sibling's
// placing counts (misplaced).
type opening struct {
	segment         int64
	sync, idr       bool
	gap, frame, pts int64
}

// openings is a video track's current position and the one before it, and
// how many it has opened under the anchor in force.
type openings struct {
	current, previous opening
	count             int
}

func newStage(o StageOptions) (*stage, error) {
	if o.Timescale == 0 {
		o.Timescale = VideoTimescale
	}
	if o.SourceTimescale == 0 {
		o.SourceTimescale = MPEG2TSTimescale
	}
	if o.AvailabilityStart.IsZero() {
		o.AvailabilityStart = Epoch()
	}
	if o.MaxHeld == 0 {
		o.MaxHeld = DefaultMaxHeld
	}
	if o.SegmentDuration <= 0 {
		return nil, fmt.Errorf("timing: the grid needs a positive segment duration, got %d", o.SegmentDuration)
	}
	if o.ChunkDuration <= 0 {
		return nil, fmt.Errorf("timing: the grid needs a positive chunk duration, got %v", o.ChunkDuration)
	}
	if len(o.Tracks) == 0 {
		return nil, errors.New("timing: the anchoring stage needs at least one declared track")
	}
	if o.Classification.JudgeFrames < 1 {
		// The upper bound, the frames left in the GOP, is a fact of the feed,
		// so judge applies it as each IDR is judged.
		return nil, fmt.Errorf(
			"timing: the classification policy judges %d frames after a shifted keyframe; "+
				"it takes 1 to the frames left in the GOP", o.Classification.JudgeFrames)
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}

	video, reference := 0, o.ReferenceVideo
	for id, track := range o.Tracks {
		if track.Video {
			video++
			if o.ReferenceVideo == "" && (reference == "" || id < reference) {
				reference = id
			}
		}
	}
	if video == 0 {
		return nil, errors.New(
			"timing: no declared track is video, so no GOP-start IDR can anchor the interval (ADR-0002)")
	}

	// The noise gauge is present at 0 for every declared video track from the
	// start, so the residual family exists before the first frame (MON-11's
	// first-increment trap).
	if o.Report != nil {
		for id, track := range o.Tracks {
			if track.Video {
				o.Report.FrameNoise(id, 0)
			}
		}
	}

	built := &stage{
		options:     o,
		tracks:      make(map[api.TrackID]TrackGrid, len(o.Tracks)),
		anchorIndex: -1,
		reference:   reference,
	}
	built.invariants = newInvariantCheck(built)
	if !o.InheritedTimeline {
		return built, nil
	}

	// An inherited timeline states its grid rather than measuring it, so the
	// grid exists before the first unit and every estimation below `built` is
	// unreached (StageOptions.InheritedTimeline). The anchor is the one fact a
	// declaration cannot carry — where the encoder's timeline sits on the grid —
	// and the first fragment boundary states it exactly, so the latch below
	// stays and only its constructor changes.
	if o.FrameRate.Num <= 0 || o.FrameRate.Den <= 0 {
		return nil, fmt.Errorf(
			"timing: an inherited timeline needs a declared frame rate, because the grid is built "+
				"before the first unit and nothing on that path estimates one; got %d/%d",
			o.FrameRate.Num, o.FrameRate.Den)
	}
	grid, tracks, err := built.regrid(o.FrameRate)
	if err != nil {
		return nil, err
	}
	built.grid, built.tracks, built.built = grid, tracks, true
	return built, nil
}

// estimating reports whether this stage has any of ADR-0002's estimation left
// to do: a frame rate to lock, an IDR cadence to measure, an arrival to snap.
//
// An inherited timeline has none — the grid came from the declaration and the
// anchor comes from the encoder's own tfdt — and this is the whole of that
// bypass, read at the two sites the estimators are called from. It is one
// predicate and not a branch inside each estimator on purpose: this is a
// second anchor, not a special case in the first, so SnapToGrid, observeRate
// and observeGOP are untouched and simply never called.
//
// What it costs is stated where it is paid: with no cadence measured, gopOf
// answers 0 for every track, so PKG-6's checkGOP and checkSegmentStart return
// early and neither check runs on such a channel. The door refuses instead — a
// video fragment that opens a position on a sample that is not a sync sample
// earns ingest.RefusedNotSyncStart — which is what makes that acceptable.
func (s *stage) estimating() bool { return !s.options.InheritedTimeline }

// placing reports whether this stage has both facts a grid position needs: the
// grid itself (TIME-1) and an anchor on it (ADR-0002).
//
// The two arrive in either order, which is why this is a predicate rather than
// one flag. On the arrival-time path they arrive together, in observeRate: the
// anchoring IDR is latched first and the grid is built from the steps after it,
// so `built` implies `anchored` there. On an inherited timeline the grid exists
// before the first unit and the anchor waits for the first fragment boundary,
// so `built` is true while `anchored` is still false — and the units in between
// are held and replayed exactly as they are on the other path.
func (s *stage) placing() bool { return s.built && s.anchored }

// anchorFor is the map from one track's timestamps onto the grid: the channel
// anchor, or this track's own override where it has one (trackAnchors).
//
// Every site that turns a timestamp into a grid position reads this rather than
// s.anchor, and that is the whole of the second anchor's reach — place, drift,
// stranded and refuse. The channel anchor is still what breakAnchor replaces
// and what an Interval boundary publishes, because those are channel-level acts
// and an override is not one.
func (s *stage) anchorFor(track api.TrackID) Anchor {
	if anchor, overridden := s.trackAnchors[track]; overridden {
		return anchor
	}
	return s.anchor
}

// forward places one unit and sends whatever that made emittable. It reports false
// when the context ended mid-send, which is the only way it stops early.
// log states one of this stage's encoder facts — something an operator has to
// be told and no counter can carry, because the numbers in it are rationals and
// durations rather than a series (MON-12). It is a method rather than a bare
// field read so that every site spells the package prefix once.
func (s *stage) log(message string, args ...any) {
	s.options.Logger.Warn(message, args...)
}

// note states something this stage *did* successfully, at INFO.
//
// The level is the whole difference and it is not cosmetic. A WARN line is a
// standing claim that a human should look at the channel, and every live
// scenario's teardown sweep reads the node's WARN lines as findings unless the
// scenario declared them by name. A per-track anchor is an ordinary, successful
// absorption — it happens on any encoder restart where the audio half
// corroborates before the video half does — so logging it at WARN would put a
// line nobody should act on into every outage lane in the suite and into every
// operator's alerting, for the one event that means the node handled it. What
// an operator is warned about here is the *refusal*, and that has a counter and
// an alert of its own (open_origin_units_unanchorable_total, runbook A26).
func (s *stage) note(message string, args ...any) {
	s.options.Logger.Info(message, args...)
}

// fault reports a stop the stage chose, for the callers that told it how.
func (s *stage) fault(err error) {
	if s.options.Fault != nil {
		s.options.Fault(err)
	}
}

func (s *stage) forward(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) (alive bool) {
	// One that fails is a stop: the stage is abandoned next, and judged
	// there, once, on the state it stops in (dev-1763).
	defer func() {
		if alive {
			s.checkInvariants()
		}
	}()

	// Before the declared-track check, because a datagram that arrived is a
	// reading of the clock whichever elementary stream it carried.
	if unit.ArrivalTS.After(s.arrived) {
		s.arrived = unit.ArrivalTS
	}

	track, declared := s.options.Tracks[unit.TrackID]
	if declared && s.invariants != nil {
		s.invariants.watch.in++
	}

	// The clock moved, so whatever it has now reached goes out — here rather than
	// only in emit, so a stretch of units this stage drops or holds as evidence
	// still lets the queue advance behind them. A stop that finds the drain
	// leaves this unit unplaced: counted, as abandon counts what the stage held
	// (dev-658, dev-1677).
	if !s.drainPaced(ctx, out) {
		if declared {
			s.discardOn(StageEdge, unit)
		}
		return false
	}

	if !declared {
		// An undeclared track is the demux's business to report, not this stage's
		// to guess a grid position for.
		return true
	}
	// Resumptions recorded the unit as ingest stamped it, so it is asked before
	// the unwrap; what this stage keeps of it is unwrapped, as its held run is.
	resumed := unit.Discontinuity && s.options.Resumed != nil && s.options.Resumed(unit)
	unit = s.unwrap(unit)
	if resumed {
		if s.resumed == nil {
			s.resumed = map[api.TrackID]resumedUnit{}
		}
		s.resumed[unit.TrackID] = resumedUnit{dts: unit.DTS, arrival: unit.ArrivalTS}
	}

	if s.placing() {
		if track.Video && s.estimating() {
			s.observeGOP(unit)
		}
		// Defence, reached by no known shape (dev-2727): every path that takes the
		// reference's run in a step wait ends the wait first. Without it, a
		// channel with no other track would hold its pacer until the input ends.
		if _, holding := s.suspect[s.reference]; !holding {
			s.waitFor(waitStep, false)
		}
		if s.waits != waitNone && unit.TrackID != s.reference {
			s.parked = append(s.parked, unit)
			return !s.epochLapsed(unit) || s.endWait(ctx, out)
		}
		if unit.TrackID == s.reference && !s.offsetImplausible(unit) {
			// send drops an implausible unit unjudged, and the epoch waits on.
			if run, holding := s.suspect[s.reference]; s.waits == waitEpoch && holding && len(run.held) > run.from &&
				s.rateAcrossEpoch(append(slices.Clip(run.held[run.from:]), unit)) == VerdictReconfigured {
				// No rate to fit across this step: the IDR breaks alone, as before the wait,
				// and the unit follows it (dev-2020).
				return s.endWait(ctx, out) && s.send(ctx, unit, out) && s.unpark(ctx, out)
			}
			s.waitFor(waitEpoch, false)
		}
		return s.send(ctx, unit, out) && s.unpark(ctx, out)
	}

	if len(s.held) >= s.options.MaxHeld {
		// The stream never produced an IDR and two agreeing steps, so the grid is
		// unknowable. Dropping the held units would silently lose media;
		// stopping is the honest answer and the supervisor's to report (ING-12).
		//
		// Said before returning, because the return itself cannot say it: the
		// caller sees a closed channel either way, and which of the two happened
		// is the whole difference between a channel that was stopped and a
		// channel that could not be packaged.
		//
		// The unit it stops on is counted, as abandon counts the held ones
		// (dev-658, dev-1677).
		s.discardOn(StageEdge, unit)
		if s.gridRefusal != nil {
			// The stream did state a grid and this channel refused it, so the
			// sentence below would be false. Which of the two happened is the
			// difference between a feed to investigate and a segment duration to
			// retype, and only the refusal carries the duration to retype it to.
			s.fault(fmt.Errorf(
				"timing: held %d units after refusing the grid the stream's frame rate names: %w",
				s.options.MaxHeld, s.gridRefusal))
			return false
		}
		// Which tracks filled it is the difference between a feed with no
		// video and one whose video states no grid (dev-2528).
		video := 0
		for _, held := range s.held {
			if s.options.Tracks[held.TrackID].Video {
				video++
			}
		}
		if video == 0 {
			s.fault(heldBeforeVideo{fmt.Errorf(
				"timing: held %d units, all %d of them audio, before any video unit arrived, so no interval "+
					"can be anchored (ADR-0002)", s.options.MaxHeld, len(s.held))})
			return false
		}
		s.fault(fmt.Errorf(
			"timing: held %d units, %d of them audio, without the stream stating a grid — %d video units "+
				"arrived and no GOP-start IDR and inter-frame step among them, so no interval can be anchored "+
				"(ADR-0002)", s.options.MaxHeld, len(s.held)-video, video))
		return false
	}
	if s.heldImplausible(unit) {
		// Before it can be taken as the anchoring IDR: SnapToGrid pins the
		// Interval on that IDR's PTS, and one corrupt by a segment or more
		// put the whole Interval that far off (dev-727). The units held before
		// it are placed first, so its parameter sets wait for the next unit
		// of its track held after it (owed), as dropHeld hands them on (dev-945).
		s.owed.keep(unit)
		unit.ParamSets = nil
		s.refusePaced(unit, 0)
		return true
	}
	s.owed.give(&unit)
	s.held = append(s.held, unit)

	if !s.anchored {
		s.chooseAnchor(unit, track.Video)
	}
	if track.Video {
		if s.estimating() {
			s.observeRate(unit)
			s.observeGOP(unit)
		} else if s.anchored {
			s.inherit(unit)
		}
	}

	if !s.placing() && s.pending.rate.Num > 0 && len(s.held) >= s.options.MaxHeld {
		s.lockGrid(s.pending.rate, s.pending.fellBack, true)
	}
	if !s.placing() {
		return true
	}
	return s.replay(ctx, out)
}

// chooseAnchor latches the IDR the channel's first anchor is taken from: the
// first video IDR held on ReferenceVideo's track (dev-1390), since a ladder leg
// constantly more than half a frame early against the anchoring leg loses
// every position, and which leg arrives first is an exec race. The leg that
// anchors is the operator's, not the network's.
//
// It waits for that IDR only while the first video IDR held, from another
// track, is less than one segment old by arrival, and only while MaxHeld has
// room for the rate measurement the next anchor still needs (waitEnd): past
// either, it anchors on that first IDR, the rule before dev-1390, with the rate
// observeRate measured on its track during the wait. A GOP divides d, so a
// reference leg that is on air delivers an IDR within d of any other leg's,
// and the bound is read off the declaration as maxArrivalGap's is. A reference
// leg that is absent therefore costs a bounded wait and not the start: a
// degraded start goes on air without it.
//
// MaxHeld still caps the wait (ING-12, DefaultMaxHeld kept): about 5.2 s for
// two renditions and AAC at 25 fps, 4.1 s for three, so on a 6 s segment a
// reference IDR later than that is not waited for
// (TestAReferenceLegPastWhatMaxHeldHoldsIsNotWaitedFor).
//
// An inherited timeline is placed by its own tfdt, so which IDR anchors moves
// no position there, and it anchors on the first, as before.
func (s *stage) chooseAnchor(unit api.MediaUnit, video bool) {
	if s.waiting && (unit.ArrivalTS.Sub(s.held[s.firstIDR].ArrivalTS) > s.maxArrivalGap() ||
		s.waitEnd(s.held, s.firstIDR) < len(s.held)) {
		s.anchorIndex, s.anchored, s.waiting = s.firstIDR, true, false
		s.anchorTrack = s.held[s.firstIDR].TrackID
		if s.pending.rate.Num > 0 {
			s.lockGrid(s.pending.rate, s.pending.fellBack, false)
		}
		return
	}
	if !video || !unit.RandomAccess {
		return
	}
	reference := s.options.ReferenceVideo
	if reference == "" || unit.TrackID == reference || !s.estimating() {
		s.anchorIndex, s.anchored, s.waiting = len(s.held)-1, true, false
		s.anchorTrack = unit.TrackID
		// A rate measured on the first IDR's track is not this one's (observeRate).
		s.pending.rate, s.pending.fellBack = api.Rational{}, false
		return
	}
	if !s.waiting {
		s.firstIDR, s.waiting = len(s.held)-1, true
	}
}

// waitEnd is where in held the start wait's count ends it, for the wait opened
// on the video IDR at first, or len(held) while it has not: the first unit that
// leaves no more room under MaxHeld than an anchor latched there still needs to
// name its rate, since observeRate's rate is the anchoring track's and a unit
// past MaxHeld with no rate faults the stage (ING-12). That room is need frames
// at r units held per frame, r measured off held as the units from first to its
// track's latest frame over the frames between: a frame still arriving would
// read r high and end the wait early, and with no frame yet there is no r and
// no end. need is maxRateSteps until first's track names its rate (observeRate
// counts its steps during the wait), and the steps it took after: a fallback
// anchor then latches with its rate and needs none, and a reference IDR latched
// in its place is on the same clock and is given as many, since one latched at
// MaxHeld − 1 would fault at MaxHeld (dev-1416: derived from maxRateSteps, MaxHeld
// and the feed's interleave). Invariant A4 reads the same end.
//
// maxRateSteps is a quantised clock's need, and an exact clock names its rate
// in two agreeing steps, by first's track's second frame, which observeRate
// reads after chooseAnchor: so the unnamed need ends nothing until a third
// frame. On a ladder holding more than MaxHeld/maxRateSteps units a frame it
// would otherwise end the wait at the first frame, before a rate could be
// named on any clock (dev-1853); on a quantised one there, every anchor faults at
// MaxHeld with no rate, with or without this.
func (s *stage) waitEnd(held []api.MediaUnit, first int) int {
	frames, last, need := 0, first, maxRateSteps
	for i := first + 1; i < len(held); i++ {
		named := s.named.steps > 0 && i-first > s.named.units
		if named {
			need = s.named.steps
		}
		if held[i].TrackID == held[first].TrackID {
			frames, last = frames+1, i
		}
		if frames > 0 && (named || frames > 2) && s.options.MaxHeld-(i+1) <= (need*(last-first)+frames-1)/frames {
			return i
		}
	}
	return len(held)
}

// replay emits the held units once the grid exists.
//
// A video unit ahead of the anchoring IDR is dropped here: a segment can only
// start on an IDR, so a partial leading GOP has no segment it could open. That is
// a rule about *tracks* — audio needs no IDR — and it is the only one this
// function applies. So a video track's units from its own IDR held ahead of the
// anchor are kept: they are not a partial GOP, and since the anchor waits for
// ReferenceVideo's IDR (chooseAnchor) another leg's often comes first (dev-1390).
// An inherited timeline anchors on the first IDR it can inherit, so one held
// ahead of that is one it could not, and is dropped as before.
//
// It used to be stated with a second half that read as a rule and was really an
// assumption: that everything which is not a leading video frame "belongs on the
// grid exactly where its own timestamp puts it". The first half stands. The
// second was true of the track and false of the Interval, and the difference cost
// a permanent hls.js stall to find — an audio frame that leads the anchoring IDR
// maps *before* the instant its own Interval opened, which is a position no
// anchor can hold whatever track it is on. place is where that is decided now,
// uniformly and for every path into the output, and this function is left with
// the one question only it can answer: which held units precede the anchor in the
// buffer it is draining.
//
// A paramset epoch that rode on a unit nothing emits is carried onto the next
// unit of that track rather than lost with it — see drop, which is where that
// happens for every unit this stage declines to emit.
func (s *stage) replay(ctx context.Context, out chan<- GridUnit) bool {
	held := s.held
	s.held = nil

	// A takeover that kept the map on a leg other than the reference passes over
	// the reference's GOPs off it too, since strays would re-anchor on the
	// first (dev-2479).
	passedOver := s.takeover && s.anchorDrift.kept && s.anchorTrack != s.reference
	opened := map[api.TrackID]bool{}
	for i, unit := range held {
		track := s.options.Tracks[unit.TrackID]
		offMap := passedOver && unit.TrackID == s.reference && !s.onItsBoundary(unit, s.tracks[unit.TrackID])
		opened[unit.TrackID] = opened[unit.TrackID] || unit.RandomAccess && !offMap
		ownIDR := s.estimating() && opened[unit.TrackID]
		// The anchoring track's own IDRs ahead of its anchor are the GOPs a
		// takeover passed over to keep the running node's map (dev-2476).
		if track.Video && i < s.anchorIndex && (!ownIDR || unit.TrackID == s.anchorTrack) {
			// A channel starting: counted on StageEdge (dev-658).
			s.discardOn(StageEdge, unit)
			continue
		}
		if !s.send(ctx, unit, out) {
			s.unsent = append(s.unsent, held[i+1:]...)
			return false
		}
	}
	// A refused unit no later unit of its track was held after: every unit
	// before it is placed now, so its sets go to the track's next one (owed).
	for track, sets := range s.owed {
		s.drop(api.MediaUnit{TrackID: track, ParamSets: sets})
	}
	s.owed = nil
	return true
}

// trackTimescale is the timescale a track's samples are counted in: its declared
// one, or the Configuration's for a video track that did not state one.
func (s *stage) trackTimescale(t Track) int64 {
	if t.Timescale > 0 {
		return t.Timescale
	}
	if t.Video {
		return s.options.Timescale
	}
	return AudioTimescale
}

// send takes one unit past the anchor: either it still agrees with the anchor in
// force and goes downstream, or it is evidence of a break and goes into its
// track's evidence buffer for ADR-0008 to judge.
//
// The two thresholds this crosses are deliberately different numbers with
// different jobs, and collapsing them would lose one of the two. DriftTolerance
// asks "does this unit continue its track's timeline, or break it" — a step wider
// than half a segment cannot be concealed inside one by definition, so past it
// the unit is held. The plausibility clamp asks "can this unit be placed on the
// grid at all", and it applies where a unit is actually emitted, which is why it
// lives in place rather than here: a run that re-anchors is emitted against the
// anchor it established, where the very units that failed the old anchor pass.
func (s *stage) send(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) bool {
	trackGrid, known := s.tracks[unit.TrackID]
	if !known {
		return true
	}
	s.followItsVideo(unit)
	if s.offsetImplausible(unit) {
		s.implausible(unit, trackGrid)
		return true
	}
	if held, judging := s.judging[unit.TrackID]; judging {
		decided, alive := s.judge(ctx, held, unit, trackGrid, out)
		if !decided && !alive {
			// A stop caught the release, and the unit deciding it is
			// left in flight, as a failed send leaves one (dev-1677).
			s.unsent = append(s.unsent, unit)
		}
		if decided || !alive {
			return alive
		}
	}
	if s.waits == waitStep && unit.TrackID == s.reference || s.anomalous(unit, trackGrid) {
		return s.hold(ctx, unit, out)
	}

	// A unit that continues its track's own timeline is the evidence that
	// whatever that track was holding never became a shift: ADR-0008 conceals a
	// lone anomaly rather than opening a boundary for it.
	if !s.releaseConcealed(ctx, unit.TrackID, &unit, out) {
		s.unsent = append(s.unsent, unit) // as above (dev-1677)
		return false
	}
	if taken, alive := s.band(ctx, unit, trackGrid, out); taken || !alive {
		return alive
	}
	s.stepOn(unit)
	if s.misplaced(unit, trackGrid) || s.strays(unit, trackGrid) {
		return s.realign(ctx, unit, false, out)
	}
	if s.lateAgain(unit, trackGrid) {
		return s.realign(ctx, unit, true, out)
	}
	if s.judgeable(unit, trackGrid) {
		if s.judging == nil {
			s.judging = map[api.TrackID]*judgement{}
		}
		s.judging[unit.TrackID] = &judgement{idr: unit, anchor: s.anchorFor(unit.TrackID)}
		return true
	}
	s.followStep(unit, trackGrid)
	_, alive := s.place(ctx, unit, out)
	return alive
}

// sourceStep is the step from a track's last *placed* unit to this one, on the
// source clock and on *decode* timestamps — a clamp-refused unit was never
// produced and must not become the baseline, and DTS is evenly spaced whatever
// the picture reordering, so the entry trigger and classify's verdict measure
// the same run on the same clock.
//
// A 33-bit rollover never reaches it: unwrap has already carried the unit
// past the wrap, so a wrap measures as the one-frame step it is and continues
// the Interval.
//
// The second result is false while a track has placed nothing, unless the map
// of its own it is on put a unit below that map's boundary (mappedBelow). That
// map was measured on a corroborated run, so its timeline is judged, not a
// baseline nothing judged (dev-184): with reordered video an audio run held across
// its video's step presents before the IDR and is all put there, and its next
// unit, a stall late, was judged on the margin from zero and given a second map
// off its late arrival, the stall off its video (dev-2078).
func (s *stage) sourceStep(unit api.MediaUnit) (int64, bool) {
	previous, placed := s.lastPlaced[unit.TrackID]
	if !placed {
		tail, below := s.mappedBelow[unit.TrackID]
		if own, mapped := s.trackAnchors[unit.TrackID]; !below || !mapped || own != tail.on {
			return 0, false
		}
		previous = tail.dts
	}
	return unit.DTS - previous, true
}

// mappedTail is a unit a track's own map put below its boundary: its decode
// time, and the map (mappedBelow).
type mappedTail struct {
	dts int64
	on  Anchor
}

// unwrap carries a unit across its track's 33-bit rollovers (DEMUX-4, TIME-8),
// so the Anchor, which holds its anchored PTS absolutely, keeps placing it.
// Before dev-1061 a wrap re-anchored: one partial GOP, one Interval boundary and
// one counted re-anchor every 26.5 hours, with no fault behind any of them.
//
// A track's counter is the one that puts its unit's decode time within half a
// wrap of the newest unit any track placed (latestPlaced). A ladder's tracks
// share one clock and sit seconds apart at most, so for a track that is
// placing that is its own last unit give or take its skew: a step within the
// step tolerance *modulo 2^33* continues the timeline across one more wrap, and
// a step that is not one, a wrap plus five seconds say, is still the break it
// is and re-anchors. The counter is the track's own, because a ladder's tracks
// cross the wrap at different units (audio before video, one leg's mux phase
// before another's).
//
// The reference is the channel's and not the track's own last unit because a
// track can be away from its timeline for any length of time while its siblings
// keep placing: one that joins after the wrap, whose input dropped across it,
// or that was out for more than half a wrap (13.25 hours) with no wrap at all.
// Measured against its own last unit, or kept on its old counter, it would come
// back 2^33 from the anchor every other track is placed on, and a video leg
// there is refused for the rest of the process, since it cannot break an anchor
// its siblings agree with (dev-1061). Only when every track has been away that
// long is the reference stale, and then they agree with each other and the
// break is the channel's.
//
// A track on a clock of its own, an audio track reanchorTrack re-mapped, that
// sits near half a wrap from the video's could flip its counter as its offset
// drifts across that line; each flip costs one more re-map, whose shift cancels
// it.
//
// PTS is unwound against the unwrapped DTS, to whichever side of it is nearer:
// on a reordered stream PTS leads DTS and so wraps first, up to a GOP's
// reordering ahead of the unit whose DTS takes the counter.
//
// Both leave the stage unwrapped, on GridUnit.Unit, and not only as this stage's
// own arithmetic: the packager maps every unit through the anchor again from its
// own PTS and DTS. Only a TS framing's 90 kHz clock wraps at 2^33, and a tfdt is
// 64 bits, so another timescale, an inherited timeline and a channel with no TS
// input (NoTSFraming) are not touched. The counter moves one wrap per unit, so a
// tfdt that stepped many wraps would hold every unit until it caught up.
func (s *stage) unwrap(unit api.MediaUnit) api.MediaUnit {
	if s.options.SourceTimescale != MPEG2TSTimescale || s.options.InheritedTimeline || s.options.NoTSFraming {
		return unit
	}
	wraps := s.wraps[unit.TrackID]
	if reference := s.latestPlaced; s.placedAny {
		switch dts := unit.DTS + wraps*ptsWrap; {
		case dts < reference-ptsWrap/2:
			wraps++
		case dts > reference+ptsWrap/2:
			wraps--
		}
		if wraps != s.wraps[unit.TrackID] {
			if s.wraps == nil {
				s.wraps = map[api.TrackID]int64{}
			}
			s.wraps[unit.TrackID] = wraps
		}
	}
	unit.DTS += wraps * ptsWrap
	unit.PTS += wraps * ptsWrap
	switch {
	case unit.PTS < unit.DTS-ptsWrap/2:
		unit.PTS += ptsWrap
	case unit.PTS > unit.DTS+ptsWrap/2:
		unit.PTS -= ptsWrap
	}
	return unit
}

// drift is how far a unit's PTS-implied grid position sits from where its own
// wall-clock arrival says it belongs, in that track's timescale, **signed**:
// positive is a unit whose timestamps put it *ahead* of its own arrival — a
// position the wall clock has not reached — and negative is one that puts it
// behind. The sign is not decoration. The two directions have different causes
// and only one of them has an innocent one (see anomalous's margin, dev-198), so a
// caller that wants the distance alone takes magnitude of this rather than being
// handed it already taken.
//
// The two are never expected to agree exactly — encoder buffering, mux jitter
// and ordinary NTP-class skew all sit between them — but they are expected to
// agree to within a bounded margin, because every legitimate path onto this grid
// ties a unit's timestamp to real elapsed time: ADR-0002 anchors on an IDR's own
// arrival, and nothing downstream of that lets media time and wall time drift
// apart by more than jitter.
//
// The second result is false for a unit carrying no arrival stamp. That is not
// the same as a drift of zero: the unit holds no evidence either way, and both
// callers here answer it by letting the unit through rather than by deciding on
// a fact this stage does not have.
//
// It is false for the same reason on an inherited timeline, and that is a reuse
// of this answer rather than a widening of it: such a channel's grid position is
// the encoder's own tfdt over d, so there is no arrival-time claim for a unit to
// violate. A CMAF-Ingest unit does carry an ArrivalTS — the instant its POST was
// read — but that instant is the encoder's delivery latency and not a statement
// about where the unit belongs, and judging one against the other would read a
// reconnecting encoder that correctly continued its own timeline as a break.
//
// Both halves of the trade, because the second is a real loss:
//
//   - anomalous returns false at its !judgeable arm, so a returning feed's
//     12-second tfdt gap opens no Interval and costs no re-anchor — the anchor
//     never moved, which is what makes the gap a SegmentsMissing span rather
//     than a boundary.
//   - place's 60 s plausibility clamp is therefore off on this path. It exists
//     for a corrupt 33-bit PTS, and on this path a corrupt tfdt lands off the
//     grid and is refused at the door instead (ingest.RefusedOffGrid) — so what
//     is lost is the clamp's cover for a corruption that stayed *on* the grid,
//     which is a whole multiple of d and therefore an encoder that stepped a
//     round number of segments rather than a bit flip.
func (s *stage) drift(unit api.MediaUnit, trackGrid TrackGrid) (int64, bool) {
	if unit.ArrivalTS.IsZero() || s.options.InheritedTimeline {
		return 0, false
	}

	gridTime := s.anchorFor(unit.TrackID).GridTime(s.grid, unit.PTS, trackGrid.Timescale)
	return gridTime - s.grid.TicksSince(unit.ArrivalTS, trackGrid.Timescale), true
}

// placedOn records that a unit reached the output: the timeline its track now
// continues from.
func (s *stage) placedOn(unit api.MediaUnit) {
	if s.lastPlaced == nil {
		s.lastPlaced = map[api.TrackID]int64{}
	}
	if previous, placed := s.lastPlaced[unit.TrackID]; placed {
		if continues(previous, unit.DTS, s.stepTolerance()) {
			if s.unitStep == nil {
				s.unitStep = map[api.TrackID]int64{}
			}
			s.unitStep[unit.TrackID] = unit.DTS - previous
		}
	}
	s.lastPlaced[unit.TrackID] = unit.DTS
	s.baseSteps(unit)
	s.latestPlaced, s.placedAny = unit.DTS, true
	if s.placed == nil {
		s.placed = map[api.TrackID][]placedUnit{}
	}
	recent := append(s.placed[unit.TrackID], placedUnit{dts: unit.DTS, at: unit.ArrivalTS})
	s.placed[unit.TrackID] = recent
	if over := len(recent) - s.suspectBound(unit.TrackID); over > 0 {
		s.continuedAcross(unit.TrackID, recent[over].dts)
		s.placed[unit.TrackID] = recent[over:]
	}
}

// placedUnit is one unit a track placed: its decode time and its arrival.
type placedUnit struct {
	dts int64
	at  time.Time
}

// drop records that a unit will not reach the output, handing its parameter
// sets to the next emitted unit of its track. Which unit carries an epoch is
// the encoder's choice, and a Configuration is describable only once every
// track's epoch has arrived — dropping the one frame carrying the audio ASC
// once silenced both tracks of a healthy channel for a whole run. carry is the
// other half, deliberately a pair: what to do with a unit is decided in four
// places, and what to do with its parameter sets in none of them.
func (s *stage) drop(unit api.MediaUnit) {
	s.carried.keep(unit)
	s.cues.keep(unit)
}

// discard drops units a re-anchor left with no Interval to place them in, and
// counts them on ReanchorEdge (dev-645).
func (s *stage) discard(units ...api.MediaUnit) {
	s.discardOn(ReanchorEdge, units...)
}

// discardOn drops units through drop and counts them on edge, each on its own
// track (dev-768): ReanchorEdge for a re-anchor's, StageEdge for the rest this
// stage discards on purpose (dev-658).
func (s *stage) discardOn(edge string, units ...api.MediaUnit) {
	counts := map[api.TrackID]int{}
	for _, unit := range units {
		s.drop(unit)
		counts[unit.TrackID]++
	}
	s.counted += len(units)
	if s.options.Report != nil {
		for track, n := range counts {
			s.options.Report.DroppedOn(edge, track, n)
		}
	}
}

// carry hands whatever drop is holding for this track to a unit that is about to
// be emitted. A unit that already states its own epoch keeps it and retires the
// held one — a restated epoch is the encoder's own and the more recent of the
// two, so the older must not ride on the bare unit after it (dev-605).
func (s *stage) carry(unit api.MediaUnit) api.MediaUnit {
	s.carried.give(&unit)
	if lost := s.cues.give(&unit, s.options.SourceTimescale, s.options.driftTolerance()); lost > 0 {
		s.note("an SCTE-35 cue came with media this stage dropped at a break in its timeline, and is lost with it",
			"track", string(unit.TrackID), "cues", lost)
	}
	return unit
}

// handOn is the one rule for the parameter sets of a unit that will not be
// emitted: they go to a later unit of its track, which keeps its own if it
// states them (dev-605).
func handOn(sets *api.ParamSets, to *api.MediaUnit) {
	if to.ParamSets == nil {
		to.ParamSets = sets
	}
}

// pendingSets holds, per track, the parameter sets of a unit that will not be
// emitted, until a later unit of that track takes them (handOn).
type pendingSets map[api.TrackID]*api.ParamSets

// keep holds unit's sets, if it carries any, for its track's next unit.
func (p *pendingSets) keep(unit api.MediaUnit) {
	if unit.ParamSets == nil {
		return
	}
	if *p == nil {
		*p = pendingSets{}
	}
	(*p)[unit.TrackID] = unit.ParamSets
}

// give hands what p holds for unit's track to unit and retires it.
func (p pendingSets) give(unit *api.MediaUnit) {
	if sets, waiting := p[unit.TrackID]; waiting {
		handOn(sets, unit)
		delete(p, unit.TrackID)
	}
}

// hold appends one unit to its track's evidence buffer and acts on whatever
// verdict the run now supports.
func (s *stage) hold(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) bool {
	if s.suspect == nil {
		s.suspect = map[api.TrackID]*suspicion{}
	}
	run, holding := s.suspect[unit.TrackID]
	if holding && s.waits == waitStep && unit.TrackID == s.reference {
		// The run's verdict is the break it waits to place: each unit only
		// says whether the next position has begun (steppedOffLattice). A
		// session that skipped the gap, a run at its bound, or a unit that
		// steps again rather than continuing the run ends the wait.
		if !s.skippedTheLoss(run, unit) && len(run.held) < s.suspectBound(unit.TrackID) &&
			unit.DTS > run.held[len(run.held)-1].DTS {
			run.held = append(run.held, unit)
			return s.reanchor(ctx, unit.TrackID, s.runCause(unit.TrackID), out) || ctx.Err() == nil
		}
		if !s.endWait(ctx, out) {
			s.unsent = append(s.unsent, unit)
			return false
		}
		run, holding = s.suspect[unit.TrackID]
	}
	if holding && s.skippedTheLoss(run, unit) {
		// The session was read lost with the run undecided, and its track's
		// next unit skipped the gap rather than running through it: the run is
		// the lost session's tail, released concealed, and the session that
		// returned is judged on a run of its own (dev-2077). Judged as one run, the
		// two stretches did not corroborate, and the concealed release placed
		// the return on the anchor in force, the video's step off its arrival
		// once the gap reached the step, where each unit after it continued it.
		late := s.heldLate
		if !s.releaseConcealed(ctx, unit.TrackID, nil, out) {
			s.unsent = append(s.unsent, unit)
			return false
		}
		s.heldLate, holding = late, false
	}
	if !holding {
		run = &suspicion{}
		s.suspect[unit.TrackID] = run
		if step, comparable := s.sourceStep(unit); comparable && step < 0 && unit.TrackID == s.reference &&
			!unit.RandomAccess && s.unitStep[unit.TrackID] > 0 {
			s.referenceStep = step - s.unitStep[unit.TrackID]
		}
	}
	run.held = append(run.held, unit)
	if run.late == 0 {
		run.late = s.heldLate
	}
	s.heldLate = 0
	s.screenHeld(run)
	return s.judgeHeld(ctx, unit.TrackID, out)
}

// skippedTheLoss reports whether unit, its track's first since a tick read the
// session as lost, steps forward from run's last unit by more than the drift
// tolerance: media that skipped the gap, which a session returning in real time
// sends, and not media that runs through it, which a stalled feed catching up
// sends (TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap). A refused or
// awaiting run keeps its own course. An unbroken run (a Reanchored verdict that
// could not break, still held) does not: it is released concealed like an
// undecided one, and the return is judged on a run of its own.
func (s *stage) skippedTheLoss(run *suspicion, unit api.MediaUnit) bool {
	if run.lost != len(run.held) || run.refused || run.awaits {
		return false
	}
	return unit.DTS-run.held[len(run.held)-1].DTS > s.stepTolerance()
}

// judgeHeld acts on whatever verdict track's held run now supports: hold's
// judgement, which releaseFrom also gives a run the new anchor cannot place
// (dev-1809).
func (s *stage) judgeHeld(ctx context.Context, track api.TrackID, out chan<- GridUnit) bool {
	run := s.suspect[track]
	evidence := run.held[min(run.from, len(run.held)):]
	verdict := classify(evidence, s.options.Classification, s.lockedRate())
	if verdict == VerdictReconfigured && s.canBreakAnchor(track) && s.givenUp == waitNone {
		verdict = s.rateAcrossEpoch(evidence)
		// The wait lasts while the run is unjudged: parked units sent before its
		// verdict land on the anchor the verdict may replace (dev-2020). epochLapsed,
		// releaseLost and flush bound it.
		s.waitFor(waitEpoch, verdict == VerdictUndecided)
	}
	if run.restart && s.awaitsItsRestart(track, run) {
		// Still waiting for its video's verdict, whatever its own steps say: a
		// unit lost in the wait reads as a run that does not corroborate, and
		// released concealed, the audio sat on the abandoned anchor (dev-914).
		verdict = VerdictUndecided
	}
	if n := len(evidence); (verdict == VerdictConcealed || verdict == VerdictAbsorbed) &&
		n > 2 && n <= s.options.Classification.Debounce && corroborated(evidence[:n-1], s.lockedRate().tolerance()) {
		// The newest unit made the run long enough to judge and is all that
		// breaks it, and only the unit after it shows whether it is a lone
		// outlier, which screenHeld then drops (dev-822).
		verdict = VerdictUndecided
	}
	cause := s.runCause(track)
	run.unbroken = false
	switch verdict {
	case VerdictConcealed:
		// The run's own steps do not corroborate each other, so it is not what a
		// real discontinuity looks like. Released against the anchor in force,
		// where the plausibility clamp refuses whichever units that anchor cannot
		// place at all — which is where a bitflipped PTS ends up — and the
		// lone outliers in it are refused on the way (releaseConcealed).
		return s.releaseConcealed(ctx, track, nil, out)
	case VerdictAbsorbed:
		// The same release, and the same reason as far as this stage is
		// concerned: the timing says no boundary. What is different is that the
		// run carries a parameter-set epoch the sink has still to judge, and
		// releasing is what carries it there — an inband epoch changes the init
		// or it does not, and this function is not what knows which
		// (internal/channel's describesTheSameInit).
		return s.releaseConcealed(ctx, track, nil, out)
	case VerdictReanchored, VerdictReconfigured:
		if !s.canBreakAnchor(track) {
			if s.spliceConcealed(track) || s.onItsVideosMap(run.held[0]) {
				return s.releaseConcealed(ctx, track, nil, out)
			}
			// The channel anchor is not this run's to move — but the track's
			// own map onto the grid may be (dev-233), unless its video stepped
			// with it and is still on this one (dev-1470).
			if s.steppedWithItsVideo(track) {
				if run.awaits, run.restart = s.holdingReplay(s.reference), false; run.awaits {
					break
				}
				return s.releaseConcealed(ctx, track, nil, out)
			}
			// Nor while its reference holds a run from an IDR: the encoder begun
			// again, whose video breaks the anchor once it corroborates. Mapped
			// on its own first, the audio sat on the closed Interval's offset,
			// and its next unit on the break's map stepped inside the position
			// by the two snaps' difference: a hole the packager cut the rest of
			// the position at, or an overlap it dropped (dev-2496). Nor, for as long
			// as the Interval measured it ahead of its video and a frame, while
			// that run has still to open (dev-2711).
			if s.awaitsItsRestart(track, run) {
				run.awaits, run.restart = true, true
				break
			}
			if s.reanchorTrack(ctx, track, out) {
				return true
			}
			if ctx.Err() != nil {
				return false
			}
			run.refused = true
			break
		}
		if s.reanchor(ctx, track, cause, out) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		run.unbroken = true
	case VerdictRerated:
		// The run settled at a new frame rate, which the frame rate's owner is
		// the Configuration (TIME-1) makes a Configuration change and not a
		// re-anchor. Same authority rule: only the reference leg moves the
		// grid (canBreakAnchor, dev-1262).
		if !s.canBreakAnchor(track) {
			run.refused = true
			break
		}
		if s.rerate(ctx, track, cause, out) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
	case VerdictUndecided:
	}

	if len(run.held) < s.suspectBound(track) {
		return true
	}
	// The run outgrew its bound (ING-12), and what that means depends on what it
	// had decided by then.
	if run.refused {
		s.refuseHeld(track)
		return true
	}
	return s.releaseConcealed(ctx, track, nil, out)
}

// refuseHeld drops track's held run, judged refused (hold), counting it on A26
// and naming the leg once (leaveBand): at the evidence buffer's bound, or when
// the input ends first (flush, dev-2090).
func (s *stage) refuseHeld(track api.TrackID) {
	refused := s.take(track)
	s.leaveBand(refused[0])
	s.refuse(refused)
}

// epochLapsed says the reference's next unit is too late to wait for, now that
// unit is parked. A reference on air sends it one frame after the epoch's IDR.
// Past maxArrivalGap by arrival, a segment, the reference is not delivering. The
// reference's suspectBound on what is parked is a memory bound, not a time bound:
// it holds a burst delivered inside one segment of arrival, a replay stamped at
// bind, to what one held run may take (ING-12; dev-2020).
func (s *stage) epochLapsed(unit api.MediaUnit) bool {
	run, holding := s.suspect[s.reference]
	if !holding || len(run.held) == 0 || len(s.parked) >= s.suspectBound(s.reference) {
		return true
	}
	epoch := run.held[min(run.from, len(run.held)-1)]
	return !unit.ArrivalTS.IsZero() && !epoch.ArrivalTS.IsZero() &&
		unit.ArrivalTS.Sub(epoch.ArrivalTS) > s.maxArrivalGap()
}

// waitKind is what the reference waits for while the other tracks' units are
// parked (parked).
type waitKind uint8

const (
	waitNone waitKind = iota
	// waitEpoch: an out-of-band epoch's run waits to be judged
	// (rateAcrossEpoch, dev-1864).
	waitEpoch
	// waitStep: a stepped IDR's map waits for the next position's first unit
	// (steppedOffLattice, dev-2149).
	waitStep
)

// waitFor starts a wait of kind when on, and otherwise ends one of kind,
// leaving a wait of the other kind as it was.
func (s *stage) waitFor(kind waitKind, on bool) {
	switch {
	case on:
		s.waits = kind
	case s.waits == kind:
		s.waits = waitNone
	}
}

// endWait gives up the reference's wait: its run is judged as it was before
// the wait, and the parked units follow the break that verdict makes. An
// epoch's run takes classify's verdict, Reconfigured, as before dev-1864; a
// stepped IDR's run breaks as before steppedOffLattice, and rateAcrossEpoch
// does not judge it either (givenUp).
func (s *stage) endWait(ctx context.Context, out chan<- GridUnit) bool {
	kind := s.waits
	s.waits = waitNone
	if _, holding := s.suspect[s.reference]; holding {
		s.givenUp = kind
		alive := s.judgeHeld(ctx, s.reference, out)
		s.givenUp = waitNone
		if !alive {
			return false
		}
	}
	return s.unpark(ctx, out)
}

// unpark sends the units parked behind the reference's wait, once it no
// longer waits, leaving those after a failed send in unsent for abandon.
func (s *stage) unpark(ctx context.Context, out chan<- GridUnit) bool {
	if s.waits != waitNone {
		return true
	}
	parked := s.parked
	s.parked = nil
	for i, unit := range parked {
		if !s.send(ctx, unit, out) {
			s.unsent = append(s.unsent, parked[i+1:]...)
			return false
		}
	}
	return true
}

// rateAcrossEpoch carries the rate fit across an out-of-band parameter-set
// epoch on the reference leg (dev-1864). classify decides such an epoch
// Reconfigured the moment it is seen, before the run's steps are read, and the
// sink absorbs it when nothing init-defining moved. A real encoder's frame-rate
// change is that epoch: its SPS restates the VUI timing, which no init field
// carries. Acted on at once, the run re-anchored on the grid in force and the
// new rate was never read.
//
// So the run's first step decides whether there is a rate to fit. One frame at
// the locked rate, to within a timestamp quantum (lockedRate.tolerance, as
// settledRate reads a run), is no rate change, and the epoch is Reconfigured
// one unit later than classify said, on the same IDR. Nor is a step that is no
// broadcast rate's frame (fitBroadcastRate, the fit settledRate names a new
// rate with): that is a stall or a step, not a cadence, and a rate change can
// settle only on a rate the fit can name. Any other step has the
// run judged on its timing, as classify judges an inband epoch: a run that
// settled at a new rate is Rerated, and the Configuration that opens carries
// the epoch's sets; any other verdict is the epoch's Reconfigured.
//
// While the epoch waits for its verdict, the other tracks' units are parked
// (waitEpoch), so they meet the break where they met it before the wait:
// placed on the old anchor first, a ladder leg that did not restart placed
// one more position under the old Configuration than it did before.
func (s *stage) rateAcrossEpoch(evidence []api.MediaUnit) Verdict {
	locked := s.lockedRate()
	if locked.sourceTimescale <= 0 || locked.rate.Num <= 0 || locked.rate.Den <= 0 {
		return VerdictReconfigured
	}
	if len(evidence) < 2 {
		return VerdictUndecided
	}
	step := evidence[1].DTS - evidence[0].DTS
	frames := locked.frames(step)
	if _, frame := fitBroadcastRate(locked.sourceTimescale, step, 1, step, step); !frame || frames == 1 {
		return VerdictReconfigured
	}
	if frames > 1 {
		// Whole frames at the locked rate: frames lost after the IDR, or a rate the
		// locked one is a multiple of, 50 to 25. The next step tells them apart: one
		// frame at the locked rate is the old cadence resuming (dev-2020).
		if len(evidence) < 3 {
			return VerdictUndecided
		}
		if locked.frames(evidence[2].DTS-evidence[1].DTS) == 1 {
			return VerdictReconfigured
		}
	}
	timed := s.options.Classification
	timed.InbandParamSets = true
	if verdict := classify(evidence, timed, locked); verdict == VerdictUndecided || verdict == VerdictRerated {
		return verdict
	}
	return VerdictReconfigured
}

// frames is how many frames at the locked rate step spans, to within a
// timestamp quantum (tolerance), and zero when it spans no whole number.
func (l lockedRate) frames(step int64) int64 {
	frame := l.sourceTimescale * l.rate.Den
	n := (step*l.rate.Num + frame/2) / frame
	off := step*l.rate.Num - n*frame
	if off < 0 {
		off = -off
	}
	if n < 1 || off > l.tolerance()*l.rate.Num {
		return 0
	}
	return n
}

// lockedRate is the Configuration's timing as classify reads it, and the zero
// value while no grid has been built.
func (s *stage) lockedRate() lockedRate {
	if !s.built {
		return lockedRate{}
	}
	return lockedRate{
		sourceTimescale: s.options.SourceTimescale,
		rate:            s.grid.Config().FrameRate,
	}
}

// take removes a track's held run and returns it.
func (s *stage) take(track api.TrackID) []api.MediaUnit {
	run, holding := s.suspect[track]
	if !holding {
		return nil
	}
	delete(s.suspect, track)
	return run.held
}

// heldTracks lists the tracks still holding a run, in name order.
func (s *stage) heldTracks() []api.TrackID {
	tracks := make([]api.TrackID, 0, len(s.suspect))
	for id := range s.suspect {
		tracks = append(tracks, id)
	}
	slices.Sort(tracks)
	return tracks
}

// release emits a held run in arrival order.
//
// A re-anchor's run is screened for lone timestamp outliers as a concealing
// release is (releaseScreened, dev-820): a unit continuous with neither
// neighbour is a corrupt timestamp whatever anchor places it, and placed it
// sat positions off, uncounted, and held its track in the pacer behind it.
func (s *stage) release(ctx context.Context, track api.TrackID, run []api.MediaUnit, out chan<- GridUnit) bool {
	return s.releaseScreened(ctx, track, run, true, out)
}

// place puts one unit on the grid against the anchor in force and hands it
// downstream, unless it belongs to no Interval or the plausibility clamp refuses
// it.
//
// A unit mapping below the anchor's boundary belongs to the Interval that just
// closed, whose anchor this stage abandoned — nothing can place it, so it is
// dropped on whichever track it arrived, and counted on ReanchorEdge once an
// anchor has been replaced (dev-645) (the general form of the rule reanchor
// applies to the anchoring run). Clamping it up would rewrite its PTS, which
// this build never does (the build's choice, dev-1254); left in, an audio frame
// leading video at a restart becomes a one-sample runt segment advertised as a
// full #EXTINF on the wrong side of EXT-X-DISCONTINUITY, which wedged hls.js
// permanently on a live channel.
//
// The plausibility clamp is the last line of defense against a corrupt
// timestamp: a 33-bit PTS is one bitflip from hours off the grid, and such a
// unit must never become the store's high-water mark for {configID, track}. Its
// refusal is counted — a timestamp disagreeing with its own arrival is a fact
// about the feed, and this is the only place that sees it.
//
// The first result says whether the unit was emitted; the second is the stage's
// usual "keep going".
func (s *stage) place(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) (emitted, alive bool) {
	trackGrid, known := s.tracks[unit.TrackID]
	if !known {
		return false, true
	}
	// A unit on the decode time its track placed last steps zero from it, which
	// continues no timeline (continues) and gives the packager a sample of no
	// decode duration: an implausible timestamp, refused as a held outlier is
	// (B1 repeat, dev-1702). Re-stamping it is not this build's (dev-1254). misplaced
	// still reads it among its track's openings, as placed: an IDR on a repeated
	// decode time still says which position the encoder put an IDR in, and
	// without it the cadence's next IDR was not judged and one more position was
	// lost (TestAOneFrameLateStepWithItsIDRHalfAFrameLateReanchors, a frame
	// back); not in flight, as on the normal path.
	//
	// A unit that opens a parameter-set epoch is placed: it starts a new
	// Configuration, so the two go out under two, and a redundancy trunk
	// forwards a takeover's IDR whose sets differ whatever its DTS (dev-719,
	// dev-825), onto the decode time the other leg's unit of that instant took.
	// On an inherited timeline too: no door re-stamps, and refusing is not
	// re-stamping, so ING-14's verbatim tfdt still holds for what is placed.
	//
	// On the FLV door it is passed on, as before dev-1715, and counted apart
	// (DTSRepeated): FLV counts in milliseconds on one interleaved stream, and
	// GStreamer's flvmux clamps a late buffer's DTS up to the last one it wrote
	// on any track, so after a re-publish distinct frames, a P-frame among them,
	// share one stamp. The packager cannot write two samples at one decode time:
	// it drops an audio repeat, and a video repeat ends its position early, the
	// rest concealed (internal/packager fragment.go). Refused here, a lawful
	// sender moved A8's counter and a P-frame's GOP decoded from a missing
	// reference (dev-1786: "Place on FLV door").
	if last, placed := s.lastPlaced[unit.TrackID]; placed && s.flvRepeat(unit, last) {
		if !s.flvDoor() {
			if s.repeated == nil {
				s.repeated = map[api.TrackID]int64{}
			}
			s.repeated[unit.TrackID] = unit.DTS
			if !s.inFlight[unit.TrackID] {
				s.noteOpening(unit, s.cellOf(unit, trackGrid, s.anchorFor(unit.TrackID)))
			}
			s.implausible(unit, trackGrid)
			return false, true
		}
		if s.options.Report != nil {
			s.options.Report.DTSRepeated(unit.TrackID)
		}
	}

	if s.stranded(unit, trackGrid) {
		s.discard(unit)
		return false, true
	}
	if s.outsideBand(unit, trackGrid) {
		return false, true
	}

	anchor, inFlight := s.carriedBy(unit, trackGrid)
	// The Boundary a re-anchor owes this track goes on its first unit on the
	// anchor in force that actually reaches the output: not on one the closed
	// Interval's anchor carries, nor on one a track's own map places (neither
	// opens anything), and not on a unit refused below, which was never
	// produced, so a boundary stamped on it is one nothing downstream sees.
	opens := s.boundaryOwed[unit.TrackID]
	if anchor != s.anchor {
		opens = noBoundary
	}
	gridTime := anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale)
	segment := s.cellOf(unit, trackGrid, anchor)
	if idr, moved := s.lastIDR[unit.TrackID]; moved && idr.anchor == anchor && segment < idr.segment &&
		idr.at < trackGrid.PresentationStart(idr.segment) {
		// A unit never takes a position below the one its track's last IDR
		// opened: that IDR opened its position up to half a frame early, so a
		// frame after it up to as early belongs there and presents at or after
		// d·N once the packager moves the position by the IDR's offset. One
		// presenting before the IDR would still present before d·N, which no
		// position may (TIME-1).
		if anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale) < idr.at {
			s.refusePaced(unit, segment)
			return false, true
		}
		segment = idr.segment
	}

	// magnitude, because this clamp is about a corrupt timestamp and a bit flip
	// lands hours ahead of its own arrival as readily as hours behind. Neither
	// side of *this* bound has a mechanism explaining it, which is what separates
	// it from anomalous's margin.
	//
	// Before the Interval's own start, because a flip backwards lands below
	// it as well (dev-657): bit 32 off a PTS whose DTS is intact passes
	// anomalous's step arm and maps thirteen hours behind its arrival, and
	// judged on the boundary first it was dropped as if it were the leading
	// edge of a channel starting — on no series — or, on a channel that had
	// once re-anchored, counted as a re-anchor's discard with no re-anchor.
	//
	// Not while a resumed channel catches up on the map its log left (dev-2520):
	// its media arrives a downtime late, so its arrival says nothing of its
	// timestamp, and the PTS continuity check judges it alone.
	if drift, judgeable := s.drift(unit, trackGrid); judgeable && !s.catchingUp(unit) &&
		magnitude(drift) > TicksIn(defaultPlausibilityTolerance, trackGrid.Timescale) {
		s.refusePaced(unit, segment)
		return false, true
	}

	// Not a keyframe the cut rule puts in its anchor's own position: an IDR up
	// to half a frame below the boundary an anchor opens opens that position,
	// at stream start and at a re-anchor as mid-anchor (dev-1938): the anchoring
	// IDR jittered early off its lattice slot (dev-1793), and a sibling leg's
	// skewed early, which otherwise opened on its second frame and the packager
	// dropped the position (loseHead). An anchor's At is a boundary, so nothing
	// else below it shares that position.
	if at := s.grid.TicksSince(anchor.At, trackGrid.Timescale); gridTime < at && segment != trackGrid.Segment(at) {
		// A re-anchor's discard once an anchor has been replaced, and a channel
		// starting before that: both counted, on their own edges (dev-645, dev-658).
		edge := StageEdge
		if s.reanchored {
			edge = ReanchorEdge
		}
		if own, mapped := s.trackAnchors[unit.TrackID]; mapped && (anchor == own || inFlight) {
			if s.mappedBelow == nil {
				s.mappedBelow = map[api.TrackID]mappedTail{}
			}
			s.mappedBelow[unit.TrackID] = mappedTail{dts: unit.DTS, on: own}
		}
		s.discardOn(edge, unit)
		return false, true
	}

	if s.behindEmitted(unit, anchor, segment) {
		s.discardOn(StageEdge, unit)
		return false, true
	}

	placed := GridUnit{
		Unit:         s.carry(unit),
		Grid:         s.grid,
		Anchor:       anchor,
		Drift:        s.driftOn(anchor),
		OnInterval:   s.onInterval(unit.TrackID, anchor, inFlight, opens.interval),
		Segment:      segment,
		GOP:          s.gopOf(unit.TrackID),
		Boundary:     opens.interval,
		Reconfigures: opens.configuration,
		Cause:        opens.cause,
	}

	// A unit the pacer refuses is not this track's baseline either: sourceStep
	// measures the next unit's step against what was actually produced, so the
	// early return here is the same rule the plausibility clamp above follows.
	carried, alive := s.emit(ctx, placed, s.grid.InstantOf(gridTime, trackGrid.Timescale), out)
	if !alive {
		if carried && s.pacing(placed.Unit) {
			// Queued before a stop caught the drain: placed, and lastPlaced
			// says so, as for a unit the pacer holds (dev-1677).
			s.placedOn(unit)
		}
		return false, false
	}
	if !carried {
		return false, true
	}
	if s.lastEmitted == nil {
		s.lastEmitted = map[api.TrackID]emittedPosition{}
	}
	// An in-flight unit emitted on the closed Interval's anchor between two on
	// the anchor in force resets the mark: that fails open, to the packager.
	s.lastEmitted[unit.TrackID] = emittedPosition{anchor: anchor, segment: segment, dts: unit.DTS}
	if _, own := s.trackAnchors[unit.TrackID]; own && !inFlight {
		if s.ownSince == nil {
			s.ownSince = map[api.TrackID]int{}
		}
		s.ownSince[unit.TrackID] = s.breaks
	}
	if opens.interval {
		delete(s.boundaryOwed, unit.TrackID)
		delete(s.ownSince, unit.TrackID)
	}
	// The reference skews are stage state and not only a reported gauge, which
	// is why this sits outside the Report guard it used to be inside: a
	// per-track anchor syncs to the reference video's own distance from its
	// arrival (reanchorTrack), so a stage with no Reporter must still know it.
	if !unit.ArrivalTS.IsZero() {
		arrivalTicks := s.grid.TicksSince(unit.ArrivalTS, trackGrid.Timescale)
		skew := ticksDuration(gridTime-arrivalTicks, trackGrid.Timescale)
		// The frame's reorder delay: how far its PTS runs ahead of its DTS on
		// the grid (dev-2095, dev-2116).
		reorder := gridTime - anchor.GridTime(s.grid, unit.DTS, trackGrid.Timescale)
		if s.intervalDrift == nil {
			s.intervalDrift = map[api.TrackID]int64{}
		}
		// The Interval's own systematic offset on this track, recorded once —
		// see intervalDrift. The condition is the track's first placement under
		// the anchor in force, which is exactly what an absent entry means: the
		// map is cleared with lastPlaced whenever the anchor is replaced.
		if _, known := s.intervalDrift[unit.TrackID]; !known && !inFlight &&
			(s.remeasure.anchor != s.anchor || anchor != s.anchor || unit.PTS >= s.remeasure.from) {
			s.intervalDrift[unit.TrackID] = gridTime - arrivalTicks
			s.remeasured(unit, anchor)
			if s.intervalReorder == nil {
				s.intervalReorder = map[api.TrackID]int64{}
			}
			s.intervalReorder[unit.TrackID] = reorder
			if s.intervalDriftAt == nil {
				s.intervalDriftAt = map[api.TrackID]time.Time{}
			}
			if _, read := s.intervalDriftAt[unit.TrackID]; !read {
				s.intervalDriftAt[unit.TrackID] = unit.ArrivalTS
			}
		}
		switch unit.TrackID {
		case s.options.ReferenceVideo:
			s.latestReferenceVideoSkew, s.haveReferenceVideo = skew, true
			s.latestReferenceVideoReorder = ticksDuration(reorder, trackGrid.Timescale)
		case s.options.ReferenceAudio:
			s.latestReferenceAudioSkew, s.haveReferenceAudio = skew, true
		}
		if s.options.Report != nil {
			s.options.Report.IngestClockSkew(unit.TrackID, skew)
		}
	}
	// No A/V drift on an inherited timeline (dev-1672): its arrival instants are
	// object arrivals (a fetch or a POST), one per object, so the two skews
	// differ by the objects' phase and their units' places within them, not by
	// any lip-sync. The skews above stay: they are state, not only the gauge.
	if s.options.Report != nil && !s.options.InheritedTimeline &&
		s.haveReferenceVideo && s.haveReferenceAudio {
		// Video arrives in decode order, so its skew is read on a PTS that runs
		// ahead of its arrival by the frame's reorder delay; audio's is not
		// (dev-2116). The drift compares the two on their decode times.
		drift := s.latestReferenceVideoSkew - s.latestReferenceVideoReorder - s.latestReferenceAudioSkew
		s.options.Report.AVDrift(drift.Abs())
	}
	if s.options.Report != nil && !s.options.InheritedTimeline && !inFlight {
		at := func(track api.TrackID) int64 { return s.anchorFor(track).GridTime(s.grid, 0, trackGrid.Timescale) }
		s.options.Report.TrackOffset(unit.TrackID, ticksDuration(at(unit.TrackID)-at(s.reference), trackGrid.Timescale))
	}
	if !inFlight {
		// The input's shape, reported and never acted on (residual.go). A unit
		// carried by the replaced anchor sits on the closed Interval's lattice,
		// so its residual is not the new Interval's input.
		s.observeResidual(unit.TrackID, trackGrid, gridTime)
		// Nor does it open anything the cut rule judges the new one by.
		s.noteOpening(unit, segment)
		s.noteIDR(unit, trackGrid, anchor, segment)
		s.noteBand(unit, anchor, segment)
	}
	s.placedOn(unit)
	return true, true
}

// carriedBy is the anchor that places unit: the one in force, or, for a unit a
// judged jump left in flight, the anchor that jump replaced (inFlight, dev-1254). A
// unit the new anchor maps below its own boundary is the closed Interval's, and
// the replaced anchor places it where that Interval's own video was placed, at
// the A/V offset it had; the new anchor has no position for it and it was
// discarded. Only while the replaced anchor also maps it below that boundary,
// though: a late step moves the lattice by more than half a frame, and a unit
// carried past the boundary landed inside the new Interval, overlapping the
// units the new anchor places there, which the packager then dropped. Such a
// unit is the new anchor's, and so is the rest of the track's: its timeline runs
// on the new map from there, as it does from the track's first unit the new
// anchor places. A track on a map of its own (trackAnchors) is carried on that
// map, not on the channel's replaced anchor: that one never placed it, and
// carried there its unit moved back by the override's offset onto a map with no
// Boundary, which TIME-8 forbids (dev-2125). Below the new boundary is read on the
// track's own map, where B4 reads it too: a track whose timeline runs off the
// channel's (a ten-second step its video took alone) is past that boundary on
// the channel's map while its own puts it below, and the carry ended there
// dropped the run (dev-2106).
//
// A track still in flight when a second judged jump comes stays on the anchor
// that carried it (carriedOn, dev-2048): the one the second jump replaced never
// placed it, so carried there its first unit moved onto a map with no Boundary
// (TIME-8), and a Boundary paid there re-opens the older map behind the newer
// (the sink opens an Interval for a Boundary on any other anchor).
//
// Below a stepped IDR's lattice boundary (continuation, dev-2149) only the carrier
// is read: the new anchor is the continuation's map, and a track that did not
// step with the video sits that step off it there. On a backward step the
// closed Interval's tail was past the boundary on it, ended the carry and was
// placed the step ahead of its video, and the track's offset was read from it.
func (s *stage) carriedBy(unit api.MediaUnit, trackGrid TrackGrid) (Anchor, bool) {
	anchor := s.anchorFor(unit.TrackID)
	if !s.inFlight[unit.TrackID] {
		return anchor, false
	}
	replaced := s.carrierOf(unit.TrackID).anchor
	boundary := s.grid.TicksSince(anchor.At, trackGrid.Timescale)
	if s.continuation == (Anchor{}) && anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale) >= boundary ||
		replaced.GridTime(s.grid, unit.PTS, trackGrid.Timescale) >= boundary {
		s.inFlight[unit.TrackID] = false
		return anchor, false
	}
	return replaced, true
}

// onInterval is GridUnit.OnInterval for a unit of track placed on anchor: the
// anchor in force once a break set it, unless the track is back on it from its
// own map since that break and its unit opens no Interval (ownSince, dev-1963);
// or, in flight, the carrier a break set.
func (s *stage) onInterval(track api.TrackID, anchor Anchor, inFlight, opens bool) bool {
	setByBreak := anchor == s.anchor && s.breaks > 0
	returned := s.ownSince[track] == s.breaks && !opens
	return (setByBreak && !returned) || (inFlight && s.carrierOf(track).onInterval)
}

// carrier is the anchor that carries a track in flight, and whether a break
// set it (GridUnit.OnInterval).
type carrier struct {
	anchor     Anchor
	onInterval bool
}

// carrierOf is the anchor that carries track while it is in flight: the one
// the last judged jump replaced, unless the track was still in flight on an
// earlier one (carriedOn).
func (s *stage) carrierOf(track api.TrackID) carrier {
	if kept, carried := s.carriedOn[track]; carried {
		return kept
	}
	return carrier{anchor: s.abandonedAnchor, onInterval: s.breaks > 1}
}

// stillCarried is, for a judged jump about to replace the anchor, each track
// still in flight and the anchor carrying it.
func (s *stage) stillCarried() map[api.TrackID]carrier {
	kept := map[api.TrackID]carrier{}
	for track, flying := range s.inFlight {
		if flying {
			kept[track] = s.carrierOf(track)
		}
	}
	return kept
}

// replaceCarried is carriedBy's rule for what a judged jump finds in the pacer
// (dev-1794). A track placed ahead of its arrival waits there for its grid
// instant, so at the jump its queue holds units the replaced anchor placed at
// or past the new boundary, which B4 forbids. From the first such unit, the
// track's queue is re-placed on the anchor in force, in decode order, and the
// Boundary the jump owes the track goes on that first unit (TIME-8). Its
// timestamps are not rewritten; its position and instant are the new map's.
func (s *stage) replaceCarried() {
	for _, track := range s.pacedOrder {
		trackGrid, known := s.tracks[track]
		if !known || !s.inFlight[track] {
			continue
		}
		for i := range s.paced[track] {
			waiting := &s.paced[track][i]
			unit := waiting.unit.Unit
			if _, carried := s.carriedBy(unit, trackGrid); carried {
				continue
			}
			anchor := s.anchorFor(track)
			opens := s.boundaryOwed[track]
			delete(s.boundaryOwed, track)
			// Only breakAnchor calls this, after breaks++ and with trackAnchors
			// cleared, so anchor is the map that break set (OnInterval).
			waiting.unit.Grid, waiting.unit.Anchor, waiting.unit.OnInterval = s.grid, anchor, true
			waiting.unit.Segment = s.cellOf(unit, trackGrid, anchor)
			waiting.unit.Boundary = waiting.unit.Boundary || opens.interval
			waiting.unit.Reconfigures = waiting.unit.Reconfigures || opens.configuration
			if opens.interval {
				waiting.unit.Cause = opens.cause
			}
			waiting.at = s.grid.InstantOf(anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale), trackGrid.Timescale)
		}
	}
}

// placedBy is the timestamp whose grid time names a unit's position: its
// presentation time, except on an inherited timeline, where it is its decode
// time (dev-317).
//
// An inherited timeline's position is the fragment's tfdt over d
// (InheritTimeline, ING-14), and the door accepts a video fragment only when that
// division is exact, so the encoder has already said which position each of its
// samples belongs to: the fragment's. Its samples decode over [d·N, d·(N+1)), so
// decode time places every one of them there, whatever composition offsets the
// encoder chose. Presentation time does not. An encoder whose IDR carries a
// positive offset o presents its GOP over [d·N + o, d·(N+1) + o), and placing by
// presentation moved the GOP's last pictures into N+1, where they opened the
// position on a non-sync sample and lost it (loseHead). Re-cutting the encoder's
// fragment is re-timing, which TIME-3 and PKG-6 forbid on this path.
//
// An arrival anchor maps presentation time, because the IDR it snaps is pinned
// by its presentation time and the packager's lead puts that picture at d·N, so
// every other path is unchanged. Audio does not reorder, so the two readings
// agree for it on either anchor.
func (s *stage) placedBy(unit api.MediaUnit) int64 {
	if s.options.InheritedTimeline {
		return unit.DTS
	}
	return unit.PTS
}

// emittedPosition is where a track's most recent emitted unit went: its grid
// position, on which anchor, and its decode time.
type emittedPosition struct {
	anchor  Anchor
	segment int64
	dts     int64
}

// behindEmitted reports whether a unit is a reordered non-sync unit that its
// presentation time places below the position its track last emitted on the
// same anchor (dev-2019).
//
// A step on an arrival anchor can move a reordered GOP's tail across a boundary
// no IDR opens. The mini-GOP's P frame presents past d·(N+1) and opens N+1. The
// B-frames decoded after it present before that boundary, so TIME-1 places them
// in N (dev-2038: presentation placement). They reference that P, which N does not
// hold, and N has already been passed on. The packager dropped them there
// before this refusal. It dropped them silently as damaged, or as units for a
// position already settled. Refused here, they are counted on StageEdge, and no
// track's positions go back (TIME-8).
//
// Decode time advancing is what tells reordering from a step back. On a track
// that does not reorder, a unit decoding later also presents later, so it can
// never land below the unit before it on one anchor. A step back moves decode
// time back too. That case stays outside this refusal, where ADR-0008's dev-1156
// correction leaves it to the packager. So does a B-frame whose step back
// moved its decode time behind its own P's as well, which a double-rate leg
// meets on a step back of more than its frame but within the reference's:
// it goes back a position, which dev-2019's records hold. A sync unit is never
// refused here: it opens its own position.
func (s *stage) behindEmitted(unit api.MediaUnit, anchor Anchor, segment int64) bool {
	was, emitted := s.lastEmitted[unit.TrackID]
	return emitted && !unit.RandomAccess && was.anchor == anchor && segment < was.segment && unit.DTS > was.dts
}

// stranded reports whether a unit is the tail of the Interval the last break
// closed: media numbered on the timeline this stage abandoned, still arriving
// after the anchor that placed it was replaced.
//
// It is the rule place already applies below the anchor's boundary, stated from
// the side the arithmetic does not reach. A unit of the closed Interval whose
// timestamp happens to map *below* the new anchor is dropped there, because no
// Interval is open for it; one whose timestamp happens to map *above* it is not,
// and there is nothing about the position itself to say so — an encoder's
// timestamps are its own, and where two encoders' land relative to each other is
// an accident of when each of them started.
//
// Measured, that accident costs a whole position of audio. At a resolution
// change the new encoder's video breaks the anchor while the retired encoder's
// trailing audio is still on the wire; the audio arrives a few frames later,
// is mapped through the new anchor, and lands 2.56 s ahead of its own arrival —
// inside the plausibility margin, so it is placed, and it opens a position the
// clock has not reached. The resuming feed's real audio for the position
// *before* it then arrives, maps where it belongs, and is refused by the
// packager as a unit for a position already settled (dev-186, measured as a 3-in-20
// failure of TestAResolutionChangeKeepsBothProtocolsContinuous). What is lost is
// real media, and what is published in its place is the retired encoder's.
//
// Two bounds, and between them they are why this cannot strand a track the way
// keeping lastPlaced across a break did (dev-176):
//
//   - It applies only until the track places something. The first unit the new
//     timeline brings is not a continuation of the old one, so it is placed, and
//     from then on this answers false for the rest of the Interval.
//   - The unit has to continue the abandoned timeline, be placed by the anchor
//     in force ahead of its own arrival, *and* either be explained better by
//     the abandoned anchor than by the one in force or be placed more than
//     DriftTolerance ahead past its track's lead (dev-1137, below). No part
//     decides it alone, and the conditions after the first are not
//     decoration: a break opened on a torn run whose
//     timeline never stepped (dev-471) replaces the anchor under a timeline that
//     continues, so every unit after it continues the abandoned one — and the
//     first part on its own would drop the whole feed forever, which is dev-176's
//     stranded track by another route. Such a break can come at the drift
//     tolerance alone (dev-198), and the abandoned anchor, off by that much, can
//     then explain the resuming units better than the new anchor's snap does:
//     the audio after a torn return's IDR (dev-1102), or the IDR the new anchor
//     was taken from (dev-1121). A unit the anchor in force places at or behind
//     its arrival opens no position the clock has not reached, which is all
//     the tail costs, so it is never the tail; the snap rounds the new anchor
//     down onto the resuming timeline (ADR-0002), which puts the anchoring
//     track's own units there. A track arriving ahead of that one is placed
//     ahead by its lead and is still judged on the comparison, which is why
//     breakAnchor sets nothing aside after a splice it knows continues.
//   - And the window reaches forward only. A tail is media *after* where the
//     closed Interval stopped; a timeline that resumed below it is reached by
//     place's own drop below the anchor's boundary, which is the same rule from
//     the side the arithmetic does get to.
func (s *stage) stranded(unit api.MediaUnit, trackGrid TrackGrid) bool {
	last, closed := s.abandoned[unit.TrackID]
	if !closed || unit.ArrivalTS.IsZero() || s.options.InheritedTimeline {
		return false
	}
	if _, placed := s.lastPlaced[unit.TrackID]; placed {
		return false
	}
	window, known := s.segmentTicks()
	if !known {
		return false
	}
	if step := unit.DTS - last; step < 0 || step > window {
		return false
	}

	// Both readings on the track's own clock, and both are durations rather than
	// grid positions: a position only means something against the grid that
	// defines it, and these two anchors need not share one.
	arrival := s.grid.TicksSince(unit.ArrivalTS, trackGrid.Timescale)
	inForce := s.anchorFor(unit.TrackID).GridTime(s.grid, unit.PTS, trackGrid.Timescale) - arrival
	abandoned := s.abandonedAnchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale) - arrival
	if inForce > 0 && magnitude(abandoned) < inForce {
		return true
	}
	// And a unit placed more than DriftTolerance ahead of its arrival, past the
	// lead its track held over the anchoring track in the closed Interval, is
	// the tail whichever anchor explains it better (dev-1137): the new encode's
	// offset can put a retired tail nearer the new map than the old, and placed
	// it opens a position the clock has not reached. The lead is what keeps
	// audio that led its video all along (dev-1099) out of it. DriftTolerance is
	// how far drift may go before a break; here it is also how far ahead a unit
	// continuing the abandoned timeline may be placed.
	lead := TicksIn(max(s.abandonedLead[unit.TrackID], 0), trackGrid.Timescale)
	return inForce-lead > TicksIn(s.options.driftTolerance(), trackGrid.Timescale)
}

// magnitude is |ticks|.
func magnitude(ticks int64) int64 {
	if ticks < 0 {
		return -ticks
	}
	return ticks
}

func ticksDuration(ticks, timescale int64) time.Duration {
	return time.Duration(ticksToNanos(ticks, timescale))
}

// deliver is the send itself, and the one place this stage writes to its output.
func (s *stage) deliver(ctx context.Context, placed GridUnit, out chan<- GridUnit) bool {
	select {
	case <-ctx.Done():
		return false
	case out <- placed:
		if s.invariants != nil {
			s.invariants.watch.emitted = append(s.invariants.watch.emitted, placed)
		}
		return true
	}
}

// flush releases whatever the evidence buffers still hold, for the end of a
// stream.
//
// A run that was still being judged when the input closed is concealed: it never
// corroborated, and the units in it are content the plausibility clamp can still
// judge on its own. Dropping them instead would lose the tail of every channel
// that stopped mid-anomaly, which is the one moment a reader most wants the
// record to be complete. A run already judged refused did corroborate, and is
// refused as its bound would have refused it (refuseHeld, dev-2090): concealed, it
// went onto positions the map gives a timeline it is not on, uncounted.
// A unit the pacer is still holding is dropped rather than released, which is the
// opposite reading of the same moment and deliberately so. The evidence buffer
// holds *content whose position is already decided*; the pacer holds content
// whose position the clock has not reached, and the input has closed, so nothing
// will ever make it current. Releasing it would leave the channel's last act a
// span of media published into the future — which is exactly the state a
// restarting channel must not find, because its own anchor will be snapped from
// an arrival behind it.
//
// What the stage held before it could anchor at all goes too, and both are
// counted on StageEdge (dev-658): it is media, and it never reaches a viewer.
func (s *stage) flush(ctx context.Context, out chan<- GridUnit) {
	// A closed input's wait has no next unit coming to end it (dev-1864): an
	// epoch's, and then the step wait its verdict's break may start (dev-2149).
	// A step wait given up starts none, so neither runs twice.
	if (s.waits == waitEpoch && !s.endWait(ctx, out)) || (s.waits == waitStep && !s.endWait(ctx, out)) || !s.unpark(ctx, out) ||
		!s.releaseJudged(ctx, out) || !s.releaseBands(ctx, out) {
		s.abandon()
		return
	}
	for _, track := range s.heldTracks() {
		if s.suspect[track].refused {
			s.refuseHeld(track)
			continue
		}
		if !s.releaseConcealed(ctx, track, nil, out) {
			s.abandon()
			return
		}
	}
	s.abandon()
}

// abandon counts everything the stage still holds when it stops without being
// able to emit it, on StageEdge (dev-658): what a failed send left in flight
// (unsent), the units held before the first anchor (held), every track's
// evidence run (suspect), what a leg outside the band waits with (bands), and
// the pacer's queue. It is
// a stream's end after flush released what it could, and a stop by context,
// where nothing can be emitted at all: the supervisor cancelling a channel's
// pipeline at a stop, a reload that rebuilds it, or a node's shutdown.
// Emptying held ends the start wait too: firstIDR indexed it, and a stage that
// holds nothing waits for no reference IDR (A3, dev-1761). Every stop ends here,
// so the production check judges the stage here, once (dev-1763): D2 is judged
// on every stop path, the context's and releaseLost's included.
func (s *stage) abandon() {
	left := append(append(s.unsent, s.held...), s.parked...)
	s.unsent, s.held, s.parked, s.waiting = nil, nil, nil, false
	for _, track := range slices.Sorted(maps.Keys(s.judging)) {
		left = append(left, s.judging[track].idr)
		left = append(left, s.judging[track].after...)
	}
	s.judging = nil
	for _, track := range slices.Sorted(maps.Keys(s.bands)) {
		left = append(left, s.bands[track].held...)
		s.bands[track].held = nil
	}
	for _, track := range s.heldTracks() {
		left = append(left, s.take(track)...)
	}
	left = append(left, s.discardPaced()...)
	s.discardOn(StageEdge, left...)
	s.stopped = true
	s.checkInvariants()
}
