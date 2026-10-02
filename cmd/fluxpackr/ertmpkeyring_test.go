package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
)

// This file is #456: the eRTMP door's stream keys are resolved once per applied
// generation, and a publish reads none of them.
//
// Before the fix the door's Keys closure resolved every eRTMP input's
// #SecretRef on every publish, unauthenticated ones included, and a reference
// that could not be read logged at Error once per connection. The door's own
// fixture here is the one serve builds: ertmpAccept over the node's store, its
// keyring wired into the resolve that both a SIGHUP and the control API run.
// The hub's stages are idle, so no input has a branch: a publish whose key
// matches an input is refused as having no route, and one whose key matches
// none is refused as a stream key, and those two answers are what these tests
// read.

// Publishes per phase: enough that a read per publish is not mistaken for a
// read per generation.
const ertmpPublishes = 5

// ertmpUnreadable is the line a stream key that cannot be read logs, and it is
// logged once per resolution that met it. A reference whose file has gone
// therefore counts the node's reads of it.
const ertmpUnreadable = "an rtmp stream key could not be read"

// TestAnERTMPPublishReadsNoStreamKeyReference is the per-publish I/O and the
// log flood. The key file is removed once the node has started, so every read
// of it from then on fails and logs one line. Publishes read nothing: they are
// routed by the table the starting generation resolved, and log no failure. A
// generation applied by either path then reads it once, logs once, and costs
// only its own input — another tenant's key, which resolves, still routes — and
// the generation is applied rather than refused.
func TestAnERTMPPublishReadsNoStreamKeyReference(t *testing.T) {
	t.Setenv("FLUXPACKR_TEST_RTMP_OTHER_TENANT_KEY", "the-other-tenants-key")
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			app := fmt.Sprintf("reads%d", time.Now().UnixNano())
			keyFile := writeStreamKeyFile(t, "the-stream-key")
			document := ertmpReapplyDocument(t, map[string]string{
				app:           fmt.Sprintf("file: %q", keyFile),
				app + "other": `env: "FLUXPACKR_TEST_RTMP_OTHER_TENANT_KEY"`,
			})
			node := newReapplyNode(t, reapplyRig{document: document, rtmp: true})

			if err := os.Remove(keyFile); err != nil {
				t.Fatalf("removing the key file: %v", err)
			}
			var answers []string
			for range ertmpPublishes {
				answers = append(answers, node.publishRTMP(t, app, "the-stream-key"))
			}
			if reads := strings.Count(node.log.String(), ertmpUnreadable); reads != 0 {
				t.Errorf("%d publishes read the stream key's reference %d times; a publish must read none, "+
					"only a generation does", ertmpPublishes, reads)
			}
			for i, answer := range answers {
				if answer != ertmpRouted {
					t.Errorf("publish %d with the key the generation resolved was %s, want %s",
						i+1, answer, ertmpRouted)
				}
			}

			node.applyGeneration(t, arrival)
			for range ertmpPublishes {
				if answer := node.publishRTMP(t, app, "the-stream-key"); answer != ertmpUnknownKey {
					t.Errorf("a publish after a generation that could not read its key was %s, want %s",
						answer, ertmpUnknownKey)
				}
			}
			if reads := strings.Count(node.log.String(), ertmpUnreadable); reads != 1 {
				t.Errorf("one generation and %d publishes logged the unreadable key %d times, want once:\n%s",
					ertmpPublishes, reads, node.log)
			}
			if answer := node.publishRTMP(t, app+"other", "the-other-tenants-key"); answer != ertmpRouted {
				t.Errorf("one tenant's unreadable key took another's off air: its publish was %s, want %s",
					answer, ertmpRouted)
			}
			if strings.Contains(node.log.String(), "the-stream-key") ||
				strings.Contains(node.log.String(), "the-other-tenants-key") {
				t.Errorf("a stream key is in the node's log (OPS-5):\n%s", node.log)
			}
		})
	}
}

// TestAnERTMPStreamKeyRewrittenBehindItsReferenceIsTheNextGenerations is the
// consequence #456 states: a key file rewritten with no SIGHUP and no
// transaction takes effect at the next applied generation, not at the next
// publish, which is how every other secret in this node is read. And it does
// take effect then, by either path.
func TestAnERTMPStreamKeyRewrittenBehindItsReferenceIsTheNextGenerations(t *testing.T) {
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			app := fmt.Sprintf("rotated%d", time.Now().UnixNano())
			keyFile := writeStreamKeyFile(t, "the-first-stream-key")
			node := newReapplyNode(t, reapplyRig{
				document: ertmpReapplyDocument(t, map[string]string{app: fmt.Sprintf("file: %q", keyFile)}),
				rtmp:     true,
			})

			if err := os.WriteFile(keyFile, []byte("the-second-stream-key\n"), 0o600); err != nil {
				t.Fatalf("rewriting the key file: %v", err)
			}
			if answer := node.publishRTMP(t, app, "the-second-stream-key"); answer != ertmpUnknownKey {
				t.Errorf("the rewritten key was %s before any generation read it, want %s: "+
					"a publish read the reference", answer, ertmpUnknownKey)
			}
			if answer := node.publishRTMP(t, app, "the-first-stream-key"); answer != ertmpRouted {
				t.Errorf("the key the running generation resolved was %s, want %s", answer, ertmpRouted)
			}

			node.applyGeneration(t, arrival)
			if answer := node.publishRTMP(t, app, "the-second-stream-key"); answer != ertmpRouted {
				t.Errorf("the rewritten key was %s after a %s applied a generation, want %s: "+
					"the generation did not re-resolve the door's keys", answer, arrival, ertmpRouted)
			}
			if answer := node.publishRTMP(t, app, "the-first-stream-key"); answer != ertmpUnknownKey {
				t.Errorf("the replaced key was %s after a %s applied a generation, want %s",
					answer, arrival, ertmpUnknownKey)
			}
		})
	}
}

// The two answers publishRTMP reads off the door.
const (
	ertmpRouted     = "refused for want of a branch (its key matched an input)"
	ertmpUnknownKey = "refused as matching no stream key"
)

// ertmpReapplyDocument is reapplyDocument with an RTMP door on loopback and one
// channel per app, named for it, whose one eRTMP input's streamKeyRef is the
// app's reference.
func ertmpReapplyDocument(t *testing.T, refs map[string]string) string {
	t.Helper()
	document := reapplyDocument + fmt.Sprintf("\nlisteners: rtmp: {host: \"127.0.0.1\", port: %d}\n", freePort(t))
	for app, ref := range refs {
		document += fmt.Sprintf(`
channels: %[1]s: inputs: hi: {
	address: {transport: "ertmp", app: "%[1]s", streamKeyRef: %[2]s}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`, app, ref)
	}
	return document
}

// writeStreamKeyFile writes key to a file of the test's own and returns its path.
func writeStreamKeyFile(t *testing.T, key string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stream-key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatalf("writing the key file: %v", err)
	}
	return path
}

// applyGeneration applies a generation the way arrival says, with nothing in
// the document the door cares about changed: a SIGHUP over the file as it is,
// or a transaction on the template the fixture edits.
func (n *reapplyNode) applyGeneration(t *testing.T, arrival string) {
	t.Helper()
	if arrival == "SIGHUP" {
		n.supervision.reapply()
		n.requireApplied(t, nil)
		return
	}
	n.requireApplied(t, n.put(t, `{heartbeatInterval: "2h"}`))
}

// publishRTMP is one publish of key to app on the rig's rtmp engine, and the
// door's answer, read off the line it logs before it tells the publisher.
func (n *reapplyNode) publishRTMP(t *testing.T, app, key string) string {
	t.Helper()
	const refused = "the rtmp door refused a publish"

	before := len(n.log.String())
	target, err := url.Parse("rtmp://" + n.rtmp + "/" + app + "#" + key)
	if err != nil {
		t.Fatalf("parsing the publish target: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := &gortmplib.Client{URL: target, Publish: true}
	if err := client.Initialize(ctx); err == nil {
		client.Close()
	}

	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		said := n.log.String()[before:]
		switch {
		case !strings.Contains(said, refused):
		case strings.Contains(said, "stream key matches no input"):
			return ertmpUnknownKey
		case strings.Contains(said, "reason=route"):
			return ertmpRouted
		default:
			t.Fatalf("the door refused the publish for a reason this test does not expect:\n%s", said)
		}
	}
	t.Fatalf("the door said nothing about a publish to %s:\n%s", app, n.log.String()[before:])
	return ""
}
