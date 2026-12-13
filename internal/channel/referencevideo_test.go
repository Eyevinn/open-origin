package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the declared reference video (#1664, TIME-8's note): a channel that
// marks a video track `reference: true` hands that track to the stage as the
// one whose IDR alone moves the map, states it on its ConfigurationOpened row,
// and resumes a Configuration only under the same one. Unset, every row and
// every pick is today's (timingcontract_test.go).

// TestTheDeclaredReferenceVideoIsTheOneTheStageIsHanded is criterion 2's pick: a
// marked track is the reference wherever it is declared, and renaming a track
// that is not marked moves nothing, where under today's rule the rename that
// sorts an input first would move the reference to it.
func TestTheDeclaredReferenceVideoIsTheOneTheStageIsHanded(t *testing.T) {
	t.Parallel()
	declare := func(first string) config.ChannelConfig {
		return config.ChannelConfig{Inputs: map[string]config.Input{
			first: {Tracks: []config.Track{{Name: "v1080", Kind: "video"}}},
			"m": {Tracks: []config.Track{
				{Name: "aud", Kind: "audio"},
				{Name: "v540", Kind: "video", Reference: true},
			}},
		}}
	}
	for _, input := range []string{"a", "z"} {
		cfg := declare(input)
		sink := NewSink(SinkOptions{SegmentDuration: sinkSegment, Channel: "ch-a", Tracks: declaredTracks(cfg),
			ReferenceVideo: api.TrackID(cfg.ReferenceVideo())})
		if video, audio := sink.referenceTracks(); video != "v540" || audio != "aud" {
			t.Errorf("v1080 on input %s: the reference pair is (%q, %q), want (v540, aud): the marked "+
				"track, wherever the unmarked one sorts", input, video, audio)
		}
	}
}

// TestADeclaredReferenceNotFirstIsTheOneThatMovesTheMap is criterion 1 through
// the sink and the packager, on the ladder fixture (40 ms frames, d = 2 s): v540,
// the last video declared, is the reference. Its keyframes stepping 30 ms late
// mid-run move the map, which puts v1080 and v720 30 ms early against it, outside
// the band, refused on A26 with the channel on air; and the row states v540.
// Today's pick, v1080, would leave the step a late leg inside the band: nothing
// refused, which is the red the field ignored shows.
func TestADeclaredReferenceNotFirstIsTheOneThatMovesTheMap(t *testing.T) {
	t.Parallel()
	const fixtureClock = 90 // ticks per millisecond
	units := repeated(ladderFixture(readFixture(t)), 4)
	var cut time.Duration
	for i := range units {
		cut = max(cut, units[i].arrivalOffset)
	}
	cut /= 4
	for i := range units {
		if units[i].track == "v540" && units[i].arrivalOffset > cut {
			units[i].pts += 30 * fixtureClock
			units[i].dts += 30 * fixtureClock
		}
	}

	events := newTimeline(t)
	options := sinkOptions(store.NewMemory(store.Options{}), events, sinkEpoch)
	options.Tracks = ladderTracks()
	options.ReferenceVideo = "v540"
	report := &bandReport{Reporter: monitor.NewHealth(timing.NewScriptedClock(sinkEpoch)).Channel("ch-a")}
	options.Report = report

	if err := drainFixture(t, options, units); err != nil {
		t.Fatalf("Drain returned %v, want the channel on air", err)
	}
	for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
		want := track != "v540"
		if got := report.refused[track] > 0; got != want {
			t.Errorf("%s: refused on A26 %t, want %t: only the reference's step moves the map, so "+
				"its siblings, not it, are off it", track, got, want)
		}
	}
	for _, event := range channelEvents(t, events) {
		if opened, ok := event.(api.ConfigurationOpened); ok && opened.ReferenceVideo != "v540" {
			t.Errorf("Configuration %d states reference %q, want v540", opened.ConfigID, opened.ReferenceVideo)
		}
	}
}

// TestAConfigurationIsResumedOnlyUnderTheReferenceItWasOpenedUnder is the
// decision of 2026-11-12 on #1664: the reference is part of the Configuration's
// identity, as any edit of the declaration is, so a restart that marks one, or
// clears it, mints; one that keeps it resumes, adopting it from the row. A row
// that states none and a channel that declares none still resume, as before.
func TestAConfigurationIsResumedOnlyUnderTheReferenceItWasOpenedUnder(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	defer func() { _ = events.Close() }()

	var configurations []api.ConfigID
	for i, reference := range []api.TrackID{"", "", "v720", "v720", ""} {
		base := sinkEpoch.Add(time.Duration(i) * 20 * time.Second)
		options := sinkOptions(segments, events, base)
		options.ReferenceVideo = reference
		run := runSinkOn(t, NewSink(options), base)
		configurations = append(configurations, run.ConfigID())
	}
	if want := []api.ConfigID{1, 1, 2, 2, 3}; !slices.Equal(configurations, want) {
		t.Errorf("runs declaring the references \"\", \"\", v720, v720, \"\" wrote under Configurations %v, "+
			"want %v", configurations, want)
	}
}

// TestMovingTheReferenceMarkAcrossARestartOpensANewConfiguration is the third
// edit TIME-8's note names (decision of 2026-11-12 on #1664): marking and
// clearing are held above, and moving the mark from one video to another opens
// a new Configuration too, because the namespace's Intervals were anchored on
// the other leg. The grid, the track set and the inits do not change with a
// moved mark, so only the reference compare can mint here; one that asked only
// whether a reference is set would resume (probe A4). It runs on the ladder,
// the one fixture that carries a second video to move the mark to, and moves
// it back at the end, which mints again rather than resuming the first.
func TestMovingTheReferenceMarkAcrossARestartOpensANewConfiguration(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := newTimeline(t)

	references := []api.TrackID{"v720", "v720", "v540", "v540", "v720"}
	var configurations []api.ConfigID
	for i, reference := range references {
		base := sinkEpoch.Add(time.Duration(i) * 20 * time.Second)
		options := sinkOptions(segments, events, base)
		options.Tracks = ladderTracks()
		options.ReferenceVideo = reference
		run := restartMintLadderRun(t, NewSink(options), base)
		configurations = append(configurations, run.ConfigID())
	}
	if want := []api.ConfigID{1, 1, 2, 2, 3}; !slices.Equal(configurations, want) {
		t.Errorf("ladder runs declaring the references %v wrote under Configurations %v, want %v: "+
			"a moved mark opens a new Configuration (TIME-8)", references, configurations, want)
	}
}

// restartMintLadderRun is runSinkOn over the ladder fixture, whose three video
// renditions are what a moved reference mark needs.
func restartMintLadderRun(t *testing.T, sink *Sink, base time.Time) trunkRun {
	t.Helper()
	media, sourceEvents, err := syntheticSource(ladderFixture(readFixture(t)), base)(t.Context())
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
	return trunkRun{sink: sink}
}

// runSinkOn is runTrunkOn with the sink built by the caller.
func runSinkOn(t *testing.T, sink *Sink, base time.Time) trunkRun {
	t.Helper()
	media, sourceEvents, err := syntheticSource(readFixture(t), base)(t.Context())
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
	return trunkRun{sink: sink}
}

// TestTheHLSPullReferenceIsTheTrackTheStageIsHanded is #2356's reference on the
// PDT anchor: the hls-pull door measures each track's move against the track
// the sink hands the timing stage, the declared reference, else the first video
// declared, not the first by name.
func TestTheHLSPullReferenceIsTheTrackTheStageIsHanded(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]config.ChannelConfig{
		"one input, v720 then v1080": {Inputs: map[string]config.Input{
			"a": {Tracks: []config.Track{{Name: "v720", Kind: "video"}, {Name: "v1080", Kind: "video"}, {Name: "aud", Kind: "audio"}}},
		}},
		"two inputs, a: video_b, b: video_a": {Inputs: map[string]config.Input{
			"a": {Tracks: []config.Track{{Name: "video_b", Kind: "video"}}},
			"b": {Tracks: []config.Track{{Name: "video_a", Kind: "video"}}},
		}},
	} {
		sink := NewSink(SinkOptions{SegmentDuration: sinkSegment, Channel: "ch-a", Tracks: declaredTracks(cfg),
			ReferenceVideo: api.TrackID(cfg.ReferenceVideo())})
		if want, _ := sink.referenceTracks(); timingReference(cfg) != want {
			t.Errorf("%s: the hls-pull reference is %q, the stage's %q", name, timingReference(cfg), want)
		}
	}
}
