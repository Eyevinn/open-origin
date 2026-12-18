package timing

import (
	"fmt"
	"math"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A run whose IDRs the anchor in force no longer lands on position boundaries
// (#1073, #1077). Placed on that anchor, every later position opened on the
// previous GOP's last frames and the packager dropped it whole (loseHead): 30
// of 30 positions over 60 s at GOP = d. The user's decisions (#1073, option
// (a); #1077, widened) are a re-anchor at the next IDR, whether the step arm
// concealed the run's step or the anchor's margin placed a restart after an
// outage. A step of a whole number of GOPs, frames that never came, and a
// scene-cut IDR stay as they were.

// feed is v720 at 25 fps with an IDR every gop frames, and audio, each unit
// arriving at its cadence. From frame at on every timestamp moves by step.
// Frames in [lost[0], lost[1]) are never sent; with restart, the encoder
// begins again on the wall clock after them, its cadence restarting on an IDR
// at the first frame it sends. drop lists more frames never sent, and cut
// out-of-cadence IDRs.
type feed struct {
	frames, gop, at int
	step            int64
	lost            [2]int
	restart         bool
	drop, cut       map[int]bool
	// early moves IDR k (frame k·gop) back by early(k) ticks, alone.
	early func(k int) int64
	// jitter, when not 0, seeds a draw of -1, 0 or +1 ms for every video
	// timestamp, as a muxer stamping on a millisecond clock does.
	jitter int64
	// reorder sends the video in decode order with that many B-frames
	// (timingshapes.Presentation, #1625): each unit sent keeps the decode
	// time and arrival of the frame it replaces and presents its own frame
	// reorder frames later.
	reorder int
}

func (f feed) units() []api.MediaUnit {
	var units []api.MediaUnit
	var jitter *rand.Rand
	if f.jitter != 0 {
		jitter = rand.New(rand.NewSource(f.jitter))
	}
	shift := func(frame int, pts int64) int64 {
		if frame >= f.at {
			return pts + f.step
		}
		return pts
	}
	idrs := make([]bool, f.frames)
	for frame := range idrs {
		idrs[frame] = frame%f.gop == 0 || f.cut[frame]
		if f.restart && frame >= f.lost[1] {
			idrs[frame] = (frame-f.lost[1])%f.gop == 0
		}
	}
	presents := timingshapes.Presentation(idrs, f.reorder)
	for frame := range f.frames {
		if frame >= f.lost[0] && frame < f.lost[1] || f.drop[frame] {
			continue
		}
		src := int64(frame) * videoStep
		ts := shift(frame, src)
		if f.early != nil && frame%f.gop == 0 {
			ts -= f.early(frame / f.gop)
		}
		if jitter != nil {
			ts += int64(jitter.Intn(3)-1) * MPEG2TSTimescale / 1000
		}
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: ts + int64(presents[frame]-frame+f.reorder)*videoStep, DTS: ts,
			ArrivalTS:    stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess: idrs[frame]})
		for _, pts := range audioBetween(frame) {
			units = append(units, api.MediaUnit{TrackID: "a-main", PTS: shift(frame, pts), DTS: shift(frame, pts),
				RandomAccess: true,
				ArrivalTS:    stageEpoch.Add(time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale))})
		}
	}
	return units
}

// openers is, for each position track reached, whether its first unit is a
// sync sample on the position's boundary: what the packager's lost-head rule
// reads.
func openers(placed []GridUnit, track api.TrackID) map[int64]bool {
	opened := map[int64]bool{}
	for _, gu := range placed {
		if gu.Unit.TrackID != track {
			continue
		}
		if _, seen := opened[gu.Segment]; seen {
			continue
		}
		timescale := gu.Grid.Config().Timescale
		onBoundary := gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, timescale) == gu.Grid.PresentationStart(gu.Segment)
		opened[gu.Segment] = gu.Unit.RandomAccess && onBoundary
	}
	return opened
}

// TestARunWhoseIDRsMissTheirBoundariesReanchorsAtTheNextIDR is the decisions'
// criterion: forward or back, from one frame to 900 ms, mid-GOP or on an IDR,
// at GOP = d and shorter, and an encoder restarted on the wall clock after an
// outage inside d/2, mid-GOP or on a boundary, or past it, each opens one
// Interval, on the first IDR of the first position that opened off a sync
// unit, and every position after that one opens on an IDR on its boundary.
// That IDR's own position is the cost: its head reached the packager on the
// old anchor. A step that lands on a position's first frame opens it a gap
// after the frame before, as a lost head IDR does, and still re-anchors in
// that position: its IDR is the gap past the lattice. A step later in a lost
// head IDR's position re-anchors in the next. A step back by more than half a
// frame and less than one puts each IDR in the tail of the position before its
// boundary and re-anchors on the IDR after it, one cadence on at the same
// distance short (#1097).
//
// The cut rule (epic #1254) changes two kinds of row. A step of up to half a
// frame either way leaves the step's first boundary IDR that far off its
// boundary, and the frame after it as far: a shift that persists, so that IDR
// opens the Interval itself and no position is lost (decisions 11 and 13,
// replacing the 2026-10-15 rule of #1073/#1077, which waited for a lost
// position). A step late by more than half a frame that lands on the IDR
// opening its position re-anchors on that IDR too (decision 20). Such an IDR
// is held until the frame after it says which (JudgeFrames, one frame), so a
// sync unit may come out up to a frame after it arrived; every other unit sent
// is placed as it arrives, on the stage's clock (ADR-0008's 2026-10-16 note).
//
// A feed sent in decode order with B-frames has the same verdict: the rule
// reads PTS for position and DTS for steps and openers (#1625).
func TestARunWhoseIDRsMissTheirBoundariesReanchorsAtTheNextIDR(t *testing.T) {
	t.Parallel()
	const frames = 500
	frame := time.Duration(videoStep) * time.Second / time.Duration(MPEG2TSTimescale)
	for _, tc := range []struct {
		name string
		feed feed
		idr  int // the frame the Interval opens on
	}{
		{"+1 frame", feed{gop: 50, at: 263, step: 3600}, 300},
		{"+1 frame, two B-frames", feed{gop: 50, at: 263, step: 3600, reorder: 2}, 300},
		{"+100 ms", feed{gop: 50, at: 263, step: 9000}, 300},
		{"+500 ms", feed{gop: 50, at: 263, step: 45000}, 300},
		{"+900 ms", feed{gop: 50, at: 263, step: 81000}, 300},
		{"-100 ms", feed{gop: 50, at: 263, step: -9000}, 350},
		{"-1 ms", feed{gop: 50, at: 263, step: -90}, 300},
		{"-10 ms", feed{gop: 50, at: 263, step: -900}, 300},
		{"-20 ms, half a frame", feed{gop: 50, at: 263, step: -1800}, 300},
		{"+10 ms", feed{gop: 50, at: 263, step: 900}, 300},
		{"+20 ms, half a frame", feed{gop: 50, at: 263, step: 1800}, 300},
		{"+20.01 ms, just past half a frame", feed{gop: 50, at: 263, step: 1801}, 300},
		{"+30 ms on the IDR", feed{gop: 50, at: 250, step: 2700}, 250},
		{"-30 ms", feed{gop: 50, at: 263, step: -2700}, 350},
		{"-39 ms", feed{gop: 50, at: 263, step: -3510}, 350},
		{"-10 ms on the IDR", feed{gop: 50, at: 300, step: -900}, 300},
		{"-10 ms at GOP 1 s", feed{gop: 25, at: 263, step: -900}, 300},
		{"+100 ms on the IDR", feed{gop: 50, at: 250, step: 9000}, 250},
		{"+1 frame onto a position's first frame", feed{gop: 50, at: 299, step: 3600}, 300},
		{"+100 ms onto a position's first frame", feed{gop: 50, at: 298, step: 9000}, 300},
		{"+500 ms onto a position's first frame", feed{gop: 50, at: 290, step: 45000}, 300},
		{"+900 ms onto a position's first frame", feed{gop: 50, at: 280, step: 81000}, 300},
		{"+100 ms onto a first frame at GOP 1 s", feed{gop: 25, at: 298, step: 9000}, 300},
		{"+100 ms after a lost head IDR, in its position", feed{gop: 50, lost: [2]int{300, 301}, at: 320, step: 9000}, 350},
		{"+100 ms at GOP 1 s", feed{gop: 25, at: 263, step: 9000}, 300},
		{"+900 ms at GOP 1 s", feed{gop: 25, at: 263, step: 81000}, 300},
		{"-100 ms at GOP 1 s", feed{gop: 25, at: 263, step: -9000}, 325},
		{"+100 ms at GOP 400 ms", feed{gop: 10, at: 263, step: 9000}, 300},
		{"restart after 120 ms, mid-GOP", feed{gop: 50, lost: [2]int{263, 266}, restart: true}, 316},
		{"restart after 120 ms, mid-GOP, GOP 1 s", feed{gop: 25, lost: [2]int{263, 266}, restart: true}, 316},
		{"restart after 120 ms, on a boundary", feed{gop: 50, lost: [2]int{250, 253}, restart: true}, 303},
		{"restart after 3 s", feed{gop: 50, lost: [2]int{263, 338}, restart: true}, 388},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			f := tc.feed
			f.frames = frames
			units := f.units()

			clocked := runStageClocked(t, units, options)
			placed := make([]GridUnit, 0, len(clocked))
			for _, unit := range clocked {
				placed = append(placed, unit.GridUnit)
			}

			boundaries := boundaryUnits(placed)
			if len(boundaries) != 1 {
				t.Fatalf("the run opened %d boundaries, want 1: %v", len(boundaries), describe(boundaries))
			}
			want := int64(tc.idr) * videoStep
			if tc.idr >= f.at {
				want += f.step
			}
			if got := boundaries[0].Unit.DTS; got != want {
				t.Errorf("the boundary is at dts %d, want %d: frame %d", got, want, tc.idr)
			}
			for segment, sync := range openers(placed, "v720") {
				if segment > boundaries[0].Segment && !sync {
					t.Errorf("position %d, after the Interval's first, opens off an IDR on its boundary", segment)
				}
			}
			sent := 0
			for _, unit := range units {
				if unit.TrackID == "v720" {
					sent++
				}
			}
			if got := placedOn(placed, "v720"); got != sent {
				t.Errorf("v720 placed %d of %d units sent", got, sent)
			}
			// A step of a frame or more costs at most two segments of video
			// (the user guide's Step row; ADR-0008's input-contract addendum).
			if f.step >= videoStep || f.step <= -videoStep {
				if lost := lostPositions(placed, "v720"); lost > 2 {
					t.Errorf("a step of %d ticks lost %d positions, want at most 2", f.step, lost)
				}
			}
			event := f.at
			if f.lost[1] > 0 && (f.step == 0 || f.lost[0] < event) {
				event = f.lost[0]
			}
			// A step back puts its first frames behind the last one sent before
			// it, evidence the stage holds until the timeline continues, as it
			// did before #1073. Every video unit past that comes out as it arrives.
			from := stageEpoch.Add(time.Duration(int64(event)*videoStep) * time.Second / time.Duration(MPEG2TSTimescale))
			var last int64
			for _, unit := range units {
				if unit.TrackID == "v720" && unit.ArrivalTS.Before(from) {
					last = max(last, unit.DTS)
				}
			}
			for _, unit := range clocked {
				// A judged IDR waits for the frame after it, one frame (decision 13).
				judged := unit.Unit.RandomAccess && unit.clock.Sub(unit.Unit.ArrivalTS) <= frame
				if unit.Unit.TrackID == "v720" && !unit.Unit.ArrivalTS.Before(from) && unit.Unit.DTS > last &&
					!unit.clock.Equal(unit.Unit.ArrivalTS) && !judged {
					t.Errorf("v720 dts %d came out %v after it arrived: held", unit.Unit.DTS,
						unit.clock.Sub(unit.Unit.ArrivalTS))
				}
			}
		})
	}
}

// jittered moves IDR k back by 0, 1, 3, 0, 2 or 5 ms from the fourth on, once
// the first three have locked the cadence: each pair of early IDRs opens a
// position off a sync unit after one its on-time IDR opened, and no two IDR
// steps in a row are equal, so the cadence stays locked and no step it reads
// equals it (review B1 on #1101).
func jittered(k int) int64 {
	if k < 3 {
		return 0
	}
	return []int64{0, 90, 270, 0, 180, 450}[k%6]
}

// TestARunWhoseIDRsStayOnTheirBoundariesOpensNothing is the other side: a step
// of a whole number of GOPs re-lands every IDR on a boundary; frames that never
// came, a loss nothing flagged, move no IDR, whether the IDR was among them or
// not, at GOP = d or shorter; a scene-cut IDR sits mid-position in a position
// its cadence's IDR opened, alone or after a loss, and one in a position whose
// head IDR was lost waits for the next position, which opens on its IDR
// (review B4 on #1079: it re-anchored twice); and a cadence that does not
// divide d (refused at a channel's start, TIME-9) leaves positions off a sync
// unit before any step, so a step there is no new run; and IDRs early by
// different amounts under half a frame are jitter, not a step (#1097). Each
// opens no Interval
// and places every unit sent, in the order it came.
func TestARunWhoseIDRsStayOnTheirBoundariesOpensNothing(t *testing.T) {
	t.Parallel()
	const frames = 500
	cuts := map[int]bool{280: true, 437: true}
	for _, tc := range []struct {
		name string
		feed feed
	}{
		{"one GOP of 1 s", feed{gop: 25, at: 263, step: 90000}},
		{"one GOP of 400 ms", feed{gop: 10, at: 263, step: 36000}},
		{"ten frames lost mid-GOP", feed{gop: 50, lost: [2]int{263, 273}}},
		{"eleven frames lost across the IDR", feed{gop: 50, lost: [2]int{295, 306}}},
		{"the boundary IDR lost at GOP 1 s", feed{gop: 25, lost: [2]int{299, 302}}},
		{"a scene cut", feed{gop: 50, cut: cuts}},
		{"a scene cut after three frames lost", feed{gop: 50, lost: [2]int{263, 266}, cut: cuts}},
		{"a lost head IDR and a scene cut in its position", feed{gop: 50, lost: [2]int{300, 301}, cut: map[int]bool{320: true}}},
		{"a lost head IDR and a scene cut three frames in", feed{gop: 50, lost: [2]int{300, 302}, cut: map[int]bool{303: true}}},
		{"a lost head IDR and a scene cut, GOP 1 s", feed{gop: 25, lost: [2]int{300, 301}, cut: map[int]bool{310: true}}},
		{"a lost head IDR, the frame two before it, and a scene cut", feed{gop: 50, lost: [2]int{300, 301}, drop: map[int]bool{298: true}, cut: map[int]bool{320: true}}},
		{"a cadence that does not divide d", feed{gop: 30, at: 263, step: 9000}},
		{"IDRs early by different amounts under half a frame, the cadence locked", feed{gop: 50, early: jittered}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			f := tc.feed
			f.frames = frames
			units := f.units()

			placed := runStage(t, units, options)

			if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
				t.Fatalf("%s opened %d boundaries, want 0: %v", tc.name, len(boundaries), describe(boundaries))
			}
			var sent, at int
			for _, unit := range units {
				if unit.TrackID != "v720" {
					continue
				}
				sent++
				for at < len(placed) && placed[at].Unit.TrackID != "v720" {
					at++
				}
				if at == len(placed) || placed[at].Unit.DTS != unit.DTS {
					t.Fatalf("v720 dts %d was not placed in the order it came", unit.DTS)
				}
				at++
			}
			if got := placedOn(placed, "v720"); got != sent {
				t.Errorf("v720 placed %d of %d units; a concealed unit is content", got, sent)
			}
		})
	}
}

// TestAOneGOPStepAtGOPEqualToDIsAJump is the other side of a whole-GOP step's
// heal (ADR-0008's 2026-10-16 correction, #1114): it heals only within the
// drift tolerance, half a segment. At GOP = d one GOP is a whole segment, past
// it, so the step is a jump: one Interval, on the IDR after the step, and no
// position lost, since every position opens on an IDR on its boundary. Landed
// on that IDR, every unit sent is placed; mid-GOP, the frames before the IDR
// are the jump's discard.
func TestAOneGOPStepAtGOPEqualToDIsAJump(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		feed feed
	}{
		{"mid-GOP", feed{gop: 50, at: 263, step: 2 * MPEG2TSTimescale}},
		{"on the IDR", feed{gop: 50, at: 300, step: 2 * MPEG2TSTimescale}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			f := tc.feed
			f.frames = 500
			units := f.units()

			placed := runStage(t, units, options)

			boundaries := boundaryUnits(placed)
			if len(boundaries) != 1 {
				t.Fatalf("the step opened %d boundaries, want 1: %v", len(boundaries), describe(boundaries))
			}
			if want := 300*videoStep + f.step; boundaries[0].Unit.DTS != want || !boundaries[0].Unit.RandomAccess {
				t.Errorf("the boundary is at dts %d, want the IDR at %d", boundaries[0].Unit.DTS, want)
			}
			for segment, sync := range openers(placed, "v720") {
				if !sync {
					t.Errorf("position %d opens off an IDR on its boundary", segment)
				}
			}
			if f.at%f.gop != 0 {
				return
			}
			sent := 0
			for _, unit := range units {
				if unit.TrackID == "v720" {
					sent++
				}
			}
			if got := placedOn(placed, "v720"); got != sent {
				t.Errorf("v720 placed %d of %d units sent", got, sent)
			}
		})
	}
}

// TestALossAcrossABoundaryThenASceneCutCostsTwoPositions is the residual
// ADR-0008's 2026-10-16 note accepts (#1079, nit (a)): a burst of k >= 2 frames
// lost across a boundary takes its position's head IDR, and a scene cut lands
// exactly k frames past the boundary. In its timestamps that is a step of k
// frames onto the position's first frame, so the stage re-anchors on the scene
// cut, and again when the cadence's next IDR misses the new anchor's boundary:
// two Intervals, and two positions open off an IDR on their boundary, which the
// packager drops. Telling it from the step would take a hold until the next
// cadence IDR, which the decision on #1073 rules out.
func TestALossAcrossABoundaryThenASceneCutCostsTwoPositions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		feed feed
	}{
		{"two frames lost, the cut two in", feed{gop: 50, lost: [2]int{299, 301}, cut: map[int]bool{302: true}}},
		{"three frames lost, the cut three in", feed{gop: 50, lost: [2]int{298, 301}, cut: map[int]bool{303: true}}},
		{"two frames lost, the cut two in, GOP 1 s", feed{gop: 25, lost: [2]int{299, 301}, cut: map[int]bool{302: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			f := tc.feed
			f.frames = 500

			placed := runStage(t, f.units(), options)

			if boundaries := boundaryUnits(placed); len(boundaries) != 2 {
				t.Errorf("the run opened %d boundaries, want 2: %v", len(boundaries), describe(boundaries))
			}
			var lost []int64
			for segment, sync := range openers(placed, "v720") {
				if !sync {
					lost = append(lost, segment)
				}
			}
			if len(lost) != 2 {
				t.Errorf("positions %v open off an IDR on their boundary, want 2 of them", lost)
			}
		})
	}
}

// TestABreakAfterAnUnflaggedLossStillReanchors is review B1 on #1079: a frame
// lost with no flag, 19 frames before a restart or a signalled splice, leaves
// that break to the path it always took. An unflagged restart 30 s on, a
// flagged one 3 s on, and #1062's signalled 100 ms splice, each on an IDR,
// open one Interval with the loss as without it.
func TestABreakAfterAnUnflaggedLossStillReanchors(t *testing.T) {
	t.Parallel()
	const at = 320
	breakUnits := func(lost int, jump int64, flag, signal bool) []api.MediaUnit {
		var units []api.MediaUnit
		for frame := range 600 {
			src := int64(frame) * videoStep
			arrival := stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
			pts, idr := src, frame%50 == 0
			if frame >= at {
				pts, idr = src+jump, (frame-at)%50 == 0
			}
			if frame != lost {
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts, ArrivalTS: arrival,
					RandomAccess: idr, Discontinuity: frame == at && flag, SignalledDiscontinuity: frame == at && signal})
			}
			for i, a := range audioBetween(frame) {
				p := a
				if frame >= at {
					p += jump
				}
				units = append(units, api.MediaUnit{TrackID: "a-main", PTS: p, DTS: p, RandomAccess: true,
					Discontinuity: frame == at && i == 0 && flag,
					ArrivalTS:     stageEpoch.Add(time.Duration(a) * time.Second / time.Duration(MPEG2TSTimescale))})
			}
		}
		return units
	}
	for _, tc := range []struct {
		name         string
		jump         int64
		flag, signal bool
	}{
		{"30 s forward, unflagged", 30 * MPEG2TSTimescale, false, false},
		{"3 s forward, flagged", 3 * MPEG2TSTimescale, true, false},
		{"100 ms, signalled", MPEG2TSTimescale / 10, false, true},
	} {
		for _, lost := range []int{-1, 301} {
			t.Run(fmt.Sprintf("%s/lost=%d", tc.name, lost), func(t *testing.T) {
				options := twoTracks()
				options.Classification = ladderPolicy()
				placed := runStage(t, breakUnits(lost, tc.jump, tc.flag, tc.signal), options)
				if got := len(boundaryUnits(placed)); got != 1 {
					t.Errorf("the break opened %d boundaries, want 1", got)
				}
			})
		}
	}
}

// TestALadderReanchorsOnlyWhenItsReferenceLegSteps is ADR-0012's
// blast radius for this rule. One leg other than the reference stepping 100 ms
// alone is that leg's own loss and moves no grid under its siblings, and every
// position of theirs opens on an IDR. That holds whichever leg's units come
// first among the same instant's, and when the siblings' units are stamped a
// millisecond before or after the stepped leg's (#1100: judged first, the leg
// re-anchored the channel, and each sibling lost three or four positions).
// Every leg stepping together opens one Interval, also when one leg's mux lags
// the others' by a frame. The reference leg stepping alone moves the map
// (#1262, decision O1 of 2026-10-28): one Interval, judged first or last, and
// its siblings, 100 ms off the new map, are refused and counted rather than
// placed into positions the packager drops whole.
func TestALadderReanchorsOnlyWhenItsReferenceLegSteps(t *testing.T) {
	t.Parallel()
	const frames, at, step = 500, 263, MPEG2TSTimescale / 10
	ladder := func(stepped []api.TrackID, lag map[api.TrackID]int, late map[api.TrackID]time.Duration) []api.MediaUnit {
		var units []api.MediaUnit
		for frame := range frames {
			for _, leg := range []api.TrackID{legLo, legMid, legHi} {
				pts := int64(frame) * videoStep
				if frame >= at && slices.Contains(stepped, leg) {
					pts += step
				}
				arrival := int64(frame+lag[leg]) * videoStep
				units = append(units, api.MediaUnit{TrackID: leg, PTS: pts, DTS: pts, RandomAccess: frame%50 == 0,
					ArrivalTS: stageEpoch.Add(time.Duration(arrival)*time.Second/time.Duration(MPEG2TSTimescale) + late[leg])})
			}
		}
		slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
		return units
	}
	every := []api.TrackID{legLo, legMid, legHi}
	for _, tc := range []struct {
		name       string
		reference  api.TrackID
		stepped    []api.TrackID
		lag        map[api.TrackID]int
		late       map[api.TrackID]time.Duration
		boundaries int
	}{
		{"one leg alone", legHi, []api.TrackID{legMid}, nil, nil, 0},
		{"one leg alone, its units first", legHi, []api.TrackID{legLo}, nil, nil, 0},
		{"one leg alone, its units last", legLo, []api.TrackID{legHi}, nil, nil, 0},
		{"one leg alone, its siblings' 1 ms earlier", legHi, []api.TrackID{legLo}, nil,
			map[api.TrackID]time.Duration{legLo: time.Millisecond}, 0},
		{"one leg alone, its siblings' 1 ms later", legLo, []api.TrackID{legHi}, nil,
			map[api.TrackID]time.Duration{legLo: time.Millisecond, legMid: time.Millisecond}, 0},
		{"every leg", legHi, every, nil, nil, 1},
		{"every leg, one lagging a frame", legHi, every, map[api.TrackID]int{legHi: 1}, nil, 1},
		{"every leg, one 1 ms late", legHi, every, nil, map[api.TrackID]time.Duration{legLo: time.Millisecond}, 1},
		{"the reference alone, its units first", legLo, []api.TrackID{legLo}, nil, nil, 1},
		{"the reference alone, its units last", legHi, []api.TrackID{legHi}, nil, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := &recordingReporter{}
			options := ladderTracks()
			options.ReferenceVideo, options.Report = tc.reference, report
			placed := runStage(t, ladder(tc.stepped, tc.lag, tc.late), options)
			if got := len(boundaryUnits(placed)); got != tc.boundaries {
				t.Errorf("the ladder opened %d boundaries, want %d: %v", got, tc.boundaries, describe(boundaryUnits(placed)))
			}
			if tc.boundaries != 0 && len(tc.stepped) == 1 {
				refused := map[api.TrackID]bool{}
				for _, unit := range report.unanchorable {
					refused[unit.track] = true
				}
				for _, leg := range every {
					if refused[leg] == (leg == tc.reference) {
						t.Errorf("%s refused: %t, want the legs off the reference's new map refused", leg, refused[leg])
					}
				}
			}
			if tc.boundaries != 0 {
				return
			}
			for _, leg := range every {
				if slices.Contains(tc.stepped, leg) {
					continue // the stepped leg's own loss
				}
				heads := map[int64]bool{}
				for _, gu := range placed {
					if _, seen := heads[gu.Segment]; gu.Unit.TrackID == leg && !seen {
						heads[gu.Segment] = gu.Unit.RandomAccess
					}
				}
				for segment, sync := range heads {
					if !sync {
						t.Errorf("%s: position %d opens off an IDR", leg, segment)
					}
				}
			}
		})
	}
}

// TestAMixedRateLadderReanchorsWhenItsLegsStepTogether is #1086: a ladder of
// a 25 fps leg (GOP 50) and a 50 fps leg (GOP 100), stepping together by more
// than half a 50 fps frame and less than a 25 fps frame. The 25 fps leg's IDR
// still opens its position, late; the 50 fps leg's position opens on the
// frame before its IDR, which the packager drops whole, for every later
// position. The sibling veto read the 25 fps leg as agreeing with the anchor
// because its position opened on a sync unit, though its IDR sits as far off
// the lattice as the 50 fps leg's. Stepped together, the ladder opens one
// Interval on the 50 fps leg's IDR, and every later position of either leg
// opens on an IDR on its boundary. The 50 fps leg stepping alone is its own
// loss (ADR-0012). A step of 10 ms either way, under half a 50 fps frame,
// persists on both legs, so the ladder opens one Interval on the step's first
// boundary IDR (epic #1254 decisions 11 and 13; it used to move no opener, or
// wait for a lost position going back, #1097). The 25 fps leg stepping
// 30 ms back alone is its own loss too when it is not the reference, though its
// units come first among the same instant's (#1100: it re-anchored the channel,
// and the 50 fps leg lost positions after); as the reference it moves the map
// (#1262), and the 50 fps leg, 30 ms late on the new map, is refused.
func TestAMixedRateLadderReanchorsWhenItsLegsStepTogether(t *testing.T) {
	t.Parallel()
	const frames, at = 500, 263 * videoStep // 25 fps frames; the step's source instant
	type leg struct {
		id        api.TrackID
		step, gop int64
	}
	slow, fast := leg{legHi, videoStep, 50}, leg{legLo, videoStep / 2, 100}
	ladder := func(step int64, stepped ...api.TrackID) []api.MediaUnit {
		var units []api.MediaUnit
		for _, l := range []leg{slow, fast} {
			for n := int64(0); n*l.step < frames*videoStep; n++ {
				src := n * l.step
				pts := src
				if src >= at && slices.Contains(stepped, l.id) {
					pts += step
				}
				units = append(units, api.MediaUnit{TrackID: l.id, PTS: pts, DTS: pts, RandomAccess: n%l.gop == 0,
					ArrivalTS: stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))})
			}
		}
		for src := int64(0); src < frames*videoStep; src += audioStep {
			pts := src
			if src >= at && len(stepped) == 2 {
				pts += step
			}
			units = append(units, api.MediaUnit{TrackID: legAud, PTS: pts, DTS: pts, RandomAccess: true,
				ArrivalTS: stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))})
		}
		slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
		return units
	}
	options := ladderTracks()
	delete(options.Tracks, legMid)
	options.ReferenceVideo, options.ReferenceAudio = legHi, legAud
	both := []api.TrackID{legHi, legLo}
	for _, tc := range []struct {
		name       string
		step       int64
		stepped    []api.TrackID
		boundaries int
		idr        int64 // the 25 fps frame the Interval opens at
		reference  api.TrackID
	}{
		{"+30 ms, both legs", 2700, both, 1, 300, legHi},
		{"+25 ms, both legs", 2250, both, 1, 300, legHi},
		{"+20 ms, both legs", 1800, both, 1, 300, legHi},
		{"+100 ms, both legs", 9000, both, 1, 300, legHi},
		{"-10 ms, both legs", -900, both, 1, 300, legHi},
		{"+10 ms, both legs", 900, both, 1, 300, legHi},
		{"+30 ms, the 50 fps leg alone", 2700, []api.TrackID{legLo}, 0, 0, legHi},
		{"-30 ms, the 25 fps leg alone, its units first", -2700, []api.TrackID{legHi}, 0, 0, legLo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			units := ladder(tc.step, tc.stepped...)
			options.ReferenceVideo = tc.reference
			placed := runStage(t, units, options)
			boundaries := boundaryUnits(placed)
			if len(boundaries) != tc.boundaries {
				t.Fatalf("the ladder opened %d boundaries, want %d: %v", len(boundaries), tc.boundaries, describe(boundaries))
			}
			after := int64(-1)
			if tc.boundaries == 1 {
				after = boundaries[0].Segment
				if want := tc.idr*videoStep + tc.step; boundaries[0].Unit.DTS != want {
					t.Errorf("the boundary is at dts %d, want %d: frame %d's IDR", boundaries[0].Unit.DTS, want, tc.idr)
				}
			}
			for _, l := range []leg{slow, fast} {
				if len(tc.stepped) == 1 && slices.Contains(tc.stepped, l.id) {
					continue // the stepped leg's own loss: its positions are its own
				}
				heads := openers(placed, l.id)
				if tc.boundaries == 0 { // an IDR a step under half a frame late still heads its position
					heads = map[int64]bool{}
					for _, gu := range placed {
						if _, seen := heads[gu.Segment]; gu.Unit.TrackID == l.id && !seen {
							heads[gu.Segment] = gu.Unit.RandomAccess
						}
					}
				}
				for segment, sync := range heads {
					if segment > after && !sync {
						t.Errorf("%s: position %d opens off an IDR on its boundary", l.id, segment)
					}
				}
				sent := 0
				for _, unit := range units {
					if unit.TrackID == l.id {
						sent++
					}
				}
				if got := placedOn(placed, l.id); got != sent {
					t.Errorf("%s placed %d of %d units sent", l.id, got, sent)
				}
			}
		})
	}
}

// lostPositions counts the positions from a track's first to its last that
// hold none of its units or open on a unit that is not a sync sample: what
// the packager never sees or drops whole (loseHead).
func lostPositions(placed []GridUnit, track api.TrackID) int {
	opened := map[int64]bool{}
	first, last := int64(math.MaxInt64), int64(math.MinInt64)
	for _, gu := range placed {
		if gu.Unit.TrackID != track {
			continue
		}
		if _, seen := opened[gu.Segment]; !seen {
			opened[gu.Segment] = gu.Unit.RandomAccess
		}
		first, last = min(first, gu.Segment), max(last, gu.Segment)
	}
	lost := 0
	for segment := first; segment <= last; segment++ {
		if !opened[segment] {
			lost++
		}
	}
	return lost
}

// TestAKeyframeWithinHalfAFrameOfItsBoundaryLosesNoPosition is #1103 and the
// cut rule's criterion 1 (epic #1254 decision 10). Placed by the floor of its
// timestamp, an IDR one tick early opened the position before its boundary, and
// its own position opened on the frame after it, which the packager dropped
// whole: OBS at 59.94 fps on a millisecond clock truncates every other
// boundary IDR of a 1.5015 s segment half a millisecond early, and lost 200 of
// 400 positions. Each IDR here takes the position whose boundary it is
// nearest, so none is lost, and no frame is refused: one tick early, one tick
// late, ±1 ms on every frame of a 90 kHz feed, and the OBS shape.
func TestAKeyframeWithinHalfAFrameOfItsBoundaryLosesNoPosition(t *testing.T) {
	t.Parallel()
	const frames = 500
	// ±1 ms in no pattern a GOP repeats, the anchoring IDR's 0: IDRs 50, 200,
	// 300 and 400 a millisecond early.
	jitter := func(n int) int64 { return []int64{0, -90, 90, 90, -90, 0, -90}[n%7] }
	perFrame := feed{frames: frames, gop: 50}.units()
	for i, n := 0, 0; i < len(perFrame); i++ {
		if perFrame[i].TrackID == "v720" {
			perFrame[i].PTS += jitter(n)
			perFrame[i].DTS = perFrame[i].PTS
			n++
		}
	}
	// 59.94 fps counted in milliseconds and truncated, GOP 90, d = 90 frames.
	obs := videoOnly()
	obs.SourceTimescale = 1000
	obs.SegmentDuration = 90 * VideoTimescale * 1001 / 60000
	var obsUnits []api.MediaUnit
	for n := range int64(40 * 90) {
		ms := n * 1001 / 60
		obsUnits = append(obsUnits, api.MediaUnit{TrackID: "v720", PTS: ms, DTS: ms, RandomAccess: n%90 == 0,
			ArrivalTS: stageEpoch.Add(time.Duration(n) * 1001 * time.Second / 60000)})
	}
	for _, tc := range []struct {
		name    string
		options StageOptions
		units   []api.MediaUnit
	}{
		{"every IDR one tick early", twoTracks(),
			feed{frames: frames, gop: 50, early: func(k int) int64 { return min(int64(k), 1) }}.units()},
		{"every IDR one tick late", twoTracks(),
			feed{frames: frames, gop: 50, early: func(k int) int64 { return -min(int64(k), 1) }}.units()},
		{"±1 ms on every frame", twoTracks(), perFrame},
		{"59.94 fps on a millisecond clock, truncated, GOP 90", obs, obsUnits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := tc.options
			options.Classification = ladderPolicy()

			placed := runStage(t, tc.units, options)

			if got := lostPositions(placed, "v720"); got != 0 {
				t.Errorf("%d positions lost, want 0", got)
			}
			sent := 0
			for _, unit := range tc.units {
				if unit.TrackID == "v720" {
					sent++
				}
			}
			if got := placedOn(placed, "v720"); got != sent {
				t.Errorf("v720 placed %d of %d units sent", got, sent)
			}
		})
	}
}

// TestAHoleOnTheLatticeIsAGapAtAnyLength is the cut rule's hole rule (epic
// #1254 decision 19, criterion 6): frames missing while the next still sits on
// the lattice are a gap, whatever the hole's length, from one frame to every
// frame between two IDRs, past half a segment. No Interval opens, and the IDR
// after the hole opens its own position on its boundary. The packager answers
// the position the hole is in by its own truncate-and-policy rule (ADR-0008).
func TestAHoleOnTheLatticeIsAGapAtAnyLength(t *testing.T) {
	t.Parallel()
	const frames = 500
	for _, hole := range [][2]int{{199, 200}, {190, 200}, {151, 152}, {160, 186}, {151, 200}} {
		t.Run(fmt.Sprintf("frames %d to %d", hole[0], hole[1]-1), func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			placed := runStage(t, feed{frames: frames, gop: 50, lost: hole}.units(), options)

			if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
				t.Fatalf("the hole opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
			}
			heads := openers(placed, "v720")
			first := int64(math.MaxInt64)
			for segment := range heads {
				first = min(first, segment)
			}
			for idr := 0; idr < frames; idr += 50 {
				if segment := first + int64(idr/50); !heads[segment] {
					t.Errorf("IDR %d does not open position %d on its boundary", idr, segment)
				}
			}
		})
	}
}

// TestAJumpTheJudgementOpenedIsMeasuredFromItsOwnIDR is the cut rule's
// criterion 10 (epic #1254 decision 16, the bounded check's findings 1 and 2).
// After a jump the judgement opened, the track's baseline is the jumping IDR's
// own offset, 0: taken from the next IDR instead, a jitter on that one made a
// later IDR exactly on the lattice open a second Interval onto the same map.
// And a shift of exactly half a frame that lasts is a jump late as early: the
// frame after the IDR is measured against the IDR's own slot, not rounded to
// the far one.
func TestAJumpTheJudgementOpenedIsMeasuredFromItsOwnIDR(t *testing.T) {
	t.Parallel()
	const frames = 500
	for _, tc := range []struct {
		name string
		feed feed
		idr  int // the one Interval's IDR
	}{
		{"a tick early from IDR 300, IDR 350 10 ms early alone", feed{gop: 50, at: 300, step: -1,
			early: func(k int) int64 { return map[int]int64{7: 900}[k] }}, 300},
		{"a tick early from IDR 300, IDR 350 10 ms late alone", feed{gop: 50, at: 300, step: -1,
			early: func(k int) int64 { return map[int]int64{7: -900}[k] }}, 300},
		{"+20 ms, half a frame, from IDR 300", feed{gop: 50, at: 300, step: 1800}, 300},
		{"-20 ms, half a frame, from IDR 300", feed{gop: 50, at: 300, step: -1800}, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			f := tc.feed
			f.frames = frames
			units := f.units()

			placed := runStage(t, units, options)

			boundaries := boundaryUnits(placed)
			if len(boundaries) != 1 {
				t.Fatalf("opened %d boundaries, want 1: %v", len(boundaries), describe(boundaries))
			}
			if want := int64(tc.idr)*videoStep + f.step; boundaries[0].Unit.DTS != want {
				t.Errorf("the boundary is at dts %d, want %d: IDR %d", boundaries[0].Unit.DTS, want, tc.idr)
			}
			if got := lostPositions(placed, "v720"); got != 0 {
				t.Errorf("%d positions lost, want 0", got)
			}
		})
	}
}

// TestNoUnitTakesAPositionBelowItsTracksLastIDR is the cut rule's criterion 11
// (epic #1254 decision 16, the bounded check's finding 5). An IDR half a frame
// early opens the position whose boundary it is nearest; a frame after it
// still before that boundary, but not before the IDR, belongs to the IDR's
// position, where the packager's shift presents it at or after d·N. Floored,
// it went to the position before, which the packager had settled. A frame
// presenting before the IDR would present before d·N even moved, so it is
// refused (TIME-1), and counted.
func TestNoUnitTakesAPositionBelowItsTracksLastIDR(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.Report = report
	var units []api.MediaUnit
	for _, unit := range (feed{frames: 300, gop: 50}).units() {
		if unit.TrackID == "v720" {
			units = append(units, unit)
		}
	}
	boundary := int64(200) * videoStep
	units[200].PTS, units[200].DTS = boundary-videoStep/2, boundary-videoStep/2     // IDR 200, half a frame early
	units[201].PTS, units[201].DTS = boundary-1, boundary-1                         // after the IDR, before d·N
	units[202].PTS, units[202].DTS = boundary-videoStep/2-1, boundary-videoStep/2-1 // before the IDR

	placed := runStage(t, units, options)

	segments := map[int64]int64{}
	last := int64(math.MinInt64)
	for _, gu := range placed {
		segments[gu.Unit.PTS] = gu.Segment
		if gu.Unit.RandomAccess {
			last = gu.Segment
		} else if gu.Segment < last {
			t.Errorf("pts %d took position %d, below its IDR's %d", gu.Unit.PTS, gu.Segment, last)
		}
	}
	if segments[units[201].PTS] != segments[units[200].PTS] {
		t.Errorf("the frame after the IDR is in position %d, want the IDR's %d",
			segments[units[201].PTS], segments[units[200].PTS])
	}
	if segment, placed := segments[units[202].PTS]; placed {
		t.Errorf("a frame presenting before its IDR was placed, in position %d", segment)
	}
	if len(report.implausible) != 1 {
		t.Errorf("%d units refused, want 1: the frame before its IDR", len(report.implausible))
	}
}

// TestALegConstantlyOffTheMapOpensNoInterval is the cut rule's baseline (epic
// #1254 decision 11): a rendition whose IDRs sit 10 ms off the anchor's
// boundaries from its first is not stepping, so no IDR of it is a jump.
// Judged against the grid rather than its own first offset, every IDR of it
// opened an Interval (the experiment, TestALegThatJoinsAfterTheWrapIsPlaced).
func TestALegConstantlyOffTheMapOpensNoInterval(t *testing.T) {
	t.Parallel()
	options := ladderTracks()
	delete(options.Tracks, legMid)
	var units []api.MediaUnit
	for n := range int64(500) {
		src := n * videoStep
		at := stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
		units = append(units,
			api.MediaUnit{TrackID: legHi, PTS: src, DTS: src, RandomAccess: n%50 == 0, ArrivalTS: at},
			api.MediaUnit{TrackID: legLo, PTS: src + 900, DTS: src + 900, RandomAccess: n%50 == 0, ArrivalTS: at})
	}

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	for _, leg := range []api.TrackID{legHi, legLo} {
		if got := lostPositions(placed, leg); got != 0 {
			t.Errorf("%s lost %d positions, want 0", leg, got)
		}
	}
}

// TestALadderAnchorsOnItsReferenceLegWhicheverArrivesFirst is #1390, from the
// live ladder lane: two legs stamped 30 ms apart, the later one lo, ±1 ms on
// every frame of each. Anchored on lo's IDR, hi would sit 30 ms early, past half
// a frame: its IDRs would land in the position before, and every hi position
// would open off a sync unit. The channel anchors on ReferenceVideo's IDR, hi's
// (decision 31), whichever leg's arrives first, so lo sits 30 ms late and its
// IDRs are placed on their own boundaries' positions; and lo's own IDR held
// ahead of hi's is kept, not dropped as a leading partial GOP. Nothing is lost
// either way round.
func TestALadderAnchorsOnItsReferenceLegWhicheverArrivesFirst(t *testing.T) {
	t.Parallel()
	const frames = 500
	options := ladderTracks()
	delete(options.Tracks, legMid)
	delete(options.Tracks, legAud)
	options.ReferenceVideo = legHi
	feed := func(first api.TrackID) []api.MediaUnit {
		jitter := rand.New(rand.NewSource(1390))
		var units []api.MediaUnit
		for n := range int64(frames) {
			src := n * videoStep
			at := stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
			hi, lo := src+int64(jitter.Intn(3)-1)*90, src+2700+int64(jitter.Intn(3)-1)*90
			pair := []api.MediaUnit{
				{TrackID: legHi, PTS: hi, DTS: hi, RandomAccess: n%50 == 0, ArrivalTS: at},
				{TrackID: legLo, PTS: lo, DTS: lo, RandomAccess: n%50 == 0, ArrivalTS: at},
			}
			if first == legLo {
				pair[0], pair[1] = pair[1], pair[0]
			}
			units = append(units, pair...)
		}
		return units
	}
	for _, first := range []api.TrackID{legHi, legLo} {
		t.Run(fmt.Sprintf("%s's IDR first", first), func(t *testing.T) {
			placed := runStage(t, feed(first), options)
			for _, leg := range []api.TrackID{legHi, legLo} {
				if got := lostPositions(placed, leg); got != 0 {
					t.Errorf("%s lost %d positions, want 0", leg, got)
				}
			}
		})
	}
}

// TestAnInheritedTimelineIsNeitherJudgedNorMoved is the cut rule's criterion 13
// (epic #1254 decisions 4 and 16): on an inherited timeline the encoder's own
// tfdt is the position (ING-14, and the stateless hls-program-date-time rule),
// so an IDR a tick early and a step of 10 ms that lasts are placed by their own
// decode time over d, in the order they came, held by nothing and opening no
// Interval.
func TestAnInheritedTimelineIsNeitherJudgedNorMoved(t *testing.T) {
	t.Parallel()
	const d = 2 * MPEG2TSTimescale
	units := inheritedFeed(5)
	for i := range units {
		unit := &units[i]
		switch {
		case unit.TrackID != "v720":
		case unit.DTS == 2*d: // position 2's IDR, a tick early alone
			unit.PTS, unit.DTS = unit.PTS-1, unit.DTS-1
		case unit.DTS >= 3*d: // every frame from position 3's IDR on, 10 ms early
			unit.PTS, unit.DTS = unit.PTS-900, unit.DTS-900
		}
	}

	placed := runStage(t, units, inheritedOptions())

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	var video []api.MediaUnit
	for _, unit := range units {
		if unit.TrackID == "v720" {
			video = append(video, unit)
		}
	}
	at := 0
	for _, gu := range placed {
		if gu.Unit.TrackID != "v720" {
			continue
		}
		if at == len(video) || gu.Unit.DTS != video[at].DTS {
			t.Fatalf("v720 dts %d came out of the order it was sent in", gu.Unit.DTS)
		}
		at++
		if want := floorDiv(gu.Unit.DTS, d); gu.Segment != want {
			t.Errorf("v720 dts %d took position %d, want its own %d", gu.Unit.DTS, gu.Segment, want)
		}
	}
	if at != len(video) {
		t.Errorf("v720 placed %d of %d units sent", at, len(video))
	}
}

// TestJudgeFramesIsOneToTheFramesLeftInTheGOP is the cut rule's criterion 5
// (epic #1254 decisions 13 and 25): the stage refuses a policy that judges no
// frame, or fewer, naming the range; it takes the frames left in the GOP as the
// upper bound where the GOP is known, as it judges, so a value past the GOP
// decides on the next IDR. Judging three frames, a shift the third frame
// leaves is jitter, and one all three carry is a jump. A judgement longer than
// stepTolerance measures each frame's continuity from the frame judged before
// it, so one all its frames carry is still a jump (#1624).
func TestJudgeFramesIsOneToTheFramesLeftInTheGOP(t *testing.T) {
	t.Parallel()
	for _, frames := range []int{0, -1} {
		options := twoTracks()
		options.Classification.JudgeFrames = frames
		_, err := newStage(options)
		if err == nil || !strings.Contains(err.Error(), "1 to the frames left in the GOP") {
			t.Errorf("JudgeFrames %d: newStage said %v, want a refusal naming the range", frames, err)
		}
	}

	const frames = 500
	// Frames 300 to end, IDR 300 first, 10 ms early; the rest on the lattice.
	shifted := func(gop, end int) []api.MediaUnit {
		units := feed{frames: frames, gop: gop, at: 300, step: -900}.units()
		for i := range units {
			if units[i].TrackID == "v720" && units[i].DTS >= int64(end)*videoStep-900 {
				units[i].PTS += 900
				units[i].DTS += 900
			}
		}
		return units
	}
	for _, tc := range []struct {
		name        string
		judge       int
		units       []api.MediaUnit
		wantOpensAt int // -1 for none
	}{
		{"one frame judged, the next carries it", 1, shifted(50, frames), 300},
		{"three frames judged, all carry it", 3, shifted(50, frames), 300},
		{"three frames judged, the third leaves it", 3, shifted(50, 303), -1},
		{"past the GOP: decided on the next IDR", 9, shifted(2, frames), 300},
		// Past stepTolerance's 25 frames (1 s): each frame continues the one
		// judged before it, not the IDR (#1624).
		{"30 frames judged, all carry it", 30, shifted(50, frames), 300},
		{"40 frames judged, all carry it", 40, shifted(50, frames), 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			options.Classification.JudgeFrames = tc.judge
			units := tc.units

			placed := runStage(t, units, options)

			boundaries := boundaryUnits(placed)
			if tc.wantOpensAt < 0 {
				if len(boundaries) != 0 {
					t.Fatalf("opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
				}
				return
			}
			if len(boundaries) != 1 {
				t.Fatalf("opened %d boundaries, want 1: %v", len(boundaries), describe(boundaries))
			}
			if want := int64(tc.wantOpensAt)*videoStep - 900; boundaries[0].Unit.DTS != want {
				t.Errorf("the boundary is at dts %d, want %d", boundaries[0].Unit.DTS, want)
			}
			sent := 0
			for _, unit := range units {
				if unit.TrackID == "v720" {
					sent++
				}
			}
			if got := placedOn(placed, "v720"); got != sent {
				t.Errorf("v720 placed %d of %d units sent", got, sent)
			}
		})
	}
}

// TestAJudgedJumpKeepsItsPositionWhateverItsArrival is the live jitter lane's
// finding (criterion 8 of #1257, first run): a jump the judgement opened was
// anchored by snapping the IDR's arrival down to the grid (ADR-0002), and an
// IDR that arrived a millisecond before its boundary snapped to the one
// before, so the new Interval numbered the jump's position as the last one
// and every position after it a segment early; the store pushed it past and
// the packager dropped what no longer fitted. A judged jump is a shift of the
// lattice by its step, not a new timeline: its IDR keeps the position the cut
// rule placed it in, whichever side of the boundary it arrived.
func TestAJudgedJumpKeepsItsPositionWhateverItsArrival(t *testing.T) {
	t.Parallel()
	const frames = 500
	for _, arrival := range []time.Duration{-2 * time.Millisecond, 0, 2 * time.Millisecond} {
		t.Run(fmt.Sprintf("IDR 300 arriving %v off its boundary", arrival), func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			// Every unit arrives 1 ms after its boundary's instant, not 600 ms
			// (stageEpoch), so the first anchor snaps to the boundary just
			// passed, and IDR 300 moved by arrival straddles its own.
			units := feed{frames: frames, gop: 50, at: 300, step: -900}.units()
			for i := range units {
				units[i].ArrivalTS = units[i].ArrivalTS.Add(-599 * time.Millisecond)
				if units[i].TrackID == "v720" && units[i].RandomAccess && units[i].DTS == 300*videoStep-900 {
					units[i].ArrivalTS = units[i].ArrivalTS.Add(arrival)
				}
			}

			placed := runStage(t, units, options)

			boundaries := boundaryUnits(placed)
			if len(boundaries) != 1 {
				t.Fatalf("opened %d boundaries, want 1: %v", len(boundaries), describe(boundaries))
			}
			first := int64(math.MaxInt64)
			for _, gu := range placed {
				if gu.Unit.TrackID == "v720" {
					first = min(first, gu.Segment)
				}
			}
			if got, want := boundaries[0].Segment, first+6; got != want {
				t.Errorf("IDR 300 opened position %d, want %d: six after the first", got, want)
			}
			if got := lostPositions(placed, "v720"); got != 0 {
				t.Errorf("%d positions lost, want 0", got)
			}
		})
	}
}

// TestAJudgedJumpMovesTheAnchorInstantByItsStep is TIME-8's bound (#1642, user
// 2026-11-13) at 30000/1001 fps, a 90 kHz clock and a GOP of d, with the audio
// muxed 400 ms behind its video. A step from IDR 360 within the cut rule's half
// a frame, early or late, is a judged jump whose map pins IDR 360 to its
// boundary: the instant the new anchor gives it moved from the one the anchor it
// replaced gave it by the step, at most half a frame. A late step past half a
// frame and under a frame is judged too, and moves it by more (decision 33): the
// replaced anchor carries the closed Interval's audio only below the new
// boundary, none on that anchor past it, and the one AAC frame that straddles
// the boundary on the new map is discarded on ReanchorEdge (c9bae7a8: the
// closed position may be short by that one frame). Within half a frame every
// audio unit is placed.
func TestAJudgedJumpMovesTheAnchorInstantByItsStep(t *testing.T) {
	t.Parallel()
	const (
		frame, gop, frames, idr = 3003, 60, 600, 360 // ticks, frames
		lag                     = 12                 // frames the audio is muxed behind its video
		aac                     = 1920               // 1024 samples at 48 kHz, on a 90 kHz clock
	)
	at := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(ticks) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	for _, step := range []int64{-1500, 1500, 2700} { // 16.7 ms early, late; 30 ms late
		t.Run(fmt.Sprintf("%+d ticks from IDR %d", step, idr), func(t *testing.T) {
			report := &recordingReporter{}
			options := twoTracks()
			options.SegmentDuration = Rescale(gop*frame, MPEG2TSTimescale, VideoTimescale)
			options.Classification, options.Report, options.TimingInvariants = ladderPolicy(), report, true
			var units []api.MediaUnit
			audio, sentAudio := int64(0), 0
			for n := range int64(frames) {
				src, ts := n*frame, n*frame
				if n >= idr {
					ts += step
				}
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: ts, DTS: ts, ArrivalTS: at(src), RandomAccess: n%gop == 0})
				for ; n >= lag && audio < (n-lag+1)*frame; audio += aac {
					sentAudio++
					units = append(units, api.MediaUnit{TrackID: "a-main", PTS: audio, DTS: audio, RandomAccess: true, ArrivalTS: at(src)})
				}
			}

			placed := runStage(t, units, options)

			boundaries := boundaryUnits(placed)
			if len(boundaries) != 1 || boundaries[0].Unit.DTS != idr*frame+step {
				t.Fatalf("opened %v, want one boundary on IDR %d", describe(boundaries), idr)
			}
			jump := boundaries[0]
			var replaced Anchor
			for _, gu := range placed {
				if gu.Unit.TrackID == "v720" && gu.Unit.DTS < jump.Unit.DTS {
					replaced = gu.Anchor
				}
			}
			moved := jump.Anchor.GridTime(jump.Grid, jump.Unit.PTS, VideoTimescale) - replaced.GridTime(jump.Grid, jump.Unit.PTS, VideoTimescale)
			if want := Rescale(-step, MPEG2TSTimescale, VideoTimescale); moved != want {
				t.Errorf("the jump moved IDR %d's instant by %d ticks, want %d: its step", idr, moved, want)
			}
			if within, inside := jump.Grid.WithinHalfFrame(moved, VideoTimescale), 2*step <= frame; within != inside {
				t.Errorf("the jump moved IDR %d's instant by %d ticks: within half a frame %v, want %v", idr, moved, within, inside)
			}

			boundary := jump.Anchor.GridTime(jump.Grid, jump.Unit.PTS, AudioTimescale)
			for _, gu := range placed {
				if gu.Unit.TrackID == "a-main" && gu.Anchor == replaced && replaced.GridTime(gu.Grid, gu.Unit.PTS, AudioTimescale) >= boundary {
					t.Errorf("a-main pts %d is carried by the replaced anchor past the new boundary", gu.Unit.PTS)
				}
			}
			// The one unit a late step past half a frame may cost: the AAC frame
			// the new anchor maps below its boundary and the replaced one past it.
			straddlers := 0
			if 2*step > frame {
				straddlers = 1
			}
			dropped := report.droppedTracks[ReanchorEdge]["a-main"]
			if got := placedOn(placed, "a-main"); got+dropped != sentAudio || dropped > straddlers {
				t.Errorf("a-main placed %d and discarded %d of %d units sent, want at most %d discarded", got, dropped, sentAudio, straddlers)
			}
			for id, n := range report.invariants {
				if n != 0 {
					t.Errorf("invariant %s broken %d times, want none", id, n)
				}
			}
		})
	}
}

// TestAJudgedJumpCarriesTheClosedIntervalsAudio is the cut rule's decision 26
// (epic #1254), from the live jitter lane's teardown sweep: a transport stream
// muxes its audio behind its video, so when a judged jump re-anchors on a video
// IDR the closed Interval's audio is still in flight. The new anchor maps it
// below its own boundary, and it was discarded on the re-anchor edge: 296 a-main
// units over 18 Intervals in five minutes, the position before each jump
// concealed 200 to 700 ms short. A judged jump moves the lattice by at most half
// a frame, so the anchor it replaced still places that audio where it was
// going: every unit is placed, none is discarded, and the closed Interval's
// audio keeps the map its video was placed by.
func TestAJudgedJumpCarriesTheClosedIntervalsAudio(t *testing.T) {
	t.Parallel()
	const (
		frames = 500
		idr    = 300
		lag    = 12 // frames the audio is muxed behind its video: 480 ms
	)
	at := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(ticks) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	for _, step := range []int64{-900, 900} {
		t.Run(fmt.Sprintf("video %+d ticks from IDR %d, audio %d frames behind", step, idr, lag), func(t *testing.T) {
			report := &recordingReporter{}
			options := twoTracks()
			options.Classification = ladderPolicy()
			options.Report = report
			var units []api.MediaUnit
			sentAudio := 0
			for frame := range frames {
				src := int64(frame) * videoStep
				ts := src
				if frame >= idr {
					ts += step
				}
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: ts, DTS: ts,
					ArrivalTS: at(src), RandomAccess: frame%50 == 0})
				if frame < lag {
					continue
				}
				for _, pts := range audioBetween(frame - lag) {
					sentAudio++
					units = append(units, api.MediaUnit{TrackID: "a-main", PTS: pts, DTS: pts,
						RandomAccess: true, ArrivalTS: at(src)})
				}
			}

			placed := runStage(t, units, options)

			boundaries := boundaryUnits(placed)
			if len(boundaries) != 1 || boundaries[0].Unit.DTS != idr*videoStep+step {
				t.Fatalf("opened %v, want one boundary on IDR %d", describe(boundaries), idr)
			}
			if got := report.droppedTracks[ReanchorEdge]["a-main"]; got != 0 {
				t.Errorf("%d a-main units discarded at the jump, want 0", got)
			}
			if got := placedOn(placed, "a-main"); got != sentAudio {
				t.Errorf("a-main placed %d of %d units sent", got, sentAudio)
			}
			var offset *int64
			for _, gu := range placed {
				if gu.Unit.TrackID != "a-main" || gu.Unit.PTS >= idr*videoStep {
					continue
				}
				got := gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, AudioTimescale) -
					Rescale(gu.Unit.PTS, MPEG2TSTimescale, AudioTimescale)
				if offset == nil {
					offset = &got
				} else if got != *offset {
					t.Errorf("a-main pts %d is placed %d ticks off the closed Interval's map", gu.Unit.PTS, got-*offset)
				}
			}
		})
	}
}

// TestALateStepOfAFrameUnderJitterReanchorsWithinAGOP is criterion 12 under
// ±1 ms jitter on every video timestamp (decision 32; review r1 B1 on #1389):
// a one-frame late step, mid-GOP or on the IDR, over 40 draws. Unjittered it
// re-anchors on the step's IDR (mid-GOP, the frame before it lands on the
// boundary and misplaced takes the position) or on the next (on the IDR, which
// opens its position a frame late), and costs at most one position. Jittered,
// the frame before an IDR often lands below its boundary, so the IDR opens its
// own position a frame late and misplaced never sees it, and the frames after
// it cannot tell a whole-frame step from jitter: positions presented a frame
// late, GOP after GOP, until a judgement happened to read jitter as a jump. An
// IDR as late as the one before it re-anchors (lateAgain), so within a GOP of
// the step an Interval opens, no more positions open off a sync unit than one,
// and from the next GOP on every IDR opens its position within half a frame of
// its boundary.
func TestALateStepOfAFrameUnderJitterReanchorsWithinAGOP(t *testing.T) {
	t.Parallel()
	const (
		frames = 600
		gop    = 50
		step   = videoStep
	)
	options := twoTracks()
	options.Classification = ladderPolicy()
	offSync := func(placed []GridUnit) int {
		n, seen := 0, map[int64]bool{}
		for _, gu := range placed {
			if gu.Unit.TrackID != "v720" || seen[gu.Segment] {
				continue
			}
			seen[gu.Segment] = true
			if !gu.Unit.RandomAccess {
				n++
			}
		}
		return n
	}
	for _, at := range []int{265, 300} {
		idr := int64((at + gop - 1) / gop * gop)
		t.Run(fmt.Sprintf("one frame late from frame %d", at), func(t *testing.T) {
			for seed := int64(1); seed <= 40; seed++ {
				steady := runStage(t, feed{frames: frames, gop: gop, jitter: seed}.units(), options)
				placed := runStage(t, feed{frames: frames, gop: gop, at: at, step: step, jitter: seed}.units(), options)
				opened := false
				for _, b := range boundaryUnits(placed) {
					if frame := (b.Unit.DTS - step + videoStep/2) / videoStep; frame == idr || frame == idr+gop {
						opened = true
					}
				}
				if !opened {
					t.Errorf("seed %d: no Interval opened on IDR %d or %d", seed, idr, idr+gop)
				}
				if lost := offSync(placed) - offSync(steady); lost > 1 {
					t.Errorf("seed %d: %d more positions opened off a sync unit than unstepped, want at most 1", seed, lost)
				}
				for _, gu := range placed {
					if gu.Unit.TrackID != "v720" || !gu.Unit.RandomAccess || gu.Unit.DTS < (idr+gop)*videoStep+step-videoStep/2 {
						continue
					}
					track, _ := gu.Grid.Track(VideoTimescale)
					off := gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, VideoTimescale) - track.PresentationStart(gu.Segment)
					if !gu.Grid.WithinHalfFrame(off, VideoTimescale) {
						t.Errorf("seed %d: the IDR at dts %d opens its position %d ticks off its boundary", seed, gu.Unit.DTS, off)
						break
					}
				}
			}
		})
	}
}

// TestALateStepWithAGOPShorterThanDReanchorsOnTheNextBoundaryIDR is #1927's
// two ladders: every track stepped a frame late, less a few ticks, with half a
// position between IDRs. The step's own IDR judged as jitter (its frames tie
// with the baseline), and lateAgain measured the IDR before the next boundary,
// in the middle of its position, from that position's start: half a position
// off, never as late as the boundary IDR, so the reference stayed a frame late
// on the map and the legs past their own frame were refused, two positions each
// with no Interval. lateAgain now reads the last IDR that opened its position,
// the step's own, and the boundary IDR after it re-anchors. The third ladder is
// review r1's of #1935: a step under a frame from mid-position, which judge
// re-anchors on at the next boundary with the sibling keyed early held beside
// it; read as late again there, the sibling's IDR fell before the new anchor and
// lost that position too.
func TestALateStepWithAGOPShorterThanDReanchorsOnTheNextBoundaryIDR(t *testing.T) {
	law4 := oracleLaws[slices.IndexFunc(oracleLaws, func(l oracleLaw) bool { return l.name == "4" })]
	for _, f := range []timingshapes.Feed{
		// ORACLE_SEED=1112's law 4 draw.
		{
			Name: "ladder +2950", Family: "ladder", Source: timingshapes.MPEGTS, Clock: 90,
			Rate: api.Rational{Num: 30, Den: 1}, Declared: true, GOP: 60, Segment: 4 * time.Second, Frames: 600,
			Legs: []timingshapes.Leg{
				{ID: timingshapes.V1080, Stepped: true},
				{ID: timingshapes.V720, Skew: 2033, Stepped: true},
				{ID: timingshapes.V540, Double: true, Skew: 575, Stepped: true},
			},
			Audio: true, StepAt: 240, Step: 2950, StepAudio: true, Phase: 1088 * time.Millisecond,
			Order: []api.TrackID{timingshapes.V720, timingshapes.V540, timingshapes.V1080},
		},
		// ORACLE_SEED=4471's.
		{
			Name: "ladder +2956", Family: "ladder", Source: timingshapes.MPEGTS, Clock: 90,
			Rate: api.Rational{Num: 30, Den: 1}, Declared: true, GOP: 30, Segment: 2 * time.Second, Frames: 300,
			Legs: []timingshapes.Leg{
				{ID: timingshapes.V1080, Stepped: true},
				{ID: timingshapes.V720, Double: true, Skew: 34, Stepped: true},
			},
			Audio: true, StepAt: 120, Step: 2956, StepAudio: true, Phase: 1216 * time.Millisecond,
			Order: []api.TrackID{timingshapes.V720, timingshapes.V1080},
		},
		// ORACLE_SEED=1112's law 4 draw 128565, #1451's shape, green at base.
		{
			Name: "ladder +1525", Family: "ladder", Source: timingshapes.MPEGTS,
			Rate: api.Rational{Num: 30, Den: 1}, Declared: true, GOP: 15, Segment: time.Second, Frames: 150,
			Legs: []timingshapes.Leg{
				{ID: timingshapes.V1080, Stepped: true},
				{ID: timingshapes.V720, Skew: 151, Stepped: true},
				{ID: timingshapes.V540, Double: true, Skew: -140, Stepped: true},
			},
			Audio: true, StepAt: 61, Step: 1525, StepAudio: true, Phase: 800 * time.Millisecond,
			Order: []api.TrackID{timingshapes.V1080, timingshapes.V540, timingshapes.V720},
		},
	} {
		t.Run(f.Name, func(t *testing.T) {
			if !law4.applies(f) {
				t.Fatalf("%s: outside law 4's domain: %s", f, f.Outside())
			}
			for _, broke := range law4.holds(t, runOracle(t, f)) {
				t.Errorf("%s: %s", f, broke)
			}
		})
	}
}

// TestAKeyframeLateOnItsOwnTwiceInARowOpensNothing is criterion 4's "jitter on
// the IDR alone opens none" against lateAgain (review r2 R2-B1 on #1389): an
// encoder stamping its keyframes late on their own, more than half a frame, on
// two IDRs of every three, the frames after each still on the lattice. Two such
// IDRs in a row sit as late as each other, but the frames between them do not
// carry it, so it is jitter, judged as such: read as a step, the lattice moved
// off the frames and the next IDR on time opened its position off a sync unit,
// a third of all positions lost (99 of 300 over 10 min at 5981a80f).
//
// Review r3 R3-B1 adds a frame lost mid-GOP, and a lateness just past half a
// frame under ±1 ms jitter on every frame: a check that counted the frames
// after the last IDR read the one as the frames carrying the lateness, and the
// other whenever the GOP's last frame jittered late (cde275c4). Review r4 adds
// that lateness on every IDR under jitter, which cde275c4 read as steps without
// losing a position (6 to 30 Intervals in 13 of 20 seeds). A jittered row runs
// 20 seeds.
func TestAKeyframeLateOnItsOwnTwiceInARowOpensNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		source int64
		rate   api.Rational
		gop    int
		late   func(k int) float64 // the k-th IDR's lateness in source ticks
		lost   int                 // the frame of every GOP that never arrives; 0 for none
		jitter float64             // every frame moves by -1, 0 or +1 of this, in source ticks
		every  bool                // every IDR after the first is late, not two of every three
	}{
		{"29.97 fps, GOP 60, 90 kHz, 17 to 25 ms", MPEG2TSTimescale, api.Rational{Num: 30000, Den: 1001}, 60,
			func(k int) float64 { return 1530 + float64(k%8)*90 }, 0, 0, false},
		{"59.94 fps, GOP 120, a millisecond clock, 10, 11, 13 or 14 ms", 1000, api.Rational{Num: 60000, Den: 1001}, 120,
			func(k int) float64 { return 9 + float64(k%6) }, 0, 0, false},
		{"29.97 fps, GOP 60, 90 kHz, 17 to 25 ms, one frame lost per GOP", MPEG2TSTimescale,
			api.Rational{Num: 30000, Den: 1001}, 60, func(k int) float64 { return 1530 + float64(k%8)*90 }, 30, 0, false},
		{"59.94 fps, GOP 120, a millisecond clock, 10, 11, 13 or 14 ms, one frame lost per GOP", 1000,
			api.Rational{Num: 60000, Den: 1001}, 120, func(k int) float64 { return 9 + float64(k%6) }, 60, 0, false},
		{"29.97 fps, GOP 60, 90 kHz, 17.0 to 17.6 ms, ±1 ms jitter", MPEG2TSTimescale,
			api.Rational{Num: 30000, Den: 1001}, 60, func(k int) float64 { return 1530 + float64(k%4)*18 }, 0, 90, false},
		{"29.97 fps, GOP 60, 90 kHz, 17.0 to 17.6 ms on every IDR, ±1 ms jitter", MPEG2TSTimescale,
			api.Rational{Num: 30000, Den: 1001}, 60, func(k int) float64 { return 1530 + float64(k%4)*18 }, 0, 90, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const positions = 60
			seeds := int64(1)
			if tc.jitter != 0 {
				seeds = 20
			}
			for seed := range seeds {
				jitter := rand.New(rand.NewSource(seed))
				var units []api.MediaUnit
				for frame := range positions * tc.gop {
					v := float64(frame) * float64(tc.source) * float64(tc.rate.Den) / float64(tc.rate.Num)
					v += float64(jitter.Intn(3)-1) * tc.jitter
					if tc.lost != 0 && frame%tc.gop == tc.lost {
						continue
					}
					if k := frame / tc.gop; frame%tc.gop == 0 && k != 0 && (tc.every || k%3 != 0) {
						v += tc.late(k)
					}
					ts := int64(math.Floor(v + 0.5))
					units = append(units, api.MediaUnit{TrackID: "v720", PTS: ts, DTS: ts,
						ArrivalTS: stageEpoch.Add(time.Duration(float64(frame)*float64(time.Second)*
							float64(tc.rate.Den)/float64(tc.rate.Num)) + 50*time.Millisecond),
						RandomAccess: frame%tc.gop == 0})
				}
				d := int64(tc.gop) * VideoTimescale * tc.rate.Den / tc.rate.Num
				options := videoOnly()
				options.SourceTimescale = tc.source
				options.SegmentDuration = d
				options.FrameRate = tc.rate
				options.Classification = api.ClassificationPolicy{
					DriftTolerance: time.Duration(d) * time.Second / time.Duration(VideoTimescale) / 2, Debounce: 8, JudgeFrames: 1}
				placed := runStage(t, units, options)
				// Under jitter, a keyframe this near half a frame late on two IDRs
				// of three is judge's to read either way (decision 11), and a jump
				// it judges loses nothing: only the positions are held there.
				if n := len(boundaryUnits(placed)); n != 0 && (tc.jitter == 0 || tc.every) {
					t.Errorf("seed %d: %d Intervals opened, want none: the keyframes alone were late", seed, n)
				}
				lost, last := 0, int64(math.MinInt64)
				for _, gu := range placed {
					if gu.Segment <= last {
						continue
					}
					if last != math.MinInt64 {
						lost += int(gu.Segment - last - 1)
					}
					if !gu.Unit.RandomAccess {
						lost++
					}
					last = gu.Segment
				}
				if lost != 0 {
					t.Errorf("seed %d: %d positions lost, want 0", seed, lost)
				}
			}
		})
	}
}

// TestAnEarlyStepPastHalfAFrameLosesAtMostOnePosition is #1384 (epic #1254
// decision 21; #1256 law 4; ADR-0008's #1156 correction): a step back by more
// than half a frame and less than one puts the step's first IDR in the tail of
// the position before its boundary, which loses the position after it, and
// re-anchors on the next IDR it misplaces, whatever the jitter on the IDRs
// after it. On or off the step's IDR, before the cadence locks (frames 30 and
// 75) and after, with every level of the bounded check on the IDR after the
// step's first, that IDR back on its boundary with a scene cut after it, or
// ±1 ms and a tick on every IDR, an Interval opens and at most one position is
// lost.
//
// The opener after the step's first IDR read the step's own short interval as
// its frame, and so a lost head IDR's gap, for as long as it stayed in the
// window: the IDRs after it re-anchored only on a step equal to the cadence to
// the tick, and lost three positions at a tick of jitter. A step in the first
// two GOPs kept any cadence from locking, which misplaced needed. An IDR
// jittered back onto its boundary opened its position on time and left the
// lost one with no IDR, which misplaced read as a run it had had its IDR for.
func TestAnEarlyStepPastHalfAFrameLosesAtMostOnePosition(t *testing.T) {
	t.Parallel()
	const (
		frames = 500
		gop    = 50
	)
	options := twoTracks()
	options.Classification = ladderPolicy()
	everyIDR := func(k int) int64 { return []int64{90, -90, 1, -1, 0}[k%5] }
	for _, at := range []int{30, 75, 125, 150} {
		first := (at + gop - 1) / gop * gop
		next := func(level int64) func(k int) int64 {
			return func(k int) int64 {
				if k*gop == first+gop {
					return -level
				}
				return 0
			}
		}
		for _, step := range []int64{-1801, -2700, -3599} {
			type jitter struct {
				name  string
				early func(k int) int64
				cut   map[int]bool
			}
			var jitters []jitter
			for _, level := range []int64{-1800, -900, -1, 0, 1, 900, 1800} {
				jitters = append(jitters, jitter{fmt.Sprintf("IDR %d at %+d", first+gop, level), next(level), nil})
			}
			// Back on its boundary, then a scene cut in its position: the
			// cadence's next IDR, not the cut, is the run's first. Before the
			// cadence locks, the cut keeps it from locking, and this costs two.
			for _, cut := range []int{10, 35} {
				if at < 2*gop {
					break
				}
				jitters = append(jitters, jitter{fmt.Sprintf("IDR %d at +1800, a scene cut %d frames on", first+gop, cut),
					next(1800), map[int]bool{first + gop + cut: true}})
			}
			jitters = append(jitters, jitter{"±1 ms and a tick on every IDR after it", func(k int) int64 {
				if k*gop > first {
					return everyIDR(k)
				}
				return 0
			}, nil})
			for _, j := range jitters {
				t.Run(fmt.Sprintf("%d from frame %d, %s", step, at, j.name), func(t *testing.T) {
					f := feed{frames: frames, gop: gop, at: at, step: step, early: j.early, cut: j.cut}
					placed := runStage(t, f.units(), options)
					if n := len(boundaryUnits(placed)); n == 0 {
						t.Errorf("no Interval opened")
					}
					if lost := lostPositions(placed, "v720"); lost > 1 {
						t.Errorf("%d positions lost, want at most 1", lost)
					}
				})
			}
		}
	}
}

// TestAOneFrameLateStepWithItsIDRHalfAFrameLateReanchors is review r1 B1 on
// #1408: a one-frame late step, on an IDR or mid-GOP, whose next IDR jitter
// put back half a frame, to half a frame late. The frame before that IDR
// opens its position off a sync unit, and the IDR, half a frame off its
// boundary, sits on the lattice, so misplaced passes it. Every position after
// that one then follows one that opened off a sync unit, and was refused as a
// run misplaced had had its IDR for, though that IDR was on the lattice. Only
// a7d650bd's misread of the IDR's short step as a lost head IDR's gap let an
// IDR after it through, three positions late; back by a whole frame, onto its
// boundary, nothing did. The cadence's next IDR re-anchors: at most ADR-0008's
// two segments, whether the IDR came back half a frame, three quarters or one.
func TestAOneFrameLateStepWithItsIDRHalfAFrameLateReanchors(t *testing.T) {
	t.Parallel()
	options := twoTracks()
	options.Classification = ladderPolicy()
	for _, at := range []int{150, 175} {
		for _, back := range []int64{videoStep / 2, videoStep * 3 / 4, videoStep} {
			t.Run(fmt.Sprintf("from frame %d, IDR 200 %d ticks back", at, back), func(t *testing.T) {
				f := feed{frames: 1500, gop: 50, at: at, step: videoStep, early: func(k int) int64 {
					if k == 4 {
						return back
					}
					return 0
				}}
				placed := runStage(t, f.units(), options)
				if n := len(boundaryUnits(placed)); n == 0 {
					t.Errorf("no Interval opened")
				}
				if lost := lostPositions(placed, "v720"); lost > 2 {
					t.Errorf("%d positions lost, want at most 2", lost)
				}
			})
		}
	}
}

// TestAOneFrameLateStepBeforeTheCadenceLocksReanchors is #1401: a one-frame
// late step inside a channel's first two GOPs, before two IDR steps agree on a
// cadence, opens the step's IDR's position on the frame before it, at the
// boundary. misplaced needed a locked cadence for its lattice, and from the
// lock on every position followed one that had opened off a sync unit: every
// later position was lost. An IDR that came d's frames after the last is
// judged on d's lattice, so it re-anchors and loses its one position. A feed
// whose IDRs keep no count of d's frames is judged on no lattice, as before:
// it opens no Interval.
func TestAOneFrameLateStepBeforeTheCadenceLocksReanchors(t *testing.T) {
	t.Parallel()
	options := twoTracks()
	options.Classification = ladderPolicy()
	for _, at := range []int{30, 75} {
		t.Run(fmt.Sprintf("from frame %d", at), func(t *testing.T) {
			placed := runStage(t, feed{frames: 500, gop: 50, at: at, step: videoStep}.units(), options)
			if n := len(boundaryUnits(placed)); n == 0 {
				t.Errorf("no Interval opened")
			}
			if lost := lostPositions(placed, "v720"); lost > 1 {
				t.Errorf("%d positions lost, want at most 1", lost)
			}
		})
	}
	for name, idrs := range map[string][]int{
		"IDRs 31 to 56 frames apart":  {0, 37, 81, 130, 162, 215, 251, 300, 333, 389, 420, 470, 512, 560, 601, 655, 690, 741},
		"IDRs 60 to 100 frames apart": {0, 70, 160, 230, 330, 390, 480, 560, 640, 720},
	} {
		t.Run(name, func(t *testing.T) {
			cut := map[int]bool{}
			for _, frame := range idrs {
				cut[frame] = true
			}
			placed := runStage(t, feed{frames: 760, gop: 760, cut: cut}.units(), options)
			if n := len(boundaryUnits(placed)); n != 0 {
				t.Errorf("%d Intervals opened, want none: %v", n, describe(boundaryUnits(placed)))
			}
		})
	}
}

// TestAnEarlyStepPastHalfAFrameAtGOPHalfOfDLosesAtMostOnePosition is #1410
// (#1384 at a GOP of d/2; decision 21; ADR-0008's #1156 correction): a step
// back by more than half a frame and less than one, on an IDR, puts that IDR in
// the tail of the position before its boundary and loses the position after
// it. When jitter put the next IDR back onto its lattice point, that IDR was
// the lost position's first and on the lattice, so misplaced passed it, and
// the cadence's IDR after it, short of the next boundary by the step, was
// refused as the position's second: it lost that position too, and the IDR
// after it re-anchored two positions late. With every level of the bounded
// check on the next IDR, and with a scene cut between it and the cadence's IDR
// after it, an Interval opens and at most one position is lost.
func TestAnEarlyStepPastHalfAFrameAtGOPHalfOfDLosesAtMostOnePosition(t *testing.T) {
	t.Parallel()
	const gop = 25
	options := twoTracks()
	options.Classification = ladderPolicy()
	for _, step := range []int64{-1801, -2700, -3599} {
		for _, level := range []int64{-1800, -900, -1, 0, 1, 900, 1800} {
			for _, cut := range []int{0, 10} {
				name := fmt.Sprintf("%d from frame 150, IDR 175 at %+d", step, level)
				f := feed{frames: 1000, gop: gop, at: 150, step: step, early: func(k int) int64 {
					if k*gop == 175 {
						return -level
					}
					return 0
				}}
				if cut != 0 {
					name += fmt.Sprintf(", a scene cut %d frames on", cut)
					f.cut = map[int]bool{175 + cut: true}
				}
				t.Run(name, func(t *testing.T) {
					placed := runStage(t, f.units(), options)
					if n := len(boundaryUnits(placed)); n == 0 {
						t.Errorf("no Interval opened")
					}
					if lost := lostPositions(placed, "v720"); lost > 1 {
						t.Errorf("%d positions lost, want at most 1", lost)
					}
				})
			}
		}
	}
}

// TestAnEarlyStepOnAMillisecondClockWithItsNextIDRJitteredBackLosesAtMostOnePosition
// is #1472 (#1384's bound; law 4; TIME-8): on a millisecond clock, an early
// step under a frame whose next IDR, or the first frame after the step's IDR,
// jitter put back by just under half a frame. The step's IDR sits in the tail
// of the position before its boundary, which loses the position after it, and
// the cadence's next IDR, the step off the lattice, re-anchors. misplaced read
// that IDR as the cadence's only when its step from the position's own IDR was
// within half a frame of the cadence, and that step carries the jittered IDR's
// jitter and both stamps' millisecond cut: 765 ticks at 59.94, past 750.75, so
// it was passed over and its position lost too. The frame after the step's IDR
// came 1,530 ticks past the median millisecond step (2,970 at 29.97), and was
// read as a lost head IDR's gap that no IDR after it was judged against. The
// encoder counted a cadence of frames between the two IDRs, none lost: at GOP
// d and d/2, one Interval opens and at most one position is lost.
func TestAnEarlyStepOnAMillisecondClockWithItsNextIDRJitteredBackLosesAtMostOnePosition(t *testing.T) {
	ntsc := api.Rational{Num: 30000, Den: 1001}
	double := api.Rational{Num: 60000, Den: 1001}
	shape := func(name string, rate api.Rational, round bool, gop int, d time.Duration, frames int,
		phase time.Duration, at int, step int64, jitter map[int]int64) timingshapes.Feed {
		return timingshapes.Feed{Name: name, Family: "step", Source: timingshapes.MPEGTS, Clock: 90, Round: round,
			Rate: rate, Declared: true, GOP: gop, Segment: d, Frames: frames, Phase: phase, StepAt: at, Step: step,
			Legs: []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true, Jitter: jitter}}}
	}
	torn := shape("GOP d at 59.94 with audio, the step before the cadence's IDR torn by the last stamped step",
		double, false, 30, 500500*time.Microsecond, 300, 88*time.Millisecond, 120, -761, map[int]int64{150: 750, 151: -230})
	torn.Audio, torn.StepAudio = true, true
	feeds := []timingshapes.Feed{
		torn,
		shape("GOP d at 59.94, the cadence's IDR after the jittered one passed over", double, false, 120,
			2002*time.Millisecond, 1200, 711*time.Millisecond, 360, -1181, map[int]int64{480: 750}),
		shape("GOP d/2 at 29.97, the cadence's IDR after the jittered one passed over", ntsc, false, 60,
			4004*time.Millisecond, 600, 1784*time.Millisecond, 332, -2888, map[int]int64{420: 1501}),
		shape("GOP d/2 at 30 rounded, the cadence's IDR after the jittered one passed over", api.Rational{Num: 30, Den: 1},
			true, 15, time.Second, 150, 862*time.Millisecond, 79, -2206, map[int]int64{105: 1500, 106: 682}),
		shape("GOP d/2 at 29.97, the frame after the step's IDR read as a lost head IDR's gap", ntsc, false, 15,
			1001*time.Millisecond, 150, 86*time.Millisecond, 38, -2401, map[int]int64{61: 1501}),
	}
	for _, f := range timingshapes.Named() {
		if strings.HasPrefix(f.Name, "#1472") {
			feeds = append(feeds, f)
		}
	}
	for _, f := range feeds {
		t.Run(f.Name, func(t *testing.T) {
			r := runOracle(t, f)
			if n := len(boundaryUnits(r.placed)); n != 1 {
				t.Errorf("%d Intervals opened, want 1", n)
			}
			if lost := lostPositions(r.placed, timingshapes.V720); lost > 1 {
				t.Errorf("%d positions lost, want at most 1", lost)
			}
		})
	}
}

// TestAStepAtGOPHalfOfDWithItsNextIDRJitteredBackPastHalfAFrameReanchors is
// review r1 B1 on #1408 at a GOP of d/2 (#1410, review r2 N3): a one-frame late
// step, on an IDR or mid-GOP, whose IDR on the next boundary jitter put back
// three quarters of a frame or a whole one, and a step back by more than half a
// frame and less than one, on an IDR, whose next IDR jitter put three quarters
// of a frame late. The next IDR's position opens off a sync unit with the IDR
// on the lattice, and the cadence's IDR after it is more than half a frame off
// one cadence from it, so misplaced does not judge it there. Every later
// position then followed one that opened off a sync unit: refused as a run
// misplaced had had its IDR for, 17 positions were lost. The cadence's IDR in
// the position after re-anchors: at most ADR-0008's two segments.
func TestAStepAtGOPHalfOfDWithItsNextIDRJitteredBackPastHalfAFrameReanchors(t *testing.T) {
	t.Parallel()
	options := twoTracks()
	options.Classification = ladderPolicy()
	type shape struct {
		name       string
		at, idr    int
		step, back int64
	}
	var shapes []shape
	for _, at := range []int{163, 175} {
		for _, back := range []int64{videoStep * 3 / 4, videoStep} {
			shapes = append(shapes, shape{fmt.Sprintf("+%d from frame %d, IDR 200 %d ticks back", videoStep, at, back),
				at, 200, videoStep, back})
		}
	}
	for _, step := range []int64{-1801, -2700, -3599} {
		shapes = append(shapes, shape{fmt.Sprintf("%d from frame 150, IDR 175 at +%d", step, videoStep*3/4),
			150, 175, step, -videoStep * 3 / 4})
	}
	for _, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			f := feed{frames: 1000, gop: 25, at: s.at, step: s.step, early: func(k int) int64 {
				if k*25 == s.idr {
					return s.back
				}
				return 0
			}}
			placed := runStage(t, f.units(), options)
			if n := len(boundaryUnits(placed)); n == 0 {
				t.Errorf("no Interval opened")
			}
			if lost := lostPositions(placed, "v720"); lost > 2 {
				t.Errorf("%d positions lost, want at most 2", lost)
			}
		})
	}
}

// TestASteadyOffNominalRateLosesNothing is the TIME-5 note (epic #1254
// decisions 22, 27 and 35; the PRD's camera row): a source whose timestamps run
// steadily off the rate the channel declares, as the capture cameras of the
// 2026-10-26 replay ran about 570 ppm fast against their declared 30 fps, or a
// 29.97 fps encoder feeds a channel declared 30. Each keyframe sits a little
// further from its slot than the last, and the frame after it as far: a shift
// that persists, so it is a jump (decision 11), judged against that keyframe's
// own offset of 0 after it (decision 16). It loses no position and places every
// unit, at the cost of at most one Interval per keyframe.
func TestASteadyOffNominalRateLosesNothing(t *testing.T) {
	t.Parallel()
	const frames, gop = 1800, 60 // a minute at 30 fps, a keyframe every 2 s
	for _, tc := range []struct {
		name     string
		num, den int64 // seconds per frame the timestamps count
	}{
		{"a camera 570 ppm fast against a declared 30 fps", 1_000_570, 30_000_000},
		{"29.97 fps into a declared 30", 1001, 30000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := videoOnly()
			options.Classification = ladderPolicy()
			options.SourceTimescale = MPEG2TSTimescale
			options.FrameRate = api.Rational{Num: 30, Den: 1}
			var units []api.MediaUnit
			for n := range int64(frames) {
				ts := n * MPEG2TSTimescale * tc.num / tc.den
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: ts, DTS: ts, RandomAccess: n%gop == 0,
					ArrivalTS: stageEpoch.Add(time.Duration(ts) * time.Second / time.Duration(MPEG2TSTimescale))})
			}

			placed := runStage(t, units, options)

			if got := placedOn(placed, "v720"); got != frames {
				t.Errorf("v720 placed %d of %d units sent", got, frames)
			}
			if lost := lostPositions(placed, "v720"); lost != 0 {
				t.Errorf("%d positions lost, want 0", lost)
			}
			opened := map[int64]bool{}
			for _, boundary := range boundaryUnits(placed) {
				if !boundary.Unit.RandomAccess || opened[boundary.Unit.DTS] {
					t.Errorf("an Interval opened on dts %d, which is not a keyframe's first", boundary.Unit.DTS)
				}
				opened[boundary.Unit.DTS] = true
			}
			if len(opened) > frames/gop {
				t.Errorf("%d Intervals in %d keyframes, want at most one per keyframe", len(opened), frames/gop)
			}
			t.Logf("%d Intervals in %d keyframes", len(opened), frames/gop)
		})
	}
}

// TestAnInheritedTimelinesSkewIsItsDeliveryLatency is the user guide's
// inherited-timeline row (runbook A16): on cmaf-ingest-tfdt and
// hls-program-date-time the encoder's own timestamps, on the Unix epoch, are
// the positions, so open_origin_ingest_clock_skew_seconds, grid time minus
// arrival, reads how long after its own instant each unit arrived: the delivery
// latency, as a negative skew, on every track.
func TestAnInheritedTimelinesSkewIsItsDeliveryLatency(t *testing.T) {
	t.Parallel()
	origin := time.Unix(0, 0)
	since := stageEpoch.Sub(origin).Truncate(2 * time.Second) // a boundary of d
	for _, late := range []time.Duration{0, 3 * time.Second} {
		units := inheritedFeed(5)
		for i := range units {
			own := time.Duration(units[i].PTS) * time.Second / time.Duration(MPEG2TSTimescale)
			units[i].ArrivalTS = origin.Add(since + own + late)
			units[i].PTS += int64(since/time.Second) * MPEG2TSTimescale
			units[i].DTS = units[i].PTS
		}
		report := &recordingReporter{}
		options := inheritedOptions()
		options.Report = report

		runStage(t, units, options)

		// Video's 3600 ticks are whole nanoseconds; audio's 1920 at 90 kHz are
		// not, so its reading carries up to one 48 kHz sample of rounding.
		if got := report.clockSkew["v720"]; got != -late {
			t.Errorf("%v late: v720's skew is %v, want %v", late, got, -late)
		}
		if got := report.clockSkew["a-main"]; (got + late).Abs() > time.Second/48000 {
			t.Errorf("%v late: a-main's skew is %v, want %v", late, got, -late)
		}
	}
}

// TestAnIntervalNotJudgedSnapsItsKeyframesArrival is decision 29's other half
// (TIME-8): only a judged jump's map pins its keyframe to the position the cut
// rule placed it in; every other Interval's map snaps its keyframe's arrival
// down to the boundary that contains it (ADR-0002). An encoder restarted after
// an outage, on a timeline of its own, whose first keyframe arrives a
// millisecond before a boundary, opens its Interval in the position that
// arrival is in, not at the boundary nearest it and not where the old map put
// its timestamps.
func TestAnIntervalNotJudgedSnapsItsKeyframesArrival(t *testing.T) {
	t.Parallel()
	const restartAt, frames, gop = 250, 500, 50
	// stageEpoch is 600 ms into its position, so the first restarted
	// keyframe, at 10 s plus outage, arrives 1 ms before the boundary at 13.4 s.
	const outage = 3399 * time.Millisecond
	var units []api.MediaUnit
	for n := range int64(frames) {
		pts, arrival := n*videoStep, time.Duration(n)*40*time.Millisecond
		if n >= restartAt {
			pts = 1<<30 + (n-restartAt)*videoStep
			arrival += outage
		}
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts, RandomAccess: n%gop == 0,
			ArrivalTS: stageEpoch.Add(arrival)})
	}
	options := videoOnly()
	options.Classification = ladderPolicy()

	placed := runStage(t, units, options)

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("opened %d boundaries, want 1: %v", len(boundaries), describe(boundaries))
	}
	opened := boundaries[0]
	if opened.Unit.PTS != 1<<30 {
		t.Fatalf("the Interval opened on pts %d, want the restarted encoder's first keyframe", opened.Unit.PTS)
	}
	timescale := opened.Grid.Config().Timescale
	arrived := opened.Grid.Segment(opened.Grid.TicksSince(opened.Unit.ArrivalTS, timescale))
	if opened.Segment != arrived {
		t.Errorf("the restarted keyframe opened position %d, want %d, the one its arrival is in", opened.Segment, arrived)
	}
	if want := opened.Grid.InstantOf(opened.Grid.PresentationStart(arrived), timescale); !opened.Anchor.At.Equal(want) {
		t.Errorf("the new anchor is at %v, want %v, the boundary below its keyframe's arrival", opened.Anchor.At, want)
	}
}

// TestAStepRightAfterAJitteredKeyframeOpensOneInterval is #1624 (self-review
// T-2, M3): IDR 150 stamped 0.3 frame off its slot is held for judgement, and
// the source steps on frame 151, the unit that judges it. judge read that unit
// on lattice distances alone, so a step landing nearer the IDR's lattice than
// the baseline's re-anchored the pre-step IDR, and the step re-anchored again
// on its own IDR a GOP later: two Intervals where one was owed. A unit that
// does not continue the IDR within stepTolerance is no evidence about it (user,
// 2026-11-03, T-Q1 (a)): the IDR is placed as jitter, and the step opens the
// one Interval it opens with the IDR on time. A step of a whole number of
// frames never landed nearer the IDR. +0.14 s, 3.5 frames, continues the IDR
// within the tolerance, so it still judges it and opens two: the ambiguous
// input T-Q1 pins, not a defect.
func TestAStepRightAfterAJitteredKeyframeOpensOneInterval(t *testing.T) {
	t.Parallel()
	const frames, gop, at, idr = 500, 50, 151, 3 // IDR 3 is frame 150
	options := twoTracks()
	options.Classification = ladderPolicy()
	for _, tc := range []struct {
		step      int64
		intervals int
	}{
		{-16200, 1},  // -0.18 s, backward
		{451234, 1},  // +5.01 s, past the tolerance
		{270000, 1},  // 3 s
		{900000, 1},  // 10 s
		{-450000, 1}, // -5 s
		{12600, 2},   // +0.14 s, within the tolerance: pinned (T-Q1)
	} {
		onTime := runStage(t, feed{frames: frames, gop: gop, at: at, step: tc.step}.units(), options)
		for _, late := range []int64{-1080, 1080} { // 0.3 frame early, late
			t.Run(fmt.Sprintf("step %+d IDR 150 %+d late", tc.step, late), func(t *testing.T) {
				placed := runStage(t, feed{frames: frames, gop: gop, at: at, step: tc.step,
					early: func(k int) int64 { return map[int]int64{idr: -late}[k] }}.units(), options)
				boundaries := boundaryUnits(placed)
				if len(boundaries) != tc.intervals {
					t.Fatalf("opened %d Intervals, want %d: %v", len(boundaries), tc.intervals, describe(boundaries))
				}
				if want := boundaryUnits(onTime); tc.intervals == 1 && boundaries[0].Unit.DTS != want[0].Unit.DTS {
					t.Errorf("the Interval opens at dts %d, want %d, where it opens with IDR 150 on time",
						boundaries[0].Unit.DTS, want[0].Unit.DTS)
				}
				if got, want := lostPositions(placed, "v720"), lostPositions(onTime, "v720"); got != want {
					t.Errorf("%d positions lost, want %d, as with IDR 150 on time", got, want)
				}
			})
		}
	}
}

// TestAnFLVClampedPFrameAfterAShiftedKeyframeCarriesTheJump is the FLV repeat
// in judge (#1624, user 2026-11-10): on the eRTMP door's millisecond clock,
// every video stamp from IDR 300 moves by a persisting shift under half a
// frame, and frame 301 is clamped onto IDR 300's own stamp, as flvmux writes it
// after a re-publish (#1786). That P-frame is the IDR's run, so it carries the
// jump: the Interval opens at IDR 300, as it does with frame 301 unclamped, and
// no position is lost.
func TestAnFLVClampedPFrameAfterAShiftedKeyframeCarriesTheJump(t *testing.T) {
	t.Parallel()
	publish := func(shift int64, clamp bool) []api.MediaUnit {
		var units []api.MediaUnit
		for n := range 500 {
			at := 20 + 40*int64(n)
			stamp := at
			if n >= 300 {
				stamp += shift
			}
			if clamp && n == 301 {
				stamp = 20 + 40*300 + shift
			}
			units = append(units, api.MediaUnit{TrackID: "v720", PTS: stamp, DTS: stamp, RandomAccess: n%50 == 0,
				ArrivalTS: stageEpoch.Add(time.Duration(max(at, stamp)) * time.Millisecond)})
		}
		for n := range 937 {
			at := int64(n) * 64 / 3
			units = append(units, api.MediaUnit{TrackID: "a-main", PTS: at, DTS: at, RandomAccess: true,
				ArrivalTS: stageEpoch.Add(time.Duration(at) * time.Millisecond)})
		}
		slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
		return units
	}
	options := twoTracks()
	options.Classification = ladderPolicy()
	options.SourceTimescale = FLVTimescale
	for _, shift := range []int64{-10, 10} {
		t.Run(fmt.Sprintf("shift %+d ms", shift), func(t *testing.T) {
			idr300 := 20 + 40*300 + shift
			for _, clamp := range []bool{false, true} {
				placed := runStage(t, publish(shift, clamp), options)
				boundaries := boundaryUnits(placed)
				if len(boundaries) != 1 || boundaries[0].Unit.DTS != idr300 {
					t.Errorf("frame 301 clamped %t: opened %v, want one Interval at IDR 300 (dts %d)",
						clamp, describe(boundaries), idr300)
				}
				if lost := lostPositions(placed, "v720"); lost != 0 {
					t.Errorf("frame 301 clamped %t: %d positions lost, want 0", clamp, lost)
				}
			}
		})
	}
}
