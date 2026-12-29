package channel

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: past filler across a node restart (user guide §6.6, dev-2379).
// Filler is never archived (ARC-2), so the volume holds no pack for a filled
// position and the only account of it is the log's FillerOpened and
// FillerClosed rows. Over a surviving timeline.db the restarted node reads
// those rows back and regenerates the position as the slate served before the
// restart, byte for byte; with the database set aside the channel resumes from its packs and .configuration, the filled
// positions are holes in the rebuilt window, and they are listed EXT-X-GAP.

// TestAPastFillerSpanIsSlateAcrossARestartOverTheTimelineDatabase runs one
// live→filler→live cycle on a segdir with its database, then restarts the
// channel twice over copies of that volume: once with timeline.db kept, once
// with it set aside. Both restarts resume Configuration 1, so the filled
// positions are addressed by the same URLs either way, and only the log
// decides whether they are slate or a gap.
func TestAPastFillerSpanIsSlateAcrossARestartOverTheTimelineDatabase(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second
	dir := t.TempDir()
	units := ladderFixture(readFixture(t))

	segments, spill := spillingStore(t, dir)
	events := openDatabase(t, dir)
	first := startLadderOn(t, segments, events, sinkEpoch)
	first.feed(units)
	first.starve(outage)
	first.feed(afterOutage(units, outage))
	first.starve(2 * sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("Drain, first run: %v", err)
	}
	filled := first.states.filled["v720"]
	if len(filled) == 0 {
		t.Fatalf("nothing was filled across a %s outage; states: %v", outage, first.states.states)
	}
	// What a client was served before the restart, read through the first
	// run's own origin: the ring's bytes for a position it still holds, and the
	// first process's regeneration for one it has already dropped (filler is
	// never written through, so no pack holds it).
	before := originAt(t, first.segments, first.events, first.clock.Now())
	wantBytes := map[int64][]byte{}
	for _, seg := range filled {
		wantBytes[seg] = served(before, "/channels/ch-a/1/v720/"+strconv.FormatInt(seg, 10)+".m4s")
	}
	sealed(t, spill)
	if err := events.Close(); err != nil {
		t.Fatalf("closing the first run's timeline: %v", err)
	}

	// The set-aside volume: the same packs and .configuration, with the database
	// marked untrusted as a run that could not open or write it leaves it, so
	// the second run's timeline.Open renames it to timeline.db.broken-<time> and
	// starts from an empty log.
	aside := t.TempDir()
	if err := os.CopyFS(aside, os.DirFS(dir)); err != nil {
		t.Fatalf("copying the volume: %v", err)
	}
	if err := timeline.MarkUntrusted(store.TimelineDatabase(aside)); err != nil {
		t.Fatalf("MarkUntrusted: %v", err)
	}

	restart := first.clock.Now().Sub(sinkEpoch) + 2*sinkSegment
	for _, volume := range []struct {
		name    string
		dir     string
		wantGap bool
	}{
		{"timeline.db kept", dir, false},
		{"timeline.db set aside", aside, true},
	} {
		events := openDatabase(t, volume.dir)
		broken, _ := filepath.Glob(store.TimelineDatabase(volume.dir) + ".broken-*")
		if volume.wantGap != (len(broken) > 0) {
			t.Fatalf("%s: timeline.Open left set-aside files %v", volume.name, broken)
		}
		second := startLadderOn(t, resumedStore(t, volume.dir), events, sinkEpoch.Add(restart))
		second.feed(afterOutage(units, restart))
		second.starve(2 * sinkSegment)
		if err := second.stop(); err != nil {
			t.Fatalf("%s: Drain, second run: %v", volume.name, err)
		}
		if got := second.sink.ConfigID(); got != 1 {
			t.Fatalf("%s: the restart opened Configuration %d, want 1 resumed; the filled positions "+
				"would then be addressed under another namespace", volume.name, got)
		}

		at := second.clock.Now()
		origin := originAt(t, second.segments, second.events, at)
		playlist := string(fetch(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+decimal(at.UnixMilli())))
		for _, seg := range filled {
			listed, gap := listedAt(playlist, "/1/v720/"+strconv.FormatInt(seg, 10)+".m4s")
			if !listed {
				t.Errorf("%s: v720.m3u8 does not list filled position %d:\n%s", volume.name, seg, playlist)
				continue
			}
			if gap != volume.wantGap {
				t.Errorf("%s: v720.m3u8 lists filled position %d with EXT-X-GAP %v, want %v:\n%s",
					volume.name, seg, gap, volume.wantGap, playlist)
			}
			if volume.wantGap {
				continue
			}
			response := httptest.NewRecorder()
			origin.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
				"/channels/ch-a/1/v720/"+strconv.FormatInt(seg, 10)+".m4s", nil))
			if response.Code != http.StatusOK {
				t.Errorf("%s: filled position %d answers %d, want 200 regenerated from the stored "+
					"FillerOpened and FillerClosed rows", volume.name, seg, response.Code)
				continue
			}
			if !bytes.Equal(response.Body.Bytes(), wantBytes[seg]) {
				t.Errorf("%s: filled position %d regenerated %d bytes that are not the %d served "+
					"before the restart", volume.name, seg, response.Body.Len(), len(wantBytes[seg]))
			}
		}
	}
}

// listedAt reports whether a media playlist lists the segment whose URI ends in
// suffix, and whether EXT-X-GAP tags it.
func listedAt(playlist, suffix string) (listed, gap bool) {
	for _, line := range strings.Split(playlist, "\n") {
		if line == "#EXT-X-GAP" {
			gap = true
		}
		if strings.HasSuffix(line, ".m4s") {
			if strings.HasSuffix(line, suffix) {
				return true, gap
			}
			gap = false
		}
	}
	return false, false
}

// openDatabase is the timeline's database under segdir, opened as
// cmd/open-origin's openTimeline opens it.
func openDatabase(t *testing.T, dir string) *timeline.InProcess {
	t.Helper()
	events, err := timeline.Open(store.TimelineDatabase(dir), nil)
	if err != nil {
		t.Fatalf("timeline.Open: %v", err)
	}
	t.Cleanup(func() { _ = events.Close() })
	return events
}

// startLadderOn is startFilledLadder over a given store and log, with its clock
// starting at the given instant: one process's run on a segdir.
func startLadderOn(t *testing.T, segments *store.Memory, events *timeline.InProcess, at time.Time) *starvedRun {
	t.Helper()

	clock := timing.NewScriptedClock(at)
	states := &recordingStates{clk: clock}
	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = ladderTracks()
	options.Clock = clock
	options.Report = states
	filled(&options)

	run := &starvedRun{
		states:   states,
		events:   events,
		segments: segments,
		clock:    clock,
		in:       make(chan api.MediaUnit),
		said:     make(chan api.SourceEvent),
		drained:  make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	sink := NewSink(options)
	run.sink, run.t, run.cancel = sink, t, cancel
	go func() { run.drained <- sink.Drain(ctx, run.in, run.said) }()
	return run
}
