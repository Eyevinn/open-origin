package main

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestADocumentsSRTDoorKeyRefusesAnUnencryptedDial is `listeners.srt.passphraseRef`
// from the document to the handshake, through srtDoor — the function serve.go
// binds the door with — and not through a door built by hand. The M3 close-out
// audit's probe A3b handed that door an empty key and every test in `make check`
// stayed green: internal/ingest's own refusal test builds its door with the key
// already in its options, and TestEverySRTInputsPassphraseIsResolvedOnceAtBindAndKeyedByItsRoute
// reads the per-input keys and not the door's. Only the default `srt` live lane,
// whose ffmpeg dials encrypted, would have seen it.
//
// Without the key, a node whose operator declared one admits any peer that can
// reach the port and knows a streamid, and says nothing about it.
//
// The refusal is read off the dial, in the one form a peer is ever told it:
// SRT_REJ_UNSECURE, which gosrt spells as the reject code in base 32. The route
// has to be registered first — before that the door refuses the peer as a
// stopped channel, which is a different code and says nothing about keys — so the
// dial is repeated until the answer is about encryption. Then the same route
// admits the same peer once it presents the key, which is what makes the refusal
// about the key rather than about the route.
func TestADocumentsSRTDoorKeyRefusesAnUnencryptedDial(t *testing.T) {
	const key = "the-doors-own-pre-shared-key"
	t.Setenv("FLUXPACKR_TEST_SRT_DOOR_KEY", key)

	// A channel of its own per run, for the reason the eRTMP idle test gives:
	// the route a branch registers lives in internal/ingest's package-level
	// settings and is withdrawn asynchronously.
	channel := fmt.Sprintf("keyed%d", time.Now().UnixNano())
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(fmt.Sprintf(`
listeners: srt: {port: %[1]d, passphraseRef: env: "FLUXPACKR_TEST_SRT_DOOR_KEY"}
channels: %[2]s: inputs: hi: {
	address: {transport: "srt", mode: "listener", streamid: "%[2]s/hi"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`, freePort(t), channel))))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	cfg.Listeners.SRT.Host = "127.0.0.1"

	previous := ingest.InstallSRT(nil)
	t.Cleanup(func() { ingest.InstallSRT(previous) })
	door, err := srtDoor(config.NewStore(cfg), timing.NewScriptedClock(srtDoorEpoch),
		monitor.NewHealth(timing.NewScriptedClock(srtDoorEpoch)), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("binding the srt door: %v", err)
	}
	if door == nil {
		t.Fatal("a document declaring listeners.srt produced no door")
	}
	// Served the way serve.go serves it, once srtDoor has returned.
	served := make(chan error, 1)
	go func() { served <- door.Serve() }()
	t.Cleanup(func() {
		_ = door.Close()
		<-served
	})

	// The branch internal/channel would build, whose first dial registers the
	// route on the door srtDoor installed. The input declares no key of its own,
	// so the door's is the one its connections must present.
	units, _, err := ingest.Composite(ingest.CompositeOptions{
		Channel: api.ChannelID(channel), Clock: timing.SystemClock{}, Heartbeat: time.Hour,
		Inputs: []ingest.InputSpec{{
			Name: "hi",
			Address: ingest.Address{
				Transport: ingest.TransportSRT, Mode: ingest.SRTModeListener, StreamID: channel + "/hi",
			},
			Tracks:    []demux.TrackBinding{{ID: "v1", Kind: demux.KindVideo}},
			Limits:    demux.DefaultLimits(),
			Timescale: ingest.SourceTimescale(ingest.TransportSRT),
		}},
	})(t.Context())
	if err != nil {
		t.Fatalf("starting the branch: %v", err)
	}
	go func() {
		for range units {
		}
	}()

	dial := func(passphrase string) (srt.Conn, error) {
		config := srt.DefaultConfig()
		config.StreamId = channel + "/hi"
		config.Passphrase = passphrase
		return srt.Dial("srt", door.Addr(), config)
	}

	unsecured := "(" + strconv.FormatInt(int64(srt.REJ_UNSECURE), 32) + ")"
	for deadline := time.Now().Add(10 * time.Second); ; {
		conn, err := dial("")
		if err == nil {
			_ = conn.Close()
			t.Fatal("the door admitted an unencrypted connection on a node whose document declares " +
				"listeners.srt.passphraseRef; the key it resolved never reached the door")
		}
		if strings.Contains(err.Error(), unsecured) {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the door never refused an unencrypted dial as unsecured; the last refusal was %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	keyed, err := dial(key)
	if err != nil {
		t.Fatalf("the door refused a peer presenting the document's key: %v", err)
	}
	_ = keyed.Close()
}
