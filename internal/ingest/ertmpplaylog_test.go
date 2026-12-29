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

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// A refused play logs the app and never the stream name (dev-504, OPS-5).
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
	waitForLogLine(t, &lines, "refused a play")

	text := lines.text()
	if !strings.Contains(text, "refused a play") || !strings.Contains(text, "app=live") {
		t.Errorf("the play refusal does not name the app; the log is:\n%s", text)
	}
	if strings.Contains(text, secret) {
		t.Errorf("the play refusal log contains the stream key; a credential never reaches a log line (OPS-5)\n%s",
			text)
	}
}

// A publish whose path is not an app and a stream key is refused without the
// path (dev-604, OPS-5). An encoder set to rtmp://host:1935 with no app sends its
// key as the only path element, and splitPublishPath's error quotes the path.
func TestARefusedPublishPathNeverLogsTheStreamKey(t *testing.T) {
	const secret = "sk-path-7d1e04b9"
	var lines ertmpLogCapture
	rig := newERTMPRigWithLog(t, "live", secret, "refuse", nil, &lines)

	actWithoutACodecList(t, rig.listener.Addr(), "", "rtmp://"+rig.listener.Addr().String(), "publish", secret)
	waitForERTMPRefusal(t, rig, "ertmp/"+RefusedRoute)
	waitForLogLine(t, &lines, "not an app and a stream key")

	text := lines.text()
	if !strings.Contains(text, "not an app and a stream key") {
		t.Errorf("the path refusal was not logged; the log is:\n%s", text)
	}
	if strings.Contains(text, secret) {
		t.Errorf("the path refusal log contains the stream key; a credential never reaches a log line (OPS-5)\n%s",
			text)
	}
}

// A publish whose URL does not parse is not accepted, and the line that says so
// carries none of the URL (dev-604, OPS-5): url.Parse's error quotes the tcUrl and
// the key, and a key with an invalid % escape is what makes it fail.
func TestAnUnparseablePublishURLNeverLogsTheStreamKey(t *testing.T) {
	const secret = "sk-escape-3a8f%zz"
	var lines ertmpLogCapture
	rig := newERTMPRigWithLog(t, "live", "the-key", "refuse", nil, &lines)

	actWithoutACodecList(t, rig.listener.Addr(), "live", "rtmp://"+rig.listener.Addr().String()+"/live",
		"publish", secret)
	waitForLogLine(t, &lines, "was not accepted")

	text := lines.text()
	for _, leak := range []string{"sk-escape", "%zz"} {
		if strings.Contains(text, leak) {
			t.Errorf("the log contains %q of the stream key; a credential never reaches a log line (OPS-5)\n%s",
				leak, text)
		}
	}
}

// A connect the library cannot use is logged without the command (dev-604,
// OPS-5). gortmplib's error for a connect with no app field formats the whole
// command with %+v, and the tcUrl in it carries a key an encoder pasted into
// the URL.
func TestAMalformedConnectNeverLogsTheStreamKey(t *testing.T) {
	const secret = "sk-connect-51c0e9aa"
	var lines ertmpLogCapture
	rig := newERTMPRigWithLog(t, "live", "the-key", "refuse", nil, &lines)

	session := handshakeRTMP(t, rig.listener.Addr())
	if err := session.Write(&message.CommandAMF0{
		ChunkStreamID: 3, Name: "connect", CommandID: 1, Arguments: []any{amf0.Object{
			{Key: "tcUrl", Value: "rtmp://" + rig.listener.Addr().String() + "/live/" + secret},
		}},
	}); err != nil {
		t.Fatalf("writing the connect: %v", err)
	}
	waitForLogLine(t, &lines, "handshake did not complete")

	text := lines.text()
	if !strings.Contains(text, "invalid connect command") {
		t.Errorf("the line lost the library's own words for the fault; the log is:\n%s", text)
	}
	if strings.Contains(text, secret) {
		t.Errorf("the handshake log contains the stream key; a credential never reaches a log line (OPS-5)\n%s",
			text)
	}
}

// An app no input declares is not named (dev-604, OPS-5). An encoder with its key
// pasted into the URL and a stream name in the key field presents the app
// "live/KEY", and both refusals that name the app would have logged it.
func TestAnUndeclaredAppIsNeverLoggedByValue(t *testing.T) {
	const secret = "sk-app-0b7d2f63"
	for _, action := range []struct{ name, counted string }{
		{"play", RefusedPlay},
		{"publish", RefusedStreamKey},
	} {
		t.Run(action.name, func(t *testing.T) {
			var lines ertmpLogCapture
			rig := newERTMPRigWithLog(t, "live", secret, "refuse", nil, &lines)

			actWithoutACodecList(t, rig.listener.Addr(), "live/"+secret,
				"rtmp://"+rig.listener.Addr().String()+"/live/"+secret, action.name, "stream")
			waitForERTMPRefusal(t, rig, "ertmp/"+action.counted)
			waitForLogLine(t, &lines, undeclaredApp)

			text := lines.text()
			if !strings.Contains(text, undeclaredApp) {
				t.Errorf("the refusal does not say the app is undeclared; the log is:\n%s", text)
			}
			if strings.Contains(text, secret) {
				t.Errorf("the refusal log contains the stream key; a credential never reaches a log line (OPS-5)\n%s",
					text)
			}
		})
	}
}

// playWithoutACodecList opens an RTMP session and plays app/key, declaring no
// fourCcList. It returns once the play command is written: the door's answer
// is the refusal the caller waits for, not something this client reads.
func playWithoutACodecList(t *testing.T, addr net.Addr, app, key string) {
	t.Helper()
	actWithoutACodecList(t, addr, app, "rtmp://"+addr.String()+"/"+app, "play", key)
}

// actWithoutACodecList is playWithoutACodecList for either action and any
// tcUrl, so a test can present what an encoder with an empty app field, or a
// key that is not a valid URL escape, really sends.
func actWithoutACodecList(t *testing.T, addr net.Addr, app, tcURL, action, key string) {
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
		{Key: "tcUrl", Value: tcURL},
		{Key: "objectEncoding", Value: float64(0)},
	})
	result(1)
	command(3, 0, "createStream", 2, nil)
	result(2)
	command(4, 0x1000000, action, 3, nil, key)
}

// handshakeRTMP dials the door and completes the RTMP handshake, and nothing
// after it: the session is the caller's to speak on.
func handshakeRTMP(t *testing.T, addr net.Addr) *message.ReadWriter {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr.String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dialling the door: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(testsupport.WaitCap(t)))

	counted := bytecounter.NewReadWriter(conn)
	if _, _, err := handshake.DoClient(counted, false, false); err != nil {
		t.Fatalf("the handshake: %v", err)
	}
	return message.NewReadWriter(counted, counted, false)
}

// waitForLogLine polls the capture until it holds want, on a deadline.
func waitForLogLine(t *testing.T, lines *ertmpLogCapture, want string) {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for !strings.Contains(lines.text(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("the door never logged %q; the log is:\n%s", want, lines.text())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
