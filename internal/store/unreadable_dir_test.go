package store

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAnUnreadableSpillDirectoryIsNamedOnceNotOncePerPartition (dev-1165, dev-1190):
// a track directory whose listing or search fails is a directory failure, not
// a pack that does not read back. Reads of several partitions count each
// failure and write one WARN, which names the directory. A pack the volume
// will not open in a directory that reads is still that pack's failure.
func TestAnUnreadableSpillDirectoryIsNamedOnceNotOncePerPartition(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a file whatever its mode or its directory's")
	}
	for _, tc := range []struct {
		name string
		// unreadable takes the permission away and returns the path each
		// WARN must name for partition p, keyed by the attribute it is under.
		unreadable func(t *testing.T, dir string) (attr string, named func(p int64) string)
		warns      int
	}{{
		// Search kept, listing removed: opening an absent pack is a clean miss
		// and the directory read after it fails (dev-1165).
		name: "listing removed",
		unreadable: func(t *testing.T, dir string) (string, func(int64) string) {
			trackDir := removePacksAndChmod(t, dir, 0o300)
			return "dir", func(int64) string { return trackDir }
		},
		warns: 1,
	}, {
		// Search and listing removed: opening the partition's pack fails with
		// a permission error that is the directory's, not the pack's (dev-1190).
		name: "search and listing removed",
		unreadable: func(t *testing.T, dir string) (string, func(int64) string) {
			trackDir := removePacksAndChmod(t, dir, 0o000)
			return "dir", func(int64) string { return trackDir }
		},
		warns: 1,
	}, {
		// The directory reads and each pack in it will not open: one WARN per
		// pack, naming it.
		name: "packs will not open",
		unreadable: func(t *testing.T, dir string) (string, func(int64) string) {
			for p := int64(0); p < 2; p++ {
				pack := packPathIn(dir, p)
				if err := os.Chmod(pack, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(pack, 0o600) })
			}
			return "pack", func(p int64) string { return packPathIn(dir, p) }
		},
		warns: 2,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ret := fixedRetention(Retention{Window: time.Minute, SegmentDuration: testD})
			reporter := newRecordingReporter()
			spill, err := NewSpill(SpillOptions{Dir: dir, Retention: ret, Reporter: reporter})
			if err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			memory := NewMemory(Options{WriteThrough: spill, Retention: ret, Reporter: reporter,
				Logger: slog.New(slog.NewTextHandler(&log, nil))})
			session := openSession(t, memory, 1)
			// Partitions 0 and 1 leave the ring's hot tail and read back from disk.
			writeSegments(t, session, 4*testPartition)

			attr, named := tc.unreadable(t, dir)

			for p := int64(0); p < 2; p++ {
				if _, _, err := memory.Read(refFor(trackV0, 1), p*testPartition); err == nil || errors.Is(err, ErrNotFound) {
					t.Fatalf("partition %d read back as %v, want a read failure", p, err)
				}
			}
			reporter.mu.Lock()
			failures := reporter.readFailures
			reporter.mu.Unlock()
			if failures != 2 {
				t.Errorf("two failed reads counted %d read failures, want 2", failures)
			}
			lines := strings.Split(strings.TrimSpace(log.String()), "\n")
			if len(lines) != tc.warns {
				t.Fatalf("want %d WARN, got:\n%s", tc.warns, log.String())
			}
			for p, line := range lines {
				if !strings.Contains(line, "level=WARN") || !strings.Contains(line, attr+"="+named(int64(p))+" ") {
					t.Errorf("WARN %d does not name %s=%s:\n%s", p, attr, named(int64(p)), log.String())
				}
			}
		})
	}
}

// removePacksAndChmod removes partitions 0 and 1's packs, sets their track
// directory to mode, restores it at cleanup, and returns the directory.
func removePacksAndChmod(t *testing.T, dir string, mode os.FileMode) string {
	t.Helper()
	trackDir := filepath.Dir(packPathIn(dir, 0))
	for p := int64(0); p < 2; p++ {
		if err := os.Remove(packPathIn(dir, p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(trackDir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(trackDir, 0o700) })
	return trackDir
}
