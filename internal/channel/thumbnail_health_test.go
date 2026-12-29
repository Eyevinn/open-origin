package channel

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The thumbnail track against the node's health (dev-1005): the stage writes a
// sheet a span apart, about thirty seconds, by design, so what is held here is
// that health reads the media tracks and not the image track. The stage itself
// is thumbnail_test.go's.

// TestAThumbnailTrackIsNeitherFreshnessNorReadiness is F4 (dev-1005): the image
// track is not in MON-11's freshness, and so never holds /readyz, which the user
// guide promises. Its stage writes one sheet every three tiles of about ten
// seconds, so a -thumbs reading would sweep past the 10s bound between two
// sheets while every media track stays fresh, and the node would leave rotation
// over a track that is working.
//
// The run is a filled ladder over a real monitor.Health, read through the real
// /readyz under the freshness policy: the one policy that reads freshness alone,
// since a FILLER channel is not ready under the other two whatever its tracks do.
// Readiness is read at every poll of eighty seconds of fill, which spans more
// than one gap between sheets.
func TestAThumbnailTrackIsNeitherFreshnessNorReadiness(t *testing.T) {
	t.Parallel()
	var health *monitor.Health
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		health = monitor.NewHealth(o.Clock)
		o.Report = health.Channel("ch-a")
		o.Thumbnails = preview.New(builtinPreview(t, preview.NewCells()))
	})
	readyz := readyzOver(t, health)

	run.feed(ladderFixture(readFixture(t)))
	var held string
	for elapsed := pollStep; elapsed <= 80*time.Second; elapsed += pollStep {
		run.starve(pollStep)
		if body, ready := readyz(); !ready && held == "" {
			held = fmt.Sprintf("%s into the fill, /readyz answered %q", elapsed, body)
		}
	}
	if held != "" {
		t.Error(held)
	}

	opened := configurations(t, run)
	thumbs := api.TrackRef{Channel: "ch-a", ConfigID: opened[0].ConfigID}
	for _, ref := range opened[0].Inits {
		if _, kind := iframe.ParentOf(ref.Track); kind == iframe.KindThumbnail {
			thumbs.Track = ref.Track
		}
	}
	if thumbs.Track == "" {
		t.Fatalf("a ladder with thumbnails opened with inits %v and no image track", opened[0].Inits)
	}
	// Two sheets, so the run held a whole gap between them: what a -thumbs
	// freshness reading would have gone stale across. They are written off the
	// stage's own goroutine, so the wait is for the store to hold them.
	for deadline := time.Now().Add(testsupport.WaitCap(t)); len(run.segments.SegmentNumbers(thumbs)) < 2; {
		if time.Now().After(deadline) {
			t.Fatalf("eighty seconds of fill stored %s at %v, want two sheets",
				thumbs.Track, run.segments.SegmentNumbers(thumbs))
		}
		time.Sleep(time.Millisecond)
	}

	freshness := health.Content()["ch-a"].Freshness
	if _, read := freshness[thumbs.Track]; read {
		t.Errorf("freshness reads the image track %s: %v", thumbs.Track, freshness)
	}
	// The tile track still has its reading, so what is withheld is the image
	// track and not the channel's freshness altogether.
	tile, _ := iframe.ParentOf(thumbs.Track)
	if age, ok := freshness[tile]; !ok || age > time.Minute {
		t.Errorf("freshness is %v, want a reading for the tile track %s", freshness, tile)
	}
}

// runningA is a node whose one admitted channel is ch-a, running.
type runningA struct{}

func (runningA) Snapshot() []hub.State {
	return []hub.State{{ID: "ch-a", Lifecycle: hub.LifecycleRunning}}
}

// readyzOver is the control plane's /readyz over health, for a node whose one
// channel is ch-a, under the freshness policy at its default bound. It answers
// the body and whether the node is ready.
func readyzOver(t *testing.T, health *monitor.Health) func() (string, bool) {
	t.Helper()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`readiness: policy: "freshness"`)))
	if err != nil {
		t.Fatalf("loading the readiness document: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	auth, err := monitor.NewAuth(cfg.Listeners.Control, logger)
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}
	control := monitor.NewControlHandler(monitor.Options{
		Store:     config.NewStore(cfg),
		Channels:  runningA{},
		Health:    health,
		Readiness: &monitor.Readiness{},
		Metrics:   monitor.NewMetrics(),
		Clock:     timing.SystemClock{},
		Logger:    logger,
		Auth:      auth,
		Reconcile: func(context.Context, *config.Config) []hub.ReconcileStep { return nil },
	})
	return func() (string, bool) {
		recorder := httptest.NewRecorder()
		control.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
		return strings.TrimSpace(recorder.Body.String()), recorder.Code == http.StatusOK
	}
}
