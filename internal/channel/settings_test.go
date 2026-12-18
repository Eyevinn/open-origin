package channel

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// #288: the settings a player or an operator sees, carried from a document the
// loader read to what this package builds from it.
//
// Every test here loads its channel through config.Load, and every value it
// asserts is one the schema does not default to. That is the whole of the
// point: the tests that existed built a trackSpec or a SinkOptions by hand, or
// ran at the default, so a copy site in stages.go could be replaced by the
// default or by a constant with every test green (the config coverage audit,
// docs/internal/archive/audit/config-schema-2026-09-23.md).

// declaredDocument is a cold-start channel, so it goes on air with nothing
// feeding it, with every setting below moved off its default: chunkDuration
// (500ms), heartbeatInterval (5s), filler.hysteresis (5s) and the appearance
// (bars, black). language and bandwidth have no default. The port is a
// parameter because only the heartbeat test binds it, and the video track's pid
// because the demux test needs one document that pins the capture's own video
// PID and one that pins a PID it lacks.
const declaredDocument = `
channels: "ch-a": {
	frameRate:         "25"
	segmentDuration:   "2s"
	chunkDuration:     "1s"
	heartbeatInterval: "100ms"
	filler: {
		hysteresis: "3s"
		appearance: {pattern: "color", color: "#0000ff"}
	}
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: %d}
		tracks: [
			{name: "v720", kind: "video", pid: %d, bandwidth: 2_500_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 96_000, channels: 2, language: "sv"},
		]
	}
}
`

// captureVideoPID is testdata/capture.ts's video PID (0x100; its audio is 0x101).
const captureVideoPID = 0x100

// loadDeclared is declaredDocument through the loader, with its input on port
// and its video track pinned to pid.
func loadDeclared(t *testing.T, port, pid int) config.ChannelConfig {
	t.Helper()

	cfg, err := config.Load(config.FromBytes("config.cue", fmt.Appendf(nil, declaredDocument, port, pid)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	return cfg.Channels["ch-a"]
}

// TestADocumentsLanguageBandwidthAndChunkReachWhatAPlayerIsServed runs the
// stages the composition root builds from a loaded channel, and reads the three
// settings back off what a player fetches: the multivariant playlist, the MPD
// and a media segment.
//
// language and bandwidth travel no other way. Neither is in the stream or the
// boxes, so a copy in declaredTracks that dropped either leaves the documents
// stating no language and internal/dash's nominal figure, and nothing else
// notices. The chunk cadence is read off the segment: 50 frames at 25-frame
// chunks is two fragments, where the 500 ms default is five.
func TestADocumentsLanguageBandwidthAndChunkReachWhatAPlayerIsServed(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	clock := timing.NewScriptedClock(sinkEpoch)
	_, sink := Stages(Options{Store: segments, Timeline: events})(hub.StageOptions{
		ID:     "ch-a",
		Config: loadDeclared(t, 5000, captureVideoPID),
		Clock:  clock,
	})

	run := &starvedRun{
		events:   events,
		segments: segments,
		clock:    clock,
		in:       make(chan api.MediaUnit),
		said:     make(chan api.SourceEvent),
		drained:  make(chan error, 1),
		t:        t,
	}
	go func() { run.drained <- sink(t.Context(), run.in, run.said) }()
	run.starve(10 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	origin := originOver(t, run)
	nowMS := decimal(run.clock.Now().UnixMilli())

	mpd := fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+nowMS)
	for _, want := range []string{`id="v720" bandwidth="2500000"`, `id="a-main" bandwidth="96000"`, `lang="sv"`} {
		if !bytes.Contains(mpd, []byte(want)) {
			t.Errorf("the MPD does not carry the document's %s:\n%s", want, mpd)
		}
	}
	multivariant := fetch(t, origin, "/channels/ch-a/hls/index.m3u8?nowMS="+nowMS)
	for _, want := range []string{`LANGUAGE="sv"`, "BANDWIDTH=2596000,"} {
		if !bytes.Contains(multivariant, []byte(want)) {
			t.Errorf("the multivariant playlist does not carry the document's %s:\n%s", want, multivariant)
		}
	}

	stored := storedSegments(t, segments, "v720")
	if len(stored) == 0 {
		t.Fatal("the channel stored no v720 segment, so there is no cadence to read")
	}
	segment := fetch(t, origin, "/channels/ch-a/1/v720/"+decimal(stored[0])+".m4s")
	if got := bytes.Count(segment, []byte("mfhd")); got != 2 {
		t.Errorf("a segment carries %d fragments, want 2 — it was cut at a cadence other than "+
			"the document's 1s chunkDuration", got)
	}
}

// TestADeclaredPIDSelectsThatElementaryStream is the binding a loaded pid
// becomes, read off what the demux delivers for the capture.
//
// The capture carries one video stream, so kind alone would bind the track to
// it: pinning the stream's own PID and getting video proves only that the pin
// does no harm. The second arm is the one a dropped pid fails — a pin to a PID
// the capture does not carry must leave the track with nothing, because the pin
// is what stops the demux falling back to the first stream of the kind.
func TestADeclaredPIDSelectsThatElementaryStream(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/capture.ts")
	if err != nil {
		t.Fatalf("reading the capture: %v", err)
	}

	for _, arm := range []struct {
		pid       int
		wantVideo bool
	}{
		{pid: captureVideoPID, wantVideo: true},
		{pid: captureVideoPID + 2, wantVideo: false},
	} {
		session, err := demux.New(demux.Options{
			Input:  "main",
			Tracks: bindings(loadDeclared(t, 5000, arm.pid).Inputs["main"]),
		})
		if err != nil {
			t.Fatalf("building the session: %v", err)
		}
		var units []api.MediaUnit
		for off := 0; off+demux.PacketSize <= len(raw); off += demux.PacketSize {
			_ = session.Feed(raw[off:off+demux.PacketSize], sinkEpoch, &units)
		}

		video := 0
		for _, unit := range units {
			if unit.TrackID == "v720" {
				video++
			}
		}
		if got := video > 0; got != arm.wantVideo {
			t.Errorf("v720 pinned to PID 0x%x received %d units, want video: %v", arm.pid, video, arm.wantVideo)
		}
	}
}

// TestADocumentsHeartbeatIntervalIsTheSourcesCadence starts the source the
// stages build from a loaded channel, on the real clock, and waits for its first
// SourceHeartbeat. At the document's 100ms it arrives at once; at the 5s
// default it cannot arrive inside the two seconds this waits.
func TestADocumentsHeartbeatIntervalIsTheSourcesCadence(t *testing.T) {
	t.Parallel()
	source, _ := Stages(Options{})(hub.StageOptions{
		ID:     "ch-a",
		Config: loadDeclared(t, freePort(t), captureVideoPID),
		Clock:  timing.SystemClock{},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	_, sourceEvents, err := source(ctx)
	if err != nil {
		t.Fatalf("starting the source: %v", err)
	}
	defer func() {
		cancel()
		for range sourceEvents {
		}
	}()

	deadline := time.After(testsupport.WaitCap(t))
	for {
		select {
		case event := <-sourceEvents:
			if event.Kind == api.SourceHeartbeat {
				return
			}
		case <-deadline:
			t.Fatal("no heartbeat ever came from a source whose document asks for one every 100ms")
		}
	}
}

// TestADocumentsFillerSettingsReachTheDetectorAndTheSlate is the two filler
// translations that have no running observable here: the hysteresis a recovered
// track must deliver for before the fill ends, and the appearance the slate is
// drawn in. slateAppearance({pattern: "color", color: "#0000ff"}) is a solid
// {0,0,255}; either copy dropped is the default's bars, or black.
func TestADocumentsFillerSettingsReachTheDetectorAndTheSlate(t *testing.T) {
	t.Parallel()
	filler := loadDeclared(t, 5000, captureVideoPID).Filler

	if got := fillerThresholds(filler).Hysteresis; got != 3*time.Second {
		t.Errorf("a document declaring hysteresis: \"3s\" reaches the detector as %s", got)
	}
	picture := slateAppearance(filler.Appearance, nil)
	if picture.Pattern != slate.PatternSolid {
		t.Errorf("pattern: \"color\" reaches the generator as %q, want %q", picture.Pattern, slate.PatternSolid)
	}
	if want := (slate.Colour{R: 0, G: 0, B: 255}); picture.Colour != want {
		t.Errorf("color: \"#0000ff\" reaches the generator as %+v, want %+v", picture.Colour, want)
	}
}

// TestADocumentsDegradedStartPolicyGoesOnAirWithoutAnAbsentTrack is the loaded
// startPolicy, read off the verdict the start deadline reaches (#287). The
// document declares the capture's two tracks and a third on an input nothing
// feeds; the capture's six seconds never cover the ten-second grace, so the
// verdict is the wall-clock deadline's. Under "degraded" the channel opens
// without v540, where the strict default fails it by name.
func TestADocumentsDegradedStartPolicyGoesOnAirWithoutAnAbsentTrack(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
channels: "ch-a": {
	startPolicy: "degraded"
	inputs: {
		main: {
			address: {transport: "udp", host: "127.0.0.1", port: 5000}
			tracks: [
				{name: "v720", kind: "video", bandwidth: 3_000_000},
				{name: "a-main", kind: "audio", bandwidth: 128_000},
			]
		}
		lo: {
			address: {transport: "udp", host: "127.0.0.1", port: 5002}
			tracks: [{name: "v540", kind: "video", bandwidth: 1_200_000}]
		}
	}
}
`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}

	segments := store.NewMemory(store.Options{})
	clock := timing.NewScriptedClock(sinkEpoch)
	_, sink := Stages(Options{Store: segments, Timeline: newEvents(t)})(hub.StageOptions{
		ID:     "ch-a",
		Config: cfg.Channels["ch-a"],
		Clock:  clock,
	})
	run := &starvedRun{
		clock:   clock,
		in:      make(chan api.MediaUnit),
		said:    make(chan api.SourceEvent),
		drained: make(chan error, 1),
		t:       t,
	}
	go func() { run.drained <- sink(t.Context(), run.in, run.said) }()
	for _, unit := range readFixture(t) {
		run.in <- unit.mediaUnit(sinkEpoch)
	}
	run.starve(2 * defaultStartGrace(sinkSegment))

	if len(run.drained) > 0 {
		t.Fatalf("the channel ended at its start deadline with %v under startPolicy: \"degraded\"", <-run.drained)
	}
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(storedSegments(t, segments, "v720")) == 0 {
		t.Error("the channel went on air and stored nothing for its healthy v720")
	}
}

// TestADocumentsRepublishPolicyReachesTheDoor is the loaded republish, read off
// the InputSpec the eRTMP branch hands the door (#287). What the door does with
// "replace" is internal/ingest's
// TestASecondPublisherReplacesTheFirstAndTheBranchReAnchors, from this same
// field; dropped here, the door would refuse the second publisher instead.
func TestADocumentsRepublishPolicyReachesTheDoor(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
listeners: rtmp: {host: "127.0.0.1", port: 1935}
channels: "ch-a": inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: "RTMP_KEY", republish: "replace"}
	tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
}
`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}

	specs := inputs(cfg.Channels["ch-a"])
	if len(specs) != 1 {
		t.Fatalf("one declared input became %d InputSpecs", len(specs))
	}
	if got := specs[0].Address.Republish; got != "replace" {
		t.Errorf("republish: \"replace\" reached the door as %q", got)
	}
}
