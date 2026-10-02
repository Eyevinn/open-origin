package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The doors' byte-budget burst, as the composition root sizes it (#455, decided
// 2026-09-29): bytesPerSecond × the longest segmentDuration any channel in the
// document declares, never less than one second, and re-sized on every applied
// generation. internal/ingest proves a sized budget admits a segment at line
// rate; this file proves the size is the document's and moves with it.

// requireBurst fails the test unless a fresh connection on burst holds exactly
// want of its rate: want's worth delivered at once, and not one byte more. It
// asks a limiter rather than the Burst, because what matters is what a door's
// connection is allowed, and at 1000 bytes a second a byte is a millisecond.
func requireBurst(t *testing.T, burst *ingest.Burst, want time.Duration, when string) {
	t.Helper()
	const rate = 1000
	limiter, err := ingest.NewLimiter("burst", ingest.Limits{BytesPerSecond: rate, Burst: burst},
		timing.NewScriptedClock(time.Unix(0, 0)), nil)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	c, err := limiter.Admit("10.0.0.1")
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	defer c.Close()
	if err := c.Deliver(int(want.Seconds() * rate)); err != nil {
		t.Fatalf("%s: a connection's burst is less than %s: %v", when, want, err)
	}
	if err := c.Deliver(1); err == nil {
		t.Fatalf("%s: a connection's burst is more than %s", when, want)
	}
}

// grids is a generation of one channel per duration, each its segmentDuration.
func grids(durations ...time.Duration) *config.Config {
	cfg := &config.Config{Channels: map[api.ChannelID]config.ChannelConfig{}}
	for i, d := range durations {
		cfg.Channels[api.ChannelID(rune('a'+i))] = config.ChannelConfig{SegmentDuration: config.Duration(d)}
	}
	return cfg
}

func TestTheIngestBurstIsTheLongestSegmentWithAOneSecondFloor(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  *config.Config
		want time.Duration
	}{
		{"no generation", nil, time.Second},
		{"no channels", grids(), time.Second},
		{"sub-second grids only", grids(500*time.Millisecond, 200*time.Millisecond), time.Second},
		{"the longest of several", grids(2*time.Second, 6*time.Second, 500*time.Millisecond), 6 * time.Second},
	} {
		if got := ingestBurst(c.cfg); got != c.want {
			t.Errorf("%s: ingestBurst = %s, want %s", c.name, got, c.want)
		}
	}
}

// TestTheIngestBurstMovesOnAnAppliedGenerationAndNotOnADryRun drives the node's
// burst through the three ways a generation arrives: the control API's dry run,
// which resolves and installs nothing; a transaction; and a SIGHUP reload.
func TestTheIngestBurstMovesOnAnAppliedGenerationAndNotOnADryRun(t *testing.T) {
	document := func(channels string) string { return reapplyDocument + "\nchannels: {" + channels + "}\n" }
	node := newReapplyNode(t, reapplyRig{
		burst:    true,
		document: document(`a: {heartbeatInterval: "1h", window: "60s"}`),
	})
	// The schema's default grid, 2 s.
	requireBurst(t, node.burst, 2*time.Second, "at start")

	dryRun := httptest.NewRecorder()
	node.control.ServeHTTP(dryRun, node.request(t, http.MethodPost, "/api/config/validate",
		document(`a: {heartbeatInterval: "1h", window: "60s", segmentDuration: "6s"}`)))
	if dryRun.Code != http.StatusOK {
		t.Fatalf("the dry run = %d, want %d: %s", dryRun.Code, http.StatusOK, dryRun.Body)
	}
	requireBurst(t, node.burst, 2*time.Second, "after a dry run")

	put := httptest.NewRecorder()
	node.control.ServeHTTP(put, node.request(t, http.MethodPut, "/api/config/channels/a",
		`{heartbeatInterval: "1h", window: "60s", segmentDuration: "4s"}`))
	if put.Code != http.StatusOK {
		t.Fatalf("the transaction = %d, want %d: %s", put.Code, http.StatusOK, put.Body)
	}
	requireBurst(t, node.burst, 4*time.Second, "after a transaction")

	sighup := func(body string) {
		t.Helper()
		if err := os.WriteFile(node.path, []byte(body), 0o600); err != nil {
			t.Fatalf("editing the document: %v", err)
		}
		node.supervision.reapply()
	}
	sighup(document(`a: {heartbeatInterval: "1h", window: "60s", segmentDuration: "6s"}
b: {heartbeatInterval: "1h", window: "60s", segmentDuration: "3s"}`))
	requireBurst(t, node.burst, 6*time.Second, "after a SIGHUP")

	// Down to the floor: a document with no channel at all.
	sighup(reapplyDocument)
	requireBurst(t, node.burst, time.Second, "after a SIGHUP that removed every channel")
}

// TestTheIngestBurstGrowsBeforeTheReconcileAndShrinksAfterIt is srtKeyring's
// bracket, applied to the burst. install runs before the reconcile has stopped a
// channel the generation shortens or removes, and that channel's encoder may be
// mid-POST on the old capacity: a shrink at install would refuse it (429) while
// it is only being stopped. So install grows and never shrinks, and settle,
// after the reconcile, sets the generation's own size.
func TestTheIngestBurstGrowsBeforeTheReconcileAndShrinksAfterIt(t *testing.T) {
	burst := ingest.NewBurst(2 * time.Second)
	resolve := resolveGeneration(nil, nil, burst)

	install, settle, err := resolve(grids(6 * time.Second))
	if err != nil {
		t.Fatalf("resolving a longer grid: %v", err)
	}
	install()
	requireBurst(t, burst, 6*time.Second, "a generation that grows the burst, at install")
	settle()
	requireBurst(t, burst, 6*time.Second, "a generation that grows the burst, at settle")

	install, settle, err = resolve(grids(3 * time.Second))
	if err != nil {
		t.Fatalf("resolving a shorter grid: %v", err)
	}
	install()
	requireBurst(t, burst, 6*time.Second, "a generation that shrinks the burst, at install, before its reconcile")
	settle()
	requireBurst(t, burst, 3*time.Second, "a generation that shrinks the burst, at settle")
}

// TestServeHandsItsOwnBurstToEveryDoorAndToTheResolve is the wire the tests
// above cannot see: each builds its own burst, so every one would pass if serve
// handed nil to a door or to resolveGeneration, and that door's connections
// would keep one second for the life of the node. It reads serve.go's calls, as
// wiring_test.go reads the root's literals: the wire is a value in source, and
// nothing short of a running node shows it as behaviour.
func TestServeHandsItsOwnBurstToEveryDoorAndToTheResolve(t *testing.T) {
	// The argument each call carries the burst in.
	want := map[string]int{
		"srtDoor": 1, "ertmpAccept": 1, "cmafIngestHandler": 1, "resolveGeneration": 2, "doorLimits": 1,
	}
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing serve.go: %v", err)
	}
	seen := map[string]int{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name, ok := call.Fun.(*ast.Ident)
		if !ok {
			return true
		}
		at, wired := want[name.Name]
		if !wired {
			return true
		}
		seen[name.Name]++
		if arg, ok := call.Args[at].(*ast.Ident); !ok || arg.Name != "burst" {
			t.Errorf("serve.go calls %s without the node's burst as argument %d", name.Name, at+1)
		}
		return true
	})
	for name := range want {
		if seen[name] == 0 {
			t.Errorf("serve.go no longer calls %s, so this test asserts nothing about it", name)
		}
	}
}
