package fuzzenum

import "testing"

// FuzzInANonTestFile has a target's exact signature in a file the test binary
// does not include, so the toolchain never runs it and the walk must not list
// it. A rule that matched on signature alone would.
func FuzzInANonTestFile(f *testing.F) { _ = f }
