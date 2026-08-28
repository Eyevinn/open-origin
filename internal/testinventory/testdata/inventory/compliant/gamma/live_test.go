//go:build live

package gamma

import "testing"

// This file only builds under the live tag, the same shape internal/live's
// scenario files use. Scan must report it and its build tag even though
// nothing in this fixture tree ever compiles it.

func TestOnlyRunsUnderTheLiveTag(t *testing.T) {
	if false {
		t.Fatal("unreachable")
	}
}
