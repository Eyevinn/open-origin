package ingest

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib/pkg/amf0"
	"github.com/bluenviron/gortmplib/pkg/bytecounter"
	"github.com/bluenviron/gortmplib/pkg/handshake"
	"github.com/bluenviron/gortmplib/pkg/message"
)

// A refused play logs the app and never the stream name (#504, OPS-5).
//
// The shape is an encoder pointed at the door in play mode with its publish
// URL, so the name it plays is the stream key. gortmplib's own player cannot
// reach this refusal — it declares a fourCcList naming four codecs this build
// refuses, so the connect gate answers first (TestAPlayOnTheContributionDoorIsRefused)
// — and this client therefore speaks the connect, createStream and play
// commands itself, declaring no list, which is what an ffmpeg player sends.
func TestARefusedPlayLogsTheAppAndNeverTheStreamKey(t *testing.T) {
	const secret = "sk-play-4f9c2e71"
	var lines ertmpLogCapture
	rig := newERTMPRigWithLog(t, "live", secret, "refuse", nil, &lines)

	playWithoutACodecList(t, rig.listener.Addr(), "live", secret)
	waitForERTMPRefusal(t, rig, "ertmp/"+RefusedPlay)

	text := lines.text()
	if !strings.Contains(text, "refused a play") || !strings.Contains(text, "app=live") {
		t.Errorf("the play refusal does not name the app; the log is:\n%s", text)
	}
	if strings.Contains(text, secret) {
		t.Errorf("the play refusal log contains the stream key; a credential never reaches a log line (OPS-5)\n%s",
			text)
	}
}

// playWithoutACodecList opens an RTMP session and plays app/key, declaring no
// fourCcList. It returns once the play command is written: the door's answer
// is the refusal the caller waits for, not something this client reads.
func playWithoutACodecList(t *testing.T, addr net.Addr, app, key string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr.String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dialling the door: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	counted := bytecounter.NewReadWriter(conn)
	if _, _, err := handshake.DoClient(counted, false, false); err != nil {
		t.Fatalf("the handshake: %v", err)
	}
	session := message.NewReadWriter(counted, counted, false)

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
				if reply.Name != "_result" {
					t.Fatalf("command %d was answered %q", id, reply.Name)
				}
				return
			}
		}
	}

	command(3, 0, "connect", 1, amf0.Object{
		{Key: "app", Value: app},
		{Key: "flashVer", Value: "LNX 9,0,124,2"},
		{Key: "tcUrl", Value: "rtmp://" + addr.String() + "/" + app},
		{Key: "objectEncoding", Value: float64(0)},
	})
	result(1)
	command(3, 0, "createStream", 2, nil)
	result(2)
	command(4, 0x1000000, "play", 3, nil, key)
}
