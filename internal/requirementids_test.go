package internal_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// internal/charter_test.go, pkg/api/freeze_test.go and pkg/api/gen.go each
// declare their own notRequirements: the standards-body prefixes (ADR, AES,
// CEA, CTA, EN, ISO, RFC, SCTE) that match the requirement-ID shape without
// being one. The duplication across three files is deliberate — each gate
// reads its own file, in its own package, and gen.go must apply the same
// split to the gate it publishes a table from — and every one of the three
// comments already said the lists had to agree. What none of them did was
// check it: a comment that says "the same list" drifts silently the moment
// one file's list changes and the other two do not, which is exactly the
// drift found in this tree before this file existed (freeze_test.go and
// gen.go were missing CEA and AES that charter_test.go already excluded).
//
// This file makes the claim executable. It reads all three notRequirements
// composite literals by AST — never by grep or substring match, so a comment
// that merely mentions the identifier cannot be mistaken for the declaration
// — sorts each into a canonical form, and compares. A failure names both
// files and both of their lists, so a contributor who edits one exclusion
// list learns immediately which other two files still owe the same edit,
// instead of finding out only when gen.go's `-check` or a stale freeze table
// catches it downstream.
//
// The extractor itself is self-tested against fixtures under
// testdata/requirementids/, because a parser that degraded to "return an
// empty list whenever the shape is unexpected" would make any two files that
// both hit that bug compare as equal — the three real gates would then be
// "checked" by a test that could never fail. A file with no notRequirements
// declaration, one with it under a different name, and one where it is not a
// []string composite literal must all fail loudly instead.

// requirementIDGateFiles are the three declarations this test keeps in
// agreement, read relative to this package directory the way
// internal/fuzztargets_test.go's moduleRoot is.
var requirementIDGateFiles = []string{
	"charter_test.go",
	"../pkg/api/freeze_test.go",
	"../pkg/api/gen.go",
}

func TestRequirementIDExclusionsAgreeAcrossTheMechanicalGates(t *testing.T) {
	base, err := notRequirementsList(requirementIDGateFiles[0])
	if err != nil {
		t.Fatalf("reading notRequirements from %s: %v", requirementIDGateFiles[0], err)
	}
	for _, file := range requirementIDGateFiles[1:] {
		got, err := notRequirementsList(file)
		if err != nil {
			t.Fatalf("reading notRequirements from %s: %v", file, err)
		}
		if !slices.Equal(got, base) {
			t.Errorf("%s notRequirements = %v, but %s notRequirements = %v; "+
				"the requirement-ID exclusion lists must agree across all three mechanical gates",
				file, got, requirementIDGateFiles[0], base)
		}
	}
}

// TestRequirementIDExtractorFailsLoudlyRatherThanReturningEmpty runs the
// extractor over fixtures that each break the "notRequirements is a
// []string composite literal" shape one way. Without this, the agreement
// test above could pass for the wrong reason: two files the extractor
// silently read as empty would compare equal to each other.
func TestRequirementIDExtractorFailsLoudlyRatherThanReturningEmpty(t *testing.T) {
	cases := []struct {
		fixture string
		want    string
	}{
		{"absent.go", "no notRequirements"},
		{"renamed.go", "no notRequirements"},
		{"wrongtype.go", "not a []string composite literal"},
	}

	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			path := filepath.Join("testdata", "requirementids", c.fixture)
			list, err := notRequirementsList(path)
			if err == nil {
				t.Fatalf("extracting notRequirements from %s returned %v with no error, want an error", path, list)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q from %s does not mention %q", err.Error(), path, c.want)
			}
		})
	}
}

// TestRequirementIDExtractorCanonicalizesSourceOrder proves the sort in
// notRequirementsList is doing real work: two fixtures declaring the same
// members in different source order must compare equal.
func TestRequirementIDExtractorCanonicalizesSourceOrder(t *testing.T) {
	a, err := notRequirementsList(filepath.Join("testdata", "requirementids", "canonicala.go"))
	if err != nil {
		t.Fatalf("reading canonicala.go: %v", err)
	}
	b, err := notRequirementsList(filepath.Join("testdata", "requirementids", "canonicalb.go"))
	if err != nil {
		t.Fatalf("reading canonicalb.go: %v", err)
	}
	if !slices.Equal(a, b) {
		t.Errorf("canonicala.go = %v and canonicalb.go = %v differ only in source order, want them to compare equal", a, b)
	}
}

// TestRequirementIDExtractorReportsGenuinelyDifferentLists is the other half
// of the canonicalization proof: a fixture with an actually smaller list
// must not compare equal to canonicala.go.
func TestRequirementIDExtractorReportsGenuinelyDifferentLists(t *testing.T) {
	a, err := notRequirementsList(filepath.Join("testdata", "requirementids", "canonicala.go"))
	if err != nil {
		t.Fatalf("reading canonicala.go: %v", err)
	}
	d, err := notRequirementsList(filepath.Join("testdata", "requirementids", "different.go"))
	if err != nil {
		t.Fatalf("reading different.go: %v", err)
	}
	if slices.Equal(a, d) {
		t.Errorf("canonicala.go = %v and different.go = %v should not compare equal", a, d)
	}
}

// notRequirementsList extracts and canonicalizes the notRequirements
// []string composite literal declared at package scope in the file at path.
// It reads the AST rather than the source text, so a comment or string that
// merely mentions "notRequirements" cannot satisfy it, and it returns an
// error — never a silently empty list — for every shape other than the one
// all three real gates use: a package-level var named notRequirements,
// initialized directly with a []string{...} composite literal of string
// constants.
func notRequirementsList(path string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}

	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range value.Names {
				if name.Name != "notRequirements" {
					continue
				}
				if i >= len(value.Values) {
					return nil, fmt.Errorf("%s: notRequirements has no initializer", path)
				}
				return stringSliceLiteral(path, value.Values[i])
			}
		}
	}
	return nil, fmt.Errorf("%s: no notRequirements variable declaration found", path)
}

// stringSliceLiteral reads the elements of a []string{...} composite
// literal, sorted so that source order never affects the comparison. It
// rejects anything else — a function call, a different element type, a
// non-literal element — with an error naming the file, because returning an
// empty slice for a shape it does not understand is the one behavior that
// would make TestRequirementIDExclusionsAgreeAcrossTheMechanicalGates pass
// for the wrong reason.
func stringSliceLiteral(path string, expr ast.Expr) ([]string, error) {
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return nil, fmt.Errorf("%s: notRequirements is not a []string composite literal (got %T)", path, expr)
	}
	array, ok := lit.Type.(*ast.ArrayType)
	if !ok || array.Len != nil {
		return nil, fmt.Errorf("%s: notRequirements is not a []string composite literal", path)
	}
	elem, ok := array.Elt.(*ast.Ident)
	if !ok || elem.Name != "string" {
		return nil, fmt.Errorf("%s: notRequirements is not a []string composite literal", path)
	}

	values := make([]string, 0, len(lit.Elts))
	for _, e := range lit.Elts {
		basic, ok := e.(*ast.BasicLit)
		if !ok || basic.Kind != token.STRING {
			return nil, fmt.Errorf("%s: notRequirements has a non-string-literal element (%T)", path, e)
		}
		unquoted, err := strconv.Unquote(basic.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: unquoting notRequirements element %s: %w", path, basic.Value, err)
		}
		values = append(values, unquoted)
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("%s: notRequirements is an empty []string composite literal", path)
	}
	slices.Sort(values)
	return values, nil
}
