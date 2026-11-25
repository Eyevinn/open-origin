package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/codecs"
	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is #781 (#750 item 2, decided (a)): a key rotated live ends the
// sessions admitted with the old one.
//
// The operator's remedy for a leaked contribution key is the runbook's: rewrite
// the key file behind the same reference and send SIGHUP. Before the fix the
// reload installed the new key for the next handshake only, nothing visited the
// session already admitted, and the channel was planned unchanged, because its
// hash folds the reference and not the value. So the leaked-key publisher stayed
// on air, and the encoder holding the new key was refused, as a republish on SRT
// and on eRTMP's default "refuse".
//
// Each test is the probe that measured it, inverted: a session admitted with the
// old key writes until the rotation is applied, and must then fail within
// rotationBound; a peer with the new key must then be admitted. A generation that
// rotates nothing must cut nothing, which each test asserts first.
//
// internal/ingest's keyrotation_test.go (same basename) holds the door mechanics
// a real peer cannot pin down: a stalled close and a connection queued on demand.

// rotationBound is how long the old-key session's writes may go on succeeding
// once the generation that rotated its key has been applied. The close is
// asynchronous (it must not block the install, #751), so the bound is the
// close's own latency and a peer's noticing it, on loopback.
const rotationBound = 3 * time.Second

// rotatedSaid is what the node says for an input whose session it cut.
const rotatedSaid = "key rotated, session closed"

// rotatedWouldSay is what a dry run says for the same input: it cuts nothing,
// so it says what applying the document would do.
const rotatedWouldSay = "key rotated: applying this would close the session"

// requireRotationSaid fails the test unless the generation that rotated a key,
// committed by a reload or a transaction, logged rotatedSaid under its own line:
// not under the line for a reference the next start will refuse, which a
// rotation is not.
func requireRotationSaid(t *testing.T, said string) {
	t.Helper()
	if !strings.Contains(said, "msg=\""+rotatedSaid+"\"") {
		t.Errorf("the generation that rotated the key does not log %q under its own line:\n%s", rotatedSaid, said)
	}
	if strings.Contains(said, monitor.UnreadableUnchangedSecret) {
		t.Errorf("the rotation is logged as something the next start will refuse:\n%s", said)
	}
}

// dryRunRotation is a dry run of the document as it is, once its key file has
// been rewritten: it must answer what applying it would do, and cut nothing.
func (n *reapplyNode) dryRunRotation(t *testing.T, failed <-chan time.Time) {
	t.Helper()
	response := httptest.NewRecorder()
	n.control.ServeHTTP(response, n.request(t, http.MethodPost, "/api/config/validate", string(n.file(t))))
	if response.Code != http.StatusOK {
		t.Fatalf("the dry run = %d: %s", response.Code, response.Body)
	}
	if body := response.Body.String(); !strings.Contains(body, rotatedWouldSay) || strings.Contains(body, rotatedSaid) {
		t.Errorf("the dry run of a rotation does not say %q, or says a session was closed:\n%s", rotatedWouldSay, body)
	}
	requireStillWriting(t, failed, "a dry run of the rotation")
}

func TestAnSRTKeyRotatedLiveEndsTheSessionAdmittedWithTheOldKey(t *testing.T) {
	const oldKey, newKey = "the-leaked-srt-passphrase", "the-rotated-srt-passphrase"
	const steadyKey = "the-steady-srt-passphrase"
	t.Setenv("OPEN_ORIGIN_TEST_SRT_STEADY_KEY", steadyKey)
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			channel := fmt.Sprintf("rotsrt%d", time.Now().UnixNano())
			steady := channel + "steady"
			keyFile := writeStreamKeyFile(t, oldKey)
			node := newReapplyNode(t, reapplyRig{
				document: srtReapplyDocument(t) + "\nchannels: " + channel + ": " + srtChannel(fmt.Sprintf(
					`transport: "srt", mode: "listener", streamid: "%s/hi", passphraseRef: file: %q`,
					channel, keyFile)) + "\nchannels: " + steady + ": " +
					srtChannel(srtListenerAddress(steady, "OPEN_ORIGIN_TEST_SRT_STEADY_KEY")) + "\n",
				srt: true,
			})
			startSRTListener(t, channel)
			startSRTListener(t, steady)
			leaked := admitSRT(t, node.door, channel, oldKey)
			failed := keepWriting(t, func(p []byte) error { _, err := leaked.Write(p); return err })
			// Another input on the same door, whose key nothing rotates.
			unrotated := admitSRT(t, node.door, steady, steadyKey)
			steadyFailed := keepWriting(t, func(p []byte) error { _, err := unrotated.Write(p); return err })

			said := node.rotate(t, arrival, 2)
			requireStillWriting(t, failed, "a generation that rotated no key")
			if strings.Contains(said, rotatedSaid) {
				t.Errorf("a generation that rotated no key says a session was cut:\n%s", said)
			}

			if err := os.WriteFile(keyFile, []byte(newKey+"\n"), 0o600); err != nil {
				t.Fatalf("rotating the key file: %v", err)
			}
			node.dryRunRotation(t, failed)
			said = node.rotate(t, arrival, 3)
			requireWritesFail(t, failed, "the srt session admitted with the rotated-out key")
			requireRotationSaid(t, said)
			if strings.Contains(said, "channels."+steady+".") {
				t.Errorf("the generation names the input whose key did not change:\n%s", said)
			}

			began := time.Now()
			admitSRT(t, node.door, channel, newKey)
			t.Logf("a dial with the new key was admitted %s after the old session ended",
				time.Since(began).Round(time.Millisecond))
			requireStillWriting(t, steadyFailed, "another input's key was rotated")
			for _, secret := range []string{oldKey, newKey, steadyKey} {
				if strings.Contains(node.log.String(), secret) || strings.Contains(said, secret) {
					t.Errorf("a key is in the node's log or its answer (OPS-5):\n%s", node.log)
				}
			}
		})
	}
}

// startSRTListener starts channel's SRT listener input "hi", whose first dial
// registers its route on the node's door.
func startSRTListener(t *testing.T, channel string) {
	t.Helper()
	startSRTBranch(t, channel, ingest.Address{
		Transport: ingest.TransportSRT, Mode: ingest.SRTModeListener, StreamID: channel + "/hi",
	})
}

// admitSRT dials channel's input "hi" with key until the door admits the dial,
// which it does once the branch has registered the route, and fails the test if
// it never does.
func admitSRT(t *testing.T, door *ingest.SRTDoor, channel, key string) srt.Conn {
	t.Helper()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(20 * time.Millisecond) {
		conn, err := dialSRT(door, channel, key)
		if err == nil {
			t.Cleanup(func() { _ = conn.Close() })
			return conn
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the door never admitted a dial to %s: %v", channel, err)
		}
	}
}

func TestAnERTMPStreamKeyRotatedLiveEndsThePublishAdmittedWithTheOldKey(t *testing.T) {
	const oldKey, newKey, steadyKey = "the-leaked-stream-key", "the-rotated-stream-key", "the-steady-stream-key"
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_STEADY_KEY", steadyKey)
	for i, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
			// The arrival's index keeps the two parallel subtests' apps apart: the
			// eRTMP router is the process's, and a darwin clock read in the same
			// microsecond would give both the one route (#2308).
			app := fmt.Sprintf("rotrtmp%d%d", i, time.Now().UnixNano())
			steady := app + "steady"
			keyFile := writeStreamKeyFile(t, oldKey)
			node := newReapplyNode(t, reapplyRig{
				document: ertmpReapplyDocument(t, map[string]string{
					app:    fmt.Sprintf("file: %q", keyFile),
					steady: `env: "OPEN_ORIGIN_TEST_RTMP_STEADY_KEY"`,
				}),
				rtmp: true,
			})
			startERTMPBranch(t, app)
			startERTMPBranch(t, steady)
			failed := keepWriting(t, publishH264(t, node.rtmp+"/"+app+"#"+oldKey))
			// Another input on the same door, whose key nothing rotates.
			steadyFailed := keepWriting(t, publishH264(t, node.rtmp+"/"+steady+"#"+steadyKey))

			said := node.rotate(t, arrival, 2)
			requireStillWriting(t, failed, "a generation that rotated no key")
			if strings.Contains(said, rotatedSaid) {
				t.Errorf("a generation that rotated no key says a session was cut:\n%s", said)
			}

			if err := os.WriteFile(keyFile, []byte(newKey+"\n"), 0o600); err != nil {
				t.Fatalf("rotating the key file: %v", err)
			}
			node.dryRunRotation(t, failed)
			said = node.rotate(t, arrival, 3)
			requireWritesFail(t, failed, "the rtmp publish admitted with the rotated-out key")
			requireRotationSaid(t, said)
			if strings.Contains(said, "channels."+steady+".") {
				t.Errorf("the generation names the input whose key did not change:\n%s", said)
			}

			node.requireRouted(t, app, newKey)
			requireStillWriting(t, steadyFailed, "another input's key was rotated")
			for _, secret := range []string{oldKey, newKey, steadyKey} {
				if strings.Contains(node.log.String(), secret) || strings.Contains(said, secret) {
					t.Errorf("a key is in the node's log or its answer (OPS-5):\n%s", node.log)
				}
			}
		})
	}
}

// TestARotatedDoorWideStreamKeyEndsEveryPublishThatFallsBackToIt is the door's
// listeners.rtmp.streamKeyRef, which applies on reload: rotating it ends the
// publish of every input that falls back to it, and of no input with a key of
// its own.
func TestARotatedDoorWideStreamKeyEndsEveryPublishThatFallsBackToIt(t *testing.T) {
	const oldKey, newKey, ownKey = "the-leaked-door-key", "the-rotated-door-key", "an-inputs-own-stream-key"
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_OWN_KEY", ownKey)
	stamp := time.Now().UnixNano()
	first, second, own := fmt.Sprintf("fallsa%d", stamp), fmt.Sprintf("fallsb%d", stamp), fmt.Sprintf("own%d", stamp)
	keyFile := writeStreamKeyFile(t, oldKey)
	document := reapplyDocument + fmt.Sprintf(
		"\nlisteners: rtmp: {host: \"127.0.0.1\", port: %d, streamKeyRef: file: %q}\n", freePort(t), keyFile)
	for _, app := range []string{first, second} {
		document += fmt.Sprintf(`
channels: %[1]s: inputs: hi: {
	address: {transport: "ertmp", app: "%[1]s"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`, app)
	}
	document += fmt.Sprintf(`
channels: %[1]s: inputs: hi: {
	address: {transport: "ertmp", app: "%[1]s", streamKeyRef: env: "OPEN_ORIGIN_TEST_RTMP_OWN_KEY"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`, own)
	node := newReapplyNode(t, reapplyRig{document: document, rtmp: true})
	failed := map[string]<-chan time.Time{}
	for app, key := range map[string]string{first: oldKey, second: oldKey, own: ownKey} {
		startERTMPBranch(t, app)
		failed[app] = keepWriting(t, publishH264(t, node.rtmp+"/"+app+"#"+key))
	}

	if err := os.WriteFile(keyFile, []byte(newKey+"\n"), 0o600); err != nil {
		t.Fatalf("rotating the door's key file: %v", err)
	}
	said := node.rotate(t, "SIGHUP", 2)
	requireWritesFail(t, failed[first], "the first publish on the rotated door key")
	requireWritesFail(t, failed[second], "the second publish on the rotated door key")
	requireRotationSaid(t, said)
	for _, app := range []string{first, second} {
		if !strings.Contains(said, "channels."+app+".inputs.hi") {
			t.Errorf("the generation does not name %s, which falls back to the rotated key:\n%s", app, said)
		}
	}
	if strings.Contains(said, "channels."+own+".") {
		t.Errorf("the generation names the input with a key of its own:\n%s", said)
	}
	requireStillWriting(t, failed[own], "the door's key was rotated, which it does not use")
	node.requireRouted(t, first, newKey)
}

// startERTMPBranch starts the branch internal/channel would build for app's
// eRTMP input "hi", whose first dial registers the route the door hands a
// publish to.
func startERTMPBranch(t *testing.T, app string) {
	t.Helper()
	units, _, err := ingest.Composite(ingest.CompositeOptions{
		Channel: api.ChannelID(app), Clock: timing.SystemClock{}, Heartbeat: time.Hour,
		Inputs: []ingest.InputSpec{{
			Name:    "hi",
			Address: ingest.Address{Transport: ingest.TransportERTMP, App: app},
			Tracks:  []demux.TrackBinding{{ID: "v1", Kind: demux.KindVideo}},
			Limits:  demux.DefaultLimits(), Timescale: ingest.ERTMPTimescale,
		}},
	})(t.Context())
	if err != nil {
		t.Fatalf("starting the branch: %v", err)
	}
	go func() {
		for range units {
		}
	}()
}

// requireRouted publishes key to app and fails the test unless the door routes
// it to app's input.
func (n *reapplyNode) requireRouted(t *testing.T, app, key string) {
	t.Helper()
	before := len(n.log.String())
	began := time.Now()
	keepWriting(t, publishH264(t, n.rtmp+"/"+app+"#"+key))
	for deadline := began.Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		logged := n.log.String()[before:]
		if strings.Contains(logged, "an rtmp publish was routed to an input") &&
			strings.Contains(logged, "input="+app+"/hi") {
			t.Logf("a publish with the new key was routed %s after the old one ended",
				time.Since(began).Round(time.Millisecond))
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("a publish with the new key was never routed once the old one ended:\n%s", logged)
		}
	}
}

// rotate applies a generation the way arrival says, with the document as it
// is, and returns what the node said about it: its log since, and the
// transaction's answer. want is the generation it must leave the node at.
func (n *reapplyNode) rotate(t *testing.T, arrival string, want uint64) string {
	t.Helper()
	before := len(n.log.String())
	var body string
	if arrival == "SIGHUP" {
		n.supervision.reapply()
	} else {
		response := n.put(t, fmt.Sprintf(`{heartbeatInterval: "%dh"}`, want))
		if response.Code != 200 {
			t.Fatalf("the transaction = %d: %s", response.Code, response.Body)
		}
		body = response.Body.String()
	}
	if generation := n.configs.Generation(); generation != want {
		t.Fatalf("the %s left generation %d, want %d:\n%s", arrival, generation, want, n.log)
	}
	return n.log.String()[before:] + body
}

// keepWriting calls write every 10 ms until it fails or the test ends, and
// returns a channel that is sent the instant of the first failure.
func keepWriting(t *testing.T, write func([]byte) error) <-chan time.Time {
	t.Helper()
	failed := make(chan time.Time, 1)
	payload := nullPackets()
	ctx := t.Context()
	go func() {
		for ctx.Err() == nil {
			if err := write(payload); err != nil {
				failed <- time.Now()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return failed
}

// requireStillWriting fails the test if the session's writes fail within a
// rotation bound of now.
func requireStillWriting(t *testing.T, failed <-chan time.Time, after string) {
	t.Helper()
	select {
	case <-failed:
		t.Fatalf("the session's writes failed after %s", after)
	case <-time.After(rotationBound):
	}
}

// requireWritesFail fails the test unless the session's writes fail within
// rotationBound of now.
func requireWritesFail(t *testing.T, failed <-chan time.Time, session string) {
	t.Helper()
	began := time.Now()
	select {
	case at := <-failed:
		t.Logf("%s failed its first write %s after the generation was applied", session,
			at.Sub(began).Round(time.Millisecond))
	case <-time.After(rotationBound):
		t.Fatalf("%s still writes %s after its key was rotated and the generation applied", session, rotationBound)
	}
}

// nullPackets is one SRT message of seven MPEG-TS null packets: a payload the
// demux reads and drops, so a session lives on it.
func nullPackets() []byte {
	packet := make([]byte, 188)
	packet[0], packet[1], packet[2], packet[3] = 0x47, 0x1f, 0xff, 0x10
	return bytes.Repeat(packet, 7)
}

// publishH264 publishes AVC to target, retrying while the door has no route
// for it yet, and returns the write keepWriting calls: one frame per call.
func publishH264(t *testing.T, target string) func([]byte) error {
	t.Helper()
	parsed, err := url.Parse("rtmp://" + target)
	if err != nil {
		t.Fatalf("parsing the publish target: %v", err)
	}
	var client *gortmplib.Client
	for attempt := 0; client == nil; attempt++ {
		ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
		client = &gortmplib.Client{URL: parsed, Publish: true}
		err := client.Initialize(ctx)
		cancel()
		if err != nil {
			client = nil
			if attempt == 50 {
				t.Fatalf("the publish never connected: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	t.Cleanup(client.Close)
	video := &gortmplib.Track{Codec: &codecs.H264{SPS: testSPS, PPS: testPPS}}
	writer := &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{video}}
	if err := writer.Initialize(); err != nil {
		t.Fatalf("initialising the publish: %v", err)
	}
	frame := 0
	return func([]byte) error {
		at := time.Duration(frame) * 40 * time.Millisecond
		nal := append([]byte{0x41}, bytes.Repeat([]byte{byte(frame)}, 24)...)
		if frame == 0 {
			nal[0] = 0x65
		}
		frame++
		return writer.WriteH264(video, at, at, [][]byte{nal})
	}
}
