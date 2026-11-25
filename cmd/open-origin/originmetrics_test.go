package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// The console's playback through the control port's /origin/ (operator console
// FR-5, #1511), with the real origin newOrigin builds: internal/monitor cannot
// build one, as internal/output imports it, so this concern lives where serve
// wires the two together.

// TestTheConsolesPlaybackIsCountedAsAnyViewersIs is the user guide's claim that
// /origin/* is "counted in the delivery metrics like any viewer" (the control
// port's table, operator console FR-5): the control handler is built as serve
// builds it, over the origin newOrigin makes with the node's one Metrics, and a
// GET of a segment through /origin moves open_origin_delivery_requests_total by
// one, as the same GET on the public listener would. An origin built with no
// Metrics (slate_test.go builds one) still answers 200 and counts nothing, so
// the status alone cannot say the wiring is there.
//
// What it pins is newOrigin handing its Metrics to the origin, and the control
// handler routing /origin to its Options.Origin. It does not see serve.go's
// call of newOrigin: that call is a one-line argument (the node's metrics) that
// only a run of the whole node reads.
func TestTheConsolesPlaybackIsCountedAsAnyViewersIs(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := timing.NewScriptedClock(spanEpoch.Add(30 * time.Second))
	configs := loadNode(t)
	metrics := monitor.NewMetrics()

	origin, err := newOrigin(store.NewMemory(store.Options{}), fillerSpanOn(t), clock,
		configs, channel.NewSlates(nil), nil, nil, nil, nil, metrics, logger)
	if err != nil {
		t.Fatalf("newOrigin: %v", err)
	}
	cfg, _ := configs.Current()
	auth, err := monitor.NewAuth(cfg.Listeners.Control, logger)
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}
	control := monitor.NewControlHandler(monitor.Options{
		Store:     configs,
		Health:    monitor.NewHealth(clock),
		Readiness: &monitor.Readiness{},
		Metrics:   metrics,
		Clock:     clock,
		Logger:    logger,
		Auth:      auth,
		Origin:    origin,
		Reconcile: func(context.Context, *config.Config) []hub.ReconcileStep { return nil },
	})

	delivered := func() string {
		scrape, _ := get(t, control, "/metrics")
		for _, line := range strings.Split(string(scrape), "\n") {
			if strings.HasPrefix(line, `open_origin_delivery_requests_total{code="200",kind="media"`) {
				return line[strings.LastIndex(line, " ")+1:]
			}
		}
		return "no series"
	}

	if got := delivered(); got != "no series" {
		t.Fatalf("before any request the media series reads %s", got)
	}
	for _, want := range []string{"1", "2"} {
		if _, code := get(t, control, "/origin"+segmentPath(filledPosition)); code != http.StatusOK {
			t.Fatalf("GET /origin%s = %d", segmentPath(filledPosition), code)
		}
		if got := delivered(); got != want {
			t.Errorf("after that GET open_origin_delivery_requests_total{code=\"200\",kind=\"media\"} = %s, want %s: "+
				"the origin the control port serves is not the one counting", got, want)
		}
	}
}
