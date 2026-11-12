package timingshapes

import (
	"math/rand"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Rates are the frame rates a fuzzed shape is drawn at: every rate a broadcast
// feed carries that the 240000 grid expresses exactly (TIME-2), the NTSC ones
// among them.
var Rates = []api.Rational{
	{Num: 25, Den: 1}, {Num: 30, Den: 1}, {Num: 50, Den: 1}, {Num: 24, Den: 1},
	{Num: 30000, Den: 1001}, {Num: 60000, Den: 1001}, {Num: 24000, Den: 1001},
}

// Families are the fuzzed families, each a kind of input the cut rule names.
// Fuzz also draws AnchorJitter, which law 1b alone draws (#1793), and
// FollowerJitter, which law 1c alone draws, so that no other law's draw moves.
var Families = []string{"jitter", "step", "hole", "ladder", "lead"}

// AnchorJitter is the jitter family's IDRs alone with the anchoring IDR,
// frame 0, jittered too (#1793).
const AnchorJitter = "anchor"

// FollowerJitter is frame 1, or frames 1 and 2, jittered after an anchoring
// IDR on its slot, every other frame on the lattice (#1793, review-1819-r1 B1).
const FollowerJitter = "follower"

// Fuzz draws one shape of the family from r, the rate declared (user,
// 2026-10-28 on #1256): an undeclared rate is #1467's shape, reached on
// Named's shapes alone, so no fuzzed shape reaches rate detection. The ranges are the bounded
// check's families widened along every axis the bound leaves out (formal/SKILL.md
// "Not covered"): other rates, GOPs and d, the grid phase, a millisecond clock,
// ladders whose legs step apart or together in every arrival order, and audio
// arriving ahead of or behind its video.
//
//   - rate: one of Rates; GOP: one or two seconds of frames, or half a second
//     where that is whole; d: one or two GOPs, so every position opens on an IDR.
//   - eight GOPs; GOPs 3 to 5 are where a shape acts.
//   - phase: the first arrival anywhere in one d, plus 50 ms.
//   - a quarter of shapes stamped on a 1 kHz clock, rounded or truncated.
//   - jitter: each judged IDR and the frame after it, or the IDR alone, at an
//     offset within half a frame (the bound's levels, or any tick between), or
//     every frame within a quarter frame.
//   - anchor (AnchorJitter): jitter's IDRs alone, and frame 0, the IDR the
//     stage anchors on, at a non-zero offset within half a frame.
//   - follower (FollowerJitter): frame 1, or frames 1 and 2, at a non-zero
//     offset within half a frame, and nothing else.
//   - step: from a judged IDR, half a GOP before one, or any frame of GOPs 3 to
//     5, by a tick to half a frame, past half a frame to a frame and a half, or
//     two frames to half a GOP, either way; the next IDR and the frame after it
//     jittered as above.
//   - hole: a run of frames inside GOPs 3 to 5, from one frame to two GOPs, the
//     next frame on the lattice (decision 19).
//   - ladder: two or three legs (one at twice the rate where the rate allows),
//     each sibling a quarter frame early to three quarters late of the
//     reference, a step on every leg, the reference alone or one sibling alone,
//     the audio stepping with the reference, and the legs' units of one
//     instant in a random order.
//   - lead: video and audio, the audio arriving up to three seconds ahead of or
//     behind its video (AudioLead); past half a segment either way is #1109's
//     accepted limit, outside the contract (Outside).
func Fuzz(r *rand.Rand, family string) Feed {
	rate := Rates[r.Intn(len(Rates))]
	nominal := int((rate.Num + rate.Den/2) / rate.Den)
	gops := []int{nominal, 2 * nominal}
	if nominal%2 == 0 {
		gops = append(gops, nominal/2)
	}
	gop := gops[r.Intn(len(gops))]
	perD := 1 + r.Intn(2)
	f := Feed{
		Family: family, Source: MPEGTS, Rate: rate, Declared: true, GOP: gop,
		Segment: time.Duration(int64(perD*gop) * int64(time.Second) * rate.Den / rate.Num),
		Frames:  10 * gop, Legs: []Leg{{ID: V720}}, StepAt: -1,
	}
	f.Phase = 50*time.Millisecond + time.Duration(r.Int63n(int64(f.Segment/time.Millisecond)))*time.Millisecond
	if r.Intn(4) == 0 {
		f.Clock, f.Round = 90, r.Intn(2) == 0
	}
	frame := f.FrameTicks()
	half := int64(frame / 2)
	offset := func() int64 {
		if r.Intn(2) == 0 {
			return int64(float64(BoundLevels[r.Intn(len(BoundLevels))]) * frame / float64(boundFrame))
		}
		return r.Int63n(2*half+1) - half
	}
	judged := func() int { return (3 + r.Intn(3)) * gop }
	jitterIDR := func(leg *Leg, idr int) {
		if leg.Jitter == nil {
			leg.Jitter = map[int]int64{}
		}
		if v := offset(); v != 0 && r.Intn(3) > 0 {
			leg.Jitter[idr] = v
		}
		if v := offset(); v != 0 && r.Intn(3) > 0 {
			leg.Jitter[idr+1] = v
		}
	}
	step := func() int64 {
		var size int64
		switch r.Intn(3) {
		case 0:
			size = 1 + r.Int63n(half)
		case 1:
			size = half + 1 + r.Int63n(int64(frame))
		default:
			size = int64(float64(2+r.Intn(max(1, gop/2-1))) * frame)
		}
		if r.Intn(2) == 0 {
			size = -size
		}
		return size
	}
	stepAt := func() int {
		idr := judged()
		switch r.Intn(3) {
		case 0:
			return idr
		case 1:
			return idr - gop/2
		}
		return idr + r.Intn(gop)
	}

	switch family {
	case FollowerJitter:
		f.Audio = r.Intn(2) == 0
		f.Legs[0].Jitter = map[int]int64{}
		for n := range 1 + r.Intn(2) {
			for f.Legs[0].Jitter[1+n] == 0 {
				f.Legs[0].Jitter[1+n] = offset()
			}
		}
	case "jitter", AnchorJitter:
		f.Audio = r.Intn(2) == 0
		if family == "jitter" && r.Intn(4) == 0 {
			quarter := int64(frame / 4)
			f.Legs[0].Jitter = map[int]int64{}
			for n := range f.Frames {
				f.Legs[0].Jitter[n] = r.Int63n(2*quarter+1) - quarter
			}
			break
		}
		alone := family == AnchorJitter || r.Intn(3) == 0
		for _, idr := range []int{3 * gop, 4 * gop, 5 * gop} {
			jitterIDR(&f.Legs[0], idr)
			if alone {
				delete(f.Legs[0].Jitter, idr+1)
			}
		}
		for family == AnchorJitter && f.Legs[0].Jitter[0] == 0 {
			f.Legs[0].Jitter[0] = offset()
		}
	case "step":
		f.Audio = r.Intn(2) == 0
		f.StepAt, f.Step, f.StepAudio = stepAt(), step(), r.Intn(2) == 0
		f.Legs[0].Stepped = true
		jitterIDR(&f.Legs[0], f.StepIDR()+gop)
	case "hole":
		f.Audio = r.Intn(2) == 0
		first := 3*gop + r.Intn(3*gop)
		f.Hole = [2]int{first, 1 + r.Intn(min(2*gop, 6*gop-first))}
	case "ladder":
		f.Audio = true
		f.Legs = []Leg{{ID: V1080}, {ID: V720}}
		if r.Intn(2) == 0 {
			f.Legs = append(f.Legs, Leg{ID: V540})
		}
		if rate.Num <= 30*rate.Den && r.Intn(3) == 0 {
			f.Legs[len(f.Legs)-1].Double = true
		}
		for i := 1; i < len(f.Legs); i++ {
			own := f.legFrame(f.Legs[i])
			f.Legs[i].Skew = r.Int63n(int64(own)) - int64(own/4)
		}
		switch r.Intn(4) {
		case 0:
			for i := range f.Legs {
				f.Legs[i].Stepped = true
			}
		case 1:
			f.Legs[0].Stepped = true
		case 2:
			f.Legs[1+r.Intn(len(f.Legs)-1)].Stepped = true
		}
		if r.Intn(4) > 0 {
			f.StepAt, f.Step = stepAt(), step()
		}
		f.StepAudio = f.Legs[0].Stepped
		order := r.Perm(len(f.Legs))
		for _, i := range order {
			f.Order = append(f.Order, f.Legs[i].ID)
		}
	case "lead":
		f.Audio = true
		f.AudioLead = time.Duration(r.Int63n(int64(6*time.Second/time.Millisecond)))*time.Millisecond - 3*time.Second
	}
	return f
}
