package monitor

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

// TestStreamsCarriesTheFirstReadFailureAfterTheToken is #1639: a channel held out
// as awaiting_first_read while its read's last failure is held reads the token
// and that sentence, through sanitise (64 runes, control and format characters
// dropped), which keeps a failed fetch's object and reason and cuts its URL; one
// held with no failure, and a refusal of another reason, keep the bare token.
func TestStreamsCarriesTheFirstReadFailureAfterTheToken(t *testing.T) {
	long := "segment-duration-off-grid: the source's segments are 3.2s,\u202e which the" +
		" channel's segmentDuration 2s does not divide"
	failures := map[api.ChannelID]string{
		"failed":   "idle: nothing served for three target durations",
		"long":     long,
		"capacity": "a failure no read of this channel holds",
		"dead": "ingest: an hls-pull playlist fetch failed (connect): GET http://127.0.0.1:18190/master.m3u8: " +
			"dial tcp 127.0.0.1:18190: connect: connection refused",
	}
	handler, _ := control(t, config.Load, scripted{
		{ID: "failed", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonAwaitingFirstRead, Since: stateEpoch},
		{ID: "long", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonAwaitingFirstRead, Since: stateEpoch},
		{ID: "dead", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonAwaitingFirstRead, Since: stateEpoch},
		{ID: "held", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonAwaitingFirstRead, Since: stateEpoch},
		{ID: "capacity", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonAtCapacity, Since: stateEpoch},
	}, func(o *Options) {
		o.FirstReadFailure = func(id api.ChannelID) string { return failures[id] }
	})

	var body struct {
		Channels []struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		} `json:"channels"`
	}
	response := do(t, handler, http.MethodGet, "/api/streams", nil)
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding /api/streams: %v\n%s", err, response.Body)
	}
	want := map[string]string{
		"failed": "awaiting_first_read: idle: nothing served for three target durations",
		"long":   "awaiting_first_read: segment-duration-off-grid: the source's segments are 3.2s, which…",
		// A failed fetch keeps which fetch and how; its URL is cut off.
		"dead":     "awaiting_first_read: ingest: an hls-pull playlist fetch failed (connect): GET http://…",
		"held":     hub.ReasonAwaitingFirstRead,
		"capacity": hub.ReasonAtCapacity,
	}
	if len(body.Channels) != len(want) {
		t.Fatalf("the body carries %d channels, want %d", len(body.Channels), len(want))
	}
	for _, channel := range body.Channels {
		if channel.Reason != want[channel.ID] {
			t.Errorf("%s's reason is %q, want %q", channel.ID, channel.Reason, want[channel.ID])
		}
	}
}

// TestStreamsShowsAPulledMasterAsItsHostInAReason is the user's D-2538-1 on
// #2538: /api/streams' reason shows an hls-pull master as its host alone, as the
// endpoint does, since an origin's token can ride in its path. The reasons are
// the stages' own words: the start-deadline defect a failed channel carries
// (channel/defect.go), and a first read's refusal of the master
// (ingest/hlspull.go), whose master a 64-rune cut no longer reaches. Another
// transport's address is shown as it was.
func TestStreamsShowsAPulledMasterAsItsHostInAReason(t *testing.T) {
	const pathToken = "a-path-token"
	master := "https://origin.example/live/" + pathToken + "/master.m3u8"
	document := `channels: {
	[string]: {
		anchorSource:    "hls-program-date-time"
		frameRate:       "25"
		segmentDuration: "2s"
		inputs: origin: {
			address: {transport: "hls-pull", url: "` + master + `?token=a-stream-key"}
			tracks: [{name: "v", kind: "video", bandwidth: 4_000_000, resolution: "1920x1080", rendition: "v"}]
		}
	}
	failed: {}
	large: {}
	variant: {}
}
`
	load := func(...config.Source) (*config.Config, error) {
		return config.Load(config.FromBytes("config.cue", []byte(document)))
	}
	failures := map[api.ChannelID]string{
		"large":   "playlist-too-large: " + master + " is over the 16777216-byte budget every fetched object is held to",
		"variant": "playlist-too-large: v/index.m3u8 (master " + master + ") is over the 16777216-byte budget",
	}
	handler, _ := control(t, load, scripted{
		{ID: "failed", Lifecycle: hub.LifecycleFailed, Since: stateEpoch,
			Reason: "track v on input origin: no input at hls-pull://origin.example/live/" + pathToken +
				"/master.m3u8 after 10s"},
		{ID: "large", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonAwaitingFirstRead, Since: stateEpoch},
		{ID: "variant", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonAwaitingFirstRead, Since: stateEpoch},
		{ID: "cam", Lifecycle: hub.LifecycleFailed, Since: stateEpoch,
			Reason: "track v on input cam: no input at udp://239.1.2.3:5000 after 10s"},
	}, func(o *Options) {
		o.FirstReadFailure = func(id api.ChannelID) string { return failures[id] }
	})

	var body struct {
		Channels []struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		} `json:"channels"`
	}
	response := do(t, handler, http.MethodGet, "/api/streams", nil)
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding /api/streams: %v\n%s", err, response.Body)
	}
	want := map[string]string{
		"failed":  "track v on input origin: no input at hls-pull://origin.example after 10s",
		"large":   "awaiting_first_read: playlist-too-large: https://origin.example is over the 16777216-…",
		"variant": "awaiting_first_read: playlist-too-large: v/index.m3u8 (master https://origin.example)…",
		"cam":     "track v on input cam: no input at udp://239.1.2.3:5000 after 10s",
	}
	if len(body.Channels) != len(want) {
		t.Fatalf("the body carries %d channels, want %d", len(body.Channels), len(want))
	}
	for _, channel := range body.Channels {
		if channel.Reason != want[channel.ID] || strings.Contains(channel.Reason, pathToken) {
			t.Errorf("%s's reason is %q, want %q", channel.ID, channel.Reason, want[channel.ID])
		}
	}
}

// TestStreamsCarriesTheBudgetBehindAnOverBudgetRefusal: the second sizing gate's
// refusal is three numbers, and they have to be renderable by a machine rather
// than greppable in a log line. This is the assertion that they reach the wire —
// hub.Rejection.Detail's sentence does not, because NewRejectedChannel keeps only
// the token — and that no other entry grew a budget object it has no arithmetic
// for.
func TestStreamsCarriesTheBudgetBehindAnOverBudgetRefusal(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning,
			ConfigHash: "a12f9c04", Since: stateEpoch, Weight: 14,
		},
		{
			ID: "ch-y", Lifecycle: hub.LifecycleRejected,
			Reason: hub.ReasonAtCapacity, ConfigHash: "0c4419ae", Since: stateEpoch, Weight: 9,
		},
		{
			ID: "ch-z", Lifecycle: hub.LifecycleRejected,
			Reason: hub.ReasonOverBudget, ConfigHash: "d3391f70", Since: stateEpoch, Weight: 28,
			Budget: &hub.Budget{Weight: 28, Used: 694, Budget: 700},
		},
	})

	var body struct {
		Channels []struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
			Budget *struct {
				Weight int `json:"weight"`
				Used   int `json:"used"`
				Budget int `json:"budget"`
			} `json:"budget"`
		} `json:"channels"`
	}
	response := do(t, handler, http.MethodGet, "/api/streams", nil)
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding /api/streams: %v\n%s", err, response.Body)
	}
	if len(body.Channels) != 3 {
		t.Fatalf("the body carries %d channels, want 3", len(body.Channels))
	}

	for _, channel := range body.Channels {
		if channel.ID == "ch-z" {
			if channel.Reason != hub.ReasonOverBudget {
				t.Errorf("ch-z's reason is %q, want %q", channel.Reason, hub.ReasonOverBudget)
			}
			if channel.Budget == nil {
				t.Fatal("ch-z carries no budget object; the three numbers reach nothing but the log")
			}
			if channel.Budget.Weight != 28 || channel.Budget.Used != 694 || channel.Budget.Budget != 700 {
				t.Errorf("ch-z's budget is %+v, want weight 28, used 694, budget 700", *channel.Budget)
			}
			continue
		}
		if channel.Budget != nil {
			t.Errorf("%s carries budget %+v, and nothing computed one for it", channel.ID, *channel.Budget)
		}
	}
}

// TestStreamsNamesEveryDeclaredInputAndWhatItIsOn is #166's gap: for two
// milestones the inputs block was built from the arrival readings, so it listed
// the datagram transports and nothing else — an eRTMP or CMAF-Ingest input, live
// and producing, appeared nowhere on this body at all, and no input on any
// transport said which door or routing key it was on.
//
// The three rows below are the three cases that fixes: a metered input, an
// unmetered one, and one on the door that can carry a timeline (ING-14). The
// refused channel is the fourth: a rejection is exactly when an operator asks
// which routing key a channel would have been on, and the answer survives the
// refusal because the description is a fact about the declaration and not about
// a running pipeline.
//
// The two channels are on opposite anchors, and deliberately the opposite way
// round from the transports: ch-a's three inputs include a CMAF-Ingest one and
// all three say the grid is estimated, because ch-a declared no anchorSource;
// ch-z's lone UDP input says it is not, because ch-z declared
// `anchorSource: cmaf-ingest-tfdt` (#248). Whichever way a channel is
// configured, this package renders the description it was handed and derives
// nothing from the transport's name — which is what the crossed fixture is here
// to hold.
func TestStreamsNamesEveryDeclaredInputAndWhatItIsOn(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning, ConfigHash: "a12f9c04", Since: stateEpoch,
			LastHeartbeat: stateEpoch.Add(time.Minute), HeartbeatAge: 200 * time.Millisecond,
			Inputs: []hub.InputDescription{
				{Name: "main", SourceInfo: api.SourceInfo{
					Transport: "srt", Endpoint: "srt://ch-a/main"}},
				{Name: "publish", SourceInfo: api.SourceInfo{
					Transport: "ertmp", Endpoint: "ertmp://live"}},
				{Name: "contribution", SourceInfo: api.SourceInfo{
					Transport: "cmaf-ingest", Endpoint: "cmaf-ingest:///live/ch-a"}},
			},
		},
		{
			ID: "ch-z", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonAtCapacity,
			ConfigHash: "d3391f70", Since: stateEpoch,
			Inputs: []hub.InputDescription{
				{Name: "main", SourceInfo: api.SourceInfo{
					Transport: "udp", Endpoint: "udp://239.0.0.7:5000",
					TimelineInherited: true}},
			},
		},
	})

	producing(deps, "ch-a", ChannelLive, map[api.TrackID]time.Duration{"v1080": time.Second})
	// One reading, on the one input that has a meter. The other two count
	// access units rather than packets, and a rate rendered for them would be a
	// live channel reporting that nothing arrives.
	deps.Health.Channel("ch-a").IngestRate("main", 4_812_400, 1478, deps.Clock.Now())
	// The SRT input's negotiated latency (#272): the only input here that has
	// one, so the only one that may carry srt_latency_ms.
	deps.Health.Channel("ch-a").SRTLatency("main", 500*time.Millisecond)

	response := do(t, handler, http.MethodGet, "/api/streams", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("/api/streams = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	testgolden.Assert(t, "declared-inputs", response.Body.Bytes())

	// The golden pins the whole body; these two say why it is worth pinning, so
	// a future edit that drops a field fails with the reason rather than with a
	// diff. An unmetered input must carry no rate at all — a zero would read as
	// "nothing is arriving" — and every input must carry its transport.
	var body struct {
		Channels []struct {
			ID     string `json:"id"`
			Inputs []struct {
				Name          string   `json:"name"`
				Transport     string   `json:"transport"`
				Endpoint      string   `json:"endpoint"`
				Inherited     bool     `json:"timeline_inherited"`
				BitsPerSecond *float64 `json:"bits_per_second"`
				SRTLatencyMS  *int64   `json:"srt_latency_ms"`
			} `json:"inputs"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding /api/streams: %v\n%s", err, response.Body)
	}
	for _, channel := range body.Channels {
		if len(channel.Inputs) == 0 {
			t.Errorf("%s renders no input, and it declares one", channel.ID)
		}
		for _, input := range channel.Inputs {
			if input.Transport == "" || input.Endpoint == "" {
				t.Errorf("%s input %s renders transport %q endpoint %q; both are declared",
					channel.ID, input.Name, input.Transport, input.Endpoint)
			}
			// srt_latency_ms is present on the SRT input that negotiated, and
			// absent everywhere else, including ch-z's UDP input (#272).
			if channel.ID == "ch-a" && input.Name == "main" {
				if input.SRTLatencyMS == nil || *input.SRTLatencyMS != 500 {
					t.Errorf("%s input %s srt_latency_ms = %v, want 500", channel.ID, input.Name, input.SRTLatencyMS)
				}
			} else if input.SRTLatencyMS != nil {
				t.Errorf("%s input %s on %s carries srt_latency_ms %d, and no SRT connection negotiated it",
					channel.ID, input.Name, input.Transport, *input.SRTLatencyMS)
			}
			if input.Name != "main" || channel.ID != "ch-a" {
				if input.BitsPerSecond != nil {
					t.Errorf("%s input %s carries a rate of %v, and nothing metered it",
						channel.ID, input.Name, *input.BitsPerSecond)
				}
			}
			// The channel's anchor, rendered as it was described and not
			// re-derived from the door (#248): every input of ch-a is
			// estimated, including its CMAF-Ingest one, and ch-z's UDP input
			// is not.
			if want := channel.ID == "ch-z"; input.Inherited != want {
				t.Errorf("%s input %s on %s reports timeline_inherited=%t, want %t — this "+
					"package renders the description it was handed, and %s's was %t",
					channel.ID, input.Name, input.Transport, input.Inherited, want,
					channel.ID, want)
			}
		}
	}
}

// TestStreamsSaysWhichInputCarriesTheChannel is a udp channel with an SRT
// standby (#2471): each input's carrying is Health.Carrying's reading, as
// InputActive last reported it, and a failover moves it within the one report
// the arbiter makes per leg. Before the arbiter reports, the channel reads as
// one with no group: every input carries.
func TestStreamsSaysWhichInputCarriesTheChannel(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{{
		ID: "ch-r", Lifecycle: hub.LifecycleRunning, ConfigHash: "a12f9c04", Since: stateEpoch,
		Inputs: []hub.InputDescription{
			{Name: "main", SourceInfo: api.SourceInfo{Transport: "udp", Endpoint: "udp://239.0.0.1:5000"}},
			{Name: "backup", SourceInfo: api.SourceInfo{Transport: "srt", Endpoint: "srt://ch-r/backup"}},
		},
	}})
	carrying := func(golden string) map[string]bool {
		t.Helper()
		var body struct {
			Channels []struct {
				Inputs []struct {
					Name     string `json:"name"`
					Carrying *bool  `json:"carrying"`
				} `json:"inputs"`
			} `json:"channels"`
		}
		response := do(t, handler, http.MethodGet, "/api/streams", nil)
		testgolden.Assert(t, golden, response.Body.Bytes())
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("decoding /api/streams: %v\n%s", err, response.Body)
		}
		out := map[string]bool{}
		for _, input := range body.Channels[0].Inputs {
			if input.Carrying == nil {
				t.Fatalf("input %s states no carrying: %s", input.Name, response.Body)
			}
			out[input.Name] = *input.Carrying
		}
		return out
	}
	for _, step := range []struct {
		golden string
		report func(Reporter)
		want   map[string]bool
	}{
		{"no-group-reported", func(Reporter) {}, map[string]bool{"main": true, "backup": true}},
		{"udp-carries", func(r Reporter) { r.InputActive("main", true); r.InputActive("backup", false) },
			map[string]bool{"main": true, "backup": false}},
		{"srt-standby-carries", func(r Reporter) { r.InputActive("main", false); r.InputActive("backup", true) },
			map[string]bool{"main": false, "backup": true}},
	} {
		step.report(deps.Health.Channel("ch-r"))
		if got := carrying(step.golden); !maps.Equal(got, step.want) {
			t.Errorf("%s: carrying = %v, want %v", step.golden, got, step.want)
		}
	}
}

// TestAReapplyWithNoStandbyLeavesNoCarryingReading is the stale reading #2474's
// review found: a udp active with an SRT standby is carried by the udp leg, and
// a reapply declares no standby (both legs active, or the SRT leg alone). That
// stage builds no arbiter, so nothing reports again; a reading kept across the
// reopen would say the SRT leg does not carry, and the Restart confirm would
// leave out a channel whose SRT sender reconnects.
func TestAReapplyWithNoStandbyLeavesNoCarryingReading(t *testing.T) {
	for _, inputs := range [][]string{{"main", "backup"}, {"backup"}} {
		health := NewHealth(timing.NewScriptedClock(healthEpoch))
		first := health.Open("ch", nil, []string{"main", "backup"}, false)
		first.InputActive("main", true)
		first.InputActive("backup", false)
		health.Open("ch", nil, inputs, false)
		if got := health.Carrying("ch"); got != nil {
			t.Errorf("reapplied with %v and no standby: Carrying = %v, want no reading", inputs, got)
		}
	}
}

// TestStreamsCarriesEveryFactTheChannelPageShows is the console channel page's
// channel as /api/streams writes it. It is the one body with a declared track
// set, metered and unmetered inputs, a service and a programme together, so
// the channel page (ui/app/channel.test.mjs) reads every fact it shows from
// what the server writes rather than from a hand-written fixture (#1508), as
// the server-rendered detail page did until #1512 removed it.
func TestStreamsCarriesEveryFactTheChannelPageShows(t *testing.T) {
	handler, deps := control(t, declaring(map[api.ChannelID]string{
		"ch-a": xmltvSchedule(t, "15m",
			xmltvEntry{"Rapport", nodeNow.Add(-5 * time.Minute), nodeNow.Add(25 * time.Minute)},
			xmltvEntry{"Sportnytt", nodeNow.Add(25 * time.Minute), nodeNow.Add(40 * time.Minute)}),
	}), scripted{{
		ID: "ch-a", Lifecycle: hub.LifecycleRunning, Restarts: 2, ConfigHash: "a12f9c04",
		Since:         stateEpoch,
		LastHeartbeat: stateEpoch.Add(time.Hour), HeartbeatAge: 412 * time.Millisecond,
		Inputs: []hub.InputDescription{
			{Name: "primary", SourceInfo: api.SourceInfo{
				Transport: "srt", Endpoint: "srt://ch-a/primary", TimelineInherited: true}},
			{Name: "backup", SourceInfo: api.SourceInfo{
				Transport: "udp", Endpoint: "udp://239.0.0.7:5000", TimelineInherited: true}},
			{Name: "contribution", SourceInfo: api.SourceInfo{
				Transport: "cmaf-ingest", Endpoint: "cmaf-ingest:///live/ch-a",
				TimelineInherited: true}},
		},
	}})

	reporter := deps.Health.Channel("ch-a")
	reporter.State(ChannelDegraded)
	deps.Clock.Advance(95 * time.Second)
	now := deps.Clock.Now()

	// v360 is declared and has never produced; a-en's last segment came from
	// the generator, twice.
	reporter.SegmentProduced("v1080", 1, now.Add(-900*time.Millisecond))
	reporter.SegmentProduced("a-en", 1, now.Add(-14*time.Second))
	reporter.TrackMissing("v1080", false)
	reporter.TrackMissing("a-en", true)
	reporter.TrackMissing("v360", true)
	reporter.SegmentFilled("a-en", 7)
	reporter.SegmentFilled("a-en", 8)
	// primary is metered and current, backup metered and stale, contribution
	// not metered at all.
	reporter.IngestRate("primary", 4_812_400, 1478, now.Add(-800*time.Millisecond))
	reporter.IngestRate("backup", 0, 0, now.Add(-38*time.Second))
	reporter.ServiceObserved(1010, "SVT1 HD", "Sveriges Television", now.Add(-1200*time.Millisecond))

	response := do(t, handler, http.MethodGet, "/api/streams", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("/api/streams = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	testgolden.Assert(t, "one-channel", response.Body.Bytes())
}

// TestAnArrivalReadingIsStaleJustPastItsChannelsDerivedBound pins
// rateStaleAfter at two settings of its source (#2677 row 1): a quarter of the
// channel's lossTimeout, never under two 1 s meter windows. At the default
// lossTimeout of 2·d = 4 s that is the floor, 2 s; at a written 12 s it is 3 s.
// Both are written out rather than read from rateStaleAfter, which a moved
// derivation would agree with. The comparison is strict: a reading exactly at
// the bound is still fresh.
func TestAnArrivalReadingIsStaleJustPastItsChannelsDerivedBound(t *testing.T) {
	handler, deps := control(t, func(sources ...config.Source) (*config.Config, error) {
		return config.Load(append(sources, config.FromBytes("config.cue", []byte(`
channels: "default": inputs: main: {
	address: {transport: "udp", host: "127.0.0.1", port: 5000}
	tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
}
channels: "long": filler: lossTimeout: "12s"
channels: "long": inputs: main: {
	address: {transport: "udp", host: "127.0.0.1", port: 5001}
	tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
}
`)))...)
	}, scripted{running("default"), running("long")})

	for _, step := range []struct {
		channel api.ChannelID
		bound   time.Duration
	}{
		{"default", 2 * time.Second},
		{"long", 3 * time.Second},
	} {
		for _, age := range []time.Duration{step.bound, step.bound + time.Millisecond} {
			now := deps.Clock.Now()
			deps.Health.Channel(step.channel).IngestRate("main", 1e6, 100, now.Add(-age))

			var body struct {
				Channels []struct {
					ID     string `json:"id"`
					Inputs []struct {
						Stale *bool `json:"stale"`
					} `json:"inputs"`
				} `json:"channels"`
			}
			if err := json.Unmarshal(do(t, handler, http.MethodGet, "/api/streams", nil).Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			var stale *bool
			for _, channel := range body.Channels {
				if channel.ID == string(step.channel) && len(channel.Inputs) == 1 {
					stale = channel.Inputs[0].Stale
				}
			}
			if stale == nil {
				t.Fatalf("channel %s serves no arrival reading on its one input", step.channel)
			}
			if want := age > step.bound; *stale != want {
				t.Errorf("channel %s: a reading %s old is stale = %t, want %t (the bound is %s)",
					step.channel, age, *stale, want, step.bound)
			}
		}
	}
}

// TestTheStaleFloorIsTwoOfTheMetersOwnWindows ties rateStaleAfter's floor to
// the meter it judges (#2677 row 1): read against ingest.RateWindow, so a meter
// whose window moved moves the floor with it, and a floor of one window, the
// one that flaps, is red.
func TestTheStaleFloorIsTwoOfTheMetersOwnWindows(t *testing.T) {
	for _, lossTimeout := range []time.Duration{0, 4 * ingest.RateWindow, 8 * ingest.RateWindow} {
		if got, want := rateStaleAfter(lossTimeout), 2*ingest.RateWindow; got != want {
			t.Errorf("rateStaleAfter(%s) = %s, want two meter windows, %s", lossTimeout, got, want)
		}
	}
	if got, want := rateStaleAfter(12*ingest.RateWindow), 3*ingest.RateWindow; got != want {
		t.Errorf("rateStaleAfter(%s) = %s, want a quarter of it, %s", 12*ingest.RateWindow, got, want)
	}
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
		{ID: "ch-y", Lifecycle: hub.LifecycleFailed, Since: stateEpoch},
	})

	body := do(t, handler, http.MethodGet, "/metrics", nil).Body.String()
	for _, series := range []string{
		`open_origin_channel_lifecycle{channel="ch-a",lifecycle="running"} 1`,
		`open_origin_channel_lifecycle{channel="ch-a",lifecycle="failed"} 0`,
		`open_origin_channel_lifecycle{channel="ch-z",lifecycle="rejected"} 1`,
		`open_origin_channel_lifecycle{channel="ch-y",lifecycle="failed"} 1`,
		`open_origin_channel_lifecycle{channel="ch-y",lifecycle="running"} 0`,
		`open_origin_channel_heartbeat_age_seconds{channel="ch-a"} 1.5`,
		`open_origin_channel_restarts_total{channel="ch-a"} 4`,
		`open_origin_channel_restarts_total{channel="ch-z"} 0`,
	} {
		if !strings.Contains(body, series) {
			t.Errorf("/metrics does not carry %q", series)
		}
	}
	// A channel that has never reported gets no age series: "no heartbeat yet"
	// and "a heartbeat zero seconds ago" are different facts, and a zero here
	// would make the second one unalertable.
	if strings.Contains(body, `open_origin_channel_heartbeat_age_seconds{channel="ch-z"}`) {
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

// TestSettingMaxUnitsChangesNothingWhileEveryChannelFits is the negative
// assertion the second gate owes the first: a document that states a budget its
// channels fit inside produces byte-identical /api/streams output to one that
// states none. The gate is a refusal and not a new shape on the wire — the
// "budget" object appears only on a channel it refused — so an operator who
// adopts maxUnits and changes nothing else sees nothing change.
func TestSettingMaxUnitsChangesNothingWhileEveryChannelFits(t *testing.T) {
	states := scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, ConfigHash: "a12f9c04", Since: stateEpoch, Weight: 14},
		{ID: "ch-b", Lifecycle: hub.LifecycleAdmitted, ConfigHash: "7f3b1d55", Since: stateEpoch, Weight: 28},
	}
	withBudget, _ := control(t, func(sources ...config.Source) (*config.Config, error) {
		return config.Load(append(sources,
			config.FromBytes("config.cue", []byte("node: maxUnits: 4242\n")))...)
	}, states)
	withoutBudget, _ := control(t, config.Load, states)

	stated := do(t, withBudget, http.MethodGet, "/api/streams", nil).Body.String()
	silent := do(t, withoutBudget, http.MethodGet, "/api/streams", nil).Body.String()
	if stated != silent {
		t.Errorf("stating maxUnits changed the body:\n--- with\n%s\n--- without\n%s", stated, silent)
	}
}

// TestTheNodeGaugesAreTheGatesOwnArithmetic: the two capacity gauges are what an
// operator sizes a node from, so they have to be the numbers admission actually
// used — not a second summation that agrees with it today. The rejected channel
// here is the case that separates the two: it is configured, it is visible, and
// it holds none of the node's units.
func TestTheNodeGaugesAreTheGatesOwnArithmetic(t *testing.T) {
	states := scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Weight: 14},
		{ID: "ch-b", Lifecycle: hub.LifecycleFailed, Weight: 28},
		{ID: "ch-z", Lifecycle: hub.LifecycleRejected, Reason: hub.ReasonOverBudget, Weight: 40},
	}
	cfg, err := config.Load(config.FromBytes("config.cue", []byte("node: maxUnits: 700\n")))
	if err != nil {
		t.Fatalf("loading the fixture configuration: %v", err)
	}

	metrics := NewMetrics()
	metrics.RegisterNode(states, config.NewStore(cfg))
	body := do(t, promhttp.HandlerFor(metrics.Registry(), promhttp.HandlerOpts{}),
		http.MethodGet, "/metrics", nil).Body.String()

	// The failed channel's units are the point of the 42: a channel that was
	// admitted holds what it was admitted with until an operator repairs or
	// removes it.
	for _, want := range []string{
		"open_origin_node_units_used 42",
		"open_origin_node_units_budget 700",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the export does not carry %q:\n%s", want, body)
		}
	}

	// A node fact carries no labels. MON-12 asks for bounded cardinality and a
	// naming contract rather than for no labels at all, so this satisfies it
	// without being what it demands.
	// That there is no per-channel units series at all is a separate choice and
	// not MON-12's doing — channelCollector emits channel-labelled series in the
	// same package, bounded the way MON-12 requires. The reason there is no
	// per-channel one here is that the question an operator asks of this gauge —
	// can another channel land on this node — is answered by two numbers, and
	// fifty would answer nothing it does not.
	if strings.Contains(body, "open_origin_node_units_used{") ||
		strings.Contains(body, "open_origin_node_units_budget{") {
		t.Errorf("a node gauge carries labels:\n%s", body)
	}
	for _, forbidden := range []string{"open_origin_channel_units", "open_origin_channel_weight"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("%s is exported; per-channel units are deliberately not a series (MON-12)", forbidden)
		}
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
