package timing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// TIME-8 forbids rewriting PTS to grid time. So the unit travels untouched and
// the grid position travels beside it.

// MPEG2TSTimescale is the 90 kHz clock every MPEG-2 TS timestamp is counted in
// (DEMUX-4). It is the default source timescale because it is the only transport
// M1 ingests, and naming it beats a 90000 in three call sites.
const MPEG2TSTimescale int64 = 90000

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
	// belongs to be an ordinary jitter or drift. The unit is dropped rather than
	// packaged, which is what keeps a single corrupted timestamp from becoming
	// the store's high-water mark for the life of the Configuration.
	PTSImplausible(track api.TrackID, seg int64)

	// UnitsUnanchorable reports a unit of a *corroborated* timeline shift this
	// stage would not act on, because the track it arrived on cannot break the
	// channel anchor and could not be given an anchor of its own either.
	//
	// It is not PTSImplausible and the difference is the whole reason it exists
	// (#233). That counter says the timestamps disagree with when they arrived,
	// which is a fact about the feed. This one says the timestamps agree with
	// each other, ADR-0008 judged them a real continuing shift, and this node
	// dropped the media anyway — a fact about the node. An operator who reads
	// the two as one series is told to go and look at an encoder that is
	// working.
	UnitsUnanchorable(track api.TrackID, seg int64)

	// IngestClockSkew reports signed PTS-derived grid time minus arrival time.
	IngestClockSkew(track api.TrackID, skew time.Duration)

	// IngestClockSkewPPM reports the rate at which the track's source clock runs
	// against this node's, in parts per million, positive for a source clock that
	// is fast. It is a slope over a bounded window of inter-frame steps, which is
	// what makes it a different reading from IngestClockSkew's instantaneous
	// distance rather than a rescaling of it: a momentary excursion moves that
	// gauge and not this one (TIME-5, m3-contribution AD-7).
	IngestClockSkewPPM(track api.TrackID, ppm float64)

	// SkewWindowRestarted reports that a track's clock-skew estimator threw away
	// its filter and its open slope window and began again from the current
	// reading, for a reason that was not a re-anchor — a repeated or backwards
	// decode timestamp on a track that already had an estimate in progress. The
	// window that follows a restart is a biased first window (see observeSkew),
	// so this is what says whether a published slope was taken in that regime or
	// out of it (#194).
	SkewWindowRestarted(track api.TrackID)

	// AVDrift reports the absolute distance between the latest audio and video
	// presentation instants placed by this stage.
	AVDrift(drift time.Duration)

	// Dropped reports n units lost on an edge of the pipeline. This stage
	// reports on two: ReanchorEdge, media a re-anchor left with no Interval to
	// place it in (#645), and StageEdge, what it discards outside one — the
	// pacer's tail at a stream's end and what a channel's first anchor leaves
	// behind (#658).
	Dropped(edge string, n int)
}

// ReanchorEdge is the fluxpackr_dropped_units_total edge this stage counts a
// re-anchor's discards on (#645): the media the pacer was still holding ahead
// of the clock for the abandoned anchor, the units of the anchoring run ahead
// of its IDR, a closed Interval's tail arriving after the new anchor, and
// media mapping below the new anchor's boundary. Every kind of re-anchor
// counts here — an encoder restart, a frame-rate change, #169's past-band
// break, the offset bound (#609) and a track's own re-map (#233) — and
// nothing else does: the units the very first anchor leaves behind are a
// channel starting, not a re-anchor, and are counted on StageEdge (#658).
//
// internal/monitor names it in its edge vocabulary from here, so the string
// is spelled once.
const ReanchorEdge = "timing-reanchor"

// GridUnit is the contract between anchoring and packaging. It is internal and
// never crosses pkg/api: the frozen surface carries access units, and a grid
// position is this process's arithmetic rather than a transport fact.
type GridUnit struct {
	// Unit is the access unit, carried verbatim. Its PTS and DTS are the
	// source's own and are never rewritten to grid time (TIME-8).
	Unit api.MediaUnit

	// Grid is the Configuration's grid. It travels on the unit because the grid
	// is a stream-derived fact this stage discovers — the frame rate is read off
	// the bitstream — and the sink publishes it as ConfigurationOpened. Carrying
	// it here keeps the trunk one edge with one owner instead of two that can
	// arrive out of order.
	Grid Grid

	// Anchor is the Interval's PTS-to-grid map, for the same reason.
	Anchor Anchor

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
	// stream would make the manifest disagree with the document (#77's shape).
	FrameRate api.Rational

	// InheritedTimeline says the channel's anchor is the encoder's own timeline
	// rather than an arrival instant: the position of a unit is its own
	// timestamp over d (ING-14, m3-contribution AD-6, InheritTimeline).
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

	// Tracks is the declared track set.
	Tracks map[api.TrackID]Track

	// ReferenceVideo and ReferenceAudio select the declared pair used by the
	// channel-scoped A/V drift gauge. Selection is explicit so neither map
	// iteration nor rendition arrival order can change its meaning.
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
	// purpose, which is #75 — LifecycleStopped with an empty reason, no log line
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
	// time — an encoder's opening burst otherwise publishes positions a restart's
	// arrival-snapped anchor (ADR-0002) then collides with. False by default, and
	// the default matters: a capture replayed at socket speed is *meant* to be
	// ahead of the clock (TestABurstDeliveredFeedIsNotADiscontinuity), so the
	// builder of the ingest states this rather than anything deriving it. A held
	// unit is never moved and never dropped: TIME-8 forbids rewriting its PTS,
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

	// Report receives the plausibility clamp's one SLI. Nil reports nothing.
	Report Reporter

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
	// of its track from an ingest session that followed a lost one (#471):
	// internal/ingest's Resumptions, asked once per flagged unit. Such a flag
	// has the run it opens judged on the anchor to its end, where every other
	// source of the flag is judged on its own unit. Nil answers no.
	Resumed func(api.MediaUnit) bool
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
	return defaultMaxPaced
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
// than published early (#196). Publishing early is what put the live edge in
// 1970 in #173 and restart-looped the channel for it: a position the clock has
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
// track's flood evict another track's media — the cross-track coupling #199
// exists to remove, reintroduced through the memory bound.
//
// 4096 is an order of magnitude above what the duration bound admits from an
// ordinary feed: thirty seconds is 1800 units at 60 fps video and ~1400 at
// 48 kHz AAC. Nothing a healthy encoder does approaches it, which is what makes
// tripping it a fact about the sender.
const defaultMaxPaced = 4096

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

	out := make(chan GridUnit)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				// Stopped by its context: nothing downstream will take what
				// it still holds, so that is counted, as a stream's end
				// counts it (#658).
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
// timestamps (history: 45a6efd, 84c04b0, ae361c9, and observeRate's scope).
// Per channel: options, held, anchorIndex/anchored/anchorTrack (one anchor per
// Interval, ADR-0002), grid/built (TIME-1), anchor. Per track, in a map:
// tracks, rates, cadences, skews, suspect, lastPlaced, lastAgreed, carried. The
// rate is the one entry that is both — see rates and observeRate.
type stage struct {
	options StageOptions
	tracks  map[api.TrackID]TrackGrid

	latestReferenceVideoSkew time.Duration
	haveReferenceVideo       bool
	latestReferenceAudioSkew time.Duration
	haveReferenceAudio       bool

	// held are every unit seen before the grid could be built. They are replayed
	// in arrival order the moment it can, so nothing the anchor covers is dropped —
	// and a paramset epoch that rode on a unit the replay skips is carried onto the
	// next unit of that track rather than lost with it.
	held []api.MediaUnit

	// anchorIndex is where in held the anchoring IDR sits, so the replay knows
	// which video units precede it.
	anchorIndex int
	anchored    bool

	// anchorTrack is the video track that IDR belongs to. It is the one stream the
	// Configuration's timing is read off: ADR-0002 already takes the grid's origin
	// from it, and observeRate takes the grid's frame rate from it for the reason
	// stated there.
	//
	// After that it is the track the channel's clock is read off — the offset
	// bound and #169's escalation — and it follows the clock that is placing
	// (#655): every re-anchor moves it to the track whose IDR the new anchor was
	// taken from, and a track that has placed nothing for the deadline grace
	// hands it on (followClock). Set once, a ladder whose first-anchoring input was lost
	// had both rules off for the rest of the channel's life.
	anchorTrack api.TrackID

	// rates is the frame-rate detection, one per video track: a step between two
	// renditions' frames is not a frame duration, and the anchoring track is not
	// known until its IDR arrives, so a single field would be written by every
	// video track and then read as one track's. The answer it feeds is still one
	// number — a Grid carries one FrameRate — and observeRate decides whose.
	// Stubbing the map out fails no test in this package (stated here, not as
	// licence to remove it): it protects maxRateSteps' one-step fallback.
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
	// StageOptions.Resumed said began a session after a lost one (#471), so a
	// run it opened is told from a run any other flag opened. See holdingTorn.
	//
	// A copy and not a lookup, because the ingest keeps only each track's
	// latest stamp: a second rebind during a held run would overwrite it and
	// release that run on the anchor it failed (#501). It is never pruned: one
	// entry per declared track, overwritten in place, and a stale one matches
	// no later run's head, whose DTS and arrival differ.
	resumed map[api.TrackID]resumedUnit

	// skews is the clock-skew slope, one per track: TIME-5's rate of change,
	// which is a fact about one source clock and one elementary stream's
	// timestamps. See skew and observeSkew.
	skews map[api.TrackID]*skew

	// lastPlaced is, per track, the source timestamp of the most recent unit this
	// stage emitted. It is what a new unit's step is measured against, which is
	// how a break in the source's timeline is told apart from a feed that is
	// merely early or late — see anomalous.
	lastPlaced map[api.TrackID]int64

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
	// from where the Interval sits rather than from zero (#233). A baseline
	// that tracked the latest reading would move with a drifting clock and the
	// forward arm would never fire at all, which is #169's cadence removed.
	intervalDrift map[api.TrackID]int64

	// intervalArrival is, per track, the arrival of the unit that recorded its
	// intervalDrift. With the clock's rate (clockRate) it says where the track
	// sits *now*: on a drifting clock a continuing unit reads its intervalDrift
	// plus the drift the clock has run since then, and a per-track anchor that
	// restored the first alone put the track that far from its video (#653).
	// Written and cleared with intervalDrift.
	intervalArrival map[api.TrackID]time.Time

	// trackAnchors are per-track overrides of the channel anchor: the map from
	// one track's timestamps onto the grid, when that track's own timeline has
	// moved and the channel's has not.
	//
	// **Why a second anchor exists at all.** ADR-0002 anchors on a GOP-start
	// IDR, so canBreakAnchor will not act on a run from a track that has none:
	// an audio run that corroborates is real evidence, but it is not evidence
	// this stage can act on channel-wide. Until #233 the only other answer was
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

	// remapped is what the log was last told about each track's own map, so a
	// timeline that keeps moving is not a line per re-map (noteRemap, #351).
	remapped map[api.TrackID]*remapNote

	// abandoned is lastPlaced as it stood when the most recent break replaced the
	// anchor: per track, the last source timestamp the *closed* Interval placed.
	// abandonedAnchor is the anchor that placed it. Together they are what tells
	// media of that Interval, still arriving, apart from the resuming feed's own
	// — see stranded.
	abandoned       map[api.TrackID]int64
	abandonedAnchor Anchor

	// lastAgreed is, per video track, the arrival stamp of the most recent unit
	// that still placed cleanly on the anchor in force.
	//
	// It is what decides blast radius. A corroborated run may only break the
	// anchor if no video track has agreed with it since that run began: one leg
	// of a pre-encoded ladder restarting on its own is that leg's problem, and
	// moving the grid under two renditions that are still correct is the wrong
	// answer to it (ADR-0012).
	lastAgreed map[api.TrackID]time.Time

	// carried holds the parameter sets of units this stage decided not to emit,
	// per track, until a unit of that track does go out. See drop.
	carried map[api.TrackID]*api.ParamSets

	// reanchored says an anchor this stage established has since been replaced
	// or overridden, so a unit place drops below an anchor's boundary is a
	// re-anchor's discard and counted on ReanchorEdge, rather than the leading
	// edge of a channel's first anchor.
	reanchored bool

	// unsent are units a failed send left in flight: the one deliver could not
	// hand on, and the rest of the run or replay it was part of. abandon
	// counts them with what the stage still holds (#658).
	unsent []api.MediaUnit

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

	anchor Anchor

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
	// One queue per track, and that is the whole of #199's fix. What each queue
	// claims is that its units are in *insertion* order, which is the order they
	// were placed in, which is decode order — the order the packager needs, and
	// the reason a grid-time sort is not the repair (B-frames). What no queue
	// claims is anything about the instants: `at` does not rise with insertion
	// even within one track, because presentation and decode order differ by the
	// reorder depth, and at a resolution change two lineages on one track are
	// numbered on two anchors and interleave arbitrarily. And nothing at all is
	// claimed *across* tracks, which is the point: a unit whose position the
	// clock has not reached now holds up its own track and no other (#184, #199).
	paced map[api.TrackID][]pacedUnit

	// pacedOrder is every track that has ever queued a unit, in the order each
	// first did. It exists because Go randomises map iteration and the order the
	// tracks drain in is the order the packager sees units in: iterating `paced`
	// directly would make cross-track delivery order differ run to run, which the
	// goldens and the byte-identity lanes read as a diff. Tracks are never
	// removed from it — it is bounded by the declared track count, and a track
	// whose queue is empty is skipped.
	pacedOrder []api.TrackID
}

// boundaryKind is what a released run's first emitted unit opens: nothing, a new
// Interval under the open Configuration, or a new Configuration.
//
// It is a named triple rather than two bools passed down four call sites,
// because "false, false" and "true, false" read as nothing at all at the point
// of call and the difference between the last two is a player-visible
// discontinuity against a whole new init.
type boundaryKind int

const (
	// noBoundary is every ordinary unit.
	noBoundary boundaryKind = iota

	// reanchorBoundary opens an Interval under the same Configuration (TIME-8).
	reanchorBoundary

	// reconfigureBoundary opens a Configuration, for a run that settled at a
	// new frame rate (classify's VerdictRerated).
	reconfigureBoundary
)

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
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}

	video := 0
	for _, track := range o.Tracks {
		if track.Video {
			video++
		}
	}
	if video == 0 {
		return nil, errors.New(
			"timing: no declared track is video, so no GOP-start IDR can anchor the interval (ADR-0002)")
	}

	built := &stage{
		options:     o,
		tracks:      make(map[api.TrackID]TrackGrid, len(o.Tracks)),
		anchorIndex: -1,
	}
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
// predicate and not a branch inside each estimator on purpose: m3-contribution
// AD-6 is "a second anchor, not a special case in the first", so SnapToGrid,
// observeRate and observeGOP are untouched and simply never called.
//
// What it costs is stated where it is paid: with no cadence measured, gopOf
// answers 0 for every track, so PKG-6's checkGOP and checkSegmentStart return
// early and neither check runs on such a channel. The door refuses instead — a
// video fragment whose first sample is not a sync sample earns
// ingest.RefusedNotSyncStart — which is what makes that acceptable.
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
//
// One reading takes s.anchor and is not a placement: observeSkew's drift, whose
// only output is a slope. It may, because an override differs from the channel
// anchor by a constant and reanchorTrack drops the track's skew state as it
// installs one, so every window is measured under a single map and the offset
// cancels out of each difference. A change that keeps skew state across a
// track re-map has to move observeSkew onto anchorFor first.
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
// an alert of its own (fluxpackr_units_unanchorable_total, runbook A26).
func (s *stage) note(message string, args ...any) {
	s.options.Logger.Info(message, args...)
}

// fault reports a stop the stage chose, for the callers that told it how.
func (s *stage) fault(err error) {
	if s.options.Fault != nil {
		s.options.Fault(err)
	}
}

func (s *stage) forward(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) bool {
	// Before the declared-track check, because a datagram that arrived is a
	// reading of the clock whichever elementary stream it carried.
	if unit.ArrivalTS.After(s.arrived) {
		s.arrived = unit.ArrivalTS
	}

	// The clock moved, so whatever it has now reached goes out — here rather than
	// only in emit, so a stretch of units this stage drops or holds as evidence
	// still lets the queue advance behind them.
	if !s.drainPaced(ctx, out) {
		return false
	}

	track, declared := s.options.Tracks[unit.TrackID]
	if !declared {
		// An undeclared track is the demux's business to report, not this stage's
		// to guess a grid position for.
		return true
	}
	if unit.Discontinuity && s.options.Resumed != nil && s.options.Resumed(unit) {
		if s.resumed == nil {
			s.resumed = map[api.TrackID]resumedUnit{}
		}
		s.resumed[unit.TrackID] = resumedUnit{dts: unit.DTS, arrival: unit.ArrivalTS}
	}

	if s.placing() {
		if track.Video && s.estimating() {
			s.observeGOP(unit)
		}
		return s.send(ctx, unit, out)
	}

	if len(s.held) >= s.options.MaxHeld {
		// The stream never produced an IDR and two agreeing steps, so the grid is
		// unknowable. Dropping the held units would silently package a hole;
		// stopping is the honest answer and the supervisor's to report (ING-12).
		//
		// Said before returning, because the return itself cannot say it: the
		// caller sees a closed channel either way, and which of the two happened
		// is the whole difference between a channel that was stopped and a
		// channel that could not be packaged.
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
		s.fault(fmt.Errorf(
			"timing: held %d units without the stream stating a grid — no GOP-start IDR "+
				"and inter-frame step arrived, so no interval can be anchored (ADR-0002)",
			s.options.MaxHeld))
		return false
	}
	s.held = append(s.held, unit)

	if track.Video {
		if !s.anchored && unit.RandomAccess {
			s.anchorIndex, s.anchored = len(s.held)-1, true
			s.anchorTrack = unit.TrackID
		}
		if s.estimating() {
			s.observeRate(unit)
			s.observeGOP(unit)
		} else if s.anchored {
			s.inherit(unit)
		}
	}

	if !s.placing() {
		return true
	}
	return s.replay(ctx, out)
}

// replay emits the held units once the grid exists.
//
// A video unit ahead of the anchoring IDR is dropped here: a segment can only
// start on an IDR, so a partial leading GOP has no segment it could open. That is
// a rule about *tracks* — audio needs no IDR — and it is the only one this
// function applies.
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

	for i, unit := range held {
		track := s.options.Tracks[unit.TrackID]
		if track.Video && i < s.anchorIndex {
			// A channel starting: counted on StageEdge (#658).
			s.discardOn(StageEdge, unit)
			continue
		}
		if !s.send(ctx, unit, out) {
			s.unsent = append(s.unsent, held[i+1:]...)
			return false
		}
	}
	return true
}

// maxRateSteps bounds how long the stage waits for a rate it can name before it
// takes the last step it saw. It is both the point at which the quantised fit is
// attempted and the point at which the fallback fires.
//
// Sixty, and the number is derived rather than chosen. The fit has to separate
// 30 fps from 30000/1001, whose steps differ by one part in a thousand — 33.333
// against 33.367 ms — and the mean of n millisecond-quantised steps is within
// 1/n of a millisecond of the true one, because the span it is taken over is a
// difference of two rounded values. So the two are distinguishable exactly once
// 1/n < 0.033, which is n > 30; sixty doubles that, and it is also where a
// ×1001 feed's own arithmetic returns to a whole millisecond (60·1001/30 = 2002
// exactly), so a 60-step window over such a feed has no quantisation error at
// all.
//
// It was eight, which was the patience bound for two *agreeing* steps and
// nothing else. Sixty is the cost of admitting a feed whose timestamps cannot
// state its rate exactly: eight quantised steps name no rate, and the epic's
// survey found what taking one anyway does — see observeRate.
//
// The fallback still takes a step rather than refusing the channel (ADR-0012's
// blast radius: with the measurement scoped to one track's decode timestamps,
// the only ways here are genuine VFR and repeated frame loss in the anchoring
// leg's first sixty frames — one input degrading, which a served-nothing channel
// answers worse than an approximate grid), and MaxHeld still bounds the wait.
// History: ae361c9 and the ladder-scope defect on observeRate.
const maxRateSteps = 60

// framerate is one video track's frame-rate detection. The rate is the exact
// reduced ratio of the source timescale to the step between two consecutive frames
// — but it is locked only when two consecutive steps agree, because the first step
// off a mid-GOP join or a container boundary is routinely not a frame duration at
// all, and a rate read off that one step yields a frame duration the grid cannot
// express.
//
// Decode timestamps, for the reason observeRate states. Nothing outside observeRate
// may write these: one of the two defects it closes was this state read on the
// wrong clock in one place, and the other was it being shared by four tracks.
type framerate struct {
	lastDTS int64
	haveDTS bool
	step    int64
	steps   int

	// fitFrom is the decode timestamp the run's first step started from, and
	// minStep/maxStep are the narrowest and widest step it has taken. Together
	// with steps they are everything fitBroadcastRate needs: the span, the
	// count, and the spread that tells a quantised constant rate apart from
	// genuine variable frame rate. Three scalars rather than the steps
	// themselves, so this stays one allocation per track (ING-12).
	fitFrom int64
	minStep int64
	maxStep int64
}

// observeRate turns the anchoring track's inter-frame steps into the
// Configuration's grid. It runs once: the rate is locked with the grid, and a
// settled change to it is a new Configuration rather than an adjustment
// (ADR-0008, and see classify's re-rate verdict).
//
// Two agreeing steps still lock the rate — but only when the ratio they name is
// a rate a broadcast feed carries, and that qualifier is the whole of this
// function's change. A feed whose timestamps are counted in milliseconds steps
// 33, 33, 34 at any ×1001 rate, so two consecutive steps *do* agree, on 33 —
// and the exact reduced ratio of that is 1000/33, 30.303 fps, which no encoder
// has ever produced. Locked, it puts the channel on air one frame duration off
// with nothing saying so (measured on this tree at 1a6c8b8, and worse than the
// PRD's claim that such a feed cannot lock at all). An agreement on a quantised
// clock is the quantiser's, and a rate outside the broadcast set is how that is
// recognised without knowing what the source timescale means.
//
// Anything the exact path will not take waits for maxRateSteps steps and is
// then fitted to the nearest broadcast rate (fitBroadcastRate), falling back to
// the last step only when the run fits nothing — a genuinely variable feed,
// which gets an approximate grid rather than no channel.
//
// Invariants, each once the site of a live defect (history: 45a6efd, 84c04b0):
//   - The rate is the *anchoring* track's — the stream ADR-0002 snapped the
//     grid's origin from — so the Configuration's two timing facts describe one
//     named stream. Per-stage state measured the ladder's interleaving instead;
//     the per-track scope rule on stage's fields exists because of it.
//   - Audio never reaches here (forward gates on Track.Video, and one video
//     track is read by name); TestAudioNeverFeedsTheVideoFrameRate pins it.
//   - The step is measured on *decode* timestamps: DTS advances by exactly one
//     frame duration whatever picture reordering does, while B-frames make PTS
//     steps multiples and negatives of it —
//     TestPictureReorderingDoesNotChangeTheLockedFrameRate pins it. DTS is
//     always populated (pes sets it to PTS when absent), and there is
//     deliberately no PTS fallback on zero: zero is a legitimate first DTS.
//   - Every video track's timestamp is recorded (one writer per field; the
//     anchoring track is unknown until its IDR), but no step is measured before
//     the anchor exists — a mid-GOP join's first step is routinely not a frame
//     duration, and two steps must still agree.
func (s *stage) observeRate(unit api.MediaUnit) {
	if s.anchored && unit.TrackID != s.anchorTrack {
		return
	}
	if s.rates == nil {
		s.rates = map[api.TrackID]*framerate{}
	}
	r, tracked := s.rates[unit.TrackID]
	if !tracked {
		r = &framerate{}
		s.rates[unit.TrackID] = r
	}

	previous, comparable := r.lastDTS, r.haveDTS
	r.lastDTS, r.haveDTS = unit.DTS, true

	if !s.anchored || !comparable {
		return
	}
	step := unit.DTS - previous
	if step <= 0 {
		// A repeated or non-advancing decode timestamp says nothing about the rate.
		return
	}

	if r.steps == 0 {
		r.fitFrom, r.minStep, r.maxStep = previous, step, step
	} else {
		r.minStep, r.maxStep = min(r.minStep, step), max(r.maxStep, step)
	}
	r.steps++
	agreed := step == r.step
	r.step = step

	exact, err := RateFromStep(s.options.SourceTimescale, step)
	if err != nil {
		return
	}

	rate := exact
	switch declared := s.options.FrameRate; {
	case declared.Num > 0 && declared.Den > 0:
		// TIME-3: the operator's declaration is the rate, and the stream is
		// checked against it rather than preferred over it. Once, because
		// observeRate itself runs once.
		if !stepFits(s.options.SourceTimescale, step, declared) {
			s.log("timing: the stream's inter-frame step contradicts the declared frame rate; "+
				"the declaration is kept",
				"track", unit.TrackID,
				"declared", fmt.Sprintf("%d/%d", declared.Num, declared.Den),
				"observed", fmt.Sprintf("%d/%d", exact.Num, exact.Den),
				"step", step,
				"sourceTimescale", s.options.SourceTimescale)
		}
		rate = declared
	case agreed && isBroadcastRate(exact):
		// The exact-step path, unchanged for every feed that can state its own
		// rate: two agreeing steps naming a rate a broadcast feed carries.
	case r.steps < maxRateSteps:
		return
	default:
		if fitted, fits := fitBroadcastRate(
			s.options.SourceTimescale, unit.DTS-r.fitFrom, r.steps, r.minStep, r.maxStep,
		); fits {
			rate = fitted
		}
		// And otherwise `exact` stands: the last step, which is the fallback
		// this bound has always ended in.
	}

	grid, tracks, err := s.regrid(rate)
	if err != nil {
		s.refuseGrid(rate, err)
		return
	}

	anchor, err := SnapToGrid(grid, s.held[s.anchorIndex], s.options.SourceTimescale)
	if err != nil {
		return
	}

	s.tracks, s.grid, s.anchor, s.built = tracks, grid, anchor, true
}

// regrid builds the grid a frame rate defines, and the per-track restatement of
// it every placed unit is measured against.
//
// It is one builder and not two on purpose. A settled rate change has to
// produce a grid the same way the first lock does — the same api.GridConfig
// fields, the same refusal for a rate the timescale cannot express, the same
// per-track derivation — and the only difference between the two callers is
// which rate they hand it. A second builder is a second place for a
// Configuration's grid to be computed slightly differently, which is what
// TIME-1's "the grid is immutable arithmetic" cannot survive.
func (s *stage) regrid(rate api.Rational) (Grid, map[api.TrackID]TrackGrid, error) {
	grid, err := NewGrid(api.GridConfig{
		SegmentDuration:   s.options.SegmentDuration,
		Timescale:         s.options.Timescale,
		FrameRate:         rate,
		AvailabilityStart: s.options.AvailabilityStart,
	}, s.options.ChunkDuration)
	if err != nil {
		return Grid{}, nil, err
	}

	tracks := make(map[api.TrackID]TrackGrid, len(s.options.Tracks))
	for id, track := range s.options.Tracks {
		trackGrid, trackErr := grid.Track(s.trackTimescale(track))
		if trackErr != nil {
			return Grid{}, nil, trackErr
		}
		tracks[id] = trackGrid
	}
	return grid, tracks, nil
}

// refuseGrid reports a grid the stream asked for and NewGrid would not build.
//
// It exists because both regrid callers used to drop that error, and dropping it
// tells the operator something true about a state the node is not in. On the
// discovered-rate path the channel then stopped saying it "held N units without
// the stream stating a grid" — but the stream had stated one, precisely, and it
// was refused; on the settled-rate path the Configuration change simply did not
// happen, with no error, no log and no counter. NewGrid's refusal is the only
// sentence that names the duration to type back in (#189), so it is what goes
// out, verbatim.
//
// Said once. Both callers run per unit while the stage is still holding — bounded
// by MaxHeld and by maxSuspect respectively — and the refusal does not change
// between two units of the same rate, so repeating it would bury it under its own
// copies. A *different* refusal is a different fact and is said again.
func (s *stage) refuseGrid(rate api.Rational, err error) {
	if s.gridRefusal != nil && s.gridRefusal.Error() == err.Error() {
		return
	}
	s.gridRefusal = err
	s.log("timing: the frame rate the stream states needs a segment duration this channel "+
		"does not have, so no grid is built and the rate is not adopted",
		"rate", fmt.Sprintf("%d/%d", rate.Num, rate.Den),
		"refused", err.Error())
}

// inherit establishes the anchor from the encoder's own timeline, on the unit
// the latch just picked (InheritTimeline).
//
// It is observeRate's last three lines and nothing else: the grid and the
// per-track restatement of it already exist, so the only thing missing is the
// map from the encoder's timestamps onto them. A unit the constructor refuses
// un-latches rather than failing the channel — a fragment boundary off the grid
// is refused at the door (ingest.RefusedOffGrid), so what reaches here is a
// producer that never went through one, and the honest answer is to keep holding
// until a unit that *can* anchor arrives. MaxHeld bounds that wait exactly as it
// bounds the wait for a rate.
func (s *stage) inherit(unit api.MediaUnit) {
	anchor, err := InheritTimeline(s.grid, unit, s.options.SourceTimescale)
	if err != nil {
		s.anchorIndex, s.anchored = -1, false
		return
	}
	s.anchor = anchor
}

// maxArrivalGap is how long a track may deliver nothing before the run across
// that silence stops being evidence about its encoder's cadence.
//
// One segment, and it is the grid's own d rather than a constant because what
// it has to separate is "this track is delivering" from "this track is not". A
// video track on air delivers at the frame rate — 40 ms apart at 25 fps — and
// an audio track more often still, so a whole segment of silence is one to two
// orders of magnitude past anything a healthy feed does, while every outage
// worth calling one passes it inside one position. A capture replayed at socket
// speed arrives *faster* than real time, so the bound is slack there rather than
// tight (TestABurstDeliveredFeedIsNotADiscontinuity).
//
// It is read off the *declaration* and not off the built grid, so it applies
// from the first unit. observeGOP runs during the held phase too — a stage
// estimating its rate is still measuring a cadence, and an outage that lands
// before the first grid is built would otherwise lock its own period with
// nothing to stop it. newStage refuses a non-positive SegmentDuration, so this
// is always a real bound.
func (s *stage) maxArrivalGap() time.Duration {
	return ticksDuration(s.options.SegmentDuration, s.options.Timescale)
}

// maxGOPSteps bounds how long the stage keeps looking for two agreeing IDR
// cadences. Past this many random-access points a feed whose cadence never repeats
// has no cadence to divide d by, and the check that would have used it stays quiet
// rather than failing a channel on a number nobody established.
const maxGOPSteps = 8

// cadence is one track's IDR-cadence detection. It is the same shape as the frame
// rate's, for the same reason: one observation is not a cadence. A stray
// random-access point produces a short step followed by the remainder, and the two
// disagree, so nothing is locked — which is the safe direction, because a channel
// must never be failed on a cadence that was never established. A *regular*
// mid-GOP IDR is a different matter: its steps do agree, and the cadence they
// agree on is the real one, since a segment boundary may land on any genuine
// random-access point.
type cadence struct {
	lastIDRPTS int64
	haveIDR    bool
	step       int64
	steps      int

	// torn is set when the step to the next random-access point spans frames
	// that never arrived, so it measures the outage rather than the encoder
	// (#73). Two things set it: the demux reporting a transport break, and a
	// gap in this track's own arrivals — see lastArrival.
	torn bool

	// lastArrival is when this track last delivered anything, and it is the
	// second half of #73's defence.
	//
	// **Why the demux's flag is not enough.** Over MPEG-2 transport stream that
	// flag comes from the continuity counter, which is four bits: a cut that
	// loses a multiple of sixteen payload packets on a PID advances the counter
	// exactly as an unbroken stream would, and the break is invisible. It is not
	// a rare corner either — measured on the hysteresis lane's own 6 s cuts, the
	// break was seen on three of three cuts for every PSI and audio PID and on
	// **one of three** for the video PID that decides this check, twice in one
	// run. Two consecutive misses lock the outage's period as the cadence, and
	// since the lane's period is 8 s against a 2 s grid, GOPDividesSegment then
	// fails the channel permanently. That is #73 reaching the same end by a
	// route its own fix does not cover.
	//
	// **Why an arrival gap is the right second signal, when PTS alone is not.**
	// A free-running encoder that the node stopped hearing for six seconds hands
	// back an 8 s PTS step, and an encoder that genuinely emits an IDR every
	// eight seconds hands back the same 8 s step: the two are indistinguishable
	// from timestamps. They are not indistinguishable from *arrivals*. In the
	// second case units keep arriving throughout at the frame rate; in the first
	// nothing arrives at all for six seconds, because the media that would have
	// arrived is the media that was lost. So a gap in a track's own arrivals is
	// exactly the evidence the timestamps cannot carry, and it is available on
	// every transport rather than only on the ones with a continuity counter.
	lastArrival time.Time

	// gop is the locked cadence in the grid's timescale, or 0.
	gop int64
}

// observeGOP measures one track's IDR cadence, once.
//
// It runs on every video unit, before and after the grid exists, because the two
// random-access points it needs may straddle the moment the grid was built — the
// grid needs one IDR and two agreeing frame steps, which is typically a few frames
// in, and the second IDR is a whole GOP later.
//
// The cadence is measured on presentation timestamps rather than on arrival
// instants: a GOP is a property of the bitstream, and network jitter would make an
// arrival-measured cadence disagree with itself on every step.
//
// Presentation rather than *decode* timestamps is the other half of that choice,
// and it is stated because the measurements around it were wrong for a reason that
// does not reach this one. A reordering encoder holds the presentation clock a
// fixed number of frames ahead of the decode clock, and this step is a difference
// between two frames of the same kind, so that offset cancels: an IDR-to-IDR PTS
// step is the GOP duration exactly, as an IDR-to-IDR DTS step is. Which of two
// equal numbers to take is settled by what it is compared against —
// GOPDividesSegment weighs this against d, and d measures presentation time.
//
// The assumption is a *constant* reorder delay, which is what an encoder holding
// one B-frame structure gives. A stream that changed structure mid-run would make
// one step disagree, which locks nothing, which is this detector's safe direction.
func (s *stage) observeGOP(unit api.MediaUnit) {
	if s.cadences == nil {
		s.cadences = map[api.TrackID]*cadence{}
	}
	c, tracked := s.cadences[unit.TrackID]
	if !tracked {
		c = &cadence{}
		s.cadences[unit.TrackID] = c
	}
	if unit.Discontinuity {
		c.torn = true
	}
	// A gap in this track's own arrivals is media that never came, whatever the
	// transport said about it — see cadence.lastArrival.
	if !unit.ArrivalTS.IsZero() {
		if !c.lastArrival.IsZero() && unit.ArrivalTS.Sub(c.lastArrival) > s.maxArrivalGap() {
			c.torn = true
		}
		c.lastArrival = unit.ArrivalTS
	}
	if !unit.RandomAccess {
		return
	}

	if c.gop == 0 && c.steps >= maxGOPSteps {
		// Nothing was ever established and the search is over: the check that
		// would have used a cadence stays quiet rather than failing a channel on
		// a number nobody established.
		return
	}
	if !c.haveIDR || c.torn {
		// The first IDR seen, or the first after a transport break: either
		// way the interval that ends here is not the encoder's, so the
		// measurement starts over from this point. A periodic outage would
		// otherwise put the surviving IDRs its own period apart, twice, and
		// lock that as the cadence — which is how a 6 s off / 2 s on relay
		// failed a channel for an 8 s GOP (#73).
		c.lastIDRPTS, c.haveIDR, c.torn, c.step = unit.PTS, true, false, 0
		return
	}

	step := unit.PTS - c.lastIDRPTS
	c.lastIDRPTS = unit.PTS
	if step <= 0 {
		// A repeated or reordered random-access timestamp says nothing about the
		// cadence.
		return
	}

	c.steps++
	agreed := step == c.step
	c.step = step
	if !agreed {
		return
	}

	gop := Rescale(step, s.options.SourceTimescale, s.options.Timescale)
	switch {
	case c.gop == 0:
		c.gop = gop
	case gop != c.gop:
		// Once per change, with both cadences and as durations rather than as
		// tick counts, which is how align.go renders one to an operator. It is a
		// warning and not a fault: PKG-6's check is whether d is a multiple of
		// the cadence, and that is GOPDividesSegment's to fail on — what this
		// says is that the number that check reads has moved, which nothing
		// otherwise reports.
		//
		// After the torn gate above and not before it, which is the whole of
		// #73 staying closed: a cadence measured across a transport break is
		// the outage's period and not the encoder's. A 6 s off / 2 s on relay
		// put the surviving IDRs 8 s apart, twice, and locked that as an 8 s
		// GOP; with this warning added and that gate removed it would report a
		// cadence change on every outage instead.
		s.log("timing: the encoder's IDR cadence changed",
			"track", unit.TrackID,
			"from", renderTicks(c.gop, s.options.Timescale),
			"to", renderTicks(gop, s.options.Timescale))
		c.gop = gop
	}
}

// gopOf is a track's locked cadence, or 0 while it has none.
func (s *stage) gopOf(track api.TrackID) int64 {
	if c, tracked := s.cadences[track]; tracked {
		return c.gop
	}
	return 0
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

	if s.anomalous(unit, trackGrid) {
		return s.hold(ctx, unit, out)
	}

	// A unit that continues its track's own timeline is the evidence that
	// whatever that track was holding never became a shift: ADR-0008 conceals a
	// lone anomaly rather than opening a boundary for it.
	if run := s.take(unit.TrackID); len(run) > 0 && !s.release(ctx, run, noBoundary, out) {
		return false
	}
	s.followClock(unit)
	if offset, past := s.offsetPastBound(unit); past {
		return s.rebound(ctx, unit, offset, out)
	}
	_, alive := s.place(ctx, unit, noBoundary, out)
	return alive
}

// offsetPastBound reports whether this unit is a GOP-start IDR on the anchoring
// track of a channel whose source clock has accumulated more than one segment
// duration of offset, either way, since its anchor was established (#609), and
// that offset in source ticks.
//
// Nothing else bounds it. A clock inside ±1000 ppm is let lead or lag (TIME-5,
// #560) and an untorn one-frame step is not anomalous at any drift, so a slow
// clock's units sit further behind their arrival every hour until the snap
// residual plus the lag passes the packager's 2·d deadline grace and positions
// are missed, and a fast clock's lead walks to MaxLead, where every unit is
// refused. One d is half that grace: the snap ADR-0002 hands an anchor is
// under one d, and it has the other half. A fast clock's lead is then under
// one d, a fifteenth of MaxLead's default at d = 2 s.
//
// The offset is the smoothed drift observeSkew keeps, with the filter's lag
// added back (skew.estimate), so it is the offset actually accumulated since
// the anchor. Behind is measured from the anchoring IDR's own reading
// (skew.seed) and ahead from the filter's level at the anchor (skew.level),
// and the difference is the sawtooth a receiver that stamps whole fragments
// imposes (#700). The IDR is a fragment's first unit, the bottom of that
// sawtooth, so the estimate, a mean of it, sat up to half a fragment ahead of
// the seed on a clock that never moved: with fragments a whole segment long,
// past the bound at 0 ppm, about 24 re-anchors an hour. Behind keeps the seed
// because the snap was taken from that same reading, so a unit's lateness is
// measured against it, and on a feed stamped per unit the two readings are the
// same rule; ahead is the pacer's lead, which no single reading decides.
// Smoothed, so that one late unit is not a clock; and a stall with the burst
// that catches it up feeds the filter nothing at all (observeSkew's
// rejection), so it does not read as one either.
//
// The bound is one segment less the feed's measured arrival jitter
// (skew.margin): a unit's lateness is the snap residual plus the accumulated
// offset plus its own jitter, so on a feed whose arrivals scatter by J the
// re-anchor comes J early and no unit's jitter carries it past the 2·d grace.
// On a clean feed it is one segment. The margin is what the feed has shown
// and nothing chosen, and it is capped at half the segment: the offset is
// measured from one reading, the seed, whose own jitter can be as large as the
// margin, so a bound below half a segment can be crossed by that error alone,
// and a clock at 0 ppm on a feed scattered by ±0.7·d re-anchored on its jitter
// (#609's final review). Half a segment is where the bound and the seed's error
// meet, which makes it the grid's number and not a chosen one. The IDR stamping the seed carries
// (an IDR's arrival is stamped later than an average frame's, driftSmoothing)
// is part of what it measures.
//
// Paced stages only, for clockPastCorrection's reason: on an unpaced one the
// drift is the delivery's speed. Never on an inherited timeline, where drift
// declines to judge. And only on an IDR, because that is where an anchor can be
// taken (ADR-0002): the bound fires on the anchoring track's first GOP start
// past it, units before that are placed on the anchor in force as usual, and a
// feed with no GOP-start IDR is never re-anchored by this bound.
func (s *stage) offsetPastBound(unit api.MediaUnit) (int64, bool) {
	if !s.options.PaceToArrival || s.options.InheritedTimeline || !unit.RandomAccess ||
		unit.TrackID != s.anchorTrack || unit.ArrivalTS.IsZero() {
		return 0, false
	}
	sk, measured := s.skews[unit.TrackID]
	if !measured || !sk.seeded || !sk.rated {
		return 0, false
	}
	bound, err := TrackSegmentDuration(s.grid.Config(), s.options.SourceTimescale)
	if err != nil {
		return 0, false
	}
	limit := bound - min(bound/2, int64(sk.margin()))
	if behind := int64(sk.estimate()) - sk.seed; behind < -limit {
		return behind, true
	}
	if ahead := int64(sk.estimate()) - sk.level; ahead > limit {
		return ahead, true
	}
	return 0, false
}

// clockRate is how fast the channel's source clock runs against arrival: the
// anchoring track's drift per source tick, as the offset bound's lag reads it
// (skew.rate). Zero where that is not a clock's reading — on an unpaced stage,
// where drift is the delivery's speed (clockPastCorrection), and until the
// slope is first read.
func (s *stage) clockRate() float64 {
	if !s.options.PaceToArrival {
		return 0
	}
	if sk, measured := s.skews[s.anchorTrack]; measured && sk.rated {
		return sk.rate
	}
	return 0
}

// followClock hands the channel's clock (anchorTrack) to this unit's track
// when the track it is read off has placed nothing for the deadline grace
// (#655).
//
// The offset bound fires only on anchorTrack's IDRs and #169's escalation
// reads only its slope, so a ladder whose anchoring input was lost had both
// off for the remaining legs until the channel restarted. Measured, two legs
// on one −900 ppm clock with the anchoring leg stopped at 200 s: no
// re-anchor in 93 minutes, and the other leg 5.65 s behind its arrival, past
// the 2·d deadline grace.
//
// The track it goes to is the first video track in name order whose slope
// has been read (skew.rated) and that is placing itself, so the bound is
// never handed a reading it cannot use, and which of two legs takes it is not
// a coin flip.
//
// Lost means silent for the deadline grace, DeadlineGraceSegments segments:
// the horizon at which the packager stops waiting for a position, so a leg
// silent that long is one whose positions are already being given up on. Not
// one segment (maxArrivalGap): a receiver that stamps whole fragments leaves
// a delivering leg silent for up to a fragment between them, a fragment can
// be as long as a segment, and with a little jitter on top two co-clocked
// legs, both delivering, traded the clock 145 times an hour.
func (s *stage) followClock(unit api.MediaUnit) {
	if unit.TrackID == s.anchorTrack || !s.options.Tracks[unit.TrackID].Video || unit.ArrivalTS.IsZero() {
		return
	}
	placing := func(track api.TrackID) bool {
		last, agreed := s.lastAgreed[track]
		return agreed && unit.ArrivalTS.Sub(last) <= time.Duration(DeadlineGraceSegments)*s.maxArrivalGap()
	}
	if placing(s.anchorTrack) {
		return
	}
	legs := make([]api.TrackID, 0, len(s.options.Tracks))
	for id, declared := range s.options.Tracks {
		if declared.Video && id != s.anchorTrack {
			legs = append(legs, id)
		}
	}
	slices.Sort(legs)
	for _, id := range legs {
		if sk, measured := s.skews[id]; measured && sk.rated && placing(id) {
			s.handClock(s.anchorTrack, id)
			return
		}
	}
}

// handClock moves the channel's clock from one leg to another, carrying the
// offset the lost leg had accumulated since the anchor rather than the new
// leg's own seed (#706).
//
// The new leg's seed is its first reading under the anchor, on its own phase
// of whatever pattern its receiver stamps arrivals in, while the anchor was
// snapped from the lost leg's IDR. Where the two phases differ — the lost
// leg's IDR in the middle of its delivery, the new leg's at the bottom of its
// own — the new leg's seed sat up to a fragment below the snap the deadline
// grace is measured from, and the bound let its units fall that much further
// behind: 322 deadlines missed in an hour at 50 ms jitter, 571 at 900 ms. So
// the new leg is re-seeded where its reading now is, less the offset the lost
// leg was reading, each side from its own reference: the behind side from the
// seed, the ahead side from the level. Its own readings are then differenced
// on its own phase from here on, and the offset since the anchor carries
// across the hand-off.
func (s *stage) handClock(from, to api.TrackID) {
	s.anchorTrack = to
	lost, measured := s.skews[from]
	if !measured || !lost.seeded {
		return
	}
	// Whether or not the lost leg's slope was read yet: a leg lost within a
	// couple of minutes of a re-anchor has a seed and a filter but no rate,
	// and skipping it left the remaining leg's own seed in force, where the
	// misses are (377 to 403 at three IDR phases). Its offset then reads
	// without the lag added back, which on an in-band clock is a lag of
	// milliseconds. Its level exists only once rated; until then the new
	// leg keeps its own, read on its own phase.
	taken := s.skews[to]
	now := int64(taken.estimate())
	taken.seed = now - (int64(lost.estimate()) - lost.seed)
	if lost.rated {
		taken.level = now - (int64(lost.estimate()) - lost.level)
	}
}

// rebound re-anchors the channel on the IDR offsetPastBound found, or places
// it on the anchor in force when the channel anchor is not this track's to move
// (canBreakAnchor), in which case the next GOP start asks again.
//
// It is an ordinary re-anchor in every way that is visible: one Interval, one
// fluxpackr_reanchors_total, and on a fast clock the media the pacer was still
// holding ahead of the clock goes with the old anchor (discardPaced) — up to
// one d of it, the drift the clock ran ahead by. What it does not leave is a
// closed timeline's tail: the IDR continues the timeline in force, so nothing
// after it is stranded (breakAnchor's tail).
func (s *stage) rebound(ctx context.Context, unit api.MediaUnit, offset int64, out chan<- GridUnit) bool {
	if s.suspect == nil {
		s.suspect = map[api.TrackID]*suspicion{}
	}
	s.suspect[unit.TrackID] = &suspicion{held: []api.MediaUnit{unit}}
	if s.canBreakAnchor(unit.TrackID) {
		if s.breakAnchor(ctx, unit.TrackID, s.grid, s.tracks, reanchorBoundary, false, out) {
			s.log("timing: the source clock's accumulated offset passed one segment; the channel re-anchored",
				"track", unit.TrackID,
				"offset", ticksDuration(offset, s.options.SourceTimescale),
				"segment", ticksDuration(s.tracks[unit.TrackID].SegmentDuration, s.tracks[unit.TrackID].Timescale))
			return true
		}
		if ctx.Err() != nil {
			return false
		}
	}
	s.take(unit.TrackID)
	_, alive := s.place(ctx, unit, noBoundary, out)
	return alive
}

// anomalous reports whether a unit is evidence of a break this channel has to do
// something about: the track's own timeline moved (a step from the last unit
// this stage placed, beyond ClassificationPolicy's DriftTolerance) *and* the
// anchor in force can no longer place the unit where its arrival says it
// belongs. One without the other is a false positive each half has already cost
// a live run: drift alone reads a fast-replayed capture as one continuous
// discontinuity, and a step alone strands every non-anchoring track after a
// re-anchor, waiting for a verdict ADR-0002's video-anchoring can never give it.
//
// The demux's flag substitutes for the step and not for the drift. It is a
// transport fact — a signalled PCR discontinuity, a continuity-counter break, or
// a gap in the input's own arrivals (#252) — and ordinary datagram loss raises it
// on a feed whose timestamps never moved, so on its own it must not hold a unit
// up at all. The third source raises it *more often* than the counter alone did,
// on exactly the losses the counter's four bits could not see, and this arm is
// why that costs nothing here: a torn unit whose timing is intact still agrees
// with the anchor, so it is placed (TestATransportFlagWithIntactTimingIsConcealed).
//
// A measured slope past the correctable band substitutes for the step as well,
// and that is the one case where the drift half stands alone (#169). A steady
// clock skew never moves the step at any magnitude — what is skewed is when the
// datagrams arrive and not what the timestamps say — so past maxCorrectablePPM
// the two halves together can never both fire and the drift merely grows:
// measured on a +1 % lane as 4.76 s of skew in eight minutes with nothing
// re-anchored and nothing refused, on
// its way to place's 60 s plausibility clamp an hour and a half out. What
// substitutes is deliberately the *slope* and not the drift itself, because the
// estimator is the only thing that tells a clock which is measurably broken from
// a capture replayed at socket speed, whose drift grows the same way and means
// nothing at all (clockPastCorrection).
//
// And a track with *nothing placed* has no step to read, which is the third case
// where the anchor half stands alone (#184). The absence of a step is not
// evidence of a small one: such a track is un-anchored, not trivially in
// tolerance. It is the state a re-anchor leaves behind on every track whose held
// run mapped entirely below the new anchor — audio needs no random-access point
// and resumes at once, so the frames between a break and the IDR ADR-0002 pins
// the anchor to are all below it and all dropped (0.26 s to 1.19 s of them,
// measured under #176) — and breakAnchor clears lastPlaced besides. Read as a
// small step, the first unit to arrive on such a track went out unchecked and
// *became the baseline*, so every unit after it had a small step against a
// position nothing had ever judged. Measured on a paced stage with one
// re-anchor and one later audio-only timeline break: 619 audio units placed
// 8.4 s above where their own arrival put them, none of them counted, and —
// because the pacer is one queue for the whole stage — every video track's
// output behind them, permanently 8.39 s late.
func (s *stage) anomalous(unit api.MediaUnit, trackGrid TrackGrid) bool {
	step, comparable := s.sourceStep(unit)
	// A unit decoding before the last one its track placed does not continue
	// that timeline at any size (#269). DTS only moves forward within one run
	// of an encoder, so what steps back is a timeline begun again — an encoder
	// restarted less than the tolerance into its run replays the timestamps it
	// began on, a step no larger than a continuation's — and the anchor in
	// force can only place it behind media already placed, where the packager
	// refuses it for a settled position or the sink drops it behind the fill.
	// The step arm read that as a continuation and placed it, silently. So a
	// backward unit is held on that fact alone, and the run it opens is judged
	// on the anchor, from the offset the Interval started with, once its later
	// units pass the old timeline's last timestamp and step forward again. A
	// lone backward unit — a jitter, a duplicate — is held for one unit and
	// released by the next one that continues the track.
	backward := comparable && step < 0
	replayed := backward || (comparable && s.holdingReplay(unit.TrackID))
	if step < 0 {
		step = -step
	}
	tolerance := s.options.driftTolerance()

	// Did the unit break its track's own timeline? A step below the tolerance is
	// absorbed inside the segment it lands in, which is what conceal means — for
	// a step forward. The step is on DTS, which B-frame reordering does not move
	// backwards, so a backwards step of any size is a replay and skips this arm.
	//
	// A track with nothing placed has no step at all, and the absence of a step is
	// not evidence of a small one (#184). Such a track is un-anchored rather than
	// trivially-in-tolerance, so it skips this arm and is judged on the anchor
	// alone below — which is the only evidence about it that exists.
	//
	// The demux's flag stands in for the step on the unit that carries it. On a
	// run a session's first unit after a lost one opened, it stands in to the
	// run's end (#471): a source that returned late with its timeline intact —
	// its step in tolerance, its arrival seconds behind — would otherwise have
	// its first unit held and the next one, stepping one frame from the last
	// unit placed, read as a continuation that released the run on the anchor
	// it had just failed. Only that flag: a continuity break on a burst-
	// delivered feed or an arrival gap before a receiver's catch-up is judged
	// on its own unit, since the units after it are as early or as late as the
	// delivery and not as the timeline.
	torn := unit.Discontinuity || s.holdingTorn(unit.TrackID)
	if comparable && !torn && !replayed && step <= TicksIn(tolerance, s.options.SourceTimescale) &&
		!s.clockPastCorrection() {
		return false
	}

	// And does the anchor in force still place it where its arrival says it
	// belongs? If it does, the unit is content whatever its timeline did — the
	// anchor is the only thing a grid position comes from, and one that still
	// works needs nothing done about it.
	//
	// The margin is one segment plus DriftTolerance, and the extra segment is not
	// slack: ADR-0002 snaps an anchor *down* to the grid boundary containing the
	// anchoring unit's arrival, so every unit of the Interval inherits up to a
	// whole d of systematic offset, uniformly, by design. A margin of d/2 would
	// therefore read a perfectly healthy Interval as anomalous whenever the snap
	// happened to round down by more than half a segment — which is half the time.
	// The per-track share of that offset also carries whatever arrival latency the
	// mux gives one track over another, which is why this is measured per track
	// rather than once for the channel.
	//
	// What it has to reject is drift on the scale of the elapsed stream, and there
	// is no ambiguity there: a leg whose encoder restarted alone maps onto the
	// anchor in force at *minus the whole run so far*, seconds to hours out, not
	// one segment.
	//
	// The forward half is measured from where this Interval's own units sit and
	// not from zero, which is #233's half of this rule. The snap that makes the
	// argument above also gives every unit of the Interval up to a whole d of
	// negative offset, so a margin read from zero hands a forward step that
	// residue as extra headroom: the same one-segment step destroys a track on
	// a channel whose anchor snapped by 0.6 s and is absorbed on one whose
	// anchor snapped by 1.4 s, which is a coin flip rather than a rule.
	// intervalDrift is that residue, recorded once per track per anchor, so
	// what the tolerance bounds is the step the track *took* rather than the
	// step plus an accident of where the channel started. It cannot reopen
	// #186: that unit was a retired encoder's audio mapped through an anchor it
	// was never numbered on, and measuring its excursion from the live
	// Interval's offset makes it larger, not smaller.
	//
	// That argument is one-sided and so is the margin (#198). The snap rounds an
	// anchor *down*, so the offset it hands the Interval is negative: it explains a
	// unit sitting behind its own arrival and it cannot put one ahead. Nor could
	// anything else the tree can name — a probe over the whole live suite measured
	// maximum positive drift **0** against maximum negative −36.6 s. What the
	// forward half admitted instead was real loss: at a resolution change the
	// retired encode's audio, mapped through an anchor it was never numbered on,
	// landed 2.558 s ahead of its own arrival, inside a 3.000 s symmetric margin, so
	// it was placed and opened a position the wall clock had not reached — and the
	// new encode's own audio, for the position below it, was refused (#186). So
	// ahead of its arrival a unit gets the tolerance and no segment with it.
	//
	// The exception is the one forward excursion this stage *can* name, and it is
	// #169's: a clock measurably past maxCorrectablePPM runs ahead of its arrival
	// by design, since nothing pays that drift back, and this rule's drift half is
	// what eventually re-anchors it. Narrowing the margin under it would not close
	// a hole, it would shorten that cadence — at 1001 ppm from roughly fifty
	// minutes to seventeen, for a feed doing nothing worse than what #169 measured
	// it doing. So where the slope has named the reason the full margin stands, and
	// where nothing has, it does not. Inside the band neither applies: the step
	// arm above returns before the margin is consulted at all, a steady skew's
	// steps being exactly one frame duration, and what holds that drift down is
	// not this function but the offset bound in send (offsetPastBound, #609).
	drift, judgeable := s.drift(unit, trackGrid)
	if !judgeable {
		return false
	}
	if backward {
		return true
	}
	margin := trackGrid.SegmentDuration + TicksIn(tolerance, trackGrid.Timescale)
	if forward := drift - s.intervalDrift[unit.TrackID]; forward > 0 &&
		!s.clockPastCorrection() {
		return forward > TicksIn(tolerance, trackGrid.Timescale)
	}
	// The backward half is measured from the same offset once the track has
	// one and its step moved (#253), for the forward half's reason: the margin
	// read from zero spends a segment on the snap that intervalDrift already
	// accounts for. That segment was room for an encoder restarted two seconds
	// into its run to replay the timestamps it began on — its units landed
	// 2.3 s behind their arrival, inside the 3 s margin, so the replay was
	// placed on the anchor it abandoned and the packager refused it for a
	// position already settled, or appended it into the open one. Only on a
	// step: late arrival alone moves drift and not the step, and the slope
	// case keeps the whole margin, as it does forward.
	stepped := comparable && (step > TicksIn(tolerance, s.options.SourceTimescale) || replayed)
	if settled, known := s.intervalDrift[unit.TrackID]; known && stepped && !s.clockPastCorrection() &&
		settled-drift > TicksIn(tolerance, trackGrid.Timescale) {
		return true
	}
	return magnitude(drift) > margin
}

// holdingReplay reports whether the run a track is holding began behind the
// last unit that track placed — a timeline begun again (#269).
func (s *stage) holdingReplay(track api.TrackID) bool {
	head, holding := s.heldHead(track)
	if !holding {
		return false
	}
	previous, placed := s.lastPlaced[track]
	return placed && head.DTS < previous
}

// resumedUnit is what identifies the unit StageOptions.Resumed named.
type resumedUnit struct {
	dts     int64
	arrival time.Time
}

// holdingTorn reports whether the run a track is holding was opened by the
// first unit of a session that followed a lost one — a unit the anchor in
// force had already failed to place, since a flagged unit that agrees with it
// is placed (#471).
func (s *stage) holdingTorn(track api.TrackID) bool {
	head, holding := s.heldHead(track)
	resumed, known := s.resumed[track]
	return holding && known && head.Discontinuity && head.DTS == resumed.dts &&
		head.ArrivalTS.Equal(resumed.arrival)
}

// heldHead is the first unit of the run a track is holding.
func (s *stage) heldHead(track api.TrackID) (api.MediaUnit, bool) {
	run, holding := s.suspect[track]
	if !holding || len(run.held) == 0 {
		return api.MediaUnit{}, false
	}
	return run.held[0], true
}

// sourceStep is the step from a track's last *placed* unit to this one, on the
// source clock and on *decode* timestamps — a clamp-refused unit was never
// produced and must not become the baseline, and DTS is evenly spaced whatever
// the picture reordering, so the entry trigger and classify's verdict measure
// the same run on the same clock.
//
// A 33-bit rollover is deliberately not unwound here: an Anchor holds its
// anchored PTS as an absolute value, so after a wrap every unit is unplaceable
// and the anchor genuinely has to be re-established. A wrap is therefore
// classified as the break it is — one partial GOP and one Interval boundary
// every 26.5 hours — rather than concealed by wrap-aware anchor arithmetic that
// would break on any Interval longer than half a wrap.
//
// The second result is false while a track has placed nothing.
func (s *stage) sourceStep(unit api.MediaUnit) (int64, bool) {
	previous, placed := s.lastPlaced[unit.TrackID]
	if !placed {
		return 0, false
	}
	return unit.DTS - previous, true
}

// drift is how far a unit's PTS-implied grid position sits from where its own
// wall-clock arrival says it belongs, in that track's timescale, **signed**:
// positive is a unit whose timestamps put it *ahead* of its own arrival — a
// position the wall clock has not reached — and negative is one that puts it
// behind. The sign is not decoration. The two directions have different causes
// and only one of them has an innocent one (see anomalous's margin, #198), so a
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
//     never moved, which is what m3-contribution AD-6 promises and what makes
//     the gap a SegmentsMissing span rather than a boundary.
//   - place's 60 s plausibility clamp is therefore off on this path. It exists
//     for a corrupt 33-bit PTS, and on this path a corrupt tfdt lands off the
//     grid and is refused at the door instead (ingest.RefusedOffGrid) — so what
//     is lost is the clamp's cover for a corruption that stayed *on* the grid,
//     which is a whole multiple of d and therefore an encoder that jumped a
//     round number of segments rather than a bit flip.
func (s *stage) drift(unit api.MediaUnit, trackGrid TrackGrid) (int64, bool) {
	if unit.ArrivalTS.IsZero() || s.options.InheritedTimeline {
		return 0, false
	}

	gridTime := s.anchorFor(unit.TrackID).GridTime(s.grid, unit.PTS, trackGrid.Timescale)
	return gridTime - s.grid.TicksSince(unit.ArrivalTS, trackGrid.Timescale), true
}

// maxSkewSteps bounds the window one track's clock-skew slope is measured over:
// how many inter-frame steps a reading spans before the window restarts from
// the unit that closed it.
//
// A fixed count rather than a duration — the shape maxRateSteps and maxGOPSteps
// already use, for defaultMaxSuspect's reason: a window cannot hold itself to a
// duration without a clock it does not have. The state is two scalars whatever
// the count, so what the number buys is precision and what it costs is how late
// a clock that *changed* is reported.
//
// 16384 is measured, and it is the second number this estimator has had. A
// slope is a difference of two drift readings over the media time between them,
// so the readings' own noise divided by the span is the noise floor. The
// readings are smoothed (driftSmoothing), which puts them at ±2 ms — and the
// first version of this constant, 1024 steps, spans 41 s at 25 fps, so its
// floor was ±70 ppm at best. It was far worse than that in fact, because that
// version differenced *raw* arrival stamps rather than smoothed drift: the
// one-hour lane at +50 ppm measured this gauge reading **−2612 ppm**, fifty
// times the signal and the wrong sign, which made the band gate admit nothing
// consistently and the sign gate admit both directions at random. 16384 steps
// is 655 s at 25 fps and 273 s at 60, which puts the floor at ±4 ppm — an order
// of magnitude inside the tens of ppm A16 exists to see.
//
// A reading is published only when a window *closes*, and there is no
// provisional one, which is the third thing the lanes taught. A partial window
// is the same arithmetic over a shorter span, so its floor is the full window's
// scaled up by however much of the span is missing — and two lanes measured
// exactly that: over 139 s of a 655 s window one feed read −488 ppm against a
// realised −503, and another read +217 against a realised +511. Publishing
// that would put a number an operator cannot act on into the series A16 reads,
// and would hand clockPastCorrection a magnitude it cannot trust. So the series
// is absent until the first window closes — 11 minutes at 25 fps — and then
// refreshes once per window, which is the cadence a reading whose subject
// "drifts steadily" deserves.
const maxSkewSteps = 16384

// driftSmoothing is the time constant, in units, of the low-pass filter the
// slope reads its drift through (see maxSkewSteps). It is the number measured on
// the first one-hour lane, for the drop/pad correction that read the same filter
// until #560 removed it, and the lane is why it exists at all.
//
// A unit's ArrivalTS is the instant internal/ingest read the *last datagram* of
// that access unit off the socket, and an access unit is not a fixed number of
// datagrams: on the lane's 1.2 Mbit/s feed an inter picture is five datagrams
// and an IDR is fifteen, which at the mux's own pacing is a ~70 ms difference
// in when the frame's arrival is stamped. Against a quantum of one frame —
// 40 ms at 25 fps — that is nearly two frames of structured, per-GOP noise on a
// signal whose whole magnitude at 50 ppm is 4.5 frames per *hour*. Measured: a
// per-unit residual took one drop and one pad within the same minute on a feed
// whose clock was uniformly fast, because the noise crossed the quantum in both
// directions while the drift had barely crossed it once.
//
// 1024 units is ~41 s at 25 fps and reduces that by the square root of the
// count — ±70 ms becomes ±2 ms, comfortably inside a twentieth of a frame —
// while the lag it costs is one time constant of drift, 2 ms at 50 ppm. A
// filter rather than a longer window because the residual has to accumulate
// *since the anchor* to be a drift at all: what is being smoothed is the noise
// on each reading, not the interval the readings span.
const driftSmoothing = 1024

// skew is one track's clock-skew estimate: the slope of its source clock against
// this node's, over a bounded window of inter-frame steps.
//
// It is scalars and nothing that grows (ING-12). A slope needs the window's two
// endpoints and the count between them, not the steps themselves, so the whole
// estimator allocates once per track — the first time that track places a unit —
// and never again.
//
// Per track for the reason rates and cadences are: a step between two
// renditions' frames is not a frame duration, and a slope fitted to a ladder's
// interleaving is a plausible wrong answer rather than no answer.
//
// Decode timestamps, for observeRate's reason: DTS advances by exactly one frame
// duration whatever the picture reordering does, while a PTS window on a
// B-frame feed would fit a clock that steps in multiples and negatives of one.
type skew struct {
	// fromDTS and fromSmoothed are the window's first unit: its source timestamp
	// and the smoothed drift as it stood there. A slope is their difference
	// against the current pair, which is why the window's endpoints are drift
	// readings and not arrival stamps — see maxSkewSteps for what differencing
	// raw arrival stamps measured instead.
	fromDTS      int64
	fromSmoothed int64

	// windowed says a window is open. It is false before the track has placed
	// anything and after anything broke its timeline, both of which start the
	// next window here rather than continuing one across the break.
	windowed bool

	// steps is how many inter-frame steps the open window has taken.
	steps int

	// ppm is the last slope this window published, which is what tells a
	// drifting clock apart from a feed that is merely ahead. See
	// maxCorrectablePPM.
	ppm     float64
	havePPM bool

	// smoothed is the drift, in source ticks, low-pass filtered over
	// driftSmoothing units, and filtered counts how many readings it holds.
	// It is what the slope is differenced from; the unfiltered per-unit reading
	// is noise of nearly two frames on a variable-size-frame feed, which is a
	// measured fact and not an estimate — see driftSmoothing.
	smoothed  float64
	smoothing bool
	filtered  int

	// seed is the first drift reading under the anchor in force, in source
	// ticks: the anchoring IDR's own, which is where the offset bound measures
	// a clock's accumulated offset from (offsetPastBound, #609). A restarted
	// filter keeps it, since the anchor has not moved; a re-anchor drops it
	// with the rest of the estimator.
	seed   int64
	seeded bool

	// level is the same starting point read off the filter rather than off
	// one reading: once the slope is first read (rated), the estimate less the
	// drift the measured slope accounts for over the since units placed after
	// the seed. It is a mean of whatever pattern the receiver's arrival stamping
	// imposes, as the estimate is, so the estimate less the level is the
	// clock's alone; the seed is one sample of that pattern. The offset bound
	// reads a clock running ahead from it (offsetPastBound, #700).
	level int64
	since int

	// perUnit is how far the smoothed drift moves per unit, measured across
	// at least driftSmoothing steps of an open window, and rated says it has
	// been. The filter trails a drifting clock by driftSmoothing of these, and
	// the offset bound adds that lag back.
	perUnit float64
	rated   bool

	// rate is perUnit over the step it was read at: the drift per source
	// tick, which is the clock's rate against arrival (clockRate).
	rate float64

	// envelope is the widest distance between a reading and the estimate
	// (estimate) that an accepted reading has shown in the open window, and
	// lastEnvelope the closed window's: the feed's measured arrival jitter,
	// which the offset bound keeps as its margin (margin). It includes how much
	// later an IDR's arrival is stamped than an average frame's
	// (driftSmoothing), which the anchoring IDR's seed carries.
	envelope, lastEnvelope float64

	// stalled says the last reading was rejected as no reading of a clock, and
	// rejected counts how many in a row (see observeSkew).
	stalled  bool
	rejected int
}

// estimate is the drift the filter says the clock is at now: the smoothed
// reading with the filter's lag on a drifting clock added back.
func (sk *skew) estimate() float64 {
	if !sk.rated {
		return sk.smoothed
	}
	return sk.smoothed + driftSmoothing*sk.perUnit
}

// margin is the arrival jitter this feed has shown under the anchor in force,
// over the open and the last closed window, so one outlier stays in it for one
// to two windows (about 11 to 22 minutes at 25 fps) and then ages out.
//
// It reads 0 from the filter's acquisition until the slope is first read
// (rated), so a reading rejected in that span (observeSkew) keeps every reading
// after it rejected until it is back exactly on the estimate, which in practice
// is until the run of rejections reaches driftSmoothing and the filter starts
// again at the new level: a stall in that first minute after an anchor costs
// the filter one restart, and nothing else.
func (sk *skew) margin() float64 {
	return math.Max(sk.envelope, sk.lastEnvelope)
}

// observeSkew updates one track's drift estimate and publishes its slope.
//
// It is fed from place, off the track's last *placed* unit and on decode
// timestamps — the same step sourceStep returns to anomalous — so the estimator
// and classify measure one run on one clock. A unit the plausibility clamp
// refused was never produced and must never become a window endpoint.
//
// Three readings come out of it, and each is the one before it processed:
//
//   - the raw drift, which is how far this unit's decode-derived grid position
//     sits from where its own arrival says it belongs;
//   - the smoothed drift, which is that low-pass filtered over driftSmoothing
//     units, because the raw reading's noise is nearly two frames on a feed
//     whose access units vary in size (see driftSmoothing);
//   - and the slope, which is the change in the *smoothed* drift across the
//     open window divided by the media time that window spans.
//
// The slope is published when a window *closes* and never partway through: a
// partial window is the same arithmetic over a shorter span, and two lanes
// measured what that reads (see maxSkewSteps). What is bounded is the span,
// which is what makes this a rate and not a lifetime average; between closes
// the gauge holds the last window's reading, which is the honest answer to how
// fast this clock is — as last measured.
func (s *stage) observeSkew(unit api.MediaUnit, trackGrid TrackGrid) {
	if unit.ArrivalTS.IsZero() {
		// A unit carrying no arrival stamp holds no evidence about the clock,
		// which is the fact drift already declines to decide without.
		return
	}
	if s.skews == nil {
		s.skews = map[api.TrackID]*skew{}
	}
	sk, tracked := s.skews[unit.TrackID]
	if !tracked {
		sk = &skew{}
		s.skews[unit.TrackID] = sk
	}

	// On *decode* timestamps, and this is the invariant, not a detail. The drift
	// a slope is differenced from has to be evenly spaced, and presentation
	// time is not: on any stream with B-frames the presentation clock runs ahead
	// of the decode clock by a varying number of frames, so a PTS-derived drift
	// swings by the reorder depth — four frame durations at libx264's defaults —
	// frame after frame, and a window's two endpoints land wherever in that
	// swing they happen to. The anchor maps presentation time, so applying it to
	// DTS gives a reading offset by the reorder delay; the offset is constant and
	// cancels against every difference taken from it. It is the same invariant
	// observeRate's list names three closed defects for.
	decodeTime := s.anchor.GridTime(s.grid, unit.DTS, trackGrid.Timescale)
	drift := Rescale(decodeTime-s.grid.TicksSince(unit.ArrivalTS, trackGrid.Timescale),
		trackGrid.Timescale, s.options.SourceTimescale)

	if sk.seeded {
		sk.since++
	}

	step, comparable := s.sourceStep(unit)
	if !comparable || step <= 0 {
		// Nothing placed on this track yet, or a repeated or backwards decode
		// timestamp — which on this track means its timeline broke, so both the
		// filter and the window start over from this reading.
		//
		// Counted when there was something to throw away (#194). The window that
		// follows a restart is a *biased first window*, and the bias is not
		// negligible: measured on a deterministic clock-free fixture, a zero-skew
		// feed reads +20.87 ppm in its first published window, and a feed with a
		// realistic 74 ms access-unit sawtooth is biased +19 ppm where every
		// window after it is clean to ±0.3 ppm. A feed that trips this often
		// enough never leaves that regime, and what an operator is shown then
		// looks exactly like real drift. So how often it happens is a fact about
		// the feed rather than an implementation detail — and nothing counted it.
		//
		// What this counts is the restarts a re-anchor did *not* cause, and that
		// is arithmetic rather than a choice: breakAnchor drops s.skews with the
		// anchor those readings were measured under, so the first unit after one
		// finds no filter state to lose and adds nothing here. A re-anchor is
		// already counted, once for the channel, by fluxpackr_reanchors_total.
		// This climbing while that stays flat is the case #194 asks about.
		if sk.smoothing && s.options.Report != nil {
			s.options.Report.SkewWindowRestarted(unit.TrackID)
		}
		sk.smoothed, sk.smoothing, sk.filtered = float64(drift), true, 0
		sk.windowed = false
		if !sk.seeded {
			sk.seed, sk.seeded = drift, true
		}
		return
	}
	if !sk.smoothing {
		sk.smoothed, sk.smoothing, sk.filtered = float64(drift), true, 0
		if !sk.seeded {
			sk.seed, sk.seeded = drift, true
		}
		return
	}

	// A reading more than a segment off the estimate is not a clock: no clock
	// inside the band moves the drift that far between two units, and the
	// offset bound would already have fired at a segment. It is a stall and the
	// burst that catches it up, or a hiccup, and it feeds nothing here — not
	// the filter, the window, the slope or the envelope — and neither does any
	// reading after it until one is back inside the envelope (#609's review: a
	// stall delivered as a burst re-anchored twice, there and back). A run of
	// rejections as long as the filter's own time constant is not a stall but
	// a level that moved and stayed — a route change, a farther encoder — so
	// the filter starts again at it, and the offset bound reads it.
	//
	// From the first reading after the seed, and not only once the filter
	// holds a mean (#707). A stall inside the first driftSmoothing units was
	// folded into the filter while it was still acquiring, and the slope and
	// the level read off it carried it: a 10 s stall moved the first
	// re-anchor of a +900 ppm clock from 0.88 s of offset to 1.36 s. While
	// acquiring the margin is still zero (skew.margin), so a rejected run is
	// rejected until the filter starts again at the level after it.
	if bound, err := TrackSegmentDuration(s.grid.Config(), s.options.SourceTimescale); err == nil {
		deviation := math.Abs(float64(drift) - sk.estimate())
		if deviation > float64(bound) || (sk.stalled && deviation > sk.margin()) {
			sk.stalled = true
			sk.rejected++
			if sk.rejected < driftSmoothing {
				return
			}
			if s.options.Report != nil {
				s.options.Report.SkewWindowRestarted(unit.TrackID)
			}
			sk.smoothed, sk.filtered, sk.windowed = float64(drift), 0, false
			sk.stalled, sk.rejected = false, 0
			return
		}
		sk.stalled, sk.rejected = false, 0
		if sk.rated {
			sk.envelope = math.Max(sk.envelope, deviation)
		}
	}

	sk.smoothed += (float64(drift) - sk.smoothed) / driftSmoothing
	sk.filtered++
	if sk.filtered < driftSmoothing {
		// The filter is still acquiring, and a slope taken across its warm-up
		// is biased by exactly the lag it is acquiring: the window's first
		// endpoint is the seeded value, which has no lag, and its last is a
		// mean, which has one time constant of it. Measured on the fixture:
		// 46.88 ppm for a feed running at 50, which is 50·(1 − 1024/16384) to
		// the digit. So the window does not open until both its endpoints will
		// carry the same lag, and then the difference is unbiased.
		return
	}
	if !sk.windowed {
		sk.fromDTS, sk.fromSmoothed = unit.DTS, int64(sk.smoothed)
		sk.windowed, sk.steps = true, 0
		return
	}

	sk.steps++
	if sk.steps >= driftSmoothing {
		// Clamped to what a clock inside the band can do per step, so a
		// transient the window opened across is not doubled into the lag
		// (#609's review); past the band the lag is under-read and the bound
		// comes that much later, which #169's rule still stands behind.
		limit := float64(step) * maxCorrectablePPM / 1e6
		sk.perUnit = math.Max(-limit, math.Min(limit, (sk.smoothed-float64(sk.fromSmoothed))/float64(sk.steps)))
		if !sk.rated {
			sk.level = int64(sk.smoothed + driftSmoothing*sk.perUnit - float64(sk.since)*sk.perUnit)
		}
		sk.rate, sk.rated = sk.perUnit/float64(step), true
	}
	if sk.steps < maxSkewSteps {
		return
	}

	media := ticksDuration(unit.DTS-sk.fromDTS, s.options.SourceTimescale)
	moved := ticksDuration(int64(sk.smoothed)-sk.fromSmoothed, s.options.SourceTimescale)
	if media > 0 {
		sk.ppm, sk.havePPM = float64(moved)/float64(media)*1e6, true
		// Reported for a video track only, which is a measured restriction and
		// not a simplification. A non-video track's arrival stamps in a
		// multiplexed transport are the *mux's interleaving*: the audio of the
		// first one-hour lane arrives in bursts of eight frames and its window
		// read between 11 000 and 38 000 ppm on a feed whose clock was
		// 50 ppm fast — two and three orders of magnitude out, in a series an
		// operator is asked to read as tens of ppm. The label set stays
		// {channel, track} because a ladder has several video tracks.
		if s.options.Report != nil && s.options.Tracks[unit.TrackID].Video {
			s.options.Report.IngestClockSkewPPM(unit.TrackID, sk.ppm)
		}
	}
	sk.fromDTS, sk.fromSmoothed, sk.steps = unit.DTS, int64(sk.smoothed), 0
	sk.lastEnvelope, sk.envelope = sk.envelope, 0
}

// maxCorrectablePPM is how far out a source clock may be and still be a clock
// this stage lets lead or lag the grid, rather than one it re-anchors.
//
// It is the other half of A16's rule — "a drifting clock drifts steadily and a
// momentary excursion is not drift" — applied to the slope rather than to one
// reading, and without it the stage has no way to tell a drifting encoder from a
// capture replayed at socket speed: both are media running ahead of arrival, and
// the replay is *meant* to be (PaceToArrival says so, and
// TestABurstDeliveredFeedIsNotADiscontinuity pins it). A replay at 100× real
// time reads 99 000 000 ppm; a post-stall catch-up reads in the hundreds of
// thousands; a free-running encoder clock reads in the tens.
//
// Inside the band nothing is done about the drift frame by frame, and that is
// TIME-5's rule rather than an omission (#560). A clock that is merely fast or
// slow must never move the grid (TIME-1): positions come from PTS through the
// anchor, so dropping or padding a frame moves no position and no reading — it
// only cut a position short or ran one past d, a SegmentConcealed row and a
// visible jump every quarter-hour at 50 ppm. So the encoder's clock leads or
// lags at its own rate, and the seconds gauge walks away from zero at that
// rate, until the accumulated offset passes one segment and the channel
// re-anchors (offsetPastBound, #609): one discontinuity per d of drift, about
// every 11 h at 50 ppm with d = 2 s.
//
// The name is the bound's history: a thousand is where the drop/pad correction
// this stage once applied stopped being able to pay one frame per frame, and it
// stays the bound because the margin the escalation below uses was measured
// against it (#169).
//
// What happens past this bound is a re-anchor, and it is anomalous that takes
// it: past here the slope stands in for the step, and the accumulated-drift half
// of that rule decides on its own (see anomalous and clockPastCorrection).
//
// This comment argued the opposite for a milestone, and the reasoning it gave
// was true as far as it went: anomalous needs both halves of its rule, and a
// steady clock skew never satisfies the step half at any magnitude — the steps
// stay exactly one frame duration, because what is skewed is when the datagrams
// arrive and not what the timestamps say. What it left out is what that costs. A
// feed past this bound is held by nothing and refused by nothing while its drift
// grows without any bound at all, so the escalation is place's 60 s plausibility
// clamp — an hour and a half away at +1 %, and the first thing the channel does
// about a clock that was measurably broken inside the first ten minutes is start
// refusing its segments. Measured: an eight-minute +1 % lane realised
// +10 000.76 ppm and reached 4.760 s of skew with 0 re-anchors and 0 refusals
// (#169).
//
// TIME-8 is not what forbade the change, and reading it as if it did is where
// the earlier argument went wrong. TIME-8 forbids *rewriting timestamps*; a
// re-anchor rewrites none — it re-establishes the map from the encoder's
// timeline onto the grid and says so with a discontinuity, which is exactly the
// response ADR-0008 gives a run whose timeline no longer fits the anchor in
// force. What the step half protects is ordinary feeds, and it still holds them:
// nothing changes for a clock inside this band.
const maxCorrectablePPM = 1000

// clockPastCorrection reports whether the estimator says this input's clock is
// further out than maxCorrectablePPM.
//
// It is the one reading that lets anomalous judge accumulated drift with no step
// to go with it, so what it must not do is answer yes for a feed whose drift has
// an innocent explanation. Three things keep it from doing that, and each is a
// false positive this package has already paid for once.
//
// It is the *slope* and never the drift. A capture replayed at socket speed runs
// ahead of its own arrival exactly the way a fast clock does
// (TestABurstDeliveredFeedIsNotADiscontinuity), and the slope is the only thing
// that separates them — which is this bound's original job, applied here to the
// second consumer rather than duplicated for it.
//
// It is the *anchoring* track's slope: a source clock is one clock per input —
// observeRate's own invariant list says the Configuration's timing facts
// describe one named stream — and a multiplexed audio track's arrival stamps are
// the mux's interleaving rather than a reading of that clock at all (see
// observeSkew, which measured 11 000 to 38 000 ppm on audio whose clock was
// 50 ppm out).
//
// And it is measured only on a stage that paces to arrival: drift is measured
// against arrival, so on an unpaced stage — a replay, every golden in this
// tree — the slope is the delivery's speed and not a clock at all.
//
// What it costs is how late its verdict is. A slope is published only when a
// window closes (maxSkewSteps), and breakAnchor drops the estimator with the
// anchor it was measured under, so this answers yes no sooner than SlopeWarmUp
// units after an anchor — 696 s at 25 fps. Since #609 that is not the cadence:
// the offset bound (offsetPastBound) fires once the slope's lag is read
// (skew.rated, after 2·driftSmoothing units, about 82 s at 25 fps) and the
// accumulated offset passes a segment, which at +1 % is one re-anchor every
// 200 s — three and a half minutes — with the skew held to about a segment
// (the +1 % lane measures both). So a clock past the band is re-anchored by
// the bound, and this rule stands behind it, reached only if the bound has not
// fired by the time the drift passes a segment plus the drift tolerance.
func (s *stage) clockPastCorrection() bool {
	if !s.options.PaceToArrival {
		return false
	}
	slope, measured := s.skews[s.anchorTrack]
	return measured && slope.havePPM &&
		(slope.ppm > maxCorrectablePPM || slope.ppm < -maxCorrectablePPM)
}

// SlopeWarmUp is how many of a track's units pass before its first clock-skew
// slope is published: the low-pass filter the slope is differenced from takes
// driftSmoothing units to hold a mean, and the window takes maxSkewSteps more
// to close. It is therefore the soonest #169's rule can re-anchor a clock past
// maxCorrectablePPM after an anchor. It is not the channel's cadence: the
// offset bound needs only the slope's lag (2·driftSmoothing units) and
// re-anchors a +1 % clock every 200 s (#609).
//
// Exported for DefaultMaxHeld's reason — it is a bound a caller can only reach
// by knowing the number, and the callers that have to are the lanes, which
// count the re-anchors a run can have taken and can only do that per window.
const SlopeWarmUp = driftSmoothing + maxSkewSteps

// placedOn records that a unit reached the output: the timeline its track now
// continues from, and — for a video track — that this track was still placing
// units on the anchor in force at that instant, which is what forbids another
// track from breaking it (see canBreakAnchor).
func (s *stage) placedOn(unit api.MediaUnit) {
	if s.lastPlaced == nil {
		s.lastPlaced = map[api.TrackID]int64{}
	}
	s.lastPlaced[unit.TrackID] = unit.DTS

	if !s.options.Tracks[unit.TrackID].Video || unit.ArrivalTS.IsZero() {
		return
	}
	if s.lastAgreed == nil {
		s.lastAgreed = map[api.TrackID]time.Time{}
	}
	s.lastAgreed[unit.TrackID] = unit.ArrivalTS
}

// drop records that a unit will not reach the output, handing its parameter
// sets to the next emitted unit of its track. Which unit carries an epoch is
// the encoder's choice, and a Configuration is describable only once every
// track's epoch has arrived — dropping the one frame carrying the audio ASC
// once silenced both tracks of a healthy channel for a whole run. carry is the
// other half, deliberately a pair: what to do with a unit is decided in four
// places, and what to do with its parameter sets in none of them.
func (s *stage) drop(unit api.MediaUnit) {
	if unit.ParamSets == nil {
		return
	}
	if s.carried == nil {
		s.carried = map[api.TrackID]*api.ParamSets{}
	}
	s.carried[unit.TrackID] = unit.ParamSets
}

// discard drops units a re-anchor left with no Interval to place them in, and
// counts them on ReanchorEdge (#645).
func (s *stage) discard(units ...api.MediaUnit) {
	s.discardOn(ReanchorEdge, units...)
}

// discardOn drops units through drop and counts them on edge: ReanchorEdge for
// a re-anchor's, StageEdge for the rest this stage discards on purpose (#658).
func (s *stage) discardOn(edge string, units ...api.MediaUnit) {
	for _, unit := range units {
		s.drop(unit)
	}
	if s.options.Report != nil && len(units) > 0 {
		s.options.Report.Dropped(edge, len(units))
	}
}

// carry hands whatever drop is holding for this track to a unit that is about to
// be emitted. A unit that already states its own epoch keeps it and retires the
// held one — a restated epoch is the encoder's own and the more recent of the
// two, so the older must not ride on the bare unit after it (#605).
func (s *stage) carry(unit api.MediaUnit) api.MediaUnit {
	if unit.ParamSets != nil {
		delete(s.carried, unit.TrackID)
		return unit
	}
	if sets, waiting := s.carried[unit.TrackID]; waiting {
		unit.ParamSets = sets
		delete(s.carried, unit.TrackID)
	}
	return unit
}

// hold appends one unit to its track's evidence buffer and acts on whatever
// verdict the run now supports.
func (s *stage) hold(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) bool {
	if s.suspect == nil {
		s.suspect = map[api.TrackID]*suspicion{}
	}
	run, holding := s.suspect[unit.TrackID]
	if !holding {
		run = &suspicion{}
		s.suspect[unit.TrackID] = run
	}
	run.held = append(run.held, unit)

	switch classify(run.held, s.options.Classification, s.lockedRate()) {
	case VerdictConcealed:
		// The run's own steps do not corroborate each other, so it is not what a
		// real discontinuity looks like. Released against the anchor in force,
		// where the plausibility clamp refuses whichever units that anchor cannot
		// place at all — which is where a bitflipped PTS ends up.
		return s.release(ctx, s.take(unit.TrackID), noBoundary, out)
	case VerdictAbsorbed:
		// The same release, and the same reason as far as this stage is
		// concerned: the timing says no boundary. What is different is that the
		// run carries a parameter-set epoch the sink has still to judge, and
		// releasing is what carries it there — an inband epoch changes the init
		// or it does not, and this function is not what knows which
		// (internal/channel's describesTheSameInit).
		return s.release(ctx, s.take(unit.TrackID), noBoundary, out)
	case VerdictReanchored, VerdictReconfigured:
		if !s.canBreakAnchor(unit.TrackID) {
			// The channel anchor is not this run's to move — but the track's
			// own map onto the grid may be (#233).
			if s.reanchorTrack(ctx, unit.TrackID, out) {
				return true
			}
			if ctx.Err() != nil {
				return false
			}
			run.refused = true
			break
		}
		if s.reanchor(ctx, unit.TrackID, out) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
	case VerdictRerated:
		// The run settled at a new frame rate, which the frame rate's owner is
		// the Configuration (TIME-1) makes a Configuration change and not a
		// re-anchor. Same blast-radius rule: one leg of a ladder may not move
		// the grid while another still agrees with the anchor (ADR-0012).
		if !s.canBreakAnchor(unit.TrackID) {
			run.refused = true
			break
		}
		if s.rerate(ctx, unit.TrackID, out) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
	case VerdictUndecided:
	}

	if len(run.held) < s.options.maxSuspect() {
		return true
	}
	// The run outgrew its bound (ING-12), and what that means depends on what it
	// had decided by then.
	if run.refused {
		s.refuse(s.take(unit.TrackID))
		return true
	}
	return s.release(ctx, s.take(unit.TrackID), noBoundary, out)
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

// refuse drops a run this Interval's anchor cannot place, counting every unit.
//
// It is the outcome for a run ADR-0008 judged a real, continuing shift that the
// channel would not let break the anchor — one leg of a ladder whose encoder
// restarted alone. The units are honest content, but the anchor in force maps
// them onto grid positions this Configuration has already written, so emitting
// them would ask the archive to rewrite its own past and the store's monotonic
// cursor would refuse them one layer later anyway. Dropping them makes the leg
// produce nothing, which is what becomes a gap in its playlist, a missing span on
// the timeline, and DEGRADED on the channel — ADR-0012's blast radius, rather
// than a boundary the renditions that are still correct never needed.
//
// The SLI is the plausibility clamp's, and for the same reading rather than for
// convenience: this track is receiving timestamps that do not agree with when
// they arrived, which is exactly what a leg whose encoder restarted alone is
// doing.
//
// Every unit goes through drop, Reporter or not, because a refusal is one of
// the places the stage declines a unit and drop is where a declined unit's
// parameter sets are kept for the track's next emitted one (#562). A restart
// is exactly when a run carries a new epoch, and an out-of-band door states
// it once per publish or session, so a refusal that discarded it would leave
// the leg, once something releases it, packaged under the old encode's init.
func (s *stage) refuse(run []api.MediaUnit) {
	for _, unit := range run {
		s.drop(unit)
		trackGrid, known := s.tracks[unit.TrackID]
		if !known || s.options.Report == nil {
			continue
		}
		gridTime := s.anchorFor(unit.TrackID).GridTime(s.grid, unit.PTS, trackGrid.Timescale)
		s.options.Report.UnitsUnanchorable(unit.TrackID, trackGrid.Segment(gridTime))
	}
}

// canBreakAnchor reports whether a corroborated run on this track may break the
// anchor for the whole channel.
//
// Two conditions, and both are about blast radius. The run must be a video
// track's, because ADR-0002 anchors on a GOP-start IDR and only video has one —
// an audio run that corroborates is real evidence, but it is not evidence this
// stage can act on alone, so it waits for the video track that can.
//
// And no video track may have placed a unit on the anchor in force since this run
// began. An anchor is one per Interval and it maps the whole Configuration, so
// breaking it is a channel-level act: for a pre-encoded ladder from N inputs, one
// leg restarting on its own must not move the grid under two renditions that are
// still numbering correctly against it. That leg's units are refused by the
// plausibility clamp instead, the channel reports DEGRADED, and the rendition
// recovers when its own timestamps come back — which is ADR-0012's blast radius
// rather than a channel-wide boundary. A leg producing nothing at all cannot
// block anything, because a dead input has no agreement to offer.
func (s *stage) canBreakAnchor(track api.TrackID) bool {
	if !s.options.Tracks[track].Video {
		return false
	}

	since := s.suspect[track].held[0].ArrivalTS
	for id, declared := range s.options.Tracks {
		if !declared.Video || id == track {
			continue
		}
		if agreed, ever := s.lastAgreed[id]; ever && !agreed.Before(since) {
			return false
		}
	}
	return true
}

// reanchor snaps a new anchor from a corroborated run and releases every held run
// against it.
//
// Neither the grid nor availabilityStartTime moves: an anchor is the map from the
// encoder's own timeline onto the grid, and re-establishing that map is TIME-1's
// whole point — the grid never bends to the GOP. The boundary is stamped on the
// first unit that actually goes out, which is the run's own anchoring IDR, so the
// truncation lands at the anomaly rather than where the decision fell (ADR-0008).
// Nothing that could be placed is dropped: the held units *are* the tail that
// would otherwise have had to be un-written.
//
// It reports false when the run cannot be acted on yet, which is not a failure:
// the caller keeps holding, bounded by maxSuspect.
func (s *stage) reanchor(ctx context.Context, track api.TrackID, out chan<- GridUnit) bool {
	return s.breakAnchor(ctx, track, s.grid, s.tracks, reanchorBoundary, true, out)
}

// reanchorTrack gives one track a map of its own onto the grid, for a
// corroborated run the channel anchor may not be moved for (#233).
//
// **What it is for.** canBreakAnchor answers false for every track without a
// GOP-start IDR, which is every audio track there has ever been. Before this,
// the only other answer was refuse: the run is held to maxSuspect and every
// unit of it dropped and counted. For one leg of a ladder that is right and
// ADR-0012 says why — the leg recovers when its own timestamps come back. For
// audio it is not right and never was, because "when its own timestamps come
// back" describes nothing an audio track can do: nothing will re-anchor for it,
// so the track is destroyed 256 units at a time for as long as it keeps
// sending. Measured on a live CMAF-Ingest channel whose audio feeder skipped
// one fragment on a reconnect: 4352 units, seventeen whole buffers, with the
// video half untouched and the channel LIVE throughout.
//
// **What it moves and what it does not.** One entry in trackAnchors. The
// channel anchor stays, so no rendition that still agrees with the grid is
// disturbed (ADR-0012); the grid stays, so availabilityStartTime cannot move
// (TIME-1); and the run is released with no boundary, so no Interval opens on a
// track that has no random-access point to open one at (ADR-0002). Nothing is
// published about it but a log line: an Interval boundary would be a lie and
// fluxpackr_reanchors_total counts channel-level acts, which this is not.
//
// **How A/V survives a second anchor.** The override is not derived from this
// track's own arrivals — that would snap it to a grid boundary up to a whole d
// away from where the pictures are — nor from another track's reading, which
// was the first attempt and is the phase mistake settledDrift's comment below
// describes. It is derived from the offset *this Interval established for this
// track*, so the track is put back exactly where it was before its own timeline
// moved. A track that has not moved relative to anything cannot have moved
// relative to the video, and that holds whether or not a video track is
// currently placing.
//
// That last clause is the whole of what #233's second wave changed. The repair
// used to require a fresh video reading to sync to and refused without one, so
// an audio track returning onto a channel whose video had also gone was still
// destroyed maxSuspect units at a time. With the arithmetic phase-consistent
// that condition was conservatism rather than correctness, and it cost more
// than it bought: the node held real audio it would not place, so the channel
// reported FILLER — whole loss — while it had one of its two tracks in hand.
// The track is now placed, the channel reports DEGRADED, and the absolute A/V
// guarantee is given up only for the span where there is no video to be in sync
// with. When video returns it breaks the channel anchor, which clears every
// override, and both tracks are re-established together.
//
// There is deliberately no bound on how far the override may shift the track.
// What licenses a shift is corroboration, exactly as it licenses a video
// re-anchor: classify has already seen Debounce units whose steps agree, which
// is the one thing a corrupt timestamp essentially never reproduces. A
// magnitude bound here would refuse a genuine audio restart for being large
// while admitting a small corruption, which is the wrong way round.
//
// It reports false when the run cannot be acted on, and the caller then holds
// it exactly as it did before.
func (s *stage) reanchorTrack(ctx context.Context, track api.TrackID, out chan<- GridUnit) bool {
	if s.options.Tracks[track].Video {
		// A video track that cannot break the anchor is ADR-0012's leg of a
		// ladder, and its answer is refusal by design: giving it a map of its
		// own would let one rendition number itself against a timeline the
		// others are not on, which is the cross-rendition tear the blast-radius
		// rule exists to prevent.
		return false
	}
	trackGrid, known := s.tracks[track]
	if !known {
		return false
	}
	run := s.suspect[track].held
	if len(run) == 0 {
		return false
	}
	first := run[0]

	drift, judgeable := s.drift(first, trackGrid)
	if !judgeable {
		return false
	}
	settled, anchored := s.settledDrift(track, trackGrid, first.ArrivalTS)
	if !anchored {
		return false
	}
	// The shift is how far this track has moved from *its own* offset under the
	// anchor in force — the same reading, on the same track, at the same phase.
	//
	// **Phase is the whole of why this is not measured against the video's
	// drift, which is what it used to be.** A drift reading is grid time minus
	// arrival, and a receiver that delivers whole fragments stamps every sample
	// of one with the instant that fragment was read (internal/ingest's
	// CMAF-Ingest door does exactly this), so the reading sawtooths across a
	// whole fragment: it is at its peak on a fragment's first sample and a
	// segment lower on its last. The unit opening a run is always a fragment's
	// first sample; the most recently placed *video* unit is at whatever phase
	// the interleaving left it. Subtracting the second from the first mixed two
	// phases of the same sawtooth and put up to a whole fragment of error into
	// the shift — measured on a live CMAF-Ingest channel as 0.6 s of A/V error
	// introduced by the repair itself.
	//
	// Both readings here are this track's own first-of-fragment samples, so the
	// sawtooth cancels exactly, and what is left is the step the track took.
	// A/V is preserved because the offsets the Interval began with were
	// established together, under one anchor, and this puts the track back on
	// the one it started with *as it stands now* — which is also why
	// intervalDrift is cleared whenever that anchor is replaced.
	//
	// As it stands now, because a continuing unit on a drifting clock does not
	// read the offset its track began with: it reads that plus however far the
	// clock has run against arrival since, and so does the video of the same
	// instant. Restoring the first reading alone put the track that far from
	// its video: an audio restart fifty minutes into an Interval at +50 ppm
	// came back 150 ms early, and 1.5 s at ±500 ppm, until the next channel
	// re-anchor (#653). settledDrift adds that run as the clock's rate, read
	// where the offset bound reads its lag, times the time since the track's
	// offset was taken. A slope, so no single reading's phase enters it and the
	// argument above still holds; the smoothed offset against the anchoring
	// IDR's own reading did not — a mean against one sample of the sawtooth,
	// half a fragment out on a receiver that stamps per fragment
	// (TestTheRepairCostsNoAlignmentWhenArrivalIsStampedPerFragment).
	base := s.anchorFor(track)
	shift := drift - settled
	if shift == 0 {
		return false
	}
	override := Anchor{
		PTS:       base.PTS + Rescale(shift, trackGrid.Timescale, base.Timescale),
		Timescale: base.Timescale,
		At:        base.At,
	}

	// And the bound is checked against the anchor that was built rather than
	// assumed from the arithmetic that built it: Rescale is integer, the two
	// timescales need not divide, and a residue that survived into the override
	// is exactly the A/V offset this must not introduce.
	if s.trackAnchors == nil {
		s.trackAnchors = map[api.TrackID]Anchor{}
	}
	was, overridden := s.trackAnchors[track]
	s.trackAnchors[track] = override
	if placed, still := s.drift(first, trackGrid); !still ||
		magnitude(placed-settled) > TicksIn(maxTrackAnchorAVSkew, trackGrid.Timescale) {
		if overridden {
			s.trackAnchors[track] = was
		} else {
			delete(s.trackAnchors, track)
		}
		return false
	}

	// The track's memory of the timeline it was on goes with the map that
	// placed it, for breakAnchor's reasons: a step measured against the
	// abandoned numbering can never resolve, and a skew window and an Interval
	// offset are both readings taken under the anchor they were measured on.
	delete(s.lastPlaced, track)
	delete(s.intervalDrift, track)
	delete(s.intervalArrival, track)
	delete(s.skews, track)
	s.reanchored = true

	s.noteRemap(track, first.ArrivalTS, ticksDuration(shift, trackGrid.Timescale))

	return s.release(ctx, s.take(track), noBoundary, out)
}

// remapNoteEvery is how often reanchorTrack says so about one track (#351).
//
// One moved timeline is one line, said at once: a track re-maps once for an
// encoder that restarted, and the next line is at least this far away. A
// timeline that goes on moving is a line per interval, each counting the
// re-maps it stands for, rather than a line per re-map — which was 12,147 lines
// and 6 MB of log in three minutes on the player pass, from an audio-only
// ffmpeg feed running 193 times faster than real time whose track re-mapped
// every eight units. The interval is on the units' own arrival stamps, the
// only clock this stage reads.
const remapNoteEvery = 10 * time.Second

// remapNote is what reanchorTrack last said about one track: the arrival of the
// run the line was about, and the re-maps since then it has not said.
type remapNote struct {
	at     time.Time
	remaps int
	shift  time.Duration
}

// noteRemap says that a track took a map of its own, at most once per
// remapNoteEvery for that track. A re-map inside the interval is counted and
// its shift summed onto the next line, which says how many it stands for — so
// the moves are never lost, only folded, and the last of a run that stopped
// moving is said with the track's next re-map.
func (s *stage) noteRemap(track api.TrackID, at time.Time, shift time.Duration) {
	if s.remapped == nil {
		s.remapped = map[api.TrackID]*remapNote{}
	}
	last, said := s.remapped[track]
	if said && at.Sub(last.at) < remapNoteEvery {
		last.remaps++
		last.shift += shift
		return
	}
	args := []any{"track", track, "shift", shift.String()}
	if said && last.remaps > 0 {
		args = append(args, "remapsSincePrevious", last.remaps, "shiftSincePrevious", last.shift.String())
	}
	s.note("timing: a track's own timeline moved and the channel's did not, so the track takes a "+
		"map of its own onto the grid; the channel anchor, the grid and every other track are "+
		"untouched", args...)
	s.remapped[track] = &remapNote{at: at}
}

// settledDrift is the offset this Interval gives a track: how far behind its own
// arrival the track's units sit under the anchor in force.
//
// The track's own reading where it has one. Where it has not — a track that has
// placed nothing since the anchor was established, which is what breakAnchor
// leaves behind on every track whose held run mapped below the new anchor
// (#176, #184) — the offset the Interval gave the track it was *anchored from*.
// That is the only reading that describes this Interval at all, and it is the
// right one for A/V: it puts the track where the video sits, which is what
// ADR-0002's snap decided for the whole Configuration.
//
// Both are first-unit-under-this-anchor readings, so they share the phase of
// whatever sawtooth the receiver's arrival stamping imposes — see reanchorTrack
// for why that matters more than it looks.
//
// Video tracks in name order, because Go's map iteration is not an order and
// which of two legs' offsets is adopted must not be a coin flip.
//
// Either reading is moved on by the drift the channel's clock has run between
// its own arrival and at (clockRate, intervalArrival), which makes this the
// offset the track would read at that instant had its timeline not moved
// (#653).
func (s *stage) settledDrift(track api.TrackID, trackGrid TrackGrid, at time.Time) (int64, bool) {
	from, settled, known := track, int64(0), false
	if settled, known = s.intervalDrift[track]; !known {
		anchors := make([]api.TrackID, 0, len(s.options.Tracks))
		for id, declared := range s.options.Tracks {
			if declared.Video {
				anchors = append(anchors, id)
			}
		}
		slices.Sort(anchors)
		for _, id := range anchors {
			if _, declared := s.tracks[id]; !declared {
				continue
			}
			if settled, known = s.intervalDrift[id]; known {
				from = id
				break
			}
		}
	}
	if !known {
		return 0, false
	}
	moved := s.clockRate() * float64(at.Sub(s.intervalArrival[from]))
	return Rescale(settled, s.tracks[from].Timescale, trackGrid.Timescale) +
		TicksIn(time.Duration(moved), trackGrid.Timescale), true
}

// maxTrackAnchorAVSkew is how far a per-track anchor may leave a track from the
// offset this Interval established for it, once it has been applied.
//
// It is a residue bound and not a policy: reanchorTrack computes the override
// so that the track's drift *becomes* that offset again, so the only thing that
// can survive is the rounding of one integer rescale between two timescales. Twenty milliseconds is two orders of magnitude inside what an
// audio track's own frame quantum already costs alignment on this grid (a
// 1024-sample AAC frame at 48 kHz is 21.3 ms, and TIME-4 says a segment
// boundary falls inside one), and it is half the ±40 ms ITU-R BT.1359 window
// that decides whether anybody can see the difference. A repair that cannot
// hold that has not repaired anything and the track is better refused, which is
// what exceeding this does.
const maxTrackAnchorAVSkew = 20 * time.Millisecond

// rerate opens a Configuration for a run that settled at a new frame rate.
//
// It is reanchor's shape and not a second implementation of it, which is the
// whole reason breakAnchor exists: the two differ in exactly two things — the
// grid the new anchor is snapped against, and what the boundary says it opens —
// and everything else about acting on a corroborated run is identical. Building
// the grid is regrid's, the same builder observeRate locks the first one with.
//
// The rate is refitted here rather than carried out of classify, so that the
// verdict stays a pure function of the run and the decision to act on it stays
// the stage's. Both call settledRate and both get the same answer from it.
//
// It reports false when the run cannot be acted on, for reanchor's reasons plus
// one of its own: a rate the configured timescale cannot express exactly is a
// grid NewGrid refuses to build (TIME-2), and the run keeps being held rather
// than the channel going on air on a rounded rate.
func (s *stage) rerate(ctx context.Context, track api.TrackID, out chan<- GridUnit) bool {
	rate, settled := settledRate(s.suspect[track].held, s.lockedRate())
	if !settled {
		return false
	}
	grid, tracks, err := s.regrid(rate)
	if err != nil {
		s.refuseGrid(rate, err)
		return false
	}

	was := s.grid.Config().FrameRate
	if !s.breakAnchor(ctx, track, grid, tracks, reconfigureBoundary, true, out) {
		return false
	}
	// Both rationals, exactly as the grid carries them: an operator reading
	// "29.97 to 30" cannot tell which of the two 30s it was, and a rate is the
	// one number in this system that is never rounded (TIME-3).
	s.log("timing: the source settled at a new frame rate; a Configuration opens",
		"track", track,
		"from", fmt.Sprintf("%d/%d", was.Num, was.Den),
		"to", fmt.Sprintf("%d/%d", rate.Num, rate.Den))
	return true
}

// breakAnchor acts on a corroborated run: it snaps a new anchor against the
// grid it is given, adopts that grid, and releases every held run against it.
//
// grid and tracks are the caller's because that is the one thing the two
// callers disagree about. reanchor hands it the grid already in force — an
// anchor is the map from the encoder's timeline onto the grid, and
// re-establishing that map is TIME-1's whole point, so the grid and
// availabilityStartTime do not move. rerate hands it a grid built at the
// settled rate, which is a Configuration change and the only thing that may
// move a grid at all.
//
// tail says whether the timeline the anchor is replaced under may still have
// media arriving after the new anchor is in force (see stranded); it is false
// only for the offset bound's re-anchor (rebound).
func (s *stage) breakAnchor(
	ctx context.Context, track api.TrackID, grid Grid, tracks map[api.TrackID]TrackGrid,
	opens boundaryKind, tail bool, out chan<- GridUnit,
) bool {
	run := s.suspect[track].held

	// A segment can only start on a random-access point, so the new Interval can
	// only start on one either. Units of this run ahead of it are dropped for the
	// same reason replay drops a leading partial GOP.
	idr := -1
	for i, unit := range run {
		if unit.RandomAccess {
			idr = i
			break
		}
	}
	if idr < 0 {
		return false
	}

	anchor, err := SnapToGrid(grid, run[idr], s.options.SourceTimescale)
	if err != nil {
		return false
	}
	replaced := s.anchor
	s.grid, s.tracks, s.anchor = grid, tracks, anchor
	// The clock is read off the track this anchor was taken from from now on
	// (anchorTrack, #655).
	s.anchorTrack = track

	// The old timeline is gone, so every track's memory of it goes with it.
	// lastPlaced names a timeline this channel has abandoned — kept, it makes a
	// track whose run had not opened at the verdict read every later unit as a
	// step break it can never resolve (audio cannot break the anchor, ADR-0002),
	// which stranded a live audio track for 512 placeable units. lastAgreed goes
	// too: an agreement is about the anchor it was measured against, and a stale
	// one would veto the next legitimate re-anchor.
	//
	// It is set aside rather than forgotten, because "which timeline was this
	// unit numbered on" is a different question from "what is this track's step",
	// and the tail of the closed Interval is still on the wire when the new
	// anchor is established — see stranded.
	//
	// Unless the caller says there is no tail: the offset bound re-anchors on an
	// IDR that continues the timeline in force (rebound), so every unit after it
	// is that same timeline and none of it is a closed Interval's. Kept, the old
	// anchor can explain the IDR better than the new one — a fast clock's lead
	// under the old (d less its snap) against the new snap — and stranded drops
	// the IDR and the boundary it carries, which moved the map with no Interval.
	s.abandoned, s.abandonedAnchor = nil, Anchor{}
	if tail {
		s.abandoned, s.abandonedAnchor = s.lastPlaced, replaced
	}
	s.lastPlaced, s.lastAgreed = nil, nil

	// Every per-track override goes too, and the Interval offsets with them.
	// An override is an offset *from* the channel anchor and an Interval offset
	// is the residue the snap left on one track; both are measured against the
	// anchor being replaced here, and kept, they would describe a map that no
	// longer exists (trackAnchors, intervalDrift).
	s.trackAnchors, s.intervalDrift, s.intervalArrival = nil, nil, nil
	s.haveReferenceVideo, s.haveReferenceAudio = false, false

	// And every track's clock-skew estimate, for the same reason: a window and
	// its filter are measured against the anchor they were taken under, and the
	// snap offset the new anchor carries is a different constant. Kept, they
	// would read the change of anchor as a step of drift in the next slope.
	s.skews = nil

	// And the media the pacer was still holding for the old anchor goes with it.
	// It maps at or above the boundary the closed Interval ends at, and the clock
	// never reached it, so it was never published and nothing can place it now —
	// see discardPaced. Counted, because it is content (#645).
	s.discard(s.discardPaced()...)
	s.reanchored = true

	// This run first, so the boundary lands on the unit that carries the anomaly.
	// The units ahead of the IDR go through drop rather than simply off the end of
	// a slice: a restart routinely restates its parameter sets, and on a mux that
	// leads with audio the frame carrying them is one of these.
	held := s.take(track)
	s.discard(held[:idr]...)
	if !s.release(ctx, held[idr:], opens, out) {
		return false
	}
	// Every other track's held run is evidence of the same break and the new
	// anchor is what places it. In a stable order, because a map's is not one.
	for _, id := range s.heldTracks() {
		if !s.release(ctx, s.take(id), noBoundary, out) {
			return false
		}
	}
	return true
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

// release emits a held run in arrival order, stamping boundary on the first unit
// that actually reaches the output.
//
// On the first unit that *goes out*, not on the first unit of the run: a unit the
// clamp refuses was never produced, and a boundary stamped on it would be a
// boundary nothing downstream ever sees.
func (s *stage) release(
	ctx context.Context, run []api.MediaUnit, opens boundaryKind, out chan<- GridUnit,
) bool {
	for i, unit := range run {
		emitted, alive := s.place(ctx, unit, opens, out)
		if !alive {
			s.unsent = append(s.unsent, run[i+1:]...)
			return false
		}
		if emitted {
			opens = noBoundary
		}
	}
	return true
}

// place puts one unit on the grid against the anchor in force and hands it
// downstream, unless it belongs to no Interval or the plausibility clamp refuses
// it.
//
// A unit mapping below the anchor's boundary belongs to the Interval that just
// closed, whose anchor this stage abandoned — nothing can place it, so it is
// dropped on whichever track it arrived, and counted on ReanchorEdge once an
// anchor has been replaced (#645) (the general form of the rule
// reanchor applies to the anchoring run). Clamping it up would rewrite its PTS
// (TIME-8 forbids it); left in, an audio frame leading video at a restart
// becomes a one-sample runt segment advertised as a full #EXTINF on the wrong
// side of EXT-X-DISCONTINUITY, which wedged hls.js permanently on a live
// channel (history: the runt-segment defect, fifth remediation wave).
//
// The plausibility clamp is the last line of defense against a corrupt
// timestamp: a 33-bit PTS is one bitflip from hours off the grid, and such a
// unit must never become the store's high-water mark for {configID, track}. Its
// refusal is counted — a timestamp disagreeing with its own arrival is a fact
// about the feed, and this is the only place that sees it.
//
// The first result says whether the unit was emitted; the second is the stage's
// usual "keep going".
func (s *stage) place(
	ctx context.Context, unit api.MediaUnit, opens boundaryKind, out chan<- GridUnit,
) (emitted, alive bool) {
	trackGrid, known := s.tracks[unit.TrackID]
	if !known {
		return false, true
	}

	if s.stranded(unit, trackGrid) {
		s.discard(unit)
		return false, true
	}

	anchor := s.anchorFor(unit.TrackID)
	gridTime := anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale)
	segment := trackGrid.Segment(anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale))

	// magnitude, because this clamp is about a corrupt timestamp and a bit flip
	// lands hours ahead of its own arrival as readily as hours behind. Neither
	// side of *this* bound has a mechanism explaining it, which is what separates
	// it from anomalous's margin.
	//
	// Before the Interval's own start, because a flip backwards lands below
	// it as well (#657): bit 32 off a PTS whose DTS is intact passes
	// anomalous's step arm and maps thirteen hours behind its arrival, and
	// judged on the boundary first it was dropped as if it were the leading
	// edge of a channel starting — on no series — or, on a channel that had
	// once re-anchored, counted as a re-anchor's discard with no re-anchor.
	if drift, judgeable := s.drift(unit, trackGrid); judgeable &&
		magnitude(drift) > TicksIn(defaultPlausibilityTolerance, trackGrid.Timescale) {
		if s.options.Report != nil {
			s.options.Report.PTSImplausible(unit.TrackID, segment)
		}
		s.drop(unit)
		return false, true
	}

	if gridTime < s.grid.TicksSince(anchor.At, trackGrid.Timescale) {
		// A re-anchor's discard once an anchor has been replaced, and a channel
		// starting before that: both counted, on their own edges (#645, #658).
		edge := StageEdge
		if s.reanchored {
			edge = ReanchorEdge
		}
		s.discardOn(edge, unit)
		return false, true
	}

	s.observeSkew(unit, trackGrid)

	placed := GridUnit{
		Unit:         s.carry(unit),
		Grid:         s.grid,
		Anchor:       anchor,
		Segment:      segment,
		GOP:          s.gopOf(unit.TrackID),
		Boundary:     opens != noBoundary,
		Reconfigures: opens == reconfigureBoundary,
	}

	// A unit the pacer refuses is not this track's baseline either: sourceStep
	// measures the next unit's step against what was actually produced, so the
	// early return here is the same rule the plausibility clamp above follows.
	carried, alive := s.emit(ctx, placed, s.grid.InstantOf(gridTime, trackGrid.Timescale), out)
	if !alive {
		return false, false
	}
	if !carried {
		return false, true
	}
	// The reference skews are stage state and not only a reported gauge, which
	// is why this sits outside the Report guard it used to be inside: a
	// per-track anchor syncs to the reference video's own distance from its
	// arrival (reanchorTrack), so a stage with no Reporter must still know it.
	if !unit.ArrivalTS.IsZero() {
		arrivalTicks := s.grid.TicksSince(unit.ArrivalTS, trackGrid.Timescale)
		skew := ticksDuration(gridTime-arrivalTicks, trackGrid.Timescale)
		if s.intervalDrift == nil {
			s.intervalDrift = map[api.TrackID]int64{}
		}
		// The Interval's own systematic offset on this track, recorded once —
		// see intervalDrift. The condition is the track's first placement under
		// the anchor in force, which is exactly what an absent entry means: the
		// map is cleared with lastPlaced whenever the anchor is replaced.
		if _, known := s.intervalDrift[unit.TrackID]; !known {
			if s.intervalArrival == nil {
				s.intervalArrival = map[api.TrackID]time.Time{}
			}
			s.intervalDrift[unit.TrackID] = gridTime - arrivalTicks
			s.intervalArrival[unit.TrackID] = unit.ArrivalTS
		}
		switch unit.TrackID {
		case s.options.ReferenceVideo:
			s.latestReferenceVideoSkew, s.haveReferenceVideo = skew, true
		case s.options.ReferenceAudio:
			s.latestReferenceAudioSkew, s.haveReferenceAudio = skew, true
		}
		if s.options.Report != nil {
			s.options.Report.IngestClockSkew(unit.TrackID, skew)
		}
	}
	if s.options.Report != nil && s.haveReferenceVideo && s.haveReferenceAudio {
		drift := s.latestReferenceVideoSkew - s.latestReferenceAudioSkew
		if drift < 0 {
			drift = -drift
		}
		s.options.Report.AVDrift(drift)
	}
	s.placedOn(unit)
	return true, true
}

// placedBy is the timestamp whose grid time names a unit's position: its
// presentation time, except on an inherited timeline, where it is its decode
// time (#317).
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
// packager as a unit for a position already settled (#186, measured as a 3-in-20
// failure of TestAResolutionChangeKeepsBothProtocolsContinuous). What is lost is
// real media, and what is published in its place is the retired encoder's.
//
// Two bounds, and between them they are why this cannot strand a track the way
// keeping lastPlaced across a break did (#176):
//
//   - It applies only until the track places something. The first unit the new
//     timeline brings is not a continuation of the old one, so it is placed, and
//     from then on this answers false for the rest of the Interval.
//   - The unit has to continue the abandoned timeline *and* be explained better
//     by the abandoned anchor than by the one in force. Neither half decides it
//     alone, and the second is not decoration: a break opened on accumulated
//     drift alone (#169) replaces the anchor under a timeline that never
//     stepped, so every unit after it continues the abandoned one — and the
//     first half on its own would drop the whole feed forever, which is #176's
//     stranded track by another route. #169's break comes when the drift has
//     passed a segment plus the drift tolerance, so the new anchor explains
//     those units better and this answers false. The offset bound's break
//     (#609) carries no such guarantee — at one segment of offset the old
//     anchor can still explain a fast clock's units better than the new one —
//     so it leaves no abandoned timeline at all (breakAnchor's tail) and this
//     is never asked.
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
	window, err := TrackSegmentDuration(s.grid.Config(), s.options.SourceTimescale)
	if err != nil {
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
	return magnitude(abandoned) < magnitude(inForce)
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

// pacing reports whether this unit goes through the delay line at all.
//
// A unit carrying no arrival stamp holds no evidence about the clock, and
// deciding on a fact this stage does not have is what drift already declines to
// do — so it is delivered as an unpaced stage's units are, and neither of the
// pacer's two bounds is consulted for it.
func (s *stage) pacing(unit api.MediaUnit) bool {
	return s.options.PaceToArrival && !unit.ArrivalTS.IsZero()
}

// emit hands one placed unit downstream, or holds it while the wall clock is
// still short of the grid position it landed on.
//
// A feed delivered faster than it plays publishes positions the clock has not
// reached, and a restart's anchor — snapped from the resumed IDR's arrival
// (ADR-0002) — then lands behind them, so the resuming Interval collides with
// cells the closed one owns. The unit's position is not wrong (TIME-8 forbids
// rewriting the PTS that produced it); it is only early, so it waits on its own
// track's queue and goes out unchanged, with no SLI.
//
// # What the drain may and may not assume
//
// Every unit in a queue is ahead of the clock — that is what it is waiting for,
// and being ahead is therefore never on its own a fault. What separates the
// ordinary case from the one #186 measured is degree, and the degree is what
// overLead bounds.
//
// Releasing from the front of one track's queue and stopping at the first unit
// the clock has not reached preserves *insertion* order, and that is the only
// order this stage claims. Insertion order is decode order, which is what the
// packager needs, and it is why sorting the queue by grid time is not the repair:
// a stream with B-frames would arrive in presentation order (#199, #186).
//
// It does not claim that `at` rises along a queue. It does not, even within one
// track — decode and presentation order differ by the reorder depth — and at a
// resolution change the retired encode's tail and the new encode's opening units
// share a track while being numbered on two different anchors. Nothing here needs
// it to rise: a unit the clock has not reached is simply the end of that track's
// drain for now, and a later unit with an earlier position is not a problem this
// stage has to have an opinion about.
//
// Across tracks it claims nothing whatever. Each queue drains alone, so a unit
// waiting on one track holds no other track's output — which is what a single
// stage-wide FIFO did for 3.4 s and 8.4 s, permanently, in #184.
//
// The comparison is strict so that, on a feed whose arrivals land on grid
// boundaries, the closing Interval never opens the very position the next one
// anchors at — TestAClosedIntervalPublishesNothingAboveWhereTheResumingOneAnchored
// carries the arithmetic.
//
// # Where the two bounds are tested
//
// Both of them here, on the way in, and that is the point rather than an
// accident of structure. A unit's *place* in a queue is never wrong — insertion
// order is decode order and has to stay that way — so what a bound can be about
// is only its `at`, and the moment `at` is decided is the moment it arrives.
// With one queue per track a wrongly dated unit would otherwise sit behind a
// hundred healthy ones, unseen until they had all drained: the bound would find
// it exactly when it began doing harm, which is too late to have a choice about.
//
// drainTrack tests overLead again on what it releases. That is a backstop and
// not a second detector — s.arrived only moves forward, so a position inside the
// bound on the way in stays inside it — and it is there because #184 and #186
// each closed one upstream route into the bad state and the defect came back
// through a new route both times. What the queue holds should be true of the
// queue, not only of everything that has ever reached it.
//
// The first result says whether the unit is now the pacer's to deliver; the
// second is the stage's usual "keep going".
func (s *stage) emit(
	ctx context.Context, placed GridUnit, at time.Time, out chan<- GridUnit,
) (carried, alive bool) {
	if !s.pacing(placed.Unit) {
		if !s.deliver(ctx, placed, out) {
			s.unsent = append(s.unsent, placed.Unit)
			return true, false
		}
		return true, true
	}
	track := placed.Unit.TrackID
	if s.overLead(at) || s.pacedFull(track) {
		s.refusePaced(placed.Unit, placed.Segment)
		return false, s.drainPaced(ctx, out)
	}
	if s.paced == nil {
		s.paced = map[api.TrackID][]pacedUnit{}
	}
	if len(s.paced[track]) == 0 && !slices.Contains(s.pacedOrder, track) {
		s.pacedOrder = append(s.pacedOrder, track)
	}
	s.paced[track] = append(s.paced[track], pacedUnit{unit: placed, at: at})
	return true, s.drainPaced(ctx, out)
}

// drainPaced releases every unit the clock has reached, on every track.
//
// Track by track in pacedOrder, so that what one scrape of the output looks like
// does not depend on Go's map iteration. Within a track, oldest first.
func (s *stage) drainPaced(ctx context.Context, out chan<- GridUnit) bool {
	for _, track := range s.pacedOrder {
		if !s.drainTrack(ctx, track, out) {
			return false
		}
	}
	return true
}

// drainTrack releases one track's queue from the front, stopping at the first
// unit that is neither due nor past the bound.
func (s *stage) drainTrack(ctx context.Context, track api.TrackID, out chan<- GridUnit) bool {
	for len(s.paced[track]) > 0 {
		head := s.paced[track][0]
		refuse := s.overLead(head.at)
		if !refuse && !head.at.Before(s.arrived) {
			// Not due. Everything behind it on this track waits too, because
			// insertion order is decode order — and only on this track.
			return true
		}
		s.paced[track][0] = pacedUnit{}
		s.paced[track] = s.paced[track][1:]
		if refuse {
			s.refusePaced(head.unit.Unit, head.unit.Segment)
			continue
		}
		if !s.deliver(ctx, head.unit, out) {
			s.unsent = append(s.unsent, head.unit.Unit)
			return false
		}
	}
	return true
}

// overLead reports whether a grid position leads the clock by more than MaxLead.
//
// This is the *plausibility* bound, and the quantity is the one MaxLead's own
// documentation names: how far ahead of the clock a position sits. It is not the
// queue's internal span, which is what it used to be — a difference between the
// newest and oldest positions waiting, which goes negative exactly when the
// oldest is the unit in the future, so the one state the bound existed to catch
// was the one state it could never fire on (#196). Head-versus-tail also has no
// defined sign once the queue stops being ordered by time, which per-track
// queues make explicit and B-frames made true all along.
//
// The clock is s.arrived, the newest arrival this stage has seen on any track,
// which is the only reading of the wall clock this package is allowed (see
// arrived). Before any unit has arrived there is no clock and so no judgement to
// make: without that guard a zero s.arrived would put every position decades
// ahead and refuse the entire stream.
func (s *stage) overLead(at time.Time) bool {
	if s.arrived.IsZero() {
		return false
	}
	return at.Sub(s.arrived) > s.options.maxLead()
}

// pacedFull reports whether a track's queue is at the bound on what it may hold.
//
// This is the *memory* bound, and it is a separate obligation from overLead's
// rather than a second spelling of it: ING-12 forbids hostile input from
// amplifying memory, and a duration bounds staleness, not quantity. See
// defaultMaxPaced for why the quantity is counted in units.
func (s *stage) pacedFull(track api.TrackID) bool {
	return len(s.paced[track]) >= s.options.maxPaced()
}

// refusePaced drops one unit the pacer will not carry and counts it.
//
// The SLI is the plausibility clamp's, for the reason refuse gives for reusing
// it: what is being reported is a unit whose timestamp does not agree with when
// it arrived, which is exactly what a position more than MaxLead ahead of the
// clock is — the same fact the clamp judges at 60 s, judged here at the tighter
// bound a paced stage can afford because it has the stage's clock and not only
// the unit's own arrival.
//
// Counted rather than absorbed, because anomalous is where a mis-dated unit is
// meant to be caught and a refusal here therefore means something upstream let
// one through. An uncounted refusal answers for nothing (#191, #194) — and this
// one in particular went uncounted through two whole investigations (#184, #196).
func (s *stage) refusePaced(unit api.MediaUnit, segment int64) {
	if s.options.Report != nil {
		s.options.Report.PTSImplausible(unit.TrackID, segment)
	}
	s.drop(unit)
}

// discardPaced empties the queue and returns what it held, for the caller to
// drop: a re-anchor discards it and counts it on ReanchorEdge (#645), and a
// stream's end or a stop counts it on StageEdge (abandon, #658).
//
// It is the answer to a question with no other answer: the units are mapped by an
// anchor this stage has just abandoned, onto positions at or above the boundary
// its Interval closed at, and the clock never reached them so nothing published
// them. There is no Interval left that could place them — the closed one ends at
// that boundary and the new one begins there — which is the same rule place
// applies below an Interval's own start, from the other side.
//
// Counted at a re-anchor, on ReanchorEdge, because it is content a viewer
// never sees (#645); and dropped through drop either way, because the sets it
// carried are what a Configuration is described from, so those go on to the
// next unit of the track.
// Every track's queue, in pacedOrder for the same reason drainPaced uses it: the
// sets handed on are per track, but which of two tracks' sets is recorded first
// should not be a coin flip. pacedOrder itself is kept — it is the tracks this
// stage paces, not the tracks it is pacing right now, and the queues it names
// are all empty afterwards.
func (s *stage) discardPaced() []api.MediaUnit {
	var discarded []api.MediaUnit
	for _, track := range s.pacedOrder {
		for _, waiting := range s.paced[track] {
			discarded = append(discarded, waiting.unit.Unit)
		}
		delete(s.paced, track)
	}
	return discarded
}

// deliver is the send itself, and the one place this stage writes to its output.
func (s *stage) deliver(ctx context.Context, placed GridUnit, out chan<- GridUnit) bool {
	select {
	case <-ctx.Done():
		return false
	case out <- placed:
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
// record to be complete.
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
// counted on StageEdge (#658): it is media, and it never reaches a viewer.
func (s *stage) flush(ctx context.Context, out chan<- GridUnit) {
	for _, track := range s.heldTracks() {
		if !s.release(ctx, s.take(track), noBoundary, out) {
			s.abandon()
			return
		}
	}
	s.abandon()
}

// abandon counts everything the stage still holds when it stops without being
// able to emit it, on StageEdge (#658): what a failed send left in flight
// (unsent), the units held before the first anchor (held), every track's
// evidence run (suspect), and the pacer's queue. It is
// a stream's end after flush released what it could, and a stop by context,
// where nothing can be emitted at all: the supervisor cancelling a channel's
// pipeline at a stop, a reload that rebuilds it, or a node's shutdown.
func (s *stage) abandon() {
	left := append(s.unsent, s.held...)
	s.unsent, s.held = nil, nil
	for _, track := range s.heldTracks() {
		left = append(left, s.take(track)...)
	}
	left = append(left, s.discardPaced()...)
	s.discardOn(StageEdge, left...)
}
