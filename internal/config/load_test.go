package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testgolden"
)

// TestEachConfigCaseProducesItsExpectedEffectiveDocumentOrError is the
// case-directory surface: one directory per document, carrying either the
// effective rendering it produces or the error it produces. Adding a case is
// adding a directory — there is no Go edit below to make.
func TestEachConfigCaseProducesItsExpectedEffectiveDocumentOrError(t *testing.T) {
	testgolden.RunCases(t, filepath.Join("testdata", "cases"), func(input []byte) ([]byte, error) {
		cfg, err := Load(FromBytes("config.cue", input))
		if err != nil {
			return nil, err
		}
		return cfg.Effective(), nil
	})
}

func TestBuiltinDefaultsAloneAreAValidConfiguration(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() with no sources: %v", err)
	}
	if got, want := cfg.Listeners.Control.Port, 8080; got != want {
		t.Errorf("control port = %d, want the built-in %d", got, want)
	}
	// The control bind is loopback, which is what makes "valid configuration"
	// and "configuration a node will start on" the same sentence: the control
	// plane is unauthenticated by default and only loopback may stay that way
	// (MON-10, #44). Binding elsewhere without a token is still a refusal, and
	// internal/monitor/auth_test.go is where that half is pinned.
	if got, want := cfg.Listeners.Control.Host, "127.0.0.1"; got != want {
		t.Errorf("control host = %q, want the built-in %q", got, want)
	}
	if got, want := cfg.Listeners.Public.Port, 8081; got != want {
		t.Errorf("public port = %d, want the built-in %d", got, want)
	}
	if got, want := cfg.Listeners.DrainTimeout.Duration().String(), "30s"; got != want {
		t.Errorf("drain timeout = %s, want %s", got, want)
	}
	if got := cfg.Node.HAProfile(); got != haProfileStandalone {
		t.Errorf("ha profile = %q, want %q", got, haProfileStandalone)
	}
}

// TestPrecedenceIsBuiltinThenFileThenFlag pins ADR-0011's chain. The interesting
// case is the third one: unification is commutative, so two concrete values for
// one path would be a conflict rather than an override — the loader has to
// resolve precedence before CUE ever sees the document.
func TestPrecedenceIsBuiltinThenFileThenFlag(t *testing.T) {
	file := FromBytes("config.cue", []byte("listeners: control: port: 9090\n"))
	flags := FromFields("flags", map[string]any{
		"listeners": map[string]any{"control": map[string]any{"port": 7000}},
	})

	cases := []struct {
		name    string
		sources []Source
		want    int
	}{
		{"built-in", nil, 8080},
		{"file over built-in", []Source{file}, 9090},
		{"flag over file", []Source{file, flags}, 7000},
		{"flag over built-in", []Source{flags}, 7000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := Load(c.sources...)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Listeners.Control.Port; got != c.want {
				t.Errorf("control port = %d, want %d", got, c.want)
			}
		})
	}
}

// TestAHigherLayerOverridesOneLeafNotTheSubtree is the property that makes
// precedence usable: setting a port from a flag must not discard the host the
// file set beside it.
func TestAHigherLayerOverridesOneLeafNotTheSubtree(t *testing.T) {
	cfg, err := Load(
		FromBytes("config.cue", []byte("listeners: control: {host: \"127.0.0.1\", port: 9090}\n")),
		FromFields("flags", map[string]any{
			"listeners": map[string]any{"control": map[string]any{"port": 7000}},
		}),
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.Listeners.Control.Address(), "127.0.0.1:7000"; got != want {
		t.Errorf("control address = %q, want %q", got, want)
	}
}

func TestAnUnreadableSourceIsNotReportedAsAnInvalidConfiguration(t *testing.T) {
	_, err := Load(FromFile(filepath.Join(t.TempDir(), "absent.cue")))
	if err == nil {
		t.Fatal("a missing configuration file loaded successfully")
	}
	var invalid *Error
	if errors.As(err, &invalid) {
		t.Errorf("a missing file was reported as invalid configuration: %v", err)
	}
	if !strings.Contains(err.Error(), "absent.cue") {
		t.Errorf("the error does not name the file: %v", err)
	}
}

// TestValidationErrorsCarryFieldPaths is what both POST /api/config/validate and
// the SIGHUP log line are built on: an operator gets a path, not a stack.
func TestValidationErrorsCarryFieldPaths(t *testing.T) {
	_, err := Load(FromBytes("config.cue", []byte("listeners: public: port: 70000\n")))

	var invalid *Error
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v (%T), want *config.Error", err, err)
	}
	if len(invalid.Fields) != 1 {
		t.Fatalf("Fields = %+v, want exactly one", invalid.Fields)
	}
	if got, want := invalid.Fields[0].Path, "listeners.public.port"; got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	if !strings.Contains(invalid.Fields[0].Msg, "70000") {
		t.Errorf("message does not name the offending value: %q", invalid.Fields[0].Msg)
	}
}

// TestExampleConfigsLoad keeps the shipped examples honest: they are the files
// the README and the manual verification steps tell an operator to run, so a
// schema change that breaks them has to break the build too.
func TestExampleConfigsLoad(t *testing.T) {
	dir := filepath.Join("..", "..", "examples")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	found := 0
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".cue" {
			continue
		}
		found++
		t.Run(e.Name(), func(t *testing.T) {
			if _, err := Load(FromFile(filepath.Join(dir, e.Name()))); err != nil {
				t.Errorf("%s does not load:\n%v", e.Name(), err)
			}
		})
	}
	if found == 0 {
		t.Errorf("no example configurations under %s", dir)
	}
}

func TestHAProfileIsANodeFact(t *testing.T) {
	standalone, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := standalone.Node.HAProfile(); got != haProfileStandalone {
		t.Errorf("no postgres block: ha profile = %q, want %q", got, haProfileStandalone)
	}

	ha, err := Load(FromBytes("config.cue", []byte("node: postgres: dsn: env: \"PG\"\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := ha.Node.HAProfile(); got != HAProfileConfiguredInert {
		t.Errorf("postgres block: ha profile = %q, want %q", got, HAProfileConfiguredInert)
	}
	if got, want := ha.Node.Postgres.DSN.String(), "env:PG"; got != want {
		t.Errorf("dsn = %q, want %q", got, want)
	}
	if got, want := ha.Node.Postgres.LeaseTTL.String(), "15s"; got != want {
		t.Errorf("lease ttl = %q, want the built-in %q", got, want)
	}
}

func TestStoreStampsGenerations(t *testing.T) {
	first, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	store := NewStore(first)

	cfg, generation := store.Current()
	if generation != 1 {
		t.Errorf("initial generation = %d, want 1 — generation 0 must not be observable", generation)
	}
	if cfg != first {
		t.Error("Current returned a snapshot other than the one the store was built with")
	}

	second, err := Load(FromBytes("config.cue", []byte("logging: level: \"debug\"\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := store.Swap(second); got != 2 {
		t.Errorf("Swap returned generation %d, want 2", got)
	}
	cfg, generation = store.Current()
	if cfg != second || generation != 2 {
		t.Errorf("after Swap: generation %d, snapshot swapped = %v", generation, cfg == second)
	}
}

// TestEffectiveIsACopy guards the snapshot's immutability at the one place it
// hands out a slice.
func TestEffectiveIsACopy(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	first := cfg.Effective()
	first[0] = 'X'
	if second := cfg.Effective(); second[0] == 'X' {
		t.Error("Effective handed out the snapshot's own backing array")
	}
}

// requireOneRefusal holds a load to one refusal, at path, saying want.
func requireOneRefusal(t *testing.T, path, want string, sources ...Source) {
	t.Helper()
	got := refusals(t, sources...)
	if msg, ok := got[path]; len(got) != 1 || !ok || !strings.Contains(msg, want) {
		t.Errorf("refusals = %v, want one at %s saying %q", got, path, want)
	}
}

// TestChannelIDsThatFoldToOnePathElementAreRefused is #2192: the store folds an
// id to one path element, so two ids that fold to the same one would share a
// configuration record and a pack directory. The refusal names both ids and the
// shared element, at the later id's path. "." and "_" fold together without a
// character outside the safe set being involved.
func TestChannelIDsThatFoldToOnePathElementAreRefused(t *testing.T) {
	for _, c := range []struct{ first, second, element string }{
		{"news 1", "news_1", "news_1"},
		{"sport-ä", "sport-å", "sport-_"},
		{".", "_", "_"},
	} {
		document := fmt.Sprintf("channels: {%q: {}, %q: {}}\n", c.first, c.second)
		want := fmt.Sprintf("%q and %q fold to the same path element %q", c.first, c.second, c.element)
		requireOneRefusal(t, "channels."+c.second, want, FromBytes("config.cue", []byte(document)))
	}
}

// TestAReloadAddingAFoldingChannelIDIsRefused: a reload is a Load of the same
// sources (cmd/open-origin/serve.go), so the file that loaded with one id is
// refused once an edit adds the id that folds onto it.
func TestAReloadAddingAFoldingChannelIDIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.cue")
	if err := os.WriteFile(path, []byte("channels: \"news 1\": {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireLoads(t, FromFile(path))
	if err := os.WriteFile(path, []byte("channels: {\"news 1\": {}, \"news_1\": {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireOneRefusal(t, "channels.news_1", `"news 1" and "news_1" fold to the same path element "news_1"`, FromFile(path))
}

// TestChannelIDsThatDoNotFoldTogetherLoad is the other side of the refusal: ids
// that already differ in the characters the store keeps are not a collision.
func TestChannelIDsThatDoNotFoldTogetherLoad(t *testing.T) {
	requireLoads(t, FromBytes("config.cue", []byte("channels: {\"news-1\": {}, \"news_1\": {}}\n")))
}

// TestTrackNamesThatFoldToOnePathElementAreRefused is the same hazard one level
// down (#2192, the user's 2026-11-18 decision): "v 1" and "v_1" on one channel
// are one track directory, on one input or on two.
func TestTrackNamesThatFoldToOnePathElementAreRefused(t *testing.T) {
	const input = `channels: news: inputs: {
	hi: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [{name: "%s", kind: "video", bandwidth: 5_000_000}]
	}
	lo: {
		address: {transport: "udp", host: "127.0.0.1", port: 5001}
		tracks: [{name: "%s", kind: "video", bandwidth: 1_200_000}]
	}
}
`
	requireOneRefusal(t, "channels.news.inputs.lo.tracks[0].name", `"v 1" and "v_1" fold to the same path element "v_1"`,
		FromBytes("config.cue", []byte(fmt.Sprintf(input, "v 1", "v_1"))))
	requireLoads(t, FromBytes("config.cue", []byte(fmt.Sprintf(input, "v-1", "v_1"))))
}
