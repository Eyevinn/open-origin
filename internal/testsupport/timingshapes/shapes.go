package timingshapes

import (
	"cmp"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// MPEGTS is the 90 kHz clock a transport stream counts in, the source clock of
// every shape but the ones stamped in milliseconds.
const MPEGTS = 90000

// Epoch is the wall-clock instant every shape's arrivals count from.
var Epoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

// Track names. The reference is the first declared leg.
const (
	V1080 api.TrackID = "v1080"
	V720  api.TrackID = "v720"
	V540  api.TrackID = "v540"
	Audio api.TrackID = "a-main"
)

// Leg is one video rendition of a Feed.
type Leg struct {
	ID api.TrackID
	// Double is twice the reference's rate, its GOP twice as many frames: a
	// 50 fps leg beside 25 fps ones.
	Double bool
	// Skew is the leg's own mux phase on every timestamp, in source ticks.
	Skew int64
	// Stepped legs take the Feed's Step.
	Stepped bool
	// Jitter moves the leg's own frame n by Jitter[n] source ticks, alone.
	Jitter map[int]int64
}

// Restart is the encoder starting again: from the reference frame At on every
// track counts from Offset (an IDR at At), video alone for Delay frames, then
// Tail AAC frames of the retired encode on its own timeline, then the new
// encode's audio. Arrival carries on, as the wall clock does. Legs names the
// video legs that restart, nil for every leg; a leg not named keeps counting
// (dev-2113's reference restarting alone). The audio always restarts.
type Restart struct {
	At, Delay, Tail int
	Offset          int64
	Legs            []api.TrackID
}

// Restarts is whether track restarts with the feed's Restart: the audio, and
// each leg Legs names or every leg.
func (f Feed) Restarts(track api.TrackID) bool {
	return f.Restart != nil && (track == Audio || f.Restart.Legs == nil || slices.Contains(f.Restart.Legs, track))
}

// Feed is one shape: what a source sent and how it arrived.
type Feed struct {
	Name, Family string

	// Source is the timescale timestamps count in (MPEGTS, or 1000 for a
	// millisecond clock), and Clock, when above one, the quantum every
	// timestamp is cut to in it (90: a 1 kHz clock on a 90 kHz transport),
	// rounded when Round, else truncated.
	Source, Clock int64
	Round         bool

	// Rate is the reference's nominal frame rate, Declared whether the channel
	// states it, and PPM how far the source's timestamps run off it.
	Rate     api.Rational
	Declared bool
	PPM      float64

	GOP     int           // reference frames between cadence IDRs
	Segment time.Duration // d
	Frames  int           // reference frames
	Legs    []Leg         // video; Legs[0] is the reference
	Audio   bool          // one AAC track, 1024 samples at 48 kHz

	// From the reference frame StepAt on, every stepped leg's timestamps, and
	// the audio's when StepAudio, move by Step. StepAt < 0 is no step.
	StepAt    int
	Step      int64
	StepAudio bool

	// Hole is the reference frames [Hole[0], Hole[0]+Hole[1]) never sent, on
	// any track, and Resumed flags the first unit after it on each track as a
	// resumed session's (api.MediaUnit.Discontinuity).
	Hole    [2]int
	Resumed bool

	Restart *Restart

	// Arrival of media instant t is Epoch + Phase + t + Lag(track, t), and
	// the audio's AudioLead earlier than that. Units of one instant arrive in
	// Order (legs by ID), the legs in declaration order and the audio last
	// when Order is nil.
	Phase     time.Duration
	Lag       func(track api.TrackID, media time.Duration) time.Duration
	AudioLead time.Duration
	Order     []api.TrackID

	// Paced is a stage that paces to arrival, as a live ingest's does.
	Paced bool

	// Inherited is the door whose timeline the units carry, TFDT or PDT, or
	// "" for an arrival-time stage's feed (FuzzInherited). Its timestamps
	// count from the whole d at or before Epoch on the Unix epoch's grid,
	// as a wall-clock encoder's tfdt and a PDT do, and every unit of one
	// segment of its track arrives at one instant, Phase after the
	// segment's end on that grid (the audio AudioLead earlier), or, inside
	// Stall, at the stall's last segment's: a video fragment is a whole
	// segment on both doors, and hls-pull stamps every unit of an item with
	// its fetch instant. On PDT, a unit at or before a decode time its track
	// already offered is never delivered: the door drops a backward PDT
	// step's overlap (internal/ingest/hlspull.go, dev-1342).
	Inherited string
	// Stall is the segments [Stall[0], Stall[0]+Stall[1]) an inherited
	// feed's origin delivers together.
	Stall [2]int

	// Reorder is the B-frames between each pair of a closed GOP's anchor
	// frames (dev-1625): every video leg is sent in decode order, I P B B P B B
	// at two, a GOP's tail shorter than a group in presentation order. Each
	// decode slot carries the DTS, the arrival and the jitter, step, hole and
	// restart its frame carried unreordered, and presents its frame n Reorder
	// reference frames later than n's slot, on every leg alike so that the
	// ladder stays aligned. The audio is not reordered, so its PTS sits Reorder
	// frames behind the video's of the same instant, where a real muxer delays
	// both.
	Reorder int
}

// The doors whose timeline a Feed can carry (Feed.Inherited): CMAF-Ingest
// on its fragments' tfdt and hls-pull on its segments' program-date-time.
const (
	TFDT = "cmaf-ingest-tfdt"
	PDT  = "hls-program-date-time"
)

// FuzzInherited draws one shape of the family from r as a door that inherits
// its timeline delivers it (dev-1681): Fuzz's shape on TFDT or PDT, less what
// those doors refuse and with what they add.
//
//   - no millisecond clock and no drift: a door's tfdt counts in its own
//     timescale, and drift is outside the PDT anchor's contract (dev-1314).
//   - every video keyframe on its slot and no sibling skewed: both doors
//     refuse a video fragment off d·N (RefusedOffGrid, RefusedPDTOffGrid).
//     The frames between keep their jitter.
//   - a hole is whole segments from a segment's first frame: a door delivers
//     a segment or nothing.
//   - a step is the timeline's, a whole d from -2 to +3, from a segment's first
//     frame, on the legs Fuzz stepped, the audio and the reorder each on a draw
//     of its own: a video segment a part of d off is refused. The reorder
//     replaces Fuzz's, so no inherited shape moved with dev-2019's. A leg stepping
//     apart from the reference is a ladder from several encoders, which neither
//     door refuses and TIME-8 aligns on the reference rendition only. Audio
//     stepping apart from the video is outside the contract (Outside) of laws
//     1a, 1b, 4, 5 and 8, and in the domain of laws 2, 6, monotonic and
//     C4, which is every input (dev-1771).
//   - delivery: each segment at most 2·d after its end, the grace of
//     hls-pull's deadline d·(N+1) + 2·d past which nothing is offered, the
//     video's and the audio's delays drawn apart; a third of shapes with two
//     or three segments stalled and delivered together within it.
func FuzzInherited(r *rand.Rand, family string) Feed {
	f := Fuzz(r, family)
	f.Inherited = []string{TFDT, PDT}[r.Intn(2)]
	f.Clock, f.Round, f.PPM = 0, false, 0
	d, _ := f.SegmentTicks(f.Source)
	perD := int(int64(f.Segment) * f.Rate.Num / (int64(time.Second) * f.Rate.Den))
	onSegment := func(frame int) int { return (frame + perD - 1) / perD * perD }
	for i := range f.Legs {
		leg := &f.Legs[i]
		gop := f.GOP
		if leg.Double {
			gop *= 2
		}
		leg.Skew = 0
		for n := range leg.Jitter {
			if n%gop == 0 {
				delete(leg.Jitter, n)
			}
		}
	}
	if f.Hole[1] > 0 {
		f.Hole = [2]int{onSegment(f.Hole[0]), max(perD, (f.Hole[1]+perD/2)/perD*perD)}
	}
	if f.StepAt >= 0 {
		f.StepAt, f.Step, f.StepAudio = onSegment(f.StepAt), []int64{-2, -1, 1, 2, 3}[r.Intn(5)]*d, r.Intn(2) == 0
		f.Reorder = 0
		if r.Intn(2) == 0 {
			f.Reorder = 2
		}
	}
	budget := 2 * f.Segment
	if r.Intn(3) == 0 {
		f.Stall = [2]int{(3*f.GOP + r.Intn(3*f.GOP)) / perD, 2 + r.Intn(2)}
		budget -= time.Duration(f.Stall[1]-1) * f.Segment
	}
	delay := func() time.Duration {
		return time.Duration(r.Int63n(int64(budget/time.Millisecond)+1)) * time.Millisecond
	}
	f.Phase, f.AudioLead = delay(), 0
	if f.Audio {
		f.AudioLead = f.Phase - delay()
	}
	return f
}

// Unit is one unit of a Feed with what the shape knows about it.
type Unit struct {
	api.MediaUnit
	// Frame is the unit's index on its own track's lattice.
	Frame int
	// Offset is its timestamp's distance from its slot, in source ticks:
	// skew, jitter, step, clock cut and drift together.
	Offset float64
	// Jitter is the part of Offset that does not last: the frame's own
	// jitter and the clock cut, without the skew, the step or the drift.
	// Under Reorder both are its decode slot's, from its slot moved by Reorder,
	// and the clock cuts its PTS and its DTS apart: Jitter is the larger of
	// the two stamps' (a DTS the stage reads as a step at half a frame).
	Jitter float64
	// decode is the unit's index on its track in decode order: Frame, but
	// under Reorder.
	decode int
}

// Reference is the leg the channel declares ReferenceVideo.
func (f Feed) Reference() api.TrackID { return f.Legs[0].ID }

// FrameTicks is one reference frame in source ticks, exactly where the rate
// allows and to a float's precision where it does not (59.94 at 90 kHz).
func (f Feed) FrameTicks() float64 {
	return float64(f.Source) * float64(f.Rate.Den) / float64(f.Rate.Num)
}

// legFrame is one frame of leg in source ticks.
func (f Feed) legFrame(leg Leg) float64 {
	if leg.Double {
		return f.FrameTicks() / 2
	}
	return f.FrameTicks()
}

// LegFrameTicks is one frame of the named leg in source ticks; audio's is one
// AAC frame.
func (f Feed) LegFrameTicks(track api.TrackID) float64 {
	for _, leg := range f.Legs {
		if leg.ID == track {
			return f.legFrame(leg)
		}
	}
	return f.aacFrame()
}

func (f Feed) aacFrame() float64 { return float64(f.Source) * 1024 / 48000 }

// GOPDuration is one cadence GOP of the reference.
func (f Feed) GOPDuration() time.Duration {
	return time.Duration(int64(f.GOP) * int64(time.Second) * f.Rate.Den / f.Rate.Num)
}

// DividesD is whether d is a whole number of cadence GOPs, so that every
// position opens on an IDR (TIME-9's decided case; dev-1258).
func (f Feed) DividesD() bool {
	gop := f.GOPDuration()
	return gop > 0 && f.Segment%gop == 0
}

// IDRAt is whether reference frame n is a cadence IDR.
func (f Feed) IDRAt(n int) bool { return n%f.GOP == 0 }

// Units renders the feed in arrival order.
func (f Feed) Units() []Unit {
	frame := f.FrameTicks()
	inHole := func(t float64) bool {
		return f.Hole[1] > 0 && t >= float64(f.Hole[0])*frame && t < float64(f.Hole[0]+f.Hole[1])*frame
	}
	stepped := func(t float64, takes bool) float64 {
		if takes && f.StepAt >= 0 && t >= float64(f.StepAt)*frame {
			return float64(f.Step)
		}
		return 0
	}
	cut := func(raw float64) int64 {
		v := int64(math.Floor(raw))
		if f.Clock > 1 {
			if f.Round {
				v = int64(math.Floor((raw+float64(f.Clock)/2)/float64(f.Clock))) * f.Clock
			} else {
				v = int64(math.Floor(raw/float64(f.Clock))) * f.Clock
			}
		}
		return v
	}
	drift := 1 + f.PPM/1e6
	// An inherited feed's timeline starts on the whole d at or before Epoch,
	// at start, and its segments are d long; an arrival-time feed's has none.
	var base int64
	start, segment := Epoch.Add(f.Phase), math.Inf(1)
	if f.Inherited != "" {
		d, _ := f.SegmentTicks(f.Source)
		base = Epoch.Unix() * f.Source / d * d
		start = start.Add(-time.Duration((Epoch.Unix()*f.Source - base) * int64(time.Second) / f.Source))
		segment = float64(d)
	}
	restartAt := math.Inf(1)
	if f.Restart != nil {
		restartAt = float64(f.Restart.At) * frame
	}
	arrive := func(track api.TrackID, t float64) time.Time {
		if s := math.Floor(t / segment); f.Inherited != "" {
			if s >= float64(f.Stall[0]) && s < float64(f.Stall[0]+f.Stall[1]) {
				s = float64(f.Stall[0] + f.Stall[1] - 1)
			}
			t = (s + 1) * segment
		}
		media := time.Duration(t * float64(time.Second) / float64(f.Source))
		at := start.Add(media)
		if f.Lag != nil {
			at = at.Add(f.Lag(track, media))
		}
		if track == Audio {
			at = at.Add(-f.AudioLead)
		}
		return at
	}

	var units []Unit
	offered := map[api.TrackID]int64{}
	// add sends the unit decoded d-th, stamped raw, presenting frame n by
	// presented ticks past it.
	add := func(track api.TrackID, n, d int, slot, raw, presented, jitter float64, randomAccess bool, arrival time.Time) {
		pts, dts := cut(raw+presented), cut(raw)
		if last, seen := offered[track]; f.Inherited == PDT && seen && dts <= last {
			return
		}
		offered[track] = dts
		jitter = larger(float64(pts)-(raw+presented-jitter), float64(dts)-(raw-jitter))
		units = append(units, Unit{
			MediaUnit: api.MediaUnit{TrackID: track, PTS: base + pts, DTS: base + dts, RandomAccess: randomAccess,
				ArrivalTS: arrival},
			Frame: n, Offset: float64(pts) - (slot + presented), Jitter: jitter, decode: d,
		})
	}
	for _, leg := range f.Legs {
		step, gop := f.legFrame(leg), f.GOP
		if leg.Double {
			gop *= 2
		}
		legRestart := restartAt
		if !f.Restarts(leg.ID) {
			legRestart = math.Inf(1)
		}
		var idrs []bool
		for n := 0; float64(n)*step < float64(f.Frames)*frame; n++ {
			if t := float64(n) * step; t >= legRestart {
				idrs = append(idrs, int(math.Round((t-legRestart)/step))%gop == 0)
			} else {
				idrs = append(idrs, n%gop == 0)
			}
		}
		for d, n := range Presentation(idrs, f.Reorder) {
			t := float64(d) * step
			if inHole(t) {
				continue
			}
			slot := t * drift
			if t >= legRestart {
				slot = float64(f.Restart.Offset) + (t-legRestart)*drift
			}
			raw := slot + float64(leg.Skew) + float64(leg.Jitter[d]) + stepped(t, leg.Stepped && t < legRestart)
			presented := (float64(n-d)*step + float64(f.Reorder)*frame) * drift
			add(leg.ID, n, d, slot, raw, presented, float64(leg.Jitter[d]), idrs[d], arrive(leg.ID, t))
		}
	}
	if f.Audio {
		a := f.aacFrame()
		for m := 0; float64(m)*a < float64(f.Frames)*frame; m++ {
			t := float64(m) * a
			if inHole(t) {
				continue
			}
			if t >= restartAt {
				break
			}
			slot := t * drift
			add(Audio, m, m, slot, slot+stepped(t, f.StepAudio), 0, 0, true, arrive(Audio, t))
		}
		if r := f.Restart; r != nil {
			back := restartAt + float64(r.Delay)*frame
			for i := range r.Tail {
				t := restartAt + float64(i)*a
				add(Audio, -1-i, -1-i, t*drift, t*drift, 0, 0, true, arrive(Audio, back))
			}
			first := int(math.Ceil(float64(r.Delay) * frame / a))
			for m := first; restartAt+float64(m)*a < float64(f.Frames)*frame; m++ {
				since := float64(m) * a
				slot := float64(r.Offset) + since*drift
				add(Audio, m, m, slot, slot, 0, 0, true, arrive(Audio, restartAt+since))
			}
		}
	}

	rank := map[api.TrackID]int{Audio: len(f.Legs)}
	for i, leg := range f.Legs {
		rank[leg.ID] = i
	}
	for i, id := range f.Order {
		rank[id] = i
	}
	slices.SortStableFunc(units, func(a, b Unit) int {
		if c := a.ArrivalTS.Compare(b.ArrivalTS); c != 0 {
			return c
		}
		return cmp.Compare(rank[a.TrackID], rank[b.TrackID])
	})
	if f.Resumed && f.Hole[1] > 0 {
		after := float64(f.Hole[0]+f.Hole[1]) * frame
		flagged := map[api.TrackID]bool{}
		for i := range units {
			u := &units[i]
			t := float64(u.decode) * f.LegFrameTicks(u.TrackID)
			if !flagged[u.TrackID] && t >= after {
				u.Discontinuity, flagged[u.TrackID] = true, true
			}
		}
	}
	return units
}

// Presentation is, for each frame of a leg in decode order, the frame it
// presents, given which frames are IDRs: within each closed GOP an anchor
// frame, then the reorder B-frames before it, I P B B P B B at two, and a tail
// shorter than a group in presentation order.
func Presentation(idrs []bool, reorder int) []int {
	out := make([]int, len(idrs))
	for d := range out {
		out[d] = d
	}
	group := reorder + 1
	for start := 0; reorder > 0 && start < len(idrs); {
		end := start + 1
		for end < len(idrs) && !idrs[end] {
			end++
		}
		for g := start + 1; g+group <= end; g += group {
			out[g] = g + reorder
			for j := 1; j <= reorder; j++ {
				out[g+j] = g + j - 1
			}
		}
		start = end
	}
	return out
}

// String names the shape and every value a reader needs to rebuild it.
func (f Feed) String() string {
	var parts []string
	if f.Name != "" {
		parts = append(parts, f.Name)
	}
	parts = append(parts, fmt.Sprintf("%s %d/%d fps on %d Hz", f.Family, f.Rate.Num, f.Rate.Den, f.Source))
	if f.Clock > 1 {
		mode := "truncated"
		if f.Round {
			mode = "rounded"
		}
		parts = append(parts, fmt.Sprintf("cut to %d ticks %s", f.Clock, mode))
	}
	if f.PPM != 0 {
		parts = append(parts, fmt.Sprintf("%+.0f ppm", f.PPM))
	}
	parts = append(parts, fmt.Sprintf("GOP %d, d %v, %d frames, phase %v", f.GOP, f.Segment, f.Frames, f.Phase))
	for _, leg := range f.Legs {
		desc := string(leg.ID)
		if leg.Double {
			desc += " (double rate)"
		}
		if leg.Skew != 0 {
			desc += fmt.Sprintf(" skew %+d", leg.Skew)
		}
		if leg.Stepped {
			desc += " stepped"
		}
		frames := make([]int, 0, len(leg.Jitter))
		for n := range leg.Jitter {
			frames = append(frames, n)
		}
		sort.Ints(frames)
		for _, n := range frames {
			desc += fmt.Sprintf(" frame %d %+d", n, leg.Jitter[n])
		}
		parts = append(parts, desc)
	}
	if f.Audio {
		parts = append(parts, "audio")
	}
	if f.AudioLead != 0 {
		parts = append(parts, fmt.Sprintf("audio arriving %v ahead", f.AudioLead))
	}
	if !f.Declared {
		parts = append(parts, "rate undeclared")
	}
	if f.StepAt >= 0 {
		parts = append(parts, fmt.Sprintf("step %+d from frame %d (audio %t)", f.Step, f.StepAt, f.StepAudio))
	}
	if f.Hole[1] > 0 {
		parts = append(parts, fmt.Sprintf("frames %d..%d missing", f.Hole[0], f.Hole[0]+f.Hole[1]-1))
	}
	if r := f.Restart; r != nil {
		parts = append(parts, fmt.Sprintf("restart at %d to %d, audio %d frames later with a %d-frame tail", r.At, r.Offset, r.Delay, r.Tail))
		if r.Legs != nil {
			parts = append(parts, fmt.Sprintf("only %v and the audio restarting", r.Legs))
		}
	}
	if f.Order != nil {
		parts = append(parts, fmt.Sprintf("order %v", f.Order))
	}
	if f.Inherited != "" {
		parts = append(parts, fmt.Sprintf("inherited on %s, each segment delivered the phase after its end", f.Inherited))
	}
	if f.Stall[1] > 0 {
		parts = append(parts, fmt.Sprintf("segments %d..%d stalled", f.Stall[0], f.Stall[0]+f.Stall[1]-1))
	}
	if f.Reorder > 0 {
		parts = append(parts, fmt.Sprintf("sent in decode order, %d B-frames", f.Reorder))
	}
	return strings.Join(parts, "; ")
}
