package timingshapes

import (
	"math"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The user guide's clauses Outside cites, by the names its "Input
// requirements" section gives them, a table row's first cell or a bold bullet:
// TestOutsideCitesTheUserGuidesClauses holds them there (dev-1650).
const (
	jitterClause     = "Jitter"
	videoAudioClause = "Video and audio share one timestamp alignment"
	alignmentClause  = "Rendition alignment"
)

var guideClauses = []string{jitterClause, videoAudioClause, alignmentClause}

// Outside says why a feed is outside the input contract, or "" when the
// contract covers it: the domain of laws 1a, 1b, 4, 5 and 8, while laws 2, 3,
// 6 and 7 and monotonic hold on every input (dev-1256; docs/user-guide.md "Input
// requirements"). Each reason is a predicate on what the feed sent, never on
// what a run made of it, and names the clause or the issue that puts the feed
// out. Accepted limits a law states for itself (dev-1446's restarts, law 5) stay
// with that law.
func (f Feed) Outside() string {
	units := f.Units()
	for _, u := range units {
		if u.TrackID != Audio && 2*abs(u.Jitter) > f.LegFrameTicks(u.TrackID) {
			return "a frame jittered past half a frame (the guide's " + jitterClause + " clause)"
		}
	}
	// The user guide's videoAudioClause, from ADR-0012's amendment of
	// 2026-10-04: "the inputs of a channel must share a clock, as they must
	// share GOP and timestamp alignment".
	if f.StepAt >= 0 && f.Audio && f.StepAudio != f.Legs[0].Stepped {
		return "video and audio step apart (the guide's " + videoAudioClause + " clause; ADR-0012's 2026-10-04 amendment)"
	}
	if f.OutOfBand(units) {
		return "a rendition outside the band (the guide's " + alignmentClause + " row; dev-1262, dev-1476)"
	}
	// A rendition that starts the packager's grace (timing.DeadlineGraceSegments,
	// two segments) or more behind the instant its first unit maps to, or more
	// than DriftTolerance ahead of it until dev-1794, the snap of the reference's
	// anchor included, is refused rather than placed (dev-1459).
	if f.Lag != nil {
		ref := f.Lag(f.Reference(), 0)
		snap := Epoch.Add(f.Phase+ref).Sub(time.Unix(0, 0)) % f.Segment
		for _, leg := range f.Legs[1:] {
			if off := snap + f.Lag(leg.ID, 0) - ref; off >= 2*f.Segment || -off > f.Policy().DriftTolerance {
				return "a rendition starting two segments or more behind its map, or more than half a segment ahead (the guide's " +
					alignmentClause + " row; dev-1459, dev-1794)"
			}
		}
	}
	// Audio ahead of its video is placed on the channel's first map up to one
	// segment plus DriftTolerance, the anchor's margin (dev-1465).
	if lead := f.audioLead(); f.Audio && (lead > f.Segment+f.Policy().DriftTolerance || -lead > f.Policy().DriftTolerance) {
		return "audio arriving more than a segment and a half ahead of its video, or more than half a segment behind it (dev-1109, dev-1263, dev-1465)"
	}
	return ""
}

// audioLead is audio's lead on its video at media 0 as the feed sends it:
// AudioLead and each track's Lag, read as the sibling predicate reads them
// (dev-1770), less its snap: the snap is common to both tracks, so it cancels in
// audio against its video. Under Reorder the video presents its Reorder
// frames past its arrival, so the audio leads by that much less.
func (f Feed) audioLead() time.Duration {
	lead := f.AudioLead - time.Duration(int64(f.Reorder)*int64(time.Second)*f.Rate.Den/f.Rate.Num)
	if f.Lag != nil {
		lead += f.Lag(f.Reference(), 0) - f.Lag(Audio, 0)
	}
	return lead
}

// OutOfBand is whether a rendition's keyframe leaves the band, as the user
// guide's alignment row states it: more than half a frame of the reference
// early, or one of the rendition's own frames or more late, a frame being, on
// a millisecond clock, the frame as the clock stamps it (33 ms at 29.97 fps;
// dev-1476). A rendition that steps apart from the reference is outside only
// where the step takes its keyframes out of it.
func (f Feed) OutOfBand(units []Unit) bool {
	for track, offsets := range f.KeyframeOffsets(units) {
		for _, rel := range offsets {
			if 2*float64(rel) < -f.FrameTicks() || float64(rel) >= f.stampedFrame(track) {
				return true
			}
		}
	}
	return false
}

// stampedFrame is one frame of track as its clock stamps it, in source ticks:
// the whole quanta of the clock one frame spans.
func (f Feed) stampedFrame(track api.TrackID) float64 {
	quantum := float64(max(f.Clock, 1))
	return math.Floor(f.LegFrameTicks(track)/quantum) * quantum
}

// KeyframeOffsets is, for each rendition but the reference, how far each of
// its keyframes is stamped from the reference's keyframe of the same instant,
// in source ticks, as the units carry them (skew, step, jitter and the
// clock's cut together).
func (f Feed) KeyframeOffsets(units []Unit) map[api.TrackID][]int64 {
	instant := func(u Unit) float64 { return float64(u.Frame) * f.LegFrameTicks(u.TrackID) }
	reference := map[float64]int64{}
	for _, u := range units {
		if u.TrackID == f.Reference() && u.RandomAccess && u.Frame >= 0 {
			reference[instant(u)] = u.PTS
		}
	}
	out := map[api.TrackID][]int64{}
	for _, u := range units {
		if u.TrackID == f.Reference() || u.TrackID == Audio || !u.RandomAccess {
			continue
		}
		if pts, both := reference[instant(u)]; both {
			out[u.TrackID] = append(out[u.TrackID], u.PTS-pts)
		}
	}
	return out
}

// Clause is one row of the clause → predicate → law → shape index (dev-1679,
// dev-1683): a clause of REQUIREMENTS.md's TIME table, or a predicate of the
// input contract (docs/timing/predicates.md's C1–C16, PR dev-1673, whose IDs are
// held here), with the oracle's laws and the stage's invariants that judge it
// and the named shapes that carry it. None says why no law or shape can reach
// a clause. TestTheClauseIndexIsGathered holds every row.
type Clause struct {
	ID     string
	Laws   []string // laws "1a" … "10" and "monotonic", invariants "A1" … "E2"
	Shapes []string // named shapes, by the start of their Name
	None   string
}

// Clauses is the index: the TIME rows, less those REQUIREMENTS.md lists as
// having no code anchor (unbuilt, so no law can judge them), then C1 to C16.
var Clauses = []Clause{
	{ID: "TIME-1", Laws: []string{"7", "8", "A1", "E1"}, Shapes: []string{"dev-1258"}},
	{ID: "TIME-2", None: "the video timescale is the grid's constant; no shape varies it"},
	{ID: "TIME-3", Laws: []string{"A1", "1a", "4"}, Shapes: []string{"dev-1467", "RTMP 29.97", "OBS 59.94"}},
	{ID: "TIME-4", Laws: []string{"5", "C2"}, Shapes: []string{"dev-1102", "dev-1470", "dev-1898", "dev-1465"}},
	{ID: "TIME-5", Laws: []string{"1a", "1b"}, Shapes: []string{"camera", "dev-1106"}},
	{ID: "TIME-6", None: "a new Configuration is the channel's, not the stage's; no shape announces one"},
	{ID: "TIME-8", Laws: []string{"1a", "1b", "2", "4", "6", "A2", "A5", "B3", "D1", "E2"},
		Shapes: []string{"dev-1103", "dev-1121", "dev-1384", "sub-half-frame step", "IDR 200 alone", "dev-1472", "dev-1700", "dev-1793", "a feed joining mid-GOP"}},
	{ID: "TIME-9", Laws: []string{"A1"}, Shapes: []string{"dev-1258"}},
	{ID: "TIME-10", None: "the host's clock is every shape's Epoch; no shape varies it"},
	{ID: "TIME-11", None: "the input clock is the wall clock less the input's queued age; no shape has a queue"},
	{ID: "C1", Laws: []string{"1a", "1b"}, Shapes: []string{"dev-1103", "IDR 200 alone", "keyframes 2000 ticks late", "dev-1793"}},
	{ID: "C2", Laws: []string{"1a", "4"}, Shapes: []string{"RTMP 29.97", "OBS 59.94", "dev-1106"}},
	{ID: "C3", Laws: []string{"2", "4"}, Shapes: []string{"dev-1384", "sub-half-frame step", "dev-1121", "dev-1472", "dev-1700", "dev-1937", "dev-1936"}},
	{ID: "C4", Laws: []string{"1a", "4", "6", "C3"},
		Shapes: []string{"dev-1100", "dev-1104", "dev-1086", "a leg constantly", "the reference alone", "one leg alone", "dev-1459"}},
	{ID: "C5", Laws: []string{"2", "4", "9", "10", "C1", "C2"}, Shapes: []string{"dev-1137", "dev-186", "dev-2113", "dev-2124"}},
	{ID: "C6", Laws: []string{"2", "5"}, Shapes: []string{"dev-1102"}},
	{ID: "C7", Laws: []string{"1a", "4"}, Shapes: []string{"hole on the lattice"}},
	{ID: "C8", Laws: []string{"1a"}, Shapes: []string{"camera"}},
	{ID: "C9", Laws: []string{"A1", "1a", "4"}, Shapes: []string{"dev-1467"}},
	{ID: "C10", Laws: []string{"A1"}, Shapes: []string{"dev-1258"}},
	{ID: "C11", Laws: []string{"5", "C2"}, Shapes: []string{"dev-1470", "dev-1898", "dev-1121", "dev-1465", "dev-2138", "dev-2168"}},
	{ID: "C12", Laws: []string{"2", "7"}},
	{ID: "C13", Laws: []string{"1a", "2", "4", "5", "6", "monotonic"}}, // Fuzz's reorder (dev-1625); on an arrival step, the stage refuses B-frames behind their P, but for a double-rate leg's step back (dev-2019)
	{ID: "C14", None: "no shape sends a unit 60 s off its arrival"},
	{ID: "C15", Laws: []string{"1a"}},
	{ID: "C16", Laws: []string{"A3", "A4"}, Shapes: []string{"dev-1100", "dev-1106"}},
}

// SpecRed is a known defect's red (dev-1679): the clause of the contract it
// departs from, one law or invariant its shape is red under, recorded by an
// ExpectedRed entry of the issue, and the named shapes that entry records.
type SpecRed struct{ Issue, Clause, Law, Shape string }

// SpecReds is each such red that the oracle alone does not see, one row per law
// its shape is red under. There is none today.
var SpecReds = []SpecRed{}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// larger is whichever of a and b is the further from zero.
func larger(a, b float64) float64 {
	if abs(b) > abs(a) {
		return b
	}
	return a
}
