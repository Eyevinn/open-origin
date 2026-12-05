package testsupport

import (
	"os"
	"testing"
)

// ShortTempDir is a test's temporary directory under /tmp rather than under
// t.TempDir's $TMPDIR, removed when the test ends. A Unix socket's address
// holds 103 bytes on macOS (sun_path), and t.TempDir's path under a long
// $TMPDIR and test name passes that, so a hand-off socket, or a node's
// <segdir>/.state/handoff.sock, sits here (user, 2026-11-22; #2386).
func ShortTempDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "fx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("removing the test's directory %s: %v", dir, err)
		}
	})
	return dir
}
