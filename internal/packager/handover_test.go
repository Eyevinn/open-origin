package packager

import (
	"slices"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// dev-859 at the packager: a track whose first unit opens a position past the
// handover has the positions between recorded missing before that position
// opens, under short, pad, splice and a declined splice. The first unit is a
// non-sync one, so under splice the position it opens is opened by loseHead
// itself, past the jump-over in push. internal/channel's handovercell_test.go
// proves the same rule through the documents and the origin.

// TestThePositionsBeforeATracksFirstUnitPastTheHandoverAreMissing is dev-859 at
// the packager. Both renderers list every track of a Configuration from its
// handover, so a track whose first unit opens a later position owes a ruling on
// the positions between: they are recorded missing before that position opens.
// The first unit here is a non-sync one, so the position it opens has lost its
// head too, and under splice that position is covered by the generator from its
// start and opened by loseHead itself, past the jump-over in push: the skipped
// positions are ruled there as well.
func TestThePositionsBeforeATracksFirstUnitPastTheHandoverAreMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		policy  Policy
		conceal func(*testing.T) Concealer
	}{
		{"short", PolicyShort, nil},
		{"pad", PolicyPad, nil},
		{"splice", PolicySplice, func(t *testing.T) Concealer { return newSlateConcealer(t) }},
		{"splice_declined", PolicySplice, func(*testing.T) Concealer { return refusingConcealer{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			placed, seg := firstLostHead(t)
			handover := seg - 1
			placed = slices.DeleteFunc(placed, func(unit timing.GridUnit) bool { return unit.Segment < handover })

			var conceal Concealer
			if tc.conceal != nil {
				conceal = tc.conceal(t)
			}
			written := newRecordingWriter()
			media, err := New(Options{
				Writer:    written,
				Tracks:    []TrackSpec{videoSpec(), audioSpec()},
				Handover:  map[api.TrackID]int64{"v720": handover, "a-main": handover},
				Clock:     frozenClock{at: packagerEpoch},
				Missing:   written,
				Concealed: written,
				GOPPolicy: tc.policy,
				Conceal:   conceal,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			for _, unit := range placed {
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			covered := func(position int64) bool {
				for _, span := range written.missing {
					if span.Track == "v720" && span.From <= position && position < span.To {
						return true
					}
				}
				return false
			}
			if !covered(handover) {
				t.Errorf("no v720 missing span covers the handover %d; video's first unit opened %d, "+
					"so %d holds nothing and is listed bare (spans %+v)", handover, seg, handover, written.missing)
			}
			_, spliced := written.segment("v720", seg)
			if spliced == covered(seg) {
				t.Errorf("v720 position %d published %v and recorded missing %v; want exactly one",
					seg, spliced, covered(seg))
			}
			for _, span := range written.missing {
				if span.Track == "a-main" {
					t.Errorf("a-main recorded missing [%d, %d); its first unit is at the handover", span.From, span.To)
				}
			}
		})
	}
}

// TestAHandoverBelowZeroIsAHandoverNotTheAbsenceOfOne is the noSegment
// sentinel's own case: grid positions are signed, so -1 is a position a stream
// anchored before 1970 can be handed over at, and a track whose first unit opens
// a later one still owes a ruling on the positions from there.
func TestAHandoverBelowZeroIsAHandoverNotTheAbsenceOfOne(t *testing.T) {
	placed, seg := firstLostHead(t)
	const handover = int64(-1)

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Handover:  map[api.TrackID]int64{"v720": handover},
		Clock:     frozenClock{at: packagerEpoch},
		Missing:   written,
		Concealed: written,
		GOPPolicy: PolicyShort,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range placed {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	for _, span := range written.missing {
		if span.Track == "v720" && span.From <= handover && handover < span.To {
			return
		}
	}
	t.Errorf("no v720 missing span covers the handover %d; video's first unit opened %d, "+
		"so the positions from %d hold nothing and are listed bare (spans %+v)",
		handover, seg, handover, written.missing)
}
