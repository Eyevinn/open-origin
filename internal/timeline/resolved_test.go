package timeline_test

import (
	"errors"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The resolved-through checkpoint's own rules (dev-1343). internal/channel,
// internal/output and internal/packager have a resolved_test.go too (same
// basename): which channel publishes it, the origin rendering from it, and the
// backstop that publishes it.

// TestTheResolvedCheckpointHasTheWatermarksRules: never regressing, fenced,
// kept apart from the watermark beside it, and absent until published (dev-1343).
// A ruling that went backwards would take back a window's top or a gap mark,
// which is the retraction the checkpoint exists to make impossible.
func TestTheResolvedCheckpointHasTheWatermarksRules(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	if got := log.ResolvedThrough("ch-a", 1); got != nil {
		t.Fatalf("an unpublished channel's rulings are %v, want nil", got)
	}
	for _, through := range []int64{100, 104, 101} {
		if err := log.PublishResolved(scope("ch-a", 1, 7), "v720", through); err != nil {
			t.Fatalf("PublishResolved(%d): %v", through, err)
		}
	}
	if err := log.PublishResolved(scope("ch-a", 1, 6), "v720", 200); !errors.Is(err, api.ErrStaleTerm) {
		t.Fatalf("a stale term published a ruling: %v", err)
	}
	if got, want := log.ResolvedThrough("ch-a", 1)["v720"], int64(104); got != want {
		t.Errorf("the ruling is through %d, want %d", got, want)
	}
	if got := log.PackagedThrough("ch-a", 1); got != nil {
		t.Errorf("publishing a ruling moved the watermark: %v", got)
	}
}
