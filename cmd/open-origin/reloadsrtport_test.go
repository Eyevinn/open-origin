package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
)

// This file is dev-615. Load checks a udp or rtp input against the SRT door the
// next document declares (dev-524), but listeners.srt.port is restart-only: a
// reload that moves it leaves the door bound where it was. An input the same
// reload adds on the old port passed every check and then collided with the
// still-bound door when it started. The node now checks next's inputs against
// the door it bound too, by every path a generation arrives.

func TestAnInputOnThePortTheBoundSRTDoorStillHoldsIsRefused(t *testing.T) {
	bound, moved := freePort(t), freePort(t)
	door := func(port int) string {
		return fmt.Sprintf("\nlisteners: srt: {host: \"127.0.0.1\", port: %d}\n", port)
	}
	input := func(port int) string {
		return fmt.Sprintf(`
channels: onport: inputs: hi: {
	address: {transport: "udp", host: "127.0.0.1", port: %d}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000, pid: 256}]
}
`, port)
	}
	document := reapplyDocument + door(bound)
	const field = "channels.onport.inputs.hi.address.port"

	for _, c := range []struct {
		name    string
		edited  string
		refused bool
	}{
		{"the door moved and an input took its old port", reapplyDocument + door(moved) + input(bound), true},
		{"the door moved and an input took another port", reapplyDocument + door(moved) + input(freePort(t)), false},
	} {
		for _, arrival := range strictSecretArrivals {
			t.Run(c.name+"/"+arrival, func(t *testing.T) {
				node := newReapplyNode(t, reapplyRig{document: document, srt: true})

				response := httptest.NewRecorder()
				switch arrival {
				case "SIGHUP":
					if err := os.WriteFile(node.path, []byte(c.edited), 0o600); err != nil {
						t.Fatalf("editing the document: %v", err)
					}
					node.supervision.reapply()
				case "dry run":
					node.control.ServeHTTP(response, node.request(t, http.MethodPost, "/api/config/validate", c.edited))
				default:
					node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", c.edited))
				}
				said := node.log.String() + response.Body.String()

				if !c.refused {
					if arrival != "dry run" && node.configs.Generation() != 2 {
						t.Errorf("a %s whose input is clear of the bound door was not applied:\n%s", arrival, said)
					}
					if arrival != "SIGHUP" && response.Code != http.StatusOK {
						t.Errorf("a %s whose input is clear of the bound door = %d: %s", arrival, response.Code, said)
					}
					return
				}
				if generation := node.configs.Generation(); generation != 1 {
					t.Errorf("a %s that puts an input on the bound SRT door's port %d was applied: generation %d\n%s",
						arrival, bound, generation, said)
				}
				if arrival != "SIGHUP" {
					if response.Code != http.StatusUnprocessableEntity {
						t.Errorf("the %s = %d, want %d: %s", arrival, response.Code, http.StatusUnprocessableEntity, said)
					}
					// A field error, carried as one, the way Load's dev-524 refusal is.
					if !strings.Contains(response.Body.String(), `"path": "`+field+`"`) {
						t.Errorf("the %s's 422 does not carry the input's path as a field error:\n%s",
							arrival, response.Body)
					}
				}
				for _, want := range []string{field, fmt.Sprint(bound), "running SRT door"} {
					if !strings.Contains(said, want) {
						t.Errorf("the refusal does not name %q:\n%s", want, said)
					}
				}
			})
		}
	}
}

// TestANodeThatBoundNoSRTDoorChecksNoInputAgainstOne is the row the reload test
// above cannot reach, since its rig binds a door: srtDoor hands a node without
// one a keyring with no bound address, and resolveGeneration then checks no
// input against a door that does not exist. The same keyring with an address
// refuses the same generation, which is what makes the first answer mean
// something.
func TestANodeThatBoundNoSRTDoorChecksNoInputAgainstOne(t *testing.T) {
	const port = 6000
	next := loadDocument(t, reapplyDocument+fmt.Sprintf(`
channels: c: inputs: hi: {
	address: {transport: "udp", host: "127.0.0.1", port: %d}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000, pid: 256}]
}
`, port))

	if _, _, _, _, err := resolveGeneration(&srtKeyring{}, nil, nil, nil, nil, nil, nil)(next); err != nil {
		t.Errorf("a node that bound no SRT door refused an input on port %d: %v", port, err)
	}
	bound := &srtKeyring{bound: &config.ListenerConfig{Host: "127.0.0.1", Port: port}}
	if _, _, _, _, err := resolveGeneration(bound, nil, nil, nil, nil, nil, nil)(next); err == nil {
		t.Errorf("a node whose door is bound on port %d accepted an input on it", port)
	}
}

// loadDocument loads document the way serve does, from a file.
func loadDocument(t *testing.T, document string) *config.Config {
	t.Helper()
	sources, err := (&serveFlags{configPath: writeConfig(t, document)}).sources()
	if err != nil {
		t.Fatalf("resolving the sources: %v", err)
	}
	cfg, err := config.Load(sources...)
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	return cfg
}
