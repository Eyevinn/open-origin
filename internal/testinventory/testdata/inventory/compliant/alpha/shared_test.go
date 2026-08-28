package alpha

import "testing"

// alpha's half of the shared basename. Its sibling is beta — named here so the
// duplicate-basename rule is satisfied — and this file has no matching
// production file, so it is a concern rather than a mirror.

func TestSharedBasenameOwnedByAlphaAndNamesBeta(t *testing.T) {
	if false {
		t.Fatal("unreachable")
	}
}
