package channel

import (
	"context"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/output"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The whole pipe, over a socket: the committed transport-stream capture goes into a
// loopback port and an MPD listing real segments comes out.
//
// Everything below this line has its own tests — the demux against the golden unit
// stream, the transport against the reorder window, the trunk against the segment
// and timeline goldens. What only this test can say is that they are wired
// together: the stages the composition root builds from a ChannelConfig, over a
// real socket, produce bytes a player can fetch by the names the manifest gives
// them.
//
// It is not a golden. The number of segments a socket delivers in a test is a
// function of scheduling, so pinning bytes here would be pinning the machine; the
// goldens live in sink_test.go where the source is a fixture. What is asserted is
// what does not depend on timing: which tracks produced, that the manifest names
// what the store holds, and that every name it gives resolves.

func TestACapturedStreamOverASocketBecomesSegmentsAndAManifest(t *testing.T) {
	baseline := goroutineBaseline(t)

	port := freePort(t)
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	health := monitor.NewHealth(timing.NewScriptedClock(sinkEpoch))
	stages := Stages(Options{
		Store:    segments,
		Timeline: events,
		Health:   health,
	})

	source, transforms, sink := stages(hub.StageOptions{
		ID:       "ch-a",
		Config:   socketConfig(port),
		Clock:    timing.NewScriptedClock(sinkEpoch),
		Store:    segments,
		Timeline: events,
	})
	if len(transforms) != 0 {
		t.Fatalf("the topology has %d transforms; the fan-in is in the source and the trunk is in the sink",
			len(transforms))
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	media, sourceEvents, err := source(ctx)
	if err != nil {
		t.Fatalf("starting the source: %v", err)
	}

	bound := make(chan struct{})
	go func() {
		closed := false
		for event := range sourceEvents {
			if event.Kind == api.SourceConnected && !closed {
				closed = true
				close(bound)
			}
		}
	}()

	drained := make(chan error, 1)
	go func() { drained <- sink(ctx, media) }()

	select {
	case <-bound:
	case <-time.After(5 * time.Second):
		t.Fatal("the source never reported that it bound its input")
	}

	send(t, port)

	// Wait for the second segment of each track. The first one completes when the
	// second one opens, so two is the smallest number that proves a boundary was
	// crossed rather than merely reached.
	waitForSegments(t, segments, 2)
	cancel()

	if err := <-drained; err != nil {
		t.Fatalf("Drain: %v", err)
	}
	assertNoGoroutineGrowth(t, baseline)

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    segments,
		Inits:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(sinkEpoch),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	manifest := string(fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+
		decimal(sinkEpoch.Add(6*time.Second).UnixMilli())))
	for _, track := range []api.TrackID{"a-main", "v720"} {
		if !strings.Contains(manifest, string(track)) {
			t.Errorf("the manifest does not mention track %s:\n%s", track, manifest)
		}
		// Every name the manifest gives has to resolve, which is the one property a
		// manifest can get wrong without anything else noticing.
		fetch(t, origin, "/channels/ch-a/1/"+string(track)+"/init-1.mp4")

		stored := storedSegments(t, segments, track)
		if len(stored) < 2 {
			t.Errorf("track %s has %d stored segments, want at least 2", track, len(stored))
			continue
		}
		fetch(t, origin, "/channels/ch-a/1/"+string(track)+"/"+decimal(stored[0])+".m4s")
	}

	// The MPD is only a manifest if it says the channel is live and addressable by
	// number, which is the whole of the grid's claim about the read side.
	for _, want := range []string{`type="dynamic"`, "$Number$", "availabilityStartTime"} {
		if !strings.Contains(manifest, want) {
			t.Errorf("the manifest does not carry %s:\n%s", want, manifest)
		}
	}

	// @bandwidth is the operator's declaration all the way from the ChannelConfig,
	// and this is the only test that covers the whole of that path: the stages read
	// the declaration, the sink carries it, the generation announces it on
	// ConfigurationOpened, and the renderer projects it back out of the timeline. A
	// link dropped anywhere along it leaves the manifest stating internal/dash's
	// nominal figure instead — 1200000 for this capture's 1280x720 at 25 fps, which
	// is why socketConfig declares something else.
	//
	// The declaration is now a floor, so these are examples/single-track.cue's own
	// numbers rather than smaller invented ones: this capture weighs about 1.21
	// Mbit/s of video and 71 kbit/s of audio, and a declaration under either would
	// be raised by the measurement — which would make this test's subject
	// invisible. The measurement's own path is covered end to end in ladder_test.go,
	// where a rendition is deliberately declared below what it weighs.
	for _, want := range []string{`id="v720" bandwidth="4000000"`, `id="a-main" bandwidth="128000"`} {
		if !strings.Contains(manifest, want) {
			t.Errorf("the manifest does not state the declared bandwidth %s:\n%s", want, manifest)
		}
	}
}

// socketConfig is examples/single-track.cue with the port the kernel just handed
// out. Building the stages from a ChannelConfig rather than from a SinkOptions is
// the point: this is the path the composition root takes.
func socketConfig(port int) config.ChannelConfig {
	return config.ChannelConfig{
		HeartbeatInterval: config.Duration(5 * time.Second),
		SegmentDuration:   config.Duration(2 * time.Second),
		ChunkDuration:     config.Duration(500 * time.Millisecond),
		Window:            config.Duration(60 * time.Second),
		StartPolicy:       "strict",
		AnchorSource:      config.SupportedAnchorSource,
		Inputs: map[string]config.Input{
			"main": {
				Address: config.Address{Transport: "udp", Host: "127.0.0.1", Port: port},
				Tracks: []config.Track{
					{Name: "v720", Kind: "video", Bandwidth: 4_000_000},
					{Name: "a-main", Kind: "audio", Bandwidth: 128_000},
				},
			},
		},
	}
}

// send writes the whole committed capture at the port, in the datagrams a muxer
// would have used.
func send(t *testing.T, port int) {
	t.Helper()

	raw, err := os.ReadFile("testdata/capture.ts")
	if err != nil {
		t.Fatalf("reading the capture: %v", err)
	}

	conn, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("dialling the input: %v", err)
	}
	defer func() { _ = conn.Close() }()

	size := 7 * demux.PacketSize
	for off := 0; off+size <= len(raw); off += size {
		if _, err := conn.Write(raw[off : off+size]); err != nil {
			t.Fatalf("writing a datagram at byte %d: %v", off, err)
		}
	}
}

// waitForSegments polls the store until both tracks hold at least want segments.
//
// Polling rather than a fixed wait: the socket delivers when the kernel schedules
// it, and a sleep long enough to be reliable on a loaded machine is a sleep that
// makes the suite slower for everyone else.
func waitForSegments(t *testing.T, segments *store.Memory, want int) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		enough := true
		for _, track := range []api.TrackID{"a-main", "v720"} {
			if len(storedSegments(t, segments, track)) < want {
				enough = false
			}
		}
		if enough {
			return
		}
		time.Sleep(time.Millisecond)
	}

	for _, track := range []api.TrackID{"a-main", "v720"} {
		t.Logf("track %s holds %d segments", track, len(storedSegments(t, segments, track)))
	}
	t.Fatalf("neither track reached %d segments in ten seconds", want)
}

// storedSegments lists the segment numbers one track holds, in order.
func storedSegments(t *testing.T, segments *store.Memory, track api.TrackID) []int64 {
	t.Helper()

	iter, err := segments.ReadRange(api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: track}, 0, 1<<40)
	if err != nil {
		t.Fatalf("ReadRange(%s): %v", track, err)
	}

	var found []int64
	for iter.Next() {
		number, _, _ := iter.Segment()
		found = append(found, number)
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iterating %s: %v", track, err)
	}
	sort.Slice(found, func(i, j int) bool { return found[i] < found[j] })
	return found
}

// freePort asks the kernel for a port and gives it straight back. Binding zero
// inside the source would be cleaner, but then nothing knows where to send: a
// source's whole job is to bind the address its configuration named.
func freePort(t *testing.T) int {
	t.Helper()

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("asking for a free port: %v", err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	return port
}
