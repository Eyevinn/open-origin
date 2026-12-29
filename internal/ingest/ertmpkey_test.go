package ingest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: how the eRTMP door compares a stream key, read from the
// source because it is a timing property no test can measure (dev-65, dev-612,
// dev-777). The door's behaviour on a right or a wrong key is ertmp_test.go's;
// the digest comparison itself, credentialMatches, is cmafcredential_test.go's.

// The eRTMP stream key is compared over SHA-256 digests, through
// credentialMatches, and never raw (dev-612, OPS-5); the configured keys' digests
// are the ones the table was installed with, and every key on the door is
// compared, whatever the presented app (dev-777).
//
// subtle.ConstantTimeCompare returns at once on a length mismatch, so over the
// raw keys a refusal's timing is the configured key's length; hashing each
// configured key per publish made it the key's length in 64-byte blocks; and
// skipping the keys of other apps made it whether the app is declared and how
// many inputs it has. No test can time any of that on a loaded machine (dev-65),
// so this reads the source, as TestTheCMAFIngestCredentialIsComparedOverDigests
// does for the CMAF-Ingest door; that test holds what credentialMatches itself
// does.
func TestTheStreamKeyIsComparedOverItsDigest(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "ertmp.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parsing ertmp.go: %v", err)
	}
	var routeForKey *ast.FuncDecl
	for _, decl := range file.Decls {
		if function, ok := decl.(*ast.FuncDecl); ok && function.Name.Name == "routeForKey" {
			routeForKey = function
		}
	}
	if routeForKey == nil {
		t.Fatal("ertmp.go has no routeForKey; the comparison moved, and this test with it")
	}
	params := routeForKey.Type.Params.List
	presented := params[len(params)-1].Names[len(params[len(params)-1].Names)-1].Name

	// One digest per publish: the presented key's, before the loop.
	digest := ""
	for _, statement := range routeForKey.Body.List {
		assign, ok := statement.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			continue
		}
		if call, ok := assign.Rhs[0].(*ast.CallExpr); ok && isCallTo(call, "", "CredentialDigest") &&
			len(call.Args) == 1 && isIdent(call.Args[0], presented) {
			digest = assign.Lhs[0].(*ast.Ident).Name
		}
	}
	if digest == "" {
		t.Errorf("routeForKey does not digest %s with CredentialDigest once, before the loop", presented)
	}
	if got := callsTo(routeForKey, "", "CredentialDigest"); len(got) != 1 {
		t.Errorf("routeForKey calls CredentialDigest %d times, want once per publish, over the presented key; "+
			"a configured key's digest is the installed table's (ERTMPKey.Digest)", len(got))
	}

	// One loop, over every key on the door.
	var loops []*ast.RangeStmt
	ast.Inspect(routeForKey.Body, func(node ast.Node) bool {
		if loop, ok := node.(*ast.RangeStmt); ok {
			loops = append(loops, loop)
		}
		return true
	})
	if len(loops) != 1 {
		t.Fatalf("routeForKey has %d range loops, want one, over the door's keys", len(loops))
	}
	loop := loops[0]
	if call, ok := loop.X.(*ast.CallExpr); !ok || !isMethodCall(call, "d", "keys") {
		t.Error("routeForKey's loop is not over d.keys(), every key on the door")
	}
	candidate, _ := loop.Value.(*ast.Ident)
	if candidate == nil {
		t.Fatal("routeForKey's loop names no value for the candidate key")
	}

	// The comparison is a statement of its own in the loop body, so nothing
	// about the app decides whether it runs, and nothing in the body leaves an
	// iteration early.
	compared := false
	for _, statement := range loop.Body.List {
		assign, ok := statement.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			continue
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok || !isCallTo(call, "", "credentialMatches") || len(call.Args) != 2 {
			continue
		}
		configured, ok := call.Args[1].(*ast.SelectorExpr)
		compared = compared || isIdent(call.Args[0], digest) && ok && isIdent(configured.X, candidate.Name) &&
			configured.Sel.Name == "Digest"
	}
	if !compared {
		t.Errorf("routeForKey's loop body has no statement of its own assigning credentialMatches(%s, %s.Digest); "+
			"a comparison under a condition on the app compares only that app's keys", digest, candidate.Name)
	}
	if got := callsTo(routeForKey, "", "credentialMatches"); len(got) != 1 {
		t.Errorf("routeForKey calls credentialMatches %d times, want once, in the loop over every key", len(got))
	}
	ast.Inspect(loop.Body, func(node ast.Node) bool {
		switch leave := node.(type) {
		case *ast.BranchStmt:
			t.Errorf("routeForKey's loop body has a %s: every key on the door is compared, whatever its app "+
				"and after a match", leave.Tok)
		case *ast.ReturnStmt:
			t.Error("routeForKey's loop body returns: every key on the door is compared, after a match too")
		}
		return true
	})

	// Never the raw key, and never a digest computed here of a configured one.
	for _, pkg := range [][2]string{{"subtle", "ConstantTimeCompare"}, {"sha256", "Sum256"}} {
		if got := callsTo(routeForKey, pkg[0], pkg[1]); len(got) != 0 {
			t.Errorf("routeForKey calls %s.%s %d times itself; compare through credentialMatches, over the "+
				"presented digest and the installed one", pkg[0], pkg[1], len(got))
		}
	}
	ast.Inspect(routeForKey.Body, func(node ast.Node) bool {
		if selector, ok := node.(*ast.SelectorExpr); ok && selector.Sel.Name == "Key" {
			t.Error("routeForKey reads a configured Key; the door compares the installed Digest, never the raw key")
		}
		return true
	})
}

// A stream key routes a publish only to an input on the app the publish names,
// though every key on the door is compared (dev-777): the app is matched inside
// the loop, not dropped from it.
func TestAStreamKeyRoutesOnlyToAnInputOnThePresentedApp(t *testing.T) {
	key := func(channel api.ChannelID, app, value string) ERTMPKey {
		return ERTMPKey{Channel: channel, Input: "main", App: app, Key: []byte(value),
			Digest: CredentialDigest([]byte(value))}
	}
	door := &ertmpDoor{keys: func() []ERTMPKey {
		return []ERTMPKey{
			key("one", "live", "a-shared-stream-key"),
			key("two", "studio", "a-shared-stream-key"),
			key("three", "backup", "another-stream-key"),
		}
	}}
	for _, c := range []struct {
		app, key string
		want     api.ChannelID // empty: refused
	}{
		{"live", "a-shared-stream-key", "one"},
		{"studio", "a-shared-stream-key", "two"},
		{"backup", "another-stream-key", "three"},
		{"backup", "a-shared-stream-key", ""},
		{"live", "another-stream-key", ""},
		{"undeclared", "a-shared-stream-key", ""},
		{"live", "", ""},
	} {
		id, matched := door.routeForKey(c.app, []byte(c.key))
		var got api.ChannelID
		if matched {
			got = id.channel
		}
		if got != c.want {
			t.Errorf("a publish to app %q with the %d-byte key routes to %q, want %q", c.app, len(c.key), got, c.want)
		}
	}
}

// isCallTo is whether call is to pkg.name, or to the bare name when pkg is
// empty.
func isCallTo(call *ast.CallExpr, pkg, name string) bool {
	switch callee := call.Fun.(type) {
	case *ast.Ident:
		return pkg == "" && callee.Name == name
	case *ast.SelectorExpr:
		qualifier, ok := callee.X.(*ast.Ident)
		return ok && pkg != "" && qualifier.Name == pkg && callee.Sel.Name == name
	}
	return false
}

// isMethodCall is whether call is receiver.name().
func isMethodCall(call *ast.CallExpr, receiver, name string) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	return ok && isIdent(selector.X, receiver) && selector.Sel.Name == name
}

// isIdent is whether expr is the identifier name.
func isIdent(expr ast.Expr, name string) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == name
}
