package iframe_test

import (
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/iframe"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestATracksDerivedNameRoundTrips. The name is the marker, so the two directions
// have to be each other's inverse for every track an operator can declare — five
// packages read one of them and write the other, and a pair that disagreed would
// show up as a rendition rendered twice or a scrub track rendered as a rung.
func TestATracksDerivedNameRoundTrips(t *testing.T) {
	for _, track := range []api.TrackID{"v1080", "v720", "a-main", "v", "video-1", "iframe"} {
		derived := iframe.TrackFor(track)
		if !iframe.IsDerived(derived) {
			t.Errorf("%s is not recognised as derived", derived)
		}
		if iframe.IsDerived(track) {
			t.Errorf("%s is recognised as derived, and an operator declared it", track)
		}
		parent, is := iframe.ParentOf(derived)
		if !is || parent != track {
			t.Errorf("ParentOf(%s) = (%s, %t), want (%s, true)", derived, parent, is, track)
		}
		if _, is := iframe.ParentOf(track); is {
			t.Errorf("ParentOf(%s) claims a parent for a track an operator declared", track)
		}
	}
}

// TestTheSuffixAloneIsRefusedRatherThanParsed. A track named exactly the suffix
// has no parent to read facts off, so ParentOf reports none — while IsDerived
// still says yes, which is what internal/config reads, so the name is refused at
// load rather than reaching a renderer that would treat it as a rendition.
//
// The asymmetry is the point and is why both functions exist: one answers "may an
// operator declare this", the other answers "whose first samples is this", and the
// bare suffix is a name to the first question and nothing to the second.
func TestTheSuffixAloneIsRefusedRatherThanParsed(t *testing.T) {
	if !iframe.IsDerived(iframe.Suffix) {
		t.Errorf("%q is not refused as a declared track name", iframe.Suffix)
	}
	if parent, is := iframe.ParentOf(api.TrackID(iframe.Suffix)); is {
		t.Errorf("ParentOf(%q) = (%s, true), want no parent at all", iframe.Suffix, parent)
	}
}
