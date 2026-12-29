package dash

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The SegmentTimeline document shares renderNumber's fixtures (input, ladder) —
// same package, same Configuration — because what differs between the two
// documents is addressing, not packaging, and a test fixture that disagreed
// between them would be testing two channels rather than one.

func TestTheRegistryAnswersForDASHTimeline(t *testing.T) {
	found := false
	for _, protocol := range api.RegisteredProtocols() {
		if protocol == ProtocolTimeline {
			found = true
		}
	}
	if !found {
		t.Errorf("RegisteredProtocols() does not include %s", ProtocolTimeline)
	}
}

// TestASegmentTimelineIsOneRunWithNoGap: every segment this Configuration
// produces shares one constant duration d, so a healthy window is exactly one S
// element with a repeat count — never one S per segment.
func TestASegmentTimelineIsOneRunWithNoGap(t *testing.T) {
	body := mustRenderTimeline(t, input(renderEpoch.Add(6*time.Second)))

	if got, want := strings.Count(body, "<S "), 2; got != want {
		t.Fatalf("the document carries %d S elements (one per Representation's run), want %d:\n%s",
			got, want, body)
	}
	// Three complete segments (0, 1, 2 at six seconds in) is one run of three,
	// so r is 2 — the two *additional* repeats beyond the S element's own.
	if !strings.Contains(body, `t="`+decimalDash(dashSegmentTime(firstDashSegment))+`" d="480000" r="2"`) {
		t.Errorf("the video run does not cover three segments starting at %d:\n%s", firstDashSegment, body)
	}
}

// TestAMissingSpanBreaksTheSegmentTimelineRun is this package's charter's own
// rule made concrete: DASH signals a missing segment by omitting it from the
// timeline, so a gap in the middle of a window is two S elements — one for
// everything before it, one for everything after, with an explicit @t and @n
// restarting the second run — rather than a gap attribute of its own, which
// SegmentTimeline has no equivalent to EXT-X-GAP for.
func TestAMissingSpanBreaksTheSegmentTimelineRun(t *testing.T) {
	in := input(renderEpoch.Add(8 * time.Second)) // segments 0,1,2,3 complete
	// Closed (two rows): a single row would be read as a still-open outage
	// and extended to the live edge instead of staying one position wide
	// (see dash's own TestAStillOpenSpanExtendsToTheLiveEdge).
	in.Events = append(in.Events,
		api.SegmentsMissing{
			ConfigID: 7, Track: "v720",
			From: firstDashSegment + 1, To: firstDashSegment + 2,
			Detected: renderEpoch.Add(4 * time.Second),
		},
		api.SegmentsMissing{
			ConfigID: 7, Track: "v720",
			From: firstDashSegment + 1, To: firstDashSegment + 2,
			Detected: renderEpoch.Add(4200 * time.Millisecond),
		},
	)

	body := mustRenderTimeline(t, in)

	video := representationBlock(t, body, "v720")
	if got, want := strings.Count(video, "<S "), 2; got != want {
		t.Fatalf("v720's timeline carries %d S elements, want %d (split by the gap):\n%s",
			got, want, video)
	}
	if !strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment))+`" d="480000">`) {
		t.Errorf("the first run does not cover exactly segment %d alone:\n%s", firstDashSegment, video)
	}
	if !strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment+2))+`" d="480000" r="1"`) {
		t.Errorf("the second run does not restart at segment %d:\n%s", firstDashSegment+2, video)
	}
	// The missing segment's own number must not appear as a run start or
	// anywhere the timeline states a position.
	if strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment+1))+`"`) {
		t.Errorf("the missing segment %d is still named in the timeline:\n%s", firstDashSegment+1, video)
	}
}

// TestAMissingSpanOnOneTrackDoesNotBreakAnothers: the span is per track, so
// video's stall must not fragment audio's run.
func TestAMissingSpanOnOneTrackDoesNotBreakAnothers(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	in.Events = append(in.Events, api.SegmentsMissing{
		ConfigID: 7,
		Track:    "v720",
		From:     firstDashSegment + 1,
		To:       firstDashSegment + 2,
		Detected: renderEpoch.Add(2 * time.Second),
	})

	body := mustRenderTimeline(t, in)
	audio := representationBlock(t, body, "a-main")
	if got, want := strings.Count(audio, "<S "), 1; got != want {
		t.Errorf("a-main's timeline carries %d S elements, want %d — video's gap must not reach it:\n%s",
			got, want, audio)
	}
}

// TestAStillOpenSpanExtendsToTheBackstopsFrontier mirrors internal/hls's own
// test of the same name: internal/packager appends exactly one row while an
// outage is ongoing, and this document must mark the positions its own To had
// not named when it was appended — as far as the backstop's grace can have
// reached at the view instant, and no further (dev-21).
func TestAStillOpenSpanExtendsToTheBackstopsFrontier(t *testing.T) {
	in := input(renderEpoch.Add(10 * time.Second)) // segments 0..4 complete
	// The track stopped after its first position, so the rest of the run is
	// the span's rather than production's.
	in.PackagedThrough = map[api.TrackID]int64{"v720": firstDashSegment}
	in.Events = append(in.Events, api.SegmentsMissing{
		ConfigID: 7, Track: "v720",
		From: firstDashSegment + 1, To: firstDashSegment + 2,
		Detected: renderEpoch.Add(4 * time.Second),
	})

	body := mustRenderTimeline(t, in)

	video := representationBlock(t, body, "v720")
	// A still-open span breaks the run once (before it) and never restarts —
	// there is nothing after it yet — so exactly one S element, covering only
	// the segment before the gap.
	if got, want := strings.Count(video, "<S "), 1; got != want {
		t.Fatalf("v720's timeline carries %d S elements for a still-open span, want %d:\n%s",
			got, want, video)
	}
	if strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment+1))+`"`) ||
		strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment+2))+`"`) ||
		strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment+3))+`"`) {
		t.Errorf("a position at or after the still-open span's start is still named in the timeline:\n%s", video)
	}
}

// The packaged-through watermark, mirroring internal/hls's own three cases.
//
// One difference is worth stating, because it is why this file has a
// per-track test where internal/hls has a marked-run test. A SegmentTimeline
// signals a missing segment by *omitting* it, so a position trimmed for want of
// evidence and a position omitted for being inside a recorded span produce the
// same bytes here — there is no EXT-X-GAP to lose. What this document can get
// wrong instead is scope: timelineWindow is computed once for the whole
// Configuration, because a segment number names the same instant in every
// Representation (PKG-6), so a bound narrowed in the wrong place would let one
// stalled leg shorten a healthy one's run.

// TestAWatermarkAtTheLiveEdgeSpendsNoLatency: in healthy operation the watermark
// is at or past the newest position the predictive bound would list, so clamping
// to it changes nothing. Byte identity rather than a count, so a window that slid
// would still be caught.
func TestAWatermarkAtTheLiveEdgeSpendsNoLatency(t *testing.T) {
	at := renderEpoch.Add(6 * time.Second)
	unclaimed := mustRenderTimeline(t, input(at))

	in := input(at)
	in.PackagedThrough = map[api.TrackID]int64{
		"v720": firstDashSegment + 2, "a-main": firstDashSegment + 2,
	}
	claimed := mustRenderTimeline(t, in)

	if claimed != unclaimed {
		t.Errorf("a healthy watermark changed the document:\n--- with ---\n%s\n--- without ---\n%s",
			claimed, unclaimed)
	}
}

// TestAPositionPastItsEndButNotItsDeadlineIsNotAddressed is the defect. At six
// seconds in, position firstDashSegment+2 covers [4s, 6s) — its nominal end has
// passed, so timelineWindow lists it — while the packager cannot call it missing
// until 8 s. An S element naming it is this document positively claiming bytes
// exist that nothing wrote, which is worse than $Number$'s silence: a template is
// arithmetic a client may find nothing at the end of, and an S run is an
// assertion.
func TestAPositionPastItsEndButNotItsDeadlineIsNotAddressed(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	in.PackagedThrough = map[api.TrackID]int64{
		"v720": firstDashSegment + 1, "a-main": firstDashSegment + 1,
	}

	video := representationBlock(t, mustRenderTimeline(t, in), "v720")

	if got, want := strings.Count(video, "<S "), 1; got != want {
		t.Fatalf("v720's timeline carries %d S elements, want %d:\n%s", got, want, video)
	}
	if !strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment))+`" d="480000" r="1"`) {
		t.Errorf("the run does not cover exactly the two produced positions:\n%s", video)
	}
	if strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment+2))+`"`) {
		t.Errorf("position %d was addressed with nothing said about it:\n%s", firstDashSegment+2, video)
	}
}

// TestOneTracksWatermarkDoesNotTrimAnothersRun: the window is shared and
// production is not. One leg of a ladder stalling while its siblings keep
// completing is ADR-0012's whole blast radius, so the bound is narrowed per
// Representation rather than on the document.
func TestOneTracksWatermarkDoesNotTrimAnothersRun(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	in.PackagedThrough = map[api.TrackID]int64{
		"v720": firstDashSegment, "a-main": firstDashSegment + 2,
	}

	body := mustRenderTimeline(t, in)

	audio := representationBlock(t, body, "a-main")
	if !strings.Contains(audio, `t="`+decimalDash(dashSegmentTime(firstDashSegment))+`" d="480000" r="2"`) {
		t.Errorf("a-main's healthy run was shortened by v720's stall:\n%s", audio)
	}
	video := representationBlock(t, body, "v720")
	if strings.Contains(video, `r="`) {
		t.Errorf("v720 addressed more than the one position it produced:\n%s", video)
	}
}

// TestATrackWithNoWatermarkKeepsThePredictiveEdge: absence is no evidence rather
// than no production, which is what a view service with no checkpoint gets.
func TestATrackWithNoWatermarkKeepsThePredictiveEdge(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	// Non-nil and still missing this track: the case a nil map cannot tell apart.
	in.PackagedThrough = map[api.TrackID]int64{"v1080": firstDashSegment}

	video := representationBlock(t, mustRenderTimeline(t, in), "v720")
	if !strings.Contains(video, `t="`+decimalDash(dashSegmentTime(firstDashSegment))+`" d="480000" r="2"`) {
		t.Errorf("an unclaimed track lost its predictive run:\n%s", video)
	}
}

// TestAChannelsFirstPeriodIsNothingListedUntilItsFirstSegment: a channel's
// first Configuration has nothing to list for up to one segment after it opens,
// and there is no earlier Period to end the document on (dev-322). An empty
// <SegmentTimeline> there is what dash.js 4.7.4 loads and never recovers from,
// so the renderer gives no document at all — api.ErrNothingListed — until the
// first segment is complete, and then the ordinary one.
//
// The $Number$ document answers the same way at the same instants (dev-338). It
// needs no S, but it advertises by time: handed out before the first segment
// completes, it names a segment that 404s, and dash.js 4.7.4 froze on it with
// error 27.
//
// Swept across the first segment, 250 ms apart, so the answer has to change at
// exactly the instant the segment completes and not a sample either side.
func TestAChannelsFirstPeriodIsNothingListedUntilItsFirstSegment(t *testing.T) {
	complete := renderEpoch.Add(2 * time.Second) // segment firstDashSegment ends here
	for at := renderEpoch; !at.After(complete.Add(time.Second)); at = at.Add(250 * time.Millisecond) {
		number, _, numberErr := renderNumber(input(at))
		body, _, err := renderTimeline(input(at))
		if at.Before(complete) {
			if !errors.Is(err, api.ErrNothingListed) {
				t.Errorf("at +%s, before the first segment completes: err = %v, want api.ErrNothingListed; body:\n%s",
					at.Sub(renderEpoch), err, body)
			}
			if !errors.Is(numberErr, api.ErrNothingListed) {
				t.Errorf("at +%s, before the first segment completes: $Number$ err = %v, want api.ErrNothingListed; body:\n%s",
					at.Sub(renderEpoch), numberErr, number)
			}
			continue
		}
		if numberErr != nil {
			t.Fatalf("at +%s, with the first segment complete: $Number$: %v", at.Sub(renderEpoch), numberErr)
		}
		if err != nil {
			t.Fatalf("at +%s, with the first segment complete: %v", at.Sub(renderEpoch), err)
		}
		if strings.Contains(string(body), "<SegmentTimeline></SegmentTimeline>") {
			t.Errorf("at +%s the document lists an empty SegmentTimeline:\n%s", at.Sub(renderEpoch), body)
		}
		if !strings.Contains(string(body), `t="`+decimalDash(dashSegmentTime(firstDashSegment))+`" d="480000"`) {
			t.Errorf("at +%s the document does not list the first segment:\n%s", at.Sub(renderEpoch), body)
		}
	}
}

// TestALegDeadForAWindowTakesBothDocumentsOffTheAir pins dev-565's decision
// (2026-10-02). The audio track has been recorded missing since +10 s, the span
// is still open, and its watermark is stuck at the position before; the video
// plays on. While the 60 s window still holds audio from before the outage,
// both documents render. Once the window has passed the outage's start, the
// audio run is empty and both documents are api.ErrNothingListed. The other
// way would be a live Period with an empty S, which dash.js 4.7.4 throws on and
// never recovers from. The state is set directly: that the sink records an
// unfillable track missing for a whole window is the scenario dev-565 maps, not
// one this test traces.
func TestALegDeadForAWindowTakesBothDocumentsOffTheAir(t *testing.T) {
	for _, c := range []struct {
		after  time.Duration
		listed bool
	}{{30 * time.Second, true}, {75 * time.Second, false}, {5 * time.Minute, false}} {
		in := input(renderEpoch.Add(c.after))
		in.Events = append(in.Events, api.SegmentsMissing{
			ConfigID: 7, Track: "a-main",
			From: firstDashSegment + 5, To: firstDashSegment + 6,
			Detected: renderEpoch.Add(12 * time.Second),
		})
		in.PackagedThrough = map[api.TrackID]int64{"a-main": firstDashSegment + 4}

		number, _, numberErr := renderNumber(in)
		timeline, _, timelineErr := renderTimeline(in)
		if c.listed {
			if numberErr != nil || timelineErr != nil {
				t.Errorf("at +%s, with audio still in the window: manifest.mpd %v, timeline.mpd %v",
					c.after, numberErr, timelineErr)
			}
			continue
		}
		if !errors.Is(numberErr, api.ErrNothingListed) || !errors.Is(timelineErr, api.ErrNothingListed) {
			t.Errorf("at +%s, with the audio run empty: manifest.mpd %v, timeline.mpd %v, want api.ErrNothingListed "+
				"for both:\n%s\n---\n%s", c.after, numberErr, timelineErr, number, timeline)
		}
	}
}

// TestATimelineDepthCoversItsPresentationDelay: in a channel's first 2·d the
// handover clamp holds the depth at one segment, under the four-second
// @suggestedPresentationDelay. dash.js takes the shorter of the two as its live
// delay for good, and a player loaded then froze its picture for 2.5–4 s (dev-350).
// The S run lists only what exists, so the timeline document raises its depth
// to the delay. The $Number$ document keeps its one-segment floor, because
// there the depth is what bounds which positions a client computes as
// available (dev-39). Past 2·d the two documents agree again.
func TestATimelineDepthCoversItsPresentationDelay(t *testing.T) {
	for _, c := range []struct {
		age              time.Duration
		timeline, number string
	}{
		{age: 2 * time.Second, timeline: "PT4S", number: "PT2S"},
		{age: 3900 * time.Millisecond, timeline: "PT4S", number: "PT2S"},
		{age: 4 * time.Second, timeline: "PT4S", number: "PT4S"},
		{age: 11 * time.Second, timeline: "PT10S", number: "PT10S"},
	} {
		in := input(renderEpoch.Add(c.age))
		tl := mustRenderTimeline(t, in)
		number := mustRender(t, in)
		if want := `timeShiftBufferDepth="` + c.timeline + `"`; !strings.Contains(tl, want) {
			t.Errorf("at +%s the timeline document does not carry %s:\n%s", c.age, want, tl)
		}
		if want := `suggestedPresentationDelay="PT4S"`; !strings.Contains(tl, want) {
			t.Errorf("at +%s the timeline document does not carry %s:\n%s", c.age, want, tl)
		}
		if want := `timeShiftBufferDepth="` + c.number + `"`; !strings.Contains(number, want) {
			t.Errorf("at +%s the $Number$ document does not carry %s:\n%s", c.age, want, number)
		}
	}
}

// TestBothDocumentsDelayPastTwoSegments: each DASH document suggests 2·d plus
// the delay it is handed: a channel's written presentationDelay less 2·d, or T
// on an hls-program-date-time channel, so dash.js, which holds its latency on
// the wall clock, keeps room for the origin's listing lag. The timeline
// document's depth covers that delay in a channel's first 2·d as well as later.
// Every channel with no delay keeps 2·d.
func TestBothDocumentsDelayPastTwoSegments(t *testing.T) {
	for _, c := range []struct {
		name       string
		age, delay time.Duration
		spd, depth string
	}{
		{"no delay", time.Minute, 0, "PT4S", "PT1M"},
		{"a 6s delay, a minute old", time.Minute, 6 * time.Second, "PT10S", "PT1M"},
		{"a 6s delay, one segment old", 2 * time.Second, 6 * time.Second, "PT10S", "PT10S"},
	} {
		in := input(renderEpoch.Add(c.age))
		in.PresentationDelay = c.delay
		tl := mustRenderTimeline(t, in)
		if want := `suggestedPresentationDelay="` + c.spd + `"`; !strings.Contains(tl, want) {
			t.Errorf("%s: the timeline document does not carry %s:\n%s", c.name, want, tl)
		}
		if want := `timeShiftBufferDepth="` + c.depth + `"`; !strings.Contains(tl, want) {
			t.Errorf("%s: the timeline document does not carry %s:\n%s", c.name, want, tl)
		}
		if number := mustRender(t, in); !strings.Contains(number, `suggestedPresentationDelay="`+c.spd+`"`) {
			t.Errorf("%s: the $Number$ document does not carry the delay %s:\n%s", c.name, c.spd, number)
		}
	}
}

// TestAPDTTimelineWithADelayIsAGolden pins the whole document of a PDT channel
// whose clock may run 6 s behind the wall clock: SPD = 2·d + 6 s. It exists so
// that make dashif-check sees a non-zero PresentationDelay (dev-1364).
func TestAPDTTimelineWithADelayIsAGolden(t *testing.T) {
	in := input(renderEpoch.Add(time.Minute))
	in.PresentationDelay = 6 * time.Second
	testgolden.Assert(t, "timeline.mpd", []byte(mustRenderTimeline(t, in)))
}

// TestATimelineRefreshesTwiceASegment: the timeline document lists a segment
// only once it is complete, so at the suggested 2·d a player has d of slack
// to refresh and fetch in. At a refresh of d, dash.js's refresh drifted across
// the grid and ran out of lead at segment boundaries, and Chrome's audio
// renderer turned the fourth such underflow into a ~2 s stall (dev-360). The
// timeline document announces d/2 at every age of the channel, and keeps the
// shorter announcement around a handover. The $Number$ document keeps d.
func TestATimelineRefreshesTwiceASegment(t *testing.T) {
	for _, c := range []struct {
		name             string
		in               api.ManifestInput
		timeline, number string
	}{
		{"one segment old", input(renderEpoch.Add(2 * time.Second)), "PT1S", "PT2S"},
		{"inside the first 2·d", input(renderEpoch.Add(3900 * time.Millisecond)), "PT1S", "PT2S"},
		{"past the first 2·d", input(renderEpoch.Add(11 * time.Second)), "PT1S", "PT2S"},
		{"a minute old", input(renderEpoch.Add(time.Minute)), "PT1S", "PT2S"},
		{"a day old", input(renderEpoch.Add(24 * time.Hour)), "PT1S", "PT2S"},
		{"at a handover", reconfigured(reconfigureEpoch.Add(30 * time.Second)), "PT0.5S", "PT0.5S"},
		{"clear of a handover", reconfigured(reconfigureEpoch.Add(40 * time.Second)), "PT1S", "PT2S"},
	} {
		if got := updatePeriodOf(t, mustRenderTimeline(t, c.in)); got != c.timeline {
			t.Errorf("%s: the timeline document announces minimumUpdatePeriod=%q, want %q", c.name, got, c.timeline)
		}
		if got := updatePeriodOf(t, mustRender(t, c.in)); got != c.number {
			t.Errorf("%s: the $Number$ document announces minimumUpdatePeriod=%q, want %q", c.name, got, c.number)
		}
	}
}

// TestTheTimelineAndNumberDocumentsAgreeAboutEveryOtherAttribute: the two
// documents describe one packaging, so nothing but the addressing may differ.
// Exercise a ladder rather than one rendition so the shared derivation has to
// preserve grouping, ordering, codec metadata, dimensions and bandwidth.
func TestTheTimelineAndNumberDocumentsAgreeAboutEveryOtherAttribute(t *testing.T) {
	in := ladder(renderEpoch.Add(6 * time.Second))
	in.MeasuredPeak = map[api.TrackID]int{"v720": 3_400_000}

	number := mustRender(t, in)
	tl := mustRenderTimeline(t, in)

	for _, track := range []struct {
		id         string
		attributes []string
	}{
		{id: "v1080", attributes: []string{`bandwidth="6000000"`, `width="1920"`, `height="1080"`, `frameRate="25"`, `codecs="avc1.640028"`}},
		{id: "v720", attributes: []string{`bandwidth="3400000"`, `width="1280"`, `height="720"`, `frameRate="25"`, `codecs="avc1.64001F"`}},
		{id: "v540", attributes: []string{`bandwidth="1200000"`, `width="960"`, `height="540"`, `frameRate="25"`, `codecs="avc1.64001F"`}},
		{id: "a-main", attributes: []string{`bandwidth="128000"`, `audioSamplingRate="48000"`, `codecs="mp4a.40.2"`}},
	} {
		numberRepresentation := representationBlock(t, number, track.id)
		timelineRepresentation := representationBlock(t, tl, track.id)
		for _, attribute := range track.attributes {
			if !strings.Contains(numberRepresentation, attribute) || !strings.Contains(timelineRepresentation, attribute) {
				t.Errorf("the two documents disagree about %s's %s:\n$Number$:\n%s\ntimeline:\n%s",
					track.id, attribute, numberRepresentation, timelineRepresentation)
			}
		}
	}

	for _, body := range []string{number, tl} {
		if got, want := strings.Count(body, `contentType="video"`), 1; got != want {
			t.Errorf("the document has %d video AdaptationSets, want %d:\n%s", got, want, body)
		}
		if got, want := strings.Count(body, `contentType="audio"`), 1; got != want {
			t.Errorf("the document has %d audio AdaptationSets, want %d:\n%s", got, want, body)
		}
	}
}

// --- fixtures -------------------------------------------------------------

// firstDashSegment is the grid position renderEpoch names, exactly as
// number_test.go's own tests spell it.
var firstDashSegment = renderEpoch.Unix() / 2

func mustRenderTimeline(t *testing.T, in api.ManifestInput) string {
	t.Helper()

	body, contentType, err := renderTimeline(in)
	if err != nil {
		t.Fatalf("renderTimeline: %v", err)
	}
	if got, want := contentType, "application/dash+xml"; got != want {
		t.Errorf("content type = %q, want %q", got, want)
	}
	return string(body)
}

// representationBlock isolates one Representation's element, so an assertion
// about one track cannot pass by matching another's.
func representationBlock(t *testing.T, body, track string) string {
	t.Helper()

	start := strings.Index(body, `id="`+track+`"`)
	if start < 0 {
		t.Fatalf("no Representation %q in:\n%s", track, body)
	}
	end := strings.Index(body[start:], "</Representation>")
	if end < 0 {
		t.Fatalf("Representation %q is never closed in:\n%s", track, body)
	}
	return body[start : start+end]
}

// decimalDash renders an int64 the plain way, named apart from hls's own
// decimal() so the two packages' test helpers never collide if ever combined.
// dashSegmentTime is the @t a segment carries in the timeline document: its grid
// position times d, in the grid's own timescale for every track. It is the
// address a $Time$ client builds its URL from, which is why the assertions read
// it rather than the segment number — under $Time$ the number appears nowhere in
// the document.
func dashSegmentTime(seg int64) int64 { return seg * 480000 }

func decimalDash(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	if neg {
		return "-" + string(digits)
	}
	return string(digits)
}

// TestTheTimelineAddressesByTimeAndStatesNoNumber is the regression test for a
// document that was spec-legal and unplayable.
//
// $Number$ under a SegmentTimeline is only unambiguous if a client reads S@n,
// because the timeline lists a window and so its first entry is not the Period's
// first segment. dash.js 4.7.4 reads S@n nowhere — it derives the number as
// startNumber + the entry's index — so against startNumber="0" and ADR-0002's
// epoch-anchored numbering it asked for segment 28 while the real numbers were
// around 893788121, and 404ed on every one. It had never played this document.
//
// So three things have to stay true, and each is a way that failure could come
// back: the template substitutes $Time$, no @startNumber is stated (a number
// nothing substitutes can only mislead), and no S carries @n (a second name for
// a segment that no client reads, beside a time that every client does).
func TestTheTimelineAddressesByTimeAndStatesNoNumber(t *testing.T) {
	body := mustRenderTimeline(t, input(renderEpoch.Add(6*time.Second)))

	for _, track := range []string{"v720", "a-main"} {
		block := representationBlock(t, body, track)

		if !strings.Contains(block, `/`+track+`/time/$Time$.m4s`) {
			t.Errorf("%s is not addressed by $Time$:\n%s", track, block)
		}
		if strings.Contains(block, "$Number$") {
			t.Errorf("%s still substitutes $Number$, which needs an S@n no reference client reads:\n%s",
				track, block)
		}
		if strings.Contains(block, "startNumber") {
			t.Errorf("%s states a @startNumber that nothing substitutes:\n%s", track, block)
		}
		if strings.Contains(block, " n=") {
			t.Errorf("%s states an S@n, which is inert under $Time$ addressing:\n%s", track, block)
		}
	}
}

// TestEveryTrackStatesTheSameTimescaleInTheTimeline: under $Time$ the S values
// are addresses in a URL space shared by every track of a Configuration, so
// video and audio must name one grid position with one integer. Per-track
// timescales would give the same instant two names — the confusion $Number$ did
// not have — and would force the origin to learn each track's media timescale to
// resolve an address, which means importing a codec parser to find an AAC
// sampling rate.
func TestEveryTrackStatesTheSameTimescaleInTheTimeline(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	body := mustRenderTimeline(t, in)

	want := `timescale="` + decimalDash(in.Grid.Timescale) + `"`
	for _, track := range []string{"v720", "a-main"} {
		block := representationBlock(t, body, track)
		if !strings.Contains(block, want) {
			t.Errorf("%s does not state the grid's %s:\n%s", track, want, block)
		}
	}

	// And the two tracks address the same grid position identically, which is
	// the property that makes t/d a track-independent division.
	videoT := `t="` + decimalDash(dashSegmentTime(firstDashSegment)) + `"`
	for _, track := range []string{"v720", "a-main"} {
		if block := representationBlock(t, body, track); !strings.Contains(block, videoT) {
			t.Errorf("%s does not open its run at %s:\n%s", track, videoT, block)
		}
	}
}
