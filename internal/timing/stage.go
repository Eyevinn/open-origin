package timing

import (
	"context"
	"errors"
	"fmt"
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

	// IngestClockSkew reports signed PTS-derived grid time minus arrival time.
	IngestClockSkew(track api.TrackID, skew time.Duration)

	// AVDrift reports the absolute distance between the latest audio and video
	// presentation instants placed by this stage.
	AVDrift(drift time.Duration)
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
	// arrive with. Whether the boundary is a re-anchor or a reconfiguration is
	// the unit's own ParamSets: a restated parameter-set epoch mints a new
	// Configuration, anything else re-anchors the open one — the sink decides,
	// from the same unit.
	Boundary bool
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
	// defaultMaxLead. Past it the oldest unit is handed downstream early, which is
	// what an unpaced stage does with every unit (ING-12).
	MaxLead time.Duration

	// Report receives the plausibility clamp's one SLI. Nil reports nothing.
	Report Reporter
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

// defaultMaxLead bounds the media a paced stage holds ahead of the wall clock.
// Thirty seconds clears the feeds that legitimately get ahead (an encoder's
// opening burst, a post-stall catch-up: seconds, not minutes) by an order of
// magnitude, at a cost of duration × bitrate. A sender blasting a file at 100×
// real time is published early past the bound instead — every unpaced stage's
// behaviour, so the degradation is backwards rather than new.
const defaultMaxLead = 30 * time.Second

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
				return
			case unit, open := <-in:
				if !open {
					state.flush(ctx, out)
					return
				}
				if !state.forward(ctx, unit, out) {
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
// tracks, rates, cadences, suspect, lastPlaced, lastAgreed, carried. The rate
// is the one entry that is both — see rates and observeRate.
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

	// lastPlaced is, per track, the source timestamp of the most recent unit this
	// stage emitted. It is what a new unit's step is measured against, which is
	// how a break in the source's timeline is told apart from a feed that is
	// merely early or late — see anomalous.
	lastPlaced map[api.TrackID]int64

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

	grid  Grid
	built bool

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
	// the clock has not reached, in the order they were placed, released as it
	// does. Empty on an unpaced stage and on a live feed arriving at its own
	// rate — see emit.
	paced []pacedUnit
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

	return &stage{
		options:     o,
		tracks:      make(map[api.TrackID]TrackGrid, len(o.Tracks)),
		anchorIndex: -1,
	}, nil
}

// forward places one unit and sends whatever that made emittable. It reports false
// when the context ended mid-send, which is the only way it stops early.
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

	if s.built {
		if track.Video {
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
		s.observeRate(unit)
		s.observeGOP(unit)
	}

	if !s.built {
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
			s.drop(unit)
			continue
		}
		if !s.send(ctx, unit, out) {
			return false
		}
	}
	return true
}

// maxRateSteps bounds how long the stage waits for two agreeing steps before it
// takes the last one it saw. A feed whose frame timing never repeats twice in
// this many frames is one whose rate is not detectable, and the fallback takes a
// step rather than refusing the channel (ADR-0012's blast radius: with the
// measurement scoped to one track's decode timestamps, the only ways here are
// genuine VFR and repeated frame loss in the anchoring leg's first eight frames
// — one input degrading, which a served-nothing channel answers worse than an
// approximate grid). History: ae361c9 and the ladder-scope defect on observeRate.
const maxRateSteps = 8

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
}

// observeRate turns the anchoring track's inter-frame step into the
// Configuration's grid, once two of its consecutive steps agree. It runs once:
// the rate is locked with the grid, and a settled change to it is a new
// Configuration rather than an adjustment (ADR-0008).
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

	r.steps++
	agreed := step == r.step
	r.step = step
	if !agreed && r.steps < maxRateSteps {
		return
	}

	rate, err := RateFromStep(s.options.SourceTimescale, step)
	if err != nil {
		return
	}

	grid, err := NewGrid(api.GridConfig{
		SegmentDuration:   s.options.SegmentDuration,
		Timescale:         s.options.Timescale,
		FrameRate:         rate,
		AvailabilityStart: s.options.AvailabilityStart,
	}, s.options.ChunkDuration)
	if err != nil {
		return
	}

	anchor, err := SnapToGrid(grid, s.held[s.anchorIndex], s.options.SourceTimescale)
	if err != nil {
		return
	}

	for id, track := range s.options.Tracks {
		trackGrid, trackErr := grid.Track(s.trackTimescale(track))
		if trackErr != nil {
			return
		}
		s.tracks[id] = trackGrid
	}

	s.grid, s.anchor, s.built = grid, anchor, true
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

	// torn is set when the demux reported a transport break since the last
	// random-access point, so the step to the next one spans frames that never
	// arrived and measures the outage rather than the encoder (#73).
	torn bool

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
	if !unit.RandomAccess {
		return
	}

	if c.gop != 0 || c.steps >= maxGOPSteps {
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
	c.gop = Rescale(step, s.options.SourceTimescale, s.options.Timescale)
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
	if run := s.take(unit.TrackID); len(run) > 0 && !s.release(ctx, run, false, out) {
		return false
	}
	_, alive := s.place(ctx, unit, false, out)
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
// transport fact — a signalled PCR discontinuity or a continuity-counter break —
// and ordinary datagram loss raises it on a feed whose timestamps never moved, so
// on its own it must not hold a unit up at all.
func (s *stage) anomalous(unit api.MediaUnit, trackGrid TrackGrid) bool {
	step, comparable := s.sourceStep(unit)
	if !comparable {
		// Nothing has been placed on this track yet, so there is no timeline for
		// this unit to have broken.
		return false
	}
	if step < 0 {
		step = -step
	}
	tolerance := s.options.driftTolerance()

	// Did the unit break its track's own timeline? A step below the tolerance is
	// absorbed inside the segment it lands in, which is what conceal means, and
	// the magnitude is what is compared rather than the signed step because PTS is
	// presentation order — a small backwards step is B-frame reordering.
	if !unit.Discontinuity && step <= TicksIn(tolerance, s.options.SourceTimescale) {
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
	drift, judgeable := s.drift(unit, trackGrid)
	if !judgeable {
		return false
	}
	return drift > trackGrid.SegmentDuration+TicksIn(tolerance, trackGrid.Timescale)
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
// wall-clock arrival says it belongs, in that track's timescale.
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
func (s *stage) drift(unit api.MediaUnit, trackGrid TrackGrid) (int64, bool) {
	if unit.ArrivalTS.IsZero() {
		return 0, false
	}

	gridTime := s.anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale)
	drift := gridTime - s.grid.TicksSince(unit.ArrivalTS, trackGrid.Timescale)
	if drift < 0 {
		drift = -drift
	}
	return drift, true
}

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

// carry hands whatever drop is holding for this track to a unit that is about to
// be emitted, and is a no-op for a unit that already states its own epoch — a
// restated epoch is the encoder's own and the more recent of the two.
func (s *stage) carry(unit api.MediaUnit) api.MediaUnit {
	if unit.ParamSets != nil {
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

	switch classify(run.held, s.options.Classification) {
	case VerdictConcealed:
		// The run's own steps do not corroborate each other, so it is not what a
		// real discontinuity looks like. Released against the anchor in force,
		// where the plausibility clamp refuses whichever units that anchor cannot
		// place at all — which is where a bitflipped PTS ends up.
		return s.release(ctx, s.take(unit.TrackID), false, out)
	case VerdictReanchored, VerdictReconfigured:
		if !s.canBreakAnchor(unit.TrackID) {
			run.refused = true
			break
		}
		if s.reanchor(ctx, unit.TrackID, out) {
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
	return s.release(ctx, s.take(unit.TrackID), false, out)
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
func (s *stage) refuse(run []api.MediaUnit) {
	if s.options.Report == nil {
		return
	}
	for _, unit := range run {
		trackGrid, known := s.tracks[unit.TrackID]
		if !known {
			continue
		}
		gridTime := s.anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale)
		s.options.Report.PTSImplausible(unit.TrackID, trackGrid.Segment(gridTime))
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

	anchor, err := SnapToGrid(s.grid, run[idr], s.options.SourceTimescale)
	if err != nil {
		return false
	}
	s.anchor = anchor

	// The old timeline is gone, so every track's memory of it goes with it.
	// lastPlaced names a timeline this channel has abandoned — kept, it makes a
	// track whose run had not opened at the verdict read every later unit as a
	// step break it can never resolve (audio cannot break the anchor, ADR-0002),
	// which stranded a live audio track for 512 placeable units. lastAgreed goes
	// too: an agreement is about the anchor it was measured against, and a stale
	// one would veto the next legitimate re-anchor.
	s.lastPlaced, s.lastAgreed = nil, nil

	// And the media the pacer was still holding for the old anchor goes with it.
	// It maps at or above the boundary the closed Interval ends at, and the clock
	// never reached it, so it was never published and nothing can place it now —
	// see discardPaced.
	s.discardPaced()

	// This run first, so the boundary lands on the unit that carries the anomaly.
	// The units ahead of the IDR go through drop rather than simply off the end of
	// a slice: a restart routinely restates its parameter sets, and on a mux that
	// leads with audio the frame carrying them is one of these.
	held := s.take(track)
	for _, ahead := range held[:idr] {
		s.drop(ahead)
	}
	if !s.release(ctx, held[idr:], true, out) {
		return false
	}
	// Every other track's held run is evidence of the same break and the new
	// anchor is what places it. In a stable order, because a map's is not one.
	for _, id := range s.heldTracks() {
		if !s.release(ctx, s.take(id), false, out) {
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
	ctx context.Context, run []api.MediaUnit, boundary bool, out chan<- GridUnit,
) bool {
	for _, unit := range run {
		emitted, alive := s.place(ctx, unit, boundary, out)
		if !alive {
			return false
		}
		if emitted {
			boundary = false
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
// dropped, silently, on whichever track it arrived (the general form of the rule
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
	ctx context.Context, unit api.MediaUnit, boundary bool, out chan<- GridUnit,
) (emitted, alive bool) {
	trackGrid, known := s.tracks[unit.TrackID]
	if !known {
		return false, true
	}

	gridTime := s.anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale)
	segment := trackGrid.Segment(gridTime)

	if gridTime < s.grid.TicksSince(s.anchor.At, trackGrid.Timescale) {
		s.drop(unit)
		return false, true
	}

	if drift, judgeable := s.drift(unit, trackGrid); judgeable &&
		drift > TicksIn(defaultPlausibilityTolerance, trackGrid.Timescale) {
		if s.options.Report != nil {
			s.options.Report.PTSImplausible(unit.TrackID, segment)
		}
		s.drop(unit)
		return false, true
	}

	placed := GridUnit{
		Unit:     s.carry(unit),
		Grid:     s.grid,
		Anchor:   s.anchor,
		Segment:  segment,
		GOP:      s.gopOf(unit.TrackID),
		Boundary: boundary,
	}

	if !s.emit(ctx, placed, s.grid.InstantOf(gridTime, trackGrid.Timescale), out) {
		return false, false
	}
	if s.options.Report != nil {
		if !unit.ArrivalTS.IsZero() {
			arrivalTicks := s.grid.TicksSince(unit.ArrivalTS, trackGrid.Timescale)
			skew := ticksDuration(gridTime-arrivalTicks, trackGrid.Timescale)
			s.options.Report.IngestClockSkew(unit.TrackID, skew)
			switch unit.TrackID {
			case s.options.ReferenceVideo:
				s.latestReferenceVideoSkew, s.haveReferenceVideo = skew, true
			case s.options.ReferenceAudio:
				s.latestReferenceAudioSkew, s.haveReferenceAudio = skew, true
			}
		}
		if s.haveReferenceVideo && s.haveReferenceAudio {
			drift := s.latestReferenceVideoSkew - s.latestReferenceAudioSkew
			if drift < 0 {
				drift = -drift
			}
			s.options.Report.AVDrift(drift)
		}
	}
	s.placedOn(unit)
	return true, true
}

func ticksDuration(ticks, timescale int64) time.Duration {
	return time.Duration(ticksToNanos(ticks, timescale))
}

// emit hands one placed unit downstream, or holds it while the wall clock is
// still short of the grid position it landed on.
//
// A feed delivered faster than it plays publishes positions the clock has not
// reached, and a restart's anchor — snapped from the resumed IDR's arrival
// (ADR-0002) — then lands behind them, so the resuming Interval collides with
// cells the closed one owns. The unit's position is not wrong (TIME-8 forbids
// rewriting the PTS that produced it); it is only early, so it waits in arrival
// order and goes out unchanged, with no SLI. Releasing from the front and
// stopping at the first not-ready unit is order-safe: grid time rises with PTS
// and the clock only moves forward. The comparison is strict so that, on a feed
// whose arrivals land on grid boundaries, the closing Interval never opens the
// very position the next one anchors at —
// TestAClosedIntervalPublishesNothingAboveWhereTheResumingOneAnchored carries
// the arithmetic.
func (s *stage) emit(ctx context.Context, placed GridUnit, at time.Time, out chan<- GridUnit) bool {
	if !s.options.PaceToArrival || placed.Unit.ArrivalTS.IsZero() {
		// A unit carrying no arrival stamp holds no evidence about the clock, and
		// deciding on a fact this stage does not have is what drift already
		// declines to do.
		return s.deliver(ctx, placed, out)
	}
	s.paced = append(s.paced, pacedUnit{unit: placed, at: at})
	return s.drainPaced(ctx, out)
}

// drainPaced releases every unit the clock has reached, oldest first, plus
// whatever the bound will not let the queue keep.
func (s *stage) drainPaced(ctx context.Context, out chan<- GridUnit) bool {
	for len(s.paced) > 0 && (s.paced[0].at.Before(s.arrived) || s.overlong()) {
		head := s.paced[0]
		s.paced[0] = pacedUnit{}
		s.paced = s.paced[1:]
		if !s.deliver(ctx, head.unit, out) {
			return false
		}
	}
	return true
}

// overlong reports whether the queue holds more media than MaxLead allows. The
// span is measured between the oldest and newest positions waiting rather than
// against the clock, because it is the queue's own cost that is being bounded and
// releasing the oldest is what reduces it (ING-12).
func (s *stage) overlong() bool {
	return s.paced[len(s.paced)-1].at.Sub(s.paced[0].at) > s.options.maxLead()
}

// discardPaced drops the queue, keeping the parameter sets of every unit in it.
//
// It is the answer to a question with no other answer: the units are mapped by an
// anchor this stage has just abandoned, onto positions at or above the boundary
// its Interval closed at, and the clock never reached them so nothing published
// them. There is no Interval left that could place them — the closed one ends at
// that boundary and the new one begins there — which is the same rule place
// applies below an Interval's own start, from the other side.
//
// Silent, for the reason place's Interval drop is: media that no Interval was
// open for was never that Interval's to produce, and the sets it carried are
// what a Configuration is described from, so those go on to the next unit of the
// track (see drop).
func (s *stage) discardPaced() {
	for _, waiting := range s.paced {
		s.drop(waiting.unit.Unit)
	}
	s.paced = nil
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
func (s *stage) flush(ctx context.Context, out chan<- GridUnit) {
	for _, track := range s.heldTracks() {
		if !s.release(ctx, s.take(track), false, out) {
			return
		}
	}
	s.discardPaced()
}
