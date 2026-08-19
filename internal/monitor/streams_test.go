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
)

// The channel states below are scripted rather than produced by a running hub.
// That is the point of ChannelStates being an interface: an /api/streams body is
// a pure function of a snapshot, so its golden needs no pipeline, no goroutines,
// and no clock — and a state this milestone cannot reach yet (rejected, failed)
// can still have its rendering pinned before something starts producing it.

var stateEpoch = time.Date(2026, time.August, 14, 11, 2, 3, 0, time.UTC)

func TestStreamsJSON(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning, Health: hub.HealthOK,
			Restarts: 3, ConfigHash: "a12f9c04", Since: stateEpoch,
			LastHeartbeat: stateEpoch.Add(time.Minute), HeartbeatAge: 412 * time.Millisecond,
		},
		{
			ID: "ch-b", Lifecycle: hub.LifecycleRunning, Health: hub.HealthOK,
			ConfigHash: "7f3b1d55", Since: stateEpoch.Add(time.Second),
			LastHeartbeat: stateEpoch.Add(time.Minute), HeartbeatAge: 2 * time.Second,
		},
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
	handler, _ := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning, Health: hub.HealthOK,
			ConfigHash: "a12f9c04", Since: stateEpoch,
			LastHeartbeat: stateEpoch.Add(time.Minute), HeartbeatAge: 100 * time.Millisecond,
		},
		{
			ID: "ch-y", Lifecycle: hub.LifecycleFailed, Health: hub.HealthOK,
			Reason: "hub: pipeline stage panicked in the sink: nil map", Restarts: 5,
			ConfigHash: "0c4419ae", Since: stateEpoch.Add(2 * time.Second),
		},
		{
			ID: "ch-z", Lifecycle: hub.LifecycleRejected, Health: hub.HealthOK,
			Reason: "at_capacity", ConfigHash: "d3391f70", Since: stateEpoch,
		},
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

// TestReadyzIgnoresRejectedChannels: a channel refused for shard ownership —
// normal under HA — or for capacity — an operator sizing error — is not this
// node's to run. Holding readiness down for it would take a healthy node out of
// rotation over a configuration line meant for its neighbour.
func TestReadyzIgnoresRejectedChannels(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning},
		{ID: "ch-z", Lifecycle: hub.LifecycleRejected, Reason: "at_capacity"},
	})

	response := do(t, handler, http.MethodGet, "/readyz", nil)
	if response.Code != http.StatusOK {
		t.Errorf("/readyz = %d with one rejected channel, want %d: %s",
			response.Code, http.StatusOK, response.Body)
	}

	// It is still visible, with its reason — readiness ignores it, monitoring
	// does not.
	body := do(t, handler, http.MethodGet, "/api/streams", nil).Body.String()
	if !strings.Contains(body, `"reason": "at_capacity"`) {
		t.Errorf("/api/streams does not carry the rejection reason:\n%s", body)
	}
}

// TestReadyzStaysDownForAFailedChannel is the other side of the same rule: a
// channel this node was supposed to run and gave up on holds readiness down
// until an operator acts.
func TestReadyzStaysDownForAFailedChannel(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning},
		{ID: "ch-y", Lifecycle: hub.LifecycleFailed, Reason: "restart storm"},
	})

	if got := do(t, handler, http.MethodGet, "/readyz", nil).Code; got != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d with a failed channel, want %d", got, http.StatusServiceUnavailable)
	}
}

func TestReadyzWaitsForEveryChannelToBeRunning(t *testing.T) {
	cases := []struct {
		name   string
		states scripted
		want   int
	}{
		{"no channels", nil, http.StatusOK},
		{"all running", scripted{
			{ID: "ch-a", Lifecycle: hub.LifecycleRunning},
			{ID: "ch-b", Lifecycle: hub.LifecycleRunning},
		}, http.StatusOK},
		{"one still admitted", scripted{
			{ID: "ch-a", Lifecycle: hub.LifecycleRunning},
			{ID: "ch-b", Lifecycle: hub.LifecycleAdmitted},
		}, http.StatusServiceUnavailable},
		{"one failed", scripted{
			{ID: "ch-a", Lifecycle: hub.LifecycleFailed},
		}, http.StatusServiceUnavailable},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			handler, _ := control(t, config.Load, c.states)
			if got := do(t, handler, http.MethodGet, "/readyz", nil).Code; got != c.want {
				t.Errorf("/readyz = %d, want %d", got, c.want)
			}
		})
	}
}

// TestReadyzNamesWhatIsHoldingItDown: a probe that only says 503 sends an
// operator to the logs for something the response could have told them.
func TestReadyzNamesWhatIsHoldingItDown(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning},
		{ID: "ch-b", Lifecycle: hub.LifecycleRestarting},
	})

	body := do(t, handler, http.MethodGet, "/readyz", nil).Body.String()
	if !strings.Contains(body, "ch-b") || !strings.Contains(body, "restarting") {
		t.Errorf("/readyz body = %q, want it to name ch-b and its lifecycle", body)
	}
}

func TestPerChannelSeriesAreExported(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning, Health: hub.HealthOK, Restarts: 4,
			Since: stateEpoch, LastHeartbeat: stateEpoch, HeartbeatAge: 1500 * time.Millisecond,
		},
		{ID: "ch-z", Lifecycle: hub.LifecycleRejected, Health: hub.HealthOK, Since: stateEpoch},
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

// scripted is a fixed set of channel states standing in for a running hub.
type scripted []hub.State

func (s scripted) Snapshot() []hub.State { return s }

type mutableStates struct {
	states scripted
}

func (m *mutableStates) Snapshot() []hub.State { return m.states }
func (m *mutableStates) set(states scripted)   { m.states = states }
