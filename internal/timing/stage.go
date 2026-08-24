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

// Reporter is the slice of monitoring this stage needs: that a unit's own
// timestamp could not be trusted to place it on the grid.
//
// It is declared here rather than imported from internal/monitor for the same
// reason internal/packager declares its own — internal/monitor depends on
// internal/hub, which builds this package's stages, so importing it would close
// a cycle. One method, because that is the whole of what this stage does that a
// metric needs to know about.
type Reporter interface {
	// PTSImplausible reports a unit this stage refused to place: its own PTS
	// implied a grid position too far from where its wall-clock arrival says it
	// belongs to be an ordinary jitter or drift. The unit is dropped rather than
	// packaged, which is what keeps a single corrupted timestamp from becoming
	// the store's high-water mark for the life of the Configuration.
	PTSImplausible(track api.TrackID, seg int64)
}

// BoundaryKind says whether a unit opens a discontinuity boundary, and which
// kind. It is three values rather than a bool because a bool cannot distinguish a
// re-anchor — a new Interval on the same grid and the same storage namespace —
// from a reconfiguration, which mints a new Configuration, a new init and a new
// namespace (ADR-0004, ADR-0008).
type BoundaryKind int

const (
	// BoundaryNone is an ordinary unit: it continues the open Interval.
	BoundaryNone BoundaryKind = iota

	// BoundaryReanchor opens a new Interval under the same Configuration. The
	// grid does not move and availabilityStartTime does not move (TIME-8).
	BoundaryReanchor

	// BoundaryReconfigure opens a new Configuration: a new grid namespace, a new
	// init for every track, a new DASH Period.
	BoundaryReconfigure
)

// String renders the boundary the way a golden fixture reads it.
func (b BoundaryKind) String() string {
	switch b {
	case BoundaryNone:
		return "none"
	case BoundaryReanchor:
		return "reanchor"
	case BoundaryReconfigure:
		return "reconfigure"
	default:
		return fmt.Sprintf("BoundaryKind(%d)", int(b))
	}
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
	// real break, and BoundaryNone on every other unit — so the boundary lands on
	// the anomaly itself rather than on whichever unit the verdict happened to
	// arrive with.
	Boundary BoundaryKind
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

	// MaxHeld bounds the units the stage holds while it waits for the facts it
	// needs to build a grid — one GOP-start IDR and one inter-frame step. Zero
	// means defaultMaxHeld. A stream that never supplies them fails the channel
	// rather than growing a buffer (ING-12).
	MaxHeld int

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

	// PlausibilityTolerance bounds how far a unit's PTS-implied grid position
	// may diverge from its own wall-clock arrival before the timestamp is judged
	// corrupt rather than merely jittery or buffered. Zero means
	// defaultPlausibilityTolerance.
	//
	// It is deliberately not ClassificationPolicy.DriftTolerance: that field is
	// ADR-0008's threshold for when a *corroborated*, sustained shift stops being
	// concealable, adopted with the Configuration so a follower classifies
	// identically (HA-4). This one guards a single unit before any corroboration
	// is possible at all — a 33-bit PTS field is one bitflip from landing up to
	// ~26.5h off the grid, and that unit must never become the store's high-water
	// mark for {configID, track}, whatever ADR-0008 eventually decides about the
	// discontinuity it might also be evidence of.
	PlausibilityTolerance time.Duration

	// Report receives the plausibility clamp's one SLI. Nil reports nothing.
	Report Reporter
}

// driftTolerance is the evidence buffer's entry trigger: how far a unit's
// PTS-implied grid position may sit from its own wall-clock arrival before the
// unit is held as evidence rather than emitted as content.
//
// Zero means PlausibilityTolerance. A caller that adopted no policy gets a
// buffer that sees exactly the units the clamp would have refused outright
// anyway, so the stage behaves as it did before the buffer existed rather than
// starting to hold runs on a threshold nobody chose.
func (o StageOptions) driftTolerance() time.Duration {
	if o.Classification.DriftTolerance > 0 {
		return o.Classification.DriftTolerance
	}
	return o.plausibilityTolerance()
}

// plausibilityTolerance is the configured clamp, or its default.
func (o StageOptions) plausibilityTolerance() time.Duration {
	if o.PlausibilityTolerance > 0 {
		return o.PlausibilityTolerance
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

// defaultPlausibilityTolerance is generous against ordinary encoder buffering,
// mux jitter and NTP-class clock skew — all of which stay under a few seconds in
// practice — and tight against the failure this clamp exists for: a corrupt PTS
// routinely lands minutes to hours off the grid, so a bound two orders of
// magnitude past ordinary jitter still catches it while never touching a healthy
// stream.
const defaultPlausibilityTolerance = 60 * time.Second

// defaultMaxHeld is generous against interleaving and tight against amplification:
// two video frames plus whatever audio rides between them is a handful of units,
// and a stream that has not produced an IDR and a second frame within this many
// units is not a stream this channel can package.
const defaultMaxHeld = 512

// defaultMaxSuspect bounds one track's evidence buffer.
//
// It is sized by what has to fit and by what it costs to hold, which pull in
// opposite directions here in a way defaultMaxHeld does not: these are whole
// access units held during an anomaly, and a 1080p frame is not a small object.
//
// What has to fit is the video side's decision — ClassificationPolicy.Debounce
// units to reach a verdict, eight frames at the derived policy, plus the wait for
// a GOP-start IDR to anchor on, at most one GOP further. Fifty-eight frames at 25
// fps, and an encoder restart supplies its IDR immediately, so that is the
// pessimistic reading rather than the usual one. An audio run has to outlast that
// wait, because ADR-0002 anchors on video and an audio run can only ever be
// released by the video track's decision.
//
// 256 clears both with room to spare — ten seconds of 25 fps video, five and a
// half of 48 kHz AAC — while bounding the worst case to a few tens of megabytes
// per track during an anomaly rather than a few hundred. It is a frame count
// rather than a duration because a duration is not a bound a buffer can hold
// itself to without a clock it does not have.
const defaultMaxSuspect = 256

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

type stage struct {
	options StageOptions
	tracks  map[api.TrackID]TrackGrid

	// held are every unit seen before the grid could be built. They are replayed
	// in arrival order the moment it can, so nothing the anchor covers is dropped —
	// and a paramset epoch that rode on a unit the replay skips is carried onto the
	// next unit of that track rather than lost with it.
	held []api.MediaUnit

	// anchorIndex is where in held the anchoring IDR sits, so the replay knows
	// which video units precede it.
	anchorIndex int
	anchored    bool

	// lastVideoDTS and lastStep are the frame-rate detection's whole state. The
	// rate is the exact reduced ratio of the source timescale to the step between
	// two consecutive frames — but it is locked only when two consecutive steps
	// agree, because the first step off a mid-GOP join or a container boundary is
	// routinely not a frame duration at all, and a rate read off that one step
	// yields a frame duration the grid cannot express.
	//
	// Decode timestamps, for the reason observeRate states. Nothing outside it may
	// write these: the whole of the defect it closes was one field read on the
	// wrong clock in one place.
	lastVideoDTS int64
	haveVideoDTS bool
	lastStep     int64
	steps        int

	// cadences is the IDR-cadence detection, one per video track.
	//
	// Per track, not per channel, because a cadence is a property of one encoder's
	// output and a ladder is N encodes. Nothing stops one leg of a ladder from
	// being encoded at a different -g from its siblings, and that leg alone cannot
	// start its segments on a random-access point — so a channel-wide measurement
	// would be measuring the interleaving of three streams rather than any one
	// stream's cadence. Where the renditions agree it would agree with them, which
	// is what makes the mistake survivable in a test and not in a ladder.
	cadences map[api.TrackID]*cadence

	// suspect is the evidence buffer: per track, the run of consecutive units
	// whose own timestamps left the anchor in force, held while ADR-0008 decides
	// whether they are one real continuing shift or an anomaly to conceal.
	//
	// Per track, for the same reason cadences is. classify asks whether a run's
	// steps corroborate each other, and a ladder is N encodes interleaved onto
	// one edge: a single buffer for the stage would be asked to find agreement
	// between three renditions' frames and one audio track's, which no healthy
	// stream produces. It would then find that agreement wherever the renditions
	// happen to share timestamps — which is exactly what a fixture built from one
	// encoder does by construction, and what a real ladder does not.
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

	grid  Grid
	built bool

	anchor Anchor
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
		o.MaxHeld = defaultMaxHeld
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
func (s *stage) forward(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) bool {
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
		return false
	}
	s.held = append(s.held, unit)

	if track.Video {
		if !s.anchored && unit.RandomAccess {
			s.anchorIndex, s.anchored = len(s.held)-1, true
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
// A video unit ahead of the anchoring IDR is dropped: a segment can only start on
// an IDR, so a partial leading GOP has no segment it could open. Everything else is
// emitted — audio needs no IDR, and an audio frame that arrived a few milliseconds
// before the video anchor belongs on the grid exactly where its own timestamp puts
// it.
//
// A paramset epoch that rode on a dropped unit is carried onto the next unit of
// that track. Losing it would leave the Configuration undescribable for a track
// whose SPS happened to arrive on a frame the anchor excluded, which is a channel
// that cannot start for a reason nobody could see.
func (s *stage) replay(ctx context.Context, out chan<- GridUnit) bool {
	held := s.held
	s.held = nil

	carried := map[api.TrackID]*api.ParamSets{}
	for i, unit := range held {
		track := s.options.Tracks[unit.TrackID]
		if track.Video && i < s.anchorIndex {
			if unit.ParamSets != nil {
				carried[unit.TrackID] = unit.ParamSets
			}
			continue
		}
		if unit.ParamSets == nil {
			if sets, waiting := carried[unit.TrackID]; waiting {
				unit.ParamSets = sets
				delete(carried, unit.TrackID)
			}
		}
		if !s.send(ctx, unit, out) {
			return false
		}
	}
	return true
}

// maxRateSteps bounds how long the stage waits for two agreeing steps before it
// takes the last one it saw. A feed whose frame timing never repeats twice in this
// many frames is a feed whose rate is not detectable, and holding for it forever
// would be an unbounded buffer waiting on a fact that is not coming.
//
// The fallback takes a step rather than refusing the channel, and that was
// re-examined rather than inherited when the measurement moved to DTS, because it
// is the weaker half of this detector: the step it takes is whichever one frame
// eight happened to show, so a wrong rate is locked silently where a refusal would
// have said so. It stays, for two reasons. Blast radius is the first (ADR-0012):
// an undetectable frame rate is one input degrading, and a channel that serves
// nothing is a worse answer to it than a grid whose rate is approximately right —
// the same trade checkSegmentStart makes one package over. The second is that on
// decode timestamps this path is nearly unreachable: a CFR feed agrees on its
// second step, so eight without agreement now needs genuine VFR or repeated frame
// loss inside the first eight frames. Neither wrong rate this defect actually
// produced came from here — 25/3 in the Phase 5 logs and 25/2 against
// mediastreamvalidator were both two reordered PTS steps *agreeing*.
const maxRateSteps = 8

// observeRate turns the inter-frame step into the Configuration's grid, once two
// consecutive steps agree.
//
// It runs once: the rate is locked with the grid, and a settled change to it is a
// new Configuration rather than an adjustment (ADR-0008).
//
// The step is measured on *decode* timestamps, and the two clocks are not
// interchangeable here. This is the third field in this stage to have learned that
// — classify's corroboration and sourceStep were the first two (84c04b0), the
// cadence before them (45a6efd) — so the reasoning is written down rather than left
// to be re-derived a fourth time. Units arrive in decode order while PTS is
// presentation order, so an encoder that reorders pictures makes consecutive PTS
// steps multiples and negatives of the true frame duration: at libx264's defaults,
// three B-frames with b-pyramid, the positive steps run 4Δ, 2Δ, 5Δ, 2Δ, 5Δ… DTS
// advances by exactly one frame duration per frame whatever the reordering does, so
// the second step agrees with the first and the rate locked is the real one.
//
// What it was locking instead is not cosmetic. The rate is the grid's, it is
// declared as FRAME-RATE on every variant of the multivariant playlist, and Apple's
// mediastreamvalidator reads a declared 12.5 against a measured 21.552 as a
// MUST-fix — which is 25/2, two 2Δ steps agreeing, reproduced exactly by
// TestPictureReorderingDoesNotChangeTheLockedFrameRate. The Phase 5 live logs
// carried the other arm of it, 25/3.
//
// DTS is always populated: internal/demux/pes sets it to PTS when the header
// carried none and the ADTS framer does the same, which is the guarantee sourceStep
// and classify already rest on. There is deliberately no fallback to PTS on a zero
// DTS — zero is a legitimate decode timestamp for the first frame of a stream, so
// such a fallback would fire exactly where it is hardest to see and would put this
// bug back.
//
// It records the timestamp whether or not it measures a step, so the field this
// reads has one writer. A step across the anchoring IDR is not measured: before the
// anchor the run may be a mid-GOP join, whose first step is routinely not a frame
// duration at all.
func (s *stage) observeRate(unit api.MediaUnit) {
	previous, comparable := s.lastVideoDTS, s.haveVideoDTS
	s.lastVideoDTS, s.haveVideoDTS = unit.DTS, true

	if !s.anchored || !comparable {
		return
	}
	step := unit.DTS - previous
	if step <= 0 {
		// A repeated or non-advancing decode timestamp says nothing about the rate.
		return
	}

	s.steps++
	agreed := step == s.lastStep
	s.lastStep = step
	if !agreed && s.steps < maxRateSteps {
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
	if !unit.RandomAccess {
		return
	}
	if s.cadences == nil {
		s.cadences = map[api.TrackID]*cadence{}
	}
	c, tracked := s.cadences[unit.TrackID]
	if !tracked {
		c = &cadence{}
		s.cadences[unit.TrackID] = c
	}

	if c.gop != 0 || c.steps >= maxGOPSteps {
		return
	}
	if !c.haveIDR {
		c.lastIDRPTS, c.haveIDR = unit.PTS, true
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
	if run := s.take(unit.TrackID); len(run) > 0 && !s.release(ctx, run, BoundaryNone, out) {
		return false
	}
	_, alive := s.place(ctx, unit, BoundaryNone, out)
	return alive
}

// anomalous reports whether a unit is evidence of a break this channel has to do
// something about.
//
// Two conditions, both necessary, and each one rules out a false positive that
// cost a real live run. Both are measured against ClassificationPolicy's
// DriftTolerance — ADR-0008's "how far inbound timing may drift from the grid
// before the break stops being concealable", half a segment at the derived policy.
//
// The unit must break its track's own timeline: a *step* away from the last unit
// this stage placed for it. Drift from arrival cannot stand in for this. A stream
// can arrive arbitrarily early or late — a catch-up burst after a stall, a capture
// replayed as fast as a socket will take it — while its timestamps march forward
// one frame at a time, and none of that is a discontinuity. The first draft
// triggered on drift alone and the socket test caught it immediately: thirty
// seconds of capture delivered in milliseconds read as one continuous
// discontinuity and the channel re-anchored every eight frames.
//
// And the anchor in force must no longer place it where its arrival says it
// belongs. A step cannot stand in for this either, and that took a live channel to
// find. When one track's verdict re-anchors the channel, every *other* track's
// last placed unit is still on the abandoned timeline, so its next unit shows a
// step break of exactly the size of the restart — while the new anchor already
// places it correctly, 0.28s from its own arrival in the measured case. Held on
// the step alone, an audio track then waits forever for a verdict it can never
// reach, because ADR-0002 anchors on video and the channel has already
// re-anchored. It dropped 512 placeable units over eleven seconds.
//
// So the rule is: the timeline moved *and* the anchor can no longer follow it.
// One without the other is something this stage has nothing to do about.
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

// sourceStep is the step from a track's last placed unit to this one, on the
// source clock.
//
// It is measured from the last unit this stage *placed*, not the last it saw. A
// unit the plausibility clamp refused was never produced, so the timeline it
// would have implied is not one anything downstream can see — and measuring from
// it would let one bitflipped header make the honest unit after it look like a
// jump too.
//
// A 33-bit rollover is deliberately *not* unwound here, which is a decision
// rather than an omission. internal/demux/doc.go promises to tell "a PTS step
// that is not a wrap" apart, and the tempting reading is that a wrap should be
// concealed because the media clock kept going. It should not: an Anchor holds
// its anchored PTS as an absolute value and GridTime subtracts it, so once the
// field rolls over that subtraction is 26.5 hours wrong and every unit after it
// is unplaceable. The anchor genuinely has to be re-established, which is exactly
// what a re-anchor is for — so a wrap is classified as the break it is, costs one
// partial GOP and one Interval boundary every 26.5 hours, and recovers through
// the mechanism this phase already built rather than through wrap-aware
// arithmetic in the anchor that would then break on any Interval longer than
// half a wrap.
//
// Like classify's corroboration, it is measured on *decode* timestamps: DTS is
// monotonic and evenly spaced whatever the picture reordering, while PTS on a
// B-frame stream swings around the frame duration by a frame or two in either
// direction. That swing is small against DriftTolerance and so would not by
// itself raise a false anomaly, but measuring one thing on two clocks is how the
// entry trigger and the verdict come to disagree about the same run.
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
		return s.release(ctx, s.take(unit.TrackID), BoundaryNone, out)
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
	return s.release(ctx, s.take(unit.TrackID), BoundaryNone, out)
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
	//
	// This is not bookkeeping tidiness — it is the difference between one track
	// recovering and every other track never recovering. lastPlaced is what a step
	// is measured against, and after a re-anchor it names a timeline this channel
	// has abandoned: a track whose own run had not opened yet when the verdict
	// landed would go on reading every unit it ever receives as a step break,
	// against a predecessor from before the restart. It cannot break the anchor
	// itself if it is audio (ADR-0002 anchors on video), so its run would be
	// refused at the bound and start over, forever, on a stream whose units are
	// perfectly placeable.
	//
	// That is not hypothetical: it is what a live channel did. The video leg
	// re-anchored inside one segment and recovered, and the audio track — whose
	// first post-restart unit arrived a few milliseconds *later*, so it held no run
	// at the moment of the verdict — dropped 512 units over eleven seconds at a
	// measured drift of 0.28s, which the plausibility clamp would have passed
	// without hesitation.
	//
	// lastAgreed goes for the same reason: an agreement is about the anchor it was
	// measured against, and holding on to one from a broken anchor would let a
	// stale fact veto the next legitimate re-anchor.
	s.lastPlaced, s.lastAgreed = nil, nil

	// Reconfigure rather than re-anchor when the run restated a parameter set.
	// Which of the two it really is depends on whether that epoch is *new*, and
	// the only thing holding the epoch to compare against is the open
	// Configuration — so this states what rode in and the sink decides.
	boundary := BoundaryReanchor
	if carriesParamSets(run) {
		boundary = BoundaryReconfigure
	}

	// This run first, so the boundary lands on the unit that carries the anomaly.
	if !s.release(ctx, s.take(track)[idr:], boundary, out) {
		return false
	}
	// Every other track's held run is evidence of the same break and the new
	// anchor is what places it. In a stable order, because a map's is not one.
	for _, id := range s.heldTracks() {
		if !s.release(ctx, s.take(id), BoundaryNone, out) {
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
	ctx context.Context, run []api.MediaUnit, boundary BoundaryKind, out chan<- GridUnit,
) bool {
	for _, unit := range run {
		emitted, alive := s.place(ctx, unit, boundary, out)
		if !alive {
			return false
		}
		if emitted {
			boundary = BoundaryNone
		}
	}
	return true
}

// place puts one unit on the grid against the anchor in force and hands it
// downstream, unless the plausibility clamp refuses it.
//
// A 33-bit PTS field is one bitflip away from moving a unit hours off the grid,
// and such a unit must never become the store's high-water mark for
// {configID, track} — every honest segment after it would sit below that mark and
// be refused for the life of the Configuration. So it is dropped and counted
// here. This is deliberately the last line of defense rather than the only one:
// the evidence buffer upstream is what tells a corrupt timestamp apart from a
// real shift, and by the time a unit reaches this clamp that question has already
// been answered against it.
//
// The first result says whether the unit was emitted; the second is the stage's
// usual "keep going".
func (s *stage) place(
	ctx context.Context, unit api.MediaUnit, boundary BoundaryKind, out chan<- GridUnit,
) (emitted, alive bool) {
	trackGrid, known := s.tracks[unit.TrackID]
	if !known {
		return false, true
	}

	gridTime := s.anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale)
	segment := trackGrid.Segment(gridTime)

	if drift, judgeable := s.drift(unit, trackGrid); judgeable &&
		drift > TicksIn(s.options.plausibilityTolerance(), trackGrid.Timescale) {
		if s.options.Report != nil {
			s.options.Report.PTSImplausible(unit.TrackID, segment)
		}
		return false, true
	}

	placed := GridUnit{
		Unit:     unit,
		Grid:     s.grid,
		Anchor:   s.anchor,
		Segment:  segment,
		GOP:      s.gopOf(unit.TrackID),
		Boundary: boundary,
	}

	select {
	case <-ctx.Done():
		return false, false
	case out <- placed:
		s.placedOn(unit)
		return true, true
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
func (s *stage) flush(ctx context.Context, out chan<- GridUnit) {
	for _, track := range s.heldTracks() {
		if !s.release(ctx, s.take(track), BoundaryNone, out) {
			return
		}
	}
}
