package monitor

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
	if strings.Contains(exported, "fluxpackr_segment_freshness_seconds") {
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
	if got := gauge(t, health, "fluxpackr_segment_freshness_seconds"); got != 0 {
		t.Errorf("freshness immediately after a segment = %v, want 0", got)
	}

	clock.Advance(3 * time.Second)
	if got := gauge(t, health, "fluxpackr_segment_freshness_seconds"); got != 3 {
		t.Errorf("freshness three scripted seconds later = %v, want 3", got)
	}

	exported := scrape(t, health)
	if !strings.Contains(exported, `fluxpackr_channel_state{channel="ch-a",state="LIVE"} 1`) {
		t.Errorf("the channel does not report LIVE:\n%s", exported)
	}
	if !strings.Contains(exported, `fluxpackr_segments_produced_total{channel="ch-a",track="v720"} 1`) {
		t.Errorf("the production counter did not move:\n%s", exported)
	}
}

// TestAChannelsSeriesDisappearWithTheChannel: a series cannot go stale, because a
// channel that stops being reported stops existing in the export rather than
// freezing at its last value.
func TestAChannelsSeriesDisappearWithTheChannel(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.Channel("ch-a").SegmentProduced("v720", 1, healthEpoch)
	health.Channel("ch-b").SegmentProduced("v720", 1, healthEpoch)

	health.Forget("ch-a")

	exported := scrape(t, health)
	if strings.Contains(exported, `channel="ch-a"`) {
		t.Errorf("a forgotten channel is still exported:\n%s", exported)
	}
	if !strings.Contains(exported, `channel="ch-b"`) {
		t.Errorf("forgetting one channel dropped another:\n%s", exported)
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
	if !strings.Contains(exported, `fluxpackr_segments_produced_total{channel="ch-a",track="v720"} 2`) {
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
	if !strings.Contains(exported, `fluxpackr_delivery_requests_total{code="200",kind="manifest",protocol="dash"}`) {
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
	if exported := scrape(t, health); strings.Contains(exported, "fluxpackr_segments_refused_total") {
		t.Errorf("a channel that has refused nothing exports a refusal series:\n%s", exported)
	}

	reporter.SegmentRefused("v720", 893352601, errors.New("store: segment numbers are strictly monotonic"))
	reporter.SegmentRefused("v720", 893352602, errors.New("store: this key already holds different bytes"))
	reporter.SegmentProduced("a-main", 893352601, healthEpoch)

	exported := scrape(t, health)
	if !strings.Contains(exported, `fluxpackr_segments_refused_total{channel="ch-a",track="v720"} 2`) {
		t.Errorf("the refusal counter did not move for v720:\n%s", exported)
	}
	if strings.Contains(exported, `fluxpackr_segments_refused_total{channel="ch-a",track="a-main"}`) {
		t.Errorf("a healthy track grew a refusal series:\n%s", exported)
	}
}
