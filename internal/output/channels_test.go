package output

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// OUT-13 (#2393): GET /channels on the public listener.

// channelsOrigin is the origin with a channel list of two rows: "ch-a", which
// the document declares, so its now/next is the hourly default's, and
// "ch-gone", which it does not, so it has no programme. The rows are built as
// the composition root builds them, through monitor.ProgrammeNowNext, at the
// instant the origin hands over.
func channelsOrigin(t *testing.T) *Origin {
	t.Helper()
	return channelsOriginCounting(t, nil)
}

// channelsOriginCounting is channelsOrigin with request metrics.
func channelsOriginCounting(t *testing.T, metrics *monitor.Metrics) *Origin {
	t.Helper()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`channels: "ch-a": {}`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	schedules := schedule.NewSchedules(slog.New(slog.DiscardHandler))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch.Add(20 * time.Minute)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Metrics:  metrics,
		Channels: func(at time.Time) []ChannelListing {
			return []ChannelListing{
				{ID: "ch-a", State: "LIVE", Programme: monitor.ProgrammeNowNext(schedules, cfg, "ch-a", at)},
				{ID: "ch-gone", State: "STOPPED", Programme: monitor.ProgrammeNowNext(schedules, cfg, "ch-gone", at)},
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

// TestTheChannelListIsAGolden is criterion 1: every channel, each with id,
// state and programme now/next and nothing else — no observed_at, no stale, no
// lifecycle — as a no-cache JSON list.
func TestTheChannelListIsAGolden(t *testing.T) {
	body, response := get(t, channelsOrigin(t), "/channels")
	if response.Code != http.StatusOK {
		t.Fatalf("GET /channels = %d: %s", response.Code, body)
	}
	for header, want := range map[string]string{"Content-Type": "application/json", "Cache-Control": "no-cache"} {
		if got := response.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	testgolden.Assert(t, "channels", body)
}

// TestTheChannelListIgnoresNowMSAndMovesNoDeliveryMetric is OUT-13's last two
// sentences: the list is the node's own state, so a ?nowMS (here an hour
// before the origin's clock, which would change the programme now) answers as
// no ?nowMS does, and a request counts in no open_origin_delivery series. Were
// either to change, it is a deliberate edit to OUT-13.
func TestTheChannelListIgnoresNowMSAndMovesNoDeliveryMetric(t *testing.T) {
	metrics := monitor.NewMetrics()
	origin := channelsOriginCounting(t, metrics)
	plain, _ := get(t, origin, "/channels")
	pinned, response := get(t, origin, "/channels?nowMS="+decimal(originEpoch.Add(-time.Hour).UnixMilli()))
	if response.Code != http.StatusOK || string(pinned) != string(plain) {
		t.Errorf("GET /channels?nowMS = %d %s, want 200 and %s, as with no nowMS", response.Code, pinned, plain)
	}

	families, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, family := range families {
		if strings.HasPrefix(family.GetName(), "open_origin_delivery_") && len(family.GetMetric()) > 0 {
			t.Errorf("%s holds %d series after /channels, want none", family.GetName(), len(family.GetMetric()))
		}
	}
}

// TestAnOriginWithNoChannelListAnswersAnEmptyList: nil Channels lists none,
// and none is [] rather than null, which a page's loop over it would choke on.
func TestAnOriginWithNoChannelListAnswersAnEmptyList(t *testing.T) {
	body, response := get(t, mediaRoutes(t).(*Origin), "/channels")
	if response.Code != http.StatusOK || string(body) != "[]" {
		t.Fatalf("GET /channels = %d %q, want 200 []", response.Code, body)
	}
}

// TestTheChannelListAnswersHeadAndRefusesOtherMethods is criterion 3. HEAD
// goes over a real server, since net/http is what drops a HEAD's body.
func TestTheChannelListAnswersHeadAndRefusesOtherMethods(t *testing.T) {
	origin := channelsOrigin(t)
	body, got := get(t, origin, "/channels")

	server := httptest.NewServer(origin)
	t.Cleanup(server.Close)
	head, err := http.Head(server.URL + "/channels")
	if err != nil {
		t.Fatalf("HEAD /channels: %v", err)
	}
	headBody, _ := io.ReadAll(head.Body)
	_ = head.Body.Close()
	if head.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Errorf("HEAD /channels = %d with %d body bytes, want 200 and none", head.StatusCode, len(headBody))
	}
	for _, header := range []string{"Content-Type", "Cache-Control", "Content-Length"} {
		if head.Header.Get(header) != got.Header().Get(header) {
			t.Errorf("HEAD %s = %q, GET's is %q", header, head.Header.Get(header), got.Header().Get(header))
		}
	}
	if got.Header().Get("Content-Length") != decimal(int64(len(body))) {
		t.Errorf("GET Content-Length = %q for %d bytes", got.Header().Get("Content-Length"), len(body))
	}

	post := httptest.NewRecorder()
	origin.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/channels", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /channels = %d, want 405", post.Code)
	}
}

// TestATokenProtectedNodeListsItsChannelsWithoutOne is criterion 2, on the
// composed listeners: the control plane behind a bearer token refuses a
// request with none, and the public listener's channel list answers it.
func TestATokenProtectedNodeListsItsChannelsWithoutOne(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_CHANNELS_TOKEN", "a-control-token-for-this-test")
	logger := slog.New(slog.DiscardHandler)
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`channels: "ch-a": {}`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	guarded := config.ListenerConfig{Host: "127.0.0.1", Auth: &config.AuthConfig{
		Mode:     config.AuthModeBearer,
		TokenRef: &config.SecretRef{Env: "OPEN_ORIGIN_TEST_CHANNELS_TOKEN"},
	}}
	auth, err := monitor.NewAuth(guarded, logger)
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}
	clock := timing.NewScriptedClock(originEpoch)
	control := monitor.NewControlHandler(monitor.Options{
		Store:     config.NewStore(cfg),
		Health:    monitor.NewHealth(clock),
		Readiness: &monitor.Readiness{},
		Metrics:   monitor.NewMetrics(),
		Clock:     clock,
		Logger:    logger,
		Auth:      auth,
		Reconcile: func(context.Context, *config.Config) []hub.ReconcileStep { return nil },
	})
	listeners := start(t, control, channelsOrigin(t))

	if code := status(t, listeners.ControlAddr(), "/api/streams"); code != http.StatusUnauthorized {
		t.Fatalf("control /api/streams with no token = %d, want 401: the fixture's control plane is not guarded", code)
	}
	code, body := response(t, listeners.PublicAddr(), "/channels")
	if code != http.StatusOK || body == "[]" {
		t.Errorf("public /channels with no token = %d %q, want 200 and the list", code, body)
	}
}
