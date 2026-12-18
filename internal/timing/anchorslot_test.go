package timing

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the anchoring slot (#1793): a jittered anchoring IDR maps the channel on
// frame 0's lattice slot rather than on its own stamp, the slot holds at every
// broadcast rate and against its followers, and the wait for the slot gives up
// at MaxHeld and keeps the stamp.

// TestAJitteredAnchoringIDRMapsTheChannelOnItsLatticeSlot: the map is frame 0's
// grid slot (user, 2026-11-10 on #1793). An anchoring IDR jittered alone by a
// quarter frame either way, every other frame on the lattice, opens no Interval,
// keeps its first position, and puts the published anchor on its slot rather
// than on its own stamp.
func TestAJitteredAnchoringIDRMapsTheChannelOnItsLatticeSlot(t *testing.T) {
	ran := 0
	for _, f := range timingshapes.Named() {
		if !strings.HasPrefix(f.Name, "#1793 ") {
			continue
		}
		ran++
		t.Run(f.Name, func(t *testing.T) { onItsSlot(t, f) })
	}
	if ran != 2 {
		t.Fatalf("ran %d #1793 shapes, want 2", ran)
	}
}

// TestTheAnchoringSlotHoldsAtEveryBroadcastRateAndAgainstItsFollowers: the
// slot is taken at every broadcast rate, the two whose frame is no whole
// number of 90 kHz ticks among them, and no frame after an anchoring IDR on
// its slot moves it: a run of them jittered alike that ends inside the
// anchoring position says nothing of where the IDR sits (review-1819 r1 B1
// and B2, r2 N1 on #1793), on the 50 fps grid too. A jittered IDR alone waits
// for the frames that name its slot until the first of its two caps: d = 2 s
// ends the anchoring position first below 50 fps, and the rate window
// (maxRateSteps) first from 50 fps (review-1819 r3 B2).
func TestTheAnchoringSlotHoldsAtEveryBroadcastRateAndAgainstItsFollowers(t *testing.T) {
	feed := func(rate api.Rational, declared bool, jitter map[int]int64) timingshapes.Feed {
		gop := int(2 * (rate.Num + rate.Den/2) / rate.Den)
		return timingshapes.Feed{
			Family: "named", Source: timingshapes.MPEGTS, Rate: rate, Declared: declared, GOP: gop,
			Segment: time.Duration(int64(gop) * int64(time.Second) * rate.Den / rate.Num),
			Frames:  10 * gop, Legs: []timingshapes.Leg{{ID: timingshapes.V720, Jitter: jitter}},
			Audio: true, StepAt: -1, Phase: 600 * time.Millisecond,
		}
	}
	quarter := func(rate api.Rational) int64 { return 90000 * rate.Den / (4 * rate.Num) }
	var shapes []timingshapes.Feed
	for _, rate := range timingshapes.Rates {
		for _, sign := range []int64{-1, 1} {
			f := feed(rate, true, map[int]int64{0: sign * quarter(rate)})
			f.Name = fmt.Sprintf("%d/%d the anchoring IDR alone at %+d", rate.Num, rate.Den, sign*quarter(rate))
			t.Run(f.Name, func(t *testing.T) {
				// The anchoring IDR is frame 0, a position is GOP frames.
				r := onItsSlot(t, f)
				if want := min(f.GOP-1, maxRateSteps); r.started.TrackID != timingshapes.V720 || r.started.Frame != want {
					t.Errorf("the first unit left on %s frame %d, want v720 frame %d: the anchoring position "+
						"less its IDR (%d frames) or the rate window (%d), whichever ends first",
						r.started.TrackID, r.started.Frame, want, f.GOP-1, maxRateSteps)
				}
			})
		}
	}
	for _, declared := range []bool{true, false} {
		for _, jitter := range []map[int]int64{{1: -900}, {1: 900}, {1: 900, 2: 900}, {1: -900, 2: -900},
			{1: 900, 2: 900, 3: 900}, {1: -900, 2: -900, 3: -900}} {
			f := feed(api.Rational{Num: 25, Den: 1}, declared, jitter)
			f.Name = fmt.Sprintf("25/1 declared %t, the IDR on its slot and %v after it", declared, jitter)
			shapes = append(shapes, f)
		}
	}
	for _, sign := range []int64{-1, 1} {
		f := feed(api.Rational{Num: 50, Den: 1}, true, map[int]int64{1: sign * 450, 2: sign * 450, 3: sign * 450})
		f.Name = fmt.Sprintf("50/1 declared, the IDR on its slot and frames 1-3 at %+d", sign*450)
		shapes = append(shapes, f)
	}
	for _, f := range shapes {
		t.Run(f.Name, func(t *testing.T) { onItsSlot(t, f) })
	}
}

// onItsSlot runs f and holds it to the decision: no Interval, no position
// lost, and the anchor on frame 0's slot, to the tick a frame that is no
// whole number of ticks rounds to.
func onItsSlot(t *testing.T, f timingshapes.Feed) oracleRun {
	t.Helper()
	r := runOracle(t, f)
	if b := boundaryUnits(r.placed); len(b) > 0 {
		t.Errorf("opened %d Intervals on a well-formed feed: %v", len(b), describe(b))
	}
	if lost := lostPositions(r.placed, timingshapes.V720); lost > 0 {
		t.Errorf("lost %d positions", lost)
	}
	for _, gu := range r.placed {
		if gu.Unit.TrackID != timingshapes.V720 {
			continue
		}
		u := r.of[keyOf(gu.Unit)]
		if u.Frame != 0 {
			t.Fatalf("the first v720 frame placed is frame %d, want the anchoring IDR, frame 0", u.Frame)
		}
		if slot := float64(u.PTS) - u.Offset; math.Abs(float64(gu.Anchor.PTS)-slot) > 1 {
			t.Errorf("the anchor's PTS is %d, want frame 0's slot %.2f, not its stamp %d", gu.Anchor.PTS, slot, u.PTS)
		}
		return r
	}
	t.Fatalf("no v720 frame placed (fault %v)", r.fault)
	return r
}

// TestTheSlotWaitGivesUpAtMaxHeldAndKeepsTheStamp: held units count every
// track, so a wide ladder, or one whose reference leg arrives late (#1390),
// holds MaxHeld before its jittered anchoring IDR's frames name the slot. The
// stage then gives the wait up and maps the channel on the IDR's own stamp,
// opening the one Interval it opened before #1793, rather than stopping a
// channel whose feed states its grid (review-1819 r3 B1).
func TestTheSlotWaitGivesUpAtMaxHeldAndKeepsTheStamp(t *testing.T) {
	feed := func(legs ...timingshapes.Leg) timingshapes.Feed {
		legs[0].Jitter = map[int]int64{0: 900} // a quarter frame
		return timingshapes.Feed{
			Family: "named", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
			GOP: 100, Segment: 4 * time.Second, Frames: 600, Legs: legs,
			Audio: true, StepAt: -1, Phase: 600 * time.Millisecond,
		}
	}
	seven := feed(timingshapes.Leg{ID: timingshapes.V720}, timingshapes.Leg{ID: timingshapes.V1080},
		timingshapes.Leg{ID: timingshapes.V540}, timingshapes.Leg{ID: "v360"}, timingshapes.Leg{ID: "v270"},
		timingshapes.Leg{ID: "v180"}, timingshapes.Leg{ID: "v144"})
	seven.Name = "seven 25 fps legs, d = 4 s"
	doubled := feed(timingshapes.Leg{ID: timingshapes.V720}, timingshapes.Leg{ID: timingshapes.V1080, Double: true},
		timingshapes.Leg{ID: timingshapes.V540, Double: true}, timingshapes.Leg{ID: "v360", Double: true})
	doubled.Name = "a 25 fps reference and three 50 fps legs, d = 4 s"
	late := feed(timingshapes.Leg{ID: timingshapes.V720}, timingshapes.Leg{ID: timingshapes.V1080},
		timingshapes.Leg{ID: timingshapes.V540})
	late.Name = "three 25 fps legs, d = 4 s, the reference 2.4 s late"
	late.Lag = func(track api.TrackID, _ time.Duration) time.Duration {
		if track == timingshapes.V720 {
			return 2400 * time.Millisecond
		}
		return 0
	}
	for _, f := range []timingshapes.Feed{seven, doubled, late} {
		t.Run(f.Name, func(t *testing.T) {
			r := runOracle(t, f, func(o *StageOptions) { o.MaxHeld = DefaultMaxHeld })
			if r.fault != nil {
				t.Fatalf("faulted: %v", r.fault)
			}
			for _, gu := range r.placed {
				if gu.Unit.TrackID != timingshapes.V720 {
					continue
				}
				if u := r.of[keyOf(gu.Unit)]; u.Frame != 0 || gu.Anchor.PTS != u.PTS {
					t.Errorf("the first v720 unit placed is frame %d on anchor PTS %d, want frame 0 on its stamp %d",
						u.Frame, gu.Anchor.PTS, u.PTS)
				}
				break
			}
			if b := boundaryUnits(r.placed); len(b) != 1 {
				t.Errorf("opened %d Intervals, want the one that moves the map onto the lattice: %v", len(b), describe(b))
			}
		})
	}
}
