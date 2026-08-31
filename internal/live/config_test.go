package live

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
)

// This file is the other untagged half of internal/live, alongside
// probe_test.go: it checks the committed hack/live/*.cue.tmpl scenario
// templates and the multicast interface-resolution helper, both without
// starting a process or opening a socket. TestEveryLiveTemplateRendersToA
// ValidConfiguration replaces every declared @TOKEN@, rejects any token a
// template declares that the test has no replacement for, rejects any token
// left unreplaced after substitution, and validates the rendered document
// through the real config.Load — the same two-directional discipline
// fixtureclaims_test.go and fuzztargets_test.go use for their own
// enumerations, applied here to scenario config rather than test source.
// resolveInterfaceName is tested directly because interfaceNameForIP's own
// net.Interfaces() call cannot be driven from a table.

type namedInterfaceAddress struct{ name, address string }

func resolveInterfaceName(ip string, addresses []namedInterfaceAddress) (string, error) {
	want := net.ParseIP(ip)
	if want == nil {
		return "", fmt.Errorf("LIVE_MULTICAST_LOCALADDR %q is not an IP address", ip)
	}
	for _, candidate := range addresses {
		parsed, _, err := net.ParseCIDR(candidate.address)
		if err == nil && parsed.Equal(want) {
			return candidate.name, nil
		}
	}
	return "", fmt.Errorf("LIVE_MULTICAST_LOCALADDR %q does not belong to a local interface", ip)
}

//nolint:unused // Called by the live-tagged harness; ordinary lint omits that file.
func interfaceNameForIP(ip string) (string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var addresses []namedInterfaceAddress
	for _, iface := range interfaces {
		assigned, err := iface.Addrs()
		if err != nil {
			return "", err
		}
		for _, address := range assigned {
			addresses = append(addresses, namedInterfaceAddress{iface.Name, address.String()})
		}
	}
	return resolveInterfaceName(ip, addresses)
}

var tokenPattern = regexp.MustCompile(`@[A-Z0-9_]+@`)

func RenderTemplate(body []byte, replacements map[string]string) ([]byte, error) {
	rendered := string(body)
	for token, value := range replacements {
		rendered = strings.ReplaceAll(rendered, "@"+token+"@", value)
	}
	if token := tokenPattern.FindString(rendered); token != "" {
		return nil, fmt.Errorf("unreplaced live template token %s", token)
	}
	return []byte(rendered), nil
}

func TestEveryLiveTemplateRendersToAValidConfiguration(t *testing.T) {
	templates, err := filepath.Glob(filepath.Join("..", "..", "hack", "live", "*.cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(templates) == 0 {
		t.Fatal("no live templates found")
	}
	segdir := t.TempDir()
	values := map[string]string{"CONTROL_PORT": "18080", "PUBLIC_PORT": "18081", "INPUT_HI_PORT": "15000", "INPUT_MID_PORT": "15001", "INPUT_LO_PORT": "15002", "SEGDIR": strconv.Quote(segdir), "MULTICAST_GROUP": "239.192.0.77", "MULTICAST_INTERFACE": "en0"}
	for _, name := range templates {
		t.Run(filepath.Base(name), func(t *testing.T) {
			body, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			declared := tokenPattern.FindAllString(string(body), -1)
			for _, token := range declared {
				key := strings.Trim(token, "@")
				if _, ok := values[key]; !ok {
					t.Fatalf("template declares %s without a test replacement", token)
				}
			}
			rendered, err := RenderTemplate(body, values)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(config.FromBytes(name, rendered))
			if err != nil {
				t.Fatalf("rendered template is invalid: %v\n%s", err, rendered)
			}
			assertScenarioTemplate(t, filepath.Base(name), cfg, segdir)
		})
	}
}

func assertScenarioTemplate(t *testing.T, name string, cfg *config.Config, segdir string) {
	t.Helper()
	ladder := cfg.Channels["ladder"]
	switch name {
	case "spill.cue.tmpl":
		if cfg.Node.SegDir != segdir || int64(cfg.Node.SegDirQuota) != 1<<30 {
			t.Fatalf("spill storage = {%q, %d}, want rendered segdir and 1 GiB", cfg.Node.SegDir, cfg.Node.SegDirQuota)
		}
		if ladder.Window.String() != "1m0s" {
			t.Fatalf("spill window = %s, want 60s", ladder.Window)
		}
	case "quota.cue.tmpl":
		if cfg.Node.SegDir != segdir || int64(cfg.Node.SegDirQuota) != 1<<20 {
			t.Fatalf("quota storage = {%q, %d}, want rendered segdir and 1 MiB", cfg.Node.SegDir, cfg.Node.SegDirQuota)
		}
		if ladder.Window.String() != "1m0s" || int64(cfg.Node.SegDirQuota)*8 >= int64(ladder.Inputs["hi"].Tracks[0].Bandwidth)*60 {
			t.Fatalf("quota must be deliberately below the 60-second video window: quota=%d window=%s", cfg.Node.SegDirQuota, ladder.Window)
		}
	case "reconfigure.cue.tmpl":
		if len(ladder.Inputs) != 3 {
			t.Fatalf("reconfigure inputs = %d, want three-rendition ladder", len(ladder.Inputs))
		}
		var tracks []string
		for _, input := range ladder.Inputs {
			for _, track := range input.Tracks {
				tracks = append(tracks, track.Name)
			}
		}
		slices.Sort(tracks)
		if !slices.Equal(tracks, []string{"a-main", "v1080", "v540", "v720"}) {
			t.Fatalf("reconfigure tracks = %v, want complete ladder", tracks)
		}
	case "multicast.cue.tmpl":
		address := ladder.Inputs["multicast"].Address
		if address.Host != "239.192.0.77" || address.Interface != "en0" || address.Port != 15000 {
			t.Fatalf("multicast address = %#v, want rendered group, interface, and port", address)
		}
	case "rtp.cue.tmpl":
		address := ladder.Inputs["rtp"].Address
		if address.Transport != "rtp" || address.Host != "127.0.0.1" || address.Port != 15000 {
			t.Fatalf("RTP address = %#v, want rendered loopback RTP input", address)
		}
	}
}

func TestRenderingRejectsAnUnknownToken(t *testing.T) {
	if _, err := RenderTemplate([]byte("port: @PORT@"), nil); err == nil {
		t.Fatal("RenderTemplate accepted an unreplaced token")
	}
}

func TestMulticastLocalIPResolvesToItsInterfaceName(t *testing.T) {
	addresses := []namedInterfaceAddress{{"lo0", "127.0.0.1/8"}, {"en7", "192.0.2.44/24"}}
	name, err := resolveInterfaceName("192.0.2.44", addresses)
	if err != nil || name != "en7" {
		t.Fatalf("resolve = %q, %v, want en7", name, err)
	}
	for _, ip := range []string{"en7", "192.0.2.99"} {
		if _, err := resolveInterfaceName(ip, addresses); err == nil {
			t.Fatalf("resolveInterfaceName(%q) unexpectedly passed", ip)
		}
	}
}
