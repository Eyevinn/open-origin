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

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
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
// re-anchor: v720 is not the reference. The ladder sent in decode order with
// two B-frames has the same verdict (#1625).
func TestALegThatLeavesTheBandIsRefusedUntilItsKeyframesOpenTheirPositions(t *testing.T) {
	t.Parallel()
	const (
		out, back = 2 * ladderGOP, 6 * ladderGOP // v720's frames stamped late
		returned  = back + ladderGOP             // its first keyframe that opens its position again
	)
	for _, c := range []struct {
		off     int64
		reorder int
	}{{60 * MPEG2TSTimescale / 1000, 0}, {100 * MPEG2TSTimescale / 1000, 0}, {60 * MPEG2TSTimescale / 1000, 2}} {
		off, name := c.off, fmt.Sprintf("%d ms late", c.off*1000/MPEG2TSTimescale)
		if c.reorder > 0 {
			name += fmt.Sprintf(", %d B-frames", c.reorder)
		}
		t.Run(name, func(t *testing.T) {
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
			placed := runStage(t, decodeOrder(authorityLadder(legs, 0, false, []api.TrackID{legHi, legMid, legLo}), c.reorder), options)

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
				if gu.Unit.TrackID == legMid && gu.Unit.DTS >= returned*videoStep {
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

// decodeOrder is units with each video track sent in decode order with reorder
// B-frames, as timingshapes.Feed.Reorder sends a ladder (#1625): each unit
// keeps its DTS and arrival, and presents the frame timingshapes.Presentation
// gives its slot, reorder 25 fps frames later on every leg alike.
func decodeOrder(units []api.MediaUnit, reorder int) []api.MediaUnit {
	out, sent := slices.Clone(units), map[api.TrackID][]int{}
	for i, u := range out {
		if u.TrackID != legAud {
			sent[u.TrackID] = append(sent[u.TrackID], i)
		}
	}
	for _, slots := range sent {
		idrs := make([]bool, len(slots))
		for d, i := range slots {
			idrs[d] = out[i].RandomAccess
		}
		frame := out[slots[1]].DTS - out[slots[0]].DTS
		for d, n := range timingshapes.Presentation(idrs, reorder) {
			out[slots[d]].PTS = out[slots[d]].DTS + int64(n-d)*frame + int64(reorder)*videoStep
		}
	}
	return out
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
	t.Parallel()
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
			markedByBreak(t, placed, legHi) // #1956: the units a later break carries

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
	t.Parallel()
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
// millisecond clock, as an RTMP publish per rung does, under a declared 500/11
// the stream contradicts (TIME-3 keeps a declaration and says so once). On
// that grid v540's cadence locks at a length the 2.002 s d does not divide:
// band leaves such a leg to the sink's PKG-6 check (checkGOP) and judges it no
// more. v540 leaves the band 15 ms early, one WARN says so, and its media is
// refused on A26 through place. Its next keyframe that opens its position,
// 0 ms off, comes back through place too, and only there can v540 come back:
// one INFO, and its media placed again from that keyframe. Refused there, v540
// stayed refused to the input's end. That keyframe is the first v540 unit to
// carry the cadence locked, 2.003 s, which GOPDividesSegment refuses: the sink
// stops the channel there on PKG-6, so the row ends at the return and asserts
// the refusal the keyframe carries (#1462 N1). The feed is the W probe's row
// (PR #1105) at seed 29, which before #1467's fix reached this undeclared: the
// last step's rate locked was 500/11. Undeclared now, or declared 30000/1001,
// it locks 30000/1001 and v540 never leaves the band.
func TestALegBandDoesNotJudgeComesBackOnAKeyframeThatOpensItsPosition(t *testing.T) {
	t.Parallel()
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
		// The rate the grid had at seed 29 before #1467's fix: the return
		// path is the subject here, not how the grid got its rate.
		FrameRate: api.Rational{Num: 500, Den: 11},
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
	if len(report.unanchorable) == 0 {
		t.Fatalf("v540 had no unit refused, want its media refused on A26 before it came back")
	}
	back := slices.IndexFunc(placed, func(gu GridUnit) bool { return gu.Unit.TrackID == legLo && gu.Segment > last })
	if back < 0 {
		t.Fatalf("v540 placed nothing after its last refused position %d, want it back on a keyframe", last)
	}
	// The channel stops here: past this unit there is no run to assert.
	if gu := placed[back]; !gu.Unit.RandomAccess || gu.GOP == 0 || GOPDividesSegment(gu.Grid, gu.GOP) == nil {
		t.Errorf("v540 came back on a unit with sync %v and GOP %d ticks, want a keyframe carrying a cadence "+
			"GOPDividesSegment refuses, which the sink's checkGOP stops the channel on", gu.Unit.RandomAccess, gu.GOP)
	}
}

// TestALegWithNothingPlacedGoesOnTheMapInForceInsideThePackagersGrace is #1459
// (user, 2026-11-10, twice): a ladder leg other than the reference with
// nothing placed is placed on the map in force past anomalous's margin, d +
// DriftTolerance behind, while its units sit less than the packager's grace,
// DeadlineGraceSegments·d, behind or ahead of their map (ahead: #1794, user
// 2026-11-10), and the band judges it there by its keyframes. The map does not
// move (decision O1). Further off it keeps the refusal it had: one WARN, its
// media refused on A26.
//
// Two legs at 29.97 fps on a millisecond clock, as an RTMP publish per rung
// is, with a GOP of 60 frames that is d = 2.002 s, both present from their
// first unit and each one's first unit carrying its parameter sets. v540's
// units are stamped shift after v1080's of the same instant and arrive lag
// after them; the grid starts at v1080's first arrival, so v1080 sits on its
// own map with no snap. DriftTolerance is the channel's d/2 (internal/channel's
// classificationPolicy); the stage's own default of 60 s would hide the margin.
//
// Inside the grace, v540 was held at the base: its run read Reconfigured, which
// only the reference may act on (canBreakAnchor), and was refused at
// suspectBound with one WARN, and every run after it the same way, since
// nothing was ever placed, so a strict start failed. Outside it, placed, an
// in-phase leg far behind is dropped at the packager's deadline with no line
// naming it, one off phase stops a degraded channel on PKG-6 (internal/channel's
// band_test), and one more than 60 s off is counted implausible alone: so it is
// refused, as at the base (the review of PR #1789). Ahead inside the grace it
// is placed: what it has waiting in the pacer when the reference moves the map
// is re-placed on the new anchor (#1794,
// TestASiblingAheadOfItsMapLeavesThePacerOnTheNewAnchor).
func TestALegWithNothingPlacedGoesOnTheMapInForceInsideThePackagersGrace(t *testing.T) {
	const (
		gop, frames = 60, 1800
		frame       = 3003   // 30000/1001 fps on a 90 kHz clock
		origin      = 200000 // ms: both legs' first timestamp, so a shift back stays positive
	)
	for _, tc := range []struct {
		name       string
		shift, lag time.Duration // v540's timestamps and arrival, after v1080's
		placed     bool
	}{
		{"3.3 s behind, past the margin", 0, 3300 * time.Millisecond, true},
		{"3.9 s behind, past the margin", 0, 3900 * time.Millisecond, true},
		{"2.5 s behind, inside the margin", 0, 2500 * time.Millisecond, true},
		{"0.8 s ahead, inside the margin", 0, -800 * time.Millisecond, true},
		{"4.1 s behind, past the grace", 0, 4100 * time.Millisecond, false},
		{"1.2 s ahead, inside the grace", 0, -1200 * time.Millisecond, true},
		{"2.5 s ahead, inside the grace", 0, -2500 * time.Millisecond, true},
		{"4.1 s ahead, past the grace", 0, -4100 * time.Millisecond, false},
		{"10 s behind in phase, past the grace", 0, 5 * 2002 * time.Millisecond, false},
		{"stamped 10.5 s back, off phase", -10500 * time.Millisecond, 0, false},
		{"stamped 10.5 s on, off phase", 10500 * time.Millisecond, 0, false},
		{"stamped 120 s back", -120 * time.Second, 0, false},
		{"stamped 120 s on", 120 * time.Second, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// v540 arriving a segment or more before v1080's first unit is the
			// reference wait's (#1416), so it starts two GOPs in, after it.
			from := int64(0)
			if -tc.lag >= time.Duration(gop*frame)*time.Second/time.Duration(MPEG2TSTimescale) {
				from = 2 * gop
			}
			var units []api.MediaUnit
			for _, id := range []api.TrackID{legHi, legLo} {
				for n := int64(0); n < frames; n++ {
					if id == legLo && n < from {
						continue
					}
					src := n * frame
					pts := origin + int64(math.Round(float64(src*1000)/float64(MPEG2TSTimescale)))
					unit := api.MediaUnit{TrackID: id, PTS: pts, DTS: pts, RandomAccess: n%gop == 0,
						ArrivalTS: stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))}
					if id == legLo {
						unit.PTS += tc.shift.Milliseconds()
						unit.DTS = unit.PTS
						unit.ArrivalTS = unit.ArrivalTS.Add(tc.lag)
					}
					if n == 0 || id == legLo && n == from {
						unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}
					}
					units = append(units, unit)
				}
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

			var logged bytes.Buffer
			report := &recordingReporter{}
			policy := ladderPolicy()
			policy.DriftTolerance = time.Duration(gop*frame) * time.Second / time.Duration(MPEG2TSTimescale) / 2
			placed := runStage(t, units, StageOptions{
				SegmentDuration: Rescale(gop*frame, MPEG2TSTimescale, VideoTimescale),
				ChunkDuration:   500 * time.Millisecond,
				Classification:  policy,
				SourceTimescale: 1000,
				Tracks: map[api.TrackID]Track{
					legHi: {Timescale: VideoTimescale, Video: true},
					legLo: {Timescale: VideoTimescale, Video: true},
				},
				ReferenceVideo: legHi, Report: report, AvailabilityStart: stageEpoch,
				Logger: slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo})),
			})

			if got := boundaryUnits(placed); len(got) != 0 {
				t.Errorf("opened %d Intervals, want none: v540 does not move the map: %v", len(got), describe(got))
			}
			at := map[api.TrackID]map[int64]int64{legHi: {}, legLo: {}}
			for _, gu := range placed {
				at[gu.Unit.TrackID][gu.Unit.PTS] = gu.Segment
			}
			if len(at[legHi]) != frames {
				t.Fatalf("placed %d of v1080's %d units, want every one", len(at[legHi]), frames)
			}
			warned := linesNaming(logged.String(), leftBand, legLo)
			refused, last := 0, int64(-1)
			for _, r := range report.unanchorable {
				if r.track != legLo {
					t.Errorf("%s had a unit refused, want only v540's", r.track)
				}
				refused, last = refused+1, max(last, r.seg)
			}
			if !tc.placed {
				// The hold releases the run it holds when the input ends, below
				// suspectBound: that tail, after the last refused position, is
				// placed at the base too. Here suspectBound is defaultMaxSuspect,
				// since two segments at 29.97 fps are 120 units plus the debounce.
				early := 0
				for _, segment := range at[legLo] {
					if segment <= last {
						early++
					}
				}
				if early != 0 || len(at[legLo]) >= defaultMaxSuspect || refused == 0 || len(warned) != 1 {
					t.Errorf("v540 placed %d units before its last refused position and %d in all, had %d refused "+
						"on A26 and wrote %d WARN lines, want none placed but the one held run the input's end "+
						"releases, its media refused and one WARN: it keeps the base's refusal",
						early, len(at[legLo]), refused, len(warned))
				}
				return
			}
			if len(warned) != 0 || refused != 0 {
				t.Errorf("v540, in phase with the reference, left the band (%q) or had %d units refused on A26", warned, refused)
			}
			if fed := int(frames - from); len(at[legLo]) != fed {
				t.Fatalf("placed %d of v540's %d units, want every one", len(at[legLo]), fed)
			}
			// Each leg's unit of one instant in the one position: v540 on the
			// reference's map, unmoved.
			for pts, segment := range at[legLo] {
				if at[legHi][pts] != segment {
					t.Fatalf("v540's unit at %d ms went to position %d, v1080's to %d: want the reference's map",
						pts, segment, at[legHi][pts])
				}
			}
		})
	}
}

// TestASiblingAheadOfItsMapLeavesThePacerOnTheNewAnchor is #1794 (user,
// 2026-11-10): on a paced stage, a ladder leg placed ahead of its map waits in
// the pacer for its grid instant, and when the reference moves the map by a
// judged jump, what it has waiting at or past the new boundary is re-placed on
// the new anchor, the Boundary the jump owes the leg on the first of it. At the
// base it left on the replaced anchor past the new boundary, which B4 forbids:
// once per frame of lead. And the leg is placed up to DeadlineGraceSegments·d
// ahead, as behind (#1459), where the base refused it past DriftTolerance.
//
// TestALegWithNothingPlacedGoesOnTheMapInForceInsideThePackagersGrace's two
// legs, paced, with v540 in phase from frame 120 and arriving lag before
// v1080's unit of the same instant; v1080 is stamped 10 ms early from frame
// 610, so the reference moves the map once, at its next keyframe.
func TestASiblingAheadOfItsMapLeavesThePacerOnTheNewAnchor(t *testing.T) {
	const (
		gop, frames = 60, 1800
		frame       = 3003   // 30000/1001 fps on a 90 kHz clock
		origin      = 200000 // ms
		from, step  = 120, 610
	)
	for _, lag := range []time.Duration{-500 * time.Millisecond, -900 * time.Millisecond, -2500 * time.Millisecond} {
		t.Run(fmt.Sprintf("%v ahead", -lag), func(t *testing.T) {
			var units []api.MediaUnit
			index := map[api.TrackID]map[int64]int64{legHi: {}, legLo: {}}
			for _, id := range []api.TrackID{legHi, legLo} {
				for n := int64(0); n < frames; n++ {
					if id == legLo && n < from {
						continue
					}
					src := n * frame
					pts := origin + int64(math.Round(float64(src*1000)/float64(MPEG2TSTimescale)))
					if id == legHi && n >= step {
						pts -= 10
					}
					index[id][pts] = n
					unit := api.MediaUnit{TrackID: id, PTS: pts, DTS: pts, RandomAccess: n%gop == 0,
						ArrivalTS: stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))}
					if id == legLo {
						unit.ArrivalTS = unit.ArrivalTS.Add(lag)
					}
					if n == 0 || id == legLo && n == from {
						unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}
					}
					units = append(units, unit)
				}
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

			report := &recordingReporter{}
			policy := ladderPolicy()
			policy.DriftTolerance = time.Duration(gop*frame) * time.Second / time.Duration(MPEG2TSTimescale) / 2
			clocked := runStageClocked(t, units, StageOptions{
				PaceToArrival:   true,
				SegmentDuration: Rescale(gop*frame, MPEG2TSTimescale, VideoTimescale),
				ChunkDuration:   500 * time.Millisecond,
				Classification:  policy,
				SourceTimescale: 1000,
				Tracks: map[api.TrackID]Track{
					legHi: {Timescale: VideoTimescale, Video: true},
					legLo: {Timescale: VideoTimescale, Video: true},
				},
				ReferenceVideo: legHi, Report: report, AvailabilityStart: stageEpoch,
				TimingInvariants: true,
			})

			for id, n := range report.invariants {
				if n != 0 {
					t.Errorf("invariant %s broken %d times, want none", id, n)
				}
			}
			if len(report.unanchorable) != 0 || len(report.implausible) != 0 || report.droppedTracks[ReanchorEdge][legLo] != 0 {
				t.Errorf("v540 had %d units refused on A26, %d implausible and %d dropped at the re-anchor, want none: "+
					"it is placed inside the packager's grace", len(report.unanchorable), len(report.implausible),
					report.droppedTracks[ReanchorEdge][legLo])
			}
			var placed []GridUnit
			for _, c := range clocked {
				placed = append(placed, c.GridUnit)
			}
			markedByBreak(t, placed, legHi) // #1956: the units replaceCarried re-places
			boundaries := boundaryUnits(placed)
			if len(boundaries) != 1 {
				t.Fatalf("opened %d Intervals, want the reference's one: %v", len(boundaries), describe(boundaries))
			}
			moved := boundaries[0].Anchor
			at := map[api.TrackID]map[int64]int64{legHi: {}, legLo: {}}
			first := true
			for _, gu := range placed {
				at[gu.Unit.TrackID][index[gu.Unit.TrackID][gu.Unit.PTS]] = gu.Segment
				if gu.Unit.TrackID != legLo || gu.Anchor != moved {
					continue
				}
				if first != gu.Boundary {
					t.Errorf("v540's unit at %d ms on the new anchor has Boundary %t, want it on the first only",
						gu.Unit.PTS, gu.Boundary)
				}
				first = false
			}
			if first {
				t.Fatal("no unit of v540 went out on the new anchor")
			}
			// What the stream's end leaves in the pacer is dropped (flush), so
			// v540's last units are not counted as placed.
			if fed, end := frames-from, report.droppedTracks[StageEdge][legLo]; len(at[legLo])+end != fed {
				t.Errorf("placed %d of v540's %d units with %d left at the end, want every one", len(at[legLo]), fed, end)
			}
			for n, segment := range at[legLo] {
				if at[legHi][n] != segment {
					t.Fatalf("v540's frame %d went to position %d, v1080's to %d: want the reference's map",
						n, segment, at[legHi][n])
				}
			}
		})
	}
}

// TestASiblingPastTheGraceAtTheReferencesJumpIsRefused is #1809 (user,
// 2026-11-10, option A): when the reference moves the map, a ladder leg's held
// run is judged on the new anchor as hold judges it (anomalous): inside the
// packager's grace it is placed, past it it is refused, one WARN and its media
// on A26. At the base releaseFrom placed it unjudged, more than 2·d ahead, and
// the leg, placed, ran on there for the rest of the stream.
//
// TestASiblingAheadOfItsMapLeavesThePacerOnTheNewAnchor's stage, with v540
// arriving 4.1 s before v1080's unit of the same instant: past the grace, so
// held and refused (TestALegWithNothingPlacedGoesOnTheMapInForceInsideThePackagersGrace).
func TestASiblingPastTheGraceAtTheReferencesJumpIsRefused(t *testing.T) {
	const (
		gop, frames = 60, 1800
		frame       = 3003   // 30000/1001 fps on a 90 kHz clock
		origin      = 200000 // ms
		from, step  = 120, 610
		lag         = -4100 * time.Millisecond
	)
	var units []api.MediaUnit
	for _, id := range []api.TrackID{legHi, legLo} {
		for n := int64(0); n < frames; n++ {
			if id == legLo && n < from {
				continue
			}
			src := n * frame
			pts := origin + int64(math.Round(float64(src*1000)/float64(MPEG2TSTimescale)))
			if id == legHi && n >= step {
				pts -= 10
			}
			unit := api.MediaUnit{TrackID: id, PTS: pts, DTS: pts, RandomAccess: n%gop == 0,
				ArrivalTS: stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))}
			if id == legLo {
				unit.ArrivalTS = unit.ArrivalTS.Add(lag)
			}
			if n == 0 || id == legLo && n == from {
				unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}
			}
			units = append(units, unit)
		}
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	var logged bytes.Buffer
	report := &recordingReporter{}
	policy := ladderPolicy()
	policy.DriftTolerance = time.Duration(gop*frame) * time.Second / time.Duration(MPEG2TSTimescale) / 2
	clocked := runStageClocked(t, units, StageOptions{
		PaceToArrival:   true,
		SegmentDuration: Rescale(gop*frame, MPEG2TSTimescale, VideoTimescale),
		ChunkDuration:   500 * time.Millisecond,
		Classification:  policy,
		SourceTimescale: 1000,
		Tracks: map[api.TrackID]Track{
			legHi: {Timescale: VideoTimescale, Video: true},
			legLo: {Timescale: VideoTimescale, Video: true},
		},
		ReferenceVideo: legHi, Report: report, AvailabilityStart: stageEpoch,
		TimingInvariants: true,
		Logger:           slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})

	for id, n := range report.invariants {
		if n != 0 {
			t.Errorf("invariant %s broken %d times, want none", id, n)
		}
	}
	var placed []GridUnit
	lo := 0
	for _, c := range clocked {
		placed = append(placed, c.GridUnit)
		if c.Unit.TrackID == legLo {
			lo++
		}
	}
	if boundaries := boundaryUnits(placed); len(boundaries) != 1 || boundaries[0].Unit.TrackID != legHi {
		t.Fatalf("opened %d Intervals, want the reference's one: %v", len(boundaries), describe(boundaries))
	}
	// The hold releases the run it holds when the input ends, below
	// suspectBound: that tail is all of v540 that may be placed.
	warned := linesNaming(logged.String(), leftBand, legLo)
	if lo >= defaultMaxSuspect || len(report.unanchorable) == 0 || len(warned) != 1 {
		t.Errorf("v540 placed %d units, had %d refused on A26 and wrote %d WARN lines, want none placed but "+
			"the held run the input's end releases, its media refused and one WARN: the reference's jump "+
			"judges its held run on the new anchor", lo, len(report.unanchorable), len(warned))
	}
}

// TestAnAudioRunTheReferencesReanchorLeavesOffTheNewMapIsRemapped is #1809's
// judgement on an audio track (user, 2026-11-10: a released sibling run is
// judged as hold judges it). The whole ladder restarts and the audio comes
// back on a timeline of its own, 3 s ahead of its video's. It holds a run
// when the reference re-anchors, and the new anchor cannot place it either:
// hold gives such a run the track's own map onto its video's offset
// (reanchorTrack, #233), and released unjudged it was placed 3 s ahead of its
// video and ran on there.
//
// And 1.5 s ahead (#1840): the new map's snap leaves the video 0.6 s behind
// its arrival, so the audio drifts 0.9 s from its own, inside DriftTolerance.
// Judged from zero, as anomalous measured a track breakAnchor left with no
// offset of its own, the run was not anomalous and was placed 1.5 s off its
// video; it is judged against its video's offset on the new map.
func TestAnAudioRunTheReferencesReanchorLeavesOffTheNewMapIsRemapped(t *testing.T) {
	for _, ahead := range []int64{3 * MPEG2TSTimescale, 5 * MPEG2TSTimescale / 2, 3 * MPEG2TSTimescale / 2} { // source ticks
		t.Run(ticksDuration(ahead, MPEG2TSTimescale).String(), func(t *testing.T) { aheadAudioRemapped(t, ahead) })
	}
}

func aheadAudioRemapped(t *testing.T, ahead int64) {
	const restartAt, frames = 100, 250
	const late = 5 // video frames the audio resumes after the restart
	options := ladderTracks()
	options.ReferenceVideo = legHi

	// The audio resumes late enough that its run is still short of a verdict
	// when the reference's lands: on time, the audio's own hold judges it first.
	restart := stageEpoch.Add(time.Duration(int64(restartAt)*videoStep) * time.Second / time.Duration(MPEG2TSTimescale))
	resumes := restart.Add(time.Duration(int64(late)*videoStep) * time.Second / time.Duration(MPEG2TSTimescale))
	var units []api.MediaUnit
	audio := 0
	for _, unit := range restartLadder(restartAt, frames, legLo, legMid, legHi, legAud) {
		if unit.TrackID == legAud && !unit.ArrivalTS.Before(restart) {
			if unit.ArrivalTS.Before(resumes) {
				continue
			}
			unit.PTS += ahead
			unit.DTS += ahead
			audio++
		}
		units = append(units, unit)
	}
	_, after := splitAtRestart(runStage(t, units, options), restartAt)

	drift := func(u GridUnit, timescale int64) time.Duration {
		return ticksDuration(u.Anchor.GridTime(u.Grid, u.Unit.PTS, timescale)-u.Grid.TicksSince(u.Unit.ArrivalTS, timescale),
			timescale)
	}
	var video time.Duration
	for _, u := range after {
		if u.Unit.TrackID == legHi {
			video = drift(u, VideoTimescale)
			break
		}
	}
	placed, off := 0, 0
	for _, u := range after {
		if u.Unit.TrackID != legAud {
			continue
		}
		placed++
		if d := drift(u, AudioTimescale) - video; d > ladderPolicy().DriftTolerance || -d > ladderPolicy().DriftTolerance {
			off++
		}
	}
	if placed < audio*9/10 || off != 0 {
		t.Errorf("placed %d of the %d audio units after the restart, %d of them more than the drift tolerance "+
			"off their video, want nine in ten placed and none off: the reference's re-anchor judges the audio's "+
			"held run on the new anchor and re-maps it onto its video", placed, audio, off)
	}
}

// TestARemappedAudioRunLandsOnItsVideoWhateverTheMuxsArrivalSkew is #1844: the
// ladder's restart above, with the mux delivering the audio 300 ms ahead of or
// behind its video all along. The re-map put the audio's drift where its
// video's is, which lines the two up in arrival time, and so left the mux's
// skew in as 0.3 s of A/V error, inside DriftTolerance and passed by a residue
// check that compared the audio with that same target. The closed Interval
// opened with the skew measured (abandonedSkew), and the re-map lands the audio
// on its video by content, within maxTrackAnchorAVSkew.
func TestARemappedAudioRunLandsOnItsVideoWhateverTheMuxsArrivalSkew(t *testing.T) {
	for _, ahead := range []time.Duration{2500 * time.Millisecond, 1800 * time.Millisecond, 1500 * time.Millisecond} {
		for _, skew := range []time.Duration{-300 * time.Millisecond, 300 * time.Millisecond} {
			t.Run(ahead.String()+"/"+skew.String(), func(t *testing.T) {
				off, resumed := skewedAudioRemapped(t, 100, ahead, skew, 5, true, false)
				if worst := slices.Max(off); len(off) < resumed*9/10 || worst > maxTrackAnchorAVSkew {
					t.Errorf("placed %d of the %d audio units after the restart, the worst %v off its video, want "+
						"nine in ten placed and none more than %v off: the re-map lands the audio on its video by "+
						"content, whatever the mux's arrival skew", len(off), resumed, worst, maxTrackAnchorAVSkew)
				}
			})
		}
	}
}

// TestAnAudioTailTheMuxsSkewPutsAfterTheReanchorHeadsNoRun is #1845: the mux
// delivering the audio 300 ms behind its video puts the closed Interval's last
// audio unit after the reference's re-anchor, where the new map holds it, and
// the new encode's audio joined the run it headed a step back inside the
// tolerance. Read whole, the run was Concealed and placed on the new map
// unmapped, the audio's whole lead off its video. The tail is discarded, as
// place discards one, and the run behind it is re-mapped onto its video. At a
// restart 75 frames in, the video's second break leaves the audio the mux's
// skew off it, which is #1847's. The last row's audio carries its lead in-band
// from the start, so the first break measures no skew for it and its run keeps
// base's placement, as #1843's class does: there that placement is on its
// video, and discarding the tail would put the run 1.5 s off.
func TestAnAudioTailTheMuxsSkewPutsAfterTheReanchorHeadsNoRun(t *testing.T) {
	for _, row := range []struct {
		restartAt   int
		ahead, skew time.Duration
		late        int
		throughout  bool
		bound       time.Duration
	}{
		{100, 3 * time.Second, 300 * time.Millisecond, 0, false, maxTrackAnchorAVSkew},
		{100, 3 * time.Second, 300 * time.Millisecond, 5, false, maxTrackAnchorAVSkew},
		{100, 3 * time.Second, 300 * time.Millisecond, 20, false, maxTrackAnchorAVSkew},
		{100, 2500 * time.Millisecond, 300 * time.Millisecond, 20, false, maxTrackAnchorAVSkew},
		{75, 2500 * time.Millisecond, 300 * time.Millisecond, 5, false, 300*time.Millisecond + maxTrackAnchorAVSkew},
		{45, 1800 * time.Millisecond, 300 * time.Millisecond, 20, true, maxTrackAnchorAVSkew},
	} {
		t.Run(fmt.Sprintf("%d/%v/%v/%d/%v", row.restartAt, row.ahead, row.skew, row.late, row.throughout), func(t *testing.T) {
			off, resumed := skewedAudioRemapped(t, row.restartAt, row.ahead, row.skew, row.late, true, row.throughout)
			if worst := slices.Max(off); len(off) < resumed*9/10 || worst > row.bound {
				t.Errorf("placed %d of the %d audio units after the restart, the worst %v off its video, want "+
					"nine in ten placed and none more than %v off: the closed Interval's tail heads no run the "+
					"new encode joins", len(off), resumed, worst, row.bound)
			}
		})
	}
}

// TestAnAudioTrackThatStartsWithTheNewEncodeIsRemappedOnItsArrival is #1844's
// other half: audio that first arrives with the new encode is placed on the old
// map until its video's run breaks the anchor, and the lead the closed Interval
// measured of it is of the new encode's media on that map, 1 s here. Kept in
// the target, it left the audio 1 s off its video after its re-map and lost an
// eighth of it, and a quarter of it where the restart came less than a segment
// after the Interval opened (review r1 on #1846). A lead is the mux's skew only
// when it was read a segment or more before the break. Without one the audio
// goes where its video's offset puts it, as before (#1843), and lands on it
// here, where the mux has no skew. The units the old map placed first are
// #1843's.
func TestAnAudioTrackThatStartsWithTheNewEncodeIsRemappedOnItsArrival(t *testing.T) {
	for _, restartAt := range []int{100, 45, 40} {
		t.Run(fmt.Sprint(restartAt), func(t *testing.T) {
			off, resumed := skewedAudioRemapped(t, restartAt, 3*time.Second, 0, 0, false, false)
			if worst := slices.Max(off[len(off)/2:]); len(off) < resumed*9/10 || worst > maxTrackAnchorAVSkew {
				t.Errorf("placed %d of the %d audio units after the restart, the later half's worst %v off its "+
					"video, want nine in ten placed and none more than %v off: a track with no reading a segment "+
					"before the break has no lead to keep", len(off), resumed, worst, maxTrackAnchorAVSkew)
			}
		})
	}
}

// TestAnAudioRunRemappedAtASecondBreakKeepsNoLeadFromTheFirstRestart is review
// r1 on #1846: where the restart's snap leaves the video off, a second break of
// the video's corrects it, and the lead the closed Interval measured at that
// break is of the new encode's media on the restart's map. Kept in the target,
// it left the audio as far off its video as it came back ahead of it. Only the
// channel's first break measures the mux's skew; at a later one the audio goes
// where its video's offset puts it, as before (#1843), off its video by no
// more than the mux's skew. That bound accepts base's error at a later break:
// measuring the skew there is #1847, which tightens it to maxTrackAnchorAVSkew.
func TestAnAudioRunRemappedAtASecondBreakKeepsNoLeadFromTheFirstRestart(t *testing.T) {
	for _, restartAt := range []int{75, 30} {
		for _, row := range []struct{ ahead, skew time.Duration }{
			{2500 * time.Millisecond, 300 * time.Millisecond}, {1800 * time.Millisecond, -300 * time.Millisecond},
		} {
			t.Run(fmt.Sprintf("%d/%v/%v", restartAt, row.ahead, row.skew), func(t *testing.T) {
				off, resumed := skewedAudioRemapped(t, restartAt, row.ahead, row.skew, 5, true, false)
				bound := row.skew.Abs() + maxTrackAnchorAVSkew
				if worst := slices.Max(off[len(off)/2:]); len(off) < resumed*9/10 || worst > bound {
					t.Errorf("placed %d of the %d audio units after the restart, the later half's worst %v off its "+
						"video, want nine in ten placed and none more than the mux's skew off, %v: a later break's "+
						"lead is not the mux's skew", len(off), resumed, worst, bound)
				}
			})
		}
	}
}

// skewedAudioRemapped runs the ladder's restart with the audio coming back
// ahead of its video by ahead, late frames after it, every audio unit's arrival
// moved by skew, and, unless before, no audio ahead of the restart. Throughout,
// the audio's stamps carry that lead from the start: an in-band offset, which
// the restart does not step and its content sits at. It returns
// how far off its video each new-timeline audio unit was placed, in order, and
// how many there were. Its video is where the last video unit placed before it
// sits: a second break that moves the video moves what the audio is judged on.
func skewedAudioRemapped(t *testing.T, restartAt int, ahead, skew time.Duration, late int, before, throughout bool) ([]time.Duration, int) {
	const frames = 250
	options := ladderTracks()
	options.ReferenceVideo = legHi
	offset := TicksIn(ahead, MPEG2TSTimescale)
	step := offset // what the restart moves the audio's stamps by
	if throughout {
		step = 0
	}

	restart := stageEpoch.Add(time.Duration(int64(restartAt)*videoStep) * time.Second / time.Duration(MPEG2TSTimescale))
	resumes := restart.Add(time.Duration(int64(late)*videoStep) * time.Second / time.Duration(MPEG2TSTimescale))
	var units []api.MediaUnit
	type key struct {
		pts     int64
		arrival time.Time
	}
	resumed := map[key]bool{} // the audio on its new timeline, by PTS and arrival
	for _, unit := range restartLadder(restartAt, frames, legLo, legMid, legHi, legAud) {
		if unit.TrackID == legAud {
			restarted := !unit.ArrivalTS.Before(restart)
			if restarted && unit.ArrivalTS.Before(resumes) || !restarted && !before {
				continue
			}
			if restarted || throughout {
				unit.PTS += offset
				unit.DTS += offset
			}
			unit.ArrivalTS = unit.ArrivalTS.Add(skew)
			if restarted {
				resumed[key{unit.PTS, unit.ArrivalTS}] = true
			}
		}
		units = append(units, unit)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	_, after := splitAtRestart(runStage(t, units, options), restartAt)

	// Where each unit's content sits on the grid: its grid time less its own
	// content time, the audio's being its PTS less the step it came back on.
	sits := func(u GridUnit, timescale, content int64) time.Duration {
		return ticksDuration(u.Anchor.GridTime(u.Grid, u.Unit.PTS, timescale), timescale) -
			ticksDuration(content, MPEG2TSTimescale)
	}
	var video time.Duration
	for _, u := range after {
		if u.Unit.TrackID == legHi {
			video = sits(u, VideoTimescale, u.Unit.PTS)
			break
		}
	}
	var off []time.Duration
	for _, u := range after {
		if u.Unit.TrackID == legHi {
			video = sits(u, VideoTimescale, u.Unit.PTS)
		}
		if u.Unit.TrackID == legAud && resumed[key{u.Unit.PTS, u.Unit.ArrivalTS}] {
			off = append(off, (sits(u, AudioTimescale, u.Unit.PTS-step) - video).Abs())
		}
	}
	if len(off) == 0 {
		t.Fatal("no audio unit of the new timeline was placed")
	}
	return off, len(resumed)
}
