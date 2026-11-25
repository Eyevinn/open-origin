//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// A concern file: which process may hold a segdir: a plain serve refuses one a
// running node holds, and a takeover that cannot hold it never starts the
// hand-off (ADR-0017 rule (a)).

// TestAPlainServeOnASegdirARunningNodeHoldsIsRefused is the user's decision on
// #2262: a serve without --takeover, started while a running node holds the
// segdir, exits non-zero with one ERROR line rather than write the running
// node's channels beside it. serve --takeover shares the segdir with it.
func TestAPlainServeOnASegdirARunningNodeHoldsIsRefused(t *testing.T) {
	cfg := handoffConfig(t, "news")
	quiet, _ := captureLog(t)
	release, err := holdSegDir(cfg, false, quiet)
	if err != nil {
		t.Fatalf("the running node's start: %v", err)
	}

	logger, logged := captureLog(t)
	if _, err := holdSegDir(cfg, false, logger); !errors.Is(err, store.ErrSegDirHeld) ||
		exitFor(err) != exitFailure {
		t.Errorf("a plain start beside a running node = %v (exit %d), want store.ErrSegDirHeld (exit %d)",
			err, exitFor(err), exitFailure)
	}
	if lines := strings.Count(logged.String(), "level=ERROR"); lines != 1 {
		t.Errorf("the refused start logged %d ERROR lines, want one:\n%s", lines, logged)
	}

	releaseTaker, err := holdSegDir(cfg, true, quiet)
	if err != nil {
		t.Fatalf("serve --takeover beside the running node: %v", err)
	}
	release()
	releaseTaker()
	again, err := holdSegDir(cfg, false, quiet)
	if err != nil {
		t.Errorf("a plain start once no node runs: %v", err)
	} else {
		again()
	}
}

// TestATakeoverThatCannotHoldTheSegdirNeverStartsTheHandoff is review r1's N4
// on #2262: the hand-off closes the running node's SRT door, so serve
// --takeover holds the segdir before it connects, and one that cannot leaves the
// running node whole. Here a plain start's exclusive step holds the segdir. The
// refusal's one ERROR line is the takeover's own, not the plain start's, which
// tells the user to run the serve --takeover they just ran (review r2).
func TestATakeoverThatCannotHoldTheSegdirNeverStartsTheHandoff(t *testing.T) {
	segdir, err := os.MkdirTemp("/tmp", "fxtk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(segdir) })
	held, err := os.OpenFile(filepath.Join(segdir, ".open-origin-segdir.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	cfg := handoffConfig(t, "news")
	cfg.Node.SegDir = segdir
	logger, logged := captureLog(t)
	if _, err := holdSegDir(cfg, true, logger); !errors.Is(err, store.ErrSegDirHeld) {
		t.Errorf("holdSegDir under --takeover = %v, want store.ErrSegDirHeld", err)
	}
	if lines := strings.Count(logged.String(), "level=ERROR"); lines != 1 ||
		strings.Contains(logged.String(), "serve --takeover") || strings.Contains(logged.String(), "running node") {
		t.Errorf("the refused takeover logged %d ERROR lines, want one that neither sends the user to "+
			"serve --takeover, the command they ran, nor names a running node, which an exclusive "+
			"holder rules out:\n%s", lines, logged)
	}
	_ = held.Close()

	lock, err := os.OpenFile(filepath.Join(segdir, ".open-origin-segdir.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	path := store.HandoffSocket(segdir)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	running, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = running.Close() }()
	var connected atomic.Int32
	go func() {
		for {
			conn, err := running.Accept()
			if err != nil {
				return
			}
			connected.Add(1)
			_ = conn.Close()
		}
	}()

	flags := &serveFlags{
		configPath: writeConfig(t, fmt.Sprintf(`
channels: a: {heartbeatInterval: "1h", window: "60s"}
node: {segdir: %q, segdirQuota: "1GiB"}
`, segdir)),
		controlAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		publicAddr:  fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		takeover:    true,
	}
	served := make(chan error, 1)
	go func() { served <- serve(io.Discard, &lockedLog{}, flags) }()
	select {
	case err = <-served:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("serve --takeover neither started nor returned on a segdir it cannot hold")
	}
	if !errors.Is(err, store.ErrSegDirHeld) {
		t.Errorf("serve --takeover = %v, want store.ErrSegDirHeld", err)
	}
	if n := connected.Load(); n != 0 {
		t.Errorf("serve --takeover connected to the running node's hand-off socket %d times before "+
			"it held the segdir; a connection closes that node's SRT door", n)
	}
}
