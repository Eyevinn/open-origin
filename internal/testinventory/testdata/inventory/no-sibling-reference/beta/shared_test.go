package beta

import "testing"

// beta's half of the shared basename does name its sibling: alpha. Only
// alpha's own header should be reported as missing a sibling reference, so
// this file proves the rule is one-sided when only one header omits it.

func TestSharedBasenameOwnedByBeta(t *testing.T) {
	if false {
		t.Fatal("unreachable")
	}
}
