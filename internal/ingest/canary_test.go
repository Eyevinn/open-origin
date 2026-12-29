package ingest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// The canary every door's conformance table uses (dev-734, OPS-5), and the check
// that a table has a row for every refusal reason its door counts under (dev-841).
// The tables themselves are ertmpcanary_test.go, srtcanary_test.go and
// cmafcanary_test.go.

// The canary conformance tests (dev-734, OPS-5): one per door, each a table over
// every refusal reason that door declares, with this string in every field a
// peer controls. A door may name what the node's document declares and nothing
// else a peer chose, so the canary reaching a log line, an error or a status is
// a peer-chosen string written where an operator's tooling keeps it — and a
// streamid, a request path or a stream key is where an encoder carries its
// credential.
//
// It is one string for every door so a grep over a node.log finds every leak
// at once, and it has nothing a parser would split or escape: no slash, no
// colon, no percent sign and no space.
const ingestCanary = "CNRYd05a8d02a5"

// assertNoCanary fails if text carries the canary.
func assertNoCanary(t *testing.T, where, text string) {
	t.Helper()
	if strings.Contains(text, ingestCanary) {
		t.Errorf("%s carries the peer's canary %q; a door names only what the document declares (OPS-5, dev-734):\n%s",
			where, ingestCanary, text)
	}
}

// assertEveryReasonHasARow fails for each refusal reason the door refuses under
// that the table never reached, so a door that starts refusing under another
// reason is a door whose table has to grow before it is green.
//
// What a door refuses under is every Refused* constant its file names in code,
// wherever the constant is declared — a door counts under reasons limits.go,
// refusals.go and cmafread.go declare as well as its own — and limits.go's, because
// every door is behind the shared limiter, which counts its three itself. reads
// are the files its media goes through besides its own, whose refusals are the
// door's too.
func assertEveryReasonHasARow(t *testing.T, file string, covered map[string]bool, reads ...string) {
	t.Helper()
	declared, _ := refusalReasonsDeclaredHere(t)
	names := refusedNamesIn(t, file)
	for _, shared := range append(reads, "limits.go") {
		for name := range refusedNamesIn(t, shared) {
			names[name] = true
		}
	}
	// And every reason any non-test file counts under this door's transport,
	// which is how composite.go counts srt/unsupported-codec without srt.go
	// naming it (dev-841).
	for name := range refusedNamesCountedFor(t, doorTransportOf[file]) {
		names[name] = true
	}
	for name := range names {
		reason, known := declared[name]
		if !known {
			t.Errorf("%s names %s, which this package does not declare as a refusal reason", file, name)
			continue
		}
		if !covered[reason] {
			t.Errorf("the %s door refuses under %q (%s) and the canary table has no row for it",
				file, reason, name)
		}
	}
}

// refusedNamesIn is every Refused* identifier file uses in code, declarations
// included and comments not.
func refusedNamesIn(t *testing.T, file string) map[string]bool {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}
	names := map[string]bool{}
	ast.Inspect(parsed, func(node ast.Node) bool {
		if ident, isIdent := node.(*ast.Ident); isIdent && strings.HasPrefix(ident.Name, "Refused") {
			names[ident.Name] = true
		}
		return true
	})
	if len(names) == 0 {
		t.Fatalf("%s names no refusal reason, so the table would be checked against nothing", file)
	}
	return names
}

// doorTransportOf is the transport constant each door file counts under.
var doorTransportOf = map[string]string{
	"srt.go": "TransportSRT", "cmafingest.go": "TransportCMAFIngest", "ertmp.go": "TransportERTMP",
}

// doorFiles are the files whose DoorRefused calls take a variable reason or door
// the per-file scan already covers: each door's own, the shared limiter's, and
// hls-pull's, which counts what it fetched under a reason its decode returned.
var doorFiles = map[string]bool{
	"srt.go": true, "cmafingest.go": true, "ertmp.go": true, "limits.go": true, "hlspull.go": true,
}

// transportStreamTransports are the transports a value read off an input's
// address can name on a transport-stream branch.
var transportStreamTransports = map[string]bool{"TransportSRT": true, "TransportUDP": true, "TransportRTP": true}

// refusedNamesCountedFor is every Refused* constant a DoorRefused call in any
// non-test file of this package counts under transport, whichever file the call
// is in (dev-841). A first argument that is a Transport* constant names its door;
// one that is a value read off an input's address (.Transport) may name any
// transport-stream door. A reason that is a variable is the per-file scan's.
func refusedNamesCountedFor(t *testing.T, transport string) map[string]bool {
	t.Helper()
	if transport == "" {
		t.Fatal("no transport is named for this door file")
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading this package's directory: %v", err)
	}
	last := func(expr ast.Expr) string {
		switch e := expr.(type) {
		case *ast.Ident:
			return e.Name
		case *ast.SelectorExpr:
			return e.Sel.Name
		}
		return ""
	}
	names := map[string]bool{}
	calls := 0
	for _, entry := range entries {
		file := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			continue
		}
		fileSet := token.NewFileSet()
		parsed, err := parser.ParseFile(fileSet, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %s: %v", file, err)
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			call, isCall := node.(*ast.CallExpr)
			if !isCall || last(call.Fun) != "DoorRefused" {
				return true
			}
			calls++
			door, reason := "", ""
			if len(call.Args) == 2 {
				door, reason = last(call.Args[0]), last(call.Args[1])
			}
			// A door file's and limits.go's variable reasons and doors are the
			// per-file scan's; anywhere else a call this scan cannot resolve is
			// a reason it would silently miss.
			resolved := (strings.HasPrefix(door, "Transport") || door == "Transport") && strings.HasPrefix(reason, "Refused")
			if !resolved && !doorFiles[file] {
				t.Errorf("%s: a DoorRefused call whose transport or reason this scan cannot resolve; "+
					"name them as a Transport* constant or .Transport and a Refused* constant, or the check misses it",
					fileSet.Position(call.Pos()))
			}
			counted := door == transport || (door == "Transport" && transportStreamTransports[transport])
			if counted && strings.HasPrefix(reason, "Refused") {
				names[reason] = true
			}
			return true
		})
	}
	if calls == 0 {
		t.Fatal("no DoorRefused call found, so the scan would check nothing")
	}
	return names
}
