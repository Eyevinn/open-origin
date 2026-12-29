package channel

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestADeclaredFrameRateOverridesTheFeedItContradicts is TIME-3's "an
// operator's configured frame rate overrides the estimate" through the channel:
// 25 fps declared over a 30000/1001 feed publishes a 25 fps grid, and the
// contradiction is said once. internal/timing's
// TestADeclaredFrameRateIsTakenAndAContradictionIsWarnedOnce holds the stage's
// half; this one holds that SinkOptions.FrameRate is what reaches it.
//
// The feed is the capture's first two GOPs, retimed to 3003 ticks at 90 kHz.
// Two GOPs because no GOP of 1001/30000 s frames divides d = 2 s: two IDRs are
// one IDR step, which locks no cadence, so checkGOP never fails the channel
// before the rate it published can be read (dev-1169).
func TestADeclaredFrameRateOverridesTheFeedItContradicts(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	defer func() { _ = events.Close() }()

	var units []fixtureUnit
	idrs := 0
	for _, unit := range readFixture(t) {
		if unit.track != "v720" {
			continue
		}
		if unit.randomAccess {
			idrs++
		}
		if idrs > 2 {
			break
		}
		i := int64(len(units))
		unit.pts, unit.dts = i*3003, i*3003
		unit.arrivalOffset = time.Duration(i) * time.Second * 1001 / 30000
		units = append(units, unit)
	}

	var logged strings.Builder
	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = declaredFixtureTracks()[:1]
	options.FrameRate = api.Rational{Num: 25, Den: 1}
	options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

	sink := NewSink(options)
	media, sourceEvents, err := syntheticSource(units, sinkEpoch)(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	lock, err := api.TimingLockAt(publishedBy(t, events, "ch-a"), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel's timeline: %v", err)
	}
	if got, want := lock.Grid.FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the published rate is %d/%d, want the declared %d/%d over a 30000/1001 feed",
			got.Num, got.Den, want.Num, want.Den)
	}
	if got := strings.Count(logged.String(), "contradicts the declared frame rate"); got != 1 {
		t.Errorf("the channel logged %d contradiction warnings, want 1:\n%s", got, logged.String())
	}
	for _, rendered := range []string{"declared=25/1", "observed=30000/1001", "channel=ch-a"} {
		if !strings.Contains(logged.String(), rendered) {
			t.Errorf("the warning does not name %s:\n%s", rendered, logged.String())
		}
	}
}
