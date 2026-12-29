package api

import (
	"go/ast"
	"go/token"
	"testing"
)

// The kinds are wire values: they reach logs, a metric label and /api/streams,
// so a duplicate or a re-spelt one is a consumer silently reading the wrong
// event. Pinning the whole set here is also what makes "a new runtime fact is a
// new kind" checkable — the rule stated at the const block is only a rule if
// adding one is a visible change, so the set is read from the source and not
// from this test's own literal (dev-508).
func TestEveryIngestEventKindHasItsOwnStableWireValue(t *testing.T) {
	want := map[string]struct {
		kind SourceEventKind
		wire string
	}{
		"SourceHeartbeat":   {SourceHeartbeat, "heartbeat"},
		"SourceConnected":   {SourceConnected, "connected"},
		"SourceLost":        {SourceLost, "lost"},
		"SourceReconnected": {SourceReconnected, "reconnected"},
		"SourceRepublished": {SourceRepublished, "republished"},
		"SourceSwitched":    {SourceSwitched, "switched"},
	}
	declared := constantsOfType(t, "SourceEventKind")
	for _, name := range declared {
		if _, pinned := want[name]; !pinned {
			t.Errorf("%s is a SourceEventKind this test does not pin: add it here with its wire value", name)
		}
	}
	if len(declared) != len(want) {
		t.Errorf("the source declares %d kinds %v, and this test pins %d", len(declared), declared, len(want))
	}
	seen := map[string]SourceEventKind{}
	for _, pinned := range want {
		if string(pinned.kind) != pinned.wire {
			t.Errorf("kind %q renders as %q, want %q", pinned.kind, string(pinned.kind), pinned.wire)
		}
		if other, taken := seen[pinned.wire]; taken {
			t.Errorf("%q is the wire value of both %v and %v", pinned.wire, other, pinned.kind)
		}
		seen[pinned.wire] = pinned.kind
	}
}

// constantsOfType names every constant this package's source declares with the
// named type, read the way freeze_test.go reads the frozen set. A const spec
// with neither a type nor a value repeats the one before it.
func constantsOfType(t *testing.T, typeName string) []string {
	t.Helper()
	files, err := parsePackage(token.NewFileSet(), ".")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			var typ ast.Expr
			for _, spec := range gen.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if value.Type != nil || len(value.Values) != 0 {
					typ = value.Type
				}
				if ident, ok := typ.(*ast.Ident); ok && ident.Name == typeName {
					for _, name := range value.Names {
						names = append(names, name.Name)
					}
				}
			}
		}
	}
	return names
}

// TimelineInherited is a fact about the source and defaults to false, which is
// what a channel on the default arrival-time anchor is: a grid this node
// estimates. The zero value being the estimating one is the property worth
// pinning — a source that forgot to set the field must not claim a
// reproducible grid.
func TestASourceInfoInheritsNoTimelineUnlessItSaysSo(t *testing.T) {
	if (SourceInfo{Transport: "udp"}).TimelineInherited {
		t.Fatal("the zero SourceInfo claims an inherited timeline")
	}
	if !(SourceInfo{Transport: "cmaf-ingest", TimelineInherited: true}).TimelineInherited {
		t.Fatal("a source that says it inherits a timeline does not read as one")
	}
}
