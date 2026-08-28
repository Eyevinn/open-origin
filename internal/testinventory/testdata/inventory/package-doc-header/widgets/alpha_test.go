// Package widgets holds three files that all declare "package widgets",
// mirroring the real internal_test shape. Only this file carries the
// package doc comment, because go/parser attaches it to at most one file
// per package clause; beta_test.go and gamma_test.go still owe their own
// header.
package widgets

import "testing"

func TestAlphaCarriesThePackageDocHeader(t *testing.T) {
	if false {
		t.Fatal("unreachable")
	}
}
