package timing

import (
	"bytes"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Concern: the band a non-reference leg must keep to (#1262), judged by the
// timing stage. Its basename is shared with internal/channel/band_test.go, which
// proves the same band through the sink and the packager; this file proves the
// stage's refusal and recovery rules and the log lines it writes.

const (
	// leftBand and backInBand are the WARN and INFO lines band writes as a
	// leg leaves the band and comes back (#1262, decision O3).
	leftBand   = "a rendition's keyframes do not open the positions the channel's map gives them"
	backInBand = "a rendition's keyframes open the positions the channel's map gives them again"
)

// linesNaming is the lines of logged that carry msg and name track.
func linesNaming(logged, msg string, track api.TrackID) []string {
	var lines []string
	for _, line := range strings.Split(logged, "\n") {
		if strings.Contains(line, msg) && strings.Contains(line+" ", " track="+string(track)+" ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestALegThatLeavesTheBandIsRefusedUntilItsKeyframesOpenTheirPositions is
// #1262's decision O3 both ways, and decision 3 of 2026-10-28 on PR #1449.
// v720, placed inside the band, is stamped 60 ms (then 100 ms) late from its
// third GOP to its sixth, on 40 ms frames, and on time again from there.
//
// It leaves: one WARN names it, and its media is refused and counted on A26.
// The frames it stamps past a boundary before the keyframe that shows it left
// are placed as they come, in a position they open off a sync sample, so the
// packager drops them once (loseHead): at most floor(offset / frame) of them,
// one at 60 ms and two at 100 ms. Nothing before that keyframe says it left.
//
// It comes back: one INFO names it at the first keyframe that opens its
// position, and every unit from there is placed again. Refused for good, the
// rendition would be off the ladder for the rest of the run.
//
// The reference (v1080) and v540 lose nothing, and the channel does not
// re-anchor: v720 is not the reference.
func TestALegThatLeavesTheBandIsRefusedUntilItsKeyframesOpenTheirPositions(t *testing.T) {
	const (
		out, back = 2 * ladderGOP, 6 * ladderGOP // v720's frames stamped late
		returned  = back + ladderGOP             // its first keyframe that opens its position again
	)
	for _, off := range []int64{60 * MPEG2TSTimescale / 1000, 100 * MPEG2TSTimescale / 1000} {
		t.Run(fmt.Sprintf("%d ms late", off*1000/MPEG2TSTimescale), func(t *testing.T) {
			var logged bytes.Buffer
			report := &recordingReporter{}
			options := ladderTracks()
			options.ReferenceVideo, options.ReferenceAudio, options.Report = legHi, legAud, report
			options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))
			late := func(n int64) int64 {
				if n >= out && n < back {
					return off
				}
				return 0
			}
			legs := []authorityLeg{{id: legLo}, {id: legMid, jitter: late}, {id: legHi}}
			placed := runStage(t, authorityLadder(legs, 0, false, []api.TrackID{legHi, legMid, legLo}), options)

			warned, informed := linesNaming(logged.String(), leftBand, legMid), linesNaming(logged.String(), backInBand, legMid)
			if len(warned) != 1 || len(informed) != 1 {
				t.Fatalf("v720 left the band with %d WARN lines and came back with %d INFO lines, want one each:\n%s",
					len(warned), len(informed), logged.String())
			}
			if !strings.Contains(warned[0], "level=WARN") || !strings.Contains(warned[0], fmt.Sprintf("offset=%dms", off*1000/MPEG2TSTimescale)) {
				t.Errorf("the WARN line %q is not a WARN carrying the leg's offset", warned[0])
			}
			if !strings.Contains(informed[0], "level=INFO") || strings.Index(logged.String(), informed[0]) < strings.Index(logged.String(), warned[0]) {
				t.Errorf("the INFO line %q is not an INFO after the WARN", informed[0])
			}

			if len(report.unanchorable) == 0 {
				t.Error("nothing of v720 was refused outside the band")
			}
			for _, refused := range report.unanchorable {
				if refused.track != legMid {
					t.Errorf("%s had a unit refused in position %d, want only v720's", refused.track, refused.seg)
				}
			}
			again := 0
			for _, gu := range placed {
				if gu.Unit.TrackID == legMid && gu.Unit.PTS >= returned*videoStep {
					again++
				}
			}
			if want := 500 - returned; again != want {
				t.Errorf("v720 placed %d of its %d units from its keyframe that opens its position again, want all", again, want)
			}

			if offSync, bound := placedOffSync(placed, legMid), off/videoStep; offSync > int(bound) {
				t.Errorf("v720 placed %d units in positions they open off a sync sample, want at most %d (offset / frame): "+
					"the packager drops each", offSync, bound)
			}

			if got := boundaryUnits(placed); len(got) != 0 {
				t.Errorf("opened %d Intervals, want none: v720 is not the reference: %v", len(got), describe(got))
			}
			for _, id := range []api.TrackID{legHi, legLo} {
				if got := lostPositions(placed, id); got != 0 {
					t.Errorf("%s lost %d positions, want none", id, got)
				}
			}
		})
	}
}

// placedOffSync counts the units of track placed in positions whose first
// unit of it is not a sync sample: what the packager drops (loseHead).
func placedOffSync(placed []GridUnit, track api.TrackID) int {
	heads, off := map[int64]bool{}, 0
	for _, gu := range placed {
		if gu.Unit.TrackID != track {
			continue
		}
		if _, seen := heads[gu.Segment]; !seen {
			heads[gu.Segment] = gu.Unit.RandomAccess
		}
		if !heads[gu.Segment] {
			off++
		}
	}
	return off
}

// TestTheReferenceMovingTheMapNeitherShowsNorHidesALegsDeparture is
// decisions 3 and O3 when the reference re-anchors while a leg is outside the
// band, as a reference's own jitter does under the cut rule (#1101). v720 is
// stamped 60 ms late from its third GOP; v1080, the reference, steps 10 ms
// early and moves the map, so v720 is 70 ms late on the new one: still
// outside. The map moves either while v720 is held, its next keyframe having
// shown the departure, or once it is refused, v720's first unit on the new map
// a frame or its keyframe. Either way v720's units are
// judged on the new map against where its own last unit sits on it, so the
// departure is shown once: one WARN, no INFO, and at most floor(70 / 40) = 1
// unit of v720 placed off a sync sample. Judged afresh on the new map, its
// first keyframe there opened its position, so what was held, or a GOP of a
// leg already refused, went to the packager, and a refused leg came back with
// an INFO and left again with a second WARN.
//
// So too when v720's units arrive more than the drift tolerance after the
// instant they map to, as an encoder started after the reference on its
// timestamp origin does (#1448's two-encoder rig, 2.9 s): the map moving
// forgets v720's last placed unit (breakAnchor), so its next units are judged
// on arrival alone and held as a run (anomalous), and released from that hold
// they are judged against the band as any other unit is (#1450). Released
// past it, they went to positions they opened off a sync sample, uncounted on
// A26: at the input's end on a clean clock, and all along while the reference
// moves the map on its own ±1 ms jitter (#1101), before the WARN as well as
// after it. What band was still holding of v720 when the hold refused it is
// judged at the input's end by its keyframe's own offset on the new map: by
// where v720's last unit sat, a keyframe behind it read as opening its
// position, and came back with an INFO.
func TestTheReferenceMovingTheMapNeitherShowsNorHidesALegsDeparture(t *testing.T) {
	const out = 2 * ladderGOP
	for _, tc := range []struct {
		name   string
		moved  int64 // the reference's frame from which it is stamped 10 ms early
		lag    int64 // frames v720's units arrive late: one puts its keyframe first on the new map
		jitter bool  // the reference stamped ±1 ms besides, so it moves the map now and then
	}{
		{"while the leg is held", 3 * ladderGOP, 0, false},
		{"once the leg is refused", 6 * ladderGOP, 0, false},
		{"once the leg is refused, its keyframe first on the new map", 6 * ladderGOP, 1, false},
		{"while the leg is held, arriving 2.9 s late", 3 * ladderGOP, 72, false},
		{"once the leg is refused, arriving 2.9 s late", 6 * ladderGOP, 72, false},
		{"while the leg is held, arriving 2.9 s late, to the input's end", 5 * ladderGOP, 72, false},
		{"a jittering reference, the leg arriving 2.9 s late", 6 * ladderGOP, 72, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			report := &recordingReporter{}
			options := ladderTracks()
			options.ReferenceVideo, options.ReferenceAudio, options.Report = legHi, legAud, report
			options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))
			legs := []authorityLeg{
				{id: legLo},
				{id: legMid, jitter: func(n int64) int64 {
					if n >= out {
						return 60 * MPEG2TSTimescale / 1000
					}
					return 0
				}},
				{id: legHi, jitter: func(n int64) int64 {
					var jitter int64
					if tc.jitter {
						jitter = (n*n%7%3 - 1) * MPEG2TSTimescale / 1000
					}
					if n >= tc.moved {
						return jitter - 10*MPEG2TSTimescale/1000
					}
					return jitter
				}},
			}
			units := authorityLadder(legs, 0, false, []api.TrackID{legHi, legMid, legLo})
			if tc.lag > 0 {
				rank := map[api.TrackID]int{legHi: 0, legMid: 1, legLo: 2, legAud: 3}
				for i := range units {
					if units[i].TrackID == legMid {
						units[i].ArrivalTS = units[i].ArrivalTS.Add(time.Duration(tc.lag) * time.Second / 25)
					}
				}
				slices.SortStableFunc(units, func(a, b api.MediaUnit) int {
					if c := a.ArrivalTS.Compare(b.ArrivalTS); c != 0 {
						return c
					}
					return rank[a.TrackID] - rank[b.TrackID]
				})
			}
			placed := runStage(t, units, options)

			got := boundaryUnits(placed)
			if len(got) == 0 || (!tc.jitter && len(got) != 1) ||
				slices.ContainsFunc(got, func(gu GridUnit) bool { return gu.Unit.TrackID != legHi }) {
				t.Fatalf("opened %v, want one Interval, or with its jitter more, each on the reference's keyframe", describe(got))
			}
			warned, informed := linesNaming(logged.String(), leftBand, legMid), linesNaming(logged.String(), backInBand, legMid)
			if len(warned) != 1 || len(informed) != 0 {
				t.Errorf("v720 wrote %d WARN and %d INFO lines, want one WARN and no INFO:\n%s", len(warned), len(informed), logged.String())
			}
			if got := placedOffSync(placed, legMid); got > 1 {
				t.Errorf("v720 placed %d units in positions they open off a sync sample, want at most 1 (offset / frame)", got)
			}
			if len(report.unanchorable) == 0 {
				t.Error("nothing of v720 was refused on A26, want its media refused once it left the band")
			}
			for _, refused := range report.unanchorable {
				if refused.track != legMid {
					t.Errorf("%s had a unit refused, want only v720's", refused.track)
				}
			}
		})
	}
}

// TestASiblingTheReferenceLeavesAFrameEarlyIsRefusedInEveryOrder is decisions
// O1 and 3 on a mixed-rate ladder: v1080, the 25 fps reference, steps 25 ms
// late alone and moves the map, which leaves v540, at 50 fps, 25 ms early on
// the new one, more than half the grid's 40 ms frame (the cut rule's, and the
// early edge of the band since the revision of decision 2): outside it. Its
// keyframes the new map puts in the position before their boundary are the
// evidence, whichever leg's units of an instant come first. Taken for scene
// cuts, because the position they landed in had opened on a keyframe on the
// old map, the GOP after one opened its position off a sync sample when
// v540's units came first. The same units are refused in both orders, and at
// most floor(25 / 20) = 1 is placed off a sync sample.
func TestASiblingTheReferenceLeavesAFrameEarlyIsRefusedInEveryOrder(t *testing.T) {
	legs := []authorityLeg{{id: legHi, stepped: true}, {id: legLo, double: true}}
	refused := map[string]int{}
	for _, order := range [][]api.TrackID{{legHi, legLo}, {legLo, legHi}} {
		name := fmt.Sprintf("%v first", order)
		report := &recordingReporter{}
		options := ladderTracks()
		delete(options.Tracks, legMid)
		options.ReferenceVideo, options.ReferenceAudio, options.Report = legHi, legAud, report
		placed := runStage(t, authorityLadder(legs, 25*MPEG2TSTimescale/1000, false, order), options)
		if got := boundaryUnits(placed); len(got) != 1 || got[0].Unit.TrackID != legHi {
			t.Errorf("%s: opened %v, want one Interval, on the reference's keyframe", name, describe(got))
		}
		if got := placedOffSync(placed, legLo); got > 1 {
			t.Errorf("%s: v540 placed %d units in positions they open off a sync sample, want at most 1", name, got)
		}
		refused[name] = len(report.unanchorable)
	}
	if first, second := refused["[v1080 v540] first"], refused["[v540 v1080] first"]; first == 0 || first != second {
		t.Errorf("refused %v, want v540 refused, the same in both orders", refused)
	}
}

// TestALegBandDoesNotJudgeComesBackOnAKeyframeThatOpensItsPosition is
// decision O3's return on the paths band is not asked on (#1450's outsideBand,
// review r1 B2 on PR #1456). Two 29.97 fps legs share one ±10 ms jitter on a
// millisecond clock, as an RTMP publish per rung does, and v540's cadence
// locks at 2.003 s, which the 2.002 s grid does not divide: band leaves such a
// leg to the sink's PKG-6 check (checkGOP) and judges it no more. v540 leaves
// the band 15 ms early, one WARN says so, and its media is refused on A26
// through place. Its next keyframe that opens its position, 0 ms off, comes
// back through place too, and only there can v540 come back: one INFO, and
// its media placed again from that keyframe. Refused there, v540 stayed
// refused to the input's end. The feed is the W probe's row (PR #1105) at
// seed 29, the only one of its rows that reached this.
func TestALegBandDoesNotJudgeComesBackOnAKeyframeThatOpensItsPosition(t *testing.T) {
	const (
		gop, frames, q = 60, 30 * 60, 10 // frames of a GOP of d, frames, the jitter's ms
		frame          = 3003            // 30000/1001 fps on a 90 kHz clock
	)
	r := rand.New(rand.NewSource(29))
	jitter := make([]int64, frames)
	for n := 3; n < frames; n++ {
		jitter[n] = (r.Int63n(2*q+1) - q) * MPEG2TSTimescale / 1000
	}
	ms := func(ticks int64) int64 { return int64(math.Round(float64(ticks*1000) / float64(MPEG2TSTimescale))) }
	arrival := func(src int64) time.Time {
		return stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	var units []api.MediaUnit
	for _, id := range []api.TrackID{legHi, legLo} {
		for n := int64(0); n < frames; n++ {
			pts := ms(n*frame + jitter[n])
			units = append(units, api.MediaUnit{TrackID: id, PTS: pts, DTS: pts, RandomAccess: n%gop == 0,
				ArrivalTS: arrival(n * frame)})
		}
	}
	for src := int64(0); src < frames*frame; src += audioStep {
		units = append(units, api.MediaUnit{TrackID: legAud, PTS: ms(src), DTS: ms(src), RandomAccess: true,
			ArrivalTS: arrival(src)})
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	var logged bytes.Buffer
	report := &recordingReporter{}
	options := StageOptions{
		SegmentDuration: Rescale(gop*frame, MPEG2TSTimescale, VideoTimescale),
		ChunkDuration:   500 * time.Millisecond,
		Classification:  ladderPolicy(),
		SourceTimescale: 1000,
		Tracks: map[api.TrackID]Track{
			legHi:  {Timescale: VideoTimescale, Video: true},
			legLo:  {Timescale: VideoTimescale, Video: true},
			legAud: {Timescale: AudioTimescale},
		},
		ReferenceVideo: legHi, ReferenceAudio: legAud, Report: report,
		Logger: slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
	placed := runStage(t, units, options)

	warned, informed := linesNaming(logged.String(), leftBand, legLo), linesNaming(logged.String(), backInBand, legLo)
	if len(warned) != 1 || len(informed) != 1 {
		t.Fatalf("v540 left the band with %d WARN lines and came back with %d INFO lines, want one each:\n%s",
			len(warned), len(informed), logged.String())
	}
	if !strings.Contains(informed[0], "offset=0s") ||
		strings.Index(logged.String(), informed[0]) < strings.Index(logged.String(), warned[0]) {
		t.Errorf("the INFO line %q is not after the WARN, on a keyframe that opens its position", informed[0])
	}
	var last int64
	for _, refused := range report.unanchorable {
		if refused.track != legLo {
			t.Errorf("%s had a unit refused in position %d, want only v540's", refused.track, refused.seg)
		}
		last = max(last, refused.seg)
	}
	again := 0
	for _, gu := range placed {
		if gu.Unit.TrackID == legLo && gu.Segment > last {
			again++
		}
	}
	if len(report.unanchorable) == 0 || again < frames/2 {
		t.Errorf("v540 had %d units refused and placed %d of its %d after the last of them, want it refused and "+
			"then placed for most of the input", len(report.unanchorable), again, frames)
	}
}
