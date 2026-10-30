package timingshapes

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// encode's audio. Arrival carries on, as the wall clock does.
type Restart struct {
	At, Delay, Tail int
	Offset          int64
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
	Jitter float64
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
// position opens on an IDR (TIME-9's decided case; #1258).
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
	restartAt := math.Inf(1)
	if f.Restart != nil {
		restartAt = float64(f.Restart.At) * frame
	}
	arrive := func(track api.TrackID, t float64) time.Time {
		media := time.Duration(t * float64(time.Second) / float64(f.Source))
		at := Epoch.Add(f.Phase + media)
		if f.Lag != nil {
			at = at.Add(f.Lag(track, media))
		}
		if track == Audio {
			at = at.Add(-f.AudioLead)
		}
		return at
	}

	var units []Unit
	add := func(track api.TrackID, n int, slot, raw, jitter float64, randomAccess bool, arrival time.Time) {
		pts := cut(raw)
		units = append(units, Unit{
			MediaUnit: api.MediaUnit{TrackID: track, PTS: pts, DTS: pts, RandomAccess: randomAccess, ArrivalTS: arrival},
			Frame:     n, Offset: float64(pts) - slot, Jitter: float64(pts) - (raw - jitter),
		})
	}
	for _, leg := range f.Legs {
		step, gop := f.legFrame(leg), f.GOP
		if leg.Double {
			gop *= 2
		}
		for n := 0; float64(n)*step < float64(f.Frames)*frame; n++ {
			t := float64(n) * step
			if inHole(t) {
				continue
			}
			slot, idr := t*drift, n%gop == 0
			if t >= restartAt {
				since := t - restartAt
				slot = float64(f.Restart.Offset) + since*drift
				idr = int(math.Round(since/step))%gop == 0
			}
			raw := slot + float64(leg.Skew) + float64(leg.Jitter[n]) + stepped(t, leg.Stepped && t < restartAt)
			add(leg.ID, n, slot, raw, float64(leg.Jitter[n]), idr, arrive(leg.ID, t))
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
			add(Audio, m, slot, slot+stepped(t, f.StepAudio), 0, true, arrive(Audio, t))
		}
		if r := f.Restart; r != nil {
			back := restartAt + float64(r.Delay)*frame
			for i := range r.Tail {
				t := restartAt + float64(i)*a
				add(Audio, -1-i, t*drift, t*drift, 0, true, arrive(Audio, back))
			}
			first := int(math.Ceil(float64(r.Delay) * frame / a))
			for m := first; restartAt+float64(m)*a < float64(f.Frames)*frame; m++ {
				since := float64(m) * a
				slot := float64(r.Offset) + since*drift
				add(Audio, m, slot, slot, 0, true, arrive(Audio, restartAt+since))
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
			t := float64(u.Frame) * f.LegFrameTicks(u.TrackID)
			if !flagged[u.TrackID] && t >= after {
				u.Discontinuity, flagged[u.TrackID] = true, true
			}
		}
	}
	return units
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
	}
	if f.Order != nil {
		parts = append(parts, fmt.Sprintf("order %v", f.Order))
	}
	return strings.Join(parts, "; ")
}
