package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// startingLine is serve's first line, which states the instant the node took
// as its start.
var startingLine = regexp.MustCompile(`msg="open-origin starting".* started_at=(\S+)`)

// TestStreamsCarriesTheServingProcesssPidAndStart is MON-3's "/api/streams
// carries the serving process's pid and started_at", through serve's own
// wiring: internal/monitor's restart_test.go renders a fixture Options.StartedAt,
// and with serve's StartedAt argument zeroed every other gate stays green
// (#2793, the close-out audit's gap 14 and its probe C2). This test runs serve
// itself and reads its /api/streams, so it asserts neither literal: started_at
// is the instant the node's starting line states, within the run, and pid is
// this process's.
func TestStreamsCarriesTheServingProcesssPidAndStart(t *testing.T) {
	control := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	log := &lockedLog{}
	flags := &serveFlags{
		configPath:  writeConfig(t, "channels: b: heartbeatInterval: \"1h\"\n"),
		controlAddr: control,
		publicAddr:  fmt.Sprintf("127.0.0.1:%d", freePort(t)),
	}
	before := time.Now().Truncate(time.Second)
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

	var node struct {
		PID       int    `json:"pid"`
		StartedAt string `json:"started_at"`
	}
	read := false
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !read && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		response, err := http.Get("http://" + control + "/api/streams")
		if err != nil {
			continue
		}
		var body struct {
			Node json.RawMessage `json:"node"`
		}
		err = json.NewDecoder(response.Body).Decode(&body)
		_ = response.Body.Close()
		read = response.StatusCode == http.StatusOK && err == nil && json.Unmarshal(body.Node, &node) == nil
	}
	if !read {
		t.Fatalf("/api/streams never answered by the test's deadline:\n%s", log)
	}
	after := time.Now()

	if node.PID != os.Getpid() {
		t.Errorf("node.pid = %d, want this process's %d", node.PID, os.Getpid())
	}
	logged := startingLine.FindStringSubmatch(log.String())
	if logged == nil {
		t.Fatalf("the node logged no starting line with its started_at:\n%s", log)
	}
	if node.StartedAt != logged[1] {
		t.Errorf("node.started_at = %q, want %q, the start the node's starting line states", node.StartedAt, logged[1])
	}
	if at, err := time.Parse(time.RFC3339, node.StartedAt); err != nil || at.Before(before) || at.After(after) {
		t.Errorf("node.started_at = %q (%v), want an instant within the run, %s to %s",
			node.StartedAt, err, before.UTC().Format(time.RFC3339), after.UTC().Format(time.RFC3339))
	}
}
