package monitor

import (
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The thumbnail-failures family describes an optional feature, so a restart
// onto a Configuration without thumbnails drops it, and one that keeps them
// keeps its counts, as the per-track counters do (dev-1140, decision CC-Q2).
func TestThumbnailFailuresFollowTheOpenedConfiguration(t *testing.T) {
	const family = `open_origin_thumbnail_failures_total{channel="ch-a",`
	tracks, inputs := []api.TrackID{"v720"}, []string{"primary"}
	reasons := []string{"budget", "panic", "decode", "unsupported", "queue", "no_idr"}

	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	first := health.Open("ch-a", tracks, inputs, true)
	for _, reason := range reasons {
		first.ThumbnailFailed(reason, 0)
	}
	first.ThumbnailFailed("panic", 1)

	health.Open("ch-a", tracks, inputs, true)
	if series := family + `reason="panic"} 1`; !strings.Contains(scrape(t, health), series) {
		t.Errorf("a restart that keeps thumbnails lost %s", series)
	}

	health.Open("ch-a", tracks, inputs, false)
	if exported := scrape(t, health); strings.Contains(exported, family) {
		t.Errorf("a restart that turned thumbnails off still exports the family:\n%s", exported)
	}
}
