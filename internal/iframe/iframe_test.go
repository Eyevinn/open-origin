package iframe_test

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestATracksDerivedNameRoundTrips. The name is the marker, so the two directions
// have to be each other's inverse for every track an operator can declare, and for
// each kind — five packages read one of them and write the other, and a pair that
// disagreed would show up as a rendition rendered twice, a scrub track rendered as
// a rung, or a sheet track answered as an I-frame one.
func TestATracksDerivedNameRoundTrips(t *testing.T) {
	for _, track := range []api.TrackID{"v1080", "v720", "a-main", "v", "video-1", "iframe", "thumbs"} {
		if kind := iframe.KindOf(track); kind != iframe.KindNone {
			t.Errorf("%s is recognised as derived (%d), and an operator declared it", track, kind)
		}
		if parent, kind := iframe.ParentOf(track); kind != iframe.KindNone {
			t.Errorf("ParentOf(%s) = (%s, %d), a parent for a track an operator declared",
				track, parent, kind)
		}
		for _, kind := range []iframe.Kind{iframe.KindIFrame, iframe.KindThumbnail} {
			derived := track + api.TrackID(kind.Suffix())
			if got := iframe.KindOf(derived); got != kind {
				t.Errorf("KindOf(%s) = %d, want %d", derived, got, kind)
			}
			parent, got := iframe.ParentOf(derived)
			if got != kind || parent != track {
				t.Errorf("ParentOf(%s) = (%s, %d), want (%s, %d)", derived, parent, got, track, kind)
			}
		}
		if parent, kind := iframe.ParentOf(iframe.TrackFor(track)); kind != iframe.KindIFrame || parent != track {
			t.Errorf("ParentOf(TrackFor(%s)) = (%s, %d), want the I-frame track of %s",
				track, parent, kind, track)
		}
	}
}

// TestTheSuffixesAreTheOnesTheDecisionSpelt. The suffixes are storage-key
// components, so a change to either one moves every key a running channel wrote:
// it has to be made here as well as in iframe.go, deliberately (dev-477, O1).
func TestTheSuffixesAreTheOnesTheDecisionSpelt(t *testing.T) {
	if got := iframe.KindIFrame.Suffix(); got != "-iframe" {
		t.Errorf("the I-frame suffix is %q, want -iframe", got)
	}
	if got := iframe.KindThumbnail.Suffix(); got != "-thumbs" {
		t.Errorf("the thumbnail suffix is %q, want -thumbs", got)
	}
	if got := iframe.KindNone.Suffix(); got != "" {
		t.Errorf("a declared track's suffix is %q, want none", got)
	}
}

// TestTheSuffixAloneIsRefusedRatherThanParsed. A track named exactly a suffix
// has no parent to read facts off, so ParentOf reports none — while KindOf still
// names its kind, which is what internal/config reads, so the name is refused at
// load rather than reaching a renderer that would treat it as a rendition.
//
// The asymmetry is the point and is why both functions exist: one answers "may an
// operator declare this", the other answers "whose pictures is this", and a bare
// suffix is a name to the first question and nothing to the second.
func TestTheSuffixAloneIsRefusedRatherThanParsed(t *testing.T) {
	for _, kind := range []iframe.Kind{iframe.KindIFrame, iframe.KindThumbnail} {
		bare := api.TrackID(kind.Suffix())
		if got := iframe.KindOf(bare); got != kind {
			t.Errorf("KindOf(%q) = %d, want %d: the name is not refused as a declared one", bare, got, kind)
		}
		if parent, got := iframe.ParentOf(bare); got != iframe.KindNone {
			t.Errorf("ParentOf(%q) = (%s, %d), want no parent at all", bare, parent, got)
		}
	}
}
