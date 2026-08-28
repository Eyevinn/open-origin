package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"strings"
	"testing"

	cueast "cuelang.org/go/cue/ast"
	cueparser "cuelang.org/go/cue/parser"
	cuetoken "cuelang.org/go/cue/token"
)

// This file holds two naming guards a reviewer cannot enforce by reading.
// ADR-0011's Configuration/ChannelConfig split is checked on both sides —
// this package's Go identifiers and the embedded CUE schema — because a
// reservation on only one side leaves the other free to drift back. The
// `_<field>Positive` convention below is the loader's own error-reporting
// contract: a positivity failure is rendered using the field name embedded
// in the assertion's identifier, so a copy-pasted assertion that names the
// wrong field silently sends the operator to fix a field that was already
// correct.

// ADR-0011's collision guard is the one naming rule in this codebase that a
// reviewer cannot reliably enforce by reading, because both words are correct
// English for what the thing is. "Configuration" names the media-plane packaging
// identity of ADR-0004 — a runtime fact derived from the stream, carried as
// api.ConfigID. What this package holds is a "ChannelConfig": operator-authored,
// declarative, control plane.
//
// The two are one letter apart in a sentence and a whole plane apart in the
// design, so the guard is a test rather than a convention.
var reservedNames = map[string]string{
	"configuration": "\"Configuration\" is the media-plane identity of ADR-0004 (api.ConfigID);\n" +
		"  the control-plane document is a ChannelConfig",
	"profile":  "\"profile\" is CONTEXT.md's avoid-word for both Configuration and ChannelConfig",
	"settings": "\"settings\" is CONTEXT.md's avoid-word for ChannelConfig",
}

func TestTheConfigPlaneNeverSaysConfiguration(t *testing.T) {
	fset := token.NewFileSet()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading the package directory: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}

		file, parseErr := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if parseErr != nil {
			t.Fatalf("parsing %s: %v", name, parseErr)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch declared := node.(type) {
			case *ast.TypeSpec:
				checkName(t, fset, declared.Pos(), "type", declared.Name.Name)
			case *ast.Field:
				for _, fieldName := range declared.Names {
					checkName(t, fset, fieldName.Pos(), "field", fieldName.Name)
				}
			}
			return true
		})
	}
}

// TestTheSchemaNeverDefinesAConfiguration applies the same guard to the CUE
// side, where the identifiers an operator reads are chosen.
func TestTheSchemaNeverDefinesAConfiguration(t *testing.T) {
	err := fs.WalkDir(schemaFS, schemaDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		source, readErr := fs.ReadFile(schemaFS, path)
		if readErr != nil {
			return readErr
		}
		for _, reserved := range []string{"#Configuration", "#Profile", "#Settings"} {
			if strings.Contains(string(source), reserved) {
				t.Errorf("%s defines %s;\n  %s", path, reserved, reservedNames["configuration"])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the embedded schema: %v", err)
	}
}

func checkName(t *testing.T, fset *token.FileSet, pos token.Pos, kind, name string) {
	t.Helper()
	// The guard is on the whole identifier, not on a substring: ChannelConfig
	// and configHashLength are the words we want, and a rule that flagged them
	// would be turned off within a week.
	if reason, reserved := reservedNames[strings.ToLower(name)]; reserved {
		t.Errorf("%s: %s %s is a reserved name;\n  %s", fset.Position(pos), kind, name, reason)
	}
}

// TestEveryPositivityAssertionGuardsTheFieldItNames is the other end of the
// `_<field>Positive` convention: the loader rewrites a failure of one of these
// into a message about <field> (see positiveDuration), so the assertion's name
// is load-bearing rather than decorative. A copy-paste that left `_capPositive`
// parsing `base` would tell an operator to fix a field that is already correct,
// and the document they came back with would still be invalid.
//
// CUE itself catches only half of that: an assertion naming a field that does
// not exist fails to resolve and the schema does not build, but one naming the
// wrong existing field evaluates perfectly.
func TestEveryPositivityAssertionGuardsTheFieldItNames(t *testing.T) {
	names, err := definitionFiles()
	if err != nil {
		t.Fatalf("listing the embedded schema: %v", err)
	}

	asserted := 0
	for _, name := range names {
		source, readErr := schemaFS.ReadFile(path.Join(schemaDir, name))
		if readErr != nil {
			t.Fatalf("reading %s: %v", name, readErr)
		}
		file, parseErr := cueparser.ParseFile(name, source)
		if parseErr != nil {
			t.Fatalf("parsing %s: %v", name, parseErr)
		}

		cueast.Walk(file, func(node cueast.Node) bool {
			field, isField := node.(*cueast.Field)
			if !isField {
				return true
			}
			label, _, labelErr := cueast.LabelName(field.Label)
			if labelErr != nil || !strings.HasPrefix(label, "_") || !strings.HasSuffix(label, positiveSuffix) {
				return true
			}
			asserted++

			want := strings.TrimSuffix(strings.TrimPrefix(label, "_"), positiveSuffix)
			got, ok := positivelyBoundField(field.Value)
			switch {
			case !ok:
				t.Errorf("%s: %s is not `time.ParseDuration(%s) & >0`;\n"+
					"  the loader reports this assertion as a bound on %s, so it has to be one",
					name, label, want, want)
			case got != want:
				t.Errorf("%s: %s bounds %s, not %s;\n"+
					"  an operator would be told to fix %s while %s is the invalid field",
					name, label, got, want, want, got)
			}
			return false
		}, nil)
	}

	// A convention test that passes by finding nothing is worse than no test:
	// the whole point is that these exist.
	if asserted == 0 {
		t.Errorf("no `_<field>%s` assertions found in the embedded schema;\n"+
			"  either they were removed, or this test no longer recognizes them", positiveSuffix)
	}
}

// positivelyBoundField reports the field a `time.ParseDuration(<field>) & >0`
// expression bounds. Anything else reports false, including a bound that is not
// `>0`: the message the loader renders says "must be a positive duration", and
// an assertion that admitted zero would make that sentence false.
func positivelyBoundField(expr cueast.Expr) (string, bool) {
	binary, isBinary := expr.(*cueast.BinaryExpr)
	if !isBinary || binary.Op != cuetoken.AND {
		return "", false
	}
	call, isCall := binary.X.(*cueast.CallExpr)
	bound, isBound := binary.Y.(*cueast.UnaryExpr)
	if !isCall || !isBound {
		return "", false
	}
	if bound.Op != cuetoken.GTR {
		return "", false
	}
	if zero, isLit := bound.X.(*cueast.BasicLit); !isLit || zero.Value != "0" {
		return "", false
	}

	selector, isSelector := call.Fun.(*cueast.SelectorExpr)
	if !isSelector {
		return "", false
	}
	pkg, isIdent := selector.X.(*cueast.Ident)
	if !isIdent || pkg.Name != "time" {
		return "", false
	}
	if called, _, err := cueast.LabelName(selector.Sel); err != nil || called != "ParseDuration" {
		return "", false
	}
	if len(call.Args) != 1 {
		return "", false
	}
	subject, isIdent := call.Args[0].(*cueast.Ident)
	if !isIdent {
		return "", false
	}
	return subject.Name, true
}
