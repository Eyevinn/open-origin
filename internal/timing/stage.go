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

	// PaceToArrival holds a placed unit until the wall clock has passed the grid
	// instant it landed on, so a live ingest's grid can never run ahead of real
	// time.
	//
	// It is false by default, and the default is the one that matters: a capture
	// replayed as fast as a socket will take it is *meant* to be ahead of the
	// clock — TestABurstDeliveredFeedIsNotADiscontinuity is that case, and pacing
	// it would turn a thirty-second replay into a thirty-second test. So this is
	// stated by whatever built the ingest rather than derived here. internal/ingest
	// binding a UDP socket cannot stand in for it: internal/channel's socket test
	// binds one too and blasts a committed capture through it.
	//
	// What it is for was measured. `ffmpeg` opens a feed faster than real time —
	// `speed=2.37x` over the first second, before -re pacing settles — and then
	// paces at 1x, so the lead it gained never decays. Every unit after it is
	// placed at a grid position the clock has not reached, and a restart, whose
	// anchor ADR-0002 snaps from the resumed IDR's *arrival*, then opens its
	// Interval behind positions the channel already published. Both Intervals
	// claim those positions and the store refuses the second: "segment numbers
	// are strictly monotonic per configuration and track", with both browser
	// players wedged on the result.
	//
	// A unit is held, never moved and never dropped for being early: TIME-8
	// forbids rewriting its PTS, and its grid position is correct — it is only
	// early. See emit.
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

// defaultMaxLead bounds the media a paced stage holds ahead of the wall clock.
//
// It is sized against the two feeds that legitimately get ahead and against the
// one that does it on purpose. A live encoder opening its feed gains a second or
// two before its pacing settles — 1.4 s at the measured `speed=2.37x` over one
// second — and a receiver catching up after a stall gains however long the stall
// lasted, which for the reorder window and the redial backoff beneath this stage
// is seconds rather than minutes. Thirty seconds clears both by an order of
// magnitude while leaving the queue's cost a duration times a bitrate: a few tens
// of megabytes for a channel provisioned at a few Mbps, the same order as the
// evidence buffer's worst case.
//
// The other feed is a sender blasting a file at a hundred times real time, which
// would ask this stage to hold minutes of frames. Past the bound it is published
// early instead — the behaviour of every unpaced stage — so the degradation is
// backwards into what this channel did yesterday rather than into something new.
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
// *track*, and one field standing in for N is the only recurring defect this file
// has ever had. This is the fourth time it has been closed: the IDR cadence
// (45a6efd), the evidence buffer (84c04b0), the frame rate's clock (ae361c9) and
// now the frame rate's scope. Every one of them was found by a live ladder and
// none of them by this suite, because a ladder is N encodes interleaved onto one
// edge and a fixture built from one encoder gives every rendition identical
// timestamps by construction — so where the renditions agree, a field shared by
// all of them measures the right number by accident.
//
// The scope of each field is therefore stated once, here, where a reader about to
// add a fifth sees it before the fields themselves:
//
// Per channel, and correctly so, because each names something a Configuration has
// exactly one of: options, held (one arrival order, which is what replay drains),
// anchorIndex/anchored/anchorTrack (one anchor per Interval, ADR-0002), grid/built
// (one grid, TIME-1), anchor (one PTS-to-grid map, which is why canBreakAnchor
// exists at all).
//
// Per track, in a map, because each names something one encoder or one elementary
// stream does on its own: tracks, rates, cadences, suspect, lastPlaced, lastAgreed,
// carried.
//
// The rate is the one entry that is both, and it is the interesting case rather
// than an exception — see rates and observeRate.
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

	// anchorTrack is the video track that IDR belongs to. It is the one stream the
	// Configuration's timing is read off: ADR-0002 already takes the grid's origin
	// from it, and observeRate takes the grid's frame rate from it for the reason
	// stated there.
	anchorTrack api.TrackID

	// rates is the frame-rate detection, one per video track.
	//
	// Per track for the same reason cadences and suspect are — a ladder is N
	// encodes and a step between two of them is not a frame duration — and the
	// answer it feeds is nevertheless one number for the whole channel, because a
	// Grid carries one FrameRate. Both halves are load-bearing: the map is what
	// stops one leg's timestamp being read as another leg's frame duration, and
	// observeRate is what decides which leg's answer becomes the Configuration's.
	//
	// It is a map rather than the anchoring track's state alone because the
	// anchoring track is not known until its IDR arrives, and the units of that
	// track *before* its IDR are the ones its first step is measured across. A
	// single field would be written by every video track over that stretch and
	// then read as one track's.
	//
	// What that is worth was measured rather than assumed, and it is worth less
	// than the guard beside it: with observeRate already refusing to measure any
	// track but the anchoring one, a shared field corrupts at most the single step
	// taken across the anchoring IDR, and two consecutive steps have to agree, so
	// the rate locked is the same and only one more frame is held. Stubbing the map
	// out therefore fails no test in this package, which is stated here rather than
	// left for a reader to discover as licence to remove it. It stays for the case
	// that one step does decide — maxRateSteps' fallback, where a bogus step at
	// index one shifts which step index eight lands on — and because this file has
	// now had four defects whose whole content was a per-track fact kept in one
	// field.
	rates map[api.TrackID]*framerate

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
// takes the last one it saw. A feed whose frame timing never repeats twice in this
// many frames is a feed whose rate is not detectable, and holding for it forever
// would be an unbounded buffer waiting on a fact that is not coming.
//
// The fallback takes a step rather than refusing the channel, and that has now
// been re-examined twice rather than inherited, because it is the weaker half of
// this detector: the step it takes is whichever one frame eight happened to show,
// so a wrong rate is locked silently where a refusal would have said so.
//
// The second look said something the first could not. ae361c9 left it on the
// reasoning that on decode timestamps the path is nearly unreachable, since a CFR
// feed agrees on its second step — and that was true of *one* stream and false of
// a channel, because the steps this budget was being spent on were the intervals
// between three renditions' frames. On the live ladder it therefore expired on
// every start: the interleaved steps alternate 1920 and 1680 ticks, no two
// consecutive ones agree, and this fallback is what locked 46.875 fps on nine
// origin restarts out of twelve. So the path was not nearly unreachable, it was
// the *only* path being taken, and the reason was the scope of the fields above
// rather than anything about this constant.
//
// It stays, and the argument for it is now the one it always should have been.
// Blast radius (ADR-0012): a genuinely undetectable frame rate is one input
// degrading, and a channel that serves nothing is a worse answer to it than a grid
// whose rate is approximately right — the same trade checkSegmentStart makes one
// package over. With the measurement scoped to one track's decode timestamps, the
// two ways left to reach here are genuine VFR and repeated frame loss inside the
// anchoring leg's first eight frames, both of which are that: one input degrading.
// Refusing on them would newly fail channels that work today.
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

// observeRate turns the anchoring track's inter-frame step into the Configuration's
// grid, once two of its consecutive steps agree.
//
// It runs once: the rate is locked with the grid, and a settled change to it is a
// new Configuration rather than an adjustment (ADR-0008).
//
// **Which track's rate becomes the Configuration's.** A Grid carries one FrameRate
// and a ladder has N video tracks, so this has to be answered rather than avoided.
// It is the anchoring track's: the one whose GOP-start IDR ADR-0002 already snapped
// the grid's origin from. That makes the Configuration's two timing facts — where
// the grid lands and how fast it ticks — facts about one named stream, which is the
// only reading under which they cannot contradict each other.
//
// Two other answers were considered. *The first track to lock a rate* is the same
// arithmetic and a worse property: which leg gets there first depends on how the
// merge interleaves, so a mixed-rate ladder would declare 25 on one restart and 50
// on the next — the same nondeterminism this change exists to remove, moved one
// level up. *Every video track must agree, and a disagreement fails the channel*
// is the shape align.go's two cross-track checks have, and it is the one to reach
// for if this ever becomes a defect worth refusing. It is not taken here because it
// would newly refuse a configuration that runs today: a ladder with a 25 fps leg
// and a 50 fps leg is a thing operators build, and nothing about it is unpackageable
// — every leg's own segments are correct, the IDR cadences still divide d, and only
// the *declared* rate on the other legs' variants is wrong. It is wrong today too,
// and worse, so refusing it is a strictly separate decision from this fix.
//
// What that leaves owed is worth naming: HLS states FRAME-RATE per variant and DASH
// states @frameRate per Representation, so the manifests can express a mixed-rate
// ladder exactly and the Grid is the only thing in the way. Carrying a per-track
// rate to the renderers is the real fix and it moves api.GridConfig, which is
// frozen — so it is a milestone's decision rather than a defect's.
//
// **Scope.** The state is per track (see rates) and only the anchoring track's is
// ever measured. Held per stage, it measured the interleaving of a ladder rather
// than any one leg: with three renditions numbered by three separate muxers the
// steps alternate between fractions and multiples of a frame duration, and against
// examples/abr-ladder.cue twelve origin restarts over one running 25 fps feed
// declared 46.875 nine times, 16.304 once and 25.000 twice. This is the fourth
// field in this file to have made that mistake — the cadence (45a6efd), the
// evidence buffer (84c04b0), and now the rate — and the comment on stage's fields
// that states the principle sat a few lines above the fields that violated it.
// Which is why the scope of every field on that struct is now written down there.
//
// Audio cannot reach here: forward calls this only under Track.Video, and this
// reads one video track by name. That is worth stating because the number the live
// defect locked, 46.875, is 90000/1920 and 1920 ticks is exactly one AAC frame, so
// "it is reading the audio" was as good a hypothesis as the ladder until it was
// measured. TestAudioNeverFeedsTheVideoFrameRate pins it.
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
// TestPictureReorderingDoesNotChangeTheLockedFrameRate. The 25/3 in the Phase 5
// logs was filed here as the other arm of it and belongs to the scope defect
// instead: 10800 ticks is three frame durations, which is what a step between
// renditions is on a ladder whose muxes agreed on a phase.
//
// DTS is always populated: internal/demux/pes sets it to PTS when the header
// carried none and the ADTS framer does the same, which is the guarantee sourceStep
// and classify already rest on. There is deliberately no fallback to PTS on a zero
// DTS — zero is a legitimate decode timestamp for the first frame of a stream, so
// such a fallback would fire exactly where it is hardest to see and would put this
// bug back.
//
// Every video track's timestamp is recorded whether or not a step is measured, and
// both halves of that are deliberate. Recording is unconditional so each track's
// field has one writer, and it is done for *every* video track because which one
// will anchor is not known until its IDR arrives — the anchoring track's own units
// before that IDR are the ones its first step is measured across, and they are
// legitimate frames of the very stream the rate is being read off. No step is
// measured before the anchor exists, because before it the run may be a mid-GOP
// join whose first step is routinely not a frame duration; two of them still have
// to agree, which is what keeps such a step from locking anything on its own.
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

// drop records that a unit will not reach the output, so that the one thing on it
// which is not merely its own does not go with it.
//
// Parameter sets are that thing. A Configuration is describable only because some
// unit of each track carried an epoch, and which unit that was is the encoder's
// choice, not this stage's: a mux is free to put the audio ASC on the first AAC
// frame of a restart and the SPS on the IDR after it. So a unit this stage
// declines to emit hands its sets to the next unit of its own track that is
// emitted, and only then are they considered delivered.
//
// This is not a tidiness rule, and the evidence is a live failure. The first
// attempt at place's Interval guard was written without it, and it removed
// exactly one audio frame from a healthy channel start — the frame carrying the
// ASC. The generation could then not describe the audio track, so it opened no
// Configuration, so **both** tracks produced zero segments for the whole run.
// One dropped frame, a silent channel, and nothing in the log naming the reason.
// The guard was read as having too large a blast radius and reverted; the blast
// radius was this.
//
// carry is the other half, and the two are deliberately a pair rather than one
// function that both drops and emits: what to do with a unit is decided in four
// places and what to do with its parameter sets is decided in none of them.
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

	// And the media the pacer was still holding for the old anchor goes with it.
	// It maps at or above the boundary the closed Interval ends at, and the clock
	// never reached it, so it was never published and nothing can place it now —
	// see discardPaced.
	s.discardPaced()

	// Reconfigure rather than re-anchor when the run restated a parameter set.
	// Which of the two it really is depends on whether that epoch is *new*, and
	// the only thing holding the epoch to compare against is the open
	// Configuration — so this states what rode in and the sink decides.
	boundary := BoundaryReanchor
	if carriesParamSets(run) {
		boundary = BoundaryReconfigure
	}

	// This run first, so the boundary lands on the unit that carries the anomaly.
	// The units ahead of the IDR go through drop rather than simply off the end of
	// a slice: a restart routinely restates its parameter sets, and on a mux that
	// leads with audio the frame carrying them is one of these.
	held := s.take(track)
	for _, ahead := range held[:idr] {
		s.drop(ahead)
	}
	if !s.release(ctx, held[idr:], boundary, out) {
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
// downstream, unless it belongs to no Interval or the plausibility clamp refuses
// it.
//
// **Before the Interval opened.** An Interval opens at its anchor's grid
// boundary — api.IntervalOpened.Opened *is* Anchor.At, and the Interval before it
// closed at exactly that instant, so the two partition the timeline with no
// overlap and no hole. ADR-0002 snaps that boundary *down* from the anchoring
// IDR's arrival, so a unit whose own timestamp precedes that IDR's maps below the
// boundary: into the Interval that has just closed, whose anchor is the one this
// stage abandoned. Nothing can place it. The old anchor is gone and the new one
// puts it outside its own Interval, so it is dropped, on whichever track it
// arrived — which is the general form of the rule reanchor already applies to the
// anchoring run and replay to a leading partial GOP.
//
// The cost of not doing it was measured on a live channel rather than reasoned
// about. Audio leads video by about one frame at an encoder restart (TIME-4's
// interleaving), so the first post-restart AAC frame landed one grid cell below
// the new Interval's first position; the packager opened that cell and wrote the
// single frame into it as a whole segment — 420 bytes, one moof, one sample — and
// the media playlist advertised those 21 ms as #EXTINF:2.000, unmarked, on the
// *old* side of EXT-X-DISCONTINUITY. It also closed that track's missing span one
// position early, so the cell that genuinely was missing went unmarked too.
// hls.js fetched it once and never requested the rendition again: a permanent
// stall with no fatal error and no non-200, in four runs out of four.
//
// At channel start the same arithmetic wrote the same runt one cell below the
// Configuration's first position, where nothing ever advertised it — liveWindow's
// floor is that same anchor — so it cost dead bytes rather than a stall, and was
// invisible for five phases.
//
// Two other shapes were rejected. Clamping the unit up into the Interval's first
// position needs its PTS rewritten (TIME-8 forbids it) or else openSegment
// refuses the segment by name, because a segment's first sample is checked
// against its own presentation bound. Moving EXT-X-DISCONTINUITY down a cell
// instead puts the tag where the anchoring *video* track demonstrably does not
// start, and still advertises 21 ms as two seconds.
//
// **The plausibility clamp.** A 33-bit PTS field is one bitflip away from moving
// a unit hours off the grid, and such a unit must never become the store's
// high-water mark for {configID, track} — every honest segment after it would sit
// below that mark and be refused for the life of the Configuration. So it is
// dropped and counted here. This is deliberately the last line of defense rather
// than the only one: the evidence buffer upstream is what tells a corrupt
// timestamp apart from a real shift, and by the time a unit reaches this clamp
// that question has already been answered against it.
//
// The Interval drop is silent, which is the same reading replay and reanchor
// already take of the units they drop: media from before an Interval opened was
// never that Interval's to produce, and a frame of it per boundary is not an SLI.
// The clamp's refusal is counted, because a unit whose timestamp disagrees with
// its own arrival is a fact about the feed and this is the only place that sees
// it.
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

	if gridTime < s.grid.TicksSince(s.anchor.At, trackGrid.Timescale) {
		s.drop(unit)
		return false, true
	}

	if drift, judgeable := s.drift(unit, trackGrid); judgeable &&
		drift > TicksIn(s.options.plausibilityTolerance(), trackGrid.Timescale) {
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
	s.placedOn(unit)
	return true, true
}

// emit hands one placed unit downstream, or holds it while the wall clock is
// still short of the grid position it landed on.
//
// **What holding is for.** A feed delivered faster than it plays places media at
// positions the clock has not reached — sixteen seconds of media in four seconds
// of arrival puts the newest frame twelve seconds in the future — and every one
// of those positions is then *published*: written to the store, advertised in a
// manifest, and counted as this Configuration's. A restart is what turns that
// into a defect. Its anchor is snapped from the resumed IDR's wall-clock arrival
// (ADR-0002), which is behind those positions, so the resuming Interval writes
// into cells the closed one already owns and the store refuses them one at a
// time. Measured live, 2026-08-26: `a-main segment 893888384 follows 893888387`,
// hls.js fatal, dash.js frozen for a whole forty-second window.
//
// **Why a queue and not a clamp.** The unit's grid position is not wrong — TIME-8
// forbids rewriting the PTS that produced it, and the position is exactly where
// this media belongs. It is only early. So it waits, in arrival order, and goes
// out unchanged. Nothing here reports an SLI: a unit waiting for its own position
// is content, not a feed whose timestamps disagree with when they arrived.
//
// **Why the order is safe.** Grid time rises with PTS and the clock only moves
// forward, so a unit whose position the clock has reached can never sit behind
// one whose position it has not: releasing from the front and stopping at the
// first that is not ready preserves both the arrival order the merge produced and
// the per-track order the store's monotonic cursor requires.
//
// **Why the comparison is strict.** A unit whose grid instant is exactly the
// clock is the first unit of the position the clock has just entered, and
// ADR-0002 snaps a re-anchor *down* to that same boundary — so on a feed whose
// arrivals land on grid boundaries, releasing it is the difference between an
// Interval about to close opening the very position the next one will anchor at
// and not. Off a boundary the two do share that one cell, and what makes that
// safe rather than a refusal is that nothing can have completed it yet: the
// arithmetic is in internal/timing's pace_test.go, on
// TestAClosedIntervalPublishesNothingAboveWhereTheResumingOneAnchored.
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
		if !s.release(ctx, s.take(track), BoundaryNone, out) {
			return
		}
	}
	s.discardPaced()
}
