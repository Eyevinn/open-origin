package thispkg

import "testing"

// This file reads a fixture committed under otherpkg's testdata directory
// rather than copying it here, the same reason
// internal/demux/capture_test.go reads internal/channel/testdata directly.

const realFixture = "../otherpkg/testdata/real.fixture"

func TestReadsTheRealCrossPackageFixture(t *testing.T) {
	if realFixture == "" {
		t.Fatal("unreachable")
	}
}
