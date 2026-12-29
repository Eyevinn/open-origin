package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestARestartThatAddsATrackOpensANewConfiguration is TIME-6's other half
// beside TestARestartReusesTheConfigurationRatherThanMintingOne: a
// Configuration is its grid, its track set and its inits (Sink.matches), so a
// restart on the same grid whose declaration gained a rendition is a new one.
//
// A track the restart dropped is caught twice over — the inits loop in
// Sink.matches finds nothing observed for it — but one it added is visited only
// by the track-set compare. Resuming here would put a rendition into a
// namespace a player already holds, with no Period or discontinuity in front of
// it, and with nothing red (dev-1169).
func TestARestartThatAddsATrackOpensANewConfiguration(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	defer func() { _ = events.Close() }()

	all := declaredFixtureTracks()
	videoOnly := slices.DeleteFunc(slices.Clone(all), func(track trackSpec) bool { return track.id != "v720" })

	first := runTracksOn(t, segments, events, sinkEpoch, videoOnly)
	if got := first.ConfigID(); got != 1 {
		t.Fatalf("the first run, on {v720}, wrote under Configuration %d, want 1", got)
	}

	second := runTracksOn(t, segments, events, sinkEpoch.Add(20*time.Second), all)
	if got := second.ConfigID(); got == first.ConfigID() {
		t.Errorf("a restart on {v720, a-main} resumed Configuration %d, whose track set is {v720}; "+
			"an added track must open a new one", got)
	}
}

// runTracksOn is runTrunkOn for a declaration narrower than the fixture: only
// the declared tracks' units are fed, because a restart with a different
// declaration is a restart whose encoder sends what it declares.
func runTracksOn(t *testing.T, segments *store.Memory, events *timeline.InProcess,
	base time.Time, tracks []trackSpec) trunkRun {
	t.Helper()

	options := sinkOptions(segments, events, base)
	options.Tracks = tracks
	declared := func(id api.TrackID) bool {
		return slices.ContainsFunc(tracks, func(track trackSpec) bool { return track.id == id })
	}
	units := slices.DeleteFunc(readFixture(t), func(unit fixtureUnit) bool { return !declared(unit.track) })

	sink := NewSink(options)
	media, sourceEvents, err := syntheticSource(units, base)(t.Context())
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
	return trunkRun{sink: sink, segments: segments, events: events}
}
