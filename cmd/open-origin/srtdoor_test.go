package main

import (
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The composition root's half of the SRT door: where it binds, what it resolves,
// and what it tells the door about the document.
//
// It is here rather than in internal/ingest because every one of those is this
// package's decision — the door is bound from `listeners.srt` and from nothing
// else, the #SecretRefs are resolved by the one component allowed to read the
// environment and the filesystem, and the view of the live configuration is
// read off the store this package owns.

// srtDoorEpoch is the instant the scripted clocks in this file start at.
var srtDoorEpoch = time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)

// freePort returns a number free in both TCP and UDP, drawn from below the
// kernel's ephemeral range: the SRT door and the UDP inputs it names bind UDP,
// and the kernel keeps the two namespaces apart.
//
// Below the range is what closes the window dev-858 left (dev-968). A number the
// kernel handed out for port 0 is one it can hand to the next socket that
// binds port 0, in any process, between this helper closing its probe and the
// door binding the number: a live lane's node, or a parallel test. The kernel
// never hands out a number below the range for port 0, so only a socket bound
// to that exact number can still take it.
func freePort(t *testing.T) int {
	t.Helper()

	low, span := belowEphemeral(t)
	return freePortFrom(t, func() int { return low + rand.IntN(span) })
}

// belowEphemeral is the pool freePort draws from: the 12,768 numbers under the
// first port of Linux's ip_local_port_range, or under 32768, Linux's default
// first port, where there is no such file. macOS's range starts at 49152.
func belowEphemeral(t *testing.T) (low, span int) {
	t.Helper()

	first := 32768
	if text, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range"); err == nil {
		fields := strings.Fields(string(text))
		if len(fields) != 2 {
			t.Fatalf("ip_local_port_range reads %q", text)
		}
		if first, err = strconv.Atoi(fields[0]); err != nil {
			t.Fatal(err)
		}
	}
	low = max(first-12768, 1024)
	if low >= first {
		t.Fatalf("the ephemeral range starts at %d, which leaves no unprivileged port below it", first)
	}
	return low, first - low
}

// handedOut is every number freePortFrom has returned in this test binary, so
// two calls never return the same one.
var handedOut = struct {
	sync.Mutex
	ports map[int]bool
}{ports: map[int]bool{}}

// freePortFrom returns the first candidate not already handed out that a TCP
// listener and a UDP socket can both bind.
func freePortFrom(t *testing.T, candidate func() int) int {
	t.Helper()

	handedOut.Lock()
	defer handedOut.Unlock()
	for range 100 {
		port := candidate()
		if handedOut.ports[port] {
			continue
		}
		listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		_ = listener.Close()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err == nil {
			_ = conn.Close()
			handedOut.ports[port] = true
			return port
		}
	}
	t.Fatal("no port free in both TCP and UDP")
	return 0
}

// TestAFreePortIsNotOneAnotherSocketHoldsOverUDP holds a UDP port and offers it
// as the first candidate: the TCP-only helper returned it.
func TestAFreePortIsNotOneAnotherSocketHoldsOverUDP(t *testing.T) {
	held, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	taken := held.LocalAddr().(*net.UDPAddr).Port

	offers := []int{taken}
	low, span := belowEphemeral(t)
	got := freePortFrom(t, func() int {
		if len(offers) > 0 {
			port := offers[0]
			offers = offers[1:]
			return port
		}
		return low + rand.IntN(span)
	})
	if got == taken {
		t.Fatalf("freePort returned %d, which a UDP socket holds", taken)
	}
}

// TestAFreePortIsNoNumberAPortZeroBindCanBeHanded is dev-858's remaining window
// (dev-968): between freePort's probe closing and the door binding, any socket
// that binds port 0 is handed a number from the ephemeral range, so a number
// from that range can be taken from under the door. freePort's numbers lie
// below the range, and two calls never return the same one.
func TestAFreePortIsNoNumberAPortZeroBindCanBeHanded(t *testing.T) {
	text, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		t.Skipf("no ip_local_port_range to read the ephemeral range from: %v", err)
	}
	var first, last int
	if _, err := fmt.Sscan(string(text), &first, &last); err != nil {
		t.Fatalf("ip_local_port_range reads %q: %v", text, err)
	}
	seen := map[int]bool{}
	for range 50 {
		port := freePort(t)
		if port >= first && port <= last {
			t.Fatalf("freePort returned %d, inside the ephemeral range %d-%d a port-0 bind is handed from", port, first, last)
		}
		if seen[port] {
			t.Fatalf("freePort returned %d twice", port)
		}
		seen[port] = true
	}
}

func srtConfig(t *testing.T, shape func(*config.Config)) *config.Config {
	t.Helper()

	cfg := &config.Config{
		Listeners: config.ListenersConfig{
			Control: config.ListenerConfig{Host: "127.0.0.1", Port: freePort(t)},
			Public:  config.ListenerConfig{Host: "127.0.0.1", Port: freePort(t)},
			SRT: &config.SRTListenerConfig{
				IngestDoorConfig: config.IngestDoorConfig{
					ListenerConfig: config.ListenerConfig{Host: "127.0.0.1", Port: 0},
				},
			},
		},
		Channels: map[api.ChannelID]config.ChannelConfig{},
	}
	if shape != nil {
		shape(cfg)
	}
	return cfg
}

// TestTheSRTDoorBindsItsOwnSocketAndNeitherOfTheNodesListeners is SEC-1 on this
// door, asserted the way internal/monitor/auth_test.go asserts the route tree:
// an SRT listener reachable on the control or the public port is a **test
// failure** and not a review comment.
//
// The negative half is the one that matters and it is falsifiable: after the
// door is bound, an SRT listener can still be opened on the control port and on
// the public port, which is only true if this node's SRT door is holding
// neither.
func TestTheSRTDoorBindsItsOwnSocketAndNeitherOfTheNodesListeners(t *testing.T) {
	cfg := srtConfig(t, nil)
	door, _, err := srtDoor(config.NewStore(cfg), timing.NewScriptedClock(srtDoorEpoch),
		monitor.NewHealth(timing.NewScriptedClock(srtDoorEpoch)), slog.New(slog.DiscardHandler), false)
	if err != nil {
		t.Fatalf("binding the srt door: %v", err)
	}
	if door == nil {
		t.Fatal("a document declaring listeners.srt produced no door")
	}
	// Served the way serve.go serves it, once srtDoor has returned. A door
	// nobody serves answers no handshake, and the dial at the end would then
	// fail by timing out: the answer an unbound port gives (dev-383).
	served := make(chan error, 1)
	go func() { served <- door.Serve() }()
	t.Cleanup(func() {
		_ = door.Close()
		if err := <-served; err != nil {
			t.Errorf("the door stopped serving with %v, want a clean stop on close", err)
		}
	})

	host, port, err := net.SplitHostPort(door.Addr())
	if err != nil {
		t.Fatalf("the door's address %q is not an address: %v", door.Addr(), err)
	}
	if host != "127.0.0.1" {
		t.Errorf("the door bound %q, want the host its own block names", host)
	}
	taken, _ := strconv.Atoi(port)
	for name, other := range map[string]int{
		"control": cfg.Listeners.Control.Port,
		"public":  cfg.Listeners.Public.Port,
	} {
		if taken == other {
			t.Fatalf("the srt door took the %s port %d (SEC-1)", name, other)
		}
		// And nothing of this node's is listening for SRT there, which is the
		// assertion a shared port would break.
		guard, err := srt.Listen("srt", net.JoinHostPort("127.0.0.1", strconv.Itoa(other)), srt.DefaultConfig())
		if err != nil {
			t.Fatalf("an SRT listener could not be opened on the %s port %d, so something already "+
				"holds it for SRT (SEC-1): %v", name, other, err)
		}
		guard.Close()
	}

	// And the door really is an SRT listener on its own port: a peer that dials
	// it is refused by the door's own admission decision rather than by the
	// absence of a listener. The refusal is read off the dial, in the one form a
	// peer is ever told it: a streamid the door cannot parse is SRT_REJ_ROGUE,
	// which gosrt spells as the reject code in base 32. A timeout is what an
	// unbound port answers, so it is a failure here and not a refusal.
	conn, err := srt.Dial("srt", door.Addr(), srt.DefaultConfig())
	if err == nil {
		_ = conn.Close()
		t.Fatal("the door admitted a connection with no streamid at all")
	}
	if rogue := "(" + strconv.FormatInt(int64(srt.REJ_ROGUE), 32) + ")"; !strings.Contains(err.Error(), rogue) {
		t.Errorf("a dial with no streamid failed with %q, want the door's SRT_REJ_ROGUE %s", err, rogue)
	}
}

// TestANodeThatDeclaresNoSRTListenerBindsNone: the doors are additive, so a
// document written before they existed renders — and runs — exactly as it did.
func TestANodeThatDeclaresNoSRTListenerBindsNone(t *testing.T) {
	cfg := srtConfig(t, func(c *config.Config) { c.Listeners.SRT = nil })
	door, _, err := srtDoor(config.NewStore(cfg), timing.NewScriptedClock(srtDoorEpoch),
		monitor.NewHealth(timing.NewScriptedClock(srtDoorEpoch)), slog.New(slog.DiscardHandler), false)
	if err != nil {
		t.Fatalf("a node with no srt block failed to start: %v", err)
	}
	if door != nil {
		_ = door.Close()
		t.Fatal("a node that declares no srt listener bound one")
	}
}

// TestTheDoorsViewOfTheDocumentTellsTheFourWrongRoutesApart is what makes four
// of the door's refusal reasons reachable. A node-level listener is reachable
// before a channel starts, after it stops, and by a peer naming something that
// never existed, and an operator does a different thing about each.
func TestTheDoorsViewOfTheDocumentTellsTheFourWrongRoutesApart(t *testing.T) {
	cfg := srtConfig(t, func(c *config.Config) {
		c.Channels["ladder"] = config.ChannelConfig{Inputs: map[string]config.Input{
			"hi":     {Address: config.Address{Transport: "srt", Mode: "listener", StreamID: "ladder/hi"}},
			"caller": {Address: config.Address{Transport: "srt", Mode: "caller", Host: "10.0.0.9", Port: 6000}},
			"plain":  {Address: config.Address{Transport: "udp", Host: "127.0.0.1", Port: 5000}},
		}}
	})
	declares := srtRouteDeclaration(config.NewStore(cfg))

	for name, each := range map[string]struct {
		channel, input string
		want           ingest.RouteDeclaration
	}{
		"a declared SRT listener input":         {"ladder", "hi", ingest.RouteDeclaredSRT},
		"a channel this node does not declare":  {"news", "hi", ingest.RouteUnknownChannel},
		"a channel that declares no such input": {"ladder", "mid", ingest.RouteUnknownInput},
		// A caller dials out from this node, so it is never reached through the
		// door — the operator's fix is a document edit and not a channel start.
		"an SRT caller input": {"ladder", "caller", ingest.RouteNotSRT},
		"a plain UDP input":   {"ladder", "plain", ingest.RouteNotSRT},
	} {
		t.Run(name, func(t *testing.T) {
			if got := declares(each.channel, each.input); got != each.want {
				t.Errorf("declares(%q, %q) = %v, want %v", each.channel, each.input, got, each.want)
			}
		})
	}

	// It reads the *live* configuration, which is the whole reason it is a
	// function: a SIGHUP that adds a channel must not leave the door refusing
	// its encoder as an unknown channel until the process restarts.
	store := config.NewStore(cfg)
	declares = srtRouteDeclaration(store)
	if got := declares("news", "hi"); got != ingest.RouteUnknownChannel {
		t.Fatalf("declares on an undeclared channel = %v", got)
	}
	next := srtConfig(t, func(c *config.Config) {
		c.Channels["news"] = config.ChannelConfig{Inputs: map[string]config.Input{
			"hi": {Address: config.Address{Transport: "srt", Mode: "listener", StreamID: "news/hi"}},
		}}
	})
	store.Swap(next)
	if got := declares("news", "hi"); got != ingest.RouteDeclaredSRT {
		t.Errorf("after the store was replaced, declares(news, hi) = %v, want the new document's answer", got)
	}
}

// TestEverySRTInputsPassphraseIsResolvedOnceAtBindAndKeyedByItsRoute is the
// resolution side of OPS-5: the composition root reads the environment and the
// filesystem, and internal/ingest is handed bytes it cannot trace back to a
// reference.
func TestEverySRTInputsPassphraseIsResolvedOnceAtBindAndKeyedByItsRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "callers-key")
	// The trailing newline a secret mount writes, which ResolveSecret drops for
	// a file reference and would not for a variable.
	if err := os.WriteFile(path, []byte("the-callers-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPEN_ORIGIN_TEST_SRT_KEY", "the-listeners-key")

	cfg := srtConfig(t, func(c *config.Config) {
		c.Channels["ladder"] = config.ChannelConfig{Inputs: map[string]config.Input{
			"hi": {Address: config.Address{
				Transport: "srt", Mode: "listener", StreamID: "ladder/hi",
				PassphraseRef: &config.SecretRef{Env: "OPEN_ORIGIN_TEST_SRT_KEY"},
			}},
			"out": {Address: config.Address{
				Transport: "srt", Mode: "caller", Host: "10.0.0.9", Port: 6000,
				PassphraseRef: &config.SecretRef{File: path},
			}},
			"bare":  {Address: config.Address{Transport: "srt", Mode: "listener", StreamID: "ladder/bare"}},
			"plain": {Address: config.Address{Transport: "udp", Host: "127.0.0.1", Port: 5000}},
		}}
	})

	resolved, err := srtPassphrases(cfg)
	if err != nil {
		t.Fatalf("resolving the document's SRT passphrases: %v", err)
	}
	for route, want := range map[ingest.SRTRoute]string{
		{Channel: "ladder", Input: "hi"}:  "the-listeners-key",
		{Channel: "ladder", Input: "out"}: "the-callers-key",
	} {
		if got := string(resolved[route]); got != want {
			t.Errorf("the key for %s/%s = %q, want %q", route.Channel, route.Input, got, want)
		}
	}
	// An input with no reference gets no entry, so "has a passphrase" and "has
	// an empty passphrase" stay different facts at the door.
	for _, absent := range []ingest.SRTRoute{
		{Channel: "ladder", Input: "bare"}, {Channel: "ladder", Input: "plain"},
	} {
		if _, present := resolved[absent]; present {
			t.Errorf("%s/%s declares no passphraseRef and got an entry", absent.Channel, absent.Input)
		}
	}

	// A reference that cannot be resolved fails the start, naming the channel,
	// the input and the reference — and never the value.
	broken := srtConfig(t, func(c *config.Config) {
		c.Channels["ladder"] = config.ChannelConfig{Inputs: map[string]config.Input{
			"hi": {Address: config.Address{
				Transport: "srt", Mode: "listener", StreamID: "ladder/hi",
				PassphraseRef: &config.SecretRef{Env: "OPEN_ORIGIN_TEST_SRT_KEY_UNSET"},
			}},
		}}
	})
	if _, err := srtPassphrases(broken); err == nil {
		t.Fatal("a passphrase reference nothing resolves started the node")
	}
}

// TestTheDoorsLatencyIsWhateverTheDocumentSays is dev-201: the one number an SRT
// deployment is tuned by was readable by NewSRTDoor and writable by no
// document, so every listener-mode contribution ran on the library's default.
//
// It goes through the real loader rather than a hand-built config.Config,
// because the defect was split across the schema and the root and a test that
// started at the Go struct would have seen only half of it. The unset arm is
// the other half: a document that says nothing gets the protocol's own 120 ms,
// so declaring the knob changed no running node.
func TestTheDoorsLatencyIsWhateverTheDocumentSays(t *testing.T) {
	for name, row := range map[string]struct {
		document string
		want     time.Duration
	}{
		"declared":   {document: "listeners: srt: {port: %d, latency: \"800ms\"}\n", want: 800 * time.Millisecond},
		"undeclared": {document: "listeners: srt: port: %d\n", want: 120 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			document := fmt.Sprintf(row.document, freePort(t))
			cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
			if err != nil {
				t.Fatalf("loading %q: %v", document, err)
			}
			cfg.Listeners.SRT.Host = "127.0.0.1"

			door, _, err := srtDoor(config.NewStore(cfg), timing.NewScriptedClock(srtDoorEpoch),
				monitor.NewHealth(timing.NewScriptedClock(srtDoorEpoch)), slog.New(slog.DiscardHandler), false)
			if err != nil {
				t.Fatalf("binding the srt door: %v", err)
			}
			if door == nil {
				t.Fatal("a document declaring listeners.srt produced no door")
			}
			t.Cleanup(func() { _ = door.Close() })

			if got := door.Latency(); got != row.want {
				t.Errorf("the door's TSBPD delay is %s, want the document's %s", got, row.want)
			}
		})
	}
}
