package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// This file is dev-608: a document the node accepted live could stop it on its next
// restart. A start refuses an eRTMP streamKeyRef it cannot read (ertmpAccept)
// and an SRT door passphraseRef it cannot read or that is outside 10 to 79 bytes
// (srtDoor), but a SIGHUP, a transaction and a dry run accepted both: the
// stream key was logged and skipped, and the door's key was not read at all.
// Live turns strict, refused with 422 as a start refuses it,
// naming the field and the reference and never the value (OPS-5). Revised
// 2026-10-03 (dev-648): refused only when the edit adds or changes the reference.
//
// So each case has two arms. "changed": the edit points the reference at one a
// start refuses, and it is refused. "unchanged": the node starts with a good
// key that then breaks behind it, and a generation that leaves the reference as
// it was is applied, with a warning that the next start will refuse it — a
// broken file is not the edit's to fix, and refusing every edit until it is
// fixed blocked a rotation done one file at a time.

// strictSecretArrivals are the three ways a generation reaches a running node.
var strictSecretArrivals = append(append([]string{}, generationArrivals...), "dry run")

// brokenEnv is a variable no test sets, and brokenRef a reference to it: the
// reference a "changed" arm points a field at.
const brokenEnv = "OPEN_ORIGIN_TEST_648_NOBODY_SETS"

var brokenRef = fmt.Sprintf("env: %q", brokenEnv)

// refuseEdit applies edited the way arrival says — the file and SIGHUP, a
// whole-document PUT, or a dry run of it — and wants it refused: the node keeps
// generation 1, and a refused PUT or dry run leaves the file as it was. It
// returns what the refusal said.
func (n *reapplyNode) refuseEdit(t *testing.T, arrival, edited string) string {
	t.Helper()
	file := n.file(t)
	response := httptest.NewRecorder()
	var said string
	switch arrival {
	case "SIGHUP":
		before := len(n.log.String())
		writeFile(t, n.path, edited)
		n.supervision.reapply()
		said = n.log.String()[before:]
		if !strings.Contains(said, "keeping the current configuration") {
			t.Errorf("the refused reload did not say it kept what it had:\n%s", said)
		}
	case "dry run":
		n.control.ServeHTTP(response, n.request(t, http.MethodPost, "/api/config/validate", edited))
	default:
		n.control.ServeHTTP(response, n.request(t, http.MethodPut, "/api/config", edited))
	}
	if arrival != "SIGHUP" {
		if response.Code != http.StatusUnprocessableEntity {
			t.Errorf("the %s = %d, want %d: %s", arrival, response.Code, http.StatusUnprocessableEntity, response.Body)
		}
		if after := n.file(t); string(after) != string(file) {
			t.Errorf("a refused %s wrote the file:\n%s", arrival, after)
		}
		said = response.Body.String()
	}
	if generation := n.configs.Generation(); generation != 1 {
		t.Fatalf("an edit that adds a reference a start refuses was applied: generation %d\n%s", generation, n.log)
	}
	return said
}

// warnGeneration applies a generation that leaves every reference as it was —
// a SIGHUP over the file as it is, a PUT of the template the fixture edits, or a
// dry run of the file — and wants it applied, with a warning (dev-648): a SIGHUP or
// a PUT moves the node to generation 2 and logs the WARN, a PUT and a dry run
// answer 200 carrying "warnings". It returns what the warning said.
func (n *reapplyNode) warnGeneration(t *testing.T, arrival string) string {
	t.Helper()
	before := len(n.log.String())
	var body string
	switch arrival {
	case "SIGHUP":
		n.supervision.reapply()
	case "dry run":
		response := httptest.NewRecorder()
		n.control.ServeHTTP(response, n.request(t, http.MethodPost, "/api/config/validate", string(n.file(t))))
		if response.Code != http.StatusOK {
			t.Fatalf("the dry run = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
		}
		body = response.Body.String()
	default:
		response := n.put(t, `{heartbeatInterval: "2h"}`)
		if response.Code != http.StatusOK {
			t.Fatalf("an unrelated transaction = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
		}
		body = response.Body.String()
	}
	logged := n.log.String()[before:]
	want := uint64(2)
	if arrival == "dry run" {
		want = 1
	}
	if generation := n.configs.Generation(); generation != want {
		t.Fatalf("the %s left generation %d, want %d:\n%s", arrival, generation, want, logged)
	}
	if arrival != "SIGHUP" && !strings.Contains(body, `"warnings"`) {
		t.Errorf("the %s's answer carries no warning:\n%s", arrival, body)
	}
	if arrival != "dry run" && !strings.Contains(logged, "the next start will refuse it") {
		t.Errorf("the %s logged no warning:\n%s", arrival, logged)
	}
	return logged + body
}

func TestADocumentWhoseSecretAStartWouldRefuseIsRefusedLive(t *testing.T) {
	const keyEnv = "OPEN_ORIGIN_TEST_608_KEY"
	const short = "k5b!x" // five bytes: a key no SRT peer can present
	const good = "a-twenty-byte-secret"

	// The documents a case starts its node on: an RTMP door with the key on
	// the input, an RTMP door whose own key the input falls back to, and an SRT
	// door with a key of its own.
	inputKey := func(t *testing.T, ref string) string {
		return ertmpReapplyDocument(t, map[string]string{"keyed": ref})
	}
	doorWideKey := func(t *testing.T, ref string) string {
		return reapplyDocument + fmt.Sprintf(`
listeners: rtmp: {host: "127.0.0.1", port: %d, streamKeyRef: %s}
channels: keyed: inputs: hi: {
	address: {transport: "ertmp", app: "keyed"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`, freePort(t), ref)
	}
	srtDoorKey := func(t *testing.T, ref string) string {
		return srtReapplyDocument(t) + fmt.Sprintf("listeners: srt: passphraseRef: %s\n", ref)
	}
	envRef := func(*testing.T) string { return fmt.Sprintf("env: %q", keyEnv) }
	unsetKey := func(t *testing.T, _ string) string { unsetForTest(t, keyEnv); return unsetVariable(keyEnv) }

	cases := []struct {
		name     string
		srt      bool // the rig binds an SRT door; otherwise an RTMP door
		document func(t *testing.T, ref string) string
		ref      func(t *testing.T) string
		field    string
		// breakKey makes the reference resolve to what a start refuses, and
		// returns what the refusal must name.
		breakKey func(t *testing.T, ref string) string
	}{
		{"an eRTMP streamKeyRef to an unset variable", false, inputKey, envRef,
			"channels.keyed.inputs.hi.address.streamKeyRef", unsetKey},
		{"an eRTMP streamKeyRef to a missing file", false, inputKey,
			fileRef(good), "channels.keyed.inputs.hi.address.streamKeyRef", removeKeyFile},
		{"the RTMP door's streamKeyRef an input falls back to, to an unset variable", false, doorWideKey, envRef,
			"listeners.rtmp.streamKeyRef, which channels.keyed.inputs.hi falls back to", unsetKey},
		{"the SRT door's passphraseRef to an unset variable", true, srtDoorKey, envRef,
			"listeners.srt.passphraseRef", unsetKey},
		{"the SRT door's passphraseRef to a five-byte file", true, srtDoorKey,
			fileRef(good), "listeners.srt.passphraseRef",
			func(t *testing.T, ref string) string {
				path := keyFilePath(ref)
				if err := os.WriteFile(path, []byte(short+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(keyEnv, good)
			ref := c.ref(t)
			document := c.document(t, ref)

			for _, arrival := range strictSecretArrivals {
				start := func(t *testing.T) *reapplyNode {
					t.Setenv(keyEnv, good)
					if path := keyFilePath(ref); path != "" {
						if err := os.WriteFile(path, []byte(good+"\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					return newReapplyNode(t, reapplyRig{document: document, srt: c.srt, rtmp: !c.srt})
				}
				// An edit that changes the reference to one a start refuses is
				// refused (dev-608, kept by dev-648).
				t.Run(arrival+"/changed", func(t *testing.T) {
					node := start(t)
					said := node.refuseEdit(t, arrival, strings.Replace(document, ref, brokenRef, 1))
					requireNamesNotValue(t, said, c.field, unsetVariable(brokenEnv), short, good)
				})
				// The reference left as it is and broken behind the node is
				// applied, with a warning that the next start refuses it (dev-648).
				t.Run(arrival+"/unchanged", func(t *testing.T) {
					node := start(t)
					named := c.breakKey(t, ref)
					requireWarned(t, node.warnGeneration(t, arrival), c.field, named, short, good)
				})
			}

			// The start on the same document, through the function serve binds
			// the door with, refuses it the same way.
			t.Run("startup", func(t *testing.T) {
				t.Setenv(keyEnv, good)
				if path := keyFilePath(ref); path != "" {
					if err := os.WriteFile(path, []byte(good+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				named := c.breakKey(t, ref)
				sources, err := (&serveFlags{configPath: writeConfig(t, document)}).sources()
				if err != nil {
					t.Fatalf("resolving the sources: %v", err)
				}
				cfg, err := config.Load(sources...)
				if err != nil {
					t.Fatalf("the document does not load, so this is not the case under test: %v", err)
				}
				clock := timing.SystemClock{}
				logger := slog.New(slog.DiscardHandler)
				if c.srt {
					previous := ingest.InstallSRT(nil)
					t.Cleanup(func() { ingest.InstallSRT(previous) })
					var door *ingest.SRTDoor
					door, _, err = srtDoor(config.NewStore(cfg), clock, monitor.NewHealth(clock), logger, false)
					if door != nil {
						_ = door.Close()
					}
				} else {
					_, _, err = ertmpAccept(config.NewStore(cfg), clock, monitor.NewHealth(clock), logger)
				}
				if err == nil {
					t.Fatal("a start on the document the node refuses live started")
				}
				requireNamesNotValue(t, err.Error(), c.field, named, short, good)
			})
		})
	}
}

// TestACMAFIngestCredentialAStartWouldRefuseIsRefusedLive is dev-641, the third
// door under dev-608's decision: cmafIngestHandler refuses a start over a
// credentialRef it cannot read, and a running node read it nowhere, so a dry run
// answered 200 and a SIGHUP or a transaction applied a generation the next start
// refused. It is refused live the same way, naming the field and the reference.
func TestACMAFIngestCredentialAStartWouldRefuseIsRefusedLive(t *testing.T) {
	const credentialEnv = "OPEN_ORIGIN_TEST_641_CREDENTIAL"
	const good = "a-bearer-credential"
	const field = "listeners.cmafIngest.auth.credentialRef"

	for _, c := range []struct {
		name     string
		ref      func(t *testing.T) string
		breakKey func(t *testing.T, ref string) string
	}{
		{"to an unset variable",
			func(*testing.T) string { return fmt.Sprintf("env: %q", credentialEnv) },
			func(t *testing.T, _ string) string {
				unsetForTest(t, credentialEnv)
				return unsetVariable(credentialEnv)
			}},
		{"to a missing file", fileRef(good), removeKeyFile},
		// The door refuses an empty credential at bind, in bearer and basic
		// mode alike, so a running node refuses one too.
		{"to a variable set empty",
			func(*testing.T) string { return fmt.Sprintf("env: %q", credentialEnv) },
			func(t *testing.T, _ string) string { t.Setenv(credentialEnv, ""); return credentialEnv }},
		{"to a whitespace-only file", fileRef(good), func(t *testing.T, ref string) string {
			path := keyFilePath(ref)
			writeFile(t, path, " \n\t\n")
			return path
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ref := c.ref(t)
			document := reapplyDocument + fmt.Sprintf(
				"\nlisteners: cmafIngest: {host: \"127.0.0.1\", port: %d, auth: {mode: \"bearer\", credentialRef: %s}}\n",
				freePort(t), ref)
			restore := func(t *testing.T) {
				t.Setenv(credentialEnv, good)
				if path := keyFilePath(ref); path != "" {
					if err := os.WriteFile(path, []byte(good+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			for _, arrival := range strictSecretArrivals {
				start := func(t *testing.T) *reapplyNode {
					restore(t)
					// burst wires resolveGeneration, as serve does; the rig has no
					// CMAF-Ingest door of its own, and the refusal needs none.
					return newReapplyNode(t, reapplyRig{document: document, burst: true})
				}
				t.Run(arrival+"/changed", func(t *testing.T) {
					node := start(t)
					said := node.refuseEdit(t, arrival, strings.Replace(document, ref, brokenRef, 1))
					requireNamesNotValue(t, said, field, unsetVariable(brokenEnv), good)
				})
				t.Run(arrival+"/unchanged", func(t *testing.T) {
					node := start(t)
					named := c.breakKey(t, ref)
					requireNamesNotValue(t, node.warnGeneration(t, arrival), field, named, good)
				})
			}

			t.Run("startup", func(t *testing.T) {
				restore(t)
				named := c.breakKey(t, ref)
				sources, err := (&serveFlags{configPath: writeConfig(t, document)}).sources()
				if err != nil {
					t.Fatalf("resolving the sources: %v", err)
				}
				cfg, err := config.Load(sources...)
				if err != nil {
					t.Fatalf("the document does not load, so this is not the case under test: %v", err)
				}
				clock := timing.SystemClock{}
				_, err = cmafIngestHandler(cfg.Listeners, nil, clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler))
				if err == nil {
					t.Fatal("a start on the document the node refuses live started")
				}
				requireNamesNotValue(t, err.Error(), field, named, good)
			})
		})
	}
}

// TestAnSRTInputKeyThatBreaksBehindTheNodeKeepsTheKeyItLastRead is dev-648 for the
// one kind besides eRTMP whose value a running node holds. An SRT listener
// input's passphraseRef file is removed behind the node; an unrelated edit is
// applied with a warning, and the door still demands, and admits, the key the
// node last read for that route — not none, which would fall back to the
// door's own key, or to no encryption on a door without one. A start on the
// document still refuses it.
func TestAnSRTInputKeyThatBreaksBehindTheNodeKeepsTheKeyItLastRead(t *testing.T) {
	const key = "the-key-the-node-last-read"
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			channel := fmt.Sprintf("kept%d", time.Now().UnixNano())
			keyFile := writeStreamKeyFile(t, key)
			address := fmt.Sprintf(`transport: "srt", mode: "listener", streamid: "%s/hi", passphraseRef: file: %q`,
				channel, keyFile)
			document := srtReapplyDocument(t) + "\nchannels: " + channel + ": " + srtChannel(address) + "\n"
			node := newReapplyNode(t, reapplyRig{document: document, srt: true})

			if err := os.Remove(keyFile); err != nil {
				t.Fatal(err)
			}
			said := node.warnGeneration(t, arrival)
			requireNamesNotValue(t, said, "channels."+channel+".inputs.hi.address.passphraseRef", keyFile, key)
			requireSRTKey(t, node.door, channel, key, "to an input whose key file broke behind the node: "+
				"the generation dropped the key it held instead of keeping it (dev-648)")

			if _, err := srtPassphrases(loadDocument(t, document)); err == nil {
				t.Error("a start on the document read the removed key file")
			}
		})
	}
}

// TestAnUnchangedBrokenSRTInputKeyTheNodeDoesNotHoldIsRefused is dev-648's one
// exception to "unchanged warns". An SRT input with no key of its own falls back
// to the door's key, or on a door with none to no encryption at all, so a route
// must never be missing from the installed map: an unchanged reference that
// cannot be read, on a route the node holds no key for, refuses the generation
// rather than install the route keyless. The same generation with the key held
// is applied, with the held key in next's map.
func TestAnUnchangedBrokenSRTInputKeyTheNodeDoesNotHoldIsRefused(t *testing.T) {
	document := loadDocument(t, reapplyDocument+fmt.Sprintf(`
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: c: inputs: main: {
	address: {transport: "srt", mode: "listener", streamid: "c/main", passphraseRef: env: %q}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000}]
}
`, brokenEnv))
	route := ingest.SRTRoute{Channel: "c", Input: "main"}

	if _, _, err := startupSecrets(document, document, nil, nil, nil); err == nil {
		t.Error("an unchanged SRT input key the node holds no value for was accepted: the route would be " +
			"installed without its own key and fall back to the door's, or to none")
	}
	held := map[ingest.SRTRoute][]byte{route: []byte("the-key-the-node-holds")}
	secrets, warnings, err := startupSecrets(document, document, nil, held, nil)
	if err != nil {
		t.Fatalf("the same generation with the key held was refused: %v", err)
	}
	if got := string(secrets.srt[route]); got != "the-key-the-node-holds" || len(warnings) != 1 {
		t.Errorf("want the held key in next's map and one warning, got %q and %+v", got, warnings)
	}
}

// TestAnERTMPInputMovingBetweenItsOwnKeyAndTheDoorsIsAChange is dev-648's
// definition of a change at the one position that has two places to come
// from: an eRTMP input that drops its own streamKeyRef for the door-wide one,
// or takes one of its own over the door's, changes which reference routes it,
// even when both name the same variable, so a broken one is refused rather
// than warned about.
func TestAnERTMPInputMovingBetweenItsOwnKeyAndTheDoorsIsAChange(t *testing.T) {
	own := loadDocument(t, reapplyDocument+fmt.Sprintf(`
listeners: rtmp: {host: "127.0.0.1", port: 1935, streamKeyRef: env: %[1]q}
channels: c: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: %[1]q}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000}]
}
`, brokenEnv))
	fallback := loadDocument(t, reapplyDocument+fmt.Sprintf(`
listeners: rtmp: {host: "127.0.0.1", port: 1935, streamKeyRef: env: %q}
channels: c: inputs: main: {
	address: {transport: "ertmp", app: "live"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000}]
}
`, brokenEnv))
	held := []ingest.ERTMPKey{{Channel: "c", Input: "main", App: "live", Key: []byte("the-key-the-node-holds")}}

	for _, c := range []struct {
		name          string
		applied, next *config.Config
	}{
		{"own key to the door's", own, fallback},
		{"the door's key to its own", fallback, own},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := startupSecrets(c.next, c.applied, nil, nil, held); err == nil {
				t.Error("an input that moved between its own stream key and the door's, to one that cannot be " +
					"read, was accepted as unchanged")
			}
			// The same document as applied is unchanged, and keeps the held key.
			secrets, warnings, err := startupSecrets(c.next, c.next, nil, nil, held)
			if err != nil || len(warnings) != 1 || len(secrets.rtmp) != 1 ||
				string(secrets.rtmp[0].Key) != "the-key-the-node-holds" {
				t.Errorf("the unchanged document: err %v, warnings %+v, keys %+v", err, warnings, secrets.rtmp)
			}
		})
	}
}

// TestADryRunBesideReloadsReadsTheSRTKeysWithoutARace is dev-648's race. Since
// resolving reads the SRT keys the node holds, and the dry run resolves outside
// the transaction lock, a POST /api/config/validate running beside a SIGHUP or a
// transaction read the keyring's map while the other replaced it. Under -race
// this is the test that says so.
func TestADryRunBesideReloadsReadsTheSRTKeysWithoutARace(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_648_RACE_KEY", "a-twenty-byte-secret")
	channel := fmt.Sprintf("raced%d", time.Now().UnixNano())
	document := srtReapplyDocument(t) + "\nchannels: " + channel + ": " +
		srtChannel(srtListenerAddress(channel, "OPEN_ORIGIN_TEST_648_RACE_KEY")) + "\n"
	node := newReapplyNode(t, reapplyRig{document: document, srt: true})

	done := make(chan struct{})
	validated := make(chan int)
	go func() {
		count := 0
		defer func() { validated <- count }()
		for {
			select {
			case <-done:
				return
			default:
			}
			response := httptest.NewRecorder()
			node.control.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/config/validate",
				strings.NewReader(document)))
			if response.Code != http.StatusOK {
				t.Errorf("a dry run beside the reloads = %d: %s", response.Code, response.Body)
				return
			}
			count++
		}
	}()
	for range 20 {
		node.supervision.reapply()
	}
	close(done)
	if count := <-validated; count == 0 {
		t.Error("no dry run ran beside the reloads, so this proves nothing")
	}
}

// TestABrokenDoorWideStreamKeyIsOneWarningNamingEveryInput is dev-648's warning for
// the RTMP door's own key: every input without a key of its own falls back to
// it, so one broken door key is one warning, at listeners.rtmp.streamKeyRef,
// naming the inputs — not one per input with a path that is prose — and every
// one of them keeps the key the node holds.
func TestABrokenDoorWideStreamKeyIsOneWarningNamingEveryInput(t *testing.T) {
	document := loadDocument(t, reapplyDocument+fmt.Sprintf(`
listeners: rtmp: {host: "127.0.0.1", port: 1935, streamKeyRef: env: %q}
channels: a: inputs: hi: {
	address: {transport: "ertmp", app: "a"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000}]
}
channels: b: inputs: hi: {
	address: {transport: "ertmp", app: "b"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000}]
}
`, brokenEnv))
	held := []ingest.ERTMPKey{
		{Channel: "a", Input: "hi", App: "a", Key: []byte("the-door-key-held")},
		{Channel: "b", Input: "hi", App: "b", Key: []byte("the-door-key-held")},
	}
	secrets, warnings, err := startupSecrets(document, document, nil, nil, held)
	if err != nil {
		t.Fatalf("an unchanged broken door key refused the generation: %v", err)
	}
	if len(warnings) != 1 || warnings[0].Path != "listeners.rtmp.streamKeyRef" ||
		!strings.Contains(warnings[0].Msg, "the inputs that fall back to it: channels.a.inputs.hi, channels.b.inputs.hi") {
		t.Errorf("want one warning at listeners.rtmp.streamKeyRef naming both inputs, got %+v", warnings)
	}
	if len(secrets.rtmp) != 2 {
		t.Errorf("want both routes installed with the held key, got %+v", secrets.rtmp)
	}
}

// TestAnERTMPKeyOnAGenerationThatDropsTheDoorKeepsTheKeyItLastRead is the gap
// before dev-648 that its decision covers too. A generation that removes
// listeners.rtmp leaves the door bound at start serving until a restart. Its
// key used to be dropped, refusing that publisher at its next reconnect; dev-648
// kept the key the node last read. Since dev-776 such a generation does not load
// at all: its eRTMP inputs sit behind a door the document does not declare, so
// a start on it could reach none of them. It is refused naming the door, and
// the publisher keeps the key the node last read because nothing was applied.
func TestAnERTMPKeyOnAGenerationThatDropsTheDoorKeepsTheKeyItLastRead(t *testing.T) {
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
			app := fmt.Sprintf("dropped%d", time.Now().UnixNano())
			keyFile := writeStreamKeyFile(t, "the-stream-key")
			document := ertmpReapplyDocument(t, map[string]string{app: fmt.Sprintf("file: %q", keyFile)})
			node := newReapplyNode(t, reapplyRig{document: document, rtmp: true})
			door := document[strings.Index(document, "\nlisteners: rtmp:"):]
			doorless := strings.Replace(document, door[:strings.Index(door[1:], "\n")+2], "\n", 1)
			if strings.Contains(doorless, "listeners: rtmp:") {
				t.Fatalf("the edited document still declares the door, so this is not the case under test:\n%s",
					doorless)
			}

			if err := os.Remove(keyFile); err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			if arrival == "SIGHUP" {
				writeFile(t, node.path, doorless)
				node.supervision.reapply()
			} else {
				node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", doorless))
				if response.Code != http.StatusUnprocessableEntity {
					t.Errorf("the transaction = %d, want %d: %s", response.Code, http.StatusUnprocessableEntity,
						response.Body)
				}
			}
			if generation := node.configs.Generation(); generation != 1 {
				t.Errorf("a %s that drops listeners.rtmp under its eRTMP inputs was applied: generation %d",
					arrival, generation)
			}
			if said := node.log.String() + response.Body.String(); !strings.Contains(said,
				"add a listeners.rtmp block") {
				t.Errorf("the refusal does not name the door to add (dev-776):\n%s", said)
			}
			if answer := node.publishRTMP(t, app, "the-stream-key"); answer != ertmpRouted {
				t.Errorf("a publish with the key the node last read was %s after a generation that drops "+
					"listeners.rtmp, want %s: the key was dropped instead of kept (dev-648)", answer, ertmpRouted)
			}
		})
	}
}

// requireWarned is requireNamesNotValue for a warning, which names field as a
// refusal does, except for the door-wide eRTMP key an input falls back to: its
// warning is the door key's, listeners.rtmp.streamKeyRef, once, and names the
// input among those that fall back to it (dev-648).
func requireWarned(t *testing.T, said, field, ref string, values ...string) {
	t.Helper()
	if door, input, ok := strings.Cut(field, ", which "); ok {
		field = door
		if input = strings.TrimSuffix(input, " falls back to"); !strings.Contains(said,
			"the inputs that fall back to it: "+input) {
			t.Errorf("the warning on %s does not name %s among the inputs that fall back to it:\n%s",
				door, input, said)
		}
	}
	requireNamesNotValue(t, said, field, ref, values...)
}

// fileRef is a case's reference to a key file of the test's own, holding key.
func fileRef(key string) func(t *testing.T) string {
	return func(t *testing.T) string {
		return fmt.Sprintf("file: %q", writeStreamKeyFile(t, key))
	}
}

// keyFilePath is the path a file reference names, or "" for an env reference.
func keyFilePath(ref string) string {
	path, ok := strings.CutPrefix(ref, "file: ")
	if !ok {
		return ""
	}
	return strings.Trim(path, `"`)
}

// removeKeyFile deletes the key file ref names and returns its path.
func removeKeyFile(t *testing.T, ref string) string {
	t.Helper()
	path := keyFilePath(ref)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return path
}

// unsetForTest unsets name for the rest of the test; t.Setenv has already
// recorded the value to put back.
func unsetForTest(t *testing.T, name string) {
	t.Helper()
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// unsetVariable is what a case passes requireNamesNotValue as ref for a
// variable this process does not set: one the refusal must not name, because
// the name may be a credential pasted where the field wants a name (dev-799).
func unsetVariable(name string) string { return unsetMark + name }

const unsetMark = "unset variable "

// requireNamesNotValue wants a refusal that names field and ref, and that quotes
// none of values (OPS-5). A ref from unsetVariable is a name it must not quote
// either (dev-799).
func requireNamesNotValue(t *testing.T, said, field, ref string, values ...string) {
	t.Helper()
	if !strings.Contains(said, field) {
		t.Errorf("the refusal does not name the field %s:\n%s", field, said)
	}
	if name, unset := strings.CutPrefix(ref, unsetMark); unset {
		values = append(values, name)
	} else if !strings.Contains(said, ref) {
		t.Errorf("the refusal does not name the reference %s:\n%s", ref, said)
	}
	for _, value := range values {
		if strings.Contains(said, value) {
			t.Errorf("the refusal quotes a secret value (OPS-5):\n%s", said)
		}
	}
}

// TestARejectedReloadLogsNoPartOfAnUnquotedSecret is dev-670 in the reload's log:
// a passphrase pasted into the file without quotes, whose own punctuation
// breaks CUE's syntax, is refused with a `configuration rejected` line that
// quotes no piece of it.
func TestARejectedReloadLogsNoPartOfAnUnquotedSecret(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{})
	before := len(node.log.String())
	writeFile(t, node.path, reapplyDocument+
		"\nlisteners: srt: {host: \"127.0.0.1\", port: 6000, passphraseRef: tr0ub4dor!Horse9battery}\n")
	node.supervision.reapply()
	logged := node.log.String()[before:]
	if !strings.Contains(logged, "configuration rejected") {
		t.Fatalf("the reload was not rejected:\n%s", logged)
	}
	if strings.Contains(logged, "Horse9battery") {
		t.Errorf("the rejected reload's log quotes part of the pasted passphrase:\n%s", logged)
	}
}
