package dash

import (
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
)

// Helpers that read a rendered MPD the way a client does, through dash-mpd:
// the positions one Period's SegmentTimeline lists, placed on the wall clock,
// and the advertised timeShiftBufferDepth. The regrid, regriddepth and
// retiredfloor tests assert on them. The file has no tests of its own.

// listedPosition is one position a SegmentTimeline lists: the instants it
// starts and ends at.
type listedPosition struct{ start, end time.Time }

// periodPositions is every position one Period's SegmentTimeline lists for one
// Representation, read through dash-mpd and placed the way a client places it:
// availabilityStartTime, plus the Period's start, plus S@t less
// @presentationTimeOffset in the template's timescale. An S without @t
// continues the one before it. An open-ended run (r < 0) is refused rather
// than guessed at: this packager never writes one.
func periodPositions(t *testing.T, document, periodID, representation string) []listedPosition {
	t.Helper()

	parsed, err := mpd.ReadFromString(document)
	if err != nil {
		t.Fatalf("parsing the MPD: %v", err)
	}
	ast, err := time.Parse(time.RFC3339, string(parsed.AvailabilityStartTime))
	if err != nil {
		t.Fatalf("the MPD's availabilityStartTime %q: %v", parsed.AvailabilityStartTime, err)
	}
	var out []listedPosition
	for _, period := range parsed.Periods {
		if period.Id != periodID {
			continue
		}
		start := ast
		if period.Start != nil {
			start = ast.Add(time.Duration(*period.Start))
		}
		for _, set := range period.AdaptationSets {
			for _, rep := range set.Representations {
				template := rep.SegmentTemplate
				if template == nil {
					template = set.SegmentTemplate // inherited from the AdaptationSet
				}
				if rep.Id != representation || template == nil || template.SegmentTimeline == nil {
					continue
				}
				timescale := uint64(1)
				if template.Timescale != nil {
					timescale = uint64(*template.Timescale)
				}
				offset := uint64(0)
				if template.PresentationTimeOffset != nil {
					offset = *template.PresentationTimeOffset
				}
				instant := func(ticks uint64) time.Time {
					if ticks < offset {
						t.Fatalf("Period %s lists S@t %d below its @presentationTimeOffset %d", periodID, ticks, offset)
					}
					ticks -= offset
					return start.Add(time.Duration(ticks/timescale)*time.Second +
						time.Duration(ticks%timescale)*time.Second/time.Duration(timescale))
				}
				next := uint64(0)
				for _, s := range template.SegmentTimeline.S {
					if s.R < 0 {
						t.Fatalf("Period %s lists an open-ended S run, which this packager never writes", periodID)
					}
					at := next
					if s.T != nil {
						at = *s.T
					}
					for i := 0; i <= s.R; i++ {
						from := at + uint64(i)*s.D
						out = append(out, listedPosition{start: instant(from), end: instant(from + s.D)})
					}
					next = at + uint64(s.R+1)*s.D
				}
			}
		}
	}
	return out
}

// advertisedDepth is a document's timeShiftBufferDepth, read through dash-mpd.
func advertisedDepth(t *testing.T, document string) time.Duration {
	t.Helper()

	parsed, err := mpd.ReadFromString(document)
	if err != nil {
		t.Fatalf("parsing the MPD: %v", err)
	}
	if parsed.TimeShiftBufferDepth == nil {
		t.Fatalf("the MPD advertises no timeShiftBufferDepth:\n%s", document)
	}
	return time.Duration(*parsed.TimeShiftBufferDepth)
}
