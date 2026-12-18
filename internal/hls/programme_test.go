package hls

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A programme is a window with both bounds set (ARC-4's trim-to-programme). Its
// media playlist is an EVENT playlist listing from From, the start-over one,
// and closes by appending EXT-X-ENDLIST once To has passed and its last
// position below To is accounted for: RFC 8216 §6.2.1 lets a server add
// ENDLIST between reloads and no other tag, so it is never retyped VOD
// (decision, user 2026-11-02, #1501).

// TestAClosedProgrammeIsAnEventPlaylistWithEndlist: three positions, every one
// of [From, To), an EVENT playlist closed by EXT-X-ENDLIST and never retyped
// VOD, with the program date-time kept.
func TestAClosedProgrammeIsAnEventPlaylistWithEndlist(t *testing.T) {
	in := endedProgramme(firstSegment + 9)
	body := mustRender(t, in)

	testgolden.Assert(t, "v720.m3u8", []byte(body))
	for _, want := range []string{"#EXT-X-PLAYLIST-TYPE:EVENT\n", "#EXT-X-ENDLIST\n", "#EXT-X-PROGRAM-DATE-TIME:"} {
		if !strings.Contains(body, want) {
			t.Errorf("an ended programme's playlist does not carry %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "VOD") {
		t.Errorf("an ended programme's playlist is retyped VOD, which §6.2.1 does not allow:\n%s", body)
	}
	if got, want := len(listedURIs(body)), 3; got != want {
		t.Errorf("an ended programme lists %d positions, want every one of [From, To), %d:\n%s", got, want, body)
	}

	// RebaseToZero is no operation on HLS (decision, user 2026-10-30).
	in.Window.RebaseToZero = true
	if rebased := mustRender(t, in); rebased != body {
		t.Errorf("RebaseToZero changed the HLS playlist:\n%s\n---\n%s", body, rebased)
	}
}

// TestAProgrammeOffTheGridEndsOnThePositionHoldingTo (decision, user,
// 2026-11-02, #1577): with To off the grid the position holding it is the
// programme's last, listed for what it presents, To less its start; with From
// off the grid too, the playlist starts at the position holding From. So it
// lists To less the start of From's position, the length both DASH documents
// state, and closes only once that last position is complete and packaged.
func TestAProgrammeOffTheGridEndsOnThePositionHoldingTo(t *testing.T) {
	at := func(through int64, view time.Time) api.ManifestInput {
		in := endedProgramme(through)
		in.Window = api.Window{From: renderEpoch.Add(time.Second), To: renderEpoch.Add(5 * time.Second)}
		in.NowMS = view.UnixMilli()
		return in
	}
	last := firstSegment + 2
	body := mustRender(t, at(last, viewInstant10s))
	if !strings.Contains(body, "#EXT-X-ENDLIST\n") {
		t.Fatalf("an ended off-grid programme, wholly packaged, is not closed:\n%s", body)
	}
	if got, want := listedURIs(body), []string{
		"../7/v720/" + decimal(int(firstSegment)) + ".m4s",
		"../7/v720/" + decimal(int(firstSegment)+1) + ".m4s",
		"../7/v720/" + decimal(int(last)) + ".m4s",
	}; !slices.Equal(got, want) {
		t.Errorf("an off-grid programme lists %v, want From's position to To's, %v:\n%s", got, want, body)
	}
	if got, want := extinfBefore(body, "../7/v720/"+decimal(int(last))+".m4s"), "#EXTINF:1.000,"; got != want {
		t.Errorf("the position holding To is listed under %q, want To less its start, %q:\n%s", got, want, body)
	}
	if got, want := extinfBefore(body, "../7/v720/"+decimal(int(firstSegment))+".m4s"), "#EXTINF:2.000,"; got != want {
		t.Errorf("the position holding From is listed under %q, want it whole, %q:\n%s", got, want, body)
	}

	for name, in := range map[string]api.ManifestInput{
		"its last position not yet packaged": at(last-1, viewInstant10s),
		"its last position not yet complete": at(last, renderEpoch.Add(5500*time.Millisecond)),
	} {
		if body := mustRender(t, in); strings.Contains(body, "#EXT-X-ENDLIST") {
			t.Errorf("%s, an off-grid programme is closed:\n%s", name, body)
		}
	}
}

// TestAProgrammeStillAiringIsALivePlaylistFromItsStart: To after the view
// instant is start-over, an EVENT playlist numbered from From with no ENDLIST.
func TestAProgrammeStillAiringIsALivePlaylistFromItsStart(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	in.Window = api.Window{From: renderEpoch, To: renderEpoch.Add(time.Hour)}
	body := mustRender(t, in)

	assertStartOver(t, body)
	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)) + "\n"; !strings.Contains(body, want) {
		t.Errorf("an airing programme's playlist does not start at From (%q):\n%s", want, body)
	}
}

// TestAnEndedProgrammeClosesOnlyOnceItsLastPositionIsAccountedFor: a playlist
// carrying EXT-X-ENDLIST is not reloaded, so one closed in the packaging lag
// after To would stay a segment short. It stays open until the last position
// below To is packaged or ruled missing (lead decision 2026-11-02).
func TestAnEndedProgrammeClosesOnlyOnceItsLastPositionIsAccountedFor(t *testing.T) {
	last := firstSegment + 2

	assertStartOver(t, mustRender(t, endedProgramme(last-1)))

	packaged := mustRender(t, endedProgramme(last))
	if !strings.Contains(packaged, "#EXT-X-ENDLIST\n") {
		t.Errorf("a programme whose last position is packaged is not closed:\n%s", packaged)
	}

	// To ≤ NowMS: viewed at To itself, a wholly packaged programme is closed.
	atTo := endedProgramme(last)
	atTo.NowMS = atTo.Window.To.UnixMilli()
	if body := mustRender(t, atTo); !strings.Contains(body, "#EXT-X-ENDLIST\n") {
		t.Errorf("a programme viewed at its To, wholly packaged, is not closed:\n%s", body)
	}

	missing := endedProgramme(last - 1)
	missing.Events = append(missing.Events,
		api.SegmentsMissing{ConfigID: 7, Track: "v720", From: last, To: last + 1, Detected: viewInstant10s},
		api.SegmentsMissing{ConfigID: 7, Track: "v720", From: last, To: last + 1, Detected: viewInstant10s},
	)
	ruled := mustRender(t, missing)
	if !strings.Contains(ruled, "#EXT-X-ENDLIST\n") || !strings.Contains(ruled, "#EXT-X-GAP\n") {
		t.Errorf("a programme whose last position is ruled missing is not closed with that gap:\n%s", ruled)
	}
}

// TestAProgrammeAcrossAReconfigurationClosesOnTheConfigurationThatEndsIt: the
// Configuration that takes over inside the programme is the one whose
// packaging closes it, and the retired one, complete as it is, does not.
func TestAProgrammeAcrossAReconfigurationClosesOnTheConfigurationThatEndsIt(t *testing.T) {
	in := reconfiguredTrack(hlsHandoverAt.Add(20 * time.Second))
	in.Window = api.Window{From: hlsHandoverAt.Add(-4 * time.Second), To: hlsHandoverAt.Add(4 * time.Second)}

	in.PackagedThrough = map[api.TrackID]int64{"v720": hlsHandover - 1}
	assertStartOver(t, mustRender(t, in))

	in.PackagedThrough = map[api.TrackID]int64{"v720": hlsHandover + 1}
	if body := mustRender(t, in); !strings.Contains(body, "#EXT-X-ENDLIST\n") || len(listedURIs(body)) != 4 {
		t.Errorf("a programme across a handover, wholly packaged, is not closed over its four positions:\n%s", body)
	}
}

// TestAProgrammeEndingOnARetiredConfigurationClosesOnceTheHandoverIsPackaged
// (lead decision 2026-11-02 on #1502, which binds HLS; review-1520-r3 B2): the
// retired run is listed to its bound with no watermark of its own, so it
// counts as packaged only once the in-force watermark is at or past the
// in-force handover. A watermark nobody claims keeps its "not claiming" meaning.
func TestAProgrammeEndingOnARetiredConfigurationClosesOnceTheHandoverIsPackaged(t *testing.T) {
	in := reconfiguredTrack(hlsHandoverAt.Add(time.Second))
	in.Window = api.Window{From: hlsHandoverAt.Add(-8 * time.Second), To: hlsHandoverAt}

	in.PackagedThrough = map[api.TrackID]int64{"v720": hlsHandover - 3}
	assertStartOver(t, mustRender(t, in))

	for _, through := range []map[api.TrackID]int64{{"v720": hlsHandover}, nil} {
		in.PackagedThrough = through
		if body := mustRender(t, in); !strings.Contains(body, "#EXT-X-ENDLIST\n") || len(listedURIs(body)) != 4 {
			t.Errorf("packaged through %v, the programme is not closed over cfg-1's four positions:\n%s", through, body)
		}
	}
}

// TestAFinishedProgrammeOutlivesALaterSegmentDurationChange: the #533 one-grid
// rule is judged over the Configurations that overlap [From, To) alone, so a
// programme wholly under cfg-1 (d = 2 s) is still listed after cfg-2 takes
// over on another d, numbered, targeted and counted on cfg-1's grid (decision,
// user 2026-11-02, #1501).
func TestAFinishedProgrammeOutlivesALaterSegmentDurationChange(t *testing.T) {
	for _, d2 := range []time.Duration{4 * time.Second, time.Second} {
		t.Run(d2.String(), func(t *testing.T) {
			in := regriddedTrack(hlsHandoverAt.Add(20*time.Second), d2, hlsHandoverAt)
			in.Window = api.Window{From: hlsHandoverAt.Add(-8 * time.Second), To: hlsHandoverAt.Add(-2 * time.Second)}
			body, _, err := renderMedia(in)
			if err != nil {
				t.Fatalf("a finished programme is not rendered after a later d change: %v", err)
			}

			want := []string{}
			for seg := int64(hlsHandover - 4); seg < hlsHandover-1; seg++ {
				want = append(want, "../1/v720/"+decimal(int(seg))+".m4s")
			}
			if got := listedURIs(string(body)); strings.Join(got, " ") != strings.Join(want, " ") {
				t.Errorf("the programme lists %v, want %v:\n%s", got, want, body)
			}
			for _, tag := range []string{"#EXT-X-TARGETDURATION:2\n", "#EXT-X-ENDLIST\n"} {
				if !strings.Contains(string(body), tag) {
					t.Errorf("the programme does not carry %q:\n%s", tag, body)
				}
			}
			if strings.Contains(string(body), "DISCONTINUITY") {
				t.Errorf("the programme counts a boundary after its To:\n%s", body)
			}
		})
	}
}

// TestAProgrammeAcrossASegmentDurationChangeKeepsBothGrids (decision, user
// 2026-11-02, #1501): an EVENT playlist never drops its head, so #533's
// one-grid rule is the live window's alone. A programme over a d change lists
// cfg-1's positions and then cfg-2's, with EXT-X-DISCONTINUITY at the handover
// and the media sequence counting on through it, a target duration of the
// largest d listed, and the handover dated, since the two grids need not meet
// at one instant.
func TestAProgrammeAcrossASegmentDurationChangeKeepsBothGrids(t *testing.T) {
	for _, d2 := range []time.Duration{6 * time.Second, time.Second} {
		t.Run(d2.String(), func(t *testing.T) {
			in := regriddedTrack(hlsHandoverAt.Add(20*time.Second), d2, hlsHandoverAt)
			in.Window = api.Window{From: hlsHandoverAt.Add(-4 * time.Second), To: hlsHandoverAt.Add(12 * time.Second)}
			body := mustRender(t, in)

			want := []string{"../1/v720/" + decimal(hlsHandover-2) + ".m4s", "../1/v720/" + decimal(hlsHandover-1) + ".m4s"}
			step := int64(d2 / time.Second)
			for p := hlsHandoverAt.Unix() / step; p < in.Window.To.Unix()/step; p++ {
				want = append(want, "../2/v720/"+decimal(int(p))+".m4s")
			}
			if got := listedURIs(body); strings.Join(got, " ") != strings.Join(want, " ") {
				t.Errorf("the programme lists %v, want both grids %v:\n%s", got, want, body)
			}
			target := "#EXT-X-TARGETDURATION:" + decimal(int(max(2, step))) + "\n"
			for _, tag := range []string{target, "#EXT-X-MEDIA-SEQUENCE:" + decimal(hlsHandover-2) + "\n", "#EXT-X-ENDLIST\n",
				"#EXT-X-PROGRAM-DATE-TIME:" + hlsHandoverAt.Format("2006-01-02T15:04:05Z07:00") + "\n"} {
				if !strings.Contains(body, tag) {
					t.Errorf("the programme does not carry %q:\n%s", tag, body)
				}
			}
			boundary := strings.Index(body, "#EXT-X-DISCONTINUITY\n")
			if strings.Count(body, "#EXT-X-DISCONTINUITY\n") != 1 || boundary < strings.Index(body, want[1]) ||
				boundary > strings.Index(body, want[2]) || strings.Contains(body, "DISCONTINUITY-SEQUENCE") {
				t.Errorf("the programme does not state one discontinuity, at the handover:\n%s", body)
			}
		})
	}
}

// TestAnAiringProgrammeKeepsItsHeadAcrossASegmentDurationChange: the head an
// EVENT playlist listed before cfg-2 takes over on a larger d is still listed
// after, numbered from the same position. Its target duration rises once,
// from 2 to 6, which is the user's accepted deviation from RFC 8216 §6.2.1.
func TestAnAiringProgrammeKeepsItsHeadAcrossASegmentDurationChange(t *testing.T) {
	window := api.Window{From: hlsHandoverAt.Add(-8 * time.Second), To: hlsHandoverAt.Add(time.Hour)}
	before := reconfiguredTrack(hlsHandoverAt.Add(-time.Second))
	before.Window = window
	after := regriddedTrack(hlsHandoverAt.Add(12*time.Second), 6*time.Second, hlsHandoverAt)
	after.Window = window

	head := "#EXT-X-MEDIA-SEQUENCE:" + decimal(hlsHandover-4) + "\n"
	for _, c := range []struct {
		name, target string
		in           api.ManifestInput
	}{{"before", "#EXT-X-TARGETDURATION:2\n", before}, {"after", "#EXT-X-TARGETDURATION:6\n", after}} {
		body := mustRender(t, c.in)
		assertStartOver(t, body)
		if !strings.Contains(body, head) || !strings.Contains(body, "../1/v720/"+decimal(hlsHandover-4)+".m4s") ||
			!strings.Contains(body, c.target) {
			t.Errorf("%s the handover, the airing programme does not keep its head (%q) at %q:\n%s",
				c.name, head, c.target, body)
		}
	}
}

// TestAProgrammeNamesEachConfigurationsOwnInit: PR #1521 narrows a
// programme's Inits to the newest overlapping Configuration's. The media
// playlist reads the init of each run from that run's own Configuration, and
// in.Inits names only the track, so the narrowing moves no byte of it.
func TestAProgrammeNamesEachConfigurationsOwnInit(t *testing.T) {
	in := regriddedTrack(hlsHandoverAt.Add(20*time.Second), 6*time.Second, hlsHandoverAt)
	first := in.Events[0].(api.ConfigurationOpened)
	first.Inits = slices.Clone(first.Inits)
	first.Inits[0].Version = 3
	in.Events[0] = first
	in.Window = api.Window{From: hlsHandoverAt.Add(-8 * time.Second), To: hlsHandoverAt.Add(-2 * time.Second)}
	inForce := mustRender(t, in)

	in.Inits = map[api.TrackID]api.InitRef{"v720": first.Inits[0]}
	if narrowed := mustRender(t, in); narrowed != inForce ||
		!strings.Contains(narrowed, `#EXT-X-MAP:URI="../1/v720/init-3.mp4"`) {
		t.Errorf("the programme's playlist depends on in.Inits or names another Configuration's init:\n%s\n---\n%s",
			inForce, narrowed)
	}
}

// TestARenditionAddedAfterAProgrammeIsNotListedInIt: cfg-1 carries a-main
// alone and cfg-2 adds v720 after the programme's To. No Configuration the
// programme overlaps carries v720, so its playlist and the ladder naming it
// are "not yet" (api.ErrNothingListed), never cfg-1's positions under an
// init it never had (review-1520-r2 B1).
func TestARenditionAddedAfterAProgrammeIsNotListedInIt(t *testing.T) {
	in := reconfiguredTrack(hlsHandoverAt.Add(20 * time.Second))
	first := in.Events[0].(api.ConfigurationOpened)
	first.Tracks, first.Inits = []api.TrackID{"a-main"}, first.Inits[1:]
	in.Events[0] = first
	in.Window = api.Window{From: hlsHandoverAt.Add(-8 * time.Second), To: hlsHandoverAt.Add(-2 * time.Second)}

	if body, _, err := renderMedia(in); !errors.Is(err, api.ErrNothingListed) {
		t.Errorf("v720's programme playlist = %v, want api.ErrNothingListed:\n%s", err, body)
	}

	ladder := in
	ladder.Protocol = api.ProtocolHLS
	second := in.Events[3].(api.ConfigurationOpened)
	ladder.Inits = map[api.TrackID]api.InitRef{"v720": second.Inits[0], "a-main": second.Inits[1]}
	if body, _, err := renderMultivariant(ladder); !errors.Is(err, api.ErrNothingListed) {
		t.Errorf("the programme's ladder = %v, want api.ErrNothingListed:\n%s", err, body)
	}
}

// TestAProgrammesLadderIsDescribedOnItsOwnGrid (lead decision 2026-11-02 on
// #1503, review-1520-r3 N5): cfg-2 takes over at 50 fps after a programme
// wholly under cfg-1 at 25 fps. The programme's ladder states FRAME-RATE and
// the nominal BANDWIDTH from cfg-1's grid, the Configuration that describes
// its renditions, while the live ladder keeps the grid in force.
func TestAProgrammesLadderIsDescribedOnItsOwnGrid(t *testing.T) {
	ladderAt := func(rate api.Rational, window api.Window) string {
		in := reconfiguredTrack(hlsHandoverAt.Add(20 * time.Second))
		in.Grid.FrameRate = rate
		second := in.Events[3].(api.ConfigurationOpened)
		second.Grid = in.Grid
		in.Events[3] = second
		first := in.Events[0].(api.ConfigurationOpened)
		video := first.Inits[0]
		video.Bandwidth = 0 // the nominal figure, which d and the frame rate decide
		in.Protocol, in.Window = api.ProtocolHLS, window
		in.Inits = map[api.TrackID]api.InitRef{"v720": video, "a-main": first.Inits[1]}
		return mustRender(t, in)
	}
	programme := api.Window{From: hlsHandoverAt.Add(-8 * time.Second), To: hlsHandoverAt.Add(-2 * time.Second)}

	at50 := ladderAt(api.Rational{Num: 50, Den: 1}, programme)
	if at25 := ladderAt(pal, programme); at50 != at25 || !strings.Contains(at50, "FRAME-RATE=25.000") {
		t.Errorf("the programme's ladder is described on the grid in force, not cfg-1's:\n%s\n---\n%s", at50, at25)
	}
	if live := ladderAt(api.Rational{Num: 50, Den: 1}, api.Window{From: hlsHandoverAt}); !strings.Contains(live, "FRAME-RATE=50.000") {
		t.Errorf("the live ladder is not described on the grid in force:\n%s", live)
	}
}

// TestAProgrammesLadderNamesNoIFrameOrImageStream: the image playlist never
// closes, and both are skipped for a programme view (epic #1500).
func TestAProgrammesLadderNamesNoIFrameOrImageStream(t *testing.T) {
	in := withThumbnails(viewInstant10s)
	live := mustRender(t, in)
	in.Window = api.Window{From: renderEpoch, To: renderEpoch.Add(6 * time.Second)}
	programme := mustRender(t, in)

	for _, tag := range []string{"#EXT-X-I-FRAME-STREAM-INF:", "#EXT-X-IMAGE-STREAM-INF:"} {
		if !strings.Contains(live, tag) {
			t.Fatalf("the live fixture names no %s, so this test proves nothing:\n%s", tag, live)
		}
		if strings.Contains(programme, tag) {
			t.Errorf("a programme's ladder names %s:\n%s", tag, programme)
		}
	}
	if !strings.Contains(programme, "#EXT-X-STREAM-INF:") {
		t.Errorf("a programme's ladder lost its variants:\n%s", programme)
	}
}

// endedProgramme is v720 over [renderEpoch, +6s), three positions, viewed at
// +20s with the track packaged through through.
func endedProgramme(through int64) api.ManifestInput {
	in := oneTrack(renderEpoch.Add(20*time.Second), "v720")
	in.Window = api.Window{From: renderEpoch, To: renderEpoch.Add(6 * time.Second)}
	in.PackagedThrough = map[api.TrackID]int64{"v720": through}
	return in
}

// assertStartOver fails unless body is the open start-over playlist: EVENT
// and no ENDLIST.
func assertStartOver(t *testing.T, body string) {
	t.Helper()
	if strings.Contains(body, "#EXT-X-ENDLIST") || !strings.Contains(body, "#EXT-X-PLAYLIST-TYPE:EVENT\n") {
		t.Errorf("want the open start-over EVENT playlist:\n%s", body)
	}
}
