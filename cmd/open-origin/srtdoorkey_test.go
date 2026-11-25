package main

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
	t.Setenv("OPEN_ORIGIN_TEST_SRT_DOOR_KEY", key)

	// A channel of its own per run, for the reason the eRTMP idle test gives:
	// the route a branch registers lives in internal/ingest's package-level
	// settings and is withdrawn asynchronously.
	channel := fmt.Sprintf("keyed%d", time.Now().UnixNano())
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(fmt.Sprintf(`
listeners: srt: {port: %[1]d, passphraseRef: env: "OPEN_ORIGIN_TEST_SRT_DOOR_KEY"}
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
	door, _, err := srtDoor(config.NewStore(cfg), timing.NewScriptedClock(srtDoorEpoch),
		monitor.NewHealth(timing.NewScriptedClock(srtDoorEpoch)), slog.New(slog.DiscardHandler), false)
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

	// The input declares no key of its own, so the door's is the one its
	// connections must present.
	requireSRTKey(t, door, channel, key, "on a node whose document declares listeners.srt.passphraseRef; "+
		"the key it resolved never reached the door")
}

// requireSRTKey starts the branch internal/channel would build for channel's
// SRT listener input "hi", whose first dial registers the route on door, and
// then dials that route: an unencrypted dial must be refused as unsecured and a
// dial presenting key admitted (the method
// TestADocumentsSRTDoorKeyRefusesAnUnencryptedDial describes). why is what an
// admitted unencrypted dial means, for the failure.
func requireSRTKey(t *testing.T, door *ingest.SRTDoor, channel, key, why string) {
	t.Helper()

	startSRTBranch(t, channel, ingest.Address{
		Transport: ingest.TransportSRT, Mode: ingest.SRTModeListener, StreamID: channel + "/hi",
	})
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; {
		conn, err := dialSRT(door, channel, "")
		if err == nil {
			_ = conn.Close()
			t.Fatal("the door admitted an unencrypted connection " + why)
		}
		if strings.Contains(err.Error(), srtUnsecured) {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the door never refused an unencrypted dial as unsecured; the last refusal was %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	keyed, err := dialSRT(door, channel, key)
	if err != nil {
		t.Fatalf("the door refused a peer presenting the document's key: %v", err)
	}
	_ = keyed.Close()
}

// srtUnsecured is SRT_REJ_UNSECURE as a refused dial's error spells it: gosrt
// writes the reject code in base 32.
var srtUnsecured = "(" + strconv.FormatInt(int64(srt.REJ_UNSECURE), 32) + ")"

// startSRTBranch starts the branch internal/channel would build for channel's
// SRT input "hi" at address, for the rest of the test. A listener input's first
// dial registers its route on the node's door; a caller's dials its peer.
func startSRTBranch(t *testing.T, channel string, address ingest.Address) {
	t.Helper()

	units, _, err := ingest.Composite(ingest.CompositeOptions{
		Channel: api.ChannelID(channel), Clock: timing.SystemClock{}, Heartbeat: time.Hour,
		Inputs: []ingest.InputSpec{{
			Name:      "hi",
			Address:   address,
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
}

// dialSRT is one peer dialling channel's input "hi" through door.
func dialSRT(door *ingest.SRTDoor, channel, passphrase string) (srt.Conn, error) {
	config := srt.DefaultConfig()
	config.StreamId = channel + "/hi"
	config.Passphrase = passphrase
	return srt.Dial("srt", door.Addr(), config)
}

// The two ways a generation arrives after startup (#450). Each test below runs
// against both, because the defect was that neither refreshed the keys.
var generationArrivals = []string{"SIGHUP", "control API"}

// TestAnSRTInputAddedAfterStartupIsServedItsOwnKey is #450: a channel whose SRT
// listener input declares a passphraseRef, added once the node is running, is
// served that key.
//
// The door here declares no key of its own, which is the case the review named
// as the dangerous one. Before the fix the per-input keys were resolved once, at
// bind, for the channels the node started with; the added input's route was
// missing from them, keyFor fell back to the door's key, and with the door having
// none the encryption check was skipped — an unencrypted peer that knew the
// streamid was admitted to a channel whose document requires a key.
func TestAnSRTInputAddedAfterStartupIsServedItsOwnKey(t *testing.T) {
	const key = "the-late-inputs-own-pre-shared-key"
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Setenv("OPEN_ORIGIN_TEST_SRT_LATE_INPUT_KEY", key)
			node := newReapplyNode(t, reapplyRig{document: srtReapplyDocument(t), srt: true})

			channel := fmt.Sprintf("late%d", time.Now().UnixNano())
			node.requireApplied(t, node.declare(t, arrival, channel,
				srtListenerAddress(channel, "OPEN_ORIGIN_TEST_SRT_LATE_INPUT_KEY")))

			requireSRTKey(t, node.door, channel, key, "to a channel added after startup whose input declares "+
				"passphraseRef, on a door with no key of its own: the input's key was never resolved for it")
			if strings.Contains(node.log.String(), key) {
				t.Errorf("the input's key is in the node's log (OPS-5):\n%s", node.log)
			}
		})
	}
}

// TestAnSRTCallerInputAddedAfterStartupDialsWithItsOwnKey is the caller half of
// #450: a caller-mode input added once the node is running dials its peer with
// its own passphraseRef. A caller reads its key from the installed settings at
// every dial (ingest's dialSRTCaller), so before the fix it dialled with none,
// and a peer that demands one refused it as unsecured.
func TestAnSRTCallerInputAddedAfterStartupDialsWithItsOwnKey(t *testing.T) {
	const key = "the-late-callers-own-pre-shared-key"
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Setenv("OPEN_ORIGIN_TEST_SRT_LATE_CALLER_KEY", key)
			node := newReapplyNode(t, reapplyRig{document: srtReapplyDocument(t), srt: true})
			port, outcomes := keyedSRTPeer(t, key)

			channel := fmt.Sprintf("dialler%d", time.Now().UnixNano())
			node.requireApplied(t, node.declare(t, arrival, channel, fmt.Sprintf(
				`transport: "srt", mode: "caller", host: "127.0.0.1", port: %d, streamid: "%s/hi", `+
					`passphraseRef: env: "OPEN_ORIGIN_TEST_SRT_LATE_CALLER_KEY"`, port, channel)))

			startSRTBranch(t, channel, ingest.Address{
				Transport: ingest.TransportSRT, Mode: ingest.SRTModeCaller,
				Host: "127.0.0.1", Port: port, StreamID: channel + "/hi",
			})
			select {
			case outcome := <-outcomes:
				if outcome != "accepted" {
					t.Errorf("a caller added after startup dialled its peer %s; it was never given its own key",
						outcome)
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("the caller never dialled its peer")
			}
		})
	}
}

// TestAnSRTInputRemovedByAGenerationKeepsItsKeyUntilItHasStopped is the window
// between the swap and the reconcile's stop (#450's review). The generation that
// removes a channel installs its keys before the reconcile runs, and the stop
// that takes the removed input's route off the door runs inside the reconcile.
// Installing the new generation's keys alone at that point took the removed
// input's key away while its route was still registered: keyFor fell back to the
// door's key, the door here has none, and an unencrypted peer was admitted for as
// long as the stop took.
//
// The reconcile is held open on its first plan line — the stop — and the route
// is dialled unencrypted while it is. The route belongs to a branch this test
// started, so it stays registered for the dial whatever the hub does, which is
// the stop's window made as long as the test needs it.
func TestAnSRTInputRemovedByAGenerationKeepsItsKeyUntilItHasStopped(t *testing.T) {
	const key = "the-leaving-inputs-own-pre-shared-key"
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Setenv("OPEN_ORIGIN_TEST_SRT_LEAVING_KEY", key)
			channel := fmt.Sprintf("leaving%d", time.Now().UnixNano())
			base := srtReapplyDocument(t)

			var armed atomic.Bool
			paused, release := make(chan struct{}), make(chan struct{})
			node := newReapplyNode(t, reapplyRig{
				document: base + "\nchannels: " + channel + ": " +
					srtChannel(srtListenerAddress(channel, "OPEN_ORIGIN_TEST_SRT_LEAVING_KEY")) + "\n",
				srt: true,
				trace: func(event hub.TraceEvent) {
					if event.Kind == "reconcile" && armed.CompareAndSwap(true, false) {
						close(paused)
						<-release
					}
				},
			})
			requireSRTKey(t, node.door, channel, key, "to a channel whose input declares passphraseRef at startup")

			armed.Store(true)
			removed := make(chan struct{})
			var response *httptest.ResponseRecorder
			if arrival == "SIGHUP" {
				if err := os.WriteFile(node.path, []byte(base), 0o600); err != nil {
					t.Fatalf("removing the channel by hand: %v", err)
				}
				go func() {
					defer close(removed)
					node.supervision.reapply()
				}()
			} else {
				request := node.request(t, http.MethodDelete, "/api/config/channels/"+channel, "")
				response = httptest.NewRecorder()
				go func() {
					defer close(removed)
					node.control.ServeHTTP(response, request)
				}()
			}
			select {
			case <-paused:
			case <-time.After(testsupport.WaitCap(t)):
				close(release)
				t.Fatalf("the removal never reached its reconcile:\n%s", node.log)
			}

			conn, err := dialSRT(node.door, channel, "")
			close(release)
			<-removed
			switch {
			case err == nil:
				_ = conn.Close()
				t.Error("the door admitted an unencrypted connection to an input that declares passphraseRef " +
					"while the generation removing it was stopping it: its key left the door before its route did")
			case !strings.Contains(err.Error(), srtUnsecured):
				t.Errorf("an unencrypted dial during the stop was refused as %v, want unsecured", err)
			}
			node.requireApplied(t, response)
		})
	}
}

// TestAnSRTInputKeyThatDoesNotResolveRefusesTheGeneration is the other half of
// #450's fix: a reference that cannot be read refuses the generation before the
// swap, the way srtPassphrases' error refuses a startup, and the node keeps the
// generation it has (ADR-0011). A transaction refused for it leaves the file as
// it was, too, and the dry run says what the transaction would.
func TestAnSRTInputKeyThatDoesNotResolveRefusesTheGeneration(t *testing.T) {
	const unset = "OPEN_ORIGIN_TEST_SRT_KEY_NOBODY_SETS"
	for _, arrival := range []string{"SIGHUP", "control API", "dry run"} {
		t.Run(arrival, func(t *testing.T) {
			document := srtReapplyDocument(t)
			node := newReapplyNode(t, reapplyRig{document: document, srt: true})

			channel := fmt.Sprintf("unkeyed%d", time.Now().UnixNano())
			field := "channels." + channel + ".inputs.hi.address.passphraseRef"
			response := node.declare(t, arrival, channel, srtListenerAddress(channel, unset))
			if response != nil {
				if response.Code != http.StatusUnprocessableEntity {
					t.Errorf("a %s whose input key cannot be read = %d, want %d: %s",
						arrival, response.Code, http.StatusUnprocessableEntity, response.Body)
				}
				requireNamesNotValue(t, response.Body.String(), field, unsetVariable(unset))
				if file := string(node.file(t)); file != document {
					t.Errorf("a refused %s wrote the file:\n%s", arrival, file)
				}
			} else {
				if !strings.Contains(node.log.String(), "keeping the current configuration") {
					t.Errorf("the refused reload did not say it was keeping what it had:\n%s", node.log)
				}
				requireNamesNotValue(t, node.log.String(), field, unsetVariable(unset))
			}
			if generation := node.configs.Generation(); generation != 1 {
				t.Errorf("a generation whose input key cannot be read was applied: the node is at generation %d",
					generation)
			}
		})
	}
}

// TestAnSRTInputsEditedStreamIDOrKeyIsPlannedAsARestart is #449 through the
// node: an operator changes a running SRT input's streamid, or points its
// passphraseRef at another secret, and the reconcile must rebuild the channel.
// Before the fix neither leaf was in the config hash, so the plan called the
// channel unchanged, the running branch kept the old route and the connection
// it had already admitted, and the edit was reported as applied.
//
// config's own leaf test proves the hash moves; this proves what the hub does
// with it, by reading the plan line the reconcile traced for the channel.
func TestAnSRTInputsEditedStreamIDOrKeyIsPlannedAsARestart(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_SRT_EDITED_KEY", "the-inputs-first-pre-shared-key")
	t.Setenv("OPEN_ORIGIN_TEST_SRT_EDITED_OTHER_KEY", "the-inputs-second-pre-shared-key")
	edits := []struct {
		leaf string
		to   func(channel string) string
	}{
		// A listener's streamid must route to its own input (#505), so the
		// edit is the other spelling of the same route: a different leaf the
		// hash must still see.
		{"streamid", func(channel string) string {
			return fmt.Sprintf(`transport: "srt", mode: "listener", streamid: "#!::r=%s/hi", `+
				`passphraseRef: env: "OPEN_ORIGIN_TEST_SRT_EDITED_KEY"`, channel)
		}},
		{"passphraseRef", func(channel string) string {
			return srtListenerAddress(channel, "OPEN_ORIGIN_TEST_SRT_EDITED_OTHER_KEY")
		}},
	}
	for _, edit := range edits {
		for _, arrival := range generationArrivals {
			t.Run(edit.leaf+"/"+arrival, func(t *testing.T) {
				channel := fmt.Sprintf("edited%d", time.Now().UnixNano())
				base := srtReapplyDocument(t)
				var (
					mu      sync.Mutex
					planned []string
				)
				node := newReapplyNode(t, reapplyRig{
					document: base + "\nchannels: " + channel + ": " +
						srtChannel(srtListenerAddress(channel, "OPEN_ORIGIN_TEST_SRT_EDITED_KEY")) + "\n",
					srt: true,
					trace: func(event hub.TraceEvent) {
						if event.Kind == "reconcile" && string(event.Channel) == channel {
							mu.Lock()
							planned = append(planned, event.Detail)
							mu.Unlock()
						}
					},
				})

				var response *httptest.ResponseRecorder
				if arrival == "SIGHUP" {
					edited := base + "\nchannels: " + channel + ": " + srtChannel(edit.to(channel)) + "\n"
					if err := os.WriteFile(node.path, []byte(edited), 0o600); err != nil {
						t.Fatalf("editing the input by hand: %v", err)
					}
					node.supervision.reapply()
				} else {
					response = httptest.NewRecorder()
					node.control.ServeHTTP(response, node.request(t, http.MethodPut,
						"/api/config/channels/"+channel, srtChannel(edit.to(channel))))
				}
				node.requireApplied(t, response)

				mu.Lock()
				defer mu.Unlock()
				if len(planned) == 0 {
					t.Fatalf("the reconcile planned nothing for channel %s:\n%s", channel, node.log)
				}
				if last := planned[len(planned)-1]; !strings.HasPrefix(last, string(hub.ReconcileRestart)) {
					t.Errorf("an edit to the input's %s was planned as %q, want a restart: "+
						"the running branch keeps the old value while the edit is reported as applied",
						edit.leaf, last)
				}
			})
		}
	}
}

// srtReapplyDocument is reapplyDocument with an SRT door on loopback that has no
// key of its own.
func srtReapplyDocument(t *testing.T) string {
	t.Helper()
	return reapplyDocument + fmt.Sprintf("\nlisteners: srt: {host: \"127.0.0.1\", port: %d}\n", freePort(t))
}

// srtListenerAddress is channel's listener input address, keyed by the
// environment variable keyEnv.
func srtListenerAddress(channel, keyEnv string) string {
	return fmt.Sprintf(`transport: "srt", mode: "listener", streamid: "%s/hi", passphraseRef: env: "%s"`,
		channel, keyEnv)
}

// srtChannel is a channel declaration with one SRT input "hi" at address.
func srtChannel(address string) string {
	return fmt.Sprintf(`{
	inputs: hi: {
		address: {%s}
		tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
	}
}`, address)
}

// declare adds channel, with one SRT input "hi" at address, the way arrival
// says: by editing the file and sending SIGHUP, through the control API, or as
// a dry run of the file with it added. It returns the response, and nil for a
// reload, which has none.
func (n *reapplyNode) declare(t *testing.T, arrival, channel, address string) *httptest.ResponseRecorder {
	t.Helper()

	body := srtChannel(address)
	edited := string(n.file(t)) + "\nchannels: " + channel + ": " + body + "\n"
	response := httptest.NewRecorder()
	switch arrival {
	case "SIGHUP":
		if err := os.WriteFile(n.path, []byte(edited), 0o600); err != nil {
			t.Fatalf("adding the channel by hand: %v", err)
		}
		n.supervision.reapply()
		return nil
	case "dry run":
		n.control.ServeHTTP(response, n.request(t, http.MethodPost, "/api/config/validate", edited))
	default:
		n.control.ServeHTTP(response, n.request(t, http.MethodPut, "/api/config/channels/"+channel, body))
	}
	return response
}

// requireApplied fails the test unless the generation declare or a removal
// asked for is the one the node now runs: response, when there is one, answered
// 200, and the node is at generation 2.
func (n *reapplyNode) requireApplied(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response != nil && response.Code != http.StatusOK {
		t.Fatalf("the transaction = %d: %s", response.Code, response.Body)
	}
	if generation := n.configs.Generation(); generation != 2 {
		t.Fatalf("the generation was not applied: the node is at generation %d\n%s", generation, n.log)
	}
}

// keyedSRTPeer is an SRT listener that demands key, the way a peer with a
// passphrase does. Each request's outcome is sent on the channel: "accepted",
// "refused as unsecured" for a dial with no key, or "refused as a bad secret"
// for one with a different key.
func keyedSRTPeer(t *testing.T, key string) (int, <-chan string) {
	t.Helper()

	listener, err := srt.Listen("srt", "127.0.0.1:0", srt.DefaultConfig())
	if err != nil {
		t.Fatalf("binding the keyed peer: %v", err)
	}
	t.Cleanup(listener.Close)
	outcomes := make(chan string, 16)
	go func() {
		for {
			request, err := listener.Accept2()
			if err != nil {
				return
			}
			switch {
			case !request.IsEncrypted():
				request.Reject(srt.REJ_UNSECURE)
				outcomes <- "refused as unsecured"
			case request.SetPassphrase(key) != nil:
				request.Reject(srt.REJ_BADSECRET)
				outcomes <- "refused as a bad secret"
			default:
				_, _ = request.Accept()
				outcomes <- "accepted"
			}
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	number, _ := strconv.Atoi(port)
	return number, outcomes
}
