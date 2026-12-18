package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// A concern file: serve wires the node's logger into the schedules table, so a
// schedule file the node cannot read reaches the log (#1294).

// A channel's schedule file that does not parse is logged once per rewrite, on
// the node's own logger (decision, user, 2026-10-26, #1294). The logger reaches
// the schedules through one argument of serve, schedule.NewSchedules(logger),
// which no completeness guard sees: with nil there, a broken file goes silent
// again with every other gate green. This test runs serve itself and reads its
// log, so it asserts the line and not the literal.
func TestTheNodeLogsAScheduleFileItCannotRead(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "epg.xml")
	if err := os.WriteFile(broken, []byte("not XMLTV at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	control := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	log := &lockedLog{}
	flags := &serveFlags{
		configPath: writeConfig(t, fmt.Sprintf(`
channels: b: {
	heartbeatInterval: "1h"
	window:            "60s"
	schedule: xmltv: {file: %q, channel: "epg", refresh: "15m"}
}
`, broken)),
		controlAddr: control,
		publicAddr:  fmt.Sprintf("127.0.0.1:%d", freePort(t)),
	}
	served := make(chan error, 1)
	go func() { served <- serve(io.Discard, log, flags) }()
	t.Cleanup(func() {
		// A serve that returned early has no signal loop left to take the
		// SIGTERM, which would then end the test binary.
		select {
		case err := <-served:
			t.Errorf("serve returned before the test ended: %v\n%s", err, log)
			return
		default:
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		select {
		case <-served:
		case <-time.After(testsupport.WaitCap(t)):
			t.Error("serve never returned after SIGTERM")
		}
	})

	// The channel's schedule poll loop reads the file when the channel starts;
	// the loop waits for the WARN line that read logs (#1402).
	const line = "the channel's schedule file could not be read"
	for deadline := time.Now().Add(testsupport.WaitCap(t)); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if response, err := http.Get("http://" + control + "/metrics"); err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
		if logged := log.String(); strings.Contains(logged, line) {
			for _, want := range []string{"level=WARN", "channel=b", "file=" + broken} {
				if !strings.Contains(logged, want) {
					t.Errorf("the schedule's WARN line does not carry %s:\n%s", want, logged)
				}
			}
			return
		}
	}
	t.Errorf("the node logged no %q by the test's deadline for an unparsable schedule file:\n%s", line, log)
}
