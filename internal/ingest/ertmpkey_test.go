package ingest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// A concern file: how the eRTMP door compares a stream key, read from the
// source because it is a timing property no test can measure (#65, #612). The
// door's behaviour on a right or a wrong key is ertmp_test.go's; the digest
// comparison itself, credentialMatches, is cmafcredential_test.go's.

// The eRTMP stream key is compared over SHA-256 digests, through
// credentialMatches, and never raw (#612, OPS-5).
//
// subtle.ConstantTimeCompare returns at once on a length mismatch, so over the
// raw keys a refusal's timing is the configured key's length. No test can time
// that on a loaded machine (#65), so this reads the source, as
// TestTheCMAFIngestCredentialIsComparedOverDigests does for the CMAF-Ingest
// door; that test holds what credentialMatches itself does.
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
	if got := callsTo(routeForKey, "", "credentialMatches"); len(got) != 1 {
		t.Errorf("routeForKey calls credentialMatches %d times, want once, in the loop over candidates", len(got))
	}
	if got := callsTo(routeForKey, "subtle", "ConstantTimeCompare"); len(got) != 0 {
		t.Errorf("routeForKey calls subtle.ConstantTimeCompare %d times itself; over the raw key that is "+
			"a length oracle, so compare through credentialMatches", len(got))
	}
}
