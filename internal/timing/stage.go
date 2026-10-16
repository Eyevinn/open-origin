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
	// #727). The unit is dropped rather than packaged, which is what keeps a
	// single corrupted timestamp from becoming the store's high-water mark for
	// the life of the Configuration.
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

	// AVDrift reports the absolute distance between the latest audio and video
	// presentation instants placed by this stage.
	AVDrift(drift time.Duration)

	// Dropped reports n units lost on an edge of the pipeline. This stage
	// reports on two: ReanchorEdge, media a re-anchor left with no Interval to
	// place it in (#645), and StageEdge, what it discards outside one — the
	// pacer's tail at a stream's end and what a channel's first anchor leaves
	// behind (#658). Each is counted on the track the units belonged to (#768).
	DroppedOn(edge string, track api.TrackID, n int)
}

// ReanchorEdge is the fluxpackr_dropped_units_total edge this stage counts a
// re-anchor's discards on (#645): the media the pacer was still holding ahead
// of the clock for the abandoned anchor, the units of the anchoring run ahead
// of its IDR, a closed Interval's tail arriving after the new anchor, and
// media mapping below the new anchor's boundary. Every kind of re-anchor
// counts here — an encoder restart, a frame-rate change and a track's own
// re-map (#233) — and nothing else does: the units the very first anchor leaves behind are a
// channel starting, not a re-anchor, and are counted on StageEdge (#658).
//
// internal/monitor names it in its edge vocabulary from here, so the string
// is spelled once.
const ReanchorEdge = "timing-reanchor"

// ReanchorCause is why a re-anchor opened its Interval, as far as this stage
// can tell at the boundary (#759): the verdict that opened it, not whatever
// else the stage knew about the run. It labels fluxpackr_reanchors_total, so a
// rule can read one cause apart from the rest: a session rebinding over and
// over is a broken path, where one encoder restart is a fact of life.
type ReanchorCause string

const (
	// CauseRebind is a run a session that followed a lost one opened (#471,
	// holdingTorn) on the timeline the lost one was on: its first unit steps
	// from the last unit placed by no more than the drift tolerance. A torn
	// session whose encoder began a timeline of its own is CauseTimeline.
	CauseRebind ReanchorCause = "rebind"

	// CauseTimeline is every other corroborated break: an encoder restart,
	// whichever way its timestamps begin again (#269's replay included) and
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

	// Cause is why the boundary opened (ReanchorCause), set only with
	// Boundary: the sink counts the re-anchor under it (#759).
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

	// Clock is the wall clock a paced stage releases its queue by once a
	// session's arrivals stop (#889). While units arrive, their ArrivalTS is the
	// clock (see arrived); after lostAfter with none, the newest arrival has
	// stopped reading anything, and a queue left to it would wait for the next
	// session's arrivals, which come after the fill has written the positions
	// it names. Nil leaves a paced stage on arrivals alone.
	Clock Scheduler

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
// tracks, rates, cadences, suspect, lastPlaced, lastAgreed, carried. The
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
	// It follows the leg that is placing (#655): every re-anchor moves it to the
	// track whose IDR the new anchor was taken from, and a track that has placed
	// nothing for the deadline grace hands it on (followClock).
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

	// unitStep is, per track, the last forward step inside the drift tolerance
	// between two units it placed: its own frame duration on the source clock,
	// which sizes its evidence buffer (suspectBound).
	unitStep map[api.TrackID]int64

	// placedDTS is, per track, the decode times of the units it placed last, as
	// many as its evidence buffer holds (suspectBound): what tells a unit
	// re-delivered from behind from a corrupt one (duplicates).
	placedDTS map[api.TrackID][]int64

	// lastPlaced is, per track, the source timestamp of the most recent unit this
	// stage emitted. It is what a new unit's step is measured against, which is
	// how a break in the source's timeline is told apart from a feed that is
	// merely early or late — see anomalous.
	lastPlaced map[api.TrackID]int64

	// openings is, per video track, the last two positions it placed units
	// in and what opened each (misplaced, #1073, #1077). A re-anchor clears it.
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
	// from where the Interval sits rather than from zero (#233). A baseline
	// that tracked the latest reading would move with a drifting clock and the
	// forward arm would never fire at all.
	intervalDrift map[api.TrackID]int64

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
	carried pendingSets

	// owed holds, per track, the parameter sets of a unit refused before the
	// grid (forward) until the next unit of its track is held, or, if none is
	// by then, until replay has placed every unit held before it.
	owed pendingSets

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

	// segment is one segment on the source clock for the grid in force
	// (segmentTicks), so a check per unit does not recompute it.
	segment segmentOnSource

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

// boundaryKind is what a released run's first emitted unit opens — nothing, a
// new Interval under the open Configuration, or a new Configuration — and, for
// a boundary, why (ReanchorCause, #759).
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
	// outlier screenHeld dropped (#822). The units either side of a dropped
	// one are a frame apart more than their neighbours, which no equal-step run
	// corroborates, so the run is judged on what follows it.
	from int

	// misplaced records that the run is one IDR misplaced re-anchors on
	// (#1073, #1077): its timeline continues, so breakAnchor sets nothing aside.
	misplaced bool
}

// opening is one position a video track placed units in: which, whether its
// first unit was a sync sample, whether it has placed an IDR, and, when its
// first unit is not a sync sample and came more than a frame and a half after
// the track's last, by how much more than a frame (gap), and the frame step
// before it, which the gap itself overwrites in unitStep; and its first
// unit's PTS (pts), where a sync opener sits against the anchor's lattice,
// and its arrival, since when a sibling's placing counts (misplaced).
type opening struct {
	segment         int64
	sync, idr       bool
	gap, frame, pts int64
	arrival         time.Time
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
	if s.heldImplausible(unit) {
		// Before it can be taken as the anchoring IDR: SnapToGrid pins the
		// Interval on that IDR's PTS, and one corrupt by a segment or more
		// put the whole Interval that far off (#727). The units held before
		// it are placed first, so its parameter sets wait for the next unit
		// of its track held after it (owed), as dropHeld hands them on (#945).
		s.owed.keep(unit)
		unit.ParamSets = nil
		s.refusePaced(unit, 0)
		return true
	}
	s.owed.give(&unit)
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
	// A refused unit no later unit of its track was held after: every unit
	// before it is placed now, so its sets go to the track's next one (owed).
	for track, sets := range s.owed {
		s.drop(api.MediaUnit{TrackID: track, ParamSets: sets})
	}
	s.owed = nil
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
	if s.offsetImplausible(unit) {
		s.implausible(unit, trackGrid)
		return true
	}
	if s.anomalous(unit, trackGrid) {
		return s.hold(ctx, unit, out)
	}

	// A unit that continues its track's own timeline is the evidence that
	// whatever that track was holding never became a shift: ADR-0008 conceals a
	// lone anomaly rather than opening a boundary for it.
	if !s.releaseConcealed(ctx, unit.TrackID, &unit, out) {
		return false
	}
	s.followClock(unit)
	if s.misplaced(unit, trackGrid) {
		return s.realign(ctx, unit, out)
	}
	_, alive := s.place(ctx, unit, noBoundary, out)
	return alive
}

// misplaced reports whether a video IDR the anchor in force places is off
// the boundary its cadence should open (#1073, #1077, the user's decisions of
// 2026-10-15): the first IDR of a position that opened on a non-sync unit,
// after a position that opened on a sync one, and off the anchor's GOP
// lattice. That is a run whose IDRs the anchor no longer lands on boundaries:
// a step concealed inside the drift tolerance that is not a whole number of
// GOPs, or an encoder restarted on the wall clock after an outage. Left on
// the anchor, every later position opens on the previous GOP's last frames,
// which the packager drops whole (loseHead), for as long as the run lasts.
//
// Each clause keeps a cause that is not this out. A scene-cut IDR sits
// mid-position too, but its position opened on the cadence's IDR, on the
// boundary. A lost head IDR opens its position on a non-sync unit, and the
// position holds no other IDR or, at a GOP shorter than d, one still on the
// lattice: frames that never came move no IDR. A position after one that
// already opened off a sync unit is a run this rule has had its one IDR for
// (a cadence that stopped dividing d, say), not a new one. A step of a whole
// number of GOPs, and a 33-bit wrap (unwrap), leave every IDR on a boundary.
//
// A position whose first unit came a gap after the track's last is either a
// lost head IDR or a step that landed on the position's first frame. Frames
// that never came move no IDR, so a lost head IDR's position holds the
// cadence's IDRs on the lattice, and any other IDR in it is a scene cut: re-
// anchored on one, the cadence's IDRs then missed the new boundaries and
// re-anchored again (review B4 on #1079). A step moves every timestamp after
// it by the gap, so the cadence's IDR sits the gap past the lattice. That is
// the test: the first IDR re-anchors only if moving it back by the gap puts
// it on the lattice. A lost head IDR's position that holds neither leaves the
// next position to decide, which a step later in it then opens off a sync
// unit. A transport's loss flag changes none of this: the timestamps decide,
// flagged or not (#1062).
//
// Neither tolerance applies to an IDR exactly one locked cadence after the
// track's last, off the lattice: that one sat as far off it, so the run
// stepped (#1097). A backward step of less than a frame puts each IDR in the
// tail of the position before its boundary, and the next opens on the frame
// after it. Under half a frame the lattice's rounding read every such IDR as
// on it, and above half the step's own short interval, the smallest in the
// window noteOpening reads the frame from, read the opener as a lost head
// IDR's gap until it left the window: every later position was lost, or six
// were. Frames that never came move no IDR. Jitter at tick resolution moves
// each IDR on its own, so the step between two never equals the cadence. On
// a millisecond clock (the RTMP doors) two IDRs in a row often share an
// offset, and this re-anchors on them. The gate above lets that happen only on
// a position the anchor has already lost, and measured, it loses fewer
// positions than leaving the anchor in place did (review of #1101).
//
// And ADR-0012's blast radius, as canBreakAnchor states it, with two
// differences. The run began by the time this leg's position opened, off its
// boundary, so a sibling counts if it placed a unit since that opener arrived,
// not since this IDR did: the IDR is judged as it arrives, and a sibling whose
// units of the same instant come after it, or are stamped a millisecond
// before, had not yet placed one, so a leg stepping alone re-anchored the
// channel (#1100). And such a sibling vetoes it only while its own position
// opened on an IDR on the anchor's lattice, to within half this leg's frame.
// A ladder's legs step together, and a sibling whose position opened off a
// sync unit is misplaced the same way, not agreeing with the anchor. So is a
// sibling at a lower frame rate whose IDR still heads its position, late by
// less than its own frame but more than half of this leg's (#1086: 25 and 50
// fps legs stepping 30 ms).
func (s *stage) misplaced(unit api.MediaUnit, trackGrid TrackGrid) bool {
	opened := s.openings[unit.TrackID]
	frame := s.unitStep[unit.TrackID]
	gop := Rescale(s.gopOf(unit.TrackID), s.options.Timescale, s.options.SourceTimescale)
	if !unit.RandomAccess || opened == nil || opened.count < 2 || s.options.InheritedTimeline ||
		unit.ArrivalTS.IsZero() || frame <= 0 || gop <= 0 {
		return false
	}
	anchor := s.anchorFor(unit.TrackID)
	segment := trackGrid.Segment(anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale))
	if segment != opened.current.segment || opened.current.idr ||
		!opened.previous.sync && opened.previous.gap == 0 {
		return false
	}
	if opened.current.gap != 0 {
		frame = opened.current.frame
	}
	onLattice := func(pts, gop int64) bool {
		r := pts % gop
		return 2*min(magnitude(r), gop-magnitude(r)) <= frame
	}
	cadence := s.cadences[unit.TrackID]
	repeats := (unit.PTS-anchor.PTS)%gop != 0 && cadence.step > 0 &&
		Rescale(cadence.step, s.options.SourceTimescale, s.options.Timescale) == cadence.gop
	if !repeats && (onLattice(unit.PTS-anchor.PTS, gop) ||
		opened.current.gap != 0 && !onLattice(unit.PTS-anchor.PTS-opened.current.gap, gop)) {
		return false
	}
	for id, declared := range s.options.Tracks {
		if !declared.Video || id == unit.TrackID {
			continue
		}
		agreed, ever := s.lastAgreed[id]
		if !ever || agreed.Before(opened.current.arrival) {
			continue
		}
		sibling := s.openings[id]
		if sibling == nil {
			return false
		}
		siblingGOP := Rescale(s.gopOf(id), s.options.Timescale, s.options.SourceTimescale)
		if sibling.current.sync && (siblingGOP <= 0 || onLattice(sibling.current.pts-s.anchorFor(id).PTS, siblingGOP)) {
			return false
		}
	}
	return true
}

// realign re-anchors the channel on an IDR misplaced found, which opens the
// new Interval. Its timeline continues, so nothing is set aside as the closed
// Interval's tail. The IDR's own position is the cost: its first units reached
// the packager on the old anchor, off a sync sample, so the packager has
// already given that position up, and the IDR is dropped with it. Every later
// position opens on its IDR again. When no anchor can be snapped from it, it
// is placed as before.
func (s *stage) realign(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) bool {
	if s.suspect == nil {
		s.suspect = map[api.TrackID]*suspicion{}
	}
	s.suspect[unit.TrackID] = &suspicion{held: []api.MediaUnit{unit}, misplaced: true}
	if s.reanchor(ctx, unit.TrackID, CauseTimeline, out) {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	s.take(unit.TrackID)
	_, alive := s.place(ctx, unit, noBoundary, out)
	return alive
}

// noteOpening records a video unit placed in segment against its track's
// openings (misplaced). It runs before placedOn, so the track's last placed
// decode time and frame step are still the ones before this unit.
func (s *stage) noteOpening(unit api.MediaUnit, segment int64) {
	if !s.options.Tracks[unit.TrackID].Video {
		return
	}
	if s.openings == nil {
		s.openings = map[api.TrackID]*openings{}
	}
	opened, known := s.openings[unit.TrackID]
	if !known {
		opened = &openings{}
		s.openings[unit.TrackID] = opened
	}
	switch {
	case opened.count == 0 || segment > opened.current.segment:
		last, placed := s.lastPlaced[unit.TrackID]
		// The frame step is the smallest in the track's recent window, not
		// unitStep: a frame lost just before the opener widens the last step,
		// and read as the frame it hid a lost head IDR's gap (review B6 on
		// #1079: f298 and f300 lost read a gap of 0).
		var frame int64
		for i := 1; i < len(s.placedDTS[unit.TrackID]); i++ {
			if step := s.placedDTS[unit.TrackID][i] - s.placedDTS[unit.TrackID][i-1]; step > 0 && (frame == 0 || step < frame) {
				frame = step
			}
		}
		opened.previous = opened.current
		opened.current = opening{segment: segment, sync: unit.RandomAccess, idr: unit.RandomAccess, pts: unit.PTS, arrival: unit.ArrivalTS}
		if gap := unit.DTS - last - frame; !unit.RandomAccess && placed && frame > 0 && 2*gap > frame {
			opened.current.gap, opened.current.frame = gap, frame
		}
		opened.count++
	case segment == opened.current.segment && unit.RandomAccess:
		opened.current.idr = true
	}
}

// offsetImplausible reports whether a unit's two timestamps disagree about it
// by a whole segment or more, either way (#727): no encoder reorders a picture
// by a segment. That is a corrupt timestamp, and the PTS is the one to
// distrust: the step arm reads DTS, so a flipped PTS over an intact DTS reads
// as a continuation, and below the 60 s plausibility clamp it was placed
// positions off, holding its track in the pacer behind it when it landed ahead
// (stage.go's drainTrack).
//
// Symmetric, on every timeline this stage authors (bound amended from [0, d)
// to (−d, d), user 2026-10-07): MPEG-TS forbids PTS < DTS, but CMAF-Ingest's
// trun v1 and eRTMP's signed CompositionTime carry it legally for a reordered
// picture, and the stage does not know the door. A backward flip by less than
// a segment is placed up to one position off, the accepted edge.
//
// Judged before anomalous, so the unit neither becomes a step baseline nor
// reaches the pacer. A unit with one timestamp has PTS equal to DTS (the demux
// and the ADTS framer copy it), so this never reads it; releaseConcealed is
// that shape's check. Never on an inherited timeline, where the timestamps are
// the encoder's own position (ING-14) and the door judges them.
func (s *stage) offsetImplausible(unit api.MediaUnit) bool {
	if s.options.InheritedTimeline {
		return false
	}
	bound, known := s.segmentTicks()
	return known && magnitude(unit.PTS-unit.DTS) >= bound
}

// heldImplausible is offsetImplausible for a unit held before the grid is
// built, on the declared segment duration, which is the grid's.
func (s *stage) heldImplausible(unit api.MediaUnit) bool {
	if s.options.InheritedTimeline {
		return false
	}
	bound := Rescale(s.options.SegmentDuration, s.options.Timescale, s.options.SourceTimescale)
	return bound > 0 && magnitude(unit.PTS-unit.DTS) >= bound
}

// segmentTicks is one segment on the source clock, computed once per grid.
func (s *stage) segmentTicks() (int64, bool) {
	if s.segment.ok && s.segment.config == s.grid.Config() {
		return s.segment.ticks, true
	}
	ticks, err := TrackSegmentDuration(s.grid.Config(), s.options.SourceTimescale)
	if err != nil {
		return 0, false
	}
	s.segment = segmentOnSource{config: s.grid.Config(), ticks: ticks, ok: true}
	return ticks, true
}

// releaseConcealed releases a track's held run on the anchor in force with no
// boundary, ADR-0008's concealment, refusing its lone timestamp outliers in
// place as it goes (#727). Every concealing release takes this path or
// releaseScreened under it: a unit continuing its track (send), a run that did
// not corroborate (Concealed, Absorbed), one that outgrew the evidence buffer
// undecided. So does every re-anchor's release (release, #820), and a held
// run drops one as soon as the unit after it shows it (screenHeld).
//
// On a feed with one timestamp per unit a corrupt timestamp moves PTS and DTS
// together, so offsetImplausible cannot see it. Its step leaves the timeline,
// anomalous holds it, and a concealing release placed it onto the anchor it
// had just failed, positions off and below the clamp. A held unit whose own
// step from the last unit placed is outside DriftTolerance is off the timeline
// the units either side of it agree on: that is a corrupt timestamp, and
// dropping it is the only answer TIME-8 leaves, since repairing it from its
// neighbours would be re-stamping it. It is dropped where it stands in decode
// order, so parameter sets it carried go to the next unit emitted after it
// (drop, carry) and never to one before it. A continuing unit that itself
// steps from the last unit placed by more than the tolerance (the end of a
// long concealed run) vouches for nothing, and the run is released whole.
//
// A unit held for any other reason has its own step inside the tolerance and
// is released as before: a late arrival with its timeline intact (a receiver
// catching up after a stall), a continuity break on a burst-delivered feed, a
// duplicate of the unit before it. So is a stretch whose own steps continue
// one another (inStretch), wherever it sits against the last unit placed: a
// forward run that did not corroborate (a frame rate that changed, a second gap
// inside the debounce) is media, and so is a stretch re-delivered from behind
// (a relay or an SRT reconnect sending again what it sent). And so is a single
// unit on a decode time its track has already placed (duplicates): an honest
// duplicate, refused one layer down by the packager's settled-position guard
// as before. Only a unit continuous with neither neighbour, and on no decode
// time placed, is a lone outlier. None of it reads arrival, so no
// receiver's stamping pattern reaches it. Never on an inherited timeline.
//
// flush releases what the stage holds at the input's end through here too.
func (s *stage) releaseConcealed(
	ctx context.Context, track api.TrackID, continuing *api.MediaUnit, out chan<- GridUnit,
) bool {
	run := s.take(track)
	if len(run) == 0 {
		return true
	}
	judge := true
	if continuing != nil {
		judge = continues(s.lastPlaced[track], continuing.DTS, s.stepTolerance())
	}
	return s.releaseScreened(ctx, track, run, judge, noBoundary, out)
}

// releaseScreened places a track's held run, stamping opens on the first
// unit that actually reaches the output (release), and refusing its lone
// timestamp outliers in place (releaseConcealed's rule) where judge holds and
// there is a unit before it to judge it from: the last unit its track placed,
// or, on a track that has placed none (a re-anchor forgets every track's), the
// run's unit before it that was not refused here (#820).
func (s *stage) releaseScreened(
	ctx context.Context, track api.TrackID, run []api.MediaUnit, judge bool, opens boundaryKind,
	out chan<- GridUnit,
) bool {
	tolerance := s.stepTolerance()
	judge = judge && !s.options.InheritedTimeline
	trackGrid := s.tracks[track]
	var last int64
	known := false
	for i, unit := range run {
		if placed, ok := s.lastPlaced[track]; ok {
			last, known = placed, true
		}
		if judge && known && s.outlier(run, i, last, tolerance) {
			s.implausible(unit, trackGrid)
			continue
		}
		emitted, alive := s.place(ctx, unit, opens, out)
		if !alive {
			s.unsent = append(s.unsent, run[i+1:]...)
			return false
		}
		if emitted {
			opens = noBoundary
		}
		if _, ok := s.lastPlaced[track]; !ok {
			last, known = unit.DTS, true
		}
	}
	return true
}

// outlier reports whether held unit i is a lone timestamp outlier, its
// track's last unit before it at last: a step from it outside the tolerance,
// continuous with neither neighbour in its run (inStretch), and on no decode
// time its track has placed (duplicates).
func (s *stage) outlier(run []api.MediaUnit, i int, last, tolerance int64) bool {
	unit := run[i]
	return magnitude(unit.DTS-last) > tolerance && !inStretch(run, i, tolerance) && !s.duplicates(unit.TrackID, unit, last)
}

// inStretch reports whether held unit i continues a neighbour in its run, or
// is continued by one: a step forward inside the tolerance either side. A
// stretch whose own steps are continuous is media, whether it runs on from
// the last unit placed or not (a frame-rate change, a second gap inside the
// debounce, a replay re-delivered from behind); a unit continuous with
// neither neighbour is a lone outlier.
func inStretch(run []api.MediaUnit, i int, tolerance int64) bool {
	return (i > 0 && continues(run[i-1].DTS, run[i].DTS, tolerance)) ||
		(i+1 < len(run) && continues(run[i].DTS, run[i+1].DTS, tolerance))
}

// continues reports whether a unit decoding at to continues a timeline whose
// last unit decoded at from: a step forward and no more than tolerance ticks.
// It is the one statement of that rule; a check that admits a zero or a
// backward step, or bounds only one side, is a different rule and says so.
func continues(from, to, tolerance int64) bool {
	step := to - from
	return step > 0 && step <= tolerance
}

// stepTolerance is the drift tolerance in source ticks, the bound a step
// between two units of one track is measured against.
func (s *stage) stepTolerance() int64 {
	return TicksIn(s.options.driftTolerance(), s.options.SourceTimescale)
}

// duplicates reports whether a held unit behind the last one placed carries a
// decode time its track has already placed (placedDTS): a unit re-delivered,
// which the packager's settled-position guard refuses one layer down. Read off
// the placed units themselves, not a whole number of frame steps back, which a
// timeline whose frame duration is no whole number of ticks (59.94 fps at
// 90 kHz, a timeline stamped in milliseconds) never lands on.
func (s *stage) duplicates(track api.TrackID, unit api.MediaUnit, last int64) bool {
	return unit.DTS < last && slices.Contains(s.placedDTS[track], unit.DTS)
}

// implausible counts a unit whose own timestamps this stage refuses on
// fluxpackr_pts_implausible_total and drops it (refusePaced), at the segment
// its PTS names.
func (s *stage) implausible(unit api.MediaUnit, trackGrid TrackGrid) {
	anchor := s.anchorFor(unit.TrackID)
	s.refusePaced(unit, trackGrid.Segment(anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale)))
}

// followClock hands the channel's anchoring track (anchorTrack) to this
// unit's track when the track it names has placed nothing for the deadline
// grace (#655), so frame-rate detection (observeRate) is not left reading a
// lost leg for the rest of the channel's life. The track it goes to is the
// first video track in name order that is placing itself, so which of two
// legs takes it is not a coin flip.
//
// Lost means silent for the deadline grace, DeadlineGraceSegments segments:
// the horizon at which the packager stops waiting for a position, so a leg
// silent that long is one whose positions are already being given up on. Not
// one segment (maxArrivalGap): a receiver that stamps whole fragments leaves
// a delivering leg silent for up to a fragment between them, a fragment can
// be as long as a segment, and with a little jitter on top two co-clocked
// legs, both delivering, traded the track 145 times an hour.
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
		if placing(id) {
			s.anchorTrack = id
			return
		}
	}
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
// The signalled source alone, which no loss raises, substitutes for the drift
// too when its step is not one frame (signalled, #1062).
//
// A steady clock skew never moves the step at any magnitude — what is skewed
// is when the datagrams arrive and not what the timestamps say — so the two
// halves together never both fire for it and its drift merely grows. That is
// accepted and not corrected (ADR-0008's 2026-10-12 addendum): a fast clock's
// lead grows until the pacer refuses units at MaxLead and, after half a segment
// of refusals, the stage re-anchors and skips the ~30 s it held (#1045), and a
// slow clock's lateness until positions pass the packager's deadline grace.
//
// And a track with *nothing placed* has no step to read, which is the second case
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
	// units pass the old timeline's last timestamp and step forward again;
	// a video run that opened on a GOP start is not, and stays held while each
	// unit is its next frame (holdingRestart, #755). A lone backward unit — a
	// jitter, a duplicate — is held for one unit and released by the next one
	// that continues the track.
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
	//
	// A break the encoder signalled is not judged on the anchor at all when its
	// step is not one frame (signalled, #1062): it is the source's own word that
	// its timeline moved, so a step inside the tolerance, which this arm and the
	// anchor's margin both absorb, re-anchors rather than being placed up to d/2
	// off.
	torn := unit.Discontinuity || s.holdingTorn(unit.TrackID)
	signalled := s.signalled(unit)
	if comparable && !torn && !replayed && !signalled && step <= s.stepTolerance() {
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
	// ahead of its arrival a unit gets the tolerance and no segment with it. A
	// steady skew never reaches it: the step arm above returns first, its steps
	// being exactly one frame duration.
	drift, judgeable := s.drift(unit, trackGrid)
	if !judgeable {
		return false
	}
	if backward || replayed && s.holdingRestart(unit) || signalled {
		return true
	}
	margin := trackGrid.SegmentDuration + TicksIn(tolerance, trackGrid.Timescale)
	if forward := drift - s.intervalDrift[unit.TrackID]; forward > 0 {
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
	// step: late arrival alone moves drift and not the step.
	stepped := comparable && (step > s.stepTolerance() || replayed)
	if settled, known := s.intervalDrift[unit.TrackID]; known && stepped &&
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

// holdingRestart reports whether the replay a video track is holding opened
// on a GOP start and this unit is its next frame: an encoder begun again
// (#755). Such a run stays held past the old timeline's last timestamp, so
// classify decides it on Debounce units as it decides any other run. Released
// on the anchor once a unit stepped forward, a restart fewer frames behind
// what was placed than Debounce was placed on the anchor it abandoned (ffmpeg
// 9, three frames): its IDR behind media already placed, its GOPs off the old
// boundaries, and the positions after it missing.
//
// The next frame, within half a frame (unitStep), and not any step inside the
// drift tolerance: a lone backward unit, an IDR delivered again or a corrupt
// timestamp, is followed by the old timeline's next unit, which steps from it
// by two frames or more, and releases it as before (TestARepeatedIDRIsNotARestart).
func (s *stage) holdingRestart(unit api.MediaUnit) bool {
	tail, holding := s.heldTail(unit.TrackID)
	frame := s.unitStep[unit.TrackID]
	head, _ := s.heldHead(unit.TrackID)
	step := unit.DTS - tail.DTS
	return holding && head.RandomAccess && s.options.Tracks[unit.TrackID].Video &&
		frame > 0 && step > 0 && 2*step <= 3*frame
}

// signalled reports whether a unit opens, or is the next frame of, a run its
// encoder signalled a break at (api.MediaUnit.SignalledDiscontinuity) whose
// step from the track's last placed unit is not one frame (#1062). Such a run
// stays held past the step arm, as holdingRestart's does, so classify decides
// it on Debounce units and a corroborated one re-anchors through breakAnchor at
// any step. A signalled unit that is the next frame is concealed as any flagged
// unit is, and a break the demuxer only detected never reaches this: on loss
// alone a small step would re-anchor on every lost datagram.
//
// One frame is a step within half of the track's own previous placed step
// either way (unitStep), read off the feed rather than a rate, so a fractional
// rate's steps, 1501 and 1502 ticks at 59.94 fps, are each one frame. A track
// with no step yet has no frame to compare with, and is judged as before.
func (s *stage) signalled(unit api.MediaUnit) bool {
	last, placed := s.lastPlaced[unit.TrackID]
	frame := s.unitStep[unit.TrackID]
	if !placed || frame <= 0 {
		return false
	}
	oneFrame := func(step int64) bool { return 2*magnitude(step-frame) <= frame }
	if head, holding := s.heldHead(unit.TrackID); holding && head.SignalledDiscontinuity {
		tail, _ := s.heldTail(unit.TrackID)
		return !oneFrame(head.DTS-last) && oneFrame(unit.DTS-tail.DTS)
	}
	return unit.SignalledDiscontinuity && !oneFrame(unit.DTS-last)
}

// holdingSplice reports whether the run a track is holding opens on a splice its
// encoder signalled inside the step tolerance: the head carries
// SignalledDiscontinuity and steps forward from the track's last placed unit by
// no more than the tolerance, so its timeline continues, a step on.
func (s *stage) holdingSplice(track api.TrackID) bool {
	head, holding := s.heldHead(track)
	last, placed := s.lastPlaced[track]
	return holding && placed && head.SignalledDiscontinuity && continues(last, head.DTS, s.stepTolerance())
}

// spliceConcealed reports whether a signalled splice this track holds, which
// may not break the anchor (canBreakAnchor), is concealed as it was before
// #1062 rather than refused: no other video track holds a signalled run that
// could break it and place this one on the new anchor. The shape is a ladder
// in one transport stream, where the indicator keeps its time-base meaning on
// the PCR PID's leg alone (ISO/IEC 13818-1) and the other legs, stepped as
// far, are concealed: refused, the flagged leg lost its whole evidence buffer.
// Since #1073 that shape re-anchors on its siblings' misplaced IDRs whether or
// not this conceals. The shape that still needs it is a rung on its own
// transport stream stepping alone, its siblings on the anchor's timeline
// (ADR-0012's multi-input ladder): concealment is all that keeps its units
// (TestASignalledSpliceOnOneLegAloneIsConcealed).
//
// Decided once the run holds an IDR and not at its verdict: breakAnchor cannot
// act on a run without one, and a sibling's flag that lands later than Debounce
// frames but before that IDR can still break the anchor for every leg (lead,
// 2026-10-15). Concealed, the splice costs every later position at the output
// until something re-anchors (#1073), so it is the last answer, not the first.
func (s *stage) spliceConcealed(track api.TrackID) bool {
	run, holding := s.suspect[track]
	if !s.holdingSplice(track) || !holding ||
		!slices.ContainsFunc(run.held, func(unit api.MediaUnit) bool { return unit.RandomAccess }) {
		return false
	}
	for id := range s.suspect {
		head, _ := s.heldHead(id)
		if id != track && s.options.Tracks[id].Video && head.SignalledDiscontinuity && s.canBreakAnchor(id) {
			return false
		}
	}
	return true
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

// screenHeld drops a held run's lone timestamp outlier (#822) by the rule a
// release screens it on (outlier) once the unit after it shows it one, before
// classify reads the run, so a restart whose debounce window carries one
// corrupt timestamp still corroborates (classify stays a pure function of what
// is held, ADR-0008). The run's head stepped off the last unit placed, which
// is why it is held, so that unit vouches for nothing here: the head is judged
// from the unit after it once the unit after that continues it, and is never
// what judges that unit. Judged from the last placed, a restart's genuine first
// unit beside an outlier was dropped with it.
func (s *stage) screenHeld(run *suspicion) {
	n := len(run.held)
	if n < 3 || s.options.InheritedTimeline {
		return
	}
	tolerance := s.stepTolerance()
	switch i := n - 2; {
	case s.outlier(run.held, i, run.held[i-1].DTS, tolerance):
		s.dropHeld(run, i)
		run.from = i
	case i == 1 && inStretch(run.held, 1, tolerance) && s.outlier(run.held, 0, run.held[1].DTS, tolerance):
		s.dropHeld(run, 0)
	case lostBefore(run.held, i, tolerance, s.lockedRate().tolerance()):
		// Units lost in transit inside the debounce window leave one step of
		// whole frames, and classify's equal steps read the restart Concealed
		// onto the anchor it had left, past every deadline: 937 units late
		// on an audio-only restart (#914). Nothing is there to drop, so the
		// run is read from the unit after the loss, as from an outlier.
		run.from = i
	}
}

// lostBefore reports whether held unit i follows units lost in transit (#914):
// the step into it continues the run (inside the tolerance, as continuous
// reads one timeline) and is two or more whole steps of the one out of it, to
// a timestamp quantum a step, and the step before it, where the run has one,
// is the step out of it.
func lostBefore(run []api.MediaUnit, i int, tolerance, quantum int64) bool {
	if i < 1 || i+1 >= len(run) {
		return false
	}
	step, into := run[i+1].DTS-run[i].DTS, run[i].DTS-run[i-1].DTS
	if step <= 0 || into <= step || into > tolerance {
		return false
	}
	k := (into + step/2) / step
	if k < 2 || magnitude(into-k*step) > k*quantum {
		return false
	}
	return i < 2 || magnitude(run[i-1].DTS-run[i-2].DTS-step) <= quantum
}

// dropHeld counts held unit i as implausible and drops it from its run, its
// parameter sets going to the unit after it in decode order, as drop and carry
// hand them on.
func (s *stage) dropHeld(run *suspicion, i int) {
	dropped := run.held[i]
	handOn(dropped.ParamSets, &run.held[i+1])
	dropped.ParamSets = nil
	s.implausible(dropped, s.tracks[dropped.TrackID])
	run.held = slices.Delete(run.held, i, i+1)
}

// suspectBound is how many units one track's evidence buffer may hold
// (ING-12): MaxSuspect where the caller stated one, and otherwise as many as
// the track carries over two segments plus the debounce, and never fewer than
// defaultMaxSuspect.
//
// Two segments: room for a run held across a segment of arrivals and the GOP
// start after it, at most one more segment on a grid whose GOP divides it. A
// video track's rate is the grid's frame rate. Any other track's is read off
// its own placed units (unitStep), and is never taken above its timescale over
// 256 samples, the shortest audio frame a door carries (E-AC-3 with one block
// per syncframe), so the bound stays a bound however short a step a corrupt
// feed shows. Before it was derived, 256 units held 4.3 s of 60 fps video and
// 5.5 s of 48 kHz AAC, and at d = 6 s a held run's first seconds were refused
// (#804).
func (s *stage) suspectBound(track api.TrackID) int {
	if s.options.MaxSuspect > 0 || !s.built {
		return s.options.maxSuspect()
	}
	declared := s.options.Tracks[track]
	rate := float64(declared.Timescale) / 256
	if step, known := s.unitStep[track]; known && step > 0 {
		rate = min(rate, float64(s.options.SourceTimescale)/float64(step))
	}
	if declared.Video {
		fps := s.grid.Config().FrameRate
		if fps.Den <= 0 {
			return defaultMaxSuspect
		}
		rate = float64(fps.Num) / float64(fps.Den)
	}
	segments := 2 * ticksDuration(s.options.SegmentDuration, s.options.Timescale).Seconds()
	debounce := max(s.options.Classification.Debounce, 1)
	return max(defaultMaxSuspect, int(math.Ceil(rate*segments))+debounce)
}

// heldTail is the last unit of the run a track is holding.
func (s *stage) heldTail(track api.TrackID) (api.MediaUnit, bool) {
	run, holding := s.suspect[track]
	if !holding || len(run.held) == 0 {
		return api.MediaUnit{}, false
	}
	return run.held[len(run.held)-1], true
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
// A 33-bit rollover never reaches it: unwrap has already carried the unit
// past the wrap, so a wrap measures as the one-frame step it is and continues
// the Interval.
//
// The second result is false while a track has placed nothing.
func (s *stage) sourceStep(unit api.MediaUnit) (int64, bool) {
	previous, placed := s.lastPlaced[unit.TrackID]
	if !placed {
		return 0, false
	}
	return unit.DTS - previous, true
}

// unwrap carries a unit across its track's 33-bit rollovers (DEMUX-4, TIME-8),
// so the Anchor, which holds its anchored PTS absolutely, keeps placing it.
// Before #1061 a wrap re-anchored: one partial GOP, one Interval boundary and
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
// its siblings agree with (#1061). Only when every track has been away that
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
// own PTS and DTS. Only the 90 kHz clock wraps at 2^33, and an inherited
// timeline's tfdt is 64 bits, so neither another timescale nor that is touched.
func (s *stage) unwrap(unit api.MediaUnit) api.MediaUnit {
	if s.options.SourceTimescale != MPEG2TSTimescale || s.options.InheritedTimeline {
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

// placedOn records that a unit reached the output: the timeline its track now
// continues from, and — for a video track — that this track was still placing
// units on the anchor in force at that instant, which is what forbids another
// track from breaking it (see canBreakAnchor).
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
	s.latestPlaced, s.placedAny = unit.DTS, true
	if s.placedDTS == nil {
		s.placedDTS = map[api.TrackID][]int64{}
	}
	recent := append(s.placedDTS[unit.TrackID], unit.DTS)
	if over := len(recent) - s.suspectBound(unit.TrackID); over > 0 {
		recent = recent[over:]
	}
	s.placedDTS[unit.TrackID] = recent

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
	s.carried.keep(unit)
}

// discard drops units a re-anchor left with no Interval to place them in, and
// counts them on ReanchorEdge (#645).
func (s *stage) discard(units ...api.MediaUnit) {
	s.discardOn(ReanchorEdge, units...)
}

// discardOn drops units through drop and counts them on edge, each on its own
// track (#768): ReanchorEdge for a re-anchor's, StageEdge for the rest this
// stage discards on purpose (#658).
func (s *stage) discardOn(edge string, units ...api.MediaUnit) {
	counts := map[api.TrackID]int{}
	for _, unit := range units {
		s.drop(unit)
		counts[unit.TrackID]++
	}
	if s.options.Report != nil {
		for track, n := range counts {
			s.options.Report.DroppedOn(edge, track, n)
		}
	}
}

// carry hands whatever drop is holding for this track to a unit that is about to
// be emitted. A unit that already states its own epoch keeps it and retires the
// held one — a restated epoch is the encoder's own and the more recent of the
// two, so the older must not ride on the bare unit after it (#605).
func (s *stage) carry(unit api.MediaUnit) api.MediaUnit {
	s.carried.give(&unit)
	return unit
}

// handOn is the one rule for the parameter sets of a unit that will not be
// emitted: they go to a later unit of its track, which keeps its own if it
// states them (#605).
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
	if !holding {
		run = &suspicion{}
		s.suspect[unit.TrackID] = run
	}
	run.held = append(run.held, unit)
	s.screenHeld(run)

	evidence := run.held[min(run.from, len(run.held)):]
	verdict := classify(evidence, s.options.Classification, s.lockedRate())
	if n := len(evidence); (verdict == VerdictConcealed || verdict == VerdictAbsorbed) &&
		n > 2 && n <= s.options.Classification.Debounce && corroborated(evidence[:n-1], s.lockedRate().tolerance()) {
		// The newest unit made the run long enough to judge and is all that
		// breaks it, and only the unit after it shows whether it is a lone
		// outlier, which screenHeld then drops (#822).
		verdict = VerdictUndecided
	}
	cause := s.runCause(unit.TrackID)
	switch verdict {
	case VerdictConcealed:
		// The run's own steps do not corroborate each other, so it is not what a
		// real discontinuity looks like. Released against the anchor in force,
		// where the plausibility clamp refuses whichever units that anchor cannot
		// place at all — which is where a bitflipped PTS ends up — and the
		// lone outliers in it are refused on the way (releaseConcealed).
		return s.releaseConcealed(ctx, unit.TrackID, nil, out)
	case VerdictAbsorbed:
		// The same release, and the same reason as far as this stage is
		// concerned: the timing says no boundary. What is different is that the
		// run carries a parameter-set epoch the sink has still to judge, and
		// releasing is what carries it there — an inband epoch changes the init
		// or it does not, and this function is not what knows which
		// (internal/channel's describesTheSameInit).
		return s.releaseConcealed(ctx, unit.TrackID, nil, out)
	case VerdictReanchored, VerdictReconfigured:
		if !s.canBreakAnchor(unit.TrackID) {
			if s.spliceConcealed(unit.TrackID) {
				return s.releaseConcealed(ctx, unit.TrackID, nil, out)
			}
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
		if s.reanchor(ctx, unit.TrackID, cause, out) {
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
		if s.rerate(ctx, unit.TrackID, cause, out) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
	case VerdictUndecided:
	}

	if len(run.held) < s.suspectBound(unit.TrackID) {
		return true
	}
	// The run outgrew its bound (ING-12), and what that means depends on what it
	// had decided by then.
	if run.refused {
		s.refuse(s.take(unit.TrackID))
		return true
	}
	return s.releaseConcealed(ctx, unit.TrackID, nil, out)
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
func (s *stage) reanchor(ctx context.Context, track api.TrackID, cause ReanchorCause, out chan<- GridUnit) bool {
	return s.breakAnchor(ctx, track, s.grid, s.tracks, reanchorBoundary(cause), out)
}

// runCause is why a held run classify corroborated re-anchors (ReanchorCause):
// a rebind when a session that followed a lost one opened it and its first
// unit continues the timeline the lost one was on, a step from the last unit
// placed inside the drift tolerance (#471's shape); every other run began a
// timeline of its own. Read before breakAnchor drops the run with the anchor.
func (s *stage) runCause(track api.TrackID) ReanchorCause {
	if !s.holdingTorn(track) {
		return CauseTimeline
	}
	head, _ := s.heldHead(track)
	last, placed := s.lastPlaced[track]
	if placed && continues(last, head.DTS, s.stepTolerance()) {
		return CauseRebind
	}
	return CauseTimeline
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
	settled, anchored := s.settledDrift(track, trackGrid)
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
	// On a drifting clock a continuing unit reads that offset plus however far
	// the clock has run against arrival since, and so does the video of the
	// same instant, so the restored track sits that far from its video until
	// the next channel re-anchor (#653): 150 ms fifty minutes into an Interval
	// at +50 ppm. That is drift correction's cost, accepted with it (ADR-0008's
	// 2026-10-12 addendum).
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
	// abandoned numbering can never resolve, and an Interval offset is a
	// reading taken under the anchor it was measured on.
	delete(s.lastPlaced, track)
	delete(s.intervalDrift, track)
	s.reanchored = true

	s.noteRemap(track, first.ArrivalTS, ticksDuration(shift, trackGrid.Timescale))

	return s.release(ctx, track, s.take(track), noBoundary, out)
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
func (s *stage) settledDrift(track api.TrackID, trackGrid TrackGrid) (int64, bool) {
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
	return Rescale(settled, s.tracks[from].Timescale, trackGrid.Timescale), true
}

// maxTrackAnchorAVSkew is how far a per-track anchor may leave a track from the
// offset this Interval established for it, once it has been applied.
//
// It is a residue bound and not a policy: reanchorTrack computes the override
// so that the track's drift *becomes* that offset again, so the only thing that
// can survive is the rounding of one integer rescale between two timescales. Twenty milliseconds is two orders of magnitude inside what an
// audio track's own frame quantum already costs alignment on this grid (a
// 1024-sample AAC frame at 48 kHz is 21.3 ms, and TIME-4 says a segment
// boundary falls inside one), and it is half the tighter side of EBU R37's
// window (audio 40 ms early, 60 ms late) that decides whether anybody can see
// the difference. A repair that cannot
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
func (s *stage) rerate(ctx context.Context, track api.TrackID, cause ReanchorCause, out chan<- GridUnit) bool {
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
	if !s.breakAnchor(ctx, track, grid, tracks, reconfigureBoundary(cause), out) {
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
func (s *stage) breakAnchor(
	ctx context.Context, track api.TrackID, grid Grid, tracks map[api.TrackID]TrackGrid,
	opens boundaryKind, out chan<- GridUnit,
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
	// The frame rate is read off the track this anchor was taken from from now
	// on (anchorTrack, #655).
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
	// Not after a splice the encoder signalled inside the step tolerance
	// (signalled, #1062): its timeline continues, a step on, so every unit after
	// it continues the abandoned one and the replaced anchor places each a step
	// off, which beats the new anchor on any channel whose anchor snapped by
	// more than half the step. Read as the closed Interval's tail, the new
	// Interval's first segment was dropped on every track. So is a misplaced
	// IDR's (realign, #1073, #1077), which the anchor in force placed.
	s.abandoned, s.abandonedAnchor = s.lastPlaced, replaced
	if s.holdingSplice(track) || s.suspect[track].misplaced {
		s.abandoned = nil
	}
	s.lastPlaced, s.lastAgreed, s.openings = nil, nil, nil

	// Every per-track override goes too, and the Interval offsets with them.
	// An override is an offset *from* the channel anchor and an Interval offset
	// is the residue the snap left on one track; both are measured against the
	// anchor being replaced here, and kept, they would describe a map that no
	// longer exists (trackAnchors, intervalDrift).
	s.trackAnchors, s.intervalDrift = nil, nil
	s.haveReferenceVideo, s.haveReferenceAudio = false, false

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
	if !s.release(ctx, track, held[idr:], opens, out) {
		return false
	}
	// Every other track's held run is evidence of the same break and the new
	// anchor is what places it. In a stable order, because a map's is not one.
	for _, id := range s.heldTracks() {
		if !s.release(ctx, id, s.take(id), noBoundary, out) {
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
//
// A re-anchor's run is screened for lone timestamp outliers as a concealing
// release is (releaseScreened, #820): a unit continuous with neither
// neighbour is a corrupt timestamp whatever anchor places it, and placed it
// sat positions off, uncounted, and held its track in the pacer behind it.
func (s *stage) release(
	ctx context.Context, track api.TrackID, run []api.MediaUnit, opens boundaryKind, out chan<- GridUnit,
) bool {
	return s.releaseScreened(ctx, track, run, true, opens, out)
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
		s.refusePaced(unit, segment)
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

	placed := GridUnit{
		Unit:         s.carry(unit),
		Grid:         s.grid,
		Anchor:       anchor,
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
			s.intervalDrift[unit.TrackID] = gridTime - arrivalTicks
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
	s.noteOpening(unit, segment)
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
//     alone, and the second is not decoration: a break opened on a torn run
//     whose timeline never stepped (#471) replaces the anchor under a timeline
//     that continues, so every unit after it continues the abandoned one — and
//     the first half on its own would drop the whole feed forever, which is
//     #176's stranded track by another route. Such a break comes when the
//     drift has passed a segment plus the drift tolerance, so the new anchor
//     explains those units better and this answers false.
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
	return s.drainTo(ctx, s.arrived, out)
}

// drainTo is drainPaced on a given reading of the clock: the newest arrival, or
// the wall clock once a session's arrivals have stopped (releaseLost).
func (s *stage) drainTo(ctx context.Context, clock time.Time, out chan<- GridUnit) bool {
	for _, track := range s.pacedOrder {
		if !s.drainTrack(ctx, track, clock, out) {
			return false
		}
	}
	return true
}

// releaseLost releases what the queue holds for a session whose arrivals have
// stopped, by the wall clock rather than the next arrival (#889).
//
// The arrivals are the clock while they come, and a lost session stops with its
// queue still holding the media it was ahead by: about 1.75 s on an eRTMP door,
// whose analysis replay is stamped at bind. Left to the arrivals, that tail
// waits for the next session's, by which time the backstop has padded its
// position and the fill has written the next one, and the sink discards the
// tail and the return's overlap together. Released here, it lands in its own
// position while that position is still open, as its arrivals would have
// released it.
//
// Only after lostAfter with no arrival, so a feed arriving at its own rate is
// paced as before; and a function of the tick's instant alone, so a tick
// delivered twice (ScriptedClock.SettleTicks) does nothing the second time.
func (s *stage) releaseLost(ctx context.Context, now time.Time, out chan<- GridUnit) bool {
	if s.arrived.IsZero() || now.Sub(s.arrived) < s.lostAfter() {
		return true
	}
	return s.drainTo(ctx, now, out)
}

// lostAfter is how long a paced stage waits with no arrival before it reads its
// session as lost: a twentieth of a position, or two frame intervals where
// those are longer (D4.1 on #955). 100 ms at d = 2 s and 25 fps; 133 ms at
// d = 1 s and 15 fps, where d/20 alone, 50 ms, was under one frame and read a
// feed arriving at its own rate as lost between every two of its units. Two
// intervals rather than one, so one unit arriving late by less than a frame is
// not a lost session either.
//
// The frame is the built grid's, or before it the declared rate; with neither,
// which is a stage whose channel declared no rate and whose grid no video has
// built yet (an audio-only feed never builds one), it is d/20 alone: above two
// AAC frames at 48 kHz (42.7 ms) for any d of 0.86 s or more.
//
// It is also the ticker's cadence, set once in newStage from what is known
// then, so a grid built later can leave the wait longer than the cadence. A
// unit due inside the wait goes out within the wait plus one cadence of its own
// instant, against a backstop that pads a position only after its end.
func (s *stage) lostAfter() time.Duration {
	rate := s.options.FrameRate
	if s.built {
		rate = s.grid.Config().FrameRate
	}
	return LostAfter(ticksDuration(s.options.SegmentDuration, s.options.Timescale), rate)
}

// drainTrack releases one track's queue from the front, stopping at the first
// unit that is neither due on clock nor past the bound.
//
// Its refusal is a backstop with an ordering hazard (#718): carry hands a
// declined unit's parameter sets to the next unit *placed*, so sets refused
// here would skip the units already queued behind it on its track, and they
// would go out under the old epoch. It stays unreachable: overLead reads
// s.arrived, which only forward sets and never moves back, so a unit inside the
// bound when it was queued is inside it here. releaseLost drains on the wall
// clock (#889), but the wall clock decides only what is due, never the lead
// (#945). A route that makes it reachable owes the refusal a hand-on to the
// next queued unit of its track.
func (s *stage) drainTrack(ctx context.Context, track api.TrackID, clock time.Time, out chan<- GridUnit) bool {
	for len(s.paced[track]) > 0 {
		head := s.paced[track][0]
		refuse := s.overLead(head.at)
		if !refuse && !head.at.Before(clock) {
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
		if !s.releaseConcealed(ctx, track, nil, out) {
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

// segmentOnSource is segmentTicks' answer and the grid it was computed for.
type segmentOnSource struct {
	config api.GridConfig
	ticks  int64
	ok     bool
}
