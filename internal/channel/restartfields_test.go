package channel

import (
	"bytes"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// OUT-8 across a standalone restart, field by field: which edits resume the
// namespace on the volume and which mint a new one.
//
// Sink.matches compares the grid, the declared reference video, the track set,
// each track's init as its parameter sets describe it, and the slice shape —
// and nothing else. The in-process tests that change one of those fields go
// through the same function, but they never cross a restart: there the prior
// Configuration is projected from a log that survived, while a standalone
// restart reads it back off the resumption record beside segdir. These tests
// cross that boundary with one field edited at a time, over the fixture
// spilledfloor_test.go runs: a new process (an empty log, a new tier chain) on
// the same directory.

// TestARestartResumesAcrossAnEditToAFieldTheMatchDoesNotRead is the half of
// OUT-8 no test made: a track's bandwidth, its language and the window are
// declared by the operator and are not part of a Configuration, so a restart
// that changed only one of them is the same Configuration continuing. If any of
// them were added to the match, every such edit would strand the whole DVR
// window under a namespace no manifest mentions again.
func TestARestartResumesAcrossAnEditToAFieldTheMatchDoesNotRead(t *testing.T) {
	t.Parallel()

	editTrack := func(edit func(*trackSpec)) func(*SinkOptions) {
		return func(o *SinkOptions) {
			tracks := declaredFixtureTracks()
			for i := range tracks {
				edit(&tracks[i])
			}
			o.Tracks = tracks
		}
	}
	for _, edit := range []struct {
		name  string
		apply func(*SinkOptions)
	}{
		{"bandwidth", editTrack(func(track *trackSpec) { track.bandwidth *= 2 })},
		{"language", editTrack(func(track *trackSpec) { track.language = "sv" })},
		{"window", func(o *SinkOptions) { o.Window *= 2 }},
	} {
		t.Run(edit.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()

			first := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch, func(*SinkOptions) {})
			if got := first.ConfigID(); got != 1 {
				t.Fatalf("the first run wrote under Configuration %d, want 1", got)
			}
			before := spilledPacks(t, dir, "1")
			if len(before) == 0 {
				t.Fatalf("the first run spilled no packs under namespace 1; with nothing on the " +
					"volume there is no window for a restart to strand and this test asserts nothing")
			}

			second := editedTrunkRun(t, spilledStore(t, dir), newEvents(t),
				sinkEpoch.Add(20*time.Second), edit.apply)

			if got := second.ConfigID(); got != first.ConfigID() {
				t.Errorf("a restart that changed only the %s opened Configuration %d over a "+
					"resumption record describing %d; the %s is not part of a Configuration "+
					"(OUT-8), so this edit has stranded the previous window under a number no "+
					"manifest mentions again", edit.name, got, first.ConfigID(), edit.name)
			}
			if names := spilledNamespaces(t, dir); len(names) != 1 || names[0] != "1" {
				t.Errorf("the volume holds namespaces %v after a restart that changed only the %s, "+
					"want exactly [1]", names, edit.name)
			}
			after := spilledPacks(t, dir, "1")
			for path, digest := range before {
				if after[path] != digest {
					t.Errorf("the pack at %s is not the bytes the first run committed there; a "+
						"resumed run writes beside its previous partitions, never over them", path)
				}
			}
		})
	}
}

// TestARestartThatChangesOnlyTheFrameRateMintsAndKeepsTheOldNamespaceFetchable
// is the other half: the frame rate is part of the grid, so a restart that
// changed only the frame rate is a new Configuration and mints above the
// volume. A1-3 (the grid compare narrowed to the segment duration) was killed
// only by in-process rate changes; this is the same comparison reached through
// the resumption record.
//
// The second claim is what a mint leaves behind: the previous Configuration's
// spilled segments are still served by their URLs with the bytes the first run
// wrote. A mint lists nothing of them, but a player or CDN still holds those
// URLs, and the startup sweep that runs before the second process writes must
// not have taken the packs that answer them.
func TestARestartThatChangesOnlyTheFrameRateMintsAndKeepsTheOldNamespaceFetchable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	first := editedTrunkRun(t, segments, newEvents(t), sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)
	if got := first.ConfigID(); got != 1 {
		t.Fatalf("the first run wrote under Configuration %d, want 1", got)
	}
	firstGrid := first.grid(t).Config()
	low, _ := producedSpan(t, first, "v720")
	stored := readSegmentRef(t, first.segments, api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}, low)
	if len(stored) == 0 {
		t.Fatalf("the first run stored an empty segment at position %d", low)
	}

	// Twice the rate the first run's grid locked: a whole number of frames
	// still fills d, so only the frame rate moves.
	rate := api.Rational{Num: 2 * firstGrid.FrameRate.Num, Den: firstGrid.FrameRate.Den}
	second := editedTrunkRun(t, resumedStore(t, dir), newEvents(t), sinkEpoch.Add(20*time.Second),
		func(o *SinkOptions) { o.FrameRate = rate })

	wantGrid := firstGrid
	wantGrid.FrameRate = rate
	if got := second.grid(t).Config(); got != wantGrid {
		t.Fatalf("the restarted run's grid is %+v, want the first run's with only the frame rate "+
			"changed (%+v); this test is about a frame-rate-only edit", got, wantGrid)
	}
	if got := second.ConfigID(); got == first.ConfigID() {
		t.Errorf("a restart that changed only the frame rate opened Configuration %d, the previous "+
			"run's number; the frame rate is part of the grid, so the previous namespace's "+
			"positions are on another grid and this one must mint above it (OUT-8)", got)
	}
	if names := spilledNamespaces(t, dir); len(names) != 2 {
		t.Errorf("the volume holds namespaces %v after a frame-rate-only restart, want two: the "+
			"previous Configuration's, left where it was, and the minted one", names)
	}

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    second.segments,
		Timeline: second.events,
		Clock:    timing.NewScriptedClock(sinkEpoch.Add(20 * time.Second)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	path := "/channels/ch-a/1/v720/" + decimal(low) + ".m4s"
	if got := fetch(t, origin, path); !bytes.Equal(got, stored) {
		t.Errorf("GET %s after the mint answered %d bytes that are not the %d the first run "+
			"stored there; the previous Configuration's spilled segments stay fetchable by URL "+
			"(OUT-8)", path, len(got), len(stored))
	}
}

// TestARestartOverARecordDifferingOnlyInTimescaleOrAvailabilityStartMints is
// OUT-8's two grid fields no run of this build can change: every grid is built
// at timing.VideoTimescale from timing.Epoch(), so a record differing in either
// was written by something else (hand-edited, another build's, a restored
// volume). The match compares the whole grid, so such a record mints above the
// volume rather than resuming onto a grid the namespace was not cut on. Each
// arm rewrites `.configuration` between the runs, through the store's own
// writer, with that one field changed (probes B1 and B2); the unchanged arm
// rewrites it as read and resumes, so the rewrite is not what mints.
func TestARestartOverARecordDifferingOnlyInTimescaleOrAvailabilityStartMints(t *testing.T) {
	t.Parallel()

	for _, arm := range []struct {
		name     string
		edit     func(*api.GridConfig)
		wantMint bool
	}{
		{"unchanged", func(*api.GridConfig) {}, false},
		{"timescale", func(grid *api.GridConfig) { grid.Timescale *= 2 }, true},
		{"availability start", func(grid *api.GridConfig) {
			grid.AvailabilityStart = grid.AvailabilityStart.Add(time.Second)
		}, true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()

			first := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch, func(*SinkOptions) {})
			if got := first.ConfigID(); got != 1 {
				t.Fatalf("the first run wrote under Configuration %d, want 1", got)
			}
			if len(spilledPacks(t, dir, "1")) == 0 {
				t.Fatalf("the first run spilled no packs under namespace 1; a restart over an " +
					"empty volume mints whatever the record says and this test asserts nothing")
			}
			restartMintRewriteRecord(t, dir, arm.edit)

			second := editedTrunkRun(t, spilledStore(t, dir), newEvents(t),
				sinkEpoch.Add(20*time.Second), func(*SinkOptions) {})

			if minted := second.ConfigID() != first.ConfigID(); minted != arm.wantMint {
				t.Errorf("a restart over a record whose %s was rewritten opened Configuration %d "+
					"after %d: minted %t, want %t; the match compares the whole grid, the "+
					"timescale and the availability start included (OUT-8)",
					arm.name, second.ConfigID(), first.ConfigID(), minted, arm.wantMint)
			}
			wantNamespaces := 1
			if arm.wantMint {
				wantNamespaces = 2
			}
			if names := spilledNamespaces(t, dir); len(names) != wantNamespaces {
				t.Errorf("the volume holds namespaces %v after the restart, want %d", names, wantNamespaces)
			}
		})
	}
}

// restartMintRewriteRecord rewrites the fixture channel's resumption record
// with its grid edited, through the store's own reader and writer, so the file
// differs from what the run wrote in the edited field and nothing else.
func restartMintRewriteRecord(t *testing.T, dir string, edit func(*api.GridConfig)) {
	t.Helper()

	record, found, err := store.ReadConfigurationRecord(dir, "ch-a")
	if err != nil || !found {
		t.Fatalf("reading the resumption record under %s: found %t, %v", dir, found, err)
	}
	edit(&record.Grid)
	spill, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: func(api.ChannelID) store.Retention {
		return store.Retention{Window: time.Minute, SegmentDuration: sinkSegment}
	}})
	if err != nil {
		t.Fatalf("NewSpill(%s): %v", dir, err)
	}
	if err := spill.RecordConfiguration("ch-a", record); err != nil {
		t.Fatalf("rewriting the resumption record: %v", err)
	}
}
