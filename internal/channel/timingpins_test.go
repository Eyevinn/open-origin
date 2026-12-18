package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Three of the timing behaviours the 2026-10-13 coverage audit found no test
// held (#980 rows 1, 2 and 4; docs/internal/archive/audit/
// requirements-time-demux10-2026-10-13.md §3): each survived a mutation that
// broke it, with every channel test green.

// openedConfigurations is every ConfigurationOpened row the channel logged, in
// order.
func openedConfigurations(events []api.TimelineEvent) []api.ConfigurationOpened {
	var opened []api.ConfigurationOpened
	for _, event := range events {
		if typed, ok := event.(api.ConfigurationOpened); ok {
			opened = append(opened, typed)
		}
	}
	return opened
}

// TestANewConfigurationKeepsTheEpochAsItsAvailabilityStart is TIME-1's "the
// grid is immutable arithmetic" across the two changes that open a
// Configuration on a new grid (#980 row 1): a settled frame-rate change, which
// the timing stage regrids for in place, and a segmentDuration change, which
// is a restart on a new declaration. Each new Configuration's grid, and the
// lock projected after it, keep availabilityStartTime at the epoch: a player
// places every segment from that attribute and a position number, so a grid
// origin that moved would misplace every segment after the change while every
// position number stayed valid.
//
// The rate change is rerate_test.go's encoder; the segmentDuration change is
// dchangeinvariants_test.go's 2 s → 4 s restart.
func TestANewConfigurationKeepsTheEpochAsItsAvailabilityStart(t *testing.T) {
	t.Parallel()
	t.Run("a rate change", func(t *testing.T) {
		segments, events := store.NewMemory(store.Options{}), newTimeline(t)
		options := sinkOptions(segments, events, sinkEpoch)
		options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 3}
		sink := NewSink(options)

		in := make(chan api.MediaUnit)
		go func() {
			defer close(in)
			for _, unit := range rerateUnits(sinkEpoch) {
				in <- unit
			}
		}()
		if err := sink.Drain(t.Context(), in, nil); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		assertEpochOnEveryConfiguration(t, channelEvents(t, events), 2)
	})

	t.Run("a segmentDuration change", func(t *testing.T) {
		segments, events := store.NewMemory(store.Options{}), newTimeline(t)
		runOnTracks(t, segments, events, sinkEpoch, 2*time.Second, nil)
		runOnTracks(t, segments, events, sinkEpoch.Add(20*time.Second), 4*time.Second, nil)
		assertEpochOnEveryConfiguration(t, channelEvents(t, events), 2)
	})
}

// assertEpochOnEveryConfiguration checks the log holds want Configurations, that
// each opened on a grid whose origin is the epoch, and that the lock projected
// past the last one says the same.
func assertEpochOnEveryConfiguration(t *testing.T, logged []api.TimelineEvent, want int) {
	t.Helper()

	opened := openedConfigurations(logged)
	if len(opened) != want {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want %d — the change has to open one", len(opened), want)
	}
	for i, config := range opened {
		if got := config.Grid.AvailabilityStart; !got.Equal(timing.Epoch()) {
			t.Errorf("Configuration %d of %d (%v) opened with availabilityStartTime %s, want the epoch %s",
				i+1, len(opened), config.ConfigID, got, timing.Epoch())
		}
	}
	lock, err := api.TimingLockAt(logged, sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel's timeline: %v", err)
	}
	if lock.ConfigID != opened[len(opened)-1].ConfigID {
		t.Errorf("the lock projects Configuration %v, want the last one opened, %v",
			lock.ConfigID, opened[len(opened)-1].ConfigID)
	}
	if !lock.Grid.AvailabilityStart.Equal(timing.Epoch()) {
		t.Errorf("the projected lock's availabilityStartTime is %s, want the epoch %s",
			lock.Grid.AvailabilityStart, timing.Epoch())
	}
}

// TestADeclaredTrackThatArrivesAfterADegradedStartOpensOneConfiguration is the
// other half of TestDegradedGoesOnAirWithoutTheTrackAndSaysSo (#980 row 2;
// DEMUX-10's track set, TIME-6): the declared rendition the degraded start went
// on air without arrives later, and the channel adopts it into exactly one new
// Configuration that carries it.
//
// Without it a channel that started degraded could stay degraded for good with
// every test green: the audit dropped the adoption both ways — the track never
// leaving the absent set, and an absent track refused at the head of
// reconfigureIfChanged — and nothing failed.
//
// The capture played three times end to end, with v540 silent until the second
// pass's first unit, which is a random-access point restating the parameter
// sets: the shape of an encoder leg that comes up a few seconds late.
func TestADeclaredTrackThatArrivesAfterADegradedStartOpensOneConfiguration(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newTimeline(t)
	tracker := &recordingStates{}

	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = ladderTracks()
	options.StartPolicy = "degraded"
	options.StartGrace = 4 * time.Second
	options.Report = tracker

	units := lateTrack(t, repeated(ladderFixture(readFixture(t)), 3), "v540")
	if err := drainFixture(t, options, units); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	opened := openedConfigurations(channelEvents(t, events))
	if len(opened) != 2 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 2 — the degraded start and "+
			"exactly one more when the absent track arrived", len(opened))
	}
	if slices.Contains(opened[0].Tracks, "v540") {
		t.Errorf("the degraded start's Configuration carries v540 before it arrived: %v", opened[0].Tracks)
	}
	if !slices.Contains(opened[1].Tracks, "v540") {
		t.Errorf("the Configuration opened after v540 arrived does not carry it: %v", opened[1].Tracks)
	}
	if got, want := len(opened[1].Tracks), 4; got != want {
		t.Errorf("the adopting Configuration carries %d tracks, want %d: %v", got, want, opened[1].Tracks)
	}
	if !tracker.sawMissing("v540", true) || !tracker.sawMissing("v540", false) {
		t.Error("v540 was not flagged missing at the degraded start and cleared on its adoption")
	}
	if got := storedSegmentsUnderConfig(t, segments, opened[1].ConfigID, "v540"); len(got) == 0 {
		t.Error("the adopting Configuration stored no v540 segment")
	}
}

// lateTrack drops one track's units until the first of them, after its first,
// that restates its parameter sets: the track arrives late, on a unit it can be
// described from.
func lateTrack(t *testing.T, units []fixtureUnit, track api.TrackID) []fixtureUnit {
	t.Helper()

	seen, arrives := false, -1
	for i, unit := range units {
		if unit.track != track {
			continue
		}
		if seen && unit.paramSets != nil && unit.randomAccess {
			arrives = i
			break
		}
		seen = true
	}
	if arrives < 0 {
		t.Fatalf("no %s unit after its first restates its parameter sets; the fixture cannot "+
			"bring the track in late", track)
	}

	out := make([]fixtureUnit, 0, len(units))
	for i, unit := range units {
		if unit.track == track && i < arrives {
			continue
		}
		out = append(out, unit)
	}
	return out
}

// TestADeclaredFrameRateHoldsOnTheArrivalAnchor is TIME-3's "operator config
// overrides" on the anchor every TS, SRT and RTMP channel runs on (#980 row 4):
// a declared frame rate the stream's own steps contradict is the rate the grid
// is built on, and the stream does not win.
//
// inherited_test.go and anchorgauge_test.go hold the declaration on an
// inherited timeline (ING-14); dropping it on the arrival anchor alone left
// every channel test green. The capture steps at 25 fps; the declaration says
// 50.
func TestADeclaredFrameRateHoldsOnTheArrivalAnchor(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newTimeline(t)
	options := sinkOptions(segments, events, sinkEpoch)
	declared := api.Rational{Num: 50, Den: 1}
	options.FrameRate = declared

	if err := drainFixture(t, options, readFixture(t)); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	opened := openedConfigurations(channelEvents(t, events))
	if len(opened) == 0 {
		t.Fatal("the channel opened no Configuration, so nothing here was tested")
	}
	for i, config := range opened {
		if got := config.Grid.FrameRate; got != declared {
			t.Errorf("Configuration %d of %d is on %d/%d, want the declared %d/%d: a stream at "+
				"25 fps does not override the operator's rate", i+1, len(opened),
				got.Num, got.Den, declared.Num, declared.Den)
		}
	}
}
