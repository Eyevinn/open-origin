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
	"time"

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
	case "spill.cue.tmpl", "spill-overrun.cue.tmpl":
		if cfg.Node.SegDir != segdir || int64(cfg.Node.SegDirQuota) != 1<<30 {
			t.Fatalf("%s storage = {%q, %d}, want rendered segdir and 1 GiB", name, cfg.Node.SegDir, cfg.Node.SegDirQuota)
		}
		if ladder.Window.String() != "1m0s" {
			t.Fatalf("%s window = %s, want 60s", name, ladder.Window)
		}
		// spill-overrun's one deviation, asserted as the relation its scenario
		// leans on: a deadline shorter than a segment is one a channel finishing
		// the position it is writing must overrun. Drifted back to a segment or
		// more, the lane would seal, keep, and pass without reaching the path it
		// measures; stated on spill.cue.tmpl, the graceful lane would stop
		// measuring a drain that finishes.
		if short := cfg.Listeners.DrainTimeout.Duration() < ladder.SegmentDuration.Duration(); short != (name == "spill-overrun.cue.tmpl") {
			t.Fatalf("%s drainTimeout = %s against a %s grid; only spill-overrun.cue.tmpl may be shorter than a segment", name, cfg.Listeners.DrainTimeout, ladder.SegmentDuration)
		}
		// The segment duration is pinned, and not as a restatement of the
		// template. internal/store derives a partition as max(10s, 5·d), so d =
		// 2 s is what makes K = 5 — and K is the arithmetic the spill lanes land
		// their signals with: livePartitionPositions, the offset inside a
		// partition that says how much of it is left, and the margin
		// TestASIGKILLMidPartitionLeavesAGapInsideTheResumedWindow needs between
		// the last check and the kill (#120). Lengthen d here and K stops being
		// 5, the offset guard starts admitting signals with no margin, and a
		// lane that can no longer land mid-partition reports a flake rather than
		// a changed template.
		if ladder.SegmentDuration.Duration() != 2*time.Second {
			t.Fatalf("%s segmentDuration = %s, want 2s: the spill lanes' partition arithmetic (K = 5 at d = 2s) is derived from it", name, ladder.SegmentDuration)
		}
	case "ladder.cue.tmpl":
		// The one lane `make macos-check` runs hlsreport over, so it is the one
		// lane whose audio has to declare a language: EXT-X-MEDIA with no
		// LANGUAGE is a Must Fix (item 3, OUT-10), and the packager only ever
		// omitted it because nothing here declared one. The refusal is asserted
		// beside it because the first attempt at this was a hardcoded "und",
		// which mediastreamvalidator rejects as an unrecognized primary subtag —
		// a template that drifted to it would trade one finding for another.
		language, found := "", false
		for _, track := range ladder.Inputs["hi"].Tracks {
			if track.Kind == "audio" {
				language, found = track.Language, true
			}
		}
		if !found {
			t.Fatalf("ladder hi input = %#v, want an audio track beside the video", ladder.Inputs["hi"].Tracks)
		}
		if language == "" || language == "und" {
			t.Fatalf("ladder audio language = %q, want a declared subtag that is not the placeholder", language)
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
	case "filler-slow.cue.tmpl":
		// The one template here whose loss timeout is deliberately *not* the
		// derived default, and the assertion says so in the relation the
		// finding is about: five segments of wait against a deadline backstop
		// that gives a position two. A template that drifted back to the
		// default would make its scenario measure nothing and pass.
		if want := 5 * ladder.SegmentDuration.Duration(); ladder.Filler.LossTimeout.Duration() != want {
			t.Fatalf("filler-slow lossTimeout = %s, want five of the %s grid", ladder.Filler.LossTimeout, ladder.SegmentDuration)
		}
		if ladder.Filler.Hysteresis.Duration() != 5*time.Second {
			t.Fatalf("filler-slow hysteresis = %s, want the default; only lossTimeout may differ from filler.cue.tmpl", ladder.Filler.Hysteresis)
		}
	case "filler.cue.tmpl", "filler-deadline.cue.tmpl":
		// Video and audio on two separate inputs is the whole partial-loss
		// criterion, and it is invisible in the rendered file unless something
		// says so: both templates would still load, and every other filler
		// scenario would still pass, with a-main moved back beside v720 on one
		// leg. What would stop working is the one scenario that cuts audio
		// alone — and it would stop by cutting the picture with it, which is
		// the failure ladder.cue.tmpl's own cutLeg comment records.
		video, audio := ladder.Inputs["hi"].Tracks, ladder.Inputs["mid"].Tracks
		if len(video) != 1 || video[0].Name != "v720" || video[0].Kind != "video" {
			t.Fatalf("%s hi input = %#v, want v720 alone", name, video)
		}
		if len(audio) != 1 || audio[0].Name != "a-main" || audio[0].Kind != "audio" {
			t.Fatalf("%s mid input = %#v, want a-main alone", name, audio)
		}
		// lossTimeout is asserted as a relation and never as a number: the
		// scenarios wait 2·d because the acceptance criterion is written in d,
		// and a literal "4s" here would pin a constant the schema is free to
		// stop deriving.
		if want := 2 * ladder.SegmentDuration.Duration(); ladder.Filler.LossTimeout.Duration() != want {
			t.Fatalf("%s lossTimeout = %s, want twice the %s grid", name, ladder.Filler.LossTimeout, ladder.SegmentDuration)
		}
		deadline := ladder.Filler.MaxDuration.Duration()
		if name == "filler.cue.tmpl" && deadline != 0 {
			t.Fatalf("filler.cue.tmpl maxDuration = %s, want the never-declare-dead default", ladder.Filler.MaxDuration)
		}
		if name == "filler-deadline.cue.tmpl" && deadline != 30*time.Second {
			t.Fatalf("filler-deadline.cue.tmpl maxDuration = %s, want 30s", ladder.Filler.MaxDuration)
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
