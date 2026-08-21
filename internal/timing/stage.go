package timing

import (
	"context"
	"errors"
	"fmt"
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

	// Boundary is whether this unit opens a discontinuity boundary. Phase 1 emits
	// BoundaryNone throughout; the evidence buffer and ADR-0008's classifier
	// arrive with the discontinuity work.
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
}

// defaultMaxHeld is generous against interleaving and tight against amplification:
// two video frames plus whatever audio rides between them is a handful of units,
// and a stream that has not produced an IDR and a second frame within this many
// units is not a stream this channel can package.
const defaultMaxHeld = 512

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

	// lastVideoPTS and lastStep are the frame-rate detection's whole state. The
	// rate is the exact reduced ratio of the source timescale to the step between
	// two consecutive frames — but it is locked only when two consecutive steps
	// agree, because the first step off a mid-GOP join or a container boundary is
	// routinely not a frame duration at all, and a rate read off that one step
	// yields a frame duration the grid cannot express.
	lastVideoPTS int64
	haveVideoPTS bool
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

	grid  Grid
	built bool

	anchor Anchor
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
		if s.anchored && s.haveVideoPTS {
			s.observeRate(unit.PTS)
		}
		s.lastVideoPTS, s.haveVideoPTS = unit.PTS, true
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
const maxRateSteps = 8

// observeRate turns the inter-frame step into the Configuration's grid, once two
// consecutive steps agree.
//
// It runs once: the rate is locked with the grid, and a settled change to it is a
// new Configuration rather than an adjustment (ADR-0008).
func (s *stage) observeRate(pts int64) {
	step := pts - s.lastVideoPTS
	if step <= 0 {
		// A repeated or reordered timestamp says nothing about the rate.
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

// send places one unit on the grid and hands it downstream.
func (s *stage) send(ctx context.Context, unit api.MediaUnit, out chan<- GridUnit) bool {
	trackGrid, known := s.tracks[unit.TrackID]
	if !known {
		return true
	}

	gridTime := s.anchor.GridTime(s.grid, unit.PTS, trackGrid.Timescale)
	placed := GridUnit{
		Unit:     unit,
		Grid:     s.grid,
		Anchor:   s.anchor,
		Segment:  trackGrid.Segment(gridTime),
		GOP:      s.gopOf(unit.TrackID),
		Boundary: BoundaryNone,
	}

	select {
	case <-ctx.Done():
		return false
	case out <- placed:
		return true
	}
}
