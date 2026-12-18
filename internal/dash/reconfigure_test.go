package dash

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The reconfiguration tests. Everything here is a fact a single-Configuration
// channel could not have, and the whole suite was blind to all of it: every
// fixture in this package carried one ConfigurationOpened row, so "the renderer
// describes the Configuration in force" and "the renderer describes the channel"
// read identically.
//
// What that hid is measured rather than argued. On a live resolution change
// dash.js froze at the boundary and never recovered, 3 of 3 runs, while fetching
// the new init and every one of the new Configuration's segments with a 200 and
// appending none of them — because `<Period id="cfg-1" start="PT0S">` had been
// deleted and `<Period id="cfg-2" start="PT0S">` put at the same start with
// availabilityStartTime unmoved, which is not a legal update of a dynamic MPD.
// hls.js passed the same boundary 3 of 3 on the same channel
// (23-manual-verification-players-phase-6.md).
//
// internal/channel's reconfigure_test.go (same basename) proves the layer under
// this one: that the Sink itself opens a new Configuration on a paramset change.
// internal/hls's proves the media playlist's equivalent claim — the previous
// Configuration's tail stays listed across a discontinuity and second
// EXT-X-MAP — and internal/output's proves the origin actually serves both
// Configurations' segments over HTTP. This file is the MPD's own claim: that the
// older Period stays and the newer one starts where its numbering takes over.

// TestAReconfigurationAppendsAPeriodRatherThanReplacingOne is the headline, and
// it is a golden because the defect is a whole-document property: what matters
// is that the older Period is still there, that the newer one starts where its
// numbering takes over, and that every attribute deriving from that start moves
// with it. Any assertion narrow enough to name one of those would pass over a
// document that got another one wrong.
func TestAReconfigurationAppendsAPeriodRatherThanReplacingOne(t *testing.T) {
	in := reconfigured(reconfigureEpoch.Add(40 * time.Second))

	number, _, err := renderNumber(in)
	if err != nil {
		t.Fatalf("renderNumber: %v", err)
	}
	testgolden.Assert(t, "manifest.mpd", number)

	timeline, _, err := renderTimeline(in)
	if err != nil {
		t.Fatalf("renderTimeline: %v", err)
	}
	testgolden.Assert(t, "timeline.mpd", timeline)
}

// TestThePeriodsStartWhereTheirNumberingTakesOver is the arithmetic the golden
// pins as bytes, stated as a relation so a reader can check the golden rather
// than trust it.
//
// Period@start, @startNumber and @presentationTimeOffset are one statement
// written three times, and DASH resolves segment k to
// periodStart + (k − startNumber)·d. With periodStart = startNumber·d that is
// k·d — the instant the grid already puts segment k at — so $Number$ is still
// the grid position and the presentation timeline runs continuously across the
// boundary instead of restarting at it. @presentationTimeOffset carries the same
// equality into the media timeline, where a tfdt of k·D has to land at k·d.
func TestThePeriodsStartWhereTheirNumberingTakesOver(t *testing.T) {
	body := mustRender(t, reconfigured(reconfigureEpoch.Add(40*time.Second)))

	// The first Configuration in the log takes its numbering over at the grid
	// origin: there is no earlier numbering to hand over from, which is what
	// makes a single-Configuration channel's document unchanged.
	if !strings.Contains(body, `<Period id="cfg-1" start="PT0S">`) {
		t.Errorf("the older Period does not start at the grid origin:\n%s", body)
	}
	for _, want := range []string{
		`startNumber="0" timescale="240000"`,
		`startNumber="0" timescale="48000"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the older Period does not carry %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, `presentationTimeOffset="0"`) {
		t.Error("a Period at the grid origin states an offset its absence already states")
	}

	// The second takes over at its own first anchored position, and the three
	// attributes agree about which one that is.
	handover := int64(reconfigureHandover)
	start := time.Duration(handover) * 2 * time.Second
	if want := `<Period id="cfg-2" start="` + xsDuration(start) + `">`; !strings.Contains(body, want) {
		t.Errorf("the newer Period does not start at %s:\n%s", want, body)
	}
	for _, want := range []string{
		`startNumber="` + strconv.FormatInt(handover, 10) + `" timescale="240000"`,
		`presentationTimeOffset="` + strconv.FormatInt(handover*480000, 10) + `"`,
		`startNumber="` + strconv.FormatInt(handover, 10) + `" timescale="48000"`,
		`presentationTimeOffset="` + strconv.FormatInt(handover*96000, 10) + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the newer Period does not carry %s:\n%s", want, body)
		}
	}

	// And the grid's own origin has not moved, which is the half of the live
	// failure that was already correct and must stay so (TIME-1).
	if !strings.Contains(body, `availabilityStartTime="1970-01-01T00:00:00Z"`) {
		t.Errorf("the availability start moved with the Configuration:\n%s", body)
	}
}

// TestAPeriodLeavesTheDocumentWhenItsLastPositionLeavesTheWindow is what keeps
// the document bounded: Periods accumulate, so something has to drop them, and
// the rule is the one the window already states — a Period is gone once the
// position it hands over at is no longer in the window, because every position
// it owns is below that one.
//
// The surviving Period's @start must not move when its neighbour goes. A Period
// whose start changed between two updates would be the same in-place mutation
// this file is about, one Period along.
func TestAPeriodLeavesTheDocumentWhenItsLastPositionLeavesTheWindow(t *testing.T) {
	straddling := mustRender(t, reconfigured(reconfigureEpoch.Add(40*time.Second)))
	if !strings.Contains(straddling, `id="cfg-1"`) {
		t.Fatalf("the older Period is already gone while the window still covers it:\n%s", straddling)
	}

	// Two minutes on, with a one-minute window, nothing below the handover is
	// advertised any more.
	past := mustRender(t, reconfigured(reconfigureEpoch.Add(150*time.Second)))
	if strings.Contains(past, `<Period id="cfg-1"`) {
		t.Errorf("a Period outlived the window that named its positions:\n%s", past)
	}

	start := time.Duration(reconfigureHandover) * 2 * time.Second
	want := `<Period id="cfg-2" start="` + xsDuration(start) + `">`
	for _, body := range []string{straddling, past} {
		if !strings.Contains(body, want) {
			t.Errorf("the live Period does not start at %s:\n%s", want, body)
		}
	}
}

// TestTheSegmentTimelineRunsMeetAtTheHandover is the SegmentTimeline half of the
// same claim, and it is a different claim rather than the same one restated. A
// $Number$ template says nothing about which segments exist — the extent of a
// closed Period is the start of the one after it, and a client that asks past it
// simply 404s — while an S run is an assertion, so this document has to clip one
// explicitly. The two would otherwise be two chances to disagree about where a
// Configuration ends.
func TestTheSegmentTimelineRunsMeetAtTheHandover(t *testing.T) {
	in := reconfigured(reconfigureEpoch.Add(40 * time.Second))
	body, _, err := renderTimeline(in)
	if err != nil {
		t.Fatalf("renderTimeline: %v", err)
	}

	// cfg-1 anchored at the epoch instant and hands over fifteen positions
	// later, so its run is [first, handover) — fourteen repeats after the first.
	first, last := int64(reconfigureFirst), int64(reconfigureHandover)-1
	older := `<S t="` + strconv.FormatInt(first*480000, 10) + `" d="480000" r="` +
		strconv.FormatInt(last-first, 10) + `">`
	if !strings.Contains(string(body), older) {
		t.Errorf("the older Period's run is not %s:\n%s", older, body)
	}

	// And the newer one opens exactly at the handover, so the two runs meet
	// without a gap and without an overlap.
	newer := `<S t="` + strconv.FormatInt(int64(reconfigureHandover)*480000, 10) + `" d="480000"`
	if !strings.Contains(string(body), newer) {
		t.Errorf("the newer Period's run does not open at %s:\n%s", newer, body)
	}
	if strings.Contains(string(body), `<S t="`+strconv.FormatInt(int64(reconfigureHandover)*480000, 10)+`" d="480000" r="`+
		strconv.FormatInt(int64(reconfigureHandover)-first, 10)+`">`) {
		t.Error("the two runs are one run: the older Period was not clipped at the handover")
	}
}

// TestATakeoverPeriodIsAppendedOnceItHasASegmentToList (#316). For the segment
// after a handover the new Configuration has nothing complete, and its Period
// used to render then with an empty `<SegmentTimeline>` on every
// Representation. dash.js 4.7.4 reads S.length off each one when it prepares
// the next Period, throws, and froze for good at a cold-started channel's join.
//
// Swept across the handover: no document lists an empty timeline, cfg-1 stays
// throughout, and cfg-2 is appended once, at the instant its first segment
// completes, and is not dropped again. The $Number$ document needs no S, so it
// still announces cfg-2 at the handover.
func TestATakeoverPeriodIsAppendedOnceItHasASegmentToList(t *testing.T) {
	handoverAt := reconfigureEpoch.Add(30 * time.Second)

	var appeared time.Time
	for step := range 25 {
		at := handoverAt.Add(time.Duration(step) * 250 * time.Millisecond)
		body := mustRenderTimeline(t, reconfigured(at))

		if strings.Contains(body, "<SegmentTimeline></SegmentTimeline>") {
			t.Errorf("at %s a Representation lists no segment:\n%s", at, body)
		}
		if !strings.Contains(body, `<Period id="cfg-1"`) {
			t.Errorf("at %s the older Period is gone:\n%s", at, body)
		}
		listed := strings.Contains(body, `<Period id="cfg-2"`)
		switch {
		case listed && appeared.IsZero():
			appeared = at
		case !listed && !appeared.IsZero():
			t.Fatalf("cfg-2 was appended at %s and dropped again at %s:\n%s", appeared, at, body)
		}
	}
	if want := handoverAt.Add(2 * time.Second); !appeared.Equal(want) {
		t.Errorf("cfg-2 was appended at %s, want %s: when its first segment completes", appeared, want)
	}

	if number := mustRender(t, reconfigured(handoverAt)); !strings.Contains(number, `<Period id="cfg-2"`) {
		t.Errorf("the $Number$ document does not announce cfg-2 at its handover:\n%s", number)
	}
}

// TestAClosedPeriodStatesTheDeclarationRatherThanTheLiveLaddersMeasurement.
// api.ManifestInput's MeasuredPeak and MeasuredAverage are keyed by track for
// the Configuration the projection landed on, and a reconfiguration is exactly
// when the bitrates change — a re-encode at another resolution is the case that
// produced this bug in the first place. Folding the running ladder's bytes into
// the previous ladder's Representation would state one Configuration's
// measurement as another's.
func TestAClosedPeriodStatesTheDeclarationRatherThanTheLiveLaddersMeasurement(t *testing.T) {
	in := reconfigured(reconfigureEpoch.Add(40 * time.Second))
	in.MeasuredPeak = map[api.TrackID]int{"v720": 9_000_000}

	// The MPD element carries the live Configuration's id too, so the split is
	// on the Period elements and not on the string that names one.
	body := mustRender(t, in)
	opens, closes := strings.Index(body, `<Period id="cfg-1"`), strings.Index(body, `<Period id="cfg-2"`)
	if opens < 0 || closes < opens {
		t.Fatalf("the document does not carry both Periods:\n%s", body)
	}
	older := body[opens:closes]
	if strings.Contains(older, `bandwidth="9000000"`) {
		t.Errorf("a closed Period states the running Configuration's measured peak:\n%s", older)
	}
	if !strings.Contains(older, `id="v720" bandwidth="4000000"`) {
		t.Errorf("a closed Period does not state its own declaration:\n%s", older)
	}
	if !strings.Contains(body[strings.Index(body, `<Period id="cfg-2"`):], `id="v720" bandwidth="9000000"`) {
		t.Errorf("the live Period does not state its own measured peak:\n%s", body)
	}
}

// TestTheAdvertisedDepthCoversEveryPeriodTheDocumentLists. The retention floor
// is a fact about the Configuration in force, and a Configuration that started
// ten seconds ago reports a floor ten seconds back — so applying it to a
// document that also lists the Configuration before it would collapse
// @timeShiftBufferDepth to one segment while the S runs go on covering a full
// window. A manifest contradicting itself is what the clamp exists to prevent.
//
// PT40S and not the configured PT1M, because this channel is forty seconds old:
// the older Period's handover is where the whole document's content begins, and
// #39 stopped an MPD advertising depth behind it. The number to fail on is still
// the ten seconds the live Configuration's own floor would give — the two are
// thirty seconds apart, so spending the floor on a two-Period document is a
// different literal rather than a rounding.
func TestTheAdvertisedDepthCoversEveryPeriodTheDocumentLists(t *testing.T) {
	in := reconfigured(reconfigureEpoch.Add(40 * time.Second))
	in.RetainedFrom = map[api.TrackID]int64{
		"v720":   reconfigureHandover,
		"a-main": reconfigureHandover,
	}

	if body := mustRender(t, in); !strings.Contains(body, `timeShiftBufferDepth="PT40S"`) {
		t.Errorf("the depth was clamped to the live Configuration's floor:\n%s", body)
	}
}

// TestAReconfiguredDocumentRendersTheSameBytesEveryTime: the Periods are built
// from a slice and the tracks inside them from maps, so the ordering guarantee
// this package already holds for one Configuration has to hold across two. HA-4
// requires the bytes of one input to be one answer.
func TestAReconfiguredDocumentRendersTheSameBytesEveryTime(t *testing.T) {
	in := reconfigured(reconfigureEpoch.Add(40 * time.Second))

	for _, render := range []func(api.ManifestInput) ([]byte, string, error){renderNumber, renderTimeline} {
		first, _, err := render(in)
		if err != nil {
			t.Fatalf("rendering: %v", err)
		}
		for range 32 {
			again, _, err := render(in)
			if err != nil {
				t.Fatalf("rendering: %v", err)
			}
			if string(again) != string(first) {
				t.Fatalf("two renders of one reconfigured input differ:\n%s\n---\n%s", first, again)
			}
		}
	}
}

// TestAResumedConfigurationIsOnePeriodAndNotTwo. A channel that restarts on a
// stream matching the Configuration it left resumes that ConfigID rather than
// minting one (internal/channel's nextConfigID), so the log holds one
// ConfigurationOpened row per run and both name the same Configuration. Two rows
// are not two Periods: the handover is when the numbering took over, and a
// resumption is not a handover.
func TestAResumedConfigurationIsOnePeriodAndNotTwo(t *testing.T) {
	at := reconfigureEpoch.Add(40 * time.Second)
	in := input(at)
	resumed := api.ConfigurationOpened{
		ConfigID: 7,
		Grid:     in.Grid,
		Tracks:   []api.TrackID{"a-main", "v720"},
		Inits:    []api.InitRef{{Track: "v720", Version: 1, ParamSets: videoParamSets}},
		Opened:   reconfigureEpoch.Add(20 * time.Second),
	}
	in.Events = append(in.Events, resumed, api.IntervalOpened{
		ConfigID:   7,
		IntervalID: 2,
		Anchor:     api.TimingAnchor{PTS: 0, At: reconfigureEpoch.Add(20 * time.Second)},
		Opened:     reconfigureEpoch.Add(20 * time.Second),
	})

	if body := mustRender(t, in); strings.Count(body, "<Period ") != 1 {
		t.Errorf("a resumed Configuration became %d Periods:\n%s",
			strings.Count(body, "<Period "), body)
	}
}

// --- fixtures -------------------------------------------------------------

// reconfigureEpoch is renderEpoch, restated so the arithmetic below reads
// against one name.
var reconfigureEpoch = renderEpoch

const (
	// reconfigureFirst is the grid position renderEpoch falls in at d = 2s, and
	// so the position cfg-1's only Interval anchors at.
	reconfigureFirst = 893352600

	// reconfigureHandover is thirty seconds later: where cfg-2's Interval
	// anchors, and therefore where its numbering takes over.
	reconfigureHandover = reconfigureFirst + 15
)

// reconfigured is one channel across a resolution change: cfg-1 at 1280x720 from
// the epoch instant, cfg-2 at 960x540 thirty seconds later, with the second
// Configuration in force at the view instant.
//
// The resolutions differ because a document that described both Periods with one
// Representation would look right in every attribute this fixture does not vary.
func reconfigured(at time.Time) api.ManifestInput {
	in := input(at)
	first := api.ConfigurationOpened{
		ConfigID: 1,
		Grid:     in.Grid,
		Tracks:   []api.TrackID{"a-main", "v720"},
		Inits: []api.InitRef{
			{Track: "v720", Version: 1, ParamSets: paramSets720, Bandwidth: 4_000_000},
			{Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
		},
		Opened: reconfigureEpoch,
	}
	second := api.ConfigurationOpened{
		ConfigID: 2,
		Grid:     in.Grid,
		Tracks:   []api.TrackID{"a-main", "v720"},
		Inits: []api.InitRef{
			{Track: "v720", Version: 1, ParamSets: paramSets540, Bandwidth: 1_200_000},
			{Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
		},
		Opened: reconfigureEpoch.Add(30 * time.Second),
	}

	in.Inits = map[api.TrackID]api.InitRef{
		"v720":   second.Inits[0],
		"a-main": second.Inits[1],
	}
	in.Events = []api.TimelineEvent{
		first,
		api.IntervalOpened{
			ConfigID: 1, IntervalID: 1,
			Anchor: api.TimingAnchor{PTS: 0, At: reconfigureEpoch},
			Opened: reconfigureEpoch,
		},
		api.IntervalClosed{
			ConfigID: 1, IntervalID: 1,
			Reason: api.IntervalReconfigured,
			Closed: reconfigureEpoch.Add(30 * time.Second),
		},
		second,
		api.IntervalOpened{
			ConfigID: 2, IntervalID: 1,
			Anchor: api.TimingAnchor{PTS: 0, At: reconfigureEpoch.Add(30 * time.Second)},
			Opened: reconfigureEpoch.Add(30 * time.Second),
		},
	}
	return in
}

// xsDuration renders a duration the way the MPD writer does, so an expectation
// in a test is derived from the number under test rather than from a literal
// somebody transcribed.
func xsDuration(d time.Duration) string {
	value := mpd.Duration(d)
	return value.String()
}
