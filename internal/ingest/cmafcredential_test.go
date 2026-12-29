package ingest

import (
	"encoding/base64"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"testing"
)

// A credential of the wrong length is refused, in both schemes, and the right
// one is admitted (dev-504). This half holds the behaviour the digest comparison
// must keep; it cannot see the length oracle the comparison removes, which is
// a timing property, and TestTheCMAFIngestCredentialIsComparedOverDigests
// holds that instead.
func TestACMAFIngestCredentialOfTheWrongLengthIsRefused(t *testing.T) {
	const expected = "encoder:hunter2"
	wrong := []string{
		"", "e", "encoder:hunter", "encoder:hunter2 ", "encoder:hunter22",
		"encoder:hunter2encoder:hunter2", " encoder:hunter2",
	}
	for _, mode := range []struct {
		name   string
		mode   string
		header func(string) string
	}{
		{"bearer", CMAFIngestAuthBearer, func(c string) string { return "Bearer " + c }},
		{"basic", CMAFIngestAuthBasic, func(c string) string {
			return "Basic " + base64.StdEncoding.EncodeToString([]byte(c))
		}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			door, _, clock := testDoor(t, CMAFIngestAuth{Mode: mode.mode, Credential: []byte(expected)}, Limits{}, 0)
			testBranch(t, door, clock, "/live/ch1", "v1080")
			presenting := func(credential string) int {
				return post(t, door, "/live/ch1", nil, func(r *http.Request) {
					r.Header.Set("Authorization", mode.header(credential))
				}).StatusCode
			}
			for _, credential := range wrong {
				if got := presenting(credential); got != 401 {
					t.Errorf("a %d-byte credential against a %d-byte one was answered %d, want 401",
						len(credential), len(expected), got)
				}
			}
			if got := presenting(expected); got != 200 {
				t.Errorf("the configured credential was answered %d, want 200", got)
			}
		})
	}

	configured := CredentialDigest([]byte(expected))
	for _, credential := range wrong {
		if credentialMatches(CredentialDigest([]byte(credential)), configured) {
			t.Errorf("credentialMatches of %q's digest and %q's is true", credential, expected)
		}
	}
	if !credentialMatches(CredentialDigest([]byte(expected)), configured) {
		t.Error("credentialMatches of a credential's digest and its own is false")
	}
}

// The CMAF-Ingest credential is compared over SHA-256 digests, as the control
// token is, and never raw (dev-504); the configured credential's digest is the
// one the door computed when it was built, and never one computed per request
// (dev-777).
//
// subtle.ConstantTimeCompare returns at once on a length mismatch, so over the
// raw values a refusal's timing is the configured credential's length, and
// hashing the configured credential per request made it that length in
// 64-byte blocks. No test can time either on a loaded machine (dev-65), so this
// reads the source instead: authorize compares, in both schemes, the digest of
// what was presented with d.credentialDigest through credentialMatches, and
// hashes nothing else and compares nothing itself; credentialMatches takes two
// digests, compares them once and hashes nothing; and CredentialDigest is
// SHA-256 over its argument.
func TestTheCMAFIngestCredentialIsComparedOverDigests(t *testing.T) {
	functions := map[string]*ast.FuncDecl{}
	for _, name := range []string{"cmafingest.go", "credential.go"} {
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			if function, ok := decl.(*ast.FuncDecl); ok {
				functions[function.Name.Name] = function
			}
		}
	}

	authorize, compare, digest := functions["authorize"], functions["credentialMatches"], functions["CredentialDigest"]
	if authorize == nil || compare == nil || digest == nil {
		t.Fatal("cmafingest.go has no authorize, or credential.go no credentialMatches or CredentialDigest; the comparison moved, " +
			"and this test with it")
	}

	comparisons := callsTo(authorize, "", "credentialMatches")
	if len(comparisons) != 2 {
		t.Errorf("authorize calls credentialMatches %d times, want once per scheme (bearer, basic)", len(comparisons))
	}
	for _, call := range comparisons {
		presented, ok := call.Args[0].(*ast.CallExpr)
		if !ok || !isCallTo(presented, "", "CredentialDigest") {
			t.Error("authorize's credentialMatches does not take the presented value's CredentialDigest first")
		}
		configured, ok := call.Args[1].(*ast.SelectorExpr)
		if !ok || !isIdent(configured.X, "d") || configured.Sel.Name != "credentialDigest" {
			t.Error("authorize's credentialMatches does not take d.credentialDigest, the digest computed when " +
				"the door was built, second")
		}
	}
	if got := callsTo(authorize, "", "CredentialDigest"); len(got) != len(comparisons) {
		t.Errorf("authorize calls CredentialDigest %d times, want once per comparison, over what was presented",
			len(got))
	}
	for _, pkg := range [][2]string{{"subtle", "ConstantTimeCompare"}, {"sha256", "Sum256"}} {
		if got := callsTo(authorize, pkg[0], pkg[1]); len(got) != 0 {
			t.Errorf("authorize calls %s.%s %d times itself; compare through credentialMatches, over the "+
				"presented digest and the door's", pkg[0], pkg[1], len(got))
		}
	}

	params := compare.Type.Params.List
	if len(params) != 1 || len(params[0].Names) != 2 {
		t.Fatalf("credentialMatches takes %d parameter groups, want (presented, configured [sha256.Size]byte)",
			len(params))
	}
	if array, ok := params[0].Type.(*ast.ArrayType); !ok || array.Len == nil {
		t.Error("credentialMatches does not take two digests ([sha256.Size]byte); a slice would be a raw value")
	}
	if got := callsTo(compare, "subtle", "ConstantTimeCompare"); len(got) != 1 {
		t.Errorf("credentialMatches calls subtle.ConstantTimeCompare %d times, want once, over the two digests", len(got))
	}
	if got := len(callsTo(compare, "sha256", "Sum256")) + len(callsTo(compare, "", "CredentialDigest")); got != 0 {
		t.Errorf("credentialMatches hashes %d times; the configured digest is computed once, before any call", got)
	}

	sums := callsTo(digest, "sha256", "Sum256")
	if len(sums) != 1 || !isIdent(sums[0].Args[0], digest.Type.Params.List[0].Names[0].Name) {
		t.Error("CredentialDigest is not sha256.Sum256 over its argument")
	}
}

// callsTo is every call in function to pkg.name, or to the bare name when pkg is
// empty.
func callsTo(function *ast.FuncDecl, pkg, name string) []*ast.CallExpr {
	var found []*ast.CallExpr
	ast.Inspect(function.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch callee := call.Fun.(type) {
		case *ast.Ident:
			if pkg == "" && callee.Name == name {
				found = append(found, call)
			}
		case *ast.SelectorExpr:
			if qualifier, ok := callee.X.(*ast.Ident); ok && pkg != "" && qualifier.Name == pkg && callee.Sel.Name == name {
				found = append(found, call)
			}
		}
		return true
	})
	return found
}
