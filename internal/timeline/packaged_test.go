package timeline_test

import (
	"errors"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The watermark is the one thing this package updates in place, so the properties
// the log gets from being append-only have to be asserted here instead of
// inherited. Each of the three below is a way a renderer could be handed a number
// that is worse than the predictive guess it replaced.

func scope(channel api.ChannelID, configID api.ConfigID, term api.Term) api.WriteScope {
	return api.WriteScope{Channel: channel, ConfigID: configID, Term: term}
}

// TestAWatermarkNeverRegresses. A renderer lists what the watermark covers, so a
// watermark that went backwards would retract positions a client has already been
// told about and fetched — a worse statement than the predictive one, not a safer
// one. Restating an older position is how an out-of-order or replayed completion
// arrives, so it is ignored rather than refused.
func TestAWatermarkNeverRegresses(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	for _, through := range []int64{100, 104, 101, 103} {
		if err := log.PublishPackaged(scope("ch-a", 1, 0), "v720", through); err != nil {
			t.Fatalf("PublishPackaged(%d): %v", through, err)
		}
	}

	if got, want := log.PackagedThrough("ch-a", 1)["v720"], int64(104); got != want {
		t.Errorf("the watermark is %d, want %d — a later position was overwritten by an earlier one",
			got, want)
	}
}

// TestAWatermarkIsFencedLikeAnAppend. A demoted leader must not move a watermark
// its successor now owns, for the same reason it cannot append: the two would be
// making contradictory claims about one channel (HA-3). Matched by identity
// through errors.Is, the way internal/hub already reads the sentinel.
func TestAWatermarkIsFencedLikeAnAppend(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	if err := log.PublishPackaged(scope("ch-a", 1, 7), "v720", 100); err != nil {
		t.Fatalf("publishing at the current term: %v", err)
	}

	err := log.PublishPackaged(scope("ch-a", 1, 6), "v720", 200)
	if !errors.Is(err, api.ErrStaleTerm) {
		t.Fatalf("a stale term published a watermark: %v", err)
	}
	if got, want := log.PackagedThrough("ch-a", 1)["v720"], int64(100); got != want {
		t.Errorf("the watermark is %d, want %d — the fenced writer moved it anyway", got, want)
	}
}

// TestAWatermarkBelongsToOneConfigurationAndOneTrack. Segment numbers live in a
// {configID, track} namespace (ADR-0004), so a number from the Configuration
// before this one names a position on a grid the current document does not
// describe — and one track's stall must not shorten another's window.
func TestAWatermarkBelongsToOneConfigurationAndOneTrack(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	for _, published := range []struct {
		scope   api.WriteScope
		track   api.TrackID
		through int64
	}{
		{scope("ch-a", 1, 0), "v720", 100},
		{scope("ch-a", 2, 0), "v720", 5},
		{scope("ch-a", 1, 0), "a-main", 99},
		{scope("ch-b", 1, 0), "v720", 4000},
	} {
		if err := log.PublishPackaged(published.scope, published.track, published.through); err != nil {
			t.Fatalf("PublishPackaged: %v", err)
		}
	}

	first := log.PackagedThrough("ch-a", 1)
	if got, want := first["v720"], int64(100); got != want {
		t.Errorf("ch-a/1/v720 is %d, want %d", got, want)
	}
	if got, want := first["a-main"], int64(99); got != want {
		t.Errorf("ch-a/1/a-main is %d, want %d", got, want)
	}
	if got, want := len(first), 2; got != want {
		t.Errorf("ch-a's first Configuration has %d watermarks, want %d: %v", got, want, first)
	}
	if got, want := log.PackagedThrough("ch-a", 2)["v720"], int64(5); got != want {
		t.Errorf("ch-a/2/v720 is %d, want %d — a Configuration inherited another's numbering", got, want)
	}
}

// TestAnUnclaimedTrackIsAbsentRatherThanZero. Zero is a real grid position — the
// first two seconds of 1 January 1970 — so a renderer that could not tell absence
// from it would list nothing at all for a track nobody had published for, instead
// of falling back to the predictive edge.
func TestAnUnclaimedTrackIsAbsentRatherThanZero(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	if err := log.PublishPackaged(scope("ch-a", 1, 0), "v720", 0); err != nil {
		t.Fatalf("PublishPackaged: %v", err)
	}

	watermarks := log.PackagedThrough("ch-a", 1)
	if through, claimed := watermarks["v720"]; !claimed || through != 0 {
		t.Errorf("a published position 0 reads as %d/%v, want 0/true", through, claimed)
	}
	if _, claimed := watermarks["a-main"]; claimed {
		t.Error("a track nobody published for has an entry, so a renderer cannot fall back")
	}
	if _, claimed := log.PackagedThrough("ch-nothing", 1)["v720"]; claimed {
		t.Error("a channel with no watermarks answered with one")
	}
}

// TestTheWatermarkMapHandedOutIsNotTheLiveOne. It is read on every manifest
// request, from goroutines holding no lock of this package's, so handing out the
// live map would put a data race on the delivery path — the same reason Records
// clones. Asserted by mutating what a caller got and re-reading, because the race
// detector only fails a test that actually races.
func TestTheWatermarkMapHandedOutIsNotTheLiveOne(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	if err := log.PublishPackaged(scope("ch-a", 1, 0), "v720", 100); err != nil {
		t.Fatalf("PublishPackaged: %v", err)
	}

	handed := log.PackagedThrough("ch-a", 1)
	handed["v720"] = -1
	handed["a-main"] = -1

	again := log.PackagedThrough("ch-a", 1)
	if got, want := again["v720"], int64(100); got != want {
		t.Errorf("a caller's edit changed the stored watermark to %d, want %d", got, want)
	}
	if _, leaked := again["a-main"]; leaked {
		t.Error("a caller's insertion reached the stored watermarks")
	}
}
