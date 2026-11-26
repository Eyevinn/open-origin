//go:build live

package live

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// hls-pull's lanes (#1248): the node pulls the poster's HLS origin (-serve hls,
// #1243) with no feeder and no bridge. The origin's ladder is three video
// renditions labelled 4, 2 and 1 Mb/s and two audio renditions in one AUDIO
// group, each the fixture's one track.

// pullDocument is a node with one hls-pull channel per entry of caps, named
// "capped" for a cap and "uncapped" for none, each declaring every rendition of
// the origin's ladder on the PDT anchor with d left to the source.
func pullDocument(master string, caps map[string]int) []byte {
	var channels strings.Builder
	for name, limit := range caps {
		capLine := ""
		if limit > 0 {
			capLine = fmt.Sprintf(", maxBandwidth: %d", limit)
		}
		fmt.Fprintf(&channels, `channels: %s: {
	anchorSource: "hls-program-date-time"
	frameRate:    "25"
	inputs: origin: {
		address: {transport: "hls-pull", url: %q%s}
		tracks: [
			{name: "v4000", kind: "video", bandwidth: 4000000, resolution: "1280x720", rendition: "video0"},
			{name: "v2000", kind: "video", bandwidth: 2000000, resolution: "1280x720", rendition: "video1"},
			{name: "v1000", kind: "video", bandwidth: 1000000, resolution: "1280x720", rendition: "video2"},
			{name: "a0", kind: "audio", bandwidth: 128000, channels: 2, rendition: "audio0"},
			{name: "a1", kind: "audio", bandwidth: 128000, channels: 2, rendition: "audio1"},
		]
	}
	window:      "20s"
	startPolicy: "degraded"
}
`, name, master, capLine)
	}
	return []byte(`listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true
` + channels.String())
}

// pullHarness starts a node on the document. A pulled channel's hold-out
// until its first read is an INFO line (the user's N7 on #1248), so a clean
// start declares no warning.
func pullHarness(t *testing.T, body []byte) *Harness {
	t.Helper()
	return newHarnessFromBody(t, "hls-pull", body, feedChoice{})
}

// TestAnHLSPullChannelPackagesTheLadderUnderItsCap is #1248's criterion 1: an
// hls-pull channel packages every declared rendition at or under maxBandwidth,
// and every one with no cap, plus both audio tracks of the selected renditions'
// AUDIO group, and goes LIVE; the rendition over the cap is not built (the
// lead's decision 2), so the channel declares no such track at all.
func TestAnHLSPullChannelPackagesTheLadderUnderItsCap(t *testing.T) {
	t.Parallel()
	master := startHLSOrigin(t)
	h := pullHarness(t, pullDocument(master, map[string]int{"capped": 2_500_000, "uncapped": 0}))

	waitForLiveChannel(t, h, "capped", "v2000", "v1000", "a0", "a1")
	waitForLiveChannel(t, h, "uncapped", "v4000", "v2000", "v1000", "a0", "a1")
	body, err := h.metrics()
	if err != nil {
		t.Fatal(err)
	}
	if over := `open_origin_track_missing{channel="capped",track="v4000"}`; strings.Contains(string(body), over) {
		t.Errorf("the capped channel declares the rendition over its cap: %s is exported", over)
	}
	assertNoPullRefusals(t, h)

	// The PDT anchor is an inherited timeline: its arrivals are fetches, one per
	// object, so the two reference tracks' skews differ by the fetches' phase and
	// the node exports no A/V drift there (#1672). An absence read before the
	// reference tracks place would pass on a stage that reports, so each channel
	// is first held until every declared track has a skew: the drift is reported
	// in the pass that sets the second reference's.
	for channel, tracks := range map[string][]string{
		"capped":   {"v2000", "v1000", "a0", "a1"},
		"uncapped": {"v4000", "v2000", "v1000", "a0", "a1"},
	} {
		h.WaitFor(60*time.Second, channel+": every declared track to have placed a unit", func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, "", err
			}
			skews := ParseMetrics(body)
			for _, track := range tracks {
				if _, ok := skews[fmt.Sprintf(`open_origin_ingest_clock_skew_seconds{channel=%q,track=%q}`, channel, track)]; !ok {
					return false, string(body), nil
				}
			}
			return true, string(body), nil
		})
		series := fmt.Sprintf(`open_origin_av_drift_seconds{channel=%q}`, channel)
		if drift, present, _, err := h.metric(series); err != nil {
			t.Errorf("reading %s: %v", series, err)
		} else if present {
			t.Errorf("%s = %v on an hls-program-date-time channel, want absent: its arrivals "+
				"are fetches, not lip-sync (runbook A17)", series, drift)
		}
	}
	h.Close()
}

// TestAMissingSegmentCostsOnlyItsPosition is #1248's criterion 2, as the lead's
// decision 5 rewords it: a segment the origin answers 404 on every rendition is
// retried every T/2 until its position's deadline and given up, so
// open_origin_pull_fetch_failures_total{object="segment",reason="http-4xx"} moves
// by at least one per track and by no more than the attempts the deadline
// allows; the channel stays up, the input is never reported lost, nothing
// re-anchors, and the position is the only one each video track fills.
func TestAMissingSegmentCostsOnlyItsPosition(t *testing.T) {
	t.Parallel()
	// Sequence 30 ends about 40 s after the origin starts (its base is 24 s
	// back on an 8 s grid, segments are 2 s), past the channel's LIVE.
	const missing = 30
	master := startHLSOrigin(t, "-fault-404", fmt.Sprint(missing))
	h := pullHarness(t, pullDocument(master, map[string]int{"capped": 2_500_000}))
	// Each declaration names the faulted segment on one rendition and nothing
	// else: another object, another reason or another segment is a finding
	// (B4 of #1284's review). The packager declares nothing: a missing
	// segment's position is filled or concealed whole.
	// A request is named by its URI relative to the master, then the configured
	// master (#2405).
	renditions := map[string]string{"v2000": "video1", "v1000": "video2", "a0": "audio0", "a1": "audio1"}
	for track, rendition := range renditions {
		object := fmt.Sprintf("%s/%d.m4s", rendition, missing)
		h.expectsWarning(fmt.Sprintf(`object=segment reason=http-4xx detail="GET %s (master %s) answered 404"`,
			object, master), "the origin answers the faulted segment 404 on every attempt (-fault-404)")
		h.expectsWarning(fmt.Sprintf("track=%s object=%s master=%s", track, object, master),
			"the faulted segment is never served, so each track gives it up at its deadline")
	}

	tracks := []string{"v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "capped", tracks...)
	reanchors := readReanchors(t, h, "capped")
	// What each track had lost before the fault: a cold start on slate fills
	// positions of its own.
	lost := func(track string) float64 {
		return pullMetricSum(t, h, fmt.Sprintf(`open_origin_segments_filled_total{channel="capped",track=%q}`, track)) +
			pullMetricSum(t, h, fmt.Sprintf(`open_origin_segments_missed_deadline_total{channel="capped",track=%q}`, track))
	}
	before := map[string]float64{}
	for _, track := range tracks {
		before[track] = lost(track)
	}

	failures := `open_origin_pull_fetch_failures_total{channel="capped",input="origin",object="segment",reason="http-4xx"}`
	segment := strings.Replace(master, "master.m3u8", "video1/", 1) + fmt.Sprint(missing) + ".m4s"
	var given time.Time
	h.WaitFor(90*time.Second, "every track to give up the missing segment", func() (bool, string, error) {
		log := processText(h.node)
		if strings.Count(log, "an hls-pull segment was given up") >= 1 && given.IsZero() {
			given = time.Now()
		}
		value, _, body, err := h.metric(failures)
		// Each track asks at least once; give the slowest a target duration
		// after the first gives up.
		return err == nil && value >= float64(len(tracks)) && !given.IsZero() &&
			time.Since(given) > 4*time.Second, body, err
	})
	value, _, _, _ := h.metric(failures)
	// The deadline is 3·d past the segment's start (d = 2 s) and attempts are
	// T/2 apart with T at least 2 s: at most 3·d/(T/2) + 1 = 7 per track.
	if limit := float64(7 * len(tracks)); value > limit {
		t.Errorf("%s = %v for %s, past the %v attempts the deadline allows", failures, value, segment, limit)
	}
	if all := pullMetricSum(t, h, `open_origin_pull_fetch_failures_total{`); all != value {
		t.Errorf("fetch failures other than the faulted segment's 404s were counted: %v in all against %v", all, value)
	}
	log := processText(h.node)
	if given := strings.Count(log, "an hls-pull segment was given up"); given != len(tracks) {
		t.Errorf("%d segments were given up, want the faulted one on each of the %d tracks", given, len(tracks))
	}
	if strings.Contains(log, "the input went away; rebinding") {
		t.Error("a missing segment ended the input's session")
	}
	if after := readReanchors(t, h, "capped"); after != reanchors {
		t.Errorf("the channel re-anchored %v times across the missing segment", after-reanchors)
	}
	for track, was := range before {
		if cost := lost(track) - was; cost > 1 {
			t.Errorf("track %s lost %v positions, filled or missed, to one missing segment", track, cost)
		}
	}
	t.Logf("%s = %v", failures, value)
	h.Close()
}

// pdtStepAt is the media sequence the step lanes step the origin's PDT at:
// sequence 30 ends about 40 s after the origin starts, past the channel's LIVE
// (TestAMissingSegmentCostsOnlyItsPosition's arithmetic).
const pdtStepAt = 30

// pdtSteps are the channel's pdt.offset-changed rows, by track.
func pdtSteps(t *testing.T, h *Harness, channel string) map[string][]timelineRecord {
	t.Helper()
	steps := map[string][]timelineRecord{}
	for _, record := range timelineRecords(t, h) {
		if record.Channel == channel && record.Type == "pdt.offset-changed" {
			track, _ := record.Payload["track"].(string)
			steps[track] = append(steps[track], record)
		}
	}
	return steps
}

// intervalsOpened counts the channel's interval.opened rows.
func intervalsOpened(t *testing.T, h *Harness, channel string) int {
	t.Helper()
	opened := 0
	for _, record := range timelineRecords(t, h) {
		if record.Channel == channel && record.Type == "interval.opened" {
			opened++
		}
	}
	return opened
}

// waitForPDTSteps waits until every track has told a step and four of the
// origin's 2 s segments have followed it on every track, and returns the rows.
func waitForPDTSteps(t *testing.T, h *Harness, channel string, tracks []string) map[string][]timelineRecord {
	t.Helper()
	var steps map[string][]timelineRecord
	var told time.Time
	h.WaitFor(120*time.Second, "every track to tell its PDT step and four segments after it",
		func() (bool, string, error) {
			steps = pdtSteps(t, h, channel)
			for _, track := range tracks {
				if len(steps[track]) == 0 {
					return false, fmt.Sprintf("steps told: %v", steps), nil
				}
			}
			if told.IsZero() {
				told = time.Now()
			}
			return time.Since(told) > 8*time.Second, "", nil
		})
	return steps
}

// assertOneStepEach: every track told exactly one step, of want.
func assertOneStepEach(t *testing.T, steps map[string][]timelineRecord, tracks []string, want time.Duration) {
	t.Helper()
	for _, track := range tracks {
		if len(steps[track]) != 1 {
			t.Errorf("track %s told %d PDT steps, want one: %v", track, len(steps[track]), steps[track])
			continue
		}
		if step, _ := steps[track][0].Payload["step"].(float64); time.Duration(step) != want {
			t.Errorf("track %s's pdt.offset-changed has step %v, want %v", track, time.Duration(step), want)
		}
	}
}

// TestAForwardPDTStepLeavesItsLengthFilled is #1249's criterion 1, as the user
// decided it on 2026-10-23: the origin's PDT steps one segment forward on every
// rendition at once, with its tfdt running on (-fault-pdt-step). The media
// follows the PDT, each track tells one pdt.offset-changed of +d, and the
// channel opens no Interval and re-anchors nothing. Each video track's skipped
// position is the filler's: one filler span covers exactly [P−k, P) of it, P
// the position its step row names, and none of it is a missing span. The
// fixture's audio segments are 96256 ticks, so its one-segment gap straddles
// two positions, each holding some of its media: a position is never half
// filler, so neither is filled, and their concealment sums to k·d.
func TestAForwardPDTStepLeavesItsLengthFilled(t *testing.T) {
	t.Parallel()
	const k = 1
	const d = 2 * time.Second
	master := startHLSOrigin(t, "-fault-pdt-step", fmt.Sprint(k), "-fault-pdt-step-at", fmt.Sprint(pdtStepAt))
	h := pullHarness(t, pullDocument(master, map[string]int{"capped": 2_500_000}))
	h.expectsWarning("an hls-pull track's PDT stepped against its media",
		"-fault-pdt-step steps every rendition's PDT one segment forward (#1249)")
	video, audio := []string{"v2000", "v1000"}, []string{"a0", "a1"}
	tracks := append(slices.Clone(video), audio...)
	waitForLiveChannel(t, h, "capped", tracks...)

	counted := func(series, track string) float64 {
		return pullMetricSum(t, h, fmt.Sprintf(`%s{channel="capped",track=%q}`, series, track))
	}
	before := map[string][2]float64{}
	for _, track := range tracks {
		before[track] = [2]float64{counted("open_origin_segments_filled_total", track),
			counted("open_origin_segments_missed_deadline_total", track)}
	}
	if steps := pdtSteps(t, h, "capped"); len(steps) != 0 {
		t.Fatalf("a step was told before the readings were taken, so they straddle it: %v", steps)
	}
	intervals := intervalsOpened(t, h, "capped")
	reanchors := readReanchors(t, h, "capped")

	steps := waitForPDTSteps(t, h, "capped", tracks)
	assertOneStepEach(t, steps, tracks, k*d)
	events := pdtLaneEvents(t, h, "capped")
	for _, track := range tracks {
		if len(steps[track]) != 1 {
			continue
		}
		step := decodeRecord(t, steps[track][0]).(api.PDTOffsetChanged)
		at := func(position int64) time.Time { return time.Unix(0, 0).Add(time.Duration(position) * d).UTC() }
		var runs []output.FilledRun
		for _, run := range output.FilledRuns(events, step.ConfigID, step.Track) {
			if !run.To.Before(at(step.Position - k)) {
				runs = append(runs, run)
			}
		}
		filled := counted("open_origin_segments_filled_total", track) - before[track][0]
		missed := counted("open_origin_segments_missed_deadline_total", track) - before[track][1]
		if !slices.Contains(video, track) {
			var short time.Duration
			for _, event := range events {
				if row, ok := event.(api.SegmentConcealed); ok && row.Track == step.Track &&
					row.Position >= step.Position-k && row.Position <= step.Position {
					short += row.Shortfall
				}
			}
			// One AAC frame of the fixture, 1024 samples at 48 kHz.
			if frame := 1024 * time.Second / 48000; short < k*d-frame || short > k*d+frame {
				t.Errorf("track %s concealed %v across a forward step of %d, want %v within one frame", track, short,
					k, k*d)
			}
			if len(runs) != 0 || filled != 0 || missed != 0 {
				t.Errorf("track %s, whose every position across the step holds media, was filled %v (runs %v) "+
					"and missed %v positions", track, filled, runs, missed)
			}
			continue
		}
		want := output.FilledRun{SpanFrom: at(step.Position - k), From: at(step.Position - k), To: at(step.Position)}
		if len(runs) != 1 || runs[0] != want {
			t.Errorf("track %s's filler runs across a forward step of %d are %v, want exactly [%d, %d): %v",
				track, k, runs, step.Position-k, step.Position, want)
		}
		if filled != k || missed != 0 {
			t.Errorf("track %s filled %v and missed %v positions across a forward step of %d, want %d and 0",
				track, filled, missed, k, k)
		}
		for _, event := range events {
			if row, ok := event.(api.SegmentsMissing); ok && row.Track == step.Track &&
				row.From < step.Position && row.To > step.Position-k {
				t.Errorf("track %s's skipped position is a missing span: %+v", track, row)
			}
		}
	}
	if opened := intervalsOpened(t, h, "capped"); opened != intervals {
		t.Errorf("the channel opened %d Intervals across a PDT step, want none", opened-intervals)
	}
	if after := readReanchors(t, h, "capped"); after != reanchors {
		t.Errorf("the channel re-anchored %v times across a PDT step", after-reanchors)
	}
	h.Close()
}

// pdtLaneEvents is the channel's filler, missing and concealed rows, decoded,
// in log order: what output.FilledRuns and the step lanes read.
func pdtLaneEvents(t *testing.T, h *Harness, channel string) []api.TimelineEvent {
	t.Helper()
	var events []api.TimelineEvent
	for _, record := range timelineRecords(t, h) {
		switch record.Type {
		case "filler.opened", "filler.closed", "segments.missing", "segment.concealed":
			if record.Channel == channel {
				events = append(events, decodeRecord(t, record))
			}
		}
	}
	return events
}

// decodeRecord is a timeline record as its frozen type.
func decodeRecord(t *testing.T, record timelineRecord) api.TimelineEvent {
	t.Helper()
	raw, err := json.Marshal(record.Payload)
	if err != nil {
		t.Fatal(err)
	}
	event, err := api.UnmarshalEvent(api.EventType(record.Type), raw)
	if err != nil {
		t.Fatalf("a %s row did not decode: %v", record.Type, err)
	}
	return event
}

// TestABackwardPDTStepDropsOnlyTheOverlap is #1249's criterion 2 at a step of
// two segments (#1342): the origin's PDT steps two segments back on every
// rendition. The first two segments at the new offset land on positions each
// track already offered, so their units, and no others, are dropped and counted
// on the hls-pull edge: a video segment's 50 frames (2 s at 25 fps) each, and
// an audio segment's 94 each (96256 ticks of 1024-sample frames; the third
// segment starts past what was offered). Each track tells one
// pdt.offset-changed of −2·d. The channel is judged on its origin's edge,
// which stood still for the 2·d, so the 3·d with nothing new is neither late
// nor silent: it stays LIVE, fills no position and opens no Interval. On the
// wall clock every segment after the step was late and the channel stayed on
// filler.
func TestABackwardPDTStepDropsOnlyTheOverlap(t *testing.T) {
	t.Parallel()
	backwardStepLane(t, 2)
}

// TestABackwardPDTStepOnALateListingOriginStaysLive is the same lane at a step
// of one segment on an origin that lists each segment 2.4 s (1.2·d) after its
// end, SVT's shape (#1342): in time by the 2·d grace before the step, and on the
// wall clock late by 0.4 s after it, every segment, for as long as the step
// lasted. Judged on the origin's edge, the step costs only its overlap.
func TestABackwardPDTStepOnALateListingOriginStaysLive(t *testing.T) {
	t.Parallel()
	backwardStepLane(t, 1, "-fault-listing-delay", "2.4s")
}

// backwardStepLane steps the origin's PDT k segments back at pdtStepAt and
// asserts the overlap dropped, one step told per track, and the channel LIVE
// with no filled position, no missed deadline and no Interval opened.
func backwardStepLane(t *testing.T, k int, extra ...string) {
	t.Helper()
	const d = 2 * time.Second
	master := startHLSOrigin(t, append([]string{"-fault-pdt-step", fmt.Sprint(-k), "-fault-pdt-step-at",
		fmt.Sprint(pdtStepAt)}, extra...)...)
	h := pullHarness(t, pullDocument(master, map[string]int{"capped": 2_500_000}))
	h.expectsWarning("an hls-pull track's PDT stepped against its media",
		"-fault-pdt-step steps every rendition's PDT back (#1249)")
	h.expectsWarning("an hls-pull segment repeats media the track already offered",
		"the segments after a backward step land on media each track already offered (#1249)")
	h.expectsDiscards("hls-pull", "the backward step's overlap repeats media each track already offered, "+
		"counted on the input's edge (ADR-0015 behaviour 1); its size is asserted per track below")
	tracks := []string{"v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "capped", tracks...)

	counted := func(series, track string) float64 {
		return pullMetricSum(t, h, fmt.Sprintf(`%s{channel="capped",track=%q}`, series, track))
	}
	edge := func(track string) float64 {
		return pullMetricSum(t, h, fmt.Sprintf(`open_origin_dropped_units_total{channel="capped",edge="hls-pull",track=%q}`,
			track))
	}
	before := map[string][3]float64{}
	for _, track := range tracks {
		before[track] = [3]float64{edge(track), counted("open_origin_segments_filled_total", track),
			counted("open_origin_segments_missed_deadline_total", track)}
	}
	if steps := pdtSteps(t, h, "capped"); len(steps) != 0 {
		t.Fatalf("a step was told before the readings were taken, so they straddle it: %v", steps)
	}
	intervals := intervalsOpened(t, h, "capped")

	steps := waitForPDTSteps(t, h, "capped", tracks)
	assertOneStepEach(t, steps, tracks, -time.Duration(k)*d)
	perSegment := map[string]float64{"v2000": 50, "v1000": 50, "a0": 94, "a1": 94}
	// A track may give up the step's first repeat at its deadline, which the
	// step moved back to about the instant it is listed (#1361, expected by the
	// user's decision of 2026-10-26): it tells the step one position later than
	// the first track to tell it, and drops one segment's units fewer. Only the
	// first can race: by the second the Frontier has moved by the step. The last
	// track to list the step is judged on a Frontier it moved, so the first
	// position told is the step's own, and a track losing both repeats, or every
	// track losing one, fails the count or the bound.
	told := map[string]int64{}
	var first int64
	for _, track := range tracks {
		if len(steps[track]) > 0 {
			told[track] = decodeRecord(t, steps[track][0]).(api.PDTOffsetChanged).Position
			if len(told) == 1 || told[track] < first {
				first = told[track]
			}
		}
	}
	for _, track := range tracks {
		later := told[track] - first
		if later > 1 {
			t.Errorf("track %s told the backward step %d positions after the first track, want at most one "+
				"(only the step's first repeat may be given up)", track, later)
		}
		overlap := int64(k) - later
		if got, want := edge(track)-before[track][0], float64(overlap)*perSegment[track]; got != want {
			t.Errorf("track %s dropped %v units on the hls-pull edge across a backward step of %d told %d "+
				"positions after the first, want its overlapping segments' %v", track, got, k, told[track]-first, want)
		}
		if filled := counted("open_origin_segments_filled_total", track) - before[track][1]; filled != 0 {
			t.Errorf("track %s filled %v positions after a backward step of %d, want none", track, filled, k)
		}
		if missed := counted("open_origin_segments_missed_deadline_total", track) - before[track][2]; missed != 0 {
			t.Errorf("track %s missed %v deadlines after a backward step of %d, want none", track, missed, k)
		}
	}
	if opened := intervalsOpened(t, h, "capped"); opened != intervals {
		t.Errorf("the channel opened %d Intervals across a PDT step, want none", opened-intervals)
	}
	for _, record := range timelineRecords(t, h) {
		if record.Channel == "capped" && record.Type == "state.change" && record.At.After(steps["v2000"][0].At) {
			t.Errorf("the channel changed state after the backward step: %v", record.Payload)
		}
	}
	if body := mustScrape(t, h); !strings.Contains(string(body), `open_origin_channel_state{channel="capped",state="LIVE"} 1`) {
		t.Errorf("the channel is not LIVE after a backward step: %s", channelStates(string(body)))
	}
	h.Close()
}

// TestAForwardStepAfterABackwardOneLeavesItsLengthFilled is B1 of #1342's
// design review: the origin's PDT steps two segments back, the channel runs
// 2·d behind the wall clock, and ten segments later the origin steps it forward
// again (-fault-pdt-step-until). The forward step's clock move reaches the
// packager only behind each track's stepped media, so each video track's two
// skipped positions are the filler's, exactly [P−2, P), and none is a missing
// span or a missed deadline, as on a channel that never stepped back.
func TestAForwardStepAfterABackwardOneLeavesItsLengthFilled(t *testing.T) {
	t.Parallel()
	const k = 2
	const d = 2 * time.Second
	master := startHLSOrigin(t, "-fault-pdt-step", fmt.Sprint(-k), "-fault-pdt-step-at", fmt.Sprint(pdtStepAt),
		"-fault-pdt-step-until", fmt.Sprint(pdtStepAt+10))
	h := pullHarness(t, pullDocument(master, map[string]int{"capped": 2_500_000}))
	h.expectsWarning("an hls-pull track's PDT stepped against its media",
		"-fault-pdt-step steps every rendition's PDT back and -fault-pdt-step-until forward again (#1342)")
	h.expectsWarning("an hls-pull segment repeats media the track already offered",
		"the segments after the backward step land on media each track already offered (#1249)")
	h.expectsDiscards("hls-pull", "the backward step's overlap, counted on the input's edge (ADR-0015 behaviour 1)")
	video, audio := []string{"v2000", "v1000"}, []string{"a0", "a1"}
	tracks := append(slices.Clone(video), audio...)
	waitForLiveChannel(t, h, "capped", tracks...)

	counted := func(series, track string) float64 {
		return pullMetricSum(t, h, fmt.Sprintf(`%s{channel="capped",track=%q}`, series, track))
	}
	missedBefore := map[string]float64{}
	for _, track := range tracks {
		missedBefore[track] = counted("open_origin_segments_missed_deadline_total", track)
	}
	var steps map[string][]timelineRecord
	h.WaitFor(150*time.Second, "every track to tell both PDT steps and four segments after the second",
		func() (bool, string, error) {
			steps = pdtSteps(t, h, "capped")
			for _, track := range tracks {
				if len(steps[track]) < 2 {
					return false, fmt.Sprintf("steps told: %v", steps), nil
				}
			}
			return time.Since(steps[tracks[0]][1].At) > 8*time.Second, "", nil
		})
	events := pdtLaneEvents(t, h, "capped")
	at := func(position int64) time.Time { return time.Unix(0, 0).Add(time.Duration(position) * d).UTC() }
	for _, track := range tracks {
		if len(steps[track]) != 2 {
			t.Errorf("track %s told %d PDT steps, want two: %v", track, len(steps[track]), steps[track])
			continue
		}
		forward := decodeRecord(t, steps[track][1]).(api.PDTOffsetChanged)
		if forward.Step != k*d {
			t.Errorf("track %s's second step is %v, want %v", track, forward.Step, k*d)
		}
		if missed := counted("open_origin_segments_missed_deadline_total", track) - missedBefore[track]; missed != 0 {
			t.Errorf("track %s missed %v deadlines across the two steps, want none", track, missed)
		}
		for _, event := range events {
			if row, ok := event.(api.SegmentsMissing); ok && row.Track == forward.Track &&
				row.From < forward.Position && row.To > forward.Position-k {
				t.Errorf("track %s's skipped position is a missing span: %+v", track, row)
			}
		}
		if !slices.Contains(video, track) {
			continue
		}
		var runs []output.FilledRun
		for _, run := range output.FilledRuns(events, forward.ConfigID, forward.Track) {
			if !run.To.Before(at(forward.Position - k)) {
				runs = append(runs, run)
			}
		}
		want := output.FilledRun{SpanFrom: at(forward.Position - k), From: at(forward.Position - k),
			To: at(forward.Position)}
		if len(runs) != 1 || runs[0] != want {
			t.Errorf("track %s's filler runs across the forward step are %v, want exactly [%d, %d): %v",
				track, runs, forward.Position-k, forward.Position, want)
		}
	}
	h.Close()
}

// outageOrigin stands in front of an HLS origin and answers every request 503
// while down: an origin the node cannot be served by, for as long as the lane
// says.
type outageOrigin struct {
	proxy *httputil.ReverseProxy
	down  atomic.Bool
}

func (o *outageOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if o.down.Load() {
		http.Error(w, "the lane's origin outage", http.StatusServiceUnavailable)
		return
	}
	o.proxy.ServeHTTP(w, r)
}

// TestAnUnreachableOriginFillsAndRecovers is #1249's criterion 5: the origin
// answers nothing usable for 20 s, past three target durations on every track,
// so every track goes idle, the input is reported lost as playlist.unreachable
// and the channel fills; when the origin answers again a track delivers, the
// input is reported back as playlist.recovered, and the channel returns LIVE.
// The session is never torn down for it.
func TestAnUnreachableOriginFillsAndRecovers(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second
	upstream, err := url.Parse(startHLSOrigin(t))
	if err != nil {
		t.Fatal(err)
	}
	// To the origin's root: a proxy to the master's URL joins its path with
	// the request's, and the node's GET of the master would ask for it twice
	// over (B1 of #1307's review).
	origin := &outageOrigin{proxy: httputil.NewSingleHostReverseProxy(&url.URL{Scheme: upstream.Scheme,
		Host: upstream.Host})}
	server := httptest.NewServer(origin)
	t.Cleanup(server.Close)
	h := pullHarness(t, pullDocument(server.URL+upstream.Path, map[string]int{"capped": 2_500_000}))
	const gone = "every track of an hls-pull input was served nothing for its idle timeout"
	for _, warning := range []string{
		"an hls-pull request was not served by the origin",
		"an hls-pull track was served nothing for its idle timeout",
		gone,
		"an hls-pull segment was given up at its position's deadline",
	} {
		h.expectsWarning(warning, "the lane's origin answers 503 for 20 s (#1249)")
	}
	h.expectsDiscards("hls-pull", "a segment listed before the outage and fetched after its deadline once the "+
		"origin answers again is counted late on the input's edge")
	h.expectsFillerReturnDiscards(anyAmount, "the outage fills the channel, and the media that returns for "+
		"positions the fill already wrote is dropped")
	tracks := []string{"v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "capped", tracks...)
	logFrom := len(processText(h.node))
	before := pullMetricSum(t, h, `open_origin_ingest_refusals_total{reason="idle",transport="hls-pull"}`)
	// The outage starts after the first read and a clean run: nothing failed
	// or was idle before the cut, so every count below is the outage's.
	if failed := pullMetricSum(t, h, `open_origin_pull_fetch_failures_total{`); failed != 0 || before != 0 {
		t.Fatalf("before the outage %v requests failed and %v tracks were idle, want none", failed, before)
	}

	origin.down.Store(true)
	cut := time.Now()
	h.WaitFor(outage, "the channel to FILLER with the origin down", func() (bool, string, error) {
		body := mustScrape(t, h)
		return strings.Contains(string(body), `open_origin_channel_state{channel="capped",state="FILLER"} 1`),
			channelStates(string(body)), nil
	})
	h.WaitFor(outage, "the input reported gone", func() (bool, string, error) {
		log := processText(h.node)[logFrom:]
		return strings.Contains(log, gone), "", nil
	})
	if rest := outage - time.Since(cut); rest > 0 {
		time.Sleep(rest)
	}
	origin.down.Store(false)
	h.WaitFor(60*time.Second, "the channel back to LIVE once the origin answers", func() (bool, string, error) {
		body := mustScrape(t, h)
		return strings.Contains(string(body), `open_origin_channel_state{channel="capped",state="LIVE"} 1`),
			channelStates(string(body)), nil
	})

	window := processText(h.node)[logFrom:]
	if got := strings.Count(window, gone); got != 1 {
		t.Errorf("the input was reported gone %d times across one outage, want once", got)
	}
	if !strings.Contains(window, "an hls-pull input delivers again") {
		t.Error("the input was never reported back")
	}
	if strings.Contains(window, "the input went away; rebinding") {
		t.Error("the outage tore the session down and rebound it")
	}
	if got := pullMetricSum(t, h, `open_origin_ingest_refusals_total{reason="idle",transport="hls-pull"}`) - before; got != float64(len(tracks)) {
		t.Errorf("%v tracks were counted idle across one outage, want each of the %d once", got, len(tracks))
	}
	h.Close()
}

// slowOrigin stands in front of an HLS origin and, while slow, holds every
// segment request for delay before passing it on: an origin that answers late,
// but in time.
type slowOrigin struct {
	proxy *httputil.ReverseProxy
	slow  atomic.Bool
	delay time.Duration
}

func (o *slowOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if o.slow.Load() && strings.HasSuffix(r.URL.Path, ".m4s") {
		select {
		case <-time.After(o.delay):
		case <-r.Context().Done():
			return
		}
	}
	o.proxy.ServeHTTP(w, r)
}

// TestASlowButInTimeOriginIsDelivered is #1325: an origin that holds every
// segment's answer past half its target duration, and well inside the
// position's deadline, is waited for. Every position the slow span covers is
// delivered on every track: none is filled or missed, no request is counted
// failed, and none is given up or completes late.
func TestASlowButInTimeOriginIsDelivered(t *testing.T) {
	t.Parallel()
	// The origin's EXT-X-TARGETDURATION and EXTINF are both 2 s; its answers
	// come 3/4 of T late, past the T/2 a request was once held to. A segment is
	// listed at its end and its deadline is 2·d after that; it is requested 0
	// to T/2 after it is listed, so its answer lands with 3·d/4 to 5·d/4 to spare.
	const (
		target = 2 * time.Second
		span   = 5 * target
	)
	upstream, err := url.Parse(startHLSOrigin(t))
	if err != nil {
		t.Fatal(err)
	}
	origin := &slowOrigin{delay: 3 * target / 4, proxy: httputil.NewSingleHostReverseProxy(&url.URL{
		Scheme: upstream.Scheme, Host: upstream.Host})}
	server := httptest.NewServer(origin)
	t.Cleanup(server.Close)
	h := pullHarness(t, pullDocument(server.URL+upstream.Path, map[string]int{"capped": 2_500_000}))
	tracks := []string{"v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "capped", tracks...)

	counts := func(track string) (produced, lost float64) {
		series := func(name string) float64 {
			return pullMetricSum(t, h, fmt.Sprintf(`%s{channel="capped",track=%q}`, name, track))
		}
		return series("open_origin_segments_produced_total"),
			series("open_origin_segments_filled_total") + series("open_origin_segments_missed_deadline_total")
	}
	produced, lost := map[string]float64{}, map[string]float64{}
	for _, track := range tracks {
		produced[track], lost[track] = counts(track)
	}
	failed := pullMetricSum(t, h, `open_origin_pull_fetch_failures_total{`)
	logFrom := len(processText(h.node))

	origin.slow.Store(true)
	time.Sleep(span)

	if after := pullMetricSum(t, h, `open_origin_pull_fetch_failures_total{`); after != failed {
		t.Errorf("%v requests to an origin that answered every one in time were counted failed", after-failed)
	}
	window := processText(h.node)[logFrom:]
	for _, line := range []string{"an hls-pull request was not served", "an hls-pull segment was given up",
		"an hls-pull segment completed after its position's deadline"} {
		if got := strings.Count(window, line); got != 0 {
			t.Errorf("%q was said %d times while the origin answered in time", line, got)
		}
	}
	for _, track := range tracks {
		nowProduced, nowLost := counts(track)
		delivered := nowProduced - produced[track] - (nowLost - lost[track])
		t.Logf("%s across %v of answers %v late: %v produced, %v delivered, %v filled or missed", track, span,
			origin.delay, nowProduced-produced[track], delivered, nowLost-lost[track])
		if nowLost != lost[track] {
			t.Errorf("track %s lost %v positions to an origin that answered in time", track, nowLost-lost[track])
		}
		// The span's positions bar the one in flight at each end.
		if want := float64(span/target) - 2; delivered < want {
			t.Errorf("track %s delivered %v positions across %v, want at least %v", track, delivered, span, want)
		}
	}
	h.Close()
}

// pullMetricSum sums every series whose text starts with prefix.
func pullMetricSum(t *testing.T, h *Harness, prefix string) float64 {
	t.Helper()
	body, err := h.metrics()
	if err != nil {
		t.Fatal(err)
	}
	sum, err := sumByPrefix(ParseMetrics(body), prefix)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// sumByPrefix sums the series whose text starts with prefix. It refuses a
// prefix on open_origin_reanchors_total: the node sorts that series' labels, so
// cause comes before channel and a channel-first prefix matches nothing, which
// reads as zero re-anchors whatever the node did (#1457). Use reanchorsOf.
func sumByPrefix(values map[string]float64, prefix string) (float64, error) {
	if strings.HasPrefix(prefix, "open_origin_reanchors_total") {
		return 0, fmt.Errorf("prefix %q cannot match the labelled series, use reanchorsOf", prefix)
	}
	sum := 0.0
	for name, value := range values {
		if strings.HasPrefix(name, prefix) {
			sum += value
		}
	}
	return sum, nil
}

// assertNoPullRefusals: a clean origin refuses nothing it serves.
func assertNoPullRefusals(t *testing.T, h *Harness) {
	t.Helper()
	if refused := pullMetricSum(t, h, `open_origin_ingest_refusals_total{`); refused != 0 {
		body, _ := h.metrics()
		t.Fatalf("a clean origin was refused %v times\n%s", refused, body)
	}
}
