package ingest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The refusal-reason vocabulary as a checked bound rather than a claim
// (MON-12).
//
// open_origin_ingest_refusals_total's reason label takes its values from the
// Refused* constants this package declares, and limits.go used to call them a
// closed set of three — the limiter's three, written when they were all there
// were, and wrong by an order of magnitude once the three doors landed (#257).
// A sentence in a comment is what rotted, so the bound is asserted here
// instead: adding a reason is fine, and adding one without noticing that the
// label grew is what this refuses.
//
// It reads the source rather than the constants themselves because a Go
// constant is not reachable at run time by name — there is nothing to range
// over — and fuzztargets_test.go already establishes go/ast over the tree as
// how this package asserts about its own shape.

// refusalReasonCeiling is how many Refused* constants this package declares.
//
// Fifty-one at this tip: the shared door limiter's three (limits.go), the five
// several doors share (refusals.go), seven for SRT's stream-ID handshake
// (srt.go), four for eRTMP (ertmp.go), eleven for CMAF-Ingest's path and
// authorisation checks (cmafingest.go), eleven for the fragment checks it shares
// with hls-pull (cmafread.go) and ten for hls-pull (hlspull.go). Raise it in the same commit as the reason that moves it,
// which is the point — the number is a scrape's worth of new series, and MON-12
// is the requirement that says somebody decides to spend them.
const refusalReasonCeiling = 51

// TestTheRefusalReasonsAreBoundedByTheCodeAndNotByTheWire is MON-12 over this
// label: a finite set, each value a literal in this package's own source, so
// nothing a peer sends can become a series.
func TestTheRefusalReasonsAreBoundedByTheCodeAndNotByTheWire(t *testing.T) {
	t.Parallel()

	reasons, computed := refusalReasonsDeclaredHere(t)

	if len(reasons) != refusalReasonCeiling {
		t.Errorf("this package declares %d Refused* constants and refusalReasonCeiling is %d;\n"+
			"  raise the ceiling to %d in the same commit as the new reason, and say in limits.go what the label now costs",
			len(reasons), refusalReasonCeiling, len(reasons))
	}

	for _, name := range computed {
		t.Errorf("%s is not a string literal, so the label's cardinality is no longer bounded by this file (MON-12)", name)
	}

	names := make([]string, 0, len(reasons))
	for name := range reasons {
		names = append(names, name)
	}
	slices.Sort(names)

	seen := make(map[string]string, len(reasons))
	for _, name := range names {
		value := reasons[name]
		if first, duplicate := seen[value]; duplicate {
			t.Errorf("%s and %s are both %q, so two reasons share one series", first, name, value)
			continue
		}
		seen[value] = name
	}
}

// refusalReasonsDeclaredHere returns every Refused* constant in this package's
// non-test files by name and value, and the names of any whose value is not a
// string literal.
func refusalReasonsDeclaredHere(t *testing.T) (map[string]string, []string) {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading this package's directory: %v", err)
	}

	reasons := make(map[string]string)
	var computed []string
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			gen, isGen := decl.(*ast.GenDecl)
			if !isGen || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				value, isValue := spec.(*ast.ValueSpec)
				if !isValue {
					continue
				}
				for i, ident := range value.Names {
					if !strings.HasPrefix(ident.Name, "Refused") {
						continue
					}
					if i >= len(value.Values) {
						computed = append(computed, ident.Name)
						continue
					}
					literal, isLiteral := value.Values[i].(*ast.BasicLit)
					if !isLiteral || literal.Kind != token.STRING {
						computed = append(computed, ident.Name)
						continue
					}
					unquoted, err := strconv.Unquote(literal.Value)
					if err != nil {
						t.Fatalf("%s's value %s does not unquote: %v", ident.Name, literal.Value, err)
					}
					reasons[ident.Name] = unquoted
				}
			}
		}
	}
	slices.Sort(computed)
	return reasons, computed
}

// TestTheRunbookNamesEveryRefusalReason is #2011: #1336's gap 13 for the
// runbook, over the whole vocabulary rather than hls-pull's slice of it. Every
// Refused* value this package declares is named in backticks in "Reading a
// door's refusal reasons" or in the hls-pull section, so an operator who
// reads a value off open_origin_ingest_refusals_total's reason label finds it
// there. Only those two sections count: the SRT dial-rejection table is a
// different metric, and a reason must not pass on its account.
func TestTheRunbookNamesEveryRefusalReason(t *testing.T) {
	t.Parallel()

	declared, _ := refusalReasonsDeclaredHere(t)
	runbook, err := os.ReadFile("../../docs/runbook.md")
	if err != nil {
		t.Fatal(err)
	}
	var read strings.Builder
	for _, heading := range []string{
		"### Reading a door's refusal reasons\n",
		"### Reading an hls-pull input's refusals and failed requests\n",
	} {
		_, section, found := strings.Cut(string(runbook), heading)
		if !found {
			t.Fatalf("the runbook has no %q", strings.TrimSpace(heading))
		}
		section, _, _ = strings.Cut(section, "\n#")
		read.WriteString(section)
	}

	var missing []string
	for _, reason := range declared {
		if !strings.Contains(read.String(), "`"+reason+"`") {
			missing = append(missing, reason)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("the runbook's refusal-reason sections never name %v in backticks", missing)
	}
}
