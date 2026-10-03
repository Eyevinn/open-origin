package main

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
)

// This file is the guard #641 asked for. A start reads some #SecretRefs and
// refuses to start over one it cannot read, and since #608 a running node
// reads the same ones for every generation (startupSecrets). Both lists are held
// against the schema's own: every position config.SecretRefPositions finds is
// classified below, as one a start reads or as one it does not, with the
// reason. For each one a start reads the test proves both of #648's arms: a
// generation that adds it broken is refused, and one that leaves it as the node
// runs it, broken on disk, is applied with a warning naming it. A
// #SecretRef added to the schema fails here until it is classified, so the next
// one cannot be read at start and missed live without a test saying so.

// unsetSecretEnv is a variable no test sets: every reference below points at it.
const unsetSecretEnv = "FLUXPACKR_TEST_641_NOBODY_SETS"

// readAtStart are the positions a start reads. Each document puts the position
// at field, with %s for the reference; the generation must be refused naming
// field and the reference.
var readAtStart = map[string]struct{ field, document string }{
	"channels.*.inputs.*.address.passphraseRef": {"channels.c.inputs.main.address.passphraseRef", `
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: c: inputs: main: {
	address: {transport: "srt", mode: "listener", streamid: "c/main", passphraseRef: %s}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000}]
}`},
	"channels.*.inputs.*.address.streamKeyRef": {"channels.c.inputs.main.address.streamKeyRef", `
listeners: rtmp: {host: "127.0.0.1", port: 1935}
channels: c: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: %s}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000}]
}`},
	"listeners.srt.passphraseRef": {"listeners.srt.passphraseRef",
		`listeners: srt: {host: "127.0.0.1", port: 6000, passphraseRef: %s}`},
	"listeners.rtmp.streamKeyRef": {"listeners.rtmp.streamKeyRef", `
listeners: rtmp: {host: "127.0.0.1", port: 1935, streamKeyRef: %s}
channels: c: inputs: main: {
	address: {transport: "ertmp", app: "live"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000}]
}`},
	"listeners.cmafIngest.auth.credentialRef": {"listeners.cmafIngest.auth.credentialRef",
		`listeners: cmafIngest: {host: "127.0.0.1", port: 9000, auth: {mode: "bearer", credentialRef: %s}}`},
	"listeners.control.auth.tokenRef": {"listeners.control.auth.tokenRef",
		`listeners: control: auth: {mode: "bearer", tokenRef: %s}`},
	"listeners.public.tls.keyRef": {"listeners.public.tls.keyRef",
		`listeners: public: tls: {mode: "static", cert: "@CERT@", keyRef: %s}`},
	"listeners.control.tls.keyRef": {"listeners.control.tls.keyRef",
		`listeners: control: tls: {mode: "static", cert: "@CERT@", keyRef: %s}`},
	"listeners.rtmp.tls.keyRef": {"listeners.rtmp.tls.keyRef",
		`listeners: rtmp: {host: "127.0.0.1", port: 1935, tls: {mode: "static", cert: "@CERT@", keyRef: %s}}`},
	"listeners.cmafIngest.tls.keyRef": {"listeners.cmafIngest.tls.keyRef",
		`listeners: cmafIngest: {host: "127.0.0.1", port: 9000, tls: {mode: "static", cert: "@CERT@", keyRef: %s}}`},
}

// notReadAtStart are the positions a start does not read, and why, so a live
// generation has nothing to agree with.
var notReadAtStart = map[string]string{
	"listeners.srt.tls.keyRef": "load refuses a tls block on the SRT door, which terminates no TLS " +
		"(internal/config's TestATLSBlockOnTheSRTDoorIsRefusedByName)",
	"templates.*.inputs.*.address.passphraseRef": "a template is not read on its own: what it declares " +
		"reaches a channel and is read at that channel's position",
	"templates.*.inputs.*.address.streamKeyRef": "a template is not read on its own: what it declares " +
		"reaches a channel and is read at that channel's position",
	"node.postgres.dsn": "nothing reads it: node.postgres is inert until Milestone HA (internal/config/restart.go)",
}

func TestEverySecretAStartReadsIsReadByALiveGeneration(t *testing.T) {
	positions := config.SecretRefPositions()
	if len(positions) == 0 {
		t.Fatal("the schema walk found no #SecretRef position, so this guard is guarding nothing")
	}
	for _, position := range positions {
		_, read := readAtStart[position]
		_, unread := notReadAtStart[position]
		if read == unread {
			t.Errorf("#SecretRef position %s is classified %d times, want once: say whether a start reads it "+
				"(readAtStart, and make startupSecrets refuse it live) or why not (notReadAtStart)",
				position, map[bool]int{true: 2, false: 0}[read])
		}
	}
	for _, table := range [][]string{slices.Sorted(maps.Keys(readAtStart)), slices.Sorted(maps.Keys(notReadAtStart))} {
		for _, position := range table {
			if !slices.Contains(positions, position) {
				t.Errorf("%s is classified here but the schema has no such #SecretRef position", position)
			}
		}
	}

	reference := fmt.Sprintf("env: %q", unsetSecretEnv)
	// A static TLS block's certificate is read before its key, so it has to be
	// one: the position under test is the key.
	certPEM, _ := selfSignedPair(t)
	cert := filepath.Join(t.TempDir(), "cert.pem")
	writeFile(t, cert, certPEM)
	for position, c := range readAtStart {
		document := strings.ReplaceAll(fmt.Sprintf(c.document, reference), "@CERT@", cert)
		// Added: the node runs a generation without the reference, so the
		// edit adds it, and it is refused as a start would refuse it (#608).
		t.Run(position+"/added", func(t *testing.T) {
			next := loadDocument(t, reapplyDocument+document+"\n")
			applied := config.NewStore(loadDocument(t, reapplyDocument))
			_, _, _, err := resolveGeneration(nil, nil, nil, nil, nil, applied)(next)
			if err == nil {
				t.Fatalf("a generation that adds %s, which cannot be read, was accepted live; a start refuses it",
					c.field)
			}
			if !strings.Contains(err.Error(), c.field) || !strings.Contains(err.Error(), unsetSecretEnv) {
				t.Errorf("the refusal does not name %s and the reference: %v", c.field, err)
			}
		})
		// Unchanged: the node runs the same reference, broken on disk, and a
		// generation that leaves it as it is is applied with a warning naming
		// it (#648). An SRT input's key the node holds is kept.
		t.Run(position+"/unchanged", func(t *testing.T) {
			next := loadDocument(t, reapplyDocument+document+"\n")
			held := &srtKeyring{}
			held.keys.Store(&map[ingest.SRTRoute][]byte{{Channel: "c", Input: "main"}: []byte("a-key-it-last-read")})
			_, _, warnings, err := resolveGeneration(held, nil, nil, nil, nil, config.NewStore(next))(next)
			if err != nil {
				t.Fatalf("a generation that leaves %s as the node runs it was refused: %v", c.field, err)
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0].Path+warnings[0].Msg, c.field) ||
				!strings.Contains(warnings[0].Msg, unsetSecretEnv) {
				t.Errorf("want one warning naming %s and the reference, got %+v", c.field, warnings)
			}
		})
	}
}
