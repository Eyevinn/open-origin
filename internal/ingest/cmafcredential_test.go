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
// one is admitted (#504). This half holds the behaviour the digest comparison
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

	for _, credential := range wrong {
		if credentialMatches([]byte(credential), []byte(expected)) {
			t.Errorf("credentialMatches(%q, %q) is true", credential, expected)
		}
	}
	if !credentialMatches([]byte(expected), []byte(expected)) {
		t.Error("credentialMatches of a credential and itself is false")
	}
}

// The CMAF-Ingest credential is compared over SHA-256 digests, as the control
// token is, and never raw (#504).
//
// subtle.ConstantTimeCompare returns at once on a length mismatch, so over the
// raw values a refusal's timing is the configured credential's length. No test
// can time that on a loaded machine (#65), so this reads the source instead:
// authorize compares through credentialMatches in both schemes and calls
// subtle.ConstantTimeCompare nowhere itself, and credentialMatches digests
// both of its arguments and compares the two digests.
func TestTheCMAFIngestCredentialIsComparedOverDigests(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "cmafingest.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parsing cmafingest.go: %v", err)
	}
	functions := map[string]*ast.FuncDecl{}
	for _, decl := range file.Decls {
		if function, ok := decl.(*ast.FuncDecl); ok {
			functions[function.Name.Name] = function
		}
	}

	authorize, compare := functions["authorize"], functions["credentialMatches"]
	if authorize == nil || compare == nil {
		t.Fatal("cmafingest.go has no authorize or no credentialMatches; the comparison moved, and this test with it")
	}
	if got := callsTo(authorize, "", "credentialMatches"); len(got) != 2 {
		t.Errorf("authorize calls credentialMatches %d times, want once per scheme (bearer, basic)", len(got))
	}
	if got := callsTo(authorize, "subtle", "ConstantTimeCompare"); len(got) != 0 {
		t.Errorf("authorize calls subtle.ConstantTimeCompare %d times itself; over the raw credential that is "+
			"a length oracle, so compare through credentialMatches", len(got))
	}

	var digested []string
	for _, call := range callsTo(compare, "sha256", "Sum256") {
		if name, ok := call.Args[0].(*ast.Ident); ok {
			digested = append(digested, name.Name)
		}
	}
	params := compare.Type.Params.List
	if len(params) != 1 || len(params[0].Names) != 2 {
		t.Fatalf("credentialMatches takes %d parameter groups, want (presented, expected []byte)", len(params))
	}
	for _, param := range params[0].Names {
		found := false
		for _, name := range digested {
			found = found || name == param.Name
		}
		if !found {
			t.Errorf("credentialMatches does not digest %s with sha256.Sum256; it digests %v", param.Name, digested)
		}
	}
	if got := callsTo(compare, "subtle", "ConstantTimeCompare"); len(got) != 1 {
		t.Errorf("credentialMatches calls subtle.ConstantTimeCompare %d times, want once, over the two digests", len(got))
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
