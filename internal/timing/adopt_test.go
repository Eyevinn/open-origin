package timing

import (
	"bytes"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A restarted stage handed the map its log left (StageOptions.Adopt, #2260)
// keeps it exactly when the anchoring IDR continues it, and otherwise anchors as
// a stage handed nothing does: the same units out, on the same anchor.

// resumedFeed is three GOPs of video from frame on, its PTS moved by pts ticks
// and its arrivals by late past the frame's own instant.
func resumedFeed(frame int, pts int64, late time.Duration) []api.MediaUnit {
	units := make([]api.MediaUnit, 0, 150)
	for i := frame; i < frame+150; i++ {
		unit := videoUnit(i, i%50 == 0)
		unit.PTS, unit.DTS = unit.PTS+pts, unit.DTS+pts
		unit.ArrivalTS = unit.ArrivalTS.Add(late)
		units = append(units, unit)
	}
	return units
}

func adoptOptions(left Adoptable) StageOptions {
	options := videoOnly()
	options.SourceTimescale = MPEG2TSTimescale
	options.Classification.DriftTolerance = time.Second
	options.Adopt = left
	return options
}

func TestARestartedStageKeepsTheMapItsLogLeftOnlyWhenTheFeedContinuesIt(t *testing.T) {
	t.Parallel()
	first := runStage(t, resumedFeed(0, 0, 0), adoptOptions(Adoptable{}))
	if len(first) == 0 {
		t.Fatal("the first run placed nothing")
	}
	if first[0].Drift == nil {
		t.Fatal("the first run's anchor carries no drift for the log to record")
	}
	left := Adoptable{Grid: first[0].Grid.Config(), Anchor: first[0].Anchor.Published(first[0].Grid),
		Drift: first[0].Drift}

	// The feed ran on for 10 s and came back 700ms nearer its arrivals, so its
	// first IDR arrives in the cell before the old map's: a snap moves the map
	// a whole segment, and the adopted map places it 100ms ahead of its arrival.
	continued := resumedFeed(250, 0, -700*time.Millisecond)
	if kept := runStage(t, continued, adoptOptions(left)); len(kept) == 0 ||
		!SameMap(left.Anchor, kept[0].Anchor.Published(kept[0].Grid), left.Grid.Timescale) {
		t.Errorf("a feed that continued the map its log left was anchored elsewhere (%d units placed), "+
			"want the map %+v", len(kept), left.Anchor)
	}
	if derived := runStage(t, continued, adoptOptions(Adoptable{})); len(derived) == 0 ||
		SameMap(left.Anchor, derived[0].Anchor.Published(derived[0].Grid), left.Grid.Timescale) {
		t.Fatal("the continued feed snaps onto the old map without adoption, so it proves nothing")
	}

	// A log written before the drift was recorded offers the map with none,
	// and the restart derives its anchor as before #2260.
	unrecorded := left
	unrecorded.Drift = nil
	for name, arm := range map[string]struct {
		feed []api.MediaUnit
		left Adoptable
	}{
		"the encoder began its timeline again":    {resumedFeed(250, -250*videoStep, 0), left},
		"it came back 2.4s later than its frames": {resumedFeed(250, 0, 2400*time.Millisecond), left},
		"it came back 3.4s later than its frames": {resumedFeed(250, 0, 3400*time.Millisecond), left},
		"its timestamps stepped 100ms, off a cut": {resumedFeed(250, 9000, 0), left},
		"the log recorded no drift":               {continued, unrecorded},
	} {
		feed := arm.feed
		adopted, derived := runStage(t, feed, adoptOptions(arm.left)), runStage(t, feed, adoptOptions(Adoptable{}))
		if len(adopted) != len(derived) || len(derived) == 0 {
			t.Errorf("%s: %d units placed with the log's map offered and %d without", name, len(adopted), len(derived))
			continue
		}
		for i := range derived {
			if adopted[i].Anchor != derived[i].Anchor || adopted[i].Unit.PTS != derived[i].Unit.PTS {
				t.Errorf("%s: unit %d placed on %+v with the log's map offered, on %+v without",
					name, i, adopted[i].Anchor, derived[i].Anchor)
				break
			}
		}
	}
}

// A restart is judged against the drift the map opened with, which the log
// records, not the drift a fresh snap would give it: a first run that came up
// 1.3 s late and a restart 0.4 s later than that keeps the map, where a snap
// afresh moves it. An adopted map records that same drift again, so a chain of
// restarts each 0.9 s later than the last re-anchors once the feed is a
// tolerance off the first run, as one gap of that length would, and does not
// ratchet the reference along with it.
func TestARestartIsJudgedAgainstTheDriftItsMapOpenedWith(t *testing.T) {
	t.Parallel()
	leftBy := func(run []GridUnit) Adoptable {
		t.Helper()
		if len(run) == 0 || run[0].Drift == nil {
			t.Fatalf("the run placed %d units and recorded no drift", len(run))
		}
		return Adoptable{Grid: run[0].Grid.Config(), Anchor: run[0].Anchor.Published(run[0].Grid), Drift: run[0].Drift}
	}
	keeps := func(left Adoptable, run []GridUnit) bool {
		return len(run) > 0 && SameMap(left.Anchor, run[0].Anchor.Published(run[0].Grid), left.Grid.Timescale)
	}

	late := leftBy(runStage(t, resumedFeed(0, 0, 1300*time.Millisecond), adoptOptions(Adoptable{})))
	later := resumedFeed(250, 0, 1700*time.Millisecond)
	if !keeps(late, runStage(t, later, adoptOptions(late))) {
		t.Errorf("a restart 0.4 s off the drift its map opened with (%d ticks) was anchored elsewhere", *late.Drift)
	}
	if keeps(late, runStage(t, later, adoptOptions(Adoptable{}))) {
		t.Fatal("the later feed snaps onto the old map without adoption, so it proves nothing")
	}

	origin := leftBy(runStage(t, resumedFeed(0, 0, 0), adoptOptions(Adoptable{})))
	second := runStage(t, resumedFeed(250, 0, 900*time.Millisecond), adoptOptions(origin))
	if !keeps(origin, second) {
		t.Fatal("a restart 0.9 s later was anchored elsewhere")
	}
	if left := leftBy(second); *left.Drift != *origin.Drift {
		t.Errorf("the adopted map recorded drift %d, want %d, the drift it opened with", *left.Drift, *origin.Drift)
	}
	if keeps(origin, runStage(t, resumedFeed(500, 0, 1800*time.Millisecond), adoptOptions(leftBy(second)))) {
		t.Error("a second restart 1.8 s off the drift the map opened with kept it")
	}
}

// TestARestartAfterASameMapReleaseIsJudgedAgainstTheDriftItReadAgain is review
// r2's blocking 3 on #2260 (user, 2026-11-23). A return 1.3 s late on the same
// map (#1421) keeps the anchor and reads the video's drift again, -1.727 s
// against the -0.6 s the Interval opened with, and live gaps are judged from
// the new reading. A restart whose feed sits 1.7 s behind its old arrivals is
// within the tolerance of that and outside it of the opening drift: it keeps
// the map only if the run's units carry the new reading for the log to record.
func TestARestartAfterASameMapReleaseIsJudgedAgainstTheDriftItReadAgain(t *testing.T) {
	t.Parallel()
	options := twoTracks()
	options.Classification = ladderPolicy()
	first := runStage(t, lateReturn(1000, lateCut{from: 503, to: 690, late: 1300 * time.Millisecond}), options)
	if len(first) == 0 || first[0].Drift == nil || boundaryUnits(first) != nil {
		t.Fatalf("the first run placed %d units, a drift on the first %v, %d boundaries: not a same-map release",
			len(first), len(first) > 0 && first[0].Drift != nil, len(boundaryUnits(first)))
	}
	last := first[len(first)-1]
	left := Adoptable{Grid: last.Grid.Config(), Anchor: last.Anchor.Published(last.Grid), Drift: last.Drift}

	// From frame 1100, an IDR, every unit 1.7 s behind where it arrived before.
	var restarted []api.MediaUnit
	for _, unit := range lateReturn(1250) {
		if unit.PTS >= 1100*videoStep {
			unit.ArrivalTS = unit.ArrivalTS.Add(1700 * time.Millisecond)
			restarted = append(restarted, unit)
		}
	}
	keeps := func(adopt Adoptable) bool {
		options.Adopt = adopt
		run := runStage(t, restarted, options)
		return len(run) > 0 && SameMap(left.Anchor, run[0].Anchor.Published(run[0].Grid), left.Grid.Timescale)
	}
	if !keeps(left) {
		t.Errorf("a restart 1.7 s late after a release that read the drift again (the log's %d ticks, opened "+
			"with %d) was anchored elsewhere", *left.Drift, *first[0].Drift)
	}
	if keeps(Adoptable{}) {
		t.Fatal("the restarted feed snaps onto the old map without adoption, so it proves nothing")
	}
}

// TestAGapInAnAdoptedRunIsJudgedAgainstTheDriftItsMapOpenedWith is the other
// half (user, 2026-11-23 on #2260): a run that kept the map its log left judges
// a live gap against the drift the next restart is judged against, the one
// the map opened with, and not its own reading. The run came back 0.9 s late
// and a gap returns its feed 1.5 s earlier, 0.6 s ahead of the opening drift:
// a restart there keeps the map, so the live gap places it there too.
func TestAGapInAnAdoptedRunIsJudgedAgainstTheDriftItsMapOpenedWith(t *testing.T) {
	t.Parallel()
	origin := runStage(t, resumedFeed(0, 0, 0), adoptOptions(Adoptable{}))
	if len(origin) == 0 || origin[0].Drift == nil {
		t.Fatal("the first run recorded no drift")
	}
	left := Adoptable{Grid: origin[0].Grid.Config(), Anchor: origin[0].Anchor.Published(origin[0].Grid),
		Drift: origin[0].Drift}
	feed := append(resumedFeed(250, 0, 900*time.Millisecond), resumedFeed(450, 0, -600*time.Millisecond)...)
	if restart := runStage(t, feed[150:], adoptOptions(left)); len(restart) == 0 ||
		!SameMap(left.Anchor, restart[0].Anchor.Published(restart[0].Grid), left.Grid.Timescale) {
		t.Fatal("a restart onto the feed after the gap does not keep the map, so the gap's placement proves nothing")
	}

	run := runStage(t, feed, adoptOptions(left))
	if len(run) != len(feed) || boundaryUnits(run) != nil {
		t.Fatalf("the adopted run placed %d of %d units across %d boundaries, want every unit on the map it kept",
			len(run), len(feed), len(boundaryUnits(run)))
	}
	for _, unit := range run {
		if !SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
			t.Fatalf("pts %d was placed off the map the run kept", unit.Unit.PTS)
		}
	}
}

// TestARestartThatDerivesItsAnchorSaysWhichRuleRefusedTheMap is #2333: a
// taker under load opened its own anchor, the same-cut gate refused the
// takeover, and nothing said which of adopt's rules had refused the map. The
// first arm is the live one's shape: an encoder that started 2.3 s behind its
// own timestamps (ffmpeg at 0.06x under load) and had caught up by the time
// the taker read it, so the feed sits 2.3 s off the drift the map opened with.
// Three refusals share one line, told apart by its drift, sameGrid and arrival
// keys (SM12.F3 and F4 of the machines audit, #2667).
func TestARestartThatDerivesItsAnchorSaysWhichRuleRefusedTheMap(t *testing.T) {
	t.Parallel()
	run := runStage(t, resumedFeed(0, 0, 2300*time.Millisecond), adoptOptions(Adoptable{}))
	if len(run) == 0 || run[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(run))
	}
	left := Adoptable{Grid: run[0].Grid.Config(), Anchor: run[0].Anchor.Published(run[0].Grid), Drift: run[0].Drift}
	unrecorded, otherGrid := left, left
	unrecorded.Drift = nil
	otherGrid.Grid.SegmentDuration *= 2
	unarrived := resumedFeed(250, 0, 0)
	unarrived[0].ArrivalTS = time.Time{}
	for name, arm := range map[string]struct {
		feed []api.MediaUnit
		left Adoptable
		want string
	}{
		"an encoder that caught up from a late start": {resumedFeed(250, 0, 0), left, "further from the map"},
		"its timestamps stepped 100ms, off a cut":     {resumedFeed(250, 9000, 2300*time.Millisecond), left, "half a frame off"},
		"the log recorded no drift":                   {resumedFeed(250, 0, 0), unrecorded, "drift=false"},
		"the log's map is on another grid":            {resumedFeed(250, 0, 0), otherGrid, "sameGrid=false"},
	} {
		var logged bytes.Buffer
		options := adoptOptions(arm.left)
		options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))
		placed := runStage(t, arm.feed, options)
		if len(placed) == 0 || SameMap(left.Anchor, placed[0].Anchor.Published(placed[0].Grid), left.Grid.Timescale) {
			t.Errorf("%s: kept the map its log left (%d units placed), want one derived afresh", name, len(placed))
			continue
		}
		if !strings.Contains(logged.String(), "derived the anchor afresh") || !strings.Contains(logged.String(), arm.want) {
			t.Errorf("%s: the log does not say the map was refused for %q:\n%s", name, arm.want, logged.String())
		}
	}
	// An IDR with no arrival: lockGrid's own snap refuses it before adopt is
	// asked, so adopt is asked directly.
	var logged bytes.Buffer
	options := adoptOptions(left)
	options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s := &stage{options: options}
	grid, err := NewGrid(left.Grid, options.ChunkDuration)
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := s.adopt(grid, unarrived[0]); kept || !strings.Contains(logged.String(), "derived the anchor afresh") ||
		!strings.Contains(logged.String(), "arrival=false") {
		t.Errorf("an IDR with no arrival kept the map (%v), or the log does not say why:\n%s", kept, logged.String())
	}
}

// TestATakeoverKeepsTheMapThoughItsFeedCaughtUpFromALateStart is #2333's fix
// (user, 2026-11-24): a takeover skips the drift test and keeps only the
// half-frame rule. The feed is the live red's, an encoder 2.3 s behind its
// timestamps when the map opened and caught up by the hand-off, which a cold
// start still derives afresh for (#2260).
func TestATakeoverKeepsTheMapThoughItsFeedCaughtUpFromALateStart(t *testing.T) {
	t.Parallel()
	run := runStage(t, resumedFeed(0, 0, 2300*time.Millisecond), adoptOptions(Adoptable{}))
	if len(run) == 0 || run[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(run))
	}
	left := Adoptable{Grid: run[0].Grid.Config(), Anchor: run[0].Anchor.Published(run[0].Grid), Drift: run[0].Drift}
	taken := left
	taken.Takeover = func() bool { return true }
	keeps := func(feed []api.MediaUnit, adopt Adoptable) bool {
		placed := runStage(t, feed, adoptOptions(adopt))
		for _, unit := range placed {
			if !SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
				return false
			}
		}
		return len(placed) > 0
	}
	caughtUp := resumedFeed(250, 0, 0)
	if !keeps(caughtUp, taken) {
		t.Error("a takeover whose feed caught up 2.3 s from a late start was anchored elsewhere")
	}
	if keeps(caughtUp, left) {
		t.Fatal("a cold start onto the caught-up feed keeps the map too, so the takeover proves nothing")
	}
	if keeps(resumedFeed(250, 9000, 0), taken) {
		t.Error("a takeover whose first IDR is 100ms off a position boundary kept the map")
	}

	// Only the first unit is spared the drift judgment: a 5 s jump after the
	// first GOP, with no arrival gap, is judged as on any kept map.
	jumped := append(resumedFeed(400, 5*MPEG2TSTimescale, 0), resumedFeed(550, 5*MPEG2TSTimescale, 0)...)
	for _, unit := range runStage(t, append(caughtUp, jumped...), adoptOptions(taken)) {
		if unit.Unit.PTS >= jumped[0].PTS && SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
			t.Fatalf("a unit 5 s past the takeover's first GOP was placed on the kept map at PTS %d", unit.Unit.PTS)
		}
	}
}

// TestOnlyATakeoverSparesTheKeptMapsFirstUnitTheDriftJudgment pins the guard on
// #2333's exemption. Through the stage it is not reachable: a restart's adopt
// bounds the first IDR's drift inside both of anomalous's margins.
func TestOnlyATakeoverSparesTheKeptMapsFirstUnitTheDriftJudgment(t *testing.T) {
	t.Parallel()
	s := &stage{options: StageOptions{Tracks: map[api.TrackID]Track{"v720": {Video: true}}}}
	s.anchorDrift.kept, s.anchorDrift.track = true, "v720"
	idr := videoUnit(250, true)
	if s.takenOver(idr) {
		t.Error("a restart's first unit on the kept map is spared the drift judgment")
	}
	s.takeover = true
	if !s.takenOver(idr) {
		t.Fatal("a takeover's first unit on the kept map is judged on drift")
	}
	// SM12.C1 (#2667, probe SMtP4): a takeover whose adopt refused the map, or
	// that re-anchored since, is not on the kept map, and its first unit is
	// judged as any is.
	if s.anchorDrift.kept = false; s.takenOver(idr) {
		t.Error("a takeover off the kept map spares its first unit the drift judgment")
	}
}

// TestASameMapReleaseEndsATakeoversKeptMap is SM12.M9 of the machines audit
// (#2667, probe SMtP2): a same-map release (#1421) reads the anchoring track's
// drift again and records it (remeasured), and the map is then no longer the
// one the running node left as it was kept: a video leg whose first unit comes
// after it is judged on its drift, as on any map.
func TestASameMapReleaseEndsATakeoversKeptMap(t *testing.T) {
	t.Parallel()
	s := &stage{grid: mustGrid(t, 25, 1), takeover: true, options: StageOptions{Tracks: map[api.TrackID]Track{
		legLo: {Timescale: VideoTimescale, Video: true}, legHi: {Timescale: VideoTimescale, Video: true}}}}
	released := videoUnit(300, true)
	released.TrackID = legLo
	anchor, err := SnapToGrid(s.grid, released, MPEG2TSTimescale)
	if err != nil {
		t.Fatal(err)
	}
	opened := int64(0)
	s.anchor, s.remeasure.anchor = anchor, anchor
	s.anchorDrift.on, s.anchorDrift.track, s.anchorDrift.ticks, s.anchorDrift.kept = anchor, legLo, &opened, true
	hi := videoUnit(325, true)
	hi.TrackID = legHi
	if !s.takenOver(hi) {
		t.Fatalf("a takeover judges %s's first unit on the kept map on its drift", legHi)
	}
	released.ArrivalTS = released.ArrivalTS.Add(1300 * time.Millisecond)
	s.remeasured(released, anchor)
	if s.anchorDrift.ticks == &opened {
		t.Fatal("the release did not read the drift again, so it proves nothing")
	}
	if s.takenOver(hi) {
		t.Errorf("after a same-map release, %s's first unit is spared the drift judgment", legHi)
	}
}

// shortGOPFeed is resumedFeed from frame on with an IDR every gop frames, its
// PTS moved by pts ticks.
func shortGOPFeed(frame, gop int, pts int64) []api.MediaUnit {
	units := resumedFeed(frame, pts, 0)
	for i := range units {
		units[i].RandomAccess = (frame+i)%gop == 0
	}
	return units
}

// takenOverWithGOPShorterThanD is the map a run with GOP 1 s at d = 2 s left,
// offered to a takeover whose running node still runs.
func takenOverWithGOPShorterThanD(t *testing.T) Adoptable {
	t.Helper()
	run := runStage(t, shortGOPFeed(0, 25, 0), adoptOptions(Adoptable{}))
	if len(run) == 0 || run[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(run))
	}
	return Adoptable{Grid: run[0].Grid.Config(), Anchor: run[0].Anchor.Published(run[0].Grid), Drift: run[0].Drift,
		Takeover: func() bool { return true }}
}

// TestATakeoverOfAFeedWhoseGOPIsShorterThanDKeepsTheMap is #2476: with GOP 1 s
// at d = 2 s every other IDR sits mid-position, and a taker that joined on one
// derived its anchor afresh, so the running node refused its cuts. It keeps
// the running node's map from the next IDR, on the boundary at 12 s, and drops
// the GOP before it.
func TestATakeoverOfAFeedWhoseGOPIsShorterThanDKeepsTheMap(t *testing.T) {
	t.Parallel()
	left := takenOverWithGOPShorterThanD(t)
	placed := runStage(t, shortGOPFeed(275, 25, 0), adoptOptions(left))
	if len(placed) == 0 {
		t.Fatal("the takeover placed nothing")
	}
	for _, unit := range placed {
		if !SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
			t.Fatalf("the takeover joined on an IDR mid-position and placed pts %d off the running node's map",
				unit.Unit.PTS)
		}
	}
	if first := placed[0].Unit; first.PTS != 300*videoStep || !first.RandomAccess {
		t.Errorf("the takeover's first unit is pts %d, want the IDR on the boundary at frame 300 (pts %d)",
			first.PTS, 300*videoStep)
	}
}

// shortGOPLadder is shortGOPFeed on two legs, lo and hi, each frame lo's unit
// first; hi joins at frame hiFrom.
func shortGOPLadder(frame, gop, hiFrom int) []api.MediaUnit {
	var units []api.MediaUnit
	for _, unit := range shortGOPFeed(frame, gop, 0) {
		for _, leg := range []api.TrackID{legLo, legHi} {
			if leg == legLo || unit.PTS >= int64(hiFrom)*videoStep {
				unit.TrackID = leg
				units = append(units, unit)
			}
		}
	}
	return units
}

// TestATakeoverAnchoredOffTheReferenceLegKeepsTheMap is #2479: #2476's taker,
// on a ladder whose first IDR is not the reference leg's. Either it fell back
// on lo because hi, the reference, was late (chooseAnchor), or no
// ReferenceVideo names one and hi, the lowest id, is the reference behind lo.
// Each keeps the running node's map from lo's IDR on the boundary at 12 s, and
// hi's IDR mid-position at 11 s, which strays would re-anchor on, is dropped.
func TestATakeoverAnchoredOffTheReferenceLegKeepsTheMap(t *testing.T) {
	t.Parallel()
	ladder := func(reference api.TrackID, left Adoptable) StageOptions {
		options := adoptOptions(left)
		options.Tracks = map[api.TrackID]Track{
			legLo: {Timescale: VideoTimescale, Video: true}, legHi: {Timescale: VideoTimescale, Video: true}}
		options.ReferenceVideo = reference
		return options
	}
	run := runStage(t, shortGOPLadder(0, 25, 0), ladder(legHi, Adoptable{}))
	if len(run) == 0 || run[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(run))
	}
	left := Adoptable{Grid: run[0].Grid.Config(), Anchor: run[0].Anchor.Published(run[0].Grid), Drift: run[0].Drift,
		Takeover: func() bool { return true }}
	for name, arm := range map[string]struct {
		reference api.TrackID
		hiFrom    int
	}{
		"a fallback, the reference late": {legHi, 340},
		"no ReferenceVideo":              {"", 275},
	} {
		placed := runStage(t, shortGOPLadder(275, 25, arm.hiFrom), ladder(arm.reference, left))
		if len(placed) == 0 {
			t.Errorf("%s: the takeover placed nothing", name)
			continue
		}
		for _, unit := range placed {
			if !SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
				t.Errorf("%s: placed %s pts %d off the running node's map", name, unit.Unit.TrackID, unit.Unit.PTS)
				break
			}
		}
		if first := placed[0].Unit; first.TrackID != legLo || first.PTS != 300*videoStep {
			t.Errorf("%s: the takeover's first unit is %s pts %d, want %s's IDR on the boundary at frame 300",
				name, first.TrackID, first.PTS, legLo)
		}
	}
}

// TestALateReferenceIDRMidPositionReanchorsATakeoverOnce pins #2481, a known
// limit the user kept (option (a), 2026-12-01; ADR-0017): the fallback arm of
// the test above with hi, the reference, joining at frame 365, so its first IDR
// is frame 375, mid-position on the kept map. It re-anchors the channel once
// (#1262 O1, strays), and every unit from it on leaves the running node's map,
// which the same-cut gate then refuses. Joining at 340, its first IDR opens a
// position and nothing leaves the map.
func TestALateReferenceIDRMidPositionReanchorsATakeoverOnce(t *testing.T) {
	t.Parallel()
	options := func(left Adoptable) StageOptions {
		options := adoptOptions(left)
		options.Tracks = map[api.TrackID]Track{
			legLo: {Timescale: VideoTimescale, Video: true}, legHi: {Timescale: VideoTimescale, Video: true}}
		options.ReferenceVideo = legHi
		return options
	}
	run := runStage(t, shortGOPLadder(0, 25, 0), options(Adoptable{}))
	if len(run) == 0 || run[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(run))
	}
	left := Adoptable{Grid: run[0].Grid.Config(), Anchor: run[0].Anchor.Published(run[0].Grid), Drift: run[0].Drift,
		Takeover: func() bool { return true }}
	for _, arm := range []struct {
		hiFrom, placed, off int
		breaks              []string
	}{
		{340, 210, 0, nil},
		{365, 185, 99, []string{fmt.Sprintf("%s frame 375", legHi)}},
	} {
		placed := runStage(t, shortGOPLadder(275, 25, arm.hiFrom), options(left))
		off := 0
		for _, unit := range placed {
			if !SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
				off++
			}
		}
		var breaks []string
		for _, unit := range boundaryUnits(placed) {
			breaks = append(breaks, fmt.Sprintf("%s frame %d", unit.Unit.TrackID, unit.Unit.PTS/videoStep))
		}
		if len(placed) != arm.placed || off != arm.off || !slices.Equal(breaks, arm.breaks) {
			t.Errorf("hi from frame %d: %d units placed, %d off the kept map, re-anchored at %v; want %d, %d, %v",
				arm.hiFrom, len(placed), off, breaks, arm.placed, arm.off, arm.breaks)
		}
	}
}

// TestATakeoverThatFindsNoIDROnTheKeptMapDerivesItsAnchorAsBefore pins the
// wait's two bounds (#2476): MaxHeld reached before the IDR that opens a
// position, and a feed whose IDRs open none on the kept map (a 100 ms step)
// held d past its first. Either way the anchor is derived afresh on the first
// IDR, as before.
func TestATakeoverThatFindsNoIDROnTheKeptMapDerivesItsAnchorAsBefore(t *testing.T) {
	t.Parallel()
	left := takenOverWithGOPShorterThanD(t)
	short := adoptOptions(left)
	short.MaxHeld = 20 // the IDR on the boundary is the 26th unit
	for name, arm := range map[string]struct {
		feed    []api.MediaUnit
		options StageOptions
	}{
		"MaxHeld came first":              {shortGOPFeed(275, 25, 0), short},
		"no IDR opens a position, d held": {shortGOPFeed(275, 25, 9000), adoptOptions(left)},
	} {
		placed := runStage(t, arm.feed, arm.options)
		if len(placed) == 0 {
			t.Errorf("%s: the takeover placed nothing", name)
			continue
		}
		if SameMap(left.Anchor, placed[0].Anchor.Published(placed[0].Grid), left.Grid.Timescale) {
			t.Errorf("%s: kept the running node's map, want one derived afresh", name)
		}
		if first := placed[0].Unit; first.PTS != arm.feed[0].PTS {
			t.Errorf("%s: the first unit placed is pts %d, want the first IDR's, %d", name, first.PTS, arm.feed[0].PTS)
		}
	}
}

// TestATakeoverCountsTheGOPsItPassesOverOnEveryTrack is #2476's drop: a taker
// whose anchor moves on to the IDR that opens a position on the kept map drops
// every track's units held ahead of it, the anchoring leg's GOP and the other
// leg's, whose IDR sits mid-position, and counts each on StageEdge, on the
// track it belonged to. Every unit that went missing is counted.
func TestATakeoverCountsTheGOPsItPassesOverOnEveryTrack(t *testing.T) {
	t.Parallel()
	options := adoptOptions(takenOverWithGOPShorterThanD(t))
	options.Tracks = map[api.TrackID]Track{
		legLo: {Timescale: VideoTimescale, Video: true}, legHi: {Timescale: VideoTimescale, Video: true}}
	report := &recordingReporter{}
	options.Report = report
	feed := shortGOPLadder(275, 25, 275)
	placed := runStage(t, feed, options)
	if len(placed) == 0 || placed[0].Unit.PTS != 300*videoStep {
		t.Fatalf("the takeover placed %d units, want its first on the boundary at frame 300", len(placed))
	}
	missing := map[api.TrackID]int{}
	for _, unit := range feed {
		missing[unit.TrackID]++
	}
	for _, unit := range placed {
		missing[unit.Unit.TrackID]--
	}
	if missing[legLo] == 0 || missing[legHi] == 0 {
		t.Fatalf("only %v went missing, so this asserts nothing about every track", missing)
	}
	if got := report.droppedTracks[StageEdge]; !maps.Equal(got, missing) {
		t.Errorf("the GOPs passed over were counted on %q as %v, want %v", StageEdge, got, missing)
	}
	if got := report.dropped[ReanchorEdge]; got != 0 {
		t.Errorf("a takeover keeping the map counted %d on %q", got, ReanchorEdge)
	}
}

// TestATakeoverSparesEveryVideoLegsFirstUnitOnTheKeptMapTheDriftJudgment is #2551
// (D-2551-1, user 2026-12-05): the running node's map sits further ahead of
// arrival than the tolerance, and the taker anchors on lo because hi, the
// reference, is late. hi's first unit was judged on its drift, forward of the
// tolerance, and broke the kept map one position off the running node's. Every
// video leg's first unit is spared, as the anchoring leg's is (#2333), and the
// units after it are judged as the running node's are. Audio stays judged
// (#2341): internal/channel's TestATakerWhoseAudioSitsPastTheMarginOnTheKeptMapIsRefused.
func TestATakeoverSparesEveryVideoLegsFirstUnitOnTheKeptMapTheDriftJudgment(t *testing.T) {
	t.Parallel()
	ladder := func(left Adoptable) StageOptions {
		options := adoptOptions(left)
		options.Tracks = map[api.TrackID]Track{
			legLo: {Timescale: VideoTimescale, Video: true}, legHi: {Timescale: VideoTimescale, Video: true}}
		options.ReferenceVideo = legHi
		options.Classification.Debounce = 8 // a held run breaks the map once corroborated, not on one unit
		return options
	}
	run := runStage(t, shortGOPLadder(0, 25, 0), ladder(Adoptable{}))
	if len(run) == 0 || run[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(run))
	}
	left := Adoptable{Grid: run[0].Grid.Config(), Anchor: run[0].Anchor.Published(run[0].Grid), Drift: run[0].Drift,
		Takeover: func() bool { return true }}
	// ahead is the taker's feed, hi joining 2 s after lo, arriving 2 s earlier
	// than the first run's: hi's IDR sits 1.4 s ahead of its arrival on the kept
	// map, past adoptOptions' 1 s tolerance. From frame from on its timestamps
	// move by pts ticks.
	ahead := func(from int, pts int64) []api.MediaUnit {
		feed := shortGOPLadder(275, 25, 350)
		for i := range feed {
			feed[i].ArrivalTS = feed[i].ArrivalTS.Add(-2 * time.Second)
			if feed[i].PTS >= int64(from)*videoStep {
				feed[i].PTS, feed[i].DTS = feed[i].PTS+pts, feed[i].DTS+pts
			}
		}
		return feed
	}
	placed := runStage(t, ahead(0, 0), ladder(left))
	if len(placed) == 0 || placed[0].Unit.TrackID != legLo {
		t.Fatalf("the takeover placed %d units, want its first on %s", len(placed), legLo)
	}
	on := map[api.TrackID]int{}
	for _, unit := range placed {
		if !SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
			t.Fatalf("placed %s pts %d off the running node's map", unit.Unit.TrackID, unit.Unit.PTS)
		}
		on[unit.Unit.TrackID]++
	}
	if on[legHi] == 0 {
		t.Fatalf("placed nothing on %s, so this asserts nothing about its first unit", legHi)
	}

	// Only each track's first unit: a 5 s jump on both legs later, with no
	// arrival gap, is judged as on any kept map.
	for _, unit := range runStage(t, ahead(375, 5*MPEG2TSTimescale), ladder(left)) {
		if unit.Unit.PTS >= 375*videoStep && SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
			t.Fatalf("%s pts %d, 5 s past the takeover's first units, was placed on the kept map",
				unit.Unit.TrackID, unit.Unit.PTS)
		}
	}
}
