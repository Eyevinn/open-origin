//go:build unix

package store

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestAPackIsCreatedReadableByEveryoneAndItsDirectoriesTraversable pins the
// modes the spill tier creates with: a pack is media a delivery process reads, so
// 0644, and the directories it sits under 0755, "so an operator can ls and
// hexdump one without sudo" (spill.go). The group-B constants-audit decision
// ratified both. Nothing else reads a pack's permission bits.
//
// The tier creates through the process umask, so the test clears it: under the
// usual 022 a mode of 0666 would be masked to 0644 and pass. The values are
// written out, not taken from spillFileMode and spillDirMode, which a moved
// constant would agree with.
func TestAPackIsCreatedReadableByEveryoneAndItsDirectoriesTraversable(t *testing.T) {
	previous := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(previous) })

	// Under a directory that does not exist yet, so NewSpill creates the segdir.
	dir := filepath.Join(t.TempDir(), "segdir")
	memStore, spill, err := spillingIn(t, dir)
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	writeSegments(t, openSession(t, memStore, 0), 2*testPartition)
	spill.Settle()

	pack := packPathIn(dir, 0)
	if info, err := os.Stat(pack); err != nil {
		t.Fatalf("the pack: %v", err)
	} else if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("the pack %s is created with mode %o, want 644", pack, got)
	}
	for at := filepath.Dir(pack); at != filepath.Dir(dir); at = filepath.Dir(at) {
		info, err := os.Stat(at)
		if err != nil {
			t.Fatalf("the directory: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o755 {
			t.Errorf("the directory %s is created with mode %o, want 755", at, got)
		}
	}
}

// spillingIn is spilling over a directory the caller names.
func spillingIn(t *testing.T, dir string) (*Memory, *Spill, error) {
	t.Helper()

	retention := fixedRetention(Retention{Window: 40 * time.Second, SegmentDuration: testD})
	spill, err := NewSpill(SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		return nil, nil, err
	}
	return NewMemory(Options{WriteThrough: spill, Retention: retention}), spill, nil
}
