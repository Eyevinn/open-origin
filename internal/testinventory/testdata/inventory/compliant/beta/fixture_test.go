package beta

import "testing"

// This file reads a fixture from alpha's testdata directory rather than
// copying it here — see fixturePath below — and its own prose mention of
// alpha/testdata/decoy.fixture just below is deliberately not a string
// literal, so it must not be double-counted as a second reference.
//
// alpha/testdata/decoy.fixture is prose, not a path this file depends on.

const fixturePath = "../alpha/testdata/sample.fixture"

func TestReadsAlphasFixture(t *testing.T) {
	if fixturePath == "" {
		t.Fatal("unreachable")
	}
}
