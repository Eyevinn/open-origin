package main

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// This file is #774, decided on #732 item 3: an eRTMP stream key, an input's or
// the door's, and the CMAF-Ingest credential, bearer or the whole basic
// "user:password", have SRT's floor of 10 bytes. A door answers a wrong guess
// as fast as one is sent, so a short key falls in well under a second. A start
// refuses one; a running node follows #648's rule, as #490's SRT check does:
// an edit that adds or changes the reference is refused, and a value rotated
// below the floor behind an unchanged reference is a warning.

const floorRefusal = "shorter than 10 bytes"

// TestADoorSecretShorterThanTenBytesFailsTheStart is the start half, through
// the functions a start binds the doors with: 9 bytes is refused, naming the
// field, the reference and the floor and never the value, and 10 is accepted.
func TestADoorSecretShorterThanTenBytesFailsTheStart(t *testing.T) {
	const env = "OPEN_ORIGIN_TEST_774_FLOOR"
	ref := config.SecretRef{Env: env}
	cmaf := func(mode string) func(*testing.T) error {
		return func(*testing.T) error {
			clock := timing.NewScriptedClock(time.Now())
			door, err := cmafIngestHandler(
				cmafIngestListeners(config.IngestAuthConfig{Mode: mode, CredentialRef: &ref}),
				nil, clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler))
			if door != nil {
				_ = door.Close()
			}
			return err
		}
	}
	for _, c := range []struct {
		name   string
		field  string
		values [2]string // 9 bytes, then 10
		start  func(*testing.T) error
	}{
		{"an input's stream key", "channels.ladder.inputs.hi.address.streamKeyRef",
			[2]string{"nine-byte", "ten-bytes!"},
			func(t *testing.T) error {
				_, err := ertmpKeys(ertmpConfig(t, func(c *config.Config) {
					c.Channels["ladder"].Inputs["hi"] = withStreamKeyRef(c, &ref)
				}))
				return err
			}},
		{"the door's stream key", "listeners.rtmp.streamKeyRef, which channels.ladder.inputs.hi falls back to",
			[2]string{"nine-byte", "ten-bytes!"},
			func(t *testing.T) error {
				_, err := ertmpKeys(ertmpConfig(t, func(c *config.Config) {
					c.Channels["ladder"].Inputs["hi"] = withStreamKeyRef(c, nil)
					c.Listeners.RTMP.StreamKeyRef = &ref
				}))
				return err
			}},
		{"a bearer credential", "listeners.cmafIngest.auth.credentialRef",
			[2]string{"nine-byte", "ten-bytes!"}, cmaf("bearer")},
		// The floor is on the whole user:password, which is what the door compares.
		{"a basic credential", "listeners.cmafIngest.auth.credentialRef",
			[2]string{"user:pass", "user:passw"}, cmaf("basic")},
	} {
		for _, value := range c.values {
			t.Run(fmt.Sprintf("%s/%d bytes", c.name, len(value)), func(t *testing.T) {
				t.Setenv(env, value)
				err := c.start(t)
				if len(value) >= 10 {
					if err != nil {
						t.Fatalf("a %d-byte secret failed the start: %v", len(value), err)
					}
					return
				}
				if err == nil {
					t.Fatalf("a %d-byte secret started the node", len(value))
				}
				requireNamesNotValue(t, err.Error(), c.field, ref.String(), value)
				if !strings.Contains(err.Error(), floorRefusal) {
					t.Errorf("the refusal does not say %q: %v", floorRefusal, err)
				}
			})
		}
	}
}

// withStreamKeyRef is the fixture's one eRTMP input with its own key read from
// ref, or with none.
func withStreamKeyRef(c *config.Config, ref *config.SecretRef) config.Input {
	input := c.Channels["ladder"].Inputs["hi"]
	input.Address.StreamKeyRef = ref
	return input
}

// TestADoorSecretShorterThanTenBytesIsJudgedLive is the running half, for each
// way a generation arrives. "added": an edit that adds an eRTMP input, points
// the door's key or the CMAF credential at a 9-byte value is refused as a start
// would refuse it. "rotated": the value behind a reference the edit leaves as
// it was is rotated to 9 bytes; the generation is applied, with a warning that
// the next start will refuse it, and an eRTMP door keeps the key it last read.
func TestADoorSecretShorterThanTenBytesIsJudgedLive(t *testing.T) {
	const (
		goodEnv  = "OPEN_ORIGIN_TEST_774_GOOD"
		shortEnv = "OPEN_ORIGIN_TEST_774_SHORT"
		good     = "a-twenty-byte-secret"
		short    = "nine-byte"
	)
	goodRef, shortRef := fmt.Sprintf("env: %q", goodEnv), fmt.Sprintf("env: %q", shortEnv)
	channel := func(app, ref string) string {
		key := ""
		if ref != "" {
			key = ", streamKeyRef: " + ref
		}
		return fmt.Sprintf(`
channels: %[1]s: inputs: hi: {
	address: {transport: "ertmp", app: "%[1]s"%[2]s}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`, app, key)
	}
	for _, c := range []struct {
		name     string
		rig      func(document string) reapplyRig
		document func(t *testing.T) string
		edit     func(document string) string
		field    string
		app      string // an eRTMP route the node must keep serving its key on
	}{
		{"an input's stream key",
			func(d string) reapplyRig { return reapplyRig{document: d, rtmp: true} },
			func(t *testing.T) string { return ertmpReapplyDocument(t, map[string]string{"keyed": goodRef}) },
			func(d string) string { return d + channel("added", shortRef) },
			"channels.keyed.inputs.hi.address.streamKeyRef", "keyed"},
		{"the door's stream key",
			func(d string) reapplyRig { return reapplyRig{document: d, rtmp: true} },
			func(t *testing.T) string {
				return reapplyDocument + fmt.Sprintf("\nlisteners: rtmp: {host: \"127.0.0.1\", port: %d, "+
					"streamKeyRef: %s}\n", freePort(t), goodRef) + channel("keyed", "")
			},
			func(d string) string { return strings.Replace(d, goodRef, shortRef, 1) },
			"listeners.rtmp.streamKeyRef, which channels.keyed.inputs.hi falls back to", "keyed"},
		{"the CMAF-Ingest credential",
			func(d string) reapplyRig { return reapplyRig{document: d, burst: true} },
			func(t *testing.T) string {
				return reapplyDocument + fmt.Sprintf("\nlisteners: cmafIngest: {host: \"127.0.0.1\", port: %d, "+
					"auth: {mode: \"basic\", credentialRef: %s}}\n", freePort(t), goodRef)
			},
			func(d string) string { return strings.Replace(d, goodRef, shortRef, 1) },
			"listeners.cmafIngest.auth.credentialRef", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			document := c.document(t)
			for _, arrival := range strictSecretArrivals {
				start := func(t *testing.T) *reapplyNode {
					t.Setenv(goodEnv, good)
					t.Setenv(shortEnv, short)
					return newReapplyNode(t, c.rig(document))
				}
				t.Run(arrival+"/added", func(t *testing.T) {
					said := start(t).refuseEdit(t, arrival, c.edit(document))
					field := c.field
					if c.name == "an input's stream key" {
						field = "channels.added.inputs.hi.address.streamKeyRef"
					}
					requireNamesNotValue(t, said, field, shortEnv, short, good)
					if !strings.Contains(said, floorRefusal) {
						t.Errorf("the refusal does not say %q:\n%s", floorRefusal, said)
					}
				})
				t.Run(arrival+"/rotated", func(t *testing.T) {
					node := start(t)
					if err := os.Setenv(goodEnv, short); err != nil {
						t.Fatal(err)
					}
					said := node.warnGeneration(t, arrival)
					requireWarned(t, said, c.field, goodEnv, short, good)
					if !strings.Contains(said, floorRefusal) {
						t.Errorf("the warning does not say %q:\n%s", floorRefusal, said)
					}
					if c.app != "" && arrival != "dry run" {
						if answer := node.publishRTMP(t, c.app, good); answer != ertmpRouted {
							t.Errorf("a publish with the key the node last read was %s, want %s (#648)",
								answer, ertmpRouted)
						}
					}
				})
			}
		})
	}
}
