package timeline_test

import (
	"errors"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The measured bitrate is the second thing this package updates in place, and
// the properties it needs are not quite the watermark's: the peak is monotonic
// for a reason of its own, and the average deliberately is not. Each test below
// is a way a renderer could be handed a number worse than the declaration it
// replaces.
//
// internal/output's bitrate_test.go (same basename) proves the number is
// correctly measured at write time before it ever reaches this log. This file
// proves what the log does with it once published: monotonic peak, non-monotonic
// average.

// TestAMeasuredPeakNeverFalls. A multivariant playlist is fetched once by most
// clients and cached, so a peak that could fall later is one nobody re-reads,
// while a peak that was ever too low is a stall. Restating a lower figure is how
// an ordinary quiet segment arrives, so it is ignored rather than refused.
func TestAMeasuredPeakNeverFalls(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	for _, peak := range []int{3_000_000, 3_458_830, 2_900_000, 3_100_000} {
		if err := log.PublishBitrate(scope("ch-a", 1, 0), "v720", peak, 3_000_000); err != nil {
			t.Fatalf("PublishBitrate(%d): %v", peak, err)
		}
	}

	peak, _ := log.MeasuredBitrate("ch-a", 1)
	if got, want := peak["v720"], 3_458_830; got != want {
		t.Errorf("the peak is %d, want %d — a quieter segment lowered it", got, want)
	}
}

// TestAMeasuredAverageIsTheNewestOne, which is the opposite rule from the peak
// beside it and is the right one: a mean moves in both directions by definition,
// and freezing it at its highest would leave AVERAGE-BANDWIDTH describing
// whatever the noisiest stretch produced for the rest of the Configuration.
// Nothing depends on it being safe, because a renderer states it only under a
// peak that already is.
func TestAMeasuredAverageIsTheNewestOne(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	for _, average := range []int{3_400_000, 3_200_000, 3_050_000} {
		if err := log.PublishBitrate(scope("ch-a", 1, 0), "v720", 3_458_830, average); err != nil {
			t.Fatalf("PublishBitrate(average %d): %v", average, err)
		}
	}

	_, average := log.MeasuredBitrate("ch-a", 1)
	if got, want := average["v720"], 3_050_000; got != want {
		t.Errorf("the average is %d, want the newest %d", got, want)
	}
}

// TestAMeasuredBitrateIsFencedLikeAnAppend. A demoted leader must not move a
// number its successor now owns, for the same reason it cannot append: the two
// would be making contradictory claims about one channel (HA-3).
func TestAMeasuredBitrateIsFencedLikeAnAppend(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	if err := log.PublishBitrate(scope("ch-a", 1, 7), "v720", 3_000_000, 2_800_000); err != nil {
		t.Fatalf("publishing at the current term: %v", err)
	}

	err := log.PublishBitrate(scope("ch-a", 1, 6), "v720", 9_000_000, 9_000_000)
	if !errors.Is(err, api.ErrStaleTerm) {
		t.Fatalf("a stale term published a bitrate: %v", err)
	}

	peak, average := log.MeasuredBitrate("ch-a", 1)
	if got, want := peak["v720"], 3_000_000; got != want {
		t.Errorf("the peak is %d, want %d — the fenced writer moved it anyway", got, want)
	}
	if got, want := average["v720"], 2_800_000; got != want {
		t.Errorf("the average is %d, want %d — the fenced writer moved it anyway", got, want)
	}
}

// TestAMeasuredBitrateBelongsToOneConfigurationAndOneTrack. Keying by
// Configuration is what bounds the monotonic peak's cost: a re-encoded ladder
// mints a new ConfigID and starts a fresh peak, so one spike does not follow a
// channel forever. And one rendition's spike must not raise another's
// declaration, which would invert an ABR ladder.
func TestAMeasuredBitrateBelongsToOneConfigurationAndOneTrack(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	for _, published := range []struct {
		configID api.ConfigID
		track    api.TrackID
		peak     int
	}{
		{1, "v720", 9_000_000},
		{2, "v720", 3_400_000},
		{2, "v540", 1_300_000},
	} {
		if err := log.PublishBitrate(
			scope("ch-a", published.configID, 0), published.track, published.peak, published.peak,
		); err != nil {
			t.Fatalf("PublishBitrate: %v", err)
		}
	}

	peak, _ := log.MeasuredBitrate("ch-a", 2)
	if got, want := peak["v720"], 3_400_000; got != want {
		t.Errorf("configuration 2's v720 peak is %d, want %d — the previous ladder's spike carried over",
			got, want)
	}
	if got, want := peak["v540"], 1_300_000; got != want {
		t.Errorf("v540's peak is %d, want %d — a sibling rendition's spike reached it", got, want)
	}
	if got, want := len(peak), 2; got != want {
		t.Errorf("configuration 2 answers for %d tracks, want %d", got, want)
	}
}

// TestAnUnmeasuredTrackIsAbsentRatherThanZero. Absence is what a renderer falls
// back to the operator's declaration on, so a zero entry would state
// BANDWIDTH=0 for a track nobody had weighed yet. The average has a second
// absence of its own: a track can have a peak and no average, and a variant
// states AVERAGE-BANDWIDTH only when every track it is built from has one.
func TestAnUnmeasuredTrackIsAbsentRatherThanZero(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	if err := log.PublishBitrate(scope("ch-a", 1, 0), "v720", 3_000_000, 0); err != nil {
		t.Fatalf("PublishBitrate: %v", err)
	}
	if err := log.PublishBitrate(scope("ch-a", 1, 0), "a-main", 0, 0); err != nil {
		t.Fatalf("PublishBitrate with nothing measured: %v", err)
	}

	peak, average := log.MeasuredBitrate("ch-a", 1)
	if got, claimed := peak["v720"], true; peak["v720"] != 3_000_000 || !claimed {
		t.Errorf("the measured peak reads as %d, want 3000000", got)
	}
	if _, claimed := average["v720"]; claimed {
		t.Error("a track with no average has one, so a variant would state AVERAGE-BANDWIDTH from nothing")
	}
	if _, claimed := peak["a-main"]; claimed {
		t.Error("a track nobody measured has a peak, so a renderer cannot fall back to the declaration")
	}
	if peak, average := log.MeasuredBitrate("ch-nothing", 1); peak != nil || average != nil {
		t.Errorf("a channel with no measurements answered with %v/%v", peak, average)
	}
}

// TestTheBitrateMapsHandedOutAreNotTheLiveOnes. They are read on every manifest
// request, from goroutines holding no lock of this package's, so handing out the
// live state would put a data race on the delivery path — the same reason
// Records clones. Asserted by mutating what a caller got and re-reading, because
// the race detector only fails a test that actually races.
func TestTheBitrateMapsHandedOutAreNotTheLiveOnes(t *testing.T) {
	log := timeline.New()
	t.Cleanup(func() { _ = log.Close() })

	if err := log.PublishBitrate(scope("ch-a", 1, 0), "v720", 3_000_000, 2_800_000); err != nil {
		t.Fatalf("PublishBitrate: %v", err)
	}

	peak, average := log.MeasuredBitrate("ch-a", 1)
	peak["v720"], average["v720"] = -1, -1
	peak["a-main"], average["a-main"] = -1, -1

	peak, average = log.MeasuredBitrate("ch-a", 1)
	if got, want := peak["v720"], 3_000_000; got != want {
		t.Errorf("a caller's edit changed the stored peak to %d, want %d", got, want)
	}
	if got, want := average["v720"], 2_800_000; got != want {
		t.Errorf("a caller's edit changed the stored average to %d, want %d", got, want)
	}
	if _, leaked := peak["a-main"]; leaked {
		t.Error("a caller's insertion reached the stored measurements")
	}
}
