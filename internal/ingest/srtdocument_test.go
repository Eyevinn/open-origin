package ingest_test

import (
	"context"
	"sync"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// This file is outside package ingest because what it asserts crosses two
// packages that import this one: a document internal/config loads, turned into
// inputs by internal/channel, refusing a peer at this package's door.

// TestAnSRTListenersDocumentedAllowlistRefusesAPeerItDoesNotName is ING-4's
// allowSources from the document to the refusal (dev-281): a listener input whose
// allowlist names only 10.0.0.4 refuses a loopback encoder under reason="peer".
// The door's comparison has its own test; this one is that nothing between the
// loader and the door drops the list, since a nil list admits every peer.
func TestAnSRTListenersDocumentedAllowlistRefusesAPeerItDoesNotName(t *testing.T) {
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: c: inputs: main: {
	address: {
		transport: "srt", mode: "listener", streamid: "c/main"
		allowSources: ["10.0.0.4"]
	}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}
`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}

	clock := timing.NewScriptedClock(time.Date(2026, time.September, 23, 12, 0, 0, 0, time.UTC))
	refusals := &doorRefusals{}
	door, err := ingest.NewSRTDoor(ingest.SRTDoorOptions{Host: "127.0.0.1", Clock: clock, Report: refusals})
	if err != nil {
		t.Fatalf("binding the srt door: %v", err)
	}
	go func() { _ = door.Serve() }()
	t.Cleanup(func() { _ = door.Close() })
	restore := ingest.InstallSRT(&ingest.SRTSettings{Door: door})
	t.Cleanup(func() { ingest.InstallSRT(restore) })

	source, _ := channel.Stages(channel.Options{})(hub.StageOptions{
		ID: "c", Config: cfg.Channels["c"], Clock: clock,
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if _, _, err := source(ctx); err != nil {
		t.Fatalf("starting the channel's source: %v", err)
	}

	// The branch registers its route on its own goroutine, so until it has, a
	// dial is refused as a stopped channel instead. Dialling until a peer
	// refusal is counted is what waits for it.
	config := srt.DefaultConfig()
	config.StreamId = "c/main"
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for refusals.count(ingest.RefusedPeer) == 0 {
		if conn, err := srt.Dial("srt", door.Addr(), config); err == nil {
			_ = conn.Close()
			t.Fatal("the door admitted a loopback peer the document's allowlist does not name")
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q refusal was counted; recorded %v", ingest.RefusedPeer, refusals.counted())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// doorRefusals is an ingest.DoorReporter that keeps each srt refusal's reason.
type doorRefusals struct {
	mu      sync.Mutex
	reasons []string
}

func (d *doorRefusals) DoorRefused(door, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if door == ingest.TransportSRT {
		d.reasons = append(d.reasons, reason)
	}
}

func (d *doorRefusals) counted() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.reasons...)
}

func (d *doorRefusals) count(reason string) int {
	n := 0
	for _, each := range d.counted() {
		if each == reason {
			n++
		}
	}
	return n
}
