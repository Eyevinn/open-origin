package monitor

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// MON-11 exists because request histograms show green while a channel is dead, so
// the tests that matter here are the two that make a dead channel visible:
// freshness moves with the clock, and it is absent rather than zero before the first
// segment. "Absent" is the harder half — a zero reads as "perfectly fresh", which
// is precisely the wrong thing to page on.

var healthEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

func TestFreshnessIsAbsentBeforeATracksFirstSegment(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	health.Channel("ch-a")

	exported := scrape(t, health)
	if strings.Contains(exported, "open_origin_segment_freshness_seconds") {
		t.Errorf("a channel that has produced nothing exports a freshness series:\n%s", exported)
	}
	// The state series is the opposite rule: every value gets one, so "is anything
	// degraded" is a query that does not depend on whether the state has ever been
	// reached.
	for _, state := range AllChannelStates() {
		if !strings.Contains(exported, `state="`+string(state)+`"`) {
			t.Errorf("the state %s has no series:\n%s", state, exported)
		}
	}
}

func TestFreshnessIsMeasuredAgainstTheInjectedClock(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	reporter := health.Channel("ch-a")
	reporter.SegmentProduced("v720", 42, healthEpoch)
	reporter.State(ChannelLive)

	// Immediately after a completion the freshness is zero, on the scripted clock
	// rather than on however long the test took to get here.
	if got := gauge(t, health, "open_origin_segment_freshness_seconds"); got != 0 {
		t.Errorf("freshness immediately after a segment = %v, want 0", got)
	}

	clock.Advance(3 * time.Second)
	if got := gauge(t, health, "open_origin_segment_freshness_seconds"); got != 3 {
		t.Errorf("freshness three scripted seconds later = %v, want 3", got)
	}

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_channel_state{channel="ch-a",state="LIVE"} 1`) {
		t.Errorf("the channel does not report LIVE:\n%s", exported)
	}
	if !strings.Contains(exported, `open_origin_segments_produced_total{channel="ch-a",track="v720"} 1`) {
		t.Errorf("the production counter did not move:\n%s", exported)
	}
}

// TestAReporterSurvivesARestart: a supervised rebuild asks for the channel's handle
// again, and the channel's series continue rather than resetting — a restart is not
// a new channel.
func TestAReporterSurvivesARestart(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))

	health.Channel("ch-a").SegmentProduced("v720", 1, healthEpoch)
	health.Channel("ch-a").SegmentProduced("v720", 2, healthEpoch)

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_segments_produced_total{channel="ch-a",track="v720"} 2`) {
		t.Errorf("the counter reset across a rebuild:\n%s", exported)
	}
}

// TestTheDeliveryMiddlewareLabelsByRouteClass is MON-2 on the public listener: what
// was asked for, over which protocol, with which answer.
func TestTheDeliveryMiddlewareLabelsByRouteClass(t *testing.T) {
	metrics := NewMetrics()
	clock := timing.NewScriptedClock(healthEpoch)

	handler := metrics.Delivery(clock, KindManifest, api.ProtocolDASH)(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/manifest.mpd", nil))

	exported := exposition(t, metrics)
	if !strings.Contains(exported, `open_origin_delivery_requests_total{code="200",kind="manifest",protocol="dash"}`) {
		t.Errorf("the delivery counter is not labelled by route class:\n%s", exported)
	}
}

// --- fixtures -------------------------------------------------------------

// scrape renders the health collector's series as the text exposition format, which
// is what an operator actually reads.
func scrape(t *testing.T, health *Health) string {
	t.Helper()

	metrics := NewMetrics()
	metrics.RegisterHealth(health)
	return exposition(t, metrics)
}

// exposition serves /metrics and returns the body, which is what a scrape actually
// reads. Going through the route rather than through the registry directly keeps the
// test on the same side of the seam an operator is on — and it needs no dependency
// this module does not already have.
func exposition(t *testing.T, metrics *Metrics) string {
	t.Helper()

	handler := promhttp.HandlerFor(metrics.Registry(), promhttp.HandlerOpts{})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if response.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d", response.Code)
	}
	return response.Body.String()
}

// gauge reads one series' value out of the exposition text. It parses rather than
// reaching into the collector, so the test sees what Prometheus sees.
func gauge(t *testing.T, health *Health, name string) float64 {
	t.Helper()

	for line := range strings.SplitSeq(scrape(t, health), "\n") {
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("cannot read a value out of %q", line)
		}
		value, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			t.Fatalf("parsing %q: %v", fields[1], err)
		}
		return value
	}
	t.Fatalf("no %s series was exported", name)
	return 0
}

// TestARefusedSpanIsCountedPerTrack: the packager drops a span the archive would
// not take rather than failing the stage, so this counter is the only evidence the
// span existed. Absent until the first refusal, for the same reason freshness is —
// a zero on every healthy track buries the one channel that is losing spans.
func TestARefusedSpanIsCountedPerTrack(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	reporter := health.Channel("ch-a")
	if exported := scrape(t, health); strings.Contains(exported, "open_origin_segments_refused_total") {
		t.Errorf("a channel that has refused nothing exports a refusal series:\n%s", exported)
	}

	reporter.SegmentRefused("v720", 893352601, errors.New("store: segment numbers are strictly monotonic"))
	reporter.SegmentRefused("v720", 893352602, errors.New("store: this key already holds different bytes"))
	reporter.SegmentProduced("a-main", 893352601, healthEpoch)

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_segments_refused_total{channel="ch-a",track="v720"} 2`) {
		t.Errorf("the refusal counter did not move for v720:\n%s", exported)
	}
	if strings.Contains(exported, `open_origin_segments_refused_total{channel="ch-a",track="a-main"}`) {
		t.Errorf("a healthy track grew a refusal series:\n%s", exported)
	}
}

// TestAMissingTrackIsNamedRatherThanImplied: the channel state says a ladder is
// degraded, which is the alert. Which rendition stopped is the next question, and
// the answer has to be a series rather than a log line an operator has to go find.
func TestAMissingTrackIsNamedRatherThanImplied(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	reporter := health.Channel("ch-a")
	for _, track := range []api.TrackID{"v1080", "v540", "a-main"} {
		reporter.TrackMissing(track, false)
	}

	// A present track carries a zero, unlike freshness. The declared track set is
	// known the moment a Configuration opens, so "is any track missing on this
	// node" must not be a query that depends on whether one ever was.
	exported := scrape(t, health)
	for _, track := range []string{"v1080", "v540", "a-main"} {
		if !strings.Contains(exported, `open_origin_track_missing{channel="ch-a",track="`+track+`"} 0`) {
			t.Errorf("track %s has no series while it is producing:\n%s", track, exported)
		}
	}

	reporter.TrackMissing("v540", true)
	reporter.State(ChannelDegraded)

	exported = scrape(t, health)
	if !strings.Contains(exported, `open_origin_track_missing{channel="ch-a",track="v540"} 1`) {
		t.Errorf("the lost rendition is not flagged:\n%s", exported)
	}
	if !strings.Contains(exported, `open_origin_track_missing{channel="ch-a",track="v1080"} 0`) {
		t.Errorf("a healthy rendition was flagged with its neighbour:\n%s", exported)
	}
	if !strings.Contains(exported, `open_origin_channel_state{channel="ch-a",state="DEGRADED"} 1`) {
		t.Errorf("the channel does not report DEGRADED:\n%s", exported)
	}

	// And back: a rendition that resumes clears its own flag, because a gauge that
	// only ever went up would make every recovered channel look broken.
	reporter.TrackMissing("v540", false)
	reporter.State(ChannelLive)
	if exported = scrape(t, health); !strings.Contains(
		exported, `open_origin_track_missing{channel="ch-a",track="v540"} 0`) {
		t.Errorf("a resumed rendition stayed flagged:\n%s", exported)
	}
}

// TestArrivalTimeAnchoringIsFlaggedAsNonDeterministic is ADR-0002's requirement,
// and the reason it is a metric rather than a log line: the question it answers is
// "which of this node's channels can participate in a byte-identical or
// dual-writer scenario", which is a question about a fleet at a moment.
//
// The cmaf-ingest-tfdt reading was 1 here until ING-14 landed, because every
// anchor this build accepted was arrival time. It is 0 now, and present at 0:
// that channel's position is the encoder's own tfdt over d, so a 1 on it would
// be a channel that declared the deterministic anchor and is not running on it —
// which is the only reading of this series that is a fault (docs/runbook.md
// section 6).
func TestArrivalTimeAnchoringIsFlaggedAsNonDeterministic(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	arrival := health.Channel("ch-arrival")
	inband := health.Channel("ch-inband")

	// Before a generation opens there is no anchor, so there is no series: a zero
	// would claim the channel's numbering is reproducible before any numbering has
	// happened.
	if exported := scrape(t, health); strings.Contains(
		exported, "open_origin_channel_anchor_nondeterministic") {
		t.Errorf("a channel with no anchor exports an anchor series:\n%s", exported)
	}

	arrival.Anchored(config.AnchorArrivalTime, false)
	inband.Anchored(config.AnchorCMAFIngestTfdt, true)

	exported := scrape(t, health)
	for _, row := range []struct {
		channel string
		source  string
		want    string
	}{
		{channel: "ch-arrival", source: config.AnchorArrivalTime, want: "1"},
		{channel: "ch-inband", source: config.AnchorCMAFIngestTfdt, want: "0"},
	} {
		// The label says what was declared and the reading says what the build
		// did with it, which is why a third row is not needed here and a fault
		// *is* expressible: a channel reporting the deterministic word with
		// determinism off reads 1 under that label (docs/runbook.md A25).
		line := fmt.Sprintf(
			`open_origin_channel_anchor_nondeterministic{channel=%q,source=%q} %s`,
			row.channel, row.source, row.want)
		if !strings.Contains(exported, line) {
			t.Errorf("%s is missing; the series must be present for both sources, and %q is the "+
				"reading that says whether the channel can be byte-identical:\n%s",
				line, row.want, exported)
		}
	}
}

// TestAnImplausiblePTSIsCountedPerTrack: the plausibility clamp in
// internal/timing drops a unit rather than packaging it, and this counter is
// the only evidence that happened — the same shape SegmentRefused already has
// for the store's own version of the same story.
func TestAnImplausiblePTSIsCountedPerTrack(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	reporter := health.Channel("ch-a")
	if exported := scrape(t, health); strings.Contains(exported, "open_origin_pts_implausible_total") {
		t.Errorf("a channel that has refused nothing exports an implausibility series:\n%s", exported)
	}

	reporter.PTSImplausible("v720", 893627961)
	reporter.PTSImplausible("v720", 893627962)
	reporter.SegmentProduced("a-main", 1, healthEpoch)

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_pts_implausible_total{channel="ch-a",track="v720"} 2`) {
		t.Errorf("the implausibility counter did not move for v720:\n%s", exported)
	}
	if strings.Contains(exported, `open_origin_pts_implausible_total{channel="ch-a",track="a-main"}`) {
		t.Errorf("a healthy track grew an implausibility series:\n%s", exported)
	}
}

// TestUnanchorableMediaIsCountedApartFromImplausibleTimestamps is dev-233's
// counter split, from the side an operator reads it: the two series answer
// opposite questions about the same dropped unit — "the feed's timestamps are
// wrong" against "the feed is fine and this node could not use it" — so a
// channel losing media to the second must not appear to be losing it to the
// first.
func TestUnanchorableMediaIsCountedApartFromImplausibleTimestamps(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	reporter := health.Channel("ch-a")
	if exported := scrape(t, health); strings.Contains(exported, "open_origin_units_unanchorable_total") {
		t.Errorf("a channel that has refused nothing exports an unanchorable series:\n%s", exported)
	}

	reporter.UnitsUnanchorable("a-main", 893627961)
	reporter.UnitsUnanchorable("a-main", 893627962)
	reporter.PTSImplausible("v720", 893627961)

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_units_unanchorable_total{channel="ch-a",reason="off-map",track="a-main"} 2`) {
		t.Errorf("the unanchorable counter did not move for a-main:\n%s", exported)
	}
	if strings.Contains(exported, `open_origin_units_unanchorable_total{channel="ch-a",reason="gop-off-grid"`) {
		t.Errorf("a unit dropped off the map was also counted as a GOP refusal:\n%s", exported)
	}
	if strings.Contains(exported, `open_origin_pts_implausible_total{channel="ch-a",track="a-main"}`) {
		t.Errorf("media this node could not anchor was also counted as an implausible "+
			"timestamp, which sends an operator to look at a working encoder:\n%s", exported)
	}
	if strings.Contains(exported, `open_origin_units_unanchorable_total{channel="ch-a",reason="off-map",track="v720"}`) {
		t.Errorf("an implausible timestamp was also counted as unanchorable media:\n%s", exported)
	}
}

// TestAGOPRefusalIsCountedUnderItsOwnReason is dev-1640's registry row: the GOP
// refusal (TIME-9) counts on the unanchorable series under reason="gop-off-grid",
// one per refusal, beside and apart from the off-map drops A26 reads, with the
// label set and help text an operator queries by.
func TestAGOPRefusalIsCountedUnderItsOwnReason(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")
	reporter.GOPOffGrid("v720")
	reporter.UnitsUnanchorable("a-main", 893627961)

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_units_unanchorable_total{channel="ch-a",reason="gop-off-grid",track="v720"} 1`,
		`open_origin_units_unanchorable_total{channel="ch-a",reason="off-map",track="a-main"} 1`,
		`reason="gop-off-grid" is another refusal`,
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("the scrape does not carry %s:\n%s", want, exported)
		}
	}
	for _, unwanted := range []string{
		`open_origin_units_unanchorable_total{channel="ch-a",reason="off-map",track="v720"}`,
		`open_origin_units_unanchorable_total{channel="ch-a",reason="gop-off-grid",track="a-main"}`,
	} {
		if strings.Contains(exported, unwanted) {
			t.Errorf("one reason was counted as the other: %s is in the scrape:\n%s", unwanted, exported)
		}
	}
}

// TestASegmentMissedByDeadlineIsCountedPerTrack: PKG-5's deadline backstop
// completes a stalled segment short, and this counter is the honest reading of
// a timer that actually fired.
func TestASegmentMissedByDeadlineIsCountedPerTrack(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	reporter := health.Channel("ch-a")
	reporter.SegmentMissed("v540", 42)

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_segments_missed_deadline_total{channel="ch-a",track="v540"} 1`) {
		t.Errorf("the missed-deadline counter did not move for v540:\n%s", exported)
	}
}

// TestTheReanchorHelpNamesNoPTSWrap: a 33-bit PTS wrap continues the Interval
// (dev-1061), so the cause list on /metrics must not offer it as a break (dev-1067).
func TestTheReanchorHelpNamesNoPTSWrap(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.Channel("ch-a")
	exported := scrape(t, health)
	for _, line := range strings.Split(exported, "\n") {
		if strings.HasPrefix(line, "# HELP open_origin_reanchors_total") {
			if strings.Contains(line, "PTS wrap") {
				t.Errorf("the re-anchor HELP lists a PTS wrap as a cause: %s", line)
			}
			return
		}
	}
	t.Fatalf("no HELP line for open_origin_reanchors_total:\n%s", exported)
}

// TestAReanchorMovesTheChannelScopedCounter: a re-anchor is the channel's
// Interval boundary rather than a fact about one rendition, so the counter it
// moves carries no track label. It carries the cause (dev-759), every cause is
// exported from zero, and a re-anchor moves only its own.
func TestAReanchorMovesTheChannelScopedCounter(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	reporter := health.Channel("ch-a")
	exported := scrape(t, health)
	for _, cause := range timing.ReanchorCauses() {
		series := `open_origin_reanchors_total{cause="` + string(cause) + `",channel="ch-a"} 0`
		if !strings.Contains(exported, series) {
			t.Errorf("a channel that has never re-anchored does not export %s:\n%s", series, exported)
		}
	}
	if strings.Contains(exported, `cause="unknown"`) {
		t.Errorf("a channel exports cause=\"unknown\" before any re-anchor reached it with no cause:\n%s", exported)
	}

	reporter.Reanchored(2, timing.CauseRebind)
	reporter.Reanchored(3, timing.CauseRebind)
	reporter.Reanchored(4, timing.CauseTimeline)

	exported = scrape(t, health)
	for series, want := range map[string]string{
		`open_origin_reanchors_total{cause="rebind",channel="ch-a"}`:   "2",
		`open_origin_reanchors_total{cause="timeline",channel="ch-a"}`: "1",
	} {
		if !strings.Contains(exported, series+" "+want) {
			t.Errorf("want %s %s:\n%s", series, want, exported)
		}
	}
}

// TestABlankThumbnailTileIsExportedUnderItsReason pins V3 on dev-481 at the
// scrape: no series before the thumbnail stage reports, every reason it
// reports at zero exported as 0, and a failure moving only its own reason.
func TestABlankThumbnailTileIsExportedUnderItsReason(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")
	if exported := scrape(t, health); strings.Contains(exported, "open_origin_thumbnail_failures_total{") {
		t.Errorf("a channel no thumbnail stage reported on exports a thumbnail series:\n%s", exported)
	}

	reasons := []string{"budget", "panic", "decode", "unsupported", "queue", "no_idr"}
	for _, reason := range reasons {
		reporter.ThumbnailFailed(reason, 0)
	}
	reporter.ThumbnailFailed("decode", 1)
	reporter.ThumbnailFailed("queue", 2)

	exported := scrape(t, health)
	for _, reason := range reasons {
		want := map[string]string{"decode": "1", "queue": "2"}[reason]
		if want == "" {
			want = "0"
		}
		series := `open_origin_thumbnail_failures_total{channel="ch-a",reason="` + reason + `"} ` + want
		if !strings.Contains(exported, series) {
			t.Errorf("want %s:\n%s", series, exported)
		}
	}
}

// TestAReanchorWithNoCauseIsCountedAsTimeline is D4.5 on dev-955: the stage stamps
// a cause on every boundary it opens, so one that arrives with none is that
// promise broken, and the sink says so as an ERROR naming the channel and the
// track (TestACauselessReanchorIsSaidAsAnErrorAndCountedAsTimeline). The
// counter keeps its closed label set: it counts it under timeline, every
// corroborated break that is not a rebind, and no cause="unknown" appears.
func TestAReanchorWithNoCauseIsCountedAsTimeline(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.Channel("ch-a").Reanchored(2, "")

	exported := scrape(t, health)
	if want := `open_origin_reanchors_total{cause="timeline",channel="ch-a"} 1`; !strings.Contains(exported, want) {
		t.Errorf("a re-anchor with no cause: want %s:\n%s", want, exported)
	}
	for _, label := range []string{`cause="unknown"`, `cause=""`} {
		if strings.Contains(exported, label) {
			t.Errorf("a re-anchor with no cause exported %s:\n%s", label, exported)
		}
	}
}

func TestTimingAndFormatHealthAreExportedAtTheirOwningScopes(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")

	reporter.IngestClockSkew("v720", 125*time.Millisecond)
	reporter.AVDrift(42 * time.Millisecond)
	reporter.IngestJitter("hi", 7*time.Millisecond)
	reporter.Reordered("hi", 3)
	reporter.FormatChanged("v720", 2)

	exported := scrape(t, health)
	wants := []string{
		`open_origin_ingest_clock_skew_seconds{channel="ch-a",track="v720"} 0.125`,
		`open_origin_av_drift_seconds{channel="ch-a"} 0.042`,
		`open_origin_ingest_jitter_seconds{channel="ch-a",input="hi"} 0.007`,
		`open_origin_ingest_reordered_packets_total{channel="ch-a",input="hi"} 3`,
		`open_origin_format_changes_total{channel="ch-a",track="v720"} 2`,
	}
	for _, want := range wants {
		if !strings.Contains(exported, want) {
			t.Errorf("missing %q:\n%s", want, exported)
		}
	}
}

// TestAStageBuildDropsTheLastAVDriftReading is dev-1672's restart: an
// arrival-time channel reconfigured onto an inherited anchor gets a stage that
// never reports A/V drift, so a reading kept across Open would be exported,
// frozen at its last arrival-time value, until the process ends, and would
// fire A17 on a channel whose runbook entry says it has no series.
func TestAStageBuildDropsTheLastAVDriftReading(t *testing.T) {
	const series = `open_origin_av_drift_seconds{channel="ch-a"}`
	tracks, inputs := []api.TrackID{"v720", "a-main"}, []string{"primary"}
	health := NewHealth(timing.NewScriptedClock(healthEpoch))

	health.Open("ch-a", tracks, inputs, false).AVDrift(390 * time.Millisecond)
	if exported := scrape(t, health); !strings.Contains(exported, series+" 0.39") {
		t.Fatalf("the first stage's reading is not exported:\n%s", exported)
	}

	reopened := health.Open("ch-a", tracks, inputs, false)
	if exported := scrape(t, health); strings.Contains(exported, series) {
		t.Errorf("a stage build kept the replaced stage's A/V drift reading:\n%s", exported)
	}
	// The new stage's own reading is exported as before.
	reopened.AVDrift(20 * time.Millisecond)
	if exported := scrape(t, health); !strings.Contains(exported, series+" 0.02") {
		t.Errorf("the new stage's reading is not exported:\n%s", exported)
	}
}

// TestAStageBuildDropsTheLastTrackOffsetReading is dev-2356's Configuration
// replace, as av_drift's above: a channel reconfigured onto
// cmaf-ingest-tfdt reports no track offset, so a reading kept across Open would
// be exported, frozen at its last value, on a channel whose runbook entry says
// the gauge is absent.
func TestAStageBuildDropsTheLastTrackOffsetReading(t *testing.T) {
	const series = `open_origin_track_offset_seconds{channel="ch-a",track="a-main"}`
	tracks, inputs := []api.TrackID{"v720", "a-main"}, []string{"primary"}
	health := NewHealth(timing.NewScriptedClock(healthEpoch))

	health.Open("ch-a", tracks, inputs, false).TrackOffset("a-main", 390*time.Millisecond)
	if exported := scrape(t, health); !strings.Contains(exported, series+" 0.39") {
		t.Fatalf("the first stage's reading is not exported:\n%s", exported)
	}

	reopened := health.Open("ch-a", tracks, inputs, false)
	if exported := scrape(t, health); strings.Contains(exported, series) {
		t.Errorf("a stage build kept the replaced stage's track offset reading:\n%s", exported)
	}
	reopened.TrackOffset("a-main", -time.Second)
	if exported := scrape(t, health); !strings.Contains(exported, series+" -1") {
		t.Errorf("the new stage's reading is not exported:\n%s", exported)
	}
}

// TestAnSRTCallersRejectedDialsAndNegotiatedLatencyAreExportedPerInput is
// dev-272's two series at the collector: rejected dials counted per input and
// reason, and the negotiated latency held per input.
func TestAnSRTCallersRejectedDialsAndNegotiatedLatencyAreExportedPerInput(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")

	reporter.DialRejected("hi", "encryption")
	reporter.DialRejected("hi", "encryption")
	reporter.DialRejected("hi", "passphrase")
	reporter.SRTLatency("hi", 120*time.Millisecond)
	reporter.SRTLatency("hi", 500*time.Millisecond)

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_ingest_dial_rejections_total{channel="ch-a",input="hi",reason="encryption"} 2`,
		`open_origin_ingest_dial_rejections_total{channel="ch-a",input="hi",reason="passphrase"} 1`,
		`open_origin_ingest_srt_latency_seconds{channel="ch-a",input="hi"} 0.5`,
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("missing %q:\n%s", want, exported)
		}
	}
}

// TestAUDPInputsReceiveBufferIsExportedAsItsLastReadBack is dev-2266's gauge at
// the collector: the bytes the kernel read back at the input's last bind, per
// input, and absent for an input that never bound.
func TestAUDPInputsReceiveBufferIsExportedAsItsLastReadBack(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")
	reporter.UDPReceiveBuffer("main", 8388608)
	reporter.UDPReceiveBuffer("main", 425984)

	exported := scrape(t, health)
	if want := `open_origin_ingest_udp_receive_buffer_bytes{channel="ch-a",input="main"} 425984`; !strings.Contains(exported, want) {
		t.Errorf("missing %q:\n%s", want, exported)
	}
	if strings.Count(exported, "open_origin_ingest_udp_receive_buffer_bytes{") != 1 {
		t.Errorf("want one series, for the one input that bound:\n%s", exported)
	}
}

// TestAnHLSPullInputsHedgedRequestsAreExportedPerObjectAndAnswer: absent
// until an input's first hedge, then counted per object and per outcome, which
// request answered.
func TestAnHLSPullInputsHedgedRequestsAreExportedPerObjectAndOutcome(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")

	if exported := scrape(t, health); strings.Contains(exported, "open_origin_pull_hedges_total") {
		t.Fatalf("the series is exported before any hedge:\n%s", exported)
	}
	reporter.Hedged("main", "segment", "fresh")
	reporter.Hedged("main", "segment", "fresh")
	reporter.Hedged("main", "playlist", "neither")

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_pull_hedges_total{channel="ch-a",input="main",object="segment",outcome="fresh"} 2`,
		`open_origin_pull_hedges_total{channel="ch-a",input="main",object="playlist",outcome="neither"} 1`,
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("missing %q:\n%s", want, exported)
		}
	}
}

// TestADTSRecurrenceIsCountedPerInputAndTrackAndAbsentUntilTheFirst is
// dev-1096's series: absent until the merge's first reading, then counted per
// input and track, under help text that says it is an assumption under stress
// and not a loss.
func TestADTSRecurrenceIsCountedPerInputAndTrackAndAbsentUntilTheFirst(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")
	reporter.InputActive("backup", true)

	if exported := scrape(t, health); strings.Contains(exported, "open_origin_ingest_dts_recurrences_total") {
		t.Fatalf("the series is exported before any recurrence:\n%s", exported)
	}

	reporter.DTSRecurred("backup", "v720")
	reporter.DTSRecurred("backup", "v720")
	reporter.DTSRecurred("main", "a-main")

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_ingest_dts_recurrences_total{channel="ch-a",input="backup",track="v720"} 2`,
		`open_origin_ingest_dts_recurrences_total{channel="ch-a",input="main",track="a-main"} 1`,
		"an assumption under stress and not a loss",
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("missing %q:\n%s", want, exported)
		}
	}
}

func TestChannelStateTimeUsesTheInjectedClockAndResetsOnTransition(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	reporter := health.Channel("ch-a")

	reporter.State(ChannelLive)
	clock.Advance(3 * time.Second)
	if got := labelledGauge(t, health, "open_origin_channel_state_time_seconds", `state="LIVE"`); got != 3 {
		t.Fatalf("LIVE time = %v, want 3", got)
	}

	reporter.State(ChannelDegraded)
	clock.Advance(2 * time.Second)
	if got := labelledGauge(t, health, "open_origin_channel_state_time_seconds", `state="DEGRADED"`); got != 2 {
		t.Fatalf("DEGRADED time = %v, want 2", got)
	}
	if got := labelledGauge(t, health, "open_origin_channel_state_time_seconds", `state="LIVE"`); got != 0 {
		t.Fatalf("inactive LIVE time = %v, want 0", got)
	}
}

// TestChannelStateTimeKeepsClimbingWhenTheSameStateIsReportedAgain is A4's
// clock under a re-announce (dev-1167 C3): presence.announce() re-reports the
// current state at every generation open (internal/channel/generation.go), so a
// Configuration opened during a filler span reports FILLER again. Only a change
// may restart channel_state_time_seconds, or A4 never reaches its hour.
func TestChannelStateTimeKeepsClimbingWhenTheSameStateIsReportedAgain(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	reporter := health.Channel("ch-a")

	reporter.State(ChannelFiller)
	clock.Advance(2 * time.Second)
	reporter.State(ChannelFiller)
	clock.Advance(3 * time.Second)
	if got := labelledGauge(t, health, "open_origin_channel_state_time_seconds", `state="FILLER"`); got != 5 {
		t.Fatalf("FILLER time after a re-announce = %v, want 5: the repeat restarted the clock", got)
	}
}

func labelledGauge(t *testing.T, health *Health, name, label string) float64 {
	t.Helper()
	for line := range strings.SplitSeq(scrape(t, health), "\n") {
		if strings.HasPrefix(line, name+"{") && strings.Contains(line, label) {
			fields := strings.Fields(line)
			value, err := strconv.ParseFloat(fields[1], 64)
			if err != nil {
				t.Fatal(err)
			}
			return value
		}
	}
	t.Fatalf("no %s series with %s", name, label)
	return 0
}
