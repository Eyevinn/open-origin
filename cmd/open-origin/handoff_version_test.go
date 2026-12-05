//go:build unix

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: the hand-off protocol version, which a running node and a
// taker each refuse the other's on, before the seal (#2348).

// versionFrame is a taker's 'V' frame carrying version.
func versionFrame(version int) []byte {
	body := fmt.Sprint(version)
	frame := binary.BigEndian.AppendUint32([]byte{'V'}, uint32(len(body))) //nolint:gosec // a short body
	return append(frame, body...)
}

// TestARunningNodeRefusesATakerOfAnotherProtocolVersionBeforeTheSeal is
// #2348's running node (the user, 2026-11-24): a taker that answers the
// header with another hand-off protocol version is refused before the seal,
// with one ERROR naming both versions, and the node serves on, its tier never
// asked to seal.
func TestARunningNodeRefusesATakerOfAnotherProtocolVersionBeforeTheSeal(t *testing.T) {
	cfg := handoffConfig(t, "news")
	// A node that sealed instead would end the takeover at this bound, not the wait cap.
	cfg.Listeners.DrainTimeout = config.Duration(time.Second)
	tier := newHeldTier()
	logged := &lockedLog{} // the node writes while the test reads
	running, done := runningNodeWith(t, cfg, tier, nil, nil, slog.New(slog.NewTextHandler(logged, nil)))
	addr := running.PublicAddr()

	conn, err := net.Dial("unix", store.HandoffSocket(cfg.Node.SegDir))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write(versionFrame(ingest.HandoffVersion + 1)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	said, err := io.ReadAll(conn) // the header, a byte per socket, the refusal, the end
	if err != nil {
		t.Fatalf("reading the running node until it closes: %v", err)
	}
	names := fmt.Sprintf("the running node speaks version %d, the taker version %d", ingest.HandoffVersion,
		ingest.HandoffVersion+1)
	if !strings.Contains(string(said), "R") || !strings.Contains(string(said), names) {
		t.Errorf("the running node sent %q, want a refusal naming %q", said, names)
	}
	if got := strings.Count(logged.String(), "level=ERROR"); got != 1 ||
		!strings.Contains(logged.String(), "the takeover is refused before the seal") ||
		!strings.Contains(logged.String(), names) {
		t.Errorf("want the running node's one ERROR refusing the takeover naming %q, got %d:\n%s", names, got, logged)
	}
	if got := tier.askedFor(); len(got) != 0 {
		t.Errorf("the running node asked its tier %v, want nothing: it never sealed", got)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, addr); got != "running" {
		t.Errorf("after the refusal %q answered, want the running node", got)
	}
}

// TestARunningNodeRefusesASilentTakerItForwardsNothingTo is review-2352-r1
// B1 (#2348, the user 2026-11-24): a taker that sends nothing, on a node with
// no track to cut, never sent a version, which is version 0 and differs. At
// the same cut's bound it is refused before the seal with one ERROR naming both
// versions, and the node serves on, its tier never asked to seal.
func TestARunningNodeRefusesASilentTakerItForwardsNothingTo(t *testing.T) {
	cfg := handoffConfig(t, "news")
	sameCutIn(cfg, time.Second) // what the run waits out
	// The configured input is not the one carrying, so the gate has no track to compare.
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	tier := newHeldTier()
	logged := &lockedLog{} // the node writes while the test reads
	running, done := runningNodeWith(t, cfg, tier, nil, health, slog.New(slog.NewTextHandler(logged, nil)))
	addr := running.PublicAddr()

	conn, err := net.Dial("unix", store.HandoffSocket(cfg.Node.SegDir))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	said, err := io.ReadAll(conn) // the header, a byte per socket, the refusal, the end
	if err != nil {
		t.Fatalf("reading the running node until it closes: %v", err)
	}
	names := fmt.Sprintf("the running node speaks version %d, the taker version 0 (none sent: a build from "+
		"before versions)", ingest.HandoffVersion)
	if !strings.Contains(string(said), names) {
		t.Errorf("the running node sent %q, want a refusal naming %q", said, names)
	}
	if got := strings.Count(logged.String(), "level=ERROR"); got != 1 ||
		!strings.Contains(logged.String(), "the takeover is refused before the seal") ||
		!strings.Contains(logged.String(), names) || strings.Contains(logged.String(), "forwarded track") {
		t.Errorf("want the running node's one ERROR refusing the takeover naming %q and no forwarded "+
			"track, got %d:\n%s", names, got, logged)
	}
	if got := tier.askedFor(); len(got) != 0 {
		t.Errorf("the running node asked its tier %v, want nothing: it never sealed", got)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, addr); got != "running" {
		t.Errorf("after the refusal %q answered, want the running node", got)
	}
}

// TestATakerRefusesARunningNodeFromBeforeVersions is #2348's taker: a header
// with no version, a running node from before versions, ends serve --takeover
// before any seal with one ERROR naming both versions, and errTakeoverEnded so
// it is not printed again; it answers its own version for that node first.
func TestATakerRefusesARunningNodeFromBeforeVersions(t *testing.T) {
	cfg := handoffConfig(t, "news")
	path := store.HandoffSocket(cfg.Node.SegDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	answered := make(chan []byte, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			answered <- nil
			return
		}
		defer func() { _ = conn.Close() }()
		header := `{"sockets":null,"anchors":null,"forwarded":0}`
		_, _ = conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(header))), header...))
		_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
		said, _ := io.ReadAll(conn)
		answered <- said
	}()
	logger, logged := captureLog(t)
	taking, err := takeOver(t.Context(), cfg, logger)
	if err == nil {
		taking.Close()
	}
	if !errors.Is(err, errTakeoverEnded) || !errors.Is(err, ingest.ErrHandoffVersion) {
		t.Fatalf("takeOver = %v, want errTakeoverEnded and ErrHandoffVersion", err)
	}
	names := fmt.Sprintf("the running node speaks version 0 (none sent: a build from before versions), the taker "+
		"version %d", ingest.HandoffVersion)
	if got := strings.Count(logged.String(), "level=ERROR"); got != 1 ||
		!strings.Contains(logged.String(), "the takeover is refused before the seal") ||
		!strings.Contains(logged.String(), names) {
		t.Errorf("want the taker's one ERROR refusing the takeover naming %q, got %d:\n%s", names, got, logged)
	}
	if got, want := <-answered, versionFrame(ingest.HandoffVersion); string(got) != string(want) {
		t.Errorf("the taker sent %q, want its version %q", got, want)
	}
}
