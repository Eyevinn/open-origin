//go:build unix

package store

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: the hand-off socket beside the log, which the start-up sweep
// leaves alone (#2263).

// TestTheSweepLeavesTheHandoffSocketAlone is #2263's sweep half: the socket a
// running node answers a takeover on, or a stopped one left, sits beside the
// timeline's database (user, 2026-11-21), and a start keeps it without counting
// it foreign. Under a short /tmp directory, which sun_path holds.
func TestTheSweepLeavesTheHandoffSocketAlone(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "fxsw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	seedCommittedPack(t, dir, "ladder", "1", "v720", 0, 2)
	path := HandoffSocket(dir)
	if path != filepath.Join(dir, ".state", "handoff.sock") {
		t.Errorf("HandoffSocket = %s, want <segdir>/.state/handoff.sock (user, 2026-11-21)", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	result, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{"ladder"})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if result.Foreign != 0 {
		t.Errorf("the sweep counted %d foreign entries, which logs at every start of a node that can be "+
			"taken over", result.Foreign)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Errorf("the hand-off socket is gone after the sweep: %v", err)
	}
}
