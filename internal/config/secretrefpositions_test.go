package config

import (
	"slices"
	"strings"
	"testing"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
)

// TestTheSchemaWalkReachesEveryValueOfConfig holds maxSchemaDepth from above:
// the bound cuts no value the walk that finds the #SecretRef positions descends
// into (fields, list elements, patterns and disjunction branches). A
// position past the bound is missed by the position list, by cmd/open-origin's
// classification and by #613's redaction alike, and the list test below cannot
// see it unless its author already knew to add it. The shapes listed in the
// test below, which #Config does not use yet, are held there.
func TestTheSchemaWalkReachesEveryValueOfConfig(t *testing.T) {
	pkg, err := schemaPackage(cuecontext.New())
	if err != nil {
		t.Fatal(err)
	}
	var positions [][]string
	cut := walkSecretRefs(pkg.LookupPath(cue.ParsePath("#SecretRef")),
		pkg.LookupPath(cue.ParsePath(rootDefinition)), nil, &positions, 0)
	if len(cut) > 0 {
		var paths []string
		for _, path := range cut {
			paths = append(paths, strings.Join(path, "."))
		}
		slices.Sort(paths)
		t.Errorf("the schema walk leaves %d values of #Config past maxSchemaDepth %d; raise it "+
			"to the depth of #Config's deepest value:\n  %s",
			len(cut), maxSchemaDepth, strings.Join(slices.Compact(paths), "\n  "))
	}
}

// TestTheSchemaWalkFindsASecretRefInTheseShapes holds the walk on the shapes it
// lists, most of which #Config does not use yet: a #SecretRef keyed by a pattern
// other than [string], in a fixed-length list or in a list beside a default was
// not descended into, so it would have been missing from the position list and
// its value echoed in a refusal (#2739). Each source holds one #SecretRef, so
// the walk finds exactly one position.
func TestTheSchemaWalkFindsASecretRefInTheseShapes(t *testing.T) {
	for _, tc := range []struct{ shape, src, want string }{
		{"map", `x: [string]: #SecretRef`, "x.*"},
		{"open list", `x: [...#SecretRef]`, "x.*"},
		{"pattern-keyed struct", `x: {[=~"^k"]: #SecretRef}`, "x.*"},
		{"one-element list", `x: [#SecretRef]`, "x.*"},
		{"fixed-length list", `x: [string, #SecretRef]`, "x.*"},
		{"fixed elements before an open tail", `x: [string, #SecretRef, ...string]`, "x.*"},
		{"list defaulted empty", `x: [...#SecretRef] | *[]`, "x.*"},
		{"list defaulted empty, default first", `x: *[] | [...{k: #SecretRef}]`, "x.*.k"},
	} {
		t.Run(tc.shape, func(t *testing.T) {
			ctx := cuecontext.New()
			pkg, err := schemaPackage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			v := ctx.CompileString(tc.src, cue.Scope(pkg))
			if v.Err() != nil {
				t.Fatal(v.Err())
			}
			var positions [][]string
			walkSecretRefs(pkg.LookupPath(cue.ParsePath("#SecretRef")), v, nil, &positions, 0)
			var got []string
			for _, position := range positions {
				got = append(got, strings.Join(position, "."))
			}
			slices.Sort(got)
			if got = slices.Compact(got); !slices.Equal(got, []string{tc.want}) {
				t.Errorf("the walk of %s finds %q; want exactly [%s]", tc.src, got, tc.want)
			}
		})
	}
}

// TestTheSchemaHoldsExactlyTheseSecretRefPositions lists every path in #Config
// whose value is a #SecretRef, as the walk of the compiled schema finds them
// (KDP5 of the milestone #7 constants audit). The walk is bounded by
// maxSchemaDepth, and no test held that bound: lowering it to 12, 10 or 8 left
// all 14 found, and 6 lost the four channel and template passphraseRef and
// streamKeyRef positions with nothing failing. The test that pastes a credential
// into every position loops over whatever the walk returns, so a position the
// walk lost would also be a position it stopped testing.
//
// The list is written out and not read from the walk, so a position added to the
// schema must be added here too, which is the point: it is a place a credential
// goes and an operator is told never to see echoed. "*" is a key the operator
// names or a list index.
func TestTheSchemaHoldsExactlyTheseSecretRefPositions(t *testing.T) {
	want := []string{
		"channels.*.inputs.*.address.passphraseRef",
		"channels.*.inputs.*.address.streamKeyRef",
		"listeners.cmafIngest.auth.credentialRef",
		"listeners.cmafIngest.tls.keyRef",
		"listeners.control.auth.tokenRef",
		"listeners.control.tls.keyRef",
		"listeners.public.tls.keyRef",
		"listeners.rtmp.streamKeyRef",
		"listeners.rtmp.tls.keyRef",
		"listeners.srt.passphraseRef",
		"listeners.srt.tls.keyRef",
		"node.postgres.dsn",
		"templates.*.inputs.*.address.passphraseRef",
		"templates.*.inputs.*.address.streamKeyRef",
	}

	var got []string
	for _, position := range secretRefPositions() {
		got = append(got, strings.Join(position, "."))
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the schema's #SecretRef positions are\n  %s\nwant\n  %s",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
