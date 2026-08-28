package alpha

import "testing"

// This header says something about alpha's own half of the shared basename,
// but it never names the sibling package that also carries a shared_test.go —
// which is exactly the omission the sibling-reference rule exists to catch.

func TestSharedBasenameOwnedByAlpha(t *testing.T) {
	if false {
		t.Fatal("unreachable")
	}
}
