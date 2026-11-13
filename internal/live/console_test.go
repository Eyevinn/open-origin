package live

import (
	"fmt"
	"strings"
	"testing"
)

// This file keeps the console lane's choice of Docker in the ordinary test
// suite: the lane itself (console_live_test.go) is behind `//go:build live`
// and runs only under `make live-player`, so `make check` would never compile
// the branch otherwise (#1549).

// consoleDockerSkip is requireDocker's reason to skip on the Docker that
// `docker info --format {{.OperatingSystem}}` reported, or "" to run. On macOS
// only Docker Desktop's host.docker.internal reaches the Mac's loopback, where
// the node's control plane listens (measured on #1513). Any other macOS Docker
// (Colima and the like) is unmeasured: its host network is its VM's, by the
// issue's reading, and the lane would fail after a minute of scrapes that never
// land rather than skip (user decision on #1549). Off macOS the container
// shares the host's network (startPrometheus).
func consoleDockerSkip(goos, operatingSystem string) string {
	if goos != "darwin" || strings.Contains(operatingSystem, "Docker Desktop") {
		return ""
	}
	return fmt.Sprintf("the console lane needs Docker Desktop's host.docker.internal on macOS; this Docker reports %q: start Docker Desktop",
		strings.TrimSpace(operatingSystem))
}

func TestConsoleDockerSkip(t *testing.T) {
	for _, c := range []struct {
		goos, operatingSystem string
		skips                 bool
	}{
		{"darwin", "Docker Desktop\n", false},
		{"darwin", "Ubuntu 24.04.1 LTS\n", true},
		{"darwin", "", true},
		{"linux", "Ubuntu 24.04.1 LTS\n", false},
		{"linux", "Docker Desktop\n", false},
	} {
		reason := consoleDockerSkip(c.goos, c.operatingSystem)
		if (reason != "") != c.skips {
			t.Errorf("consoleDockerSkip(%q, %q) = %q, want a skip: %v", c.goos, c.operatingSystem, reason, c.skips)
		}
		if c.skips && !strings.Contains(reason, fmt.Sprintf("%q", strings.TrimSpace(c.operatingSystem))) {
			t.Errorf("consoleDockerSkip(%q, %q) = %q, want the reported Docker named", c.goos, c.operatingSystem, reason)
		}
	}
}
