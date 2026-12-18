package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The CMAF-Ingest door's byte-budget burst, as the composition root sizes it
// (#455, decided 2026-09-29; that door only, #492): bytesPerSecond × the longest
// segmentDuration any channel in the document declares, never less than one
// second, and re-sized on every applied generation. internal/ingest proves a sized budget admits a segment at line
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
	resolve := resolveGeneration(nil, nil, burst, nil, nil, nil, nil)

	install, settle, _, _, err := resolve(grids(6 * time.Second))
	if err != nil {
		t.Fatalf("resolving a longer grid: %v", err)
	}
	install()
	requireBurst(t, burst, 6*time.Second, "a generation that grows the burst, at install")
	settle()
	requireBurst(t, burst, 6*time.Second, "a generation that grows the burst, at settle")

	install, settle, _, _, err = resolve(grids(3 * time.Second))
	if err != nil {
		t.Fatalf("resolving a shorter grid: %v", err)
	}
	install()
	requireBurst(t, burst, 6*time.Second, "a generation that shrinks the burst, at install, before its reconcile")
	settle()
	requireBurst(t, burst, 3*time.Second, "a generation that shrinks the burst, at settle")
}

// TestServeHandsItsOwnBurstToCMAFIngestAndToTheResolve is the wire the tests
// above cannot see: each builds its own burst, so every one would pass if serve
// handed nil to the CMAF-Ingest door or to resolveGeneration, and that door's
// sources would keep one second for the life of the node. It reads the
// package's calls, as wiring_test.go reads the root's literals: the wire is a
// value in source, and nothing short of a running node shows it as behaviour.
//
// The streaming doors are the other half (#492): SRT and Enhanced RTMP are
// handed nil, the limiter's one second, because no read of theirs delivers a
// segment at once and a segment's burst would only loosen their bound.
func TestServeHandsItsOwnBurstToCMAFIngestAndToTheResolve(t *testing.T) {
	fset := token.NewFileSet()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("listing the package: %v", err)
	}
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		files = append(files, file)
	}
	for _, problem := range burstWires(fset, files) {
		t.Error(problem)
	}
}

// burstWiring is every call that carries the burst, or must not: the function
// the call is in, the function called, the argument the burst goes in, and
// what that argument must resolve to.
var burstWiring = []struct {
	in, callee string
	at         int
	want       burstBinding
}{
	{"serve", "cmafIngestHandler", 1, boundByServe},
	{"serve", "resolveGeneration", 2, boundByServe},
	{"cmafIngestHandler", "cmafIngestOptions", 2, burstParameter},
	{"cmafIngestOptions", "doorLimits", 1, burstParameter},
	{"srtDoorOptions", "doorLimits", 1, oneSecond},
	{"ertmpDoorOptions", "doorLimits", 1, oneSecond},
}

// burstBinding is what a wire's argument must be.
type burstBinding int

const (
	// boundByServe is the variable serve binds from ingest.NewBurst(...).
	boundByServe burstBinding = iota
	// burstParameter is the enclosing function's own parameter named burst.
	burstParameter
	// oneSecond is nil, the limiter's one second.
	oneSecond
)

// burstWires returns what is wrong with burstWiring in files, one line a wire,
// each naming its call.
//
// An identifier is compared by what it resolves to and not by its name, so a
// package-level burst, or a second variable of that name serve never built from
// ingest.NewBurst, is not the node's (#503). go/types resolves it with no
// importer: only identifiers this package declares are asked about, and the
// errors an unresolved import produces are about nothing asked here.
func burstWires(fset *token.FileSet, files []*ast.File) []string {
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: unimported{}, Error: func(error) {}}
	_, _ = conf.Check("main", fset, files, info)

	funcs := map[string]*ast.FuncDecl{}
	for _, file := range files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				funcs[fn.Name.Name] = fn
			}
		}
	}

	var problems []string
	node, bound := serveBurst(funcs["serve"], info)
	if bound != 1 {
		problems = append(problems, fmt.Sprintf("serve binds %d variables from ingest.NewBurst(...), "+
			"want 1: no wire can be said to carry the node's", bound))
	}
	for _, wire := range burstWiring {
		fn := funcs[wire.in]
		if fn == nil || fn.Body == nil {
			problems = append(problems, fmt.Sprintf("the package has no function %s, so its call to %s "+
				"is asserted nothing about", wire.in, wire.callee))
			continue
		}
		var want types.Object
		var named string
		switch wire.want {
		case boundByServe:
			want, named = node, "the burst serve binds from ingest.NewBurst"
		case burstParameter:
			want, named = parameter(fn, "burst", info), wire.in+"'s burst parameter"
		case oneSecond:
			want, named = types.Universe.Lookup("nil"), "nil, the limiter's one second"
		}
		calls := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if name, ok := call.Fun.(*ast.Ident); !ok || name.Name != wire.callee {
				return true
			}
			calls++
			if len(call.Args) <= wire.at {
				problems = append(problems, fmt.Sprintf("%s calls %s with %d arguments, so it has no "+
					"argument %d to carry %s in", wire.in, wire.callee, len(call.Args), wire.at+1, named))
				return true
			}
			arg, ok := ast.Unparen(call.Args[wire.at]).(*ast.Ident)
			if !ok || want == nil || info.Uses[arg] != want {
				problems = append(problems, fmt.Sprintf("%s calls %s with %s as argument %d, want %s",
					wire.in, wire.callee, types.ExprString(call.Args[wire.at]), wire.at+1, named))
			}
			return true
		})
		if calls == 0 {
			problems = append(problems, fmt.Sprintf("%s no longer calls %s, so this test asserts "+
				"nothing about it", wire.in, wire.callee))
		}
	}
	return problems
}

// serveBurst is the variable serve binds from ingest.NewBurst(...), and how
// many serve binds that way.
func serveBurst(serve *ast.FuncDecl, info *types.Info) (types.Object, int) {
	if serve == nil || serve.Body == nil {
		return nil, 0
	}
	var found types.Object
	bound := 0
	ast.Inspect(serve.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, rhs := range assign.Rhs {
			name, ok := assign.Lhs[i].(*ast.Ident)
			if !ok || !isNewBurst(rhs) {
				continue
			}
			bound++
			if found = info.Defs[name]; found == nil {
				found = info.Uses[name]
			}
		}
		return true
	})
	return found, bound
}

// isNewBurst reports whether e is a call to ingest.NewBurst.
func isNewBurst(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := selector.X.(*ast.Ident)
	return ok && pkg.Name == "ingest" && selector.Sel.Name == "NewBurst"
}

// parameter is fn's parameter called name, or nil.
func parameter(fn *ast.FuncDecl, name string, info *types.Info) types.Object {
	for _, field := range fn.Type.Params.List {
		for _, each := range field.Names {
			if each.Name == name {
				return info.Defs[each]
			}
		}
	}
	return nil
}

// unimported is an importer that imports nothing. See burstWires.
type unimported struct{}

func (unimported) Import(path string) (*types.Package, error) {
	return nil, fmt.Errorf("%s is not imported by this check", path)
}

// burstWiringFixture is serve.go's burst wires and nothing else, so the check
// can be seen refusing each way it can be broken.
const burstWiringFixture = `package main

import "github.com/Eyevinn/open-origin/internal/ingest"

func serve() {
	burst := ingest.NewBurst(ingestBurst())
	srtDoorOptions()
	ertmpDoorOptions()
	resolve := resolveGeneration(nil, nil, burst)
	_ = resolve
	cmafIngestHandler(nil, burst)
}

func cmafIngestHandler(listeners any, burst *ingest.Burst) { cmafIngestOptions(listeners, nil, burst) }
func cmafIngestOptions(door, credential any, burst *ingest.Burst) { doorLimits(door, burst) }
func srtDoorOptions() { doorLimits(nil, nil) }
func ertmpDoorOptions() { doorLimits(nil, nil) }
func doorLimits(limits any, burst *ingest.Burst) {}
func resolveGeneration(srt, rtmp any, burst *ingest.Burst) func() { return nil }
func ingestBurst() int { return 0 }
`

// TestTheBurstWiringCheckNamesTheCallItFailsOn is the check above seen red
// (#503): a call that lost its burst parameter is a failure naming that call
// rather than a panic, and an identifier named burst that serve did not bind
// from ingest.NewBurst is not the node's burst. The fixture as written is seen
// green, so a check that refused everything would fail here too.
func TestTheBurstWiringCheckNamesTheCallItFailsOn(t *testing.T) {
	const built = "built := ingest.NewBurst(ingestBurst())\n\t_ = built\n\t"
	for _, c := range []struct {
		name, from, to, append, want string
	}{
		{name: "as serve.go wires it"},
		{
			name: "a lost parameter",
			from: "resolveGeneration(nil, nil, burst)", to: "resolveGeneration(nil, nil)",
			want: "serve calls resolveGeneration with 2 arguments",
		},
		{
			name: "a local burst serve did not build",
			from: "burst := ingest.NewBurst(ingestBurst())", to: built + "var burst *ingest.Burst",
			want: "serve calls cmafIngestHandler with burst as argument 2, want the burst serve binds",
		},
		{
			name: "a package-level burst",
			from: "burst := ingest.NewBurst(ingestBurst())", to: built, append: "\nvar burst *ingest.Burst\n",
			want: "serve calls resolveGeneration with burst as argument 3, want the burst serve binds",
		},
		{
			name: "a streaming door handed a burst",
			from: "func srtDoorOptions() { doorLimits(nil, nil) }",
			to:   "func srtDoorOptions() { var burst *ingest.Burst; doorLimits(nil, burst) }",
			want: "srtDoorOptions calls doorLimits with burst as argument 2, want nil",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			source := burstWiringFixture
			if c.from != "" {
				if !strings.Contains(source, c.from) {
					t.Fatalf("the fixture has no %q to break", c.from)
				}
				source = strings.Replace(source, c.from, c.to, 1)
			}
			source += c.append
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "serve.go", source, 0)
			if err != nil {
				t.Fatalf("parsing the fixture: %v", err)
			}
			problems := burstWires(fset, []*ast.File{file})
			if c.want == "" {
				for _, problem := range problems {
					t.Errorf("the fixture as serve.go wires it: %s", problem)
				}
				return
			}
			for _, problem := range problems {
				if strings.Contains(problem, c.want) {
					return
				}
			}
			t.Errorf("no problem reads %q; the check said %q", c.want, problems)
		})
	}
}
