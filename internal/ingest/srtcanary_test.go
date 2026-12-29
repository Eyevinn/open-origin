package ingest

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The SRT door's canary conformance table (dev-734, OPS-5): no refusal or routing
// error quotes a streamid the document does not declare, since the streamid is
// where an encoder carries its credential. Every row is a fresh door, because the
// door names each reason once per process. The canary and the every-reason check
// are canary_test.go's.

// canaryDeclares is the document the SRT canary table runs against: one
// channel, two SRT listener inputs and a UDP one.
func canaryDeclares(channel, input string) RouteDeclaration {
	if channel != "srt-in" {
		return RouteUnknownChannel
	}
	switch input {
	case "main":
		return RouteDeclaredSRT
	case "udp":
		return RouteNotSRT
	}
	return RouteUnknownInput
}

// TestNoSRTRefusalWritesAStreamIDItDoesNotDeclare is the SRT door's canary
// conformance table (dev-734, OPS-5).
//
// The streamid is the field a peer controls, and it is where an encoder carries
// a credential: MediaMTX's documented SRT syntax puts the password in it
// (publish:<path>:<user>:<pass>), and a token pasted into a route is the same
// shape. So a refused streamid is named by its declared parts only — the route
// when the document declares it, "<channel>/(not a declared input)" under a
// declared channel, "(not a declared route)" otherwise — and no error quotes it.
// The access-control pairs other than r= and the passphrase are the other two
// fields, carried on the rows whose route is declared.
//
// Every row is a fresh door, because the door names each reason once per
// process and a second row under one reason would assert nothing. And every row
// waits for the WARN, which the door writes after it has rejected the peer.
func TestNoSRTRefusalWritesAStreamIDItDoesNotDeclare(t *testing.T) {
	const doorKey = "the-doors-own-pre-shared-key"
	keyed := func(o *SRTDoorOptions) { o.Passphrase = []byte(doorKey) }
	register := func(allow ...string) func(*testing.T, *srtRig) {
		return func(t *testing.T, rig *srtRig) { rig.register(t, "srt-in/main", allow...) }
	}
	occupy := func(t *testing.T, rig *srtRig) {
		rig.register(t, "srt-in/main")
		first, err := rig.dial("srt-in/main", "")
		if err != nil {
			t.Fatalf("the incumbent was refused: %v", err)
		}
		t.Cleanup(func() { _ = first.Close() })
	}
	declared := "#!::r=srt-in/main,u=" + ingestCanary + ",s=" + ingestCanary

	rows := []struct {
		name     string
		reason   string
		streamID string
		key      string
		shape    func(*SRTDoorOptions)
		setup    func(*testing.T, *srtRig)
		// retry dials until the door refuses, for a refusal that needs the
		// door's own goroutine to have finished admitting the incumbent.
		retry bool
		// want is the line to wait for, and "reason=<reason>" when empty.
		want string
		// named, when set, is how the line must name the route.
		named string
	}{
		{name: "a bare canary", reason: RefusedStreamID, streamID: ingestCanary},
		{name: "a route with a third element", reason: RefusedStreamID, streamID: "srt-in/main/" + ingestCanary},
		{name: "a wrapped bare canary", reason: RefusedStreamID, streamID: "#!::r=" + ingestCanary},
		{name: "an ambiguous route", reason: RefusedStreamID, streamID: "#!::r=#!::" + ingestCanary + "/x"},
		{name: "a control character", reason: RefusedStreamID, streamID: "srt-in/" + ingestCanary + "\n"},

		{name: "an undeclared channel", reason: RefusedChannel, streamID: ingestCanary + "/main",
			named: `route="(not a declared route)"`},
		{name: "MediaMTX's publish credential", reason: RefusedChannel,
			streamID: "publish:srt-in/main:enc:" + ingestCanary},
		{name: "MediaMTX's read credential", reason: RefusedChannel,
			streamID: "read:srt-in/main:enc:" + ingestCanary},

		{name: "an undeclared input", reason: RefusedInput, streamID: "srt-in/" + ingestCanary,
			named: `route="srt-in/(not a declared input)"`},
		{name: "a token pasted onto the input", reason: RefusedInput,
			streamID: "srt-in/main?token=" + ingestCanary},
		{name: "a wrapped undeclared input", reason: RefusedInput, streamID: "#!::r=srt-in/" + ingestCanary},

		{name: "an input that is not an SRT input", reason: RefusedTransport,
			streamID: "#!::r=srt-in/udp,u=" + ingestCanary + ",s=" + ingestCanary, named: "route=srt-in/udp"},
		{name: "a declared input that is not running", reason: RefusedStopped, streamID: declared,
			named: "route=srt-in/main"},
		{name: "a peer the allowlist does not name", reason: RefusedPeer, streamID: declared,
			setup: register("10.99.99.99")},
		{name: "no passphrase where one is expected", reason: RefusedEncryption, streamID: declared,
			shape: keyed, setup: register()},
		{name: "the wrong passphrase", reason: RefusedEncryption, streamID: declared,
			key: "wrong-" + ingestCanary, shape: keyed, setup: register()},
		{name: "a second caller for a held input", reason: RefusedRepublish, streamID: declared,
			setup: occupy, retry: true, want: "an srt connection was refused"},
		{name: "a new connection while the node drains", reason: RefusedDraining, streamID: declared,
			setup: func(t *testing.T, rig *srtRig) { rig.register(t, "srt-in/main"); rig.door.Drain() }},

		{name: "over the attempt bound", reason: RefusedAttempts, streamID: declared,
			shape: func(o *SRTDoorOptions) { o.Limits = Limits{AttemptsPerMinute: 1} },
			setup: func(t *testing.T, rig *srtRig) {
				if conn, err := rig.dial("srt-in/udp", ""); err == nil {
					_ = conn.Close()
				}
			},
			want: "refused by this door's limits"},
		{name: "over the connection bound", reason: RefusedConnections, streamID: declared,
			shape: func(o *SRTDoorOptions) { o.Limits = Limits{Connections: 1} }, setup: occupy,
			want: "refused by this door's limits"},
	}

	covered := map[string]bool{}
	for _, row := range rows {
		covered[row.reason] = true
		t.Run(row.name, func(t *testing.T) {
			var lines ertmpLogCapture
			rig := newSRTRig(t, func(o *SRTDoorOptions) {
				o.Logger = slog.New(lines.handler())
				o.Declares = canaryDeclares
				if row.shape != nil {
					row.shape(o)
				}
			})
			if row.setup != nil {
				row.setup(t, rig)
			}

			deadline := time.Now().Add(testsupport.WaitCap(t))
			for {
				conn, err := rig.dial(row.streamID, row.key)
				if err != nil {
					assertNoCanary(t, "the error the peer's dial returned", err.Error())
					break
				}
				_ = conn.Close()
				if !row.retry || time.Now().After(deadline) {
					t.Fatalf("the door admitted %q", row.streamID)
				}
				time.Sleep(10 * time.Millisecond)
			}

			want := row.want
			if want == "" {
				want = "reason=" + row.reason
			}
			waitForLogLine(t, &lines, want)
			assertNoCanary(t, "the srt door's log", lines.text())
			if row.named != "" && !strings.Contains(lines.text(), row.named) {
				t.Errorf("the refusal does not name the route as %s; the log is:\n%s", row.named, lines.text())
			}
		})
	}
	// The byte bound refuses an admitted connection's payload in its reader,
	// after the route was matched, so the payload is what the peer has left to
	// choose. Through the reader against a scripted clock, as doorlimits_test.go
	// drives it: a wire test would measure loopback throughput.
	covered[RefusedBytes] = true
	t.Run("over the byte bound", func(t *testing.T) {
		clock := timing.NewScriptedClock(srtEpoch)
		limiter, err := NewLimiter(TransportSRT, Limits{BytesPerSecond: datagramSize}, clock, newRecordingDoor())
		if err != nil {
			t.Fatal(err)
		}
		held, err := limiter.Admit("10.0.0.4")
		if err != nil {
			t.Fatal(err)
		}
		payload := []byte(strings.Repeat(ingestCanary, datagramSize/len(ingestCanary)+1)[:datagramSize])
		for off := 0; off < len(payload); off += demux.PacketSize {
			payload[off] = 0x47
		}
		reader := &srtReader{
			conn: &droppingConn{payloads: [][]byte{payload, payload}}, peer: "10.0.0.4:9000",
			buffer: make([]byte, srt.MAX_PAYLOAD_SIZE), clock: clock, input: "main", edge: "ingest-demux",
			admitted: held,
		}
		if _, _, err := reader.ReadDatagram(context.Background()); err != nil {
			t.Fatalf("the payload that fills a full bucket was refused: %v", err)
		}
		_, _, err = reader.ReadDatagram(context.Background())
		if err == nil {
			t.Fatal("a payload over the byte bound was read")
		}
		assertNoCanary(t, "the reader's refusal", err.Error())
	})

	// An unsupported codec is counted by the branch (composite.go), not by the
	// door: the peer's multiplex announces a stream type this build does not
	// package, behind a descriptor it chose, on an already admitted route. The
	// canary is in that descriptor and in nothing the node may name.
	covered[RefusedUnsupportedCodec] = true
	t.Run("an unpackaged codec in the peer's PMT", func(t *testing.T) {
		var lines ertmpLogCapture
		refusals := newRecordingDoor()
		b := &branch{
			input: InputSpec{
				Name: "main", Address: Address{Transport: TransportSRT},
				Tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
			},
			options:               CompositeOptions{Refusals: refusals},
			log:                   slog.New(lines.handler()),
			said:                  map[string]bool{},
			reportedFormatChanges: map[api.TrackID]int{},
		}
		session, err := demux.New(demux.Options{Input: "main", Tracks: b.input.Tracks, Logger: b.log})
		if err != nil {
			t.Fatal(err)
		}
		var units []api.MediaUnit
		b.demuxDatagram(session, canaryCodecDatagram(), time.Unix(0, 0).UTC(), &units)
		if got := refusals.count(TransportSRT, RefusedUnsupportedCodec); got != 1 {
			t.Fatalf("counted %d %s/%s, want 1", got, TransportSRT, RefusedUnsupportedCodec)
		}
		if !strings.Contains(lines.text(), "cannot package it") {
			t.Fatalf("the demux wrote no line about the dropped stream, so the log check proves nothing:\n%s", lines.text())
		}
		assertNoCanary(t, "the branch's log", lines.text())
	})

	assertEveryReasonHasARow(t, "srt.go", covered)
}

// canaryCodecDatagram is a PAT and a PMT announcing one elementary stream of a
// private stream type no build packages, whose ES_info descriptor carries the
// canary: the two fields of the PMT a peer chooses.
func canaryCodecDatagram() []byte {
	const pmtPID, esPID = 0x1000, 0x100
	pat := tsSection(0x00, []byte{
		0x00, 0x01, 0xC1, 0x00, 0x00,
		0x00, 0x01, 0xE0 | byte(pmtPID>>8), byte(pmtPID & 0xFF),
		0x00, 0x00, 0x00, 0x00,
	})
	descriptor := append([]byte{0x05, byte(len(ingestCanary))}, ingestCanary...)
	es := append([]byte{0x02, 0xE0 | byte(esPID>>8), byte(esPID & 0xFF), 0xF0, byte(len(descriptor))}, descriptor...)
	body := append([]byte{
		0x00, 0x01, 0xC1, 0x00, 0x00,
		0xE0 | byte(esPID>>8), byte(esPID & 0xFF), 0xF0, 0x00,
	}, es...)
	pmt := tsSection(0x02, append(body, 0x00, 0x00, 0x00, 0x00))
	return append(tsPSIPacket(0, pat), tsPSIPacket(pmtPID, pmt)...)
}

// The four errors a refused streamid earns name the rule and never the value
// (dev-734): the door logs them whole, so a value in one is a value in node.log.
func TestTheSRTRoutingErrorsDoNotQuoteTheStreamID(t *testing.T) {
	for _, streamID := range []string{
		ingestCanary,
		"srt-in/main/" + ingestCanary,
		"#!::r=#!::" + ingestCanary + "/x",
	} {
		if _, err := parseStreamID(streamID); err == nil {
			t.Errorf("parseStreamID(%q) accepted it", streamID)
		} else {
			assertNoCanary(t, "parseStreamID's error", err.Error())
		}
	}

	door := &SRTDoor{options: SRTDoorOptions{Declares: canaryDeclares}}
	for _, route := range []SRTRoute{
		{Channel: ingestCanary, Input: "main"},
		{Channel: "srt-in", Input: ingestCanary},
	} {
		if _, err := door.undeclared(route); err != nil {
			assertNoCanary(t, "the route lookup's error", err.Error())
		}
	}
	if _, err := (&SRTDoor{}).undeclared(SRTRoute{Channel: ingestCanary, Input: ingestCanary}); err != nil {
		assertNoCanary(t, "the error of a door that cannot read the document", err.Error())
	}
}
