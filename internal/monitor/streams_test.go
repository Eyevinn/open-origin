package monitor

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The channel states below are scripted rather than produced by a running hub.
// That is the point of ChannelStates being an interface: an /api/streams body is
// a pure function of a snapshot, so its golden needs no pipeline, no goroutines,
// and no clock — and a state this milestone cannot reach yet (rejected, failed)
// can still have its rendering pinned before something starts producing it.

var stateEpoch = time.Date(2026, time.August, 14, 11, 2, 3, 0, time.UTC)

func TestStreamsReturnsTheChannelSnapshotAsJSON(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning,
			Restarts: 3, ConfigHash: "a12f9c04", Since: stateEpoch,
			LastHeartbeat: stateEpoch.Add(time.Minute), HeartbeatAge: 412 * time.Millisecond,
		},
		{
			ID: "ch-b", Lifecycle: hub.LifecycleRunning,
			ConfigHash: "7f3b1d55", Since: stateEpoch.Add(time.Second),
			LastHeartbeat: stateEpoch.Add(time.Minute), HeartbeatAge: 2 * time.Second,
		},
	})

	// The content axis beside the supervision one, and the case that makes the
	// two worth carrying separately: both channels are lifecycle running and
	// state LIVE, and only one of them is on the grid. ch-b's video track last
	// completed a segment forty-two seconds ago — a channel wedged in LIVE while
	// producing nothing, which is the reading MON-14 exists to catch and the one
	// the state alone cannot make.
	producing(deps, "ch-a", ChannelLive, map[api.TrackID]time.Duration{
		"v1080": 1500 * time.Millisecond,
		"a-en":  700 * time.Millisecond,
	})
	producing(deps, "ch-b", ChannelLive, map[api.TrackID]time.Duration{
		"v1080": 42 * time.Second,
		"a-en":  400 * time.Millisecond,
	})

	response := do(t, handler, http.MethodGet, "/api/streams", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("/api/streams = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	testgolden.Assert(t, "two-channels", response.Body.Bytes())
}

// TestStreamsReportsAChannelThatIsNotRunning pins the shape of the two entries an
// operator most needs to see: one refused before it started, one that gave up.
// A rejected channel stays visible with its reason rather than silently absent —
// "why isn't my channel running?" must not require reading logs.
func TestStreamsReportsAChannelThatIsNotRunning(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning,
			ConfigHash: "a12f9c04", Since: stateEpoch,
			LastHeartbeat: stateEpoch.Add(time.Minute), HeartbeatAge: 100 * time.Millisecond,
		},
		{
			ID: "ch-y", Lifecycle: hub.LifecycleFailed,
			Reason: "hub: pipeline stage panicked in the sink: nil map", Restarts: 5,
			ConfigHash: "0c4419ae", Since: stateEpoch.Add(2 * time.Second),
		},
		{
			ID: "ch-z", Lifecycle: hub.LifecycleRejected,
			Reason: "at_capacity", ConfigHash: "d3391f70", Since: stateEpoch,
		},
	})

	// ch-a is the M2 shape this whole task exists for: lifecycle running,
	// state FILLER, segments landing on the grid on time, and not healthy —
	// slate for a dead input is a channel doing the right thing and not a
	// channel to send viewers to. The two channels that never started carry no
	// freshness at all rather than a zero.
	producing(deps, "ch-a", ChannelFiller, map[api.TrackID]time.Duration{
		"v1080": 900 * time.Millisecond,
	})

	response := do(t, handler, http.MethodGet, "/api/streams", nil)
	testgolden.Assert(t, "one-failed-one-rejected", response.Body.Bytes())
}

// TestStreamsCarriesTheNodeFacts is where the accepted-but-inert HA profile
// becomes visible to monitoring: a node fact, so an alert can fire on it without
// walking the channel list.
func TestStreamsCarriesTheNodeFacts(t *testing.T) {
	handler, _ := control(t, func(sources ...config.Source) (*config.Config, error) {
		return config.Load(append(sources, config.FromBytes("config.cue", []byte(
			"node: {role: \"packager\", postgres: dsn: env: \"PG\"}\n")))...)
	}, nil)

	body := do(t, handler, http.MethodGet, "/api/streams", nil).Body.String()
	for _, fact := range []string{
		`"role": "packager"`,
		`"ha_profile": "configured_inert"`,
		`"generation": 1`,
	} {
		if !strings.Contains(body, fact) {
			t.Errorf("/api/streams does not report %s:\n%s", fact, body)
		}
	}
}

func TestPerChannelSeriesAreExported(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning, Restarts: 4,
			Since: stateEpoch, LastHeartbeat: stateEpoch, HeartbeatAge: 1500 * time.Millisecond,
		},
		{ID: "ch-z", Lifecycle: hub.LifecycleRejected, Since: stateEpoch},
	})

	body := do(t, handler, http.MethodGet, "/metrics", nil).Body.String()
	for _, series := range []string{
		`fluxpackr_channel_lifecycle{channel="ch-a",lifecycle="running"} 1`,
		`fluxpackr_channel_lifecycle{channel="ch-a",lifecycle="failed"} 0`,
		`fluxpackr_channel_lifecycle{channel="ch-z",lifecycle="rejected"} 1`,
		`fluxpackr_channel_heartbeat_age_seconds{channel="ch-a"} 1.5`,
		`fluxpackr_channel_restarts_total{channel="ch-a"} 4`,
		`fluxpackr_channel_restarts_total{channel="ch-z"} 0`,
	} {
		if !strings.Contains(body, series) {
			t.Errorf("/metrics does not carry %q", series)
		}
	}
	// A channel that has never reported gets no age series: "no heartbeat yet"
	// and "a heartbeat zero seconds ago" are different facts, and a zero here
	// would make the second one unalertable.
	if strings.Contains(body, `fluxpackr_channel_heartbeat_age_seconds{channel="ch-z"}`) {
		t.Errorf("a channel with no heartbeat exports an age:\n%s", body)
	}
}

// TestTheChannelCollectorFollowsTheSnapshot: the series are generated on scrape,
// so a channel that stops being reported stops existing in the export rather
// than freezing at its last value.
func TestTheChannelCollectorFollowsTheSnapshot(t *testing.T) {
	states := &mutableStates{states: scripted{{ID: "ch-a", Lifecycle: hub.LifecycleRunning}}}

	metrics := NewMetrics()
	metrics.RegisterChannels(states)
	export := func() string {
		recorder := do(t, promhttp.HandlerFor(metrics.Registry(), promhttp.HandlerOpts{}),
			http.MethodGet, "/metrics", nil)
		return recorder.Body.String()
	}

	if !strings.Contains(export(), `channel="ch-a"`) {
		t.Fatal("the running channel is missing from the export")
	}

	states.set(nil)
	if strings.Contains(export(), `channel="ch-a"`) {
		t.Error("a channel the hub no longer reports is still in the export")
	}
}

// --- fixtures -------------------------------------------------------------

// producing scripts one channel's content axis: the state its presence tracker
// would report, and how long ago each track last completed a segment.
//
// It writes through the Reporter the media stages write through rather than
// filling a fake, so what a test sets up is what a channel on slate actually
// does to the SLI store — and it reads the same scripted clock the handler
// does, so an age of 1.5s is 1.5s in the response and no test has to sleep.
func producing(deps dependencies, id api.ChannelID, state api.ChannelState, ages map[api.TrackID]time.Duration) {
	reporter := deps.Health.Channel(id)
	reporter.State(state)
	for track, age := range ages {
		reporter.SegmentProduced(track, 1, deps.Clock.Now().Add(-age))
	}
}

// scripted is a fixed set of channel states standing in for a running hub.
type scripted []hub.State

func (s scripted) Snapshot() []hub.State { return s }

type mutableStates struct {
	states scripted
}

func (m *mutableStates) Snapshot() []hub.State { return m.states }
func (m *mutableStates) set(states scripted)   { m.states = states }
