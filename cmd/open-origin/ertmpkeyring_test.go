package main

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"

	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// This file is dev-456: the eRTMP door's stream keys are resolved once per applied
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

// ertmpUnreadable is the line the keyring logs when it installs a generation
// with a stream key it could not read. Since dev-608 that happens only on a
// generation without an RTMP door, while the door bound at start still runs:
// one with a door is refused before anything is installed. Before dev-456 every
// publish logged it, so a count of it here is a count of reads made outside a
// generation, and it must stay zero.
const ertmpUnreadable = "an rtmp stream key could not be read"

// TestAnERTMPPublishReadsNoStreamKeyReference is the per-publish I/O and the
// log flood. The key file is removed once the node has started. Publishes read
// nothing: they are routed by the table the starting generation resolved, and
// log no failure. A generation by either path then reads it and cannot. The
// edit left the reference as it was, so the generation is applied with a
// warning that the next start will refuse it (dev-648), and the node keeps the key
// it last read: the table still routes both tenants, the first with the key the
// start resolved.
func TestAnERTMPPublishReadsNoStreamKeyReference(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_OTHER_TENANT_KEY", "the-other-tenants-key")
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
			app := fmt.Sprintf("reads%d", time.Now().UnixNano())
			keyFile := writeStreamKeyFile(t, "the-stream-key")
			document := ertmpReapplyDocument(t, map[string]string{
				app:           fmt.Sprintf("file: %q", keyFile),
				app + "other": `env: "OPEN_ORIGIN_TEST_RTMP_OTHER_TENANT_KEY"`,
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

			said := node.warnGeneration(t, arrival)
			if !strings.Contains(said, keyFile) {
				t.Errorf("the warning does not name the reference that could not be read:\n%s", said)
			}
			for range ertmpPublishes {
				if answer := node.publishRTMP(t, app, "the-stream-key"); answer != ertmpRouted {
					t.Errorf("a publish with the key the node last read was %s after a generation that could "+
						"not read it, want %s: the node did not keep the last good key (dev-648)", answer, ertmpRouted)
				}
			}
			if reads := strings.Count(node.log.String(), ertmpUnreadable); reads != 0 {
				t.Errorf("a generation and %d publishes logged the unreadable key %d times through the "+
					"no-door path, want none:\n%s", ertmpPublishes, reads, node.log)
			}
			if answer := node.publishRTMP(t, app+"other", "the-other-tenants-key"); answer != ertmpRouted {
				t.Errorf("another tenant's publish was %s after the generation, want %s",
					answer, ertmpRouted)
			}
			for _, text := range []string{node.log.String(), said} {
				if strings.Contains(text, "the-stream-key") || strings.Contains(text, "the-other-tenants-key") {
					t.Errorf("a stream key is in the node's log or its answer (OPS-5):\n%s", text)
				}
			}
		})
	}
}

// TestAnERTMPStreamKeyRewrittenBehindItsReferenceIsTheNextGenerations is the
// consequence dev-456 states: a key file rewritten with no SIGHUP and no
// transaction takes effect at the next applied generation, not at the next
// publish, which is how every other secret in this node is read. And it does
// take effect then, by either path.
func TestAnERTMPStreamKeyRewrittenBehindItsReferenceIsTheNextGenerations(t *testing.T) {
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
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
// door's answer, read off the refusal counter it moves before it tells the
// publisher. Not off its log line: the door logs a repeated refusal at most once
// a minute (dev-1153), and the counter counts every one.
func (n *reapplyNode) publishRTMP(t *testing.T, app, key string) string {
	t.Helper()

	before := n.rtmpRefusals(t)
	target, err := url.Parse("rtmp://" + n.rtmp + "/" + app + "#" + key)
	if err != nil {
		t.Fatalf("parsing the publish target: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer cancel()
	client := &gortmplib.Client{URL: target, Publish: true}
	if err := client.Initialize(ctx); err == nil {
		client.Close()
	}

	for deadline := time.Now().Add(testsupport.WaitCap(t)); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		after := n.rtmpRefusals(t)
		switch {
		case maps.Equal(before, after):
		case after[ingest.RefusedStreamKey] > before[ingest.RefusedStreamKey]:
			return ertmpUnknownKey
		case after[ingest.RefusedRoute] > before[ingest.RefusedRoute]:
			return ertmpRouted
		default:
			t.Fatalf("the door refused the publish for a reason this test does not expect: %v, was %v\n%s",
				after, before, n.log)
		}
	}
	t.Fatalf("the door counted nothing for a publish to %s:\n%s", app, n.log)
	return ""
}

// rtmpRefusals is the rig's rtmp engine's open_origin_ingest_refusals_total, by
// reason.
func (n *reapplyNode) rtmpRefusals(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := n.rtmpCounts.Registry().Gather()
	if err != nil {
		t.Fatalf("gathering the rtmp engine's counters: %v", err)
	}
	counts := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "open_origin_ingest_refusals_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "reason" {
					counts[label.GetValue()] = metric.GetCounter().GetValue()
				}
			}
		}
	}
	return counts
}
