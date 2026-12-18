package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest"
)

// This file is #733 (retro #732 item 5, #752 item 1): two Enhanced RTMP inputs
// that share an app and resolve to one stream key hold one routing pair, and the
// door routes every publish for either to the first (routeForKey). The loader
// refuses the pair by reference (internal/config's ertmp-pair-* cases). Here is
// the pair by value: two references to two files that hold one key.
//
// Decided 2026-10-07: a start refuses it. A SIGHUP, a PUT and a dry run refuse a
// generation whose edit introduces it, and the running routing stays; one that
// is pre-existing, or comes from values rotated behind unchanged references, is
// a warning that the next start will refuse it, as #648 does for a reference.

// ertmpPairKey is the one value both inputs' key files hold.
const ertmpPairKey = "one-stream-key-for-two"

// ertmpPairInput is one eRTMP input of ertmpPairDocument: the channel it is on,
// as input "hi", its app, and its streamKeyRef, absent when ref is empty. One
// with no channel is the door's: its ref is listeners.rtmp.streamKeyRef.
type ertmpPairInput struct{ channel, app, ref string }

// ertmpPairPorts is each test's door port, under ertmpPairPortsMu: the
// subtests run in parallel.
var (
	ertmpPairPortsMu sync.Mutex
	ertmpPairPorts   = map[string]int{}
)

// ertmpPairDocument is reapplyDocument with an RTMP door on loopback, on one
// port per test so that an edit leaves the door as it was, and the given eRTMP
// inputs.
func ertmpPairDocument(t *testing.T, inputs ...ertmpPairInput) string {
	t.Helper()
	ertmpPairPortsMu.Lock()
	port, ok := ertmpPairPorts[t.Name()]
	if !ok {
		port = freePort(t)
		ertmpPairPorts[t.Name()] = port
	}
	ertmpPairPortsMu.Unlock()
	door := ""
	var channels string
	for _, input := range inputs {
		key := ""
		if input.ref != "" {
			key = ", streamKeyRef: " + input.ref
		}
		if input.channel == "" {
			door = key
			continue
		}
		channels += fmt.Sprintf(`
channels: %s: inputs: hi: {
	address: {transport: "ertmp", app: %q%s}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`, input.channel, input.app, key)
	}
	return reapplyDocument + fmt.Sprintf("\nlisteners: rtmp: {host: \"127.0.0.1\", port: %d%s}\n", port, door) +
		channels
}

// requirePairNamed wants what the node said to name both inputs, the app and
// the way out, and never the key (OPS-5).
func requirePairNamed(t *testing.T, said, first, second, app string) {
	t.Helper()
	for _, want := range []string{
		"channels." + first + ".inputs.hi", "channels." + second + ".inputs.hi", app,
		"give each its own app or its own streamKeyRef",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("what the node said does not name %q:\n%s", want, said)
		}
	}
	if strings.Contains(said, ertmpPairKey) {
		t.Errorf("what the node said quotes the stream key (OPS-5):\n%s", said)
	}
}

// routes is the door's table without its keys: which inputs it routes, on which
// app, in its order.
func routes(keys []ingest.ERTMPKey) []string {
	var out []string
	for _, key := range keys {
		out = append(out, key.App+" "+string(key.Channel)+"/"+key.Input)
	}
	return out
}

// TestTwoERTMPInputsResolvingToOneKeyOnOneAppFailTheStart is the start: two
// references the loader cannot tell apart from two keys, holding one value.
func TestTwoERTMPInputsResolvingToOneKeyOnOneAppFailTheStart(t *testing.T) {
	cfg := loadDocument(t, ertmpPairDocument(t,
		ertmpPairInput{"a", "shared", fmt.Sprintf("file: %q", writeStreamKeyFile(t, ertmpPairKey))},
		ertmpPairInput{"b", "shared", fmt.Sprintf("file: %q", writeStreamKeyFile(t, ertmpPairKey))},
	))
	_, err := ertmpDoorFor(t, cfg)
	if err == nil {
		t.Fatal("a document whose two eRTMP inputs on one app resolve to one key started, " +
			"so every publish for b reaches a")
	}
	requirePairNamed(t, err.Error(), "a", "b", "shared")
}

// TestAnEditThatSharesAnERTMPRoutingPairIsRefused is a generation that
// introduces the pair, refused by every arrival, with the node still routing by
// the table it had. Each edit is one of the ways #733 names: an input added,
// its app moved, its streamKeyRef pointed at another file holding a's key, or
// the door's streamKeyRef, which b falls back to, pointed at one.
func TestAnEditThatSharesAnERTMPRoutingPairIsRefused(t *testing.T) {
	for _, edit := range []string{"an input added", "an app changed", "a streamKeyRef changed",
		"the door's streamKeyRef changed"} {
		for _, arrival := range strictSecretArrivals {
			t.Run(edit+"/"+arrival, func(t *testing.T) {
				app := fmt.Sprintf("shared%d", time.Now().UnixNano())
				key := func(value string) string { return fmt.Sprintf("file: %q", writeStreamKeyFile(t, value)) }
				a := ertmpPairInput{"a", app, key(ertmpPairKey)}
				var applied, edited []ertmpPairInput
				switch edit {
				case "an input added":
					applied = []ertmpPairInput{a}
					edited = []ertmpPairInput{a, {"b", app, key(ertmpPairKey)}}
				case "an app changed":
					applied = []ertmpPairInput{a, {"b", app + "other", key(ertmpPairKey)}}
					edited = []ertmpPairInput{a, {"b", app, applied[1].ref}}
				case "a streamKeyRef changed":
					applied = []ertmpPairInput{a, {"b", app, key("b-key-of-its-own")}}
					edited = []ertmpPairInput{a, {"b", app, key(ertmpPairKey)}}
				default:
					applied = []ertmpPairInput{a, {"b", app, ""}, {"", "", key("the-doors-key")}}
					edited = []ertmpPairInput{a, {"b", app, ""}, {"", "", key(ertmpPairKey)}}
				}
				node := newReapplyNode(t, reapplyRig{document: ertmpPairDocument(t, applied...), rtmp: true})
				before := routes(node.rtmpKeys.current())

				said := node.refuseEdit(t, arrival, ertmpPairDocument(t, edited...))
				requirePairNamed(t, said, "a", "b", app)
				if after := routes(node.rtmpKeys.current()); !slices.Equal(after, before) {
					t.Errorf("a refused generation moved the door's routing: %v, then %v", before, after)
				}
				if answer := node.publishRTMP(t, app, ertmpPairKey); answer != ertmpRouted {
					t.Errorf("a's publish was %s after the refusal, want %s", answer, ertmpRouted)
				}
			})
		}
	}
}

// TestASharedERTMPRoutingPairTheEditDidNotMakeIsAWarning is the pair that comes
// from a key file rewritten behind an unchanged document, so that two inputs on
// one app that held two keys now hold one. Refusing an edit that did not make
// it fixes nothing, so each arrival applies its generation with a warning that
// the next start will refuse it: a SIGHUP over the file as it is, a dry run of
// it, and a PUT that edits a template, an edit unrelated to either input. A
// start on the same document is refused.
func TestASharedERTMPRoutingPairTheEditDidNotMakeIsAWarning(t *testing.T) {
	for _, arrival := range strictSecretArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
			app := fmt.Sprintf("rotated%d", time.Now().UnixNano())
			rotated := writeStreamKeyFile(t, "the-key-before-rotation")
			document := ertmpPairDocument(t,
				ertmpPairInput{"a", app, fmt.Sprintf("file: %q", writeStreamKeyFile(t, ertmpPairKey))},
				ertmpPairInput{"b", app, fmt.Sprintf("file: %q", rotated)},
			)
			node := newReapplyNode(t, reapplyRig{document: document, rtmp: true})
			if err := os.WriteFile(rotated, []byte(ertmpPairKey+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			said := node.warnGeneration(t, arrival)
			requirePairNamed(t, said, "a", "b", app)
			if _, err := ertmpDoorFor(t, loadDocument(t, document)); err == nil {
				t.Error("a start on the document the warning was about was not refused")
			}
		})
	}
}
