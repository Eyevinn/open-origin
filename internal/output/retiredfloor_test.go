package output

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A retired Configuration's own retention floor end to end (#723): the origin
// reads the floor of every Configuration a document lists, not only the one in
// force, so no position below a retired namespace's floor is listed and then
// answers 404. It also pins the limit: a namespace this process did not write
// or sweep claims no floor.
//
// internal/hls/retiredfloor_test.go and internal/dash/retiredfloor_test.go
// (same basename) prove the renderers' half of the rule one layer down, on
// scripted floors.

// TestARetiredConfigurationListsNothingBelowItsOwnFloor is #723: on a node whose
// spill quota is below what the window needs, a reconfiguration left the
// retired Configuration listing positions its own namespace had already let
// go. The origin asked the store for the floor of the Configuration in force
// only, and both renderers applied a floor to that one alone, so the retired
// span was listed down to the window's bottom and every position between there
// and its own floor answered 404 for up to a window.
//
// Configuration 1 writes 40 positions under the refusing quota and a successor
// takes over at the next boundary of its own grid, at the same d and at 4 s.
// Every position of Configuration 1 that the media playlist or timeline.mpd
// lists answers 200, and every position manifest.mpd's depth reaches back to on
// Configuration 1's Period does too.
func TestARetiredConfigurationListsNothingBelowItsOwnFloor(t *testing.T) {
	const written = 40
	for _, d2 := range []int64{2 * timing.VideoTimescale, 4 * timing.VideoTimescale} {
		t.Run(fmt.Sprintf("%ds", d2/timing.VideoTimescale), func(t *testing.T) {
			segments, events, reporter := spilledChannel(t, written)
			if len(reporter.refusals()) == 0 {
				t.Fatal("no pack was refused: the quota is not below the window, so this fixture tests nothing")
			}
			grid1, grid2 := secondGrid(2*timing.VideoTimescale), secondGrid(d2)
			end := timing.InstantOfSegment(grid1, firstSegment+written)
			from := timing.SegmentAt(grid2, end.Add(-time.Nanosecond)) + 1
			opened := timing.InstantOfSegment(grid2, from)
			successor(t, segments, events, grid2, opened, from)
			view := timing.InstantOfSegment(grid2, from+2)

			origin, err := NewOrigin(OriginOptions{
				Store: segments, Timeline: events,
				Clock:  timing.NewScriptedClock(view),
				Window: func(api.ChannelID) time.Duration { return spillWindow },
			})
			if err != nil {
				t.Fatalf("NewOrigin: %v", err)
			}

			var paths []string
			playlist, response := get(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+millis(view))
			if response.Code != http.StatusOK {
				t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, playlist)
			}
			gap := false
			for _, line := range strings.Split(string(playlist), "\n") {
				switch {
				case line == "#EXT-X-GAP":
					gap = true
				case strings.HasPrefix(line, "../1/"):
					if !gap {
						paths = append(paths, "/channels/ch-a/"+strings.TrimPrefix(line, "../"))
					}
					gap = false
				case strings.HasSuffix(line, ".m4s"):
					gap = false
				}
			}
			// At the same d the media playlist runs on across the handover, so
			// it must list some of the retired span, or the loop below proves
			// nothing about HLS.
			if retiredInPlaylist := len(paths); d2 == 2*timing.VideoTimescale && retiredInPlaylist == 0 {
				t.Fatalf("v720.m3u8 lists no position of the retired Configuration:\n%s", playlist)
			}
			timeline, response := get(t, origin, "/channels/ch-a/dash/timeline.mpd?nowMS="+millis(view))
			if response.Code != http.StatusOK {
				t.Fatalf("GET timeline.mpd = %d: %s", response.Code, timeline)
			}
			retiredInTimeline := 0
			for _, address := range listedAddresses(t, string(timeline)) {
				if strings.HasPrefix(address, "/channels/ch-a/1/") {
					paths = append(paths, address)
					retiredInTimeline++
				}
			}
			if retiredInTimeline == 0 {
				t.Fatalf("timeline.mpd lists no position of the retired Configuration:\n%s", timeline)
			}

			// manifest.mpd lists nothing: a client reaches back as far as the
			// depth, so every retired position with any of its time after
			// now − depth, up to the handover, is one it may ask for.
			number, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+millis(view))
			if response.Code != http.StatusOK {
				t.Fatalf("GET manifest.mpd = %d: %s", response.Code, number)
			}
			bottom := view.Add(-advertisedDepth(t, string(number)))
			for seg := timing.SegmentAt(grid1, bottom.Add(-time.Nanosecond)); seg < timing.BoundOn(grid1, grid2, from); seg++ {
				if timing.InstantOfSegment(grid1, seg+1).After(bottom) {
					paths = append(paths, fmt.Sprintf("/channels/ch-a/1/v720/%d.m4s", seg))
				}
			}

			for _, path := range paths {
				if body, segment := get(t, origin, path); segment.Code != http.StatusOK {
					t.Errorf("%s is advertised for retired Configuration 1 and answers %d: %s",
						path, segment.Code, strings.TrimSpace(string(body)))
				}
			}
		})
	}
}

// successor opens Configuration 2 on v720 over the same store and log, taking
// over at from on grid, and writes two positions there.
func successor(t *testing.T, segments *store.Memory, events *timeline.InProcess, grid api.GridConfig,
	at time.Time, from int64) {
	t.Helper()

	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    2,
		Store:       segments,
		Timeline:    events,
		Checkpoints: events,
		Clock:       timing.NewScriptedClock(at),
		Grid:        grid,
		Tracks:      []api.TrackID{"v720"},
		Inits: []Init{{
			Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets},
			Data: []byte("second-video-init-bytes"),
		}},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: at},
		Window:         spillWindow,
	})
	if err != nil {
		t.Fatalf("NewWriter for the second Configuration: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	for seg := from; seg < from+2; seg++ {
		segment, err := writer.BeginSegment("v720", seg)
		if err != nil {
			t.Fatalf("BeginSegment(%d): %v", seg, err)
		}
		if err := segment.Append([]byte("reconfigured-segment-bytes")); err != nil {
			t.Fatalf("Append(%d): %v", seg, err)
		}
		if err := segment.Complete(); err != nil {
			t.Fatalf("Complete(%d): %v", seg, err)
		}
	}
}

// TestAFloorIsOnlyClaimedForANamespaceThisRunHolds pins a limit of #723's floors
// rather than a guarantee. The store reports a floor only for a namespace this
// process has written or swept, so a Configuration a previous process retired
// has no floor, and its Period falls back to the window as every Configuration
// did before #723. In standalone no document lists one, because the log that
// named it died with that process; a durable log (Milestone HA) keeps it, and
// this is what such a node renders until the store answers for a namespace it
// did not start.
func TestAFloorIsOnlyClaimedForANamespaceThisRunHolds(t *testing.T) {
	_, events, _ := spilledChannel(t, 40)
	restarted := store.NewMemory(store.Options{Retention: func(api.ChannelID) store.Retention {
		return store.Retention{Window: spillWindow, SegmentDuration: 2 * time.Second}
	}})
	grid := secondGrid(2 * timing.VideoTimescale)
	from := firstSegment + 40
	successor(t, restarted, events, grid, timing.InstantOfSegment(grid, from), from)

	view := timing.InstantOfSegment(grid, from+2)
	origin, err := NewOrigin(OriginOptions{
		Store: restarted, Timeline: events, Clock: timing.NewScriptedClock(view),
		Window: func(api.ChannelID) time.Duration { return spillWindow },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	in, err := origin.manifestInput("ch-a", protocolHLSMedia, "v720", view.UnixMilli())
	if err != nil {
		t.Fatalf("manifestInput: %v", err)
	}
	if floors, claimed := in.RetainedFromByConfig[1]; claimed {
		t.Fatalf("a store that never held Configuration 1's namespace claims a floor for it: %v", floors)
	}
	if _, claimed := in.RetainedFromByConfig[2]; !claimed {
		t.Fatalf("the Configuration in force has no floor: %v", in.RetainedFromByConfig)
	}
}
