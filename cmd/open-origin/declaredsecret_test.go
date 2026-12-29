package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// This file is dev-490: a *declared* credential reference that resolves to a value
// no peer could present is refused where an unreadable one is, rather than
// installed. config.ResolveSecret returns an empty value without refusing it,
// and before the fix srtPassphrases stored one for its route, SRTDoor.keyFor
// read it as absent and served the door's key instead — or, on a door with
// none, skipped the encryption check and admitted an unencrypted peer that
// knew the streamid. Scope C of dev-489 folded in the length: SRT's spec gives a
// passphrase 10 to 79 bytes, and gosrt checks that only on Dial, so an
// out-of-range key on the door or a listener input loaded and then admitted no
// spec-conforming encoder ever.

// TestADeclaredSRTPassphraseOutsideTheSpecsRangeFailsTheStart is the startup
// half: srtDoor, the function serve binds the door with, refuses a declared
// passphrase — the door's own or an input's — that is empty or outside 10 to 79
// bytes, and admits the two ends of the range.
func TestADeclaredSRTPassphraseOutsideTheSpecsRangeFailsTheStart(t *testing.T) {
	const env = "OPEN_ORIGIN_TEST_SRT_DECLARED_KEY"
	ref := &config.SecretRef{Env: env}
	declarers := map[string]func(*config.Config){
		"the door's": func(c *config.Config) { c.Listeners.SRT.PassphraseRef = ref },
		"an input's": func(c *config.Config) {
			c.Channels["ladder"] = config.ChannelConfig{Inputs: map[string]config.Input{
				"hi": {Address: config.Address{
					Transport: "srt", Mode: "listener", StreamID: "ladder/hi", PassphraseRef: ref,
				}},
			}}
		},
	}
	for declarer, declare := range declarers {
		for _, length := range []int{0, 9, 10, 79, 80} {
			t.Run(fmt.Sprintf("%s/%d bytes", declarer, length), func(t *testing.T) {
				value := strings.Repeat("k", length)
				t.Setenv(env, value)
				previous := ingest.InstallSRT(nil)
				t.Cleanup(func() { ingest.InstallSRT(previous) })

				door, _, err := srtDoor(config.NewStore(srtConfig(t, declare)),
					timing.NewScriptedClock(srtDoorEpoch), monitor.NewHealth(timing.NewScriptedClock(srtDoorEpoch)),
					slog.New(slog.DiscardHandler), false)
				if door != nil {
					_ = door.Close()
				}
				accepted := length >= 10 && length <= 79
				switch {
				case accepted && err != nil:
					t.Fatalf("%s %d-byte passphrase, inside SRT's 10 to 79, failed the start: %v",
						declarer, length, err)
				case !accepted && err == nil:
					t.Fatalf("%s declared %d-byte passphrase started the node: no spec-conforming peer "+
						"can present it, and an empty one leaves the input unencrypted", declarer, length)
				case !accepted && !strings.Contains(err.Error(), ref.String()):
					t.Errorf("the refusal does not name the reference %s: %v", ref, err)
				case !accepted && length > 0 && strings.Contains(err.Error(), value):
					t.Errorf("the refusal quotes the passphrase (OPS-5): %v", err)
				}
			})
		}
	}
}

// TestAnSRTInputKeyThatResolvesToNoKeyRefusesTheGeneration is the reload half:
// a channel added by SIGHUP, the control API or its dry run, whose SRT listener
// input's passphraseRef resolves empty or to 9 bytes, is refused before the swap
// — dev-450's resolve-error path — and the node keeps the generation it has. Before
// the fix the generation was applied and the route installed with an empty key,
// which the door, having none of its own, read as "no encryption".
//
// Nothing the refused generation declared runs, so an unencrypted peer dialling
// the route is refused rather than admitted.
func TestAnSRTInputKeyThatResolvesToNoKeyRefusesTheGeneration(t *testing.T) {
	const env = "OPEN_ORIGIN_TEST_SRT_KEY_THAT_IS_NO_KEY"
	for _, value := range []string{"", "nine-byte"} {
		for _, arrival := range []string{"SIGHUP", "control API", "dry run"} {
			t.Run(fmt.Sprintf("%d bytes/%s", len(value), arrival), func(t *testing.T) {
				t.Setenv(env, value)
				document := srtReapplyDocument(t)
				node := newReapplyNode(t, reapplyRig{document: document, srt: true})

				channel := fmt.Sprintf("nokey%d", time.Now().UnixNano())
				response := node.declare(t, arrival, channel, srtListenerAddress(channel, env))
				refusal := node.log.String()
				if response != nil {
					if response.Code != http.StatusUnprocessableEntity {
						t.Errorf("a %s whose input key resolves to %d bytes = %d, want %d: %s",
							arrival, len(value), response.Code, http.StatusUnprocessableEntity, response.Body)
					}
					if file := string(node.file(t)); file != document {
						t.Errorf("a refused %s wrote the file:\n%s", arrival, file)
					}
					refusal = response.Body.String()
				} else if !strings.Contains(refusal, "keeping the current configuration") {
					t.Errorf("the refused reload did not say it was keeping what it had:\n%s", refusal)
				}
				if !strings.Contains(refusal, env) {
					t.Errorf("the refusal does not name the reference:\n%s", refusal)
				}
				if generation := node.configs.Generation(); generation != 1 {
					t.Errorf("a generation whose input key resolves to %d bytes was applied: "+
						"the node is at generation %d", len(value), generation)
				}
				if conn, err := dialSRT(node.door, channel, ""); err == nil {
					_ = conn.Close()
					t.Error("the door admitted an unencrypted connection to an input whose document declares a key")
				}
			})
		}
	}
}

// TestAnEmptyERTMPStreamKeyIsReportedAndRefused is the eRTMP half: an empty
// stream key can never match — the door refuses an empty presented key — so it
// used to be installed without a word, and every publish on its input was then
// refused as matching no stream key with nothing naming the cause. It is now
// reported as an unreadable key is (dev-456): it fails the start. A later
// generation that leaves the reference as it was is applied with a warning
// naming the field and the reference (dev-648), and every tenant keeps the table
// the node runs, the emptied one with the key it last read.
func TestAnEmptyERTMPStreamKeyIsReported(t *testing.T) {
	const env = "OPEN_ORIGIN_TEST_RTMP_KEY_THAT_EMPTIES"
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_OTHER_TENANT_KEY", "the-other-tenants-key")

	t.Run("at startup", func(t *testing.T) {
		t.Setenv("OPEN_ORIGIN_TEST_RTMP_KEY", "")
		keys, err := ertmpKeys(ertmpConfig(t, nil))
		if err == nil {
			t.Fatal("a document whose stream key resolves empty resolved without a problem")
		}
		if !strings.Contains(err.Error(), "env:OPEN_ORIGIN_TEST_RTMP_KEY") {
			t.Errorf("the problem does not name the reference: %v", err)
		}
		if len(keys) != 0 {
			t.Errorf("the empty key was installed: %+v", keys)
		}
	})

	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Setenv(env, "the-stream-key")
			app := fmt.Sprintf("emptied%d", time.Now().UnixNano())
			node := newReapplyNode(t, reapplyRig{rtmp: true, document: ertmpReapplyDocument(t, map[string]string{
				app:           fmt.Sprintf("env: %q", env),
				app + "other": `env: "OPEN_ORIGIN_TEST_RTMP_OTHER_TENANT_KEY"`,
			})})

			if err := os.Setenv(env, ""); err != nil {
				t.Fatal(err)
			}
			said := node.warnGeneration(t, arrival)
			for _, named := range []string{env, "channels." + app + ".inputs.hi.address.streamKeyRef"} {
				if !strings.Contains(said, named) {
					t.Errorf("the warning does not name %s:\n%s", named, said)
				}
			}
			if answer := node.publishRTMP(t, app, "the-stream-key"); answer != ertmpRouted {
				t.Errorf("a publish with the key the node last read was %s, want %s (dev-648)", answer, ertmpRouted)
			}
			if answer := node.publishRTMP(t, app+"other", "the-other-tenants-key"); answer != ertmpRouted {
				t.Errorf("another tenant's publish was %s after the generation, want %s",
					answer, ertmpRouted)
			}
		})
	}
}
