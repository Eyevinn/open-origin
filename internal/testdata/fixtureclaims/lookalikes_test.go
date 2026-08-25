package fixtureclaims

import "testing"

// Fixture claim: real.
func TestReal(t *testing.T) {}

// Fixture claim: different-name.
func TestMarkerDoesNotMatch(t *testing.T) {}

// Fixture claim: source-duplicate.
func TestDuplicateOne(t *testing.T) {}

// Fixture claim: source-duplicate.
func TestDuplicateTwo(t *testing.T) {}

// Fixture claim: repeated-marker.
// Fixture claim: repeated-marker.
func TestMarkerRepeated(t *testing.T) {}

// Fixture claim: method.
func (receiver) MethodLookalike(t *testing.T) {}

// Fixture claim: helper.
func HelperLookalike(t *testing.T) {}

type receiver struct{}
