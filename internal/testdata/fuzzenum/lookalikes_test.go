// Package fuzzenum is a fixture for the fuzz enumeration rule: one real target
// surrounded by every declaration that resembles one. It lives under testdata so
// the go tool never builds it and the enumeration walk never counts it.
package fuzzenum

import (
	"os"
	"testing"
)

// FuzzTheRealThing is the one declaration the walk must find.
func FuzzTheRealThing(f *testing.F) { f.Fuzz(func(t *testing.T, in []byte) { _ = in }) }

// FuzzNotATarget takes a *testing.T, so `go test -fuzz` treats it as neither a
// test nor a target — the name alone proves nothing.
func FuzzNotATarget(t *testing.T) { _ = t }

// fuzzUnexported is not run by the toolchain and must not be listed.
func fuzzUnexported(f *testing.F) { _ = f }

// FuzzTooManyParameters has the right first parameter and the wrong signature.
func FuzzTooManyParameters(f *testing.F, seed int) { _, _ = f, seed }

// FuzzWrongPointer takes a pointer to something else entirely.
func FuzzWrongPointer(f *os.File) { _ = f }

type seeder struct{}

// FuzzMethod is a method. The toolchain only runs top-level functions.
func (s seeder) FuzzMethod(f *testing.F) { _ = f }

var _ = fuzzUnexported
var _ = seeder{}
