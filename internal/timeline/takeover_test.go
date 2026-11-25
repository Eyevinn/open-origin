package timeline

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The takeover's rows (ADR-0017, #2264): what a taker holds follows what the
// running node wrote.

// openRows appends a Configuration and its Interval for channel to log.
func openRows(t *testing.T, log *InProcess, channel api.ChannelID, at time.Time) {
	t.Helper()
	appender, err := log.OpenAppend(t.Context(), api.WriteScope{Channel: channel, ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	grid := api.GridConfig{SegmentDuration: 2 * 90000, Timescale: 90000, FrameRate: api.Rational{Num: 25, Den: 1},
		AvailabilityStart: epoch}
	mustAppend(t, appender,
		api.ConfigurationOpened{ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"v720"},
			Inits: []api.InitRef{{Track: "v720", Version: 1}}, Opened: at},
		api.IntervalOpened{ConfigID: 1, IntervalID: 0, Anchor: api.TimingAnchor{PTS: 0, At: at}, Opened: at},
	)
	_ = appender.Close()
}

// TestATakersHeldRowsFollowTheRowsTheRunningNodeWrote is #2264's hold on the
// log: the taker's rows wait while the running node writes, and its release
// writes them after the newest row in the file, which it never loaded; the
// running node's rows after it dropped reach no file. Every row is read back
// at the next start, and the taker's file still takes rows after the release.
func TestATakersHeldRowsFollowTheRowsTheRunningNodeWrote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running, taker := openFile(t, path), openFile(t, path)
	taker.Hold()
	openRows(t, running, channelA, epoch)
	openRows(t, taker, "ch-b", epoch)
	running.Hold()
	if err := taker.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	running.Drop()
	openRows(t, running, "ch-dropped", epoch)
	openRows(t, taker, "ch-c", epoch.Add(time.Minute))
	_ = running.Close()
	_ = taker.Close()

	if got := openFile(t, path).Replayed(); got != 6 {
		t.Errorf("the file holds %d rows, want the running node's 2 and the taker's 4", got)
	}
}
