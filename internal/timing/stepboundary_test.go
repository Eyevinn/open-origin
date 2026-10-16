package timing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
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
}

func (f feed) units() []api.MediaUnit {
	var units []api.MediaUnit
	shift := func(frame int, pts int64) int64 {
		if frame >= f.at {
			return pts + f.step
		}
		return pts
	}
	for frame := range f.frames {
		if frame >= f.lost[0] && frame < f.lost[1] || f.drop[frame] {
			continue
		}
		idr := frame%f.gop == 0 || f.cut[frame]
		if f.restart && frame >= f.lost[1] {
			idr = (frame-f.lost[1])%f.gop == 0
		}
		src := int64(frame) * videoStep
		ts := shift(frame, src)
		if f.early != nil && frame%f.gop == 0 {
			ts -= f.early(frame / f.gop)
		}
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: ts, DTS: ts,
			ArrivalTS:    stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess: idr})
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
// head IDR's position re-anchors in the next. A step back by less than a
// frame puts each IDR in the tail of the position before its boundary, inside
// the lattice's rounding under half a frame, and re-anchors on the IDR after
// it, one cadence on at the same distance short (#1097). Nothing is held, so
// every unit sent is placed, and every video unit from the event on comes out
// as it arrives, on the stage's clock: a hold that releases would still place
// every unit (ADR-0008's 2026-10-16 note: no hold).
func TestARunWhoseIDRsMissTheirBoundariesReanchorsAtTheNextIDR(t *testing.T) {
	const frames = 500
	for _, tc := range []struct {
		name string
		feed feed
		idr  int // the frame the Interval opens on
	}{
		{"+1 frame", feed{gop: 50, at: 263, step: 3600}, 300},
		{"+100 ms", feed{gop: 50, at: 263, step: 9000}, 300},
		{"+500 ms", feed{gop: 50, at: 263, step: 45000}, 300},
		{"+900 ms", feed{gop: 50, at: 263, step: 81000}, 300},
		{"-100 ms", feed{gop: 50, at: 263, step: -9000}, 350},
		{"-1 ms", feed{gop: 50, at: 263, step: -90}, 350},
		{"-10 ms", feed{gop: 50, at: 263, step: -900}, 350},
		{"-20 ms, half a frame", feed{gop: 50, at: 263, step: -1800}, 350},
		{"-30 ms", feed{gop: 50, at: 263, step: -2700}, 350},
		{"-39 ms", feed{gop: 50, at: 263, step: -3510}, 350},
		{"-10 ms on the IDR", feed{gop: 50, at: 300, step: -900}, 350},
		{"-10 ms at GOP 1 s", feed{gop: 25, at: 263, step: -900}, 325},
		{"+100 ms on the IDR", feed{gop: 50, at: 250, step: 9000}, 300},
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
				if unit.Unit.TrackID == "v720" && !unit.Unit.ArrivalTS.Before(from) && unit.Unit.DTS > last &&
					!unit.clock.Equal(unit.Unit.ArrivalTS) {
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

// TestALadderReanchorsOnlyWhenEveryLegMissesItsBoundaries is ADR-0012's
// blast radius for this rule. One leg stepping 100 ms alone, its siblings'
// positions still opening on their IDRs, is that leg's own loss and moves no
// grid under them, and every position of theirs opens on an IDR. That holds
// whichever leg's units come first among the same instant's, and when the
// siblings' units are stamped a millisecond before or after the stepped leg's
// (#1100: judged first, the leg re-anchored the channel, and each sibling lost
// three or four positions). Every leg stepping together opens one Interval,
// also when one leg's mux lags the others' by a frame, so it has placed a unit
// since the first leg's misplaced IDR arrived: a sibling whose own position
// opened off a sync unit is misplaced the same way, not agreeing with the anchor.
func TestALadderReanchorsOnlyWhenEveryLegMissesItsBoundaries(t *testing.T) {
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
		stepped    []api.TrackID
		lag        map[api.TrackID]int
		late       map[api.TrackID]time.Duration
		boundaries int
	}{
		{"one leg alone", []api.TrackID{legMid}, nil, nil, 0},
		{"one leg alone, its units first", []api.TrackID{legLo}, nil, nil, 0},
		{"one leg alone, its units last", []api.TrackID{legHi}, nil, nil, 0},
		{"one leg alone, its siblings' 1 ms earlier", []api.TrackID{legLo}, nil,
			map[api.TrackID]time.Duration{legLo: time.Millisecond}, 0},
		{"one leg alone, its siblings' 1 ms later", []api.TrackID{legHi}, nil,
			map[api.TrackID]time.Duration{legLo: time.Millisecond, legMid: time.Millisecond}, 0},
		{"every leg", every, nil, nil, 1},
		{"every leg, one lagging a frame", every, map[api.TrackID]int{legHi: 1}, nil, 1},
		{"every leg, one 1 ms late", every, nil, map[api.TrackID]time.Duration{legLo: time.Millisecond}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			placed := runStage(t, ladder(tc.stepped, tc.lag, tc.late), ladderTracks())
			if got := len(boundaryUnits(placed)); got != tc.boundaries {
				t.Errorf("the ladder opened %d boundaries, want %d: %v", got, tc.boundaries, describe(boundaryUnits(placed)))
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
// loss (ADR-0012), and a step under half a 50 fps frame moves no opener. A
// step back by less than half a 50 fps frame puts both legs' IDRs short of
// their boundaries and re-anchors on the next (#1097). The 25 fps leg stepping
// 30 ms back alone is its own loss too, though its units come first among the
// same instant's (#1100: it re-anchored the channel, and the 50 fps leg lost
// positions after).
func TestAMixedRateLadderReanchorsWhenItsLegsStepTogether(t *testing.T) {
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
	}{
		{"+30 ms, both legs", 2700, both, 1, 300},
		{"+25 ms, both legs", 2250, both, 1, 300},
		{"+20 ms, both legs", 1800, both, 1, 300},
		{"+100 ms, both legs", 9000, both, 1, 300},
		{"-10 ms, both legs", -900, both, 1, 350},
		{"+10 ms, both legs", 900, both, 0, 0},
		{"+30 ms, the 50 fps leg alone", 2700, []api.TrackID{legLo}, 0, 0},
		{"-30 ms, the 25 fps leg alone, its units first", -2700, []api.TrackID{legHi}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			units := ladder(tc.step, tc.stepped...)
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
