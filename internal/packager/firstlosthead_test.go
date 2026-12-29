package packager

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// A lost head that is the first position a video track ever reaches (dev-719): a
// reconfiguration committed on a non-sync unit opens its Configuration — and a
// fresh packager — on exactly that position. The track has completed nothing, so
// it has no expected position for the jump-over rule or the backstop to start
// from, and before the fix neither judged the position: it was listed bare and
// answered 404. These are gop_test.go's lost-head cases with the video before
// the cut taken away, on every policy that publishes nothing for the position:
// short, pad, and splice whose generator declines (a 10-bit or interlaced
// stream the slate cannot match, dev-111).

// firstLostHeadPolicies are the answers that leave the position unpublished.
var firstLostHeadPolicies = []struct {
	name    string
	policy  Policy
	conceal Concealer
}{
	{"short", PolicyShort, nil},
	{"pad", PolicyPad, nil},
	{"splice_declined", PolicySplice, refusingConcealer{}},
}

// firstLostHead is the cut capture placed on the grid with every video unit
// before the lost-head position dropped, so the position is video's first, and
// that position's number.
func firstLostHead(t *testing.T) ([]timing.GridUnit, int64) {
	t.Helper()

	units, _ := loseTheHead(t)
	placed := placeOnTheGrid(t, units)
	first := int64(noSegment)
	for _, unit := range placed {
		if unit.Unit.TrackID == "v720" {
			first = unit.Segment
			break
		}
	}
	if first == noSegment {
		t.Fatal("the stage placed no video unit")
	}
	seg := first + 1
	placed = slices.DeleteFunc(placed, func(unit timing.GridUnit) bool {
		return unit.Unit.TrackID == "v720" && unit.Segment < seg
	})
	for _, unit := range placed {
		if unit.Unit.TrackID == "v720" {
			if unit.Segment != seg || unit.Unit.RandomAccess {
				t.Fatalf("video's first unit is in position %d (sync %v); want a non-sync unit in %d",
					unit.Segment, unit.Unit.RandomAccess, seg)
			}
			break
		}
	}
	return placed, seg
}

// assertMissingSpan fails unless every v720 span recorded is exactly [seg,
// seg+1) and there is at least one.
func assertMissingSpan(t *testing.T, written *recordingWriter, seg int64) {
	t.Helper()

	spans := 0
	for _, span := range written.missing {
		if span.Track != "v720" {
			continue
		}
		spans++
		if span.From != seg || span.To != seg+1 {
			t.Errorf("missing span [%d, %d) recorded, want [%d, %d)", span.From, span.To, seg, seg+1)
		}
	}
	if spans == 0 {
		t.Errorf("no missing span was recorded for video's first position %d, whose head was lost;"+
			" a renderer lists it bare, and it answers 404", seg)
	}
}

// TestAFirstPositionWhoseHeadWasLostIsMissingWhenTheNextOneOpens is the
// jump-over road: the next position opens on its own IDR and completes.
func TestAFirstPositionWhoseHeadWasLostIsMissingWhenTheNextOneOpens(t *testing.T) {
	for _, tc := range firstLostHeadPolicies {
		t.Run(tc.name, func(t *testing.T) {
			written := newRecordingWriter()
			media, err := New(Options{
				Writer:    written,
				Tracks:    []TrackSpec{videoSpec(), audioSpec()},
				Clock:     frozenClock{at: packagerEpoch},
				Missing:   written,
				Concealed: written,
				GOPPolicy: tc.policy,
				Conceal:   tc.conceal,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			placed, seg := firstLostHead(t)
			for _, unit := range placed {
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if body, complete := written.segment("v720", seg); complete || len(body) > 0 {
				t.Errorf("segment %d was published with %d bytes; nothing in it decodes", seg, len(body))
			}
			if got := written.completed("v720"); len(got) == 0 || got[0] != seg+1 {
				t.Fatalf("completed video positions %v, want the run to start at %d", got, seg+1)
			}
			assertMissingSpan(t, written, seg)
		})
	}
}

// TestTheBackstopJudgesAFirstPositionWhoseHeadWasLost is the deadline road: the
// track goes silent after the lost head, nothing opens after it, and only
// CheckDeadlines can rule on the position.
func TestTheBackstopJudgesAFirstPositionWhoseHeadWasLost(t *testing.T) {
	for _, tc := range firstLostHeadPolicies {
		t.Run(tc.name, func(t *testing.T) {
			written := newRecordingWriter()
			reporter := &recordingReporter{}
			clock := &steppingClock{at: packagerEpoch}
			media, err := New(Options{
				Writer:    written,
				Tracks:    []TrackSpec{videoSpec(), audioSpec()},
				Clock:     clock,
				Report:    reporter,
				Missing:   written,
				Concealed: written,
				GOPPolicy: tc.policy,
				Conceal:   tc.conceal,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			placed, seg := firstLostHead(t)
			for _, unit := range placed {
				if unit.Segment > seg {
					break
				}
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}

			// Past the position's deadline — d·(N+1) plus checkDeadline's grace —
			// and short of the next one's.
			grid := fixtureGrid(t).Config()
			grace := time.Duration(timing.DeadlineGraceSegments) * 2 * time.Second
			clock.at = timing.InstantOfSegment(grid, seg+1).Add(grace + time.Second)
			if err := media.CheckDeadlines(clock.at); err != nil {
				t.Fatalf("CheckDeadlines: %v", err)
			}

			if want := fmt.Sprintf("v720/%d", seg); !slices.Contains(reporter.missed, want) {
				t.Errorf("the backstop reported %v missed, want %s among them", reporter.missed, want)
			}
			if body, complete := written.segment("v720", seg); complete || len(body) > 0 {
				t.Errorf("segment %d was published with %d bytes; nothing in it decodes", seg, len(body))
			}
			assertMissingSpan(t, written, seg)
		})
	}
}
