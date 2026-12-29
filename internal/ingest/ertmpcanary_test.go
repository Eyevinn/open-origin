package ingest

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/amf0"
	"github.com/bluenviron/gortmplib/pkg/codecs"
	"github.com/bluenviron/gortmplib/pkg/message"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// The eRTMP door's canary conformance table (dev-734, OPS-5, dev-604): no refusal
// writes an app, tcUrl, flashVer or stream key the document does not declare.
// The commands are spoken by hand so a row can choose every string a peer
// chooses. The canary and the every-reason check are canary_test.go's.

// ertmpCommands speaks an RTMP client's commands by hand, so a row can choose
// every string a peer chooses: the app, the tcUrl, the flashVer, the codec list
// and the stream name, which is the stream key on a publish.
type ertmpCommands struct {
	app, tcURL, flashVer string
	fourCCs              []string
	action, key          string
}

// send speaks the commands, and stops after the connect when the door is
// expected to refuse it there.
func (c ertmpCommands) send(t *testing.T, addr net.Addr) {
	t.Helper()
	session := handshakeRTMP(t, addr)
	command := func(chunk byte, stream uint32, name string, id int, arguments ...any) {
		t.Helper()
		if err := session.Write(&message.CommandAMF0{
			ChunkStreamID: chunk, MessageStreamID: stream, Name: name, CommandID: id, Arguments: arguments,
		}); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	result := func(id int) {
		t.Helper()
		for {
			read, err := session.Read()
			if err != nil {
				t.Fatalf("waiting for the result of command %d: %v", id, err)
			}
			if reply, ok := read.(*message.CommandAMF0); ok && reply.CommandID == id {
				return
			}
		}
	}

	connect := amf0.Object{
		{Key: "app", Value: c.app},
		{Key: "flashVer", Value: c.flashVer},
		{Key: "tcUrl", Value: c.tcURL},
		{Key: "objectEncoding", Value: float64(0)},
	}
	if len(c.fourCCs) > 0 {
		list := make(amf0.StrictArray, 0, len(c.fourCCs))
		for _, name := range c.fourCCs {
			list = append(list, name)
		}
		connect = append(connect, amf0.ObjectEntry{Key: "fourCcList", Value: list})
	}
	command(3, 0, "connect", 1, connect)
	if len(c.fourCCs) > 0 {
		return
	}
	result(1)
	command(3, 0, "createStream", 2, nil)
	result(2)
	command(4, 0x1000000, c.action, 3, nil, c.key)
}

// TestNoERTMPRefusalWritesAStringItDoesNotDeclare is the eRTMP door's canary
// conformance table (dev-734, OPS-5).
//
// The stream key is the credential, and an encoder puts it in the app as
// readily as in the key field; the tcUrl and the flashVer are the connect's
// other strings. dev-604 made each refusal name the app only when an input
// declares it and never quote the path, and this table is what holds that for
// every reason the door refuses under, its limiter's included.
//
// A publisher reaped for idling or refused as a republish was admitted by a
// declared app and key, so the strings left for it to choose are the connect's;
// one refused at the limiter has sent nothing but bytes.
func TestNoERTMPRefusalWritesAStringItDoesNotDeclare(t *testing.T) {
	const key = "the-key"
	connect := func(addr, flashVer string, action, streamKey string) ertmpCommands {
		return ertmpCommands{app: "live", tcURL: "rtmp://" + addr + "/live", flashVer: flashVer,
			action: action, key: streamKey}
	}
	// raw dials the door and writes the canary where the RTMP handshake goes:
	// a refusal at the limiter is made before a byte is read, so those bytes are
	// all a peer has chosen.
	// The first byte is RTMP's version 3, so a handshake reads on rather than
	// stopping at a version it does not speak.
	raw := func(t *testing.T, addr net.Addr, repeat int) net.Conn {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr.String(), 5*time.Second)
		if err != nil {
			t.Fatalf("dialling the door: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if repeat > 0 {
			_, _ = conn.Write(append([]byte{0x03}, strings.Repeat(ingestCanary, repeat)...))
		}
		return conn
	}
	rows := []struct {
		name, reason string
		limits       Limits
		// commands, given the door's address, is what the peer says.
		commands func(addr string) ertmpCommands
		// act, when set, replaces commands.
		act func(t *testing.T, rig *ertmpRig)
		// want is the line the door writes after it has counted the refusal.
		want string
		// draining is a node that has begun to drain.
		draining bool
	}{
		{name: "a wrong stream key", reason: RefusedStreamKey, want: "stream key matches no input",
			commands: func(addr string) ertmpCommands {
				return connect(addr, ingestCanary, "publish", ingestCanary)
			}},
		{name: "a key pasted into the app", reason: RefusedStreamKey, want: "stream key matches no input",
			commands: func(addr string) ertmpCommands {
				return ertmpCommands{app: "live/" + ingestCanary, tcURL: "rtmp://" + addr + "/live/" + ingestCanary,
					flashVer: ingestCanary, action: "publish", key: "stream"}
			}},
		{name: "a key with no app", reason: RefusedRoute, want: "not an app and a stream key",
			commands: func(addr string) ertmpCommands {
				return ertmpCommands{tcURL: "rtmp://" + addr, flashVer: ingestCanary, action: "publish", key: ingestCanary}
			}},
		{name: "a play of the publish URL", reason: RefusedPlay, want: "refused a play",
			commands: func(addr string) ertmpCommands {
				return connect(addr, ingestCanary, "play", ingestCanary)
			}},
		{name: "a codec this build cannot carry, at connect", reason: RefusedUnsupportedCodec,
			want: "declared a codec this build cannot carry",
			commands: func(addr string) ertmpCommands {
				return ertmpCommands{app: "live", tcURL: "rtmp://" + addr + "/live", flashVer: ingestCanary,
					fourCCs: []string{"av01", ingestCanary}}
			}},
		{name: "a publisher that stops sending", reason: RefusedIdle, want: "reaped a publisher",
			act: func(t *testing.T, rig *ertmpRig) {
				connect(rig.listener.Addr().String(), ingestCanary, "publish", key).send(t, rig.listener.Addr())
				ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
				defer cancel()
				if open, err := rig.open(ctx); err == nil {
					_ = produceUntilERTMPFails(t, open, 10*time.Second)
					_ = open.close()
				}
			}},
		{name: "a second publisher on a held input", reason: RefusedRepublish, want: "the rtmp door refused a publish",
			act: func(t *testing.T, rig *ertmpRig) {
				go func() {
					_ = publishERTMP(t, rig.listener.Addr(), "live", key, ertmpFeed{frames: 400, stepMS: 40})
				}()
				open, err := rig.open(t.Context())
				if err != nil {
					t.Fatalf("awaiting the incumbent: %v", err)
				}
				t.Cleanup(func() { _ = open.close() })
				drainERTMP(t, open, 5)
				connect(rig.listener.Addr().String(), ingestCanary, "publish", key).send(t, rig.listener.Addr())
			}},
		{name: "a publish while the node drains", reason: RefusedDraining, draining: true,
			want: "refused a publish because the node is draining",
			commands: func(addr string) ertmpCommands {
				return connect(addr, ingestCanary, "publish", ingestCanary)
			}},
		{name: "over the connection bound", reason: RefusedConnections, want: "refused a connection",
			limits: Limits{Connections: 1},
			act: func(t *testing.T, rig *ertmpRig) {
				raw(t, rig.listener.Addr(), 0)
				raw(t, rig.listener.Addr(), 1)
			}},
		{name: "over the attempt bound", reason: RefusedAttempts, want: "refused a connection",
			limits: Limits{AttemptsPerMinute: 1},
			act: func(t *testing.T, rig *ertmpRig) {
				_ = raw(t, rig.listener.Addr(), 0).Close()
				raw(t, rig.listener.Addr(), 1)
			}},
		{name: "over the byte bound", reason: RefusedBytes, want: "handshake did not complete",
			limits: Limits{BytesPerSecond: 1024},
			act: func(t *testing.T, rig *ertmpRig) {
				raw(t, rig.listener.Addr(), 2048/len(ingestCanary))
			}},
	}

	covered := map[string]bool{}
	for _, row := range rows {
		covered[row.reason] = true
		t.Run(row.name, func(t *testing.T) {
			lines := &ertmpLogCapture{}
			rig := newERTMPRigWith(t, ertmpRigOptions{
				app: "live", key: key, republish: "refuse", capture: lines, idleTimeout: ertmpIdleBound,
				tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
				limits: row.limits, draining: func() bool { return row.draining },
			})
			if row.act != nil {
				row.act(t, rig)
			} else {
				row.commands(rig.listener.Addr().String()).send(t, rig.listener.Addr())
			}
			waitForERTMPRefusal(t, rig, TransportERTMP+"/"+row.reason)
			waitForLogLine(t, lines, row.want)
			assertNoCanary(t, "the rtmp door's log", lines.text())
		})
	}

	// The track gate, which refuses once the publish is bound, on the branch's
	// goroutine: the publisher was admitted by a declared app and key, so what
	// is left for it to choose is the media, and the canary rides in the
	// parameter sets wherever the gate reads them.
	canaryPPS := append(slices.Clone(ertmpTestPPS), ingestCanary...)
	for _, gate := range []struct {
		name, reason string
		tracks       []*gortmplib.Track
		want         string
	}{
		{name: "a second stream of a kind", reason: RefusedTracks, want: "more than one stream of a kind",
			tracks: []*gortmplib.Track{
				{Codec: &codecs.H264{SPS: ertmpTestSPS, PPS: ertmpTestPPS}},
				{Codec: &codecs.H264{SPS: ertmpTestSPS, PPS: canaryPPS}},
			}},
		{name: "a sequence header no reader here can use", reason: RefusedInitUnpackageable,
			want: "sequence header this build cannot carry",
			tracks: []*gortmplib.Track{
				{Codec: &codecs.H265{SPS: append([]byte{0x42, 0x01}, ingestCanary...),
					PPS: append([]byte{0x44, 0x01}, ingestCanary...)}},
			}},
		// A codec struct carries no string a peer chose; the row is here so the
		// gate's line is read at all.
		{name: "a codec this build cannot carry, on air", reason: RefusedUnsupportedCodec,
			want: "sends a codec this build cannot carry", tracks: []*gortmplib.Track{{Codec: &codecs.VP9{}}}},
	} {
		covered[gate.reason] = true
		t.Run(gate.name, func(t *testing.T) {
			lines := &ertmpLogCapture{}
			refusals := &ertmpRefusalCounter{}
			b := newBranch(CompositeOptions{
				Channel: "one", Clock: timing.NewScriptedClock(epoch), Heartbeat: time.Hour,
			}, InputSpec{
				Name:    "main",
				Address: Address{Transport: TransportERTMP, App: "live"},
				Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
			}, slog.New(lines.handler()), dialERTMP)
			producer := &ertmpProducer{branch: b, clock: b.options.Clock, publisher: &ertmpPublisher{
				peer: "10.1.2.3", refused: func(reason string) { refusals.DoorRefused(TransportERTMP, reason) },
			}}
			err := producer.bind(gate.tracks)
			if err == nil {
				t.Fatal("the publish was admitted")
			}
			if got := refusals.counted(); !slices.Contains(got, TransportERTMP+"/"+gate.reason) {
				t.Fatalf("the gate counted %v, want %s", got, gate.reason)
			}
			assertNoCanary(t, "the refusal", err.Error())
			waitForLogLine(t, lines, gate.want)
			assertNoCanary(t, "the branch's log", lines.text())
		})
	}

	assertEveryReasonHasARow(t, "ertmp.go", covered)
}
