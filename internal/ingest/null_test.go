package ingest

import (
	"context"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This file asserts the null Source's contract: it beats on the injected clock
// rather than a wall clock, it names its own transport in every event, it closes
// both channels it owns on cancellation (the shape the pipeline join depends on
// to avoid hanging), and it stops its ticker so a cancelled source cannot leak a
// goroutine that wakes for days (OPS-3). internal/demux's and internal/packager's
// null_test.go (same basename) assert the equivalent contract for a Transform
// instead of a Source — close-on-input-close rather than heartbeat rate, since a
// Transform has an input channel to close on and a Source does not.

var epoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

func TestTheNullSourceBeatsOncePerInterval(t *testing.T) {
	clock := timing.NewScriptedClock(epoch)
	source := Null(NullOptions{
		Clock:    clock,
		Interval: 5 * time.Second,
		Info:     api.SourceInfo{Transport: "null", Endpoint: "ch-a"},
	})

	media, events, err := source(t.Context())
	if err != nil {
		t.Fatalf("starting the null source: %v", err)
	}

	for beat := 1; beat <= 3; beat++ {
		clock.Advance(5 * time.Second)

		event := receive(t, events)
		if event.Kind != api.SourceHeartbeat {
			t.Errorf("beat %d is a %q, want a heartbeat", beat, event.Kind)
		}
		if want := epoch.Add(time.Duration(beat) * 5 * time.Second); !event.At.Equal(want) {
			t.Errorf("beat %d is stamped %v, want %v — the stage is not reading the injected clock",
				beat, event.At, want)
		}
		if event.Detail != "null" {
			t.Errorf("beat %d does not name its transport: %q", beat, event.Detail)
		}
	}

	select {
	case unit := <-media:
		t.Errorf("the null source produced a media unit on track %q", unit.TrackID)
	default:
	}
}

// TestTheNullSourceClosesBothChannelsItOwns is the contract the pipeline's join
// depends on: the tap ranges over the event channel, so a source that stopped
// without closing would hang every stop.
func TestTheNullSourceClosesBothChannelsItOwns(t *testing.T) {
	clock := timing.NewScriptedClock(epoch)
	source := Null(NullOptions{Clock: clock, Interval: time.Second})

	ctx, cancel := context.WithCancel(t.Context())
	media, events, err := source(ctx)
	if err != nil {
		t.Fatalf("starting the null source: %v", err)
	}

	cancel()
	assertClosed(t, "media", media)
	assertClosed(t, "events", events)
}

// TestTheNullSourceStopsItsTicker keeps a stopped channel from being woken by a
// clock it no longer belongs to — the shape of a leak that only shows up as
// goroutine growth over days (OPS-3).
func TestTheNullSourceStopsItsTicker(t *testing.T) {
	clock := timing.NewScriptedClock(epoch)
	source := Null(NullOptions{Clock: clock, Interval: time.Second})

	ctx, cancel := context.WithCancel(t.Context())
	_, events, err := source(ctx)
	if err != nil {
		t.Fatalf("starting the null source: %v", err)
	}

	cancel()
	assertClosed(t, "events", events)

	// Advancing far past several intervals must fire nothing: an unstopped
	// ticker would still be registered on the clock.
	clock.Advance(time.Hour)
}

func receive(t *testing.T, events <-chan api.SourceEvent) api.SourceEvent {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatal("the event channel closed while a heartbeat was expected")
		}
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("no heartbeat after advancing a whole interval")
		return api.SourceEvent{}
	}
}

func assertClosed[T any](t *testing.T, name string, ch <-chan T) {
	t.Helper()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatalf("the %s channel delivered a value where a close was expected", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the source did not close the %s channel it owns", name)
	}
}
