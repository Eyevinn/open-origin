package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// These are #826's two startup warnings, (c) and (e): each fires off loopback
// and stays silent on loopback, with allowSources, or with tls. They are
// asserted on the printed line, field and address included, because the line
// is the whole of what an operator gets.

// exposedLines is every WARN warnExposed prints for cfg.
func exposedLines(t *testing.T, cfg *config.Config) []string {
	t.Helper()
	var out bytes.Buffer
	warnExposed(slog.New(slog.NewTextHandler(&out, nil)), unfilteredInputs(cfg), plaintextDoors(cfg))
	var lines []string
	for line := range strings.Lines(out.String()) {
		lines = append(lines, line)
	}
	return lines
}

// assertExposed wants exactly the one line naming field, or none when field is
// empty.
func assertExposed(t *testing.T, cfg *config.Config, field, says string) {
	t.Helper()
	lines := exposedLines(t, cfg)
	if field == "" {
		if len(lines) != 0 {
			t.Fatalf("want no exposure warning, got:\n%s", strings.Join(lines, ""))
		}
		return
	}
	if len(lines) != 1 {
		t.Fatalf("want one exposure warning naming %s, got %d:\n%s", field, len(lines), strings.Join(lines, ""))
	}
	for _, want := range []string{"level=WARN", "field=" + field + " ", says} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the warning does not contain %q:\n%s", want, lines[0])
		}
	}
}

func TestAUnicastInputOffLoopbackWithNoAllowlistIsWarnedAbout(t *testing.T) {
	const says = "anyone who can reach this unicast input's port can feed its channel"
	for _, transport := range []string{"udp", "rtp"} {
		for _, tc := range []struct {
			name, host string
			allow      []string
			field      string
		}{
			{"off loopback", "10.0.0.9", nil, "channels.news.inputs.main.address.allowSources"},
			{"every interface", "0.0.0.0", nil, "channels.news.inputs.main.address.allowSources"},
			{"on loopback", "127.0.0.1", nil, ""},
			{"with allowSources", "10.0.0.9", []string{"10.0.0.1"}, ""},
			{"a multicast group", "239.0.0.1", nil, ""},
		} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				cfg := &config.Config{Channels: map[api.ChannelID]config.ChannelConfig{
					"news": {Inputs: map[string]config.Input{"main": {Address: config.Address{
						Transport: transport, Host: tc.host, Port: 5000, AllowSources: tc.allow,
					}}}},
				}}
				assertExposed(t, cfg, tc.field, says)
				if tc.field != "" && !strings.Contains(exposedLines(t, cfg)[0], "address="+tc.host+":5000") {
					t.Errorf("the warning does not name the bound address %s:5000", tc.host)
				}
			})
		}
	}
}

// A reload or a transaction that adds a unicast input off loopback with no
// allowSources warns as a start would, naming the generation, in the place the
// window warning runs on a reapply (#576's precedent); the same input with an
// allowlist does not.
func TestAReapplyThatAddsAnUnfilteredUnicastInputWarns(t *testing.T) {
	const field = "field=channels.b.inputs.hi.address.allowSources "
	added := func(allow string) string {
		return reapplyDocument + fmt.Sprintf(`
channels: b: inputs: hi: {
	address: {transport: "udp", host: "0.0.0.0", port: %d%s}
	tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]
}
`, freePort(t), allow)
	}
	for _, arrival := range generationArrivals {
		for _, tc := range []struct {
			name, allow string
			warns       bool
		}{
			{"unfiltered", "", true},
			{"with allowSources", `, allowSources: ["10.0.0.4"]`, false},
		} {
			t.Run(arrival+"/"+tc.name, func(t *testing.T) {
				node := reloadWindowWarnNode(t, arrival, reapplyDocument, added(tc.allow))
				var lines []string
				for line := range strings.Lines(node.log.String()) {
					if strings.Contains(line, "level=WARN") && strings.Contains(line, field) {
						lines = append(lines, line)
					}
				}
				switch {
				case !tc.warns && len(lines) != 0:
					t.Fatalf("an input with allowSources was warned about:\n%s", strings.Join(lines, ""))
				case tc.warns && (len(lines) != 1 || !strings.Contains(lines[0], "generation=2 ")):
					t.Fatalf("want one exposure WARN naming generation 2, got %d:\n%s", len(lines), node.log)
				}
			})
		}
	}
}

func TestADoorCarryingACredentialOffLoopbackWithNoTLSIsWarnedAbout(t *testing.T) {
	door := func(host string, tls bool) config.IngestDoorConfig {
		d := config.IngestDoorConfig{ListenerConfig: config.ListenerConfig{Host: host, Port: 1935}}
		if tls {
			d.TLS = &config.TLSConfig{}
		}
		return d
	}
	const (
		rtmpSays = "this door's stream keys cross the network readable"
		cmafSays = "this door's credential crosses the network readable"
	)
	for _, tc := range []struct {
		name      string
		listeners config.ListenersConfig
		field     string
		says      string
	}{
		{"ertmp off loopback", config.ListenersConfig{RTMP: &config.RTMPListenerConfig{
			IngestDoorConfig: door("10.0.0.9", false)}}, "listeners.rtmp.tls", rtmpSays},
		{"ertmp on every interface", config.ListenersConfig{RTMP: &config.RTMPListenerConfig{
			IngestDoorConfig: door("", false)}}, "listeners.rtmp.tls", rtmpSays},
		{"ertmp on loopback", config.ListenersConfig{RTMP: &config.RTMPListenerConfig{
			IngestDoorConfig: door("127.0.0.1", false)}}, "", ""},
		{"ertmp with tls", config.ListenersConfig{RTMP: &config.RTMPListenerConfig{
			IngestDoorConfig: door("10.0.0.9", true)}}, "", ""},
		{"cmaf bearer off loopback", config.ListenersConfig{CMAFIngest: &config.CMAFIngestListenerConfig{
			IngestDoorConfig: door("10.0.0.9", false), Auth: config.IngestAuthConfig{Mode: "bearer"}}},
			"listeners.cmafIngest.tls", cmafSays},
		{"cmaf basic off loopback", config.ListenersConfig{CMAFIngest: &config.CMAFIngestListenerConfig{
			IngestDoorConfig: door("10.0.0.9", false), Auth: config.IngestAuthConfig{Mode: "basic"}}},
			"listeners.cmafIngest.tls", cmafSays},
		{"cmaf bearer on loopback", config.ListenersConfig{CMAFIngest: &config.CMAFIngestListenerConfig{
			IngestDoorConfig: door("127.0.0.1", false), Auth: config.IngestAuthConfig{Mode: "bearer"}}}, "", ""},
		{"cmaf bearer with tls", config.ListenersConfig{CMAFIngest: &config.CMAFIngestListenerConfig{
			IngestDoorConfig: door("10.0.0.9", true), Auth: config.IngestAuthConfig{Mode: "bearer"}}}, "", ""},
		{"cmaf with no credential", config.ListenersConfig{CMAFIngest: &config.CMAFIngestListenerConfig{
			IngestDoorConfig: door("10.0.0.9", false), Auth: config.IngestAuthConfig{Mode: "none"}}}, "", ""},
		// SRT's passphrase keys the handshake and never crosses the wire.
		{"srt off loopback", config.ListenersConfig{SRT: &config.SRTListenerConfig{
			IngestDoorConfig: door("10.0.0.9", false)}}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertExposed(t, &config.Config{Listeners: tc.listeners}, tc.field, tc.says)
		})
	}
}

// #774, decided on #732 (c): each contribution door bound off loopback with no
// attemptsPerMinute is one line naming the field, and stays silent on loopback
// or with a bound. CMAF-Ingest's line also says a bound must be at least 2.
func TestADoorOffLoopbackWithNoAttemptBoundIsWarnedAbout(t *testing.T) {
	const says = "nothing bounds credential guessing on this door"
	door := func(host string, attempts int) config.IngestDoorConfig {
		return config.IngestDoorConfig{ListenerConfig: config.ListenerConfig{Host: host, Port: 1935},
			Limits: config.DoorLimits{AttemptsPerMinute: attempts}}
	}
	doors := map[string]func(config.IngestDoorConfig) config.ListenersConfig{
		"srt": func(d config.IngestDoorConfig) config.ListenersConfig {
			return config.ListenersConfig{SRT: &config.SRTListenerConfig{IngestDoorConfig: d}}
		},
		"rtmp": func(d config.IngestDoorConfig) config.ListenersConfig {
			return config.ListenersConfig{RTMP: &config.RTMPListenerConfig{IngestDoorConfig: d}}
		},
		"cmafIngest": func(d config.IngestDoorConfig) config.ListenersConfig {
			return config.ListenersConfig{CMAFIngest: &config.CMAFIngestListenerConfig{IngestDoorConfig: d,
				Auth: config.IngestAuthConfig{Mode: "bearer"}}}
		},
	}
	for name, listeners := range doors {
		for _, tc := range []struct {
			name     string
			host     string
			attempts int
			warns    bool
		}{
			{"off loopback with 0", "10.0.0.9", 0, true},
			{"on every interface with 0", "", 0, true},
			{"on loopback with 0", "127.0.0.1", 0, false},
			{"off loopback with 60", "10.0.0.9", 60, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				var out bytes.Buffer
				warnExposed(slog.New(slog.NewTextHandler(&out, nil)),
					unboundedDoors(&config.Config{Listeners: listeners(door(tc.host, tc.attempts))}))
				said := out.String()
				if !tc.warns {
					if said != "" {
						t.Fatalf("want no warning, got:\n%s", said)
					}
					return
				}
				want := []string{"level=WARN", says, "field=listeners." + name + ".limits.attemptsPerMinute ",
					"address=" + tc.host + ":1935"}
				if name == "cmafIngest" {
					want = append(want, "at least 2")
				}
				if strings.Count(said, "\n") != 1 {
					t.Fatalf("want one warning, got:\n%s", said)
				}
				for _, w := range want {
					if !strings.Contains(said, w) {
						t.Errorf("the warning does not contain %q:\n%s", w, said)
					}
				}
			})
		}
	}
}
