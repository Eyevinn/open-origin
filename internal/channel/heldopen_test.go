package channel

import (
	"bytes"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: media the sink holds while a degraded start waits out its grace
// (dev-1952). An encoder restart, a rate change, a format change or an epoch no
// sample entry can carry, held before the open, replays after it as it would
// have arrived, and none of it is dropped below the handover.

// drainHeldDegraded drains units through a degraded start whose declared v540
// never describes itself, so the sink holds everything until the grace expires,
// and fails the test if the sink dropped any of it.
func drainHeldDegraded(t *testing.T, units []api.MediaUnit, grace time.Duration) (trunkRun, *store.Memory) {
	t.Helper()
	run, segments, tracker, err := drainHeld(t, units, grace)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if dropped := tracker.droppedOnTracks(monitor.EdgeSink); len(dropped) != 0 {
		t.Errorf("the sink dropped %v; media held before the open never reached the archive", dropped)
	}
	return run, segments
}

// drainHeld is drainHeldDegraded without its verdicts, for a stream the sink
// is meant to drop some of.
func drainHeld(t *testing.T, units []api.MediaUnit, grace time.Duration) (trunkRun, *store.Memory, *recordingStates, error) {
	t.Helper()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	tracker := &recordingStates{}

	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = append(declaredFixtureTracks(),
		trackSpec{id: "v540", kind: kindOf("video"), timescale: timing.VideoTimescale, bandwidth: 1_200_000})
	options.StartPolicy = startPolicyDegraded
	options.StartGrace = grace
	options.Report = tracker
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range units {
			in <- unit
		}
	}()
	err := sink.Drain(t.Context(), in, nil)
	return trunkRun{sink: sink, segments: segments, events: events}, segments, tracker, err
}

// TestAnEncoderRestartBeforeADegradedOpenDropsNoHeldMedia is dev-1952. A declared
// track that never describes itself holds the Configuration for the start
// grace, and the encoder restarts inside it: the sink holds the media from
// before the restart and the media from after it. The Configuration opens on the
// oldest held unit's anchor, so the held restart opens Interval 2 through the
// re-anchor path, as it does when it lands after the open. Before, Interval 1
// opened on the newest held unit's anchor and the media before the restart
// mapped below its handover, where the sink dropped it: four seconds here, ten
// on the lane dev-1950 declared.
func TestAnEncoderRestartBeforeADegradedOpenDropsNoHeldMedia(t *testing.T) {
	t.Parallel()
	// Past the restart at 4 s, so the restart is held when the grace expires.
	run, segments := drainHeldDegraded(t, restartUnits(sinkEpoch, 100, nil), 6*time.Second)

	opened := 0
	for _, event := range run.timelineEvents(t) {
		if _, ok := event.(api.IntervalOpened); ok {
			opened++
		}
	}
	if opened != 2 {
		t.Errorf("the log opened %d Intervals, want 2: the oldest held anchor's and the restart's", opened)
	}

	// Eight seconds on a 2 s grid is four positions, and the restart at 4 s puts
	// the first two before it.
	if got := storedSegments(t, segments, "v720"); len(got) != 4 {
		t.Errorf("v720 stored positions %v, want four: two before the restart and two after it", got)
	}
}

// TestARateChangeBeforeADegradedOpenKeepsBothRates is dev-1952's rate-change
// shape: the encoder comes back at 50 fps at 6 s, inside the grace. The first
// Configuration opens at the oldest held unit's 25 fps and the held change
// reconfigures to 50 fps, as it does when it lands after the open. Before, the
// first Configuration opened at 50 fps and the six seconds at 25 fps were
// dropped at the sink.
func TestARateChangeBeforeADegradedOpenKeepsBothRates(t *testing.T) {
	t.Parallel()
	// Past the change at 6 s, so it is held when the grace expires.
	run, segments := drainHeldDegraded(t, rerateUnits(sinkEpoch), 9*time.Second)

	var opened []api.ConfigurationOpened
	for _, event := range run.timelineEvents(t) {
		if typed, ok := event.(api.ConfigurationOpened); ok {
			opened = append(opened, typed)
		}
	}
	if len(opened) != 2 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 2: one per rate", len(opened))
	}
	for i, want := range []api.Rational{{Num: 25, Den: 1}, {Num: 50, Den: 1}} {
		if got := opened[i].Grid.FrameRate; got != want {
			t.Errorf("Configuration %d's rate is %d/%d, want %d/%d", i+1, got.Num, got.Den, want.Num, want.Den)
		}
	}

	// Six seconds at 25 fps is three positions on a 2 s grid; the four seconds at
	// 50 fps after it are two.
	for i, want := range []int{3, 2} {
		if got := storedSegmentsUnderConfig(t, segments, opened[i].ConfigID, "v720"); len(got) != want {
			t.Errorf("v720 stored positions %v under Configuration %d, want %d", got, i+1, want)
		}
	}
}

// TestAFormatChangeBeforeADegradedOpenOpensOnTheFirstSets is dev-2101: the encoder
// restarts at 4 s on a new SPS, inside the grace. Configuration 1 opens on each
// track's first held parameter sets, beside the oldest held unit's grid, and the
// held change reconfigures to Configuration 2, as it does when it lands after
// the open. Before, Configuration 1 opened on the newest SPS, so the first
// replayed unit reconfigured away from it: three Configurations, the first empty.
func TestAFormatChangeBeforeADegradedOpenOpensOnTheFirstSets(t *testing.T) {
	t.Parallel()
	changed := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}
	// Past the restart at 4 s, so the change is held when the grace expires.
	run, segments := drainHeldDegraded(t, restartUnits(sinkEpoch, 100, changed), 6*time.Second)

	var opened []api.ConfigurationOpened
	for _, event := range run.timelineEvents(t) {
		if typed, ok := event.(api.ConfigurationOpened); ok {
			opened = append(opened, typed)
		}
	}
	if len(opened) != 2 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 2: one per SPS", len(opened))
	}
	for i, want := range [][]byte{reconf720SPS, reconf1080SPS} {
		for _, init := range opened[i].Inits {
			if init.Track == "v720" && !bytes.Equal(init.ParamSets.Records[0], want) {
				t.Errorf("Configuration %d's v720 init carries SPS %x, want %x", i+1, init.ParamSets.Records[0], want)
			}
		}
		// The restart at 4 s splits eight seconds on a 2 s grid in two.
		if got := storedSegmentsUnderConfig(t, segments, opened[i].ConfigID, "v720"); len(got) != 2 {
			t.Errorf("v720 stored positions %v under Configuration %d, want 2", got, i+1)
		}
	}
}

// TestAnUnpackageableHeldEpochDoesNotFailTheOpen is dev-2101's other half: the
// Configuration opens on each track's first *packageable* held sets. An 88.2 kHz
// ASC no mp4a sample entry can carry is the hostile epoch, on the first or the
// second held audio unit. Whichever it is, the channel opens on the clean one and
// meets the hostile one after the open, where the sink quarantines it (dev-658).
// Before, the open was built from one end of the hold, so one of the two orders
// failed the start with "describing track a-main".
func TestAnUnpackageableHeldEpochDoesNotFailTheOpen(t *testing.T) {
	t.Parallel()
	hostile := &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x10, 0x90}}}
	clean := &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
	for _, c := range []struct {
		name        string
		first, then *api.ParamSets
	}{
		{"the first held epoch is unpackageable", hostile, clean},
		{"the last held epoch is unpackageable", clean, hostile},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			units := restartUnits(sinkEpoch, 1000, nil)
			audio := 0
			for i := range units {
				if units[i].TrackID != "a-main" {
					continue
				}
				switch audio {
				case 0:
					units[i].ParamSets = c.first
				case 1:
					units[i].ParamSets = c.then
				}
				audio++
			}
			run, segments, tracker, err := drainHeld(t, units, 6*time.Second)
			if err != nil {
				t.Fatalf("Drain: %v; the start failed on a held epoch the open did not need", err)
			}
			var opened []api.ConfigurationOpened
			for _, event := range run.timelineEvents(t) {
				if typed, ok := event.(api.ConfigurationOpened); ok {
					opened = append(opened, typed)
				}
			}
			if len(opened) != 1 {
				t.Fatalf("the log holds %d ConfigurationOpened rows, want 1", len(opened))
			}
			for _, init := range opened[0].Inits {
				if init.Track == "a-main" && !bytes.Equal(init.ParamSets.Records[0], reconfASC) {
					t.Errorf("a-main's init carries ASC %x, want the clean %x", init.ParamSets.Records[0], reconfASC)
				}
			}
			if got := storedSegmentsUnderConfig(t, segments, opened[0].ConfigID, "v720"); len(got) != 4 {
				t.Errorf("v720 stored positions %v, want 4", got)
			}

			// The hostile epoch is quarantined after the open, as dev-658 does for one
			// that arrives there: every a-main unit from it until the next clean
			// epoch is dropped at the sink. First, that is the one hostile unit and
			// a-main keeps all four positions; last, it is every audio unit but the
			// first, and a-main keeps the one position that unit fills.
			wantDropped, wantPositions := 1, 4
			if c.then == hostile {
				wantDropped, wantPositions = audio-1, 1
			}
			if got := tracker.droppedOnTracks(monitor.EdgeSink)["a-main"]; got != wantDropped {
				t.Errorf("the sink dropped %d a-main units, want %d: the hostile epoch's", got, wantDropped)
			}
			if got := storedSegmentsUnderConfig(t, segments, opened[0].ConfigID, "a-main"); len(got) != wantPositions {
				t.Errorf("a-main stored positions %v, want %d", got, wantPositions)
			}
		})
	}
}
