package timingshapes

import (
	"fmt"
	"math/rand"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Named are the shapes the oracle runs every law over by name: each fix's row,
// ported from the builder its own test file uses (the row itself stays there,
// as that fix's proof), and the oracle's own. A shape's Name starts with the
// tag the oracle's named-row table lists it under.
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

	// dev-1102 (dev-1261): a torn return, video and audio on one clock, cut from 4 s
	// to toIDR before the IDR at 46 s, each track's arrival lag closing from
	// lag0 to lag1 between 0.5 s and 20 s; paced, the first unit after the cut
	// a resumed session's.
	for _, arm := range []struct{ phase, videoLag0, audioLag0, lag1, toIDR time.Duration }{
		{700 * time.Millisecond, 1200 * time.Millisecond, 1200 * time.Millisecond, -200 * time.Millisecond, 1440 * time.Millisecond},
		{500 * time.Millisecond, 1100 * time.Millisecond, 0, 0, 760 * time.Millisecond},
	} {
		f := base(fmt.Sprintf("dev-1102 torn return, phase %v, toIDR %v", arm.phase, arm.toIDR), 1500, 50)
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

	// dev-1121 (dev-1261): an encoder step of about a second at a short GOP, audio
	// stepping with it, at every tenth of a segment of grid phase.
	for _, c := range []struct {
		gop  int
		step int64
	}{{25, 90090}, {10, 108000}} {
		for phase := time.Duration(0); phase < 2*time.Second; phase += 100 * time.Millisecond {
			f := base(fmt.Sprintf("dev-1121 step %d at GOP %d, phase %v", c.step, c.gop, phase), 500, c.gop)
			f.StepAt, f.Step, f.StepAudio, f.Phase = 263, c.step, true, 600*time.Millisecond+phase
			f.Legs[0].Stepped = true
			feeds = append(feeds, f)
		}
	}

	// dev-1103 (dev-1257): keyframes within half a frame of their boundaries.
	early, late, perFrame := base("dev-1103 every IDR one tick early", 500, 50), base("dev-1103 every IDR one tick late", 500, 50),
		base("dev-1103 ±1 ms on every frame", 500, 50)
	early.Legs[0].Jitter, late.Legs[0].Jitter, perFrame.Legs[0].Jitter = map[int]int64{}, map[int]int64{}, map[int]int64{}
	for n := 50; n < 500; n += 50 {
		early.Legs[0].Jitter[n], late.Legs[0].Jitter[n] = -1, 1
	}
	for n := range 500 {
		perFrame.Legs[0].Jitter[n] = []int64{0, -90, 90, 90, -90, 0, -90}[n%7]
	}
	feeds = append(feeds, early, late, perFrame)

	// Holes on the lattice (dev-1257), of one frame to a whole GOP.
	for _, hole := range [][2]int{{199, 200}, {190, 200}, {151, 152}, {160, 186}, {151, 200}} {
		f := base(fmt.Sprintf("hole on the lattice, frames %d to %d", hole[0], hole[1]-1), 500, 50)
		f.Hole = [2]int{hole[0], hole[1] - hole[0]}
		feeds = append(feeds, f)
	}

	// A shift up to half a frame that persists, against jitter on one IDR
	// alone (dev-1257), and keyframes late on their own, past half a frame, two of
	// every three (dev-1389).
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

	// A leg constantly 10 ms off the map (dev-1257).
	offMap := base("a leg constantly 10 ms off the map", 500, 50)
	offMap.Audio, offMap.Legs = false, []Leg{{ID: V1080}, {ID: V540, Skew: 900}}
	feeds = append(feeds, offMap)

	// dev-1384: an early step just past half a frame, at GOP d and d/2, with the
	// bounded levels on the next IDR.
	for _, gop := range []int{50, 25} {
		for _, step := range []int64{-1801, -2700, -3599} {
			for _, level := range []int64{-1800, 0, 1800} {
				f := base(fmt.Sprintf("dev-1384 step %d from frame 150 at GOP %d, next IDR %+d", step, gop, level), 500, gop)
				f.StepAt, f.Step, f.StepAudio = 150, step, true
				f.Legs[0].Stepped, f.Legs[0].Jitter = true, map[int]int64{150 + gop: level}
				feeds = append(feeds, f)
			}
		}
	}

	// dev-1258: a GOP that does not divide d (3 s into 2 s, refused by name at
	// the channel), and GOPs that do.
	for _, gop := range []int{75, 25, 50} {
		f := base(fmt.Sprintf("dev-1258 GOP %d frames into d = 2 s", gop), 450, gop)
		f.Audio = false
		feeds = append(feeds, f)
	}

	// dev-1100, dev-1104, dev-1086 (dev-1262): a ladder whose legs step alone or together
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
		{"dev-1100 one leg alone, 100 ms", three(V720), 9000},
		{"dev-1100 one leg alone, 10 ms", three(V540), 900},
		{"dev-1104 the 50 fps leg alone, 20 ms", mixed(V540), 1800},
		{"dev-1104 the 50 fps leg alone, 35 ms", mixed(V540), 3150},
		{"dev-1086 both legs, 30 ms", mixed(V1080, V540), 2700},
		{"dev-1086 every leg, 100 ms", three(V1080, V720, V540), 9000},
		{"the reference alone, 100 ms", three(V1080), 9000},
		{"the reference alone, 15 ms", three(V1080), 1350},
		{"one leg alone, a frame late", three(V720), frame25},
	} {
		f := base(c.tag, 500, 50)
		f.Legs, f.StepAt, f.Step = c.legs, 263, c.step
		feeds = append(feeds, f)
	}

	// dev-1106 (dev-1262): two legs stamped on their own millisecond clocks, each
	// frame ±1 ms on its own draw from the third frame on.
	for seed := int64(1); seed <= 3; seed++ {
		r := rand.New(rand.NewSource(seed))
		f := base(fmt.Sprintf("dev-1106 two legs on their own millisecond clocks, seed %d", seed), 500, 50)
		f.Clock, f.Round = 90, true
		f.Legs = []Leg{{ID: V1080, Jitter: map[int]int64{}}, {ID: V540, Jitter: map[int]int64{}}}
		for i := range f.Legs {
			for n := 3; n < 500; n++ {
				f.Legs[i].Jitter[n] = (r.Int63n(3) - 1) * 90
			}
		}
		feeds = append(feeds, f)
	}

	// dev-1137 (dev-1261) and dev-186: a ladder's encoder restarting at frame 100 onto
	// offset, audio back 12 frames later behind six frames of the retired
	// encode's tail.
	restart := func(tag string, offset int64, phase time.Duration) Feed {
		f := base(tag, 300, 50)
		f.Legs, f.Phase = three(), 600*time.Millisecond+phase
		f.Restart = &Restart{At: 100, Delay: 12, Tail: 6, Offset: offset}
		return f
	}
	for ms := -360; ms <= 800; ms += 20 {
		feeds = append(feeds, restart(fmt.Sprintf("dev-1137 restart onto %d ms, phase 1.1 s", ms), int64(ms)*90, 1100*time.Millisecond))
	}
	for ms := -1000; ms <= 4000; ms += 500 {
		for _, phase := range []time.Duration{0, 600 * time.Millisecond, 1200 * time.Millisecond, 1800 * time.Millisecond} {
			feeds = append(feeds, restart(fmt.Sprintf("dev-186 restart onto %d ms, phase %v", ms, phase), int64(ms)*90, phase))
		}
	}

	// dev-2113 (dev-2115): the reference and the audio restarting alone onto 0 at
	// frame 100, four seconds in, while v720 and v540 keep counting, at five
	// arrival phases (the snap's residue 0, 0.2, 0.6, 1.0 and 1.6 s of d), the
	// input ending short of the evidence buffer's bound and past it.
	for _, frames := range []int{175, 400} {
		for _, phase := range []time.Duration{0, 200 * time.Millisecond, 600 * time.Millisecond, time.Second, 1600 * time.Millisecond} {
			f := base(fmt.Sprintf("dev-2113 the reference restarting alone, %d frames, phase %v", frames, phase), frames, 50)
			f.Legs, f.Phase, f.Restart = three(), phase, &Restart{At: 100, Legs: []api.TrackID{V1080}}
			feeds = append(feeds, f)
		}
	}
	// dev-2124: the reference and the audio stepping forward alone at frame 100, on
	// dev-2113's five phases, while v720 and v540 keep counting. At 2 s, one whole
	// position, the band placed the siblings a position behind, uncounted.
	for _, stepBy := range []time.Duration{1200 * time.Millisecond, 2 * time.Second, 2500 * time.Millisecond,
		3500 * time.Millisecond, 4 * time.Second} {
		for _, phase := range []time.Duration{0, 200 * time.Millisecond, 600 * time.Millisecond, time.Second, 1600 * time.Millisecond} {
			f := base(fmt.Sprintf("dev-2124 the reference stepping forward alone %v, phase %v", stepBy, phase), 400, 50)
			f.Legs, f.Phase = three(), phase
			f.Restart = &Restart{At: 100, Offset: 100*frame25 + int64(stepBy/time.Millisecond)*90, Legs: []api.TrackID{V1080}}
			feeds = append(feeds, f)
		}
	}
	// dev-2113's converse (dev-2121): the whole ladder restarting together, and
	// after the break the siblings' arrivals, or the reference's and the
	// audio's, 1.2 or 1.6 s late, or the reference's and the audio's stalled
	// that long and delivered together.
	restartAt := 4 * time.Second
	for _, late := range []time.Duration{1200 * time.Millisecond, 1600 * time.Millisecond} {
		for _, c := range []struct {
			who   string
			late  []api.TrackID
			stall bool
		}{
			{"the siblings", []api.TrackID{V720, V540}, false},
			{"the reference and the audio", []api.TrackID{V1080, Audio}, false},
			{"the reference and the audio stalled", []api.TrackID{V1080, Audio}, true},
		} {
			for _, phase := range []time.Duration{0, 600 * time.Millisecond} {
				f := base(fmt.Sprintf("dev-2113 the ladder restarting together, %s %v late, phase %v", c.who, late, phase), 400, 50)
				f.Legs, f.Phase, f.Restart = three(), phase, &Restart{At: 100}
				f.Lag = func(track api.TrackID, media time.Duration) time.Duration {
					switch {
					case !slices.Contains(c.late, track) || media < restartAt:
						return 0
					case !c.stall:
						return late
					case media < restartAt+late:
						return restartAt + late - media
					}
					return 0
				}
				feeds = append(feeds, f)
			}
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
	// IDR half a millisecond early (dev-1103's capture).
	feeds = append(feeds, msFeed("OBS 59.94 fps on a millisecond clock, truncated, GOP 90",
		api.Rational{Num: 60000, Den: 1001}, 90, 1, 40*90))
	// The camera: a steady rate 615 ppm off its declared 30 fps, 24 s, inside
	// half a frame of its lattice throughout.
	camera := Feed{
		Name: "camera +615 ppm against a declared 30 fps", Family: "named", Source: MPEGTS,
		Rate: api.Rational{Num: 30, Den: 1}, Declared: true, PPM: 615, GOP: 30, Segment: 2 * time.Second,
		Frames: 24 * 30, Legs: []Leg{{ID: V720}}, Audio: true, StepAt: -1, Phase: 600 * time.Millisecond,
	}
	feeds = append(feeds, camera)

	// The open defects the oracle found (dev-1256), each its issue's own shape.
	// dev-1467's and dev-1472's are red only under laws 1a and 4 and run through every
	// other law. dev-1467: with the rate undeclared, rate detection locks a wrong
	// one on a millisecond clock (dev-1467's repros), and on per-frame jitter.
	undeclared := func(tag string, gop, frames int, phase time.Duration) Feed {
		return Feed{
			Name: tag, Family: "named", Source: MPEGTS, Rate: api.Rational{Num: 30, Den: 1}, GOP: gop,
			Segment: time.Duration(gop) * time.Second / 30, Frames: frames, Legs: []Leg{{ID: V720}},
			StepAt: -1, Phase: phase, Clock: 90,
		}
	}
	step1467 := undeclared("dev-1467 rate undeclared, step -1144 from frame 295 on a millisecond clock", 60, 600, 1595*time.Millisecond)
	step1467.StepAt, step1467.Step, step1467.Legs[0].Stepped = 295, -1144, true
	jitter1467 := undeclared("dev-1467 rate undeclared, IDRs jittered on a millisecond clock", 60, 600, 1595*time.Millisecond)
	jitter1467.Round, jitter1467.Legs[0].Jitter = true, map[int]int64{180: -391, 240: -1327, 300: 838, 301: 750}
	feeds = append(feeds, step1467, jitter1467)
	for _, seed := range []int64{1, 3, 4} {
		r := rand.New(rand.NewSource(seed))
		f := undeclared(fmt.Sprintf("dev-1467 rate undeclared, every frame within a quarter frame, seed %d", seed), 15, 150, 378*time.Millisecond)
		f.Legs[0].Jitter = map[int]int64{}
		for n := range f.Frames {
			f.Legs[0].Jitter[n] = r.Int63n(1501) - 750
		}
		feeds = append(feeds, f)
	}

	// dev-1470: video and audio stepped back 292 ms together, mid-GOP (the
	// issue's example).
	back := base("dev-1470 video and audio stepped back 292 ms from frame 147", 500, 50)
	back.StepAt, back.Step, back.StepAudio, back.Phase = 147, -26276, true, 1858*time.Millisecond
	back.Legs[0].Stepped = true
	// dev-1898: the same, the audio arriving 300 ms ahead of its video, more than
	// its debounce (dev-1897).
	ahead := back
	ahead.Name, ahead.AudioLead = "dev-1898 video and audio stepped back 292 ms from frame 147, the audio 300 ms ahead", 300*time.Millisecond
	ahead.Legs = []Leg{{ID: V720, Stepped: true}}
	feeds = append(feeds, back, ahead)

	// dev-1465 (dev-1109): audio arriving 1.5, 2 or 2.5 s ahead of its video from
	// the start, its first unit 0.1, 0.9 or 1.9 s into its segment.
	for _, lead := range []time.Duration{1500 * time.Millisecond, 2 * time.Second, 2500 * time.Millisecond} {
		for _, phase := range []time.Duration{100 * time.Millisecond, 900 * time.Millisecond, 1900 * time.Millisecond} {
			f := base(fmt.Sprintf("dev-1465 audio %v ahead from the start, first unit %v into its segment", lead, phase), 500, 50)
			f.AudioLead, f.Phase = lead, phase
			feeds = append(feeds, f)
		}
	}

	// dev-1472: an early step past half a frame on a millisecond clock, the next
	// IDR jittered back toward where it was (dev-1472's two shapes).
	early1472 := Feed{
		Name: "dev-1472 step -1485 from frame 270 on a truncated millisecond clock, IDR 360 +1437", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 30, Den: 1}, Declared: true, GOP: 60, Segment: 2 * time.Second,
		Frames: 600, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{360: 1437, 361: -1230}}},
		StepAt: 270, Step: -1485, Phase: 547 * time.Millisecond, Clock: 90,
	}
	early1472b := Feed{
		Name: "dev-1472 step -874 from frame 150 at 59.94 on a truncated millisecond clock, IDR 180 +750", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 60000, Den: 1001}, Declared: true, GOP: 30, Segment: 500500 * time.Microsecond,
		Frames: 300, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{180: 750, 181: -375}}},
		StepAt: 150, Step: -874, Phase: 455 * time.Millisecond, Clock: 90,
	}
	feeds = append(feeds, early1472, early1472b)

	// dev-1700's first shape, fixed: a ladder stepped together by just under a
	// frame, mid-GOP, the siblings skewed late, on a truncated millisecond
	// clock at a GOP of d, a sibling's units arriving before the reference's.
	feeds = append(feeds, Feed{
		Name: "dev-1700 ladder step +3723 from frame 219 at 24 on a truncated millisecond clock, v720 first", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 24, Den: 1}, Declared: true, GOP: 48, Segment: 2 * time.Second,
		Frames: 480, Legs: []Leg{{ID: V1080, Stepped: true}, {ID: V720, Skew: 1030, Stepped: true}, {ID: V540, Skew: 1017, Stepped: true}},
		Order: []api.TrackID{V720, V1080, V540}, Audio: true, StepAt: 219, Step: 3723, StepAudio: true,
		Phase: 619 * time.Millisecond, Clock: 90,
	})
	// dev-1700's second shape, fixed: an early step of 1.2 frames from inside a
	// GOP, confirmed by an IDR jittered late by just under half a frame, which
	// the rounded millisecond clock takes past half a frame against the IDRs
	// after it.
	feeds = append(feeds, Feed{
		Name: "dev-1700 step -4504 from frame 42 at 23.976 on a rounded millisecond clock, IDR 60 +1876", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 24000, Den: 1001}, Declared: true, GOP: 12, Segment: 1001 * time.Millisecond,
		Frames: 120, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{60: 1876}}}, Audio: true,
		StepAt: 42, Step: -4504, StepAudio: true, Phase: 741 * time.Millisecond, Clock: 90, Round: true,
	})
	// dev-1937: a late step of 2,991 ticks from inside a GOP on a rounded
	// millisecond clock lands the next IDR 2,970 ticks past d·N, past half a
	// 3,003-tick frame and short of a whole one, and the stage re-anchors there.
	feeds = append(feeds, Feed{
		Name: "dev-1937 step +2991 from frame 90 at 29.97 on a rounded millisecond clock, IDR 120 -1486", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 30000, Den: 1001}, Declared: true, GOP: 30, Segment: 1001 * time.Millisecond,
		Frames: 300, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{120: -1486}}}, Audio: true,
		StepAt: 90, Step: 2991, Phase: 300 * time.Millisecond, Clock: 90, Round: true,
	})
	// dev-1936: a step of -23 ticks from inside a GOP is under half a frame and
	// not re-anchored, so the IDR at frame 168, jittered early by exactly half
	// a 3,750-tick frame on the stepped lattice, lands more than half a frame
	// early on the map the stage keeps: the cut places it in position 6 and
	// position 7 is lost. Law 4 allows it, as law 1a allows a misread (dev-1936).
	feeds = append(feeds, Feed{
		Name: "dev-1936 step -23 from frame 122 at 24 on a rounded millisecond clock, IDR 168 -1875", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 24, Den: 1}, Declared: true, GOP: 24, Segment: time.Second,
		Frames: 240, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{168: -1875}}}, Audio: true,
		StepAt: 122, Step: -23, StepAudio: true, Phase: 600 * time.Millisecond, Clock: 90, Round: true,
	})
	// dev-2138 (dev-2145): a step forward of two frames on an IDR on
	// the lattice makes no break, and the audio, whose timeline continued,
	// follows it at the next break: here the IDR at frame 240, jittered late by
	// half a frame, which the stage re-anchors on. The jitter is that frame's
	// own, and the audio that carried it to the break after (IDR 288) sat half a
	// frame off its video (C2). Draw 63364 of the invariant runner's 100k at
	// seed 1256.
	feeds = append(feeds, Feed{
		Name: "dev-2138 step +7500 from frame 192 at 24, IDR 240 +1875", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 24, Den: 1}, Declared: true, GOP: 48, Segment: 2 * time.Second,
		Frames: 480, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{240: 1875}}}, Audio: true,
		StepAt: 192, Step: 7500, Phase: 278 * time.Millisecond,
	})
	// The same at the break itself: the IDR at frame 100, jittered early by
	// half a frame, is re-anchored on with its jitter, and the audio that
	// followed the step without it sat half a frame off its video (C2). Draw
	// 52343 of the invariant runner's 100k at seed 1256.
	feeds = append(feeds, Feed{
		Name: "dev-2138 step +39600 from frame 75 at 25, IDR 100 -1800", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true, GOP: 25, Segment: time.Second,
		Frames: 250, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{100: -1800, 101: 1}}}, Audio: true,
		StepAt: 75, Step: 39600, Phase: 1046 * time.Millisecond,
	})
	// dev-2168: a step back of more than a video frame and less than an audio
	// one, audio stepping with it, at 50 and 59.94 fps. The audio's stepped
	// pair, under a frame apart, is its shortest gap, and read as its step it
	// made every whole frame after it a hole its arrival paused for: the audio
	// read as continued and followed the step a second time, 21 ms off its
	// video (law 5). Draws 60834, 45129 and 29843 of law 5's 100k at seed 1256.
	feeds = append(feeds, Feed{
		Name: "dev-2168 step -1879 from frame 400 at 50, IDR 501 +450", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 50, Den: 1}, Declared: true, GOP: 100, Segment: 4 * time.Second,
		Frames: 1000, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{501: 450}}}, Audio: true,
		StepAt: 400, Step: -1879, StepAudio: true, Phase: 2596 * time.Millisecond,
	}, Feed{
		Name: "dev-2168 ladder step -1869 from frame 120 at 59.94, 2 B-frames", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 60000, Den: 1001}, Declared: true, GOP: 30, Segment: 1001 * time.Millisecond,
		Frames: 300, Legs: []Leg{{ID: V1080, Stepped: true}, {ID: V720, Skew: 314, Stepped: true}, {ID: V540, Skew: 462, Stepped: true}},
		Order: []api.TrackID{V1080, V540, V720}, Audio: true, StepAt: 120, Step: -1869, StepAudio: true,
		Phase: 434 * time.Millisecond, Reorder: 2,
	}, Feed{
		Name: "dev-2168 step -1804 from frame 400 at 50 on a truncated millisecond clock, IDR 500 +900", Family: "named",
		Source: MPEGTS, Rate: api.Rational{Num: 50, Den: 1}, Declared: true, GOP: 100, Segment: 4 * time.Second,
		Frames: 1000, Legs: []Leg{{ID: V720, Stepped: true, Jitter: map[int]int64{500: 900}}}, Audio: true,
		StepAt: 400, Step: -1804, StepAudio: true, Phase: 1825 * time.Millisecond, Clock: 90,
	})
	feeds = append(feeds, specReds()...)

	// dev-1766: the feed joining mid-GOP, half a GOP before its first IDR, so
	// the stage discards the leading non-IDR video on StageEdge (D1).
	join := base("a feed joining mid-GOP, half a GOP before its first IDR", 500, 50)
	join.Hole = [2]int{0, join.GOP / 2}
	feeds = append(feeds, join)
	return feeds
}

// specReds are the shapes of defects that no other named shape shows (dev-1679).
// They were red when they were written and are green now that each is fixed.
func specReds() []Feed {
	// dev-1459: a ladder leg other than the reference, in phase with it on a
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
	// dev-1793: the anchoring IDR, frame 0, jittered alone by a quarter frame
	// either way, every other frame on the lattice (law 1b's domain).
	anchor1793 := func(level int64) Feed {
		return Feed{
			Name: fmt.Sprintf("dev-1793 the anchoring IDR alone at %+d", level), Family: "named", Source: MPEGTS,
			Rate: api.Rational{Num: 25, Den: 1}, Declared: true, GOP: 50, Segment: 2 * time.Second, Frames: 500,
			Legs: []Leg{{ID: V720, Jitter: map[int]int64{0: level}}}, Audio: true, StepAt: -1, Phase: 600 * time.Millisecond,
		}
	}
	return []Feed{
		leg1459("dev-1459 a sibling arriving 4.1 s behind its map on a millisecond clock", 4100*time.Millisecond, 600*time.Millisecond),
		leg1459("dev-1459 a sibling arriving 1.2 s ahead of its map on a millisecond clock", -1200*time.Millisecond, 300*time.Millisecond),
		anchor1793(-900), anchor1793(900),
	}
}

// ReturnAfterOwnOverride is dev-1963's feed, which no law runs over: v720 at 25
// fps with an IDR every 50 frames, and audio. From frame 300 every timestamp
// moves by 100 s, arriving on time, so the channel breaks onto a second map
// there. Frames [503, 670) then never come, and what follows arrives 1.3 s
// late, catching up linearly over three seconds (dev-1429's cut): the audio is
// held as late and given a map of its own (dev-233), and the video's run, with no
// IDR in it, is released onto the map in force, which ends that map, so the
// audio returns onto the break's map.
func ReturnAfterOwnOverride() Feed {
	const end, catchUp, late = 670, 75, 1300 * time.Millisecond
	frame := 40 * time.Millisecond
	return Feed{
		Name: "dev-1963 a return onto a break's map after the audio's own", Family: "named", Source: MPEGTS,
		Rate: api.Rational{Num: 25, Den: 1}, Declared: true, GOP: 50, Segment: 2 * time.Second, Frames: 1500,
		Legs: []Leg{{ID: V720, Stepped: true}}, Audio: true, StepAt: 300, Step: 100 * MPEGTS, StepAudio: true,
		Phase: 600 * time.Millisecond, Hole: [2]int{503, end - 503},
		Lag: func(_ api.TrackID, media time.Duration) time.Duration {
			if n := int(media / frame); n >= end && n < end+catchUp {
				return late * time.Duration(end+catchUp-n) / catchUp
			}
			return 0
		},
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
