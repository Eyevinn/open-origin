package channel

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The volume an upgrade meets (OUT-8): testdata/previousformat/segdir is
// what origin/main's binary at 52995d73, the epic's base, left behind, which
// is FLXPACK2 packs and a .configuration record and no .state/, since no
// released binary wrote a timeline database (user, 2026-11-25, on #2367). It
// was written by `open-origin serve` with one channel, ch-a, declaring this
// package's fixture tracks (one UDP input carrying v720 and a-main, d 2s,
// chunks 500ms, window 60s, segdirQuota set), fed the first 3.2 s of
// testdata/capture.ts in real time (`ffmpeg -re -t 3.2 -c copy -f mpegts`),
// and stopped with SIGTERM, which sealed its packs. served.sha256 is the digest
// of every v720 and a-main segment that node served from media it held,
// fetched off those two playlists before the stop: an oracle the head's
// readers had no part in. The v720-iframe track is on the volume and has no
// digest, so this test does not check it. Its playlists listed
// two more positions after the feed ended, slate and never on the volume.

// previousFormatRestart is where the head comes back: 30 s after the node
// above stopped, inside the 60 s window, so every position it left is one a
// client may still fetch.
var previousFormatRestart = time.Date(2026, 11, 25, 3, 13, 34, 0, time.UTC)

// previousFormatServed is served.sha256: the path under the channel each
// segment was served at, and the digest of the bytes served there.
func previousFormatServed(t *testing.T) map[string]string {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", "previousformat", "served.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	served := map[string]string{}
	for lines := bufio.NewScanner(file); lines.Scan(); {
		if fields := strings.Fields(lines.Text()); len(fields) == 3 {
			served[fields[2]] = fields[0]
		}
	}
	if len(served) == 0 {
		t.Fatal("served.sha256 lists no segment: this test would check nothing")
	}
	return served
}

// TestTheHeadRestartedOverAPreviousFormatSegdirServesWhatItHeld is #2367's
// first criterion: the head, restarted over the previous format's volume with
// no surviving log, resumes the Configuration its .configuration names, so
// every v720 and a-main segment the previous binary served is served again at
// its URL byte for byte, listed in the playlist, and no position it held is
// marked missing.
func TestTheHeadRestartedOverAPreviousFormatSegdirServesWhatItHeld(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("testdata", "previousformat", "segdir"))); err != nil {
		t.Fatal(err)
	}
	served := previousFormatServed(t)

	run := editedTrunkRun(t, resumedStore(t, dir), newEvents(t), previousFormatRestart, func(*SinkOptions) {})
	if run.ConfigID() != 1 {
		t.Fatalf("the head opened Configuration %d over the previous format's volume, want 1, the one its "+
			".configuration names", run.ConfigID())
	}

	at := previousFormatRestart.Add(10 * time.Second)
	origin := originOver(t, &starvedRun{segments: run.segments, events: run.events, clock: timing.NewScriptedClock(at)})
	now := "?nowMS=" + decimal(at.UnixMilli())
	low, high := int64(-1), int64(-1)
	for path, digest := range served {
		track, name := filepath.Base(filepath.Dir(path)), filepath.Base(path)
		position, err := strconv.ParseInt(strings.TrimSuffix(name, ".m4s"), 10, 64)
		if err != nil {
			t.Fatalf("served.sha256 lists %s, which names no position", path)
		}
		if low < 0 || position < low {
			low = position
		}
		high = max(high, position)

		sum := sha256.Sum256(fetch(t, origin, "/channels/ch-a/"+path+now))
		if got := hex.EncodeToString(sum[:]); got != digest {
			t.Errorf("%s is served as %s, want %s, the bytes the previous binary served", path, got, digest)
		}
		playlist := string(fetch(t, origin, "/channels/ch-a/hls/"+track+".m3u8"+now))
		if !strings.Contains(playlist, "\n../"+path+"\n") {
			t.Errorf("the %s playlist does not list %s, which the volume holds:\n%s", track, path, playlist)
		}
	}
	// The outage from the stop to the restart is a span; none reaches below it.
	for _, event := range run.timelineEvents(t) {
		if missing, ok := event.(api.SegmentsMissing); ok && missing.From <= high && missing.To > low {
			t.Errorf("the log marks %s positions [%d, %d) missing, inside the %d to %d the volume holds",
				missing.Track, missing.From, missing.To, low, high)
		}
	}
}
