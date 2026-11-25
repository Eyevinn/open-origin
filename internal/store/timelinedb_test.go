package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: the timeline database beside the packs, which the start-up
// sweep leaves alone (#2259).

// TestTheSweepLeavesTheTimelineDatabaseAlone is #2259's sweep half (user,
// 2026-11-21): .state/timeline.db, the two files SQLite keeps beside it, the
// marker a failed write leaves and a file set aside after one are the node's
// history, not a channel's media, so a start keeps them silently,
// whether or not a channel named ".state" shares the directory. That channel's
// packs are swept as any channel's are, so naming it costs nothing either way.
func TestTheSweepLeavesTheTimelineDatabaseAlone(t *testing.T) {
	for _, configured := range [][]api.ChannelID{{"ladder"}, {"ladder", stateDir}, {}} {
		dir := t.TempDir()
		seedCommittedPack(t, dir, "ladder", "1", "v720", 0, 2)
		seedPreviousRun(t, dir, stateDir, "1", "v720", 0) // footerless: dropped whatever is configured
		database := []string{timelineDatabase, timelineDatabase + "-wal", timelineDatabase + "-shm",
			timelineDatabase + ".untrusted", timelineDatabase + ".broken-20261121T120000Z"}
		for _, name := range database {
			if err := os.WriteFile(filepath.Join(dir, stateDir, name), []byte("sqlite"), spillFileMode); err != nil {
				t.Fatal(err)
			}
		}

		result, err := newSpillIn(t, dir).ReclaimPreviousRuns(configured)
		if err != nil {
			t.Fatalf("%v: ReclaimPreviousRuns: %v", configured, err)
		}
		if result.Foreign != 0 {
			t.Errorf("%v: the sweep counted %d foreign entries, which logs at every start over a node's own "+
				"timeline", configured, result.Foreign)
		}
		for _, name := range database {
			if _, statErr := os.Lstat(filepath.Join(dir, stateDir, name)); statErr != nil {
				t.Errorf("%v: the sweep removed %s: %v", configured, name, statErr)
			}
		}
		if _, statErr := os.Lstat(filepath.Join(dir, stateDir, "1")); statErr == nil {
			t.Errorf("%v: the footerless pack under %s/1 is still on the volume; the database must not "+
				"shelter a channel's media from the sweep", configured, stateDir)
		}
	}
	if got := TimelineDatabase("/seg"); got != filepath.Join("/seg", ".state", "timeline.db") {
		t.Errorf("TimelineDatabase = %s, want /seg/.state/timeline.db (user, 2026-11-21)", got)
	}
}
