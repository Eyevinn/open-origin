package alpha

import "testing"

// This file owns no assertion of its own. It shares setup between
// thing_test.go and shared_test.go, which is what makes it helper-only rather
// than a concern: nothing here is a runnable Test/Fuzz/Benchmark function, so
// the tier switch falls through to the last case.
//
// setupHelper and (*helper).TestLooksLikeAMethod below are deliberate
// lookalikes: a method never counts, no matter its name, because fn.Recv != nil
// is not what `go test` runs; and testNotExported is unexported, so it is not
// what `go test` runs either.

type helper struct{}

func (helper) TestLooksLikeAMethod(t *testing.T) {}

func testNotExported(t *testing.T) {}

func setupHelper(t *testing.T) { t.Helper() }
