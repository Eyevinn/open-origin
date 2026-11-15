package timingshapes

import (
	"fmt"
	"math/rand"
	"slices"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Named are the shapes the oracle runs every law over by name: each fixing
// task's row, ported from the builder its own test file uses (the row itself
// stays there, as that task's proof), and the oracle's own. A shape's Name
// starts with the tag the oracle's named-row table lists it under.
//
// The ports synthesise the rows' inputs, they do not copy them byte for byte:
// arrivals count from Epoch, audio arrives at its own instant, and a restart's
// new audio from the first frame after its delay.
func Named() []Feed {
	frame25 := int64(3600)
	base := func(tag string, frames, gop int) Feed {
		return Feed{
			Name: tag, Family: "named", Source: MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
			GOP: gop, Segment: 2 * time.Second, Frames: frames,
			Legs: []Leg{{ID: V720}}, Audio: true, StepAt: -1, Phase: 600 * time.Millisecond,
		}
	}
	var feeds []Feed

	// #1102 (#1261): a torn return, video and audio on one clock, cut from 4 s
	// to toIDR before the IDR at 46 s, each track's arrival lag closing from
	// lag0 to lag1 between 0.5 s and 20 s; paced, the first unit after the cut
	// a resumed session's.
	for _, arm := range []struct{ phase, videoLag0, audioLag0, lag1, toIDR time.Duration }{
		{700 * time.Millisecond, 1200 * time.Millisecond, 1200 * time.Millisecond, -200 * time.Millisecond, 1440 * time.Millisecond},
		{500 * time.Millisecond, 1100 * time.Millisecond, 0, 0, 760 * time.Millisecond},
	} {
		f := base(fmt.Sprintf("#1102 torn return, phase %v, toIDR %v", arm.phase, arm.toIDR), 1500, 50)
		cutTo := int((46*time.Second - arm.toIDR) / (40 * time.Millisecond))
		f.Hole, f.Resumed, f.Paced, f.Phase = [2]int{100, cutTo - 100}, true, true, 600*time.Millisecond+arm.phase
		f.Lag = func(track api.TrackID, media time.Duration) time.Duration {
			lag0 := arm.videoLag0
			if track == Audio {
				lag0 = arm.audioLag0
			}
			switch {
			case media < 500*time.Millisecond:
				return lag0
			case media > 20*time.Second:
				return arm.lag1
			}
			return lag0 + (arm.lag1-lag0)*(media-500*time.Millisecond)/(20*time.Second-500*time.Millisecond)
		}
		feeds = append(feeds, f)
	}

	// #1121 (#1261): an encoder step of about a second at a short GOP, audio
	// stepping with it, at every tenth of a segment of grid phase.
	for _, c := range []struct {
		gop  int
		step int64
	}{{25, 90090}, {10, 108000}} {
		for phase := time.Duration(0); phase < 2*time.Second; phase += 100 * time.Millisecond {
			f := base(fmt.Sprintf("#1121 step %d at GOP %d, phase %v", c.step, c.gop, phase), 500, c.gop)
			f.StepAt, f.Step, f.StepAudio, f.Phase = 263, c.step, true, 600*time.Millisecond+phase
			f.Legs[0].Stepped = true
			feeds = append(feeds, f)
		}
	}

	// #1103 (#1257): keyframes within half a frame of their boundaries.
	early, late, perFrame := base("#1103 every IDR one tick early", 500, 50), base("#1103 every IDR one tick late", 500, 50),
		base("#1103 ±1 ms on every frame", 500, 50)
	early.Legs[0].Jitter, late.Legs[0].Jitter, perFrame.Legs[0].Jitter = map[int]int64{}, map[int]int64{}, map[int]int64{}
	for n := 50; n < 500; n += 50 {
		early.Legs[0].Jitter[n], late.Legs[0].Jitter[n] = -1, 1
	}
	for n := range 500 {
		perFrame.Legs[0].Jitter[n] = []int64{0, -90, 90, 90, -90, 0, -90}[n%7]
	}
	feeds = append(feeds, early, late, perFrame)

	// Holes on the lattice (#1257, decision 19), of one frame to a whole GOP.
	for _, hole := range [][2]int{{199, 200}, {190, 200}, {151, 152}, {160, 186}, {151, 200}} {
		f := base(fmt.Sprintf("hole on the lattice, frames %d to %d", hole[0], hole[1]-1), 500, 50)
		f.Hole = [2]int{hole[0], hole[1] - hole[0]}
		feeds = append(feeds, f)
	}

	// A shift up to half a frame that persists, against jitter on one IDR
	// alone (#1257, decisions 11 and 13), and keyframes late on their own,
	// past half a frame, two of every three (#1389's R2-B1).
	for _, step := range []int64{-1800, -900, 900, 1800} {
		for _, at := range []int{150, 125} {
			f := base(fmt.Sprintf("sub-half-frame step %+d from frame %d", step, at), 500, 50)
			f.StepAt, f.Step, f.StepAudio = at, step, true
			f.Legs[0].Stepped = true
			feeds = append(feeds, f)
		}
	}
	for _, level := range []int64{-1800, -900, -1, 1, 900, 1800} {
		f := base(fmt.Sprintf("IDR 200 alone at %+d", level), 500, 50)
		f.Legs[0].Jitter = map[int]int64{200: level}
		feeds = append(feeds, f)
	}
	lateAlone := base("keyframes 2000 ticks late on their own, two of every three", 1500, 50)
	lateAlone.Legs[0].Jitter = map[int]int64{}
	for n := 50; n < 1500; n += 50 {
		if (n/50)%3 != 0 {
			lateAlone.Legs[0].Jitter[n] = 2000
		}
	}
	feeds = append(feeds, lateAlone)

	// A leg constantly 10 ms off the map (#1257, decision 11).
	offMap := base("a leg constantly 10 ms off the map", 500, 50)
	offMap.Audio, offMap.Legs = false, []Leg{{ID: V1080}, {ID: V540, Skew: 900}}
	feeds = append(feeds, offMap)

	// #1384: an early step just past half a frame, at GOP d and d/2, with the
	// bounded levels on the next IDR.
	for _, gop := range []int{50, 25} {
		for _, step := range []int64{-1801, -2700, -3599} {
			for _, level := range []int64{-1800, 0, 1800} {
				f := base(fmt.Sprintf("#1384 step %d from frame 150 at GOP %d, next IDR %+d", step, gop, level), 500, gop)
				f.StepAt, f.Step, f.StepAudio = 150, step, true
				f.Legs[0].Stepped, f.Legs[0].Jitter = true, map[int]int64{150 + gop: level}
				feeds = append(feeds, f)
			}
		}
	}

	// #1258: a GOP that does not divide d (3 s into 2 s, refused by name at
	// the channel), and GOPs that do.
	for _, gop := range []int{75, 25, 50} {
		f := base(fmt.Sprintf("#1258 GOP %d frames into d = 2 s", gop), 450, gop)
		f.Audio = false
		feeds = append(feeds, f)
	}

	// #1100, #1104, #1086 (#1262): a ladder whose legs step alone or together
	// at frame 263; the 50 fps leg beside a 25 fps reference.
	three := func(stepped ...api.TrackID) []Leg {
		var legs []Leg
		for _, id := range []api.TrackID{V1080, V720, V540} {
			legs = append(legs, Leg{ID: id, Stepped: slices.Contains(stepped, id)})
		}
		return legs
	}
	mixed := func(stepped ...api.TrackID) []Leg {
		return []Leg{{ID: V1080, Stepped: slices.Contains(stepped, V1080)}, {ID: V540, Double: true, Stepped: slices.Contains(stepped, V540)}}
	}
	for _, c := range []struct {
		tag  string
		legs []Leg
		step int64
	}{
		{"#1100 one leg alone, 100 ms", three(V720), 9000},
		{"#1100 one leg alone, 10 ms", three(V540), 900},
		{"#1104 the 50 fps leg alone, 20 ms", mixed(V540), 1800},
		{"#1104 the 50 fps leg alone, 35 ms", mixed(V540), 3150},
		{"#1086 both legs, 30 ms", mixed(V1080, V540), 2700},
		{"#1086 every leg, 100 ms", three(V1080, V720, V540), 9000},
		{"the reference alone, 100 ms", three(V1080), 9000},
		{"the reference alone, 15 ms", three(V1080), 1350},
		{"one leg alone, a frame late", three(V720), frame25},
	} {
		f := base(c.tag, 500, 50)
		f.Legs, f.StepAt, f.Step = c.legs, 263, c.step
		feeds = append(feeds, f)
	}

	// #1106 (#1262): two legs stamped on their own millisecond clocks, each
	// frame ±1 ms on its own draw from the third frame on.
	for seed := int64(1); seed <= 3; seed++ {
		r := rand.New(rand.NewSource(seed))
		f := base(fmt.Sprintf("#1106 two legs on their own millisecond clocks, seed %d", seed), 500, 50)
		f.Clock, f.Round = 90, true
		f.Legs = []Leg{{ID: V1080, Jitter: map[int]int64{}}, {ID: V540, Jitter: map[int]int64{}}}
		for i := range f.Legs {
			for n := 3; n < 500; n++ {
				f.Legs[i].Jitter[n] = (r.Int63n(3) - 1) * 90
			}
		}
		feeds = append(feeds, f)
	}

	// #1137 (#1261) and #186: a ladder's encoder restarting at frame 100 onto
	// offset, audio back 12 frames later behind six frames of the retired
	// encode's tail.
	restart := func(tag string, offset int64, phase time.Duration) Feed {
		f := base(tag, 300, 50)
		f.Legs, f.Phase = three(), 600*time.Millisecond+phase
		f.Restart = &Restart{At: 100, Delay: 12, Tail: 6, Offset: offset}
		return f
	}
	for ms := -360; ms <= 800; ms += 20 {
		feeds = append(feeds, restart(fmt.Sprintf("#1137 restart onto %d ms, phase 1.1 s", ms), int64(ms)*90, 1100*time.Millisecond))
	}
	for ms := -1000; ms <= 4000; ms += 500 {
		for _, phase := range []time.Duration{0, 600 * time.Millisecond, 1200 * time.Millisecond, 1800 * time.Millisecond} {
			feeds = append(feeds, restart(fmt.Sprintf("#186 restart onto %d ms, phase %v", ms, phase), int64(ms)*90, phase))
		}
	}

	// The oracle's own. RTMP at 29.97 on a millisecond clock, GOP 50 and 90,
	// at each d up to 6 s that is whole GOPs and whole nanoseconds (a grid
	// refuses any other): a control, no boundary IDR sits a millisecond off.
	for _, c := range [][2]int{{50, 3}, {90, 1}, {90, 2}} {
		f := msFeed(fmt.Sprintf("RTMP 29.97 fps on a millisecond clock, GOP %d, d %d GOPs", c[0], c[1]),
			api.Rational{Num: 30000, Den: 1001}, c[0], c[1], 24*c[0])
		feeds = append(feeds, f)
	}
	// OBS at 59.94 on a millisecond clock, truncated, GOP 90 = d: every other
	// IDR half a millisecond early (#1103's capture).
	feeds = append(feeds, msFeed("OBS 59.94 fps on a millisecond clock, truncated, GOP 90",
		api.Rational{Num: 60000, Den: 1001}, 90, 1, 40*90))
	// The camera: a steady rate 615 ppm off its declared 30 fps, 24 s, inside
	// half a frame of its lattice throughout (decisions 22 and 27).
	camera := Feed{
		Name: "camera +615 ppm against a declared 30 fps", Family: "named", Source: MPEGTS,
		Rate: api.Rational{Num: 30, Den: 1}, Declared: true, PPM: 615, GOP: 30, Segment: 2 * time.Second,
		Frames: 24 * 30, Legs: []Leg{{ID: V720}}, Audio: true, StepAt: -1, Phase: 600 * time.Millisecond,
	}
	feeds = append(feeds, camera)

	// The open defects the oracle found (user, 2026-10-28 on #1256), each its
	// issue's own shape. #1467's and #1472's are red only under laws 1a and 4
	// and run through every other law. #1467: with the rate undeclared,
	// rate detection locks a wrong one on a millisecond clock (#1467's
	// repros), and on per-frame jitter.
	undeclared := func(tag string, gop, frames int, phase time.Duration) Feed {
		return Feed{
			Name: tag, Family: "named", Source: MPEGTS, Rate: api.Rational{Num: 30, Den: 1}, GOP: gop,
			Segment: time.Duration(gop) * time.Second / 30, Frames: frames, Legs: []Leg{{ID: V720}},
			StepAt: -1, Phase: phase, Clock: 90,
		}
	}
	step1467 := undeclared("#1467 rate undeclared, step -1144 from frame 295 on a millisecond clock", 60, 600, 1595*time.Millisecond)
	step1467.StepAt, step1467.Step, step1467.Legs[0].Stepped = 295, -1144, true
	jitter1467 := undeclared("#1467 rate undeclared, IDRs jittered on a millisecond clock", 60, 600, 1595*time.Millisecond)
	jitter1467.Round, jitter1467.Legs[0].Jitter = true, map[int]int64{180: -391, 240: -1327, 300: 838, 301: 750}
	feeds = append(feeds, step1467, jitter1467)
	for _, seed := range []int64{1, 3, 4} {
		r := rand.New(rand.NewSource(seed))
		f := undeclared(fmt.Sprintf("#1467 rate undeclared, every frame within a quarter frame, seed %d", seed), 15, 150, 378*time.Millisecond)
		f.Legs[0].Jitter = map[int]int64{}
		for n := range f.Frames {
			f.Legs[0].Jitter[n] = r.Int63n(1501) - 750
		}
		feeds = append(feeds, f)
	}

	// #1470: video and audio stepped back 292 ms together, mid-GOP (the
	// issue's example).
	back := base("#1470 video and audio stepped back 292 ms from frame 147", 500, 50)
	back.StepAt, back.Step, back.StepAudio, back.Phase = 147, -26276, true, 1858*time.Millisecond
	back.Legs[0].Stepped = true
	// #1898: the same, the audio arriving 300 ms ahead of its video, more than
	// its debounce (review r1 on #1897).
	ahead := back
	ahead.Name, ahead.AudioLead = "#1898 video and audio stepped back 292 ms from frame 147, the audio 300 ms ahead", 300*time.Millisecond
	ahead.Legs = []Leg{{ID: V720, Stepped: true}}
	feeds = append(feeds, back, ahead)

	// #1472: an early step past half a frame on a millisecond clock, the next
	// IDR jittered back toward where it was (#1472's two shapes).
	early1472 := Feed{
		Name: "#1472 step -1485 from frame 270 on a truncated millisecond clock, IDR 360 +1437", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 30, Den: 1}, Declared: true, GOP: 60, Segment: 2 * time.Second,
		Frames: 600, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{360: 1437, 361: -1230}}},
		StepAt: 270, Step: -1485, Phase: 547 * time.Millisecond, Clock: 90,
	}
	early1472b := Feed{
		Name: "#1472 step -874 from frame 150 at 59.94 on a truncated millisecond clock, IDR 180 +750", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 60000, Den: 1001}, Declared: true, GOP: 30, Segment: 500500 * time.Microsecond,
		Frames: 300, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{180: 750, 181: -375}}},
		StepAt: 150, Step: -874, Phase: 455 * time.Millisecond, Clock: 90,
	}
	feeds = append(feeds, early1472, early1472b)

	// #1700's first shape, fixed: a ladder stepped together by just under a
	// frame, mid-GOP, the siblings skewed late, on a truncated millisecond
	// clock at a GOP of d, a sibling's units arriving before the reference's.
	feeds = append(feeds, Feed{
		Name: "#1700 ladder step +3723 from frame 219 at 24 on a truncated millisecond clock, v720 first", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 24, Den: 1}, Declared: true, GOP: 48, Segment: 2 * time.Second,
		Frames: 480, Legs: []Leg{{ID: V1080, Stepped: true}, {ID: V720, Skew: 1030, Stepped: true}, {ID: V540, Skew: 1017, Stepped: true}},
		Order: []api.TrackID{V720, V1080, V540}, Audio: true, StepAt: 219, Step: 3723, StepAudio: true,
		Phase: 619 * time.Millisecond, Clock: 90,
	})
	// #1700's second shape, fixed: an early step of 1.2 frames from inside a
	// GOP, confirmed by an IDR jittered late by just under half a frame, which
	// the rounded millisecond clock takes past half a frame against the IDRs
	// after it.
	feeds = append(feeds, Feed{
		Name: "#1700 step -4504 from frame 42 at 23.976 on a rounded millisecond clock, IDR 60 +1876", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 24000, Den: 1001}, Declared: true, GOP: 12, Segment: 1001 * time.Millisecond,
		Frames: 120, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{60: 1876}}}, Audio: true,
		StepAt: 42, Step: -4504, StepAudio: true, Phase: 741 * time.Millisecond, Clock: 90, Round: true,
	})
	feeds = append(feeds, specReds()...)

	// #1766: the feed joining mid-GOP, half a GOP before its first IDR, so
	// the stage discards the leading non-IDR video on StageEdge (D1).
	join := base("a feed joining mid-GOP, half a GOP before its first IDR", 500, 50)
	join.Hole = [2]int{0, join.GOP / 2}
	feeds = append(feeds, join)
	return feeds
}

// specReds are the shapes of the wave C issues no expected-red entry held
// before #1679 (epic #1683, user 2026-11-05): each red at HEAD on the law
// its entry in ExpectedRed names, and cited in SpecReds.
func specReds() []Feed {
	// #1459: a ladder leg other than the reference, in phase with it on a
	// millisecond clock at 29.97 fps (GOP 60 = d = 2.002 s), whose arrival
	// lags its map by more than d + DriftTolerance (the issue's 4.1 s), or
	// leads it by more than DriftTolerance (1.2 s; at a 300 ms phase, since
	// the snap's residue absorbs the same lead at 600 ms and it is placed).
	leg1459 := func(name string, lag, phase time.Duration) Feed {
		return Feed{
			Name: name, Family: "named", Source: MPEGTS, Clock: 90, Rate: api.Rational{Num: 30000, Den: 1001},
			Declared: true, GOP: 60, Segment: 2002 * time.Millisecond, Frames: 900,
			Legs: []Leg{{ID: V1080}, {ID: V540}}, StepAt: -1, Phase: phase,
			Lag: func(track api.TrackID, _ time.Duration) time.Duration {
				if track == V540 {
					return lag
				}
				return 0
			},
		}
	}
	// #1793: the anchoring IDR, frame 0, jittered alone by a quarter frame
	// either way, every other frame on the lattice (law 1b's domain).
	anchor1793 := func(level int64) Feed {
		return Feed{
			Name: fmt.Sprintf("#1793 the anchoring IDR alone at %+d", level), Family: "named", Source: MPEGTS,
			Rate: api.Rational{Num: 25, Den: 1}, Declared: true, GOP: 50, Segment: 2 * time.Second, Frames: 500,
			Legs: []Leg{{ID: V720, Jitter: map[int]int64{0: level}}}, Audio: true, StepAt: -1, Phase: 600 * time.Millisecond,
		}
	}
	return []Feed{
		leg1459("#1459 a sibling arriving 4.1 s behind its map on a millisecond clock", 4100*time.Millisecond, 600*time.Millisecond),
		leg1459("#1459 a sibling arriving 1.2 s ahead of its map on a millisecond clock", -1200*time.Millisecond, 300*time.Millisecond),
		anchor1793(-900), anchor1793(900),
	}
}

// msFeed is one video track stamped on a millisecond clock and truncated.
func msFeed(name string, rate api.Rational, gop, perD, frames int) Feed {
	return Feed{
		Name: name, Family: "named", Source: 1000, Rate: rate, Declared: true, GOP: gop,
		Segment: time.Duration(int64(perD*gop) * int64(time.Second) * rate.Den / rate.Num),
		Frames:  frames, Legs: []Leg{{ID: V720}}, StepAt: -1, Phase: 600 * time.Millisecond,
	}
}
