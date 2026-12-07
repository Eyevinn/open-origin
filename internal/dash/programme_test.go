package dash

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A programme is a window with both bounds set (ARC-4's trim-to-programme). Its
// documents are rebased to From. One whose To has passed and whose last
// position below To is accounted for on every track is closed: a static MPD
// from To + 2·d (#1525), before that still dynamic, timeline.mpd signalling the
// end and manifest.mpd not (#1587). Until it closes, and while it airs, it is
// the start-over dynamic MPD, which already states the static one's Periods,
// so the same URL can turn static (#1502).

// renderers is both DASH documents, by the name each golden takes.
var renderers = map[string]func(api.ManifestInput) ([]byte, string, error){
	"manifest.mpd": renderNumber,
	"timeline.mpd": renderTimeline,
}

// endStated is whether document name states a closed programme's end at in's
// view instant: timeline.mpd from closing, manifest.mpd only once it is static
// at To + 2·d (decision, user, 2026-11-03, #1587).
func endStated(name string, in api.ManifestInput) bool {
	return name == "timeline.mpd" || !time.UnixMilli(in.NowMS).Before(in.Window.To.Add(2*timing.SegmentDuration(in.Grid)))
}

// TestAClosedProgrammeIsAStaticMPD: three positions, every one of [From, To),
// static, with a duration of To − From and a Period at 0 whose templates start
// at From.
func TestAClosedProgrammeIsAStaticMPD(t *testing.T) {
	in := endedProgramme(firstDashSegment+2, firstDashSegment+2)
	for name, render := range renderers {
		body := mustRenderWith(t, render, in)
		testgolden.Assert(t, name, []byte(body))

		document := parseMPD(t, body)
		if document.GetType() != mpd.STATIC_TYPE {
			t.Errorf("%s: an ended programme is %s, want static:\n%s", name, document.GetType(), body)
		}
		if got := document.MediaPresentationDuration; got == nil || time.Duration(*got) != 6*time.Second {
			t.Errorf("%s: mediaPresentationDuration = %v, want To − From, PT6S", name, got)
		}
		if document.MinimumUpdatePeriod != nil || document.TimeShiftBufferDepth != nil ||
			document.SuggestedPresentationDelay != nil || len(document.UTCTimings) != 0 {
			t.Errorf("%s: a static MPD carries a dynamic one's fields:\n%s", name, body)
		}
		assertRebasedTo(t, name, document, renderEpoch, firstDashSegment)

		// RebaseToZero adds nothing: a programme is rebased either way.
		rebased := in
		rebased.Window.RebaseToZero = true
		if again := mustRenderWith(t, render, rebased); again != body {
			t.Errorf("%s: RebaseToZero changed a programme's MPD:\n%s\n---\n%s", name, body, again)
		}
	}
	if got, want := len(listedTimes(t, mustRenderTimeline(t, in), "v720")), 3; got != want {
		t.Errorf("the closed timeline lists %d of v720's positions, want every one of [From, To), %d", got, want)
	}
}

// TestAProgrammeStillAiringIsADynamicMPDFromItsStart: To after the view
// instant is start-over, a dynamic MPD rebased to From and seekable back to it:
// its depth is now − the start of From's position (From itself, on the grid
// here), not To − From (decisions, user 2026-10-30 and D-2549-1 2026-12-05).
func TestAProgrammeStillAiringIsADynamicMPDFromItsStart(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	in.Window = api.Window{From: renderEpoch, To: renderEpoch.Add(time.Hour)}
	for name, render := range renderers {
		document := parseMPD(t, mustRenderWith(t, render, in))
		if document.GetType() != mpd.DYNAMIC_TYPE || document.MediaPresentationDuration != nil {
			t.Errorf("%s: an airing programme is %s, want dynamic with no duration", name, document.GetType())
		}
		if got := document.TimeShiftBufferDepth; got == nil || time.Duration(*got) != 6*time.Second {
			t.Errorf("%s: timeShiftBufferDepth = %v, want now − the start of From's position, PT6S", name, got)
		}
		assertRebasedTo(t, name, document, renderEpoch, firstDashSegment)
	}
}

// TestAnAiringProgrammesWindowReachesTheSegmentHoldingFrom: on a grid whose d is
// not a whole second (#2549's 3.2 s), From falls inside a position, and the
// document lists that whole position from its start, its first S@t and the
// PTO. A client takes the window's back edge as now − timeShiftBufferDepth
// (dash.js clamps a start of 0 up to it), so the depth counts from that start,
// not from From (D-2549-1, user 2026-12-05): counted from From, the first
// listed position starts before the window and is never fetched.
func TestAnAiringProgrammesWindowReachesTheSegmentHoldingFrom(t *testing.T) {
	grid := api.GridConfig{
		SegmentDuration:   768000,
		Timescale:         240000,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: time.Unix(0, 0).UTC(),
	}
	from := renderEpoch.Add(time.Minute)
	start := timing.InstantOfSegment(grid, timing.SegmentAt(grid, from))
	if !start.Before(from) {
		t.Fatalf("the fixture's From %s is on the 3.2 s grid; it needs one inside a position", from)
	}
	now := from.Add(10 * time.Second)

	in := input(now)
	in.Grid = grid
	opened := in.Events[0].(api.ConfigurationOpened)
	opened.Grid = grid
	in.Events[0] = opened
	in.Window = api.Window{From: from, To: from.Add(time.Hour)}
	for name, render := range renderers {
		document := parseMPD(t, mustRenderWith(t, render, in))
		got := document.TimeShiftBufferDepth
		if got == nil {
			t.Fatalf("%s: an airing programme states no timeShiftBufferDepth", name)
		}
		if edge := now.Add(-time.Duration(*got)); !edge.Equal(start) {
			t.Errorf("%s: timeShiftBufferDepth = %v puts the window's back edge at %s, want the start of From's position %s (From %s)",
				name, time.Duration(*got), edge.Format(time.StampMilli), start.Format(time.StampMilli), from.Format(time.StampMilli))
		}
	}
}

// TestAProgrammeTurnsStaticWithoutMovingItsPeriods: the start-over document and
// the static one it turns into at the same URL agree on MPD@id,
// availabilityStartTime and every Period's id, @start and addressing, so the
// change is a legal update (ISO/IEC 23009-1 §5.4; a Period's @start may not
// move, internal/timing/projection.go), with or without a Configuration taking
// over between the two.
func TestAProgrammeTurnsStaticWithoutMovingItsPeriods(t *testing.T) {
	ended := endedProgramme(firstDashSegment+2, firstDashSegment+2)
	airing := ended
	airing.NowMS = renderEpoch.Add(4 * time.Second).UnixMilli()

	handoverAt := reconfigureEpoch.Add(30 * time.Second)
	programme := api.Window{From: handoverAt.Add(-8 * time.Second), To: handoverAt.Add(-2 * time.Second)}
	before, after := reconfigured(handoverAt.Add(-5*time.Second)), reconfigured(handoverAt.Add(20*time.Second))
	before.Window, after.Window = programme, programme
	before.PackagedThrough = map[api.TrackID]int64{"v720": reconfigureHandover - 4, "a-main": reconfigureHandover - 4}
	after.PackagedThrough = map[api.TrackID]int64{"v720": reconfigureHandover + 9, "a-main": reconfigureHandover + 9}

	for _, c := range []struct {
		name          string
		before, after api.ManifestInput
	}{
		{"one Configuration", airing, ended},
		{"a Configuration taking over after To", before, after},
	} {
		for name, render := range renderers {
			before := parseMPD(t, mustRenderWith(t, render, c.before))
			after := parseMPD(t, mustRenderWith(t, render, c.after))
			if before.GetType() != mpd.DYNAMIC_TYPE || after.GetType() != mpd.STATIC_TYPE {
				t.Fatalf("%s, %s: the fixture renders %s then %s, want dynamic then static",
					c.name, name, before.GetType(), after.GetType())
			}
			if before.Id != after.Id {
				t.Errorf("%s, %s: MPD@id moved from %s to %s", c.name, name, before.Id, after.Id)
			}
			if before.AvailabilityStartTime != after.AvailabilityStartTime {
				t.Errorf("%s, %s: availabilityStartTime moved from %s to %s", c.name, name,
					before.AvailabilityStartTime, after.AvailabilityStartTime)
			}
			if got, want := periodAddressing(after), periodAddressing(before); !slices.Equal(got, want) {
				t.Errorf("%s, %s: the Periods moved when the programme closed:\n%v\nwant\n%v", c.name, name, got, want)
			}
		}
	}
}

// TestAnEndedProgrammeClosesOnlyOnceItsLastPositionIsAccountedFor: a static
// MPD is never re-fetched, so one served in the packaging lag after To would
// stay short (SegmentTimeline) or name positions not yet written ($Number$). It
// stays the start-over dynamic one, with no end, until every track's last
// position below To is packaged or ruled missing (lead decision 2026-11-02),
// and both documents agree. When each then states the end and turns static is
// TestAProgrammeListsItsLastPositionDynamicBeforeTurningStatic's.
func TestAnEndedProgrammeClosesOnlyOnceItsLastPositionIsAccountedFor(t *testing.T) {
	last := firstDashSegment + 2
	missing := endedProgramme(last-1, last)
	missing.Events = append(missing.Events,
		api.SegmentsMissing{ConfigID: 7, Track: "v720", From: last, To: last + 1, Detected: renderEpoch.Add(10 * time.Second)},
		api.SegmentsMissing{ConfigID: 7, Track: "v720", From: last, To: last + 1, Detected: renderEpoch.Add(11 * time.Second)},
	)
	// To is the first instant the programme does not cover, so it has ended at To.
	atTo := endedProgramme(0, 0)
	atTo.NowMS, atTo.PackagedThrough = atTo.Window.To.UnixMilli(), nil
	for _, c := range []struct {
		name  string
		in    api.ManifestInput
		ended bool
	}{
		{"no track packaged through To", endedProgramme(last-1, last-1), false},
		{"one track short of To", endedProgramme(last-1, last), false},
		{"every track packaged through To", endedProgramme(last, last), true},
		{"the short track's last position ruled missing", missing, true},
		{"viewed at To, nothing claimed", atTo, true},
	} {
		for name, render := range renderers {
			body := mustRenderWith(t, render, c.in)
			if got, want := parseMPD(t, body).MediaPresentationDuration != nil, c.ended && endStated(name, c.in); got != want {
				t.Errorf("%s, %s: ended = %v, want %v:\n%s", c.name, name, got, want, body)
			}
		}
	}
	if got := listedTimes(t, mustRenderTimeline(t, missing), "v720"); len(got) != 2 {
		t.Errorf("the ruled-missing position is listed: v720 lists %d positions, want 2", len(got))
	}
}

// TestAProgrammeListsItsLastPositionDynamicBeforeTurningStatic: the first
// document to list the last position, which completes at To, stays dynamic
// until To + 2·d: the longest @minimumUpdatePeriod either document states, d,
// plus d to ask for that position (lead decision 2026-11-02, #1525). In that
// span timeline.mpd signals the end (DASH-IF IOP 4.3 §4.6.4) and manifest.mpd
// does not: dash.js 5.2.1 ends a $Number$ stream early on the first update
// stating it while a last position is still in flight (decision, user,
// 2026-11-03, #1587).
func TestAProgrammeListsItsLastPositionDynamicBeforeTurningStatic(t *testing.T) {
	last := firstDashSegment + 2
	at := func(after time.Duration) api.ManifestInput {
		in := endedProgramme(last, last)
		in.NowMS = in.Window.To.Add(after).UnixMilli()
		return in
	}
	for _, c := range []struct {
		name   string
		in     api.ManifestInput
		static bool
	}{
		{"just after To", at(70 * time.Millisecond), false},
		{"just before To + 2·d", at(4*time.Second - time.Millisecond), false},
		{"at To + 2·d", at(4 * time.Second), true},
	} {
		for name, render := range renderers {
			body := mustRenderWith(t, render, c.in)
			document := parseMPD(t, body)
			if got := document.GetType() == mpd.STATIC_TYPE; got != c.static {
				t.Errorf("%s, %s: static = %v, want %v:\n%s", c.name, name, got, c.static, body)
			}
			got := document.MediaPresentationDuration
			if want := c.static || name == "timeline.mpd"; want && (got == nil || time.Duration(*got) != 6*time.Second) {
				t.Errorf("%s, %s: mediaPresentationDuration = %v, want the end signalled, PT6S", c.name, name, got)
			} else if !want && got != nil {
				t.Errorf("%s, %s: mediaPresentationDuration = %v, want none until static (#1587)", c.name, name, got)
			}
			if !c.static && document.MinimumUpdatePeriod == nil {
				t.Errorf("%s, %s: a dynamic document that ends states no @minimumUpdatePeriod, so it is never refreshed into the static one", c.name, name)
			}
		}
		if got := listedTimes(t, mustRenderTimeline(t, c.in), "v720"); len(got) != 3 {
			t.Errorf("%s: v720 lists %d positions, want every one of [From, To), 3", c.name, len(got))
		}
	}
}

// TestAProgrammeOffTheGridEndsOnThePositionHoldingTo (decision, user,
// 2026-11-02, #1577): with To off the grid the position holding it is the
// programme's last, listed for what it presents, To less its start; with From
// off the grid too, the document starts at the position holding From. Both
// MPDs state To less the start of From's position, the length the HLS playlist
// lists, close once that last position is complete and packaged (timeline.mpd
// then signals the end; manifest.mpd states it once static, #1587), and turn
// static at To + 2·d.
func TestAProgrammeOffTheGridEndsOnThePositionHoldingTo(t *testing.T) {
	last := firstDashSegment + 2
	at := func(through int64, view time.Duration) api.ManifestInput {
		in := endedProgramme(through, through)
		in.Window = api.Window{From: renderEpoch.Add(time.Second), To: renderEpoch.Add(5 * time.Second)}
		in.NowMS = renderEpoch.Add(view).UnixMilli()
		return in
	}
	const length = 5 * time.Second
	for _, c := range []struct {
		name          string
		in            api.ManifestInput
		ended, static bool
	}{
		{"its last position not yet packaged", at(last-1, 7*time.Second), false, false},
		{"its last position not yet complete", at(last, 5500*time.Millisecond), false, false},
		{"its last position complete", at(last, 6070*time.Millisecond), true, false},
		{"just before To + 2·d", at(last, 9*time.Second-time.Millisecond), true, false},
		{"at To + 2·d", at(last, 9*time.Second), true, true},
	} {
		for name, render := range renderers {
			body := mustRenderWith(t, render, c.in)
			document := parseMPD(t, body)
			duration := document.MediaPresentationDuration
			if got, want := duration != nil, c.ended && endStated(name, c.in); got != want {
				t.Errorf("%s, %s: ended = %v, want %v:\n%s", c.name, name, got, want, body)
			}
			if duration != nil && time.Duration(*duration) != length {
				t.Errorf("%s, %s: mediaPresentationDuration = %v, want To less the start of From's position, %v",
					c.name, name, duration, length)
			}
			if got := document.GetType() == mpd.STATIC_TYPE; got != c.static {
				t.Errorf("%s, %s: static = %v, want %v", c.name, name, got, c.static)
			}
			assertRebasedTo(t, name, document, renderEpoch, firstDashSegment)
		}
		if !c.ended {
			continue
		}
		timeline := mustRenderTimeline(t, c.in)
		for _, track := range []string{"v720", "a-main"} {
			if got := listedTimes(t, timeline, track); len(got) != 3 {
				t.Errorf("%s: %s lists %d positions, want From's position to To's, 3", c.name, track, len(got))
			}
			if got := listedLength(t, timeline, track); got != length {
				t.Errorf("%s: %s's SegmentTimeline sums to %v, want %v, the last S ending at To", c.name, track, got, length)
			}
		}
	}
}

// TestAnOffGridProgrammeIsAGolden: an off-grid programme's documents, From +1 s
// and To +5 s, so the DASH-IF evidence covers the split, shortened last S and a
// @mediaPresentationDuration counted from From's position (#1577): the dynamic
// one once its last position is complete (timeline.mpd signalling the end,
// manifest.mpd not, #1587), and the static one from To + 2·d.
func TestAnOffGridProgrammeIsAGolden(t *testing.T) {
	for state, view := range map[string]time.Duration{"ended": 6070 * time.Millisecond, "static": 9 * time.Second} {
		t.Run(state, func(t *testing.T) {
			in := endedProgramme(firstDashSegment+2, firstDashSegment+2)
			in.Window = api.Window{From: renderEpoch.Add(time.Second), To: renderEpoch.Add(5 * time.Second)}
			in.NowMS = renderEpoch.Add(view).UnixMilli()
			for name, render := range renderers {
				testgolden.Assert(t, name, []byte(mustRenderWith(t, render, in)))
			}
		})
	}
}

// TestAProgrammeJustAfterToIsAGolden: the document a player is served in [To,
// To + 2·d) (#1532, #1565): dynamic, @minimumUpdatePeriod kept (option A), the
// end signalled by @mediaPresentationDuration on timeline.mpd and not on
// manifest.mpd (#1587).
func TestAProgrammeJustAfterToIsAGolden(t *testing.T) {
	in := endedProgramme(firstDashSegment+2, firstDashSegment+2)
	in.NowMS = in.Window.To.Add(70 * time.Millisecond).UnixMilli()
	for name, render := range renderers {
		testgolden.Assert(t, name, []byte(mustRenderWith(t, render, in)))
	}
}

// TestAProgrammeAcrossAReconfigurationClosesOnTheConfigurationThatEndsIt: one
// Period per Configuration, each rebased to the programme's start (decision,
// user 2026-10-30), and the Configuration that takes over inside the programme
// is the one whose packaging closes it.
func TestAProgrammeAcrossAReconfigurationClosesOnTheConfigurationThatEndsIt(t *testing.T) {
	handoverAt := reconfigureEpoch.Add(30 * time.Second)
	in := reconfigured(handoverAt.Add(20 * time.Second))
	in.Window = api.Window{From: handoverAt.Add(-4 * time.Second), To: handoverAt.Add(4 * time.Second)}

	for name, render := range renderers {
		in.PackagedThrough = map[api.TrackID]int64{"v720": reconfigureHandover - 1, "a-main": reconfigureHandover - 1}
		if document := parseMPD(t, mustRenderWith(t, render, in)); document.GetType() != mpd.DYNAMIC_TYPE {
			t.Errorf("%s: a programme whose second Configuration has nothing packaged is %s, want dynamic",
				name, document.GetType())
		}

		in.PackagedThrough = map[api.TrackID]int64{"v720": reconfigureHandover + 1, "a-main": reconfigureHandover + 1}
		document := parseMPD(t, mustRenderWith(t, render, in))
		if document.GetType() != mpd.STATIC_TYPE || len(document.Periods) != 2 {
			t.Fatalf("%s: a programme across a handover, wholly packaged, is %s with %d Periods, want static with 2",
				name, document.GetType(), len(document.Periods))
		}
		assertRebasedTo(t, name, document, in.Window.From, reconfigureHandover-2)
		if got := document.Periods[1]; got.Id != "cfg-2" || time.Duration(*got.Start) != 4*time.Second {
			t.Errorf("%s: the second Period is %s at %v, want cfg-2 at PT4S", name, got.Id, got.Start)
		}
	}
}

// TestAConfigurationTakingOverAtToIsNotTheProgrammes: the after-To filter is
// the renderer's own (lead decision 2026-11-02), so a Configuration in force at
// the view instant that took over at To leaves no Period in the programme, and
// the retired one, complete to its handover, closes it.
func TestAConfigurationTakingOverAtToIsNotTheProgrammes(t *testing.T) {
	handoverAt := reconfigureEpoch.Add(30 * time.Second)
	in := reconfigured(handoverAt.Add(20 * time.Second))
	in.Window = api.Window{From: handoverAt.Add(-4 * time.Second), To: handoverAt}
	in.PackagedThrough = map[api.TrackID]int64{"v720": reconfigureHandover + 9, "a-main": reconfigureHandover + 9}

	for name, render := range renderers {
		document := parseMPD(t, mustRenderWith(t, render, in))
		if document.GetType() != mpd.STATIC_TYPE || len(document.Periods) != 1 || document.Periods[0].Id != "cfg-1" {
			t.Errorf("%s: want one static Period, cfg-1; got %s with %v", name, document.GetType(), periodAddressing(document))
		}
	}
}

// TestAProgrammeEndingAtAHandoverClosesOnlyOnceTheConfigurationInForceHasPackaged:
// a programme whose To is at a handover ends on a retired Period, whose run is
// the log's prediction, and the watermark is the Configuration in force's on its
// own grid. It ends only once that watermark reaches the handover (lead
// decision 2026-11-02, #1502), on the same d or after a change of d. At d = 4 s
// To is off the new grid, whose first position, from 28 s, holds it and is the
// programme's last (#1577), so it ends once that position is complete, at 32 s.
func TestAProgrammeEndingAtAHandoverClosesOnlyOnceTheConfigurationInForceHasPackaged(t *testing.T) {
	handoverAt := reconfigureEpoch.Add(30 * time.Second)
	programme := api.Window{From: handoverAt.Add(-6 * time.Second), To: handoverAt}
	sameD := reconfigured(handoverAt.Add(time.Second))
	newD := regridded(handoverAt.Add(3*time.Second), 4*time.Second, handoverAt)
	sameD.Window, newD.Window = programme, programme
	handover := timing.SegmentAt(newD.Grid, handoverAt)

	for _, c := range []struct {
		name    string
		in      api.ManifestInput
		through int64
		ended   bool
	}{
		{"same d, cfg-1's last position not yet packaged", sameD, reconfigureHandover - 2, false},
		{"same d, cfg-2 packaging its first position", sameD, reconfigureHandover, true},
		{"d = 4 s after To, cfg-2 not yet at its first position", newD, handover - 1, false},
		{"d = 4 s after To, cfg-2 packaging its first position", newD, handover, true},
	} {
		c.in.PackagedThrough = map[api.TrackID]int64{"v720": c.through, "a-main": c.through}
		for name, render := range renderers {
			body := mustRenderWith(t, render, c.in)
			if got, want := parseMPD(t, body).MediaPresentationDuration != nil, c.ended && endStated(name, c.in); got != want {
				t.Errorf("%s, %s: ended = %v, want %v:\n%s", c.name, name, got, want, body)
			}
		}
	}
}

// TestAProgrammesRetiredPeriodNamesOnlyTheProgrammesLadder: a programme's
// ladder is the renditions every Configuration overlapping it carries (decision,
// user 2026-11-02, #1503), which internal/output hands over as in.Inits; a
// retired Period renders its own row, so it is narrowed to that ladder too.
func TestAProgrammesRetiredPeriodNamesOnlyTheProgrammesLadder(t *testing.T) {
	handoverAt := reconfigureEpoch.Add(30 * time.Second)
	in := reconfigured(handoverAt.Add(20 * time.Second))
	in.Window = api.Window{From: handoverAt.Add(-4 * time.Second), To: handoverAt.Add(4 * time.Second)}
	delete(in.Inits, "a-main")

	for name, render := range renderers {
		document := parseMPD(t, mustRenderWith(t, render, in))
		for _, line := range periodAddressing(document) {
			if strings.Contains(line, "a-main") {
				t.Errorf("%s: a rendition outside the programme's ladder is named: %s", name, line)
			}
		}
		if len(document.Periods) != 2 {
			t.Errorf("%s: %d Periods, want both Configurations'", name, len(document.Periods))
		}
	}
}

// TestAProgrammesDocumentCarriesNoThumbnails: thumbnails are skipped for a
// programme view (epic #1500), as the HLS ladder names no image stream (#1501).
func TestAProgrammesDocumentCarriesNoThumbnails(t *testing.T) {
	in := withThumbnails(renderEpoch.Add(2 * time.Minute))
	for name, render := range renderers {
		if len(sheetRepresentations(t, mustRenderWith(t, render, in))) == 0 {
			t.Fatalf("%s: the live fixture carries no thumbnails, so this test proves nothing", name)
		}
	}
	in.Window = api.Window{From: renderEpoch, To: renderEpoch.Add(time.Minute)}
	for name, render := range renderers {
		if got := sheetRepresentations(t, mustRenderWith(t, render, in)); len(got) != 0 {
			t.Errorf("%s: a programme's document carries thumbnails in %v", name, got)
		}
	}
}

// endedProgramme is input's two tracks over [renderEpoch, +6s), three
// positions, viewed at +20s with v720 packaged through video and a-main
// through audio.
func endedProgramme(video, audio int64) api.ManifestInput {
	in := input(renderEpoch.Add(20 * time.Second))
	in.Window = api.Window{From: renderEpoch, To: renderEpoch.Add(6 * time.Second)}
	in.PackagedThrough = map[api.TrackID]int64{"v720": video, "a-main": audio}
	return in
}

// assertRebasedTo fails unless document counts from from: availabilityStartTime
// at it, the first Period at 0, and every template of that Period addressing
// from position on, @presentationTimeOffset included.
func assertRebasedTo(t *testing.T, name string, document *mpd.MPD, from time.Time, position int64) {
	t.Helper()
	if got, want := string(document.AvailabilityStartTime), instant(from); got != want {
		t.Errorf("%s: availabilityStartTime = %s, want From, %s", name, got, want)
	}
	first := document.Periods[0]
	if first.Start == nil || *first.Start != 0 {
		t.Errorf("%s: the first Period starts at %v, want 0", name, first.Start)
	}
	for _, set := range first.AdaptationSets {
		for _, representation := range set.Representations {
			template := representation.SegmentTemplate
			timescale := uint64(*template.Timescale)
			if got, want := template.PresentationTimeOffset, uint64(position)*2*timescale; got == nil || *got != want {
				t.Errorf("%s: %s's presentationTimeOffset = %v, want From's position's, %d", name, representation.Id, got, want)
			}
			if template.StartNumber != nil && *template.StartNumber != uint32(position) {
				t.Errorf("%s: %s's startNumber = %d, want From's position, %d", name, representation.Id, *template.StartNumber, position)
			}
		}
	}
}

// periodAddressing is each Period's id, @start and every template's
// @startNumber and @presentationTimeOffset, as one line per Period.
func periodAddressing(document *mpd.MPD) []string {
	var out []string
	for _, period := range document.Periods {
		line := period.Id + " " + period.Start.String()
		for _, set := range period.AdaptationSets {
			for _, representation := range set.Representations {
				template := representation.SegmentTemplate
				line += " " + representation.Id
				if template.StartNumber != nil {
					line += " n" + decimalDash(int64(*template.StartNumber))
				}
				if template.PresentationTimeOffset != nil {
					line += " o" + decimalDash(int64(*template.PresentationTimeOffset))
				}
			}
		}
		out = append(out, line)
	}
	return out
}

// listedTimes is every S@t a track's SegmentTimeline lists, across Periods.
func listedTimes(t *testing.T, body string, track string) []uint64 {
	t.Helper()
	var out []uint64
	for _, period := range parseMPD(t, body).Periods {
		for _, set := range period.AdaptationSets {
			for _, representation := range set.Representations {
				if representation.Id != track {
					continue
				}
				for _, s := range representation.SegmentTemplate.SegmentTimeline.S {
					for i := 0; i <= s.R; i++ {
						out = append(out, *s.T+uint64(i)*s.D)
					}
				}
			}
		}
	}
	return out
}

// listedLength is the sum of every S@d a track's SegmentTimeline lists, across
// Periods.
func listedLength(t *testing.T, body string, track string) time.Duration {
	t.Helper()
	var out time.Duration
	for _, period := range parseMPD(t, body).Periods {
		for _, set := range period.AdaptationSets {
			for _, representation := range set.Representations {
				if representation.Id != track {
					continue
				}
				template := representation.SegmentTemplate
				for _, s := range template.SegmentTimeline.S {
					out += time.Duration(s.D*uint64(s.R+1)) * time.Second / time.Duration(*template.Timescale)
				}
			}
		}
	}
	return out
}

func parseMPD(t *testing.T, body string) *mpd.MPD {
	t.Helper()
	document, err := mpd.ReadFromString(body)
	if err != nil {
		t.Fatalf("parsing the MPD: %v\n%s", err, body)
	}
	return document
}

func mustRenderWith(t *testing.T, render func(api.ManifestInput) ([]byte, string, error), in api.ManifestInput) string {
	t.Helper()
	body, _, err := render(in)
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}
	return string(body)
}
